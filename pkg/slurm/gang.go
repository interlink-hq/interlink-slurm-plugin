package slurm

// Gang scheduling.
//
// The pods of one group are submitted as ONE `sbatch --nodes=N` co-scheduled
// SLURM job instead of one sbatch each (one job, N ranks on N nodes), which
// co-allocates the entire gang atomically. Each pod is rendered as /create
// renders it (its own dir and job.sh); the gang job runs every member's job.sh
// on its own node, or the site launcher the head pod names (launcher.go).
//
// Groups arrive whole through /createPodGroup (podgroup.go), or pod by pod
// through /create, which buffers the pods that carry a group's keys until the
// group is complete (bufferGangMember). Both only when
// Config.GangSchedulingEnabled is set; every other pod is one job, as before.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	exec "github.com/alexellis/go-execute/pkg/v1"
	"github.com/containerd/containerd/log"
	"github.com/intertwin-eu/interlink-slurm-plugin/pkg/batchsystem"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"al.essio.dev/pkg/shellescape"
)

// rayGCSPort is the port of Ray's GCS on the head: KubeRay starts the head on it
// and puts it in the RAY_PORT/RAY_ADDRESS env of its pods, so a Ray gang keeps
// it as MASTER_PORT, and two Ray gangs on one node still collide. RAY_ADDRESS is
// MASTER_ADDR:MASTER_PORT in every gang.
const rayGCSPort = 6379

// gangJobPort is MASTER_PORT for any other gang, expanded by the batch script:
// a port per job, so that two gangs on one node listen on the same one only when
// their job IDs differ by a multiple of 10000. 20000-29999 is below Linux's
// default ephemeral port range (32768-60999).
const gangJobPort = "$((20000 + SLURM_JOB_ID % 10000))"

// preExecAnnotation is shell the job script runs before the workload.
const preExecAnnotation = "slurm-job.vk.io/pre-exec"

// isGangPod reports whether /create buffers this pod: the feature must be
// enabled AND the pod must name its group (gangNameFromMeta).
func isGangPod(config SlurmConfig, metadata metav1.ObjectMeta) bool {
	if !config.GangSchedulingEnabled {
		return false
	}
	return gangNameFromMeta(metadata) != ""
}

// gangNameFromMeta returns the pod group name: Kueue's label, else interlink.eu/gang-name.
func gangNameFromMeta(metadata metav1.ObjectMeta) string {
	if name := strings.TrimSpace(metadata.Labels[PodGroupNameLabel]); name != "" {
		return name
	}
	return strings.TrimSpace(metadata.Annotations[GangNameAnnotation])
}

// gangKey is the GangTable key of a group /create buffers. A pod-group name is
// unique only in its namespace, as Kueue's Workload is, so the key holds both.
func gangKey(namespace, name string) string {
	return namespace + "/" + name
}

// gangSizeFromMeta parses the group's size: Kueue's total count, else
// interlink.eu/gang-size. It is required and must be a positive integer.
func gangSizeFromMeta(metadata metav1.ObjectMeta) (int, error) {
	key := PodGroupTotalCountAnnotation
	raw := metadata.Annotations[key]
	if strings.TrimSpace(raw) == "" {
		key = GangSizeAnnotation
		raw = metadata.Annotations[key]
	}
	if strings.TrimSpace(raw) == "" {
		return 0, fmt.Errorf("gang pod is missing required annotation %s", PodGroupTotalCountAnnotation)
	}
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return 0, fmt.Errorf("invalid %s=%q: %w", key, raw, err)
	}
	if n < 1 {
		return 0, fmt.Errorf("invalid %s=%q: must be >= 1", key, raw)
	}
	return n, nil
}

// gangRoleFromMeta returns the normalized role (head or worker; default worker).
func gangRoleFromMeta(metadata metav1.ObjectMeta) string {
	role := strings.ToLower(strings.TrimSpace(metadata.Annotations[GangRoleAnnotation]))
	// The Ray head, and the launcher of an MPI JobSet, coordinate the others.
	if role == GangRoleHead || metadata.Labels[RayNodeTypeLabel] == GangRoleHead ||
		metadata.Labels[JobSetReplicatedJobLabel] == "launcher" {
		return GangRoleHead
	}
	return GangRoleWorker
}

// isRayGang reports whether the gang is a Ray cluster: KubeRay labels its pods
// with their Ray node type.
func isRayGang(ordered []*BufferedMember) bool {
	for _, m := range ordered {
		if m.Pod.Labels[RayNodeTypeLabel] != "" {
			return true
		}
	}
	return false
}

// gangGuaranteeTimeout returns the configured gang buffering timeout. When gang
// scheduling is enabled, NewSlurmConfig has already validated GangTimeout as a
// positive duration, so this returns exactly that value. The 10m fallback is
// defensive for the unset / programmatically-constructed-config cases; it uses
// the SAME predicate the config validation rejects on (unparseable or <=0), so
// the two never disagree on a value that reached this point.
func gangGuaranteeTimeout(config SlurmConfig) time.Duration {
	if strings.TrimSpace(config.GangTimeout) == "" {
		return 10 * time.Minute
	}
	d, err := time.ParseDuration(strings.TrimSpace(config.GangTimeout))
	if err != nil || d <= 0 {
		return 10 * time.Minute
	}
	return d
}

// assignRanks assigns a deterministic rank 0..N-1 to every buffered member:
//   - the head (role==head) is ALWAYS rank 0,
//   - members that carry an explicit interlink.eu/gang-rank, or else a Job
//     completion index, keep it if free,
//   - everyone else is filled into the remaining ranks in UID order.
//
// It mutates each BufferedMember.Rank and returns the members ordered by rank.
// This runs only at submission time (last arrival), so all members are present.
func assignRanks(members map[string]*BufferedMember) []*BufferedMember {
	// PodUID is not time-ordered, so members without a rank are ordered by UID
	// for determinism. The head is forced to rank 0 regardless.
	all := make([]*BufferedMember, 0, len(members))
	for _, m := range members {
		all = append(all, m)
	}
	sort.SliceStable(all, func(i, j int) bool {
		return all[i].PodUID < all[j].PodUID
	})

	size := len(all)
	taken := make([]bool, size)
	assigned := make(map[string]bool, size)

	// 1) Head is pinned to rank 0.
	for _, m := range all {
		if m.Role == GangRoleHead {
			m.Rank = 0
			taken[0] = true
			assigned[m.PodUID] = true
			break // only the first head wins rank 0
		}
	}

	// 2) Honor explicit ranks that are in range and still free.
	for _, m := range all {
		if assigned[m.PodUID] {
			continue
		}
		raw, ok := m.Pod.Annotations[GangRankAnnotation]
		if !ok {
			raw, ok = m.Pod.Labels[JobCompletionIndexLabel]
		}
		if ok {
			if r, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && r >= 0 && r < size && !taken[r] {
				m.Rank = r
				taken[r] = true
				assigned[m.PodUID] = true
			}
		}
	}

	// 3) Fill everyone else into the lowest remaining free ranks, in UID order.
	next := 0
	for _, m := range all {
		if assigned[m.PodUID] {
			continue
		}
		for next < size && taken[next] {
			next++
		}
		if next >= size {
			break // defensive; shouldn't happen when size == len(members)
		}
		m.Rank = next
		taken[next] = true
		assigned[m.PodUID] = true
	}

	// Return ordered by rank.
	ordered := make([]*BufferedMember, 0, len(all))
	ordered = append(ordered, all...)
	sort.SliceStable(ordered, func(i, j int) bool {
		return ordered[i].Rank < ordered[j].Rank
	})
	return ordered
}

// produceGangSLURMScript renders ONE co-scheduled sbatch script for the whole
// gang into headMember.WorkDir/job.slurm and returns its path:
//   - #SBATCH --nodes=N --ntasks-per-node=1, --job-name=<gang>, output to the
//     head member's dir (reusing buildSbatchFlags for flavor/annotation flags,
//     with the default --mem=1 suppressed),
//   - a head-address block (scontrol show hostnames + srun hostname --ip-address),
//   - generic coordination env exported to every rank (MASTER_ADDR/MASTER_PORT/
//     WORLD_SIZE/RANK/RAY_ADDRESS),
//   - one per-rank `srun --overlap --nodes=1 --ntasks=1 -w <node>` that runs the
//     member's OWN job.sh (already written by produceSLURMScript into that
//     member's dir), routing -o/-e into that member's own dir. Running each
//     member's job.sh means each rank produces the SAME per-pod artifacts a
//     single-pod job would (run-<ctn>.out and run-<ctn>.status) in its own dir.
//   - a readiness barrier after the head before the workers start,
//   - teardown that reaps the daemons and exits with the head/driver rc; with
//     GangEndAll on the head, no barrier and a wait for every rank instead.
//
// Per-pod status behaviour (what actually happens, no overstatement):
// each gang member DIVERGES on its OWN terminal exit: its run-<ctn>.status is
// read by the gang-only branch in Status.go, so a failed rank shows Failed on its
// own pod while the gang and the other ranks keep running (no scancel). What
// remains INHERENTLY SHARED is whole-allocation SLURM state: an operator scancel,
// a node failure, or the walltime limit terminate the one job, so all member pods
// observe those together via the shared squeue JID. That shared-infrastructure
// ceiling is expected and by design; only per-rank workload exit codes are
// isolated (via each member's own run-<ctn>.status file).
func produceGangSLURMScript(
	ctx context.Context,
	config SlurmConfig,
	entry *GangEntry,
	ordered []*BufferedMember,
) (string, error) {
	if len(ordered) == 0 {
		return "", fmt.Errorf("gang %s: no members to render", entry.Name)
	}
	head := ordered[0]
	headPath := head.WorkDir
	n := len(ordered)

	if err := os.MkdirAll(headPath, os.ModePerm); err != nil {
		log.G(ctx).Error(err)
		return "", err
	}

	// --- #SBATCH header --------------------------------------------------------
	// Reuse the head member's flavor/annotation flags, sized for the largest
	// member (gangNodeShape), with default --mem suppressed. --nodes /
	// --ntasks-per-node are gang-specific and prepended explicitly. Deduplication in buildSbatchFlags
	// runs on the flavor/annotation set; our fixed --nodes/--ntasks-per-node are
	// added after and are not user-overridable here.
	sizePod, sizeLimits, sizeDefaultCPU, sizeDefaultRAM := gangNodeShape(ctx, ordered)
	flags := buildSbatchFlags(ctx, config, sizePod, head.Pod.ObjectMeta,
		sizeLimits, sizeDefaultCPU, sizeDefaultRAM, head.Flavor, true /*suppressDefaultMem*/)
	gpusPerNode := gpusPerNodeFromFlags(flags)
	// GPUFlag gpus counts the GPUs of the whole job, not of a node: the pod's count
	// is asked for on every node.
	if config.GPUFlag == GPUFlagGPUs {
		if gpus := detectGPUResources(ctx, sizePod.Spec.Containers); gpus > 0 {
			if i := slices.Index(flags, "--gpus="+strconv.FormatInt(gpus, 10)); i >= 0 {
				flags[i] = "--gpus=" + strconv.FormatInt(gpus*int64(n), 10)
				gpusPerNode = int(gpus)
			}
		}
	}

	// --- launcher selection (injected-launcher path) --------------------------
	// interlink.eu/launcher names a function of the site file (`<name>-launcher`),
	// which starts the whole gang. Checked here: a launcher that cannot run fails
	// the submission instead of falling back to another way of starting the job.
	site, hasSite, serr := loadSite(ctx, config)
	if serr != nil {
		return "", fmt.Errorf("gang %s: %w", entry.Name, serr)
	}
	launcherName := selectedLauncherName(head.Pod.ObjectMeta)
	if launcherName != "" {
		if !hasSite {
			return "", fmt.Errorf("gang %s: launcher %q requested but there is no site file at %s", entry.Name, launcherName, siteScriptPath(config))
		}
		if err := site.checkLauncher(launcherName); err != nil {
			return "", fmt.Errorf("gang %s: %w", entry.Name, err)
		}
	}
	// #SBATCH --ntasks-per-node: launchers the site marks with interlink-tasks-per-gpu
	// (mpirun takes its slots from the allocation) get one task per GPU; everything
	// else one task per node.
	tasksPerNode := 1
	if launcherName != "" && site.TasksPerGPU[launcherName] && gpusPerNode > 0 {
		tasksPerNode = gpusPerNode
	}

	var hdr strings.Builder
	hdr.WriteString("#!" + config.BashPath + "\n")
	hdr.WriteString("#SBATCH --job-name=" + entry.Name + "\n")
	hdr.WriteString("#SBATCH --nodes=" + strconv.Itoa(n) + "\n")
	hdr.WriteString("#SBATCH --ntasks-per-node=" + strconv.Itoa(tasksPerNode) + "\n")
	// Batch-body stdout/stderr (driver output) lands in the head member's dir so
	// the plugin harvests it as the head pod's job.out (per-pod-dir log model).
	hdr.WriteString("#SBATCH --output=" + headPath + "/job.out\n")
	for _, f := range flags {
		if strings.TrimSpace(f) == "" {
			continue
		}
		// Skip a stray --nodes/--ntasks-per-node from flavor/annotations: the gang
		// size is authoritative and already emitted above.
		key := slurmFlagKey(f)
		if key == "--nodes" || key == "--ntasks-per-node" {
			continue
		}
		hdr.WriteString("#SBATCH " + f + "\n")
	}

	// --- body ------------------------------------------------------------------
	var body strings.Builder
	body.WriteString("set -uo pipefail\n\n")
	body.WriteString("# interLink gang-scheduling job (group " + entry.Name + ")\n")
	body.WriteString("# One sbatch --nodes=" + strconv.Itoa(n) + " co-allocates the whole gang; each rank runs on one node.\n\n")

	// Site setup (e.g. `module load singularity`) at the BATCH level, mirroring the
	// single-pod path in produceSLURMScript. The single-pod script runs the
	// CommandPrefix in the batch shell, so its PATH changes are visible to job.sh.
	// The gang used to run the CommandPrefix inside each per-rank `srun bash -c`, a
	// FRESH sub-shell where the `module` shell-function is often NOT defined (the
	// interLink sbatch is submitted via a non-login `ssh <host> sbatch`), so
	// `module load singularity` silently no-oped, `singularity` was off PATH, and
	// job.sh's bare `singularity` exited 127. Running it ONCE here executes
	// `module load` in the batch shell (where `module` IS defined) and the resulting
	// PATH propagates to every rank via `srun --export=ALL`. It also writes the
	// compute-node file exactly once (from the head/batch node) instead of the old
	// racing per-rank writes.
	if strings.TrimSpace(config.Commandprefix) != "" {
		body.WriteString("# --- site CommandPrefix (batch level; PATH propagates to ranks via --export=ALL) ---\n")
		body.WriteString(config.Commandprefix + "\n\n")
	}

	// The site file's top level (modules, exports) runs in the batch shell of every
	// gang; its <name>-launcher functions become callable.
	if hasSite {
		sitePath, werr := writeSiteFile(headPath, site)
		if werr != nil {
			return "", fmt.Errorf("gang %s: %w", entry.Name, werr)
		}
		body.WriteString("# --- site file (" + site.Path + ") ---\n")
		body.WriteString("source " + shellescape.Quote(sitePath) + "\n\n")
	}

	// HPC-tuning hook (BOTH modes): the head pod's slurm-job.vk.io/mpi-env
	// annotation ("K=V;K=V") is materialized as `export SINGULARITYENV_<K>=<V>`
	// in the batch shell BEFORE the launch section. Singularity's SINGULARITYENV_
	// prefix mechanism MERGES these into every rank's container env (it does NOT
	// clobber the per-rank --env-file that carries MASTER_ADDR/RANK/WORLD_SIZE, so
	// torch can inject NCCL_* / UCX_* env here without breaking rendezvous). The
	// exports also stay visible to the host launcher (UCX/PMIx server side) for the
	// MPI path. Empty/malformed pairs (no '=', empty key) are skipped. enroot
	// ignores the prefix: each member's job.sh passes the pairs to its enroot
	// containers instead (gangEnrootEnv).
	if exports := gangMPIEnvExports(head.Pod.ObjectMeta); len(exports) > 0 {
		body.WriteString("# --- HPC tuning env (slurm-job.vk.io/mpi-env -> SINGULARITYENV_*; merged into every rank) ---\n")
		for _, e := range exports {
			body.WriteString(e + "\n")
		}
		body.WriteString("\n")
	}

	// Deterministic head-node discovery for the shadow/tunnel pods. The batch
	// script executes on nodes[0], which IS rank 0's (the head's) node, so
	// `hostname -f` here is the head node. Publish it under a well-known,
	// gang-keyed path: the VK's wstunnel template exposes only name / namespace /
	// labels / annotations (NO pod UID, verified against interLink 0.6.1), so a
	// shadow pod cannot resolve the head member's per-UID dir - but it CAN fetch
	// this file by the group's name. A recreated gang generation simply
	// overwrites the file (latest wins). Best-effort:
	// discovery must never kill the workload.
	headDiscovery := config.DataRootFolder + gangHeadsDirName + "/" + head.Namespace + "-" + entry.Name
	body.WriteString("# --- publish head node for shadow/tunnel discovery (batch node == head node) ---\n")
	body.WriteString("mkdir -p " + shellescape.Quote(config.DataRootFolder+gangHeadsDirName) +
		" && hostname -f > " + shellescape.Quote(headDiscovery) + " || true\n\n")

	port := gangJobPort
	if isRayGang(ordered) {
		port = strconv.Itoa(rayGCSPort)
	}

	// Resolve the allocation's nodes and the head IP.
	body.WriteString(`mapfile -t nodes < <(scontrol show hostnames "$SLURM_JOB_NODELIST")` + "\n")
	body.WriteString(`head_node="${nodes[0]}"` + "\n")
	body.WriteString(`head_ip=$(srun --nodes=1 --ntasks=1 -w "$head_node" hostname --ip-address | awk '{print $1}')` + "\n")
	body.WriteString("export MASTER_ADDR=\"$head_ip\"\n")
	body.WriteString("export MASTER_PORT=" + port + "\n")
	body.WriteString("export WORLD_SIZE=" + strconv.Itoa(n) + "\n")
	body.WriteString("export RAY_ADDRESS=\"$head_ip:$MASTER_PORT\"\n")
	body.WriteString(`echo "gang " ` + shellescape.Quote(entry.Name) + ` " head_node=$head_node head_ip=$head_ip world_size=` + strconv.Itoa(n) + `"` + "\n")
	// Gang topology exported for injected launchers (launcher_main reads these).
	body.WriteString("export GANG_NNODES=" + strconv.Itoa(n) + "\n")
	body.WriteString("export GANG_NODES=\"${nodes[*]}\"\n")
	body.WriteString("export GANG_HEAD_NODE=\"$head_node\"\n")
	body.WriteString("export GANG_GPUS_PER_NODE=" + strconv.Itoa(gpusPerNode) + "\n\n")
	emitGangSocketDirs(&body, config.SocketDirRoot, ordered)

	// --- launch section --------------------------------------------------------
	//   - interlink.eu/launcher: the site's <name>-launcher starts every rank;
	//   - otherwise each pod runs its own command on its own node (one
	//     `srun --overlap --nodes=1 --ntasks=1` per member, head first).
	if launcherName != "" {
		// Probes check the pod's own command, which a site launcher replaces: drop
		// their metadata so the status reports the containers ready while they run.
		for _, m := range ordered {
			for _, rc := range m.RuntimeCommands {
				_ = os.Remove(fmt.Sprintf("%s/probe-metadata-%s.txt", m.WorkDir, rc.containerName))
			}
		}
		emitSiteLauncher(ctx, &body, config, ordered, launcherName)
	} else {
		endAll := strings.TrimSpace(ordered[0].Pod.Annotations[GangEndAnnotation]) == GangEndAll
		emitGangPerRankLaunch(&body, ordered, n, config.SocketDirRoot, endAll)
	}

	// --- write job.slurm -------------------------------------------------------
	scriptPath := headPath + "/job.slurm"
	full := hdr.String() + "\n" + body.String()
	if err := os.WriteFile(scriptPath, []byte(full), 0o600); err != nil {
		log.G(ctx).Error("Unable to write gang job.slurm ", scriptPath, ": ", err)
		return "", err
	}
	log.G(ctx).Infof("Rendered gang sbatch for '%s' (%d nodes) at %s", entry.Name, n, scriptPath)
	return scriptPath, nil
}

// gangNodeShape returns what the per-node flags are built from: the head, with
// the largest CPU, memory and GPU request of any member. Every rank gets one node
// of the same shape, so members that differ (several PodSets of a Workload) must
// each fit in it; sized from the head alone, a larger worker would not.
func gangNodeShape(ctx context.Context, ordered []*BufferedMember) (v1.Pod, ResourceLimits, bool, bool) {
	head := ordered[0]
	pod, limits := head.Pod, head.ResourceLimits
	defaultCPU, defaultRAM := true, true
	gpus := detectGPUResources(ctx, pod.Spec.Containers)
	for i, m := range ordered {
		cpu, mem, cpuSet, memSet := memberShape(m)
		if cpuSet && (defaultCPU || cpu > limits.CPU) {
			limits.CPU, defaultCPU = cpu, false
		}
		if memSet && (defaultRAM || mem > limits.Memory) {
			limits.Memory, defaultRAM = mem, false
		}
		if n := detectGPUResources(ctx, m.Pod.Spec.Containers); i > 0 && n > gpus {
			pod.Spec.Containers, gpus = m.Pod.Spec.Containers, n
		}
	}
	return pod, limits, defaultCPU, defaultRAM
}

// memberShape returns the CPUs and memory a member's job would get on its own,
// and whether each is set: its limit (Create.go also takes it from the flavor's
// default), or else the value of its --cpus-per-task or --mem annotation flag,
// which buildSbatchFlags drops once the gang has a limit.
func memberShape(m *BufferedMember) (cpu, mem int64, cpuSet, memSet bool) {
	cpu, mem = m.ResourceLimits.CPU, m.ResourceLimits.Memory
	cpuSet, memSet = !m.IsDefaultCPU, !m.IsDefaultRAM
	if !cpuSet {
		if n, err := strconv.ParseInt(annotationFlagValue(m.Pod.Annotations, "--cpus-per-task"), 10, 64); err == nil && n > 0 {
			cpu, cpuSet = n, true
		}
	}
	if !memSet {
		v := annotationFlagValue(m.Pod.Annotations, "--mem")
		if _, err := strconv.ParseInt(v, 10, 64); err == nil {
			v += "M" // sbatch's unit for --mem
		}
		if n, err := parseMemoryString(v); err == nil && n > 0 {
			mem, memSet = n, true
		}
	}
	return cpu, mem, cpuSet, memSet
}

// annotationFlagValue returns the value the slurm-job.vk.io/flags annotation gives
// flag, written --flag=value or --flag value, or "".
func annotationFlagValue(annotations map[string]string, flag string) string {
	for _, f := range splitSlurmFlags(annotations["slurm-job.vk.io/flags"]) {
		if slurmFlagKey(f) != flag {
			continue
		}
		parts := splitShellWords(f)
		if _, value, ok := strings.Cut(parts[0], "="); ok {
			return value
		}
		if len(parts) > 1 {
			return parts[1]
		}
	}
	return ""
}

// gangRankEnv are the variables emitGangPerRankLaunch sets for each rank with
// `srun --export`; the two lists must match.
var gangRankEnv = []string{"RANK", "WORLD_SIZE", "MASTER_ADDR", "MASTER_PORT", "RAY_ADDRESS"}

// gangEnrootEnv returns the shell-quoted `enroot start --env` arguments of every
// container of a gang member, or nil for any other runtime: enroot starts a
// container without the host environment, where Singularity keeps it. A rank
// variable is passed by name, and enroot copies it from the rank's environment.
// The head's mpi-env pairs are passed with their values, except one named like a
// rank variable, which keeps the rank's value. enroot removes a pair of quotes
// around a value twice (common::envfmt), so a value that starts with a quote or
// a backslash is wrapped in two pairs; one with a newline, which enroot would
// split into separate variables, is skipped.
func gangEnrootEnv(ctx context.Context, runtime string, head metav1.ObjectMeta) []string {
	if runtime != "enroot" {
		return nil
	}
	args := slices.Clone(gangRankEnv)
	names, values := gangMPIEnv(head)
	for i, k := range names {
		v := values[i]
		if slices.Contains(gangRankEnv, k) {
			continue
		}
		if strings.Contains(v, "\n") {
			log.G(ctx).Warningf("enroot cannot pass mpi-env %s: a newline in the value; skipped", k)
			continue
		}
		if strings.HasPrefix(v, `"`) || strings.HasPrefix(v, "'") || strings.HasPrefix(v, `\`) {
			v = "''" + v + "''"
		}
		args = append(args, shellescape.Quote(k+"="+v))
	}
	return args
}

// withEnrootEnv inserts `--env ARG` for each arg before the last element (the
// container name) of an enroot start command.
func withEnrootEnv(runtimeCmd, args []string) []string {
	if len(args) == 0 || len(runtimeCmd) == 0 {
		return runtimeCmd
	}
	result := make([]string, 0, len(runtimeCmd)+2*len(args))
	result = append(result, runtimeCmd[:len(runtimeCmd)-1]...)
	for _, a := range args {
		result = append(result, "--env", a)
	}
	return append(result, runtimeCmd[len(runtimeCmd)-1])
}

// emitGangPerRankLaunch renders the DEFAULT per-rank launch section (Ray/torch):
// one `srun --overlap --nodes=1 --ntasks=1` per member, a readiness barrier
// before the workers, and DRIVER_RC = rank-0's rc as the whole-gang result. Used
// when the pods name no site launcher. With endAll (GangEndAll) there is no
// barrier and no driver: every rank runs to its end and the gang fails with the
// code of the lowest rank that failed.
func emitGangPerRankLaunch(bodyPtr *strings.Builder, ordered []*BufferedMember, n int, socketRoot string, endAll bool) {
	body := bodyPtr
	// Track background PIDs so we can wait/teardown.
	body.WriteString("declare -a RANK_PIDS=()\n\n")

	// Emit one srun per rank. Rank 0 (head) launches first, then a readiness
	// barrier, then the remaining ranks. Each srun runs the member's OWN job.sh
	// (already written by produceSLURMScript into m.WorkDir), so the member's
	// containers run with all the usual per-pod bookkeeping (run-<ctn>.out /
	// run-<ctn>.status) landing in that member's dir -> isolated per-pod logs and
	// status. The gang coordination env is exported before job.sh runs.
	emitRank := func(m *BufferedMember) {
		node := "${nodes[" + strconv.Itoa(m.Rank) + "]}"
		out := m.WorkDir + "/job.out"
		errOut := m.WorkDir + "/job.err"
		memberScript := m.WorkDir + "/job.sh"
		// Record THIS rank's compute node into THIS member's own dir, then exec the
		// member's job.sh. The write runs inside the rank's srun (hostname -f on the
		// rank's node - in a --nodes=N gang the worker is on a DIFFERENT node than
		// the head), giving true per-member node discovery for the shadow/tunnel
		// pods. Best-effort (|| true): a failed write must not kill the rank.
		//
		// The site CommandPrefix (module loads etc.) is emitted ONCE at the batch
		// level above; its PATH changes reach this rank via `srun --export=ALL`, so
		// the member's job.sh finds its container runtime. We deliberately do NOT
		// re-run the CommandPrefix here: a per-rank `srun bash -c` is a fresh
		// sub-shell where the `module` shell-function is often undefined, so
		// `module load singularity` would no-op and job.sh's bare `singularity`
		// would exit 127 (the original bug). Coordination env is passed via srun
		// --export below (so $head_ip resolves in the batch shell).
		inner := "hostname -f > " + shellescape.Quote(m.WorkDir+"/compute-node") + " || true\n"
		// The head's pre-exec (the reverse tunnel's set-up) runs in the head's own
		// rank, on the node its shadow reaches, with the head's socket directory.
		// The workers' pre-exec is not run: their nodes have no tunnel end.
		if pre := m.Pod.Annotations[preExecAnnotation]; m.Rank == 0 && strings.TrimSpace(pre) != "" {
			if socketDir := socketDirFor(socketRoot, m.PodUID); socketDir != "" {
				inner += "export INTERLINK_SOCKET_DIR=" + shellescape.Quote(socketDir) + "\n"
			}
			inner += pre + "\n"
		}
		inner += "exec " + shellescape.Quote(memberScript)
		body.WriteString("# rank " + strconv.Itoa(m.Rank) + " (" + m.Role + ") pod " + m.PodUID + "\n")
		body.WriteString("srun --overlap --nodes=1 --ntasks=1 -w \"" + node + "\" \\\n")
		// Coordination env via srun --export: $head_ip resolves in the batch shell
		// (double-quoted here), so the value is baked into the srun command line and
		// reaches the task regardless of the site's default SLURM export policy.
		body.WriteString("     --export=ALL,RANK=" + strconv.Itoa(m.Rank) + ",WORLD_SIZE=" + strconv.Itoa(n) +
			",MASTER_ADDR=\"$head_ip\",MASTER_PORT=\"$MASTER_PORT\"" +
			",RAY_ADDRESS=\"$head_ip:$MASTER_PORT\" \\\n")
		body.WriteString("     -o " + shellescape.Quote(out) + " -e " + shellescape.Quote(errOut) + " --open-mode=truncate \\\n")
		body.WriteString("  bash -c " + shellescape.Quote(inner) + " &\n")
		body.WriteString("RANK_PIDS+=($!)\n\n")
	}

	if endAll {
		for _, m := range ordered {
			emitRank(m)
		}
		body.WriteString("# Wait for every rank; the gang fails with the code of the lowest rank that failed.\n")
		body.WriteString("GANG_RC=0\n")
		body.WriteString("for pid in \"${RANK_PIDS[@]}\"; do\n")
		body.WriteString("  wait \"$pid\"; rc=$?\n")
		body.WriteString("  [ \"$GANG_RC\" -ne 0 ] || GANG_RC=$rc\n")
		body.WriteString("done\n")
		body.WriteString("echo \"GANG_RC=$GANG_RC\"\n")
		body.WriteString("exit \"$GANG_RC\"\n")
		return
	}

	// Head first.
	emitRank(ordered[0])

	// Readiness barrier before workers: poll `ray status` against the head GCS.
	// Best-effort: if `ray` is not on PATH (a
	// non-Ray workload), the probe simply times out and we proceed anyway so
	// non-Ray gangs are not blocked.
	if n > 1 {
		body.WriteString("# readiness barrier: wait for the head coordinator before launching workers\n")
		body.WriteString("head_ready=0\n")
		body.WriteString("for i in $(seq 1 60); do\n")
		body.WriteString("  # Generic readiness: the head (rank 0) opens MASTER_PORT (Ray GCS / torch\n")
		body.WriteString("  # rendezvous). Probe the port from the head node ($head_ip/$MASTER_PORT\n")
		body.WriteString("  # expand in the batch shell). The loop proceeds anyway after the timeout so\n")
		body.WriteString("  # a workload that never opens the port is not blocked forever.\n")
		body.WriteString("  if srun --overlap --nodes=1 --ntasks=1 -w \"$head_node\" bash -c \"exec 3<>/dev/tcp/$head_ip/$MASTER_PORT\" >/dev/null 2>&1; then head_ready=1; break; fi\n")
		body.WriteString("  sleep 2\n")
		body.WriteString("done\n")
		body.WriteString("echo \"gang head_ready=$head_ready\"\n\n")

		// Then the workers.
		for _, m := range ordered[1:] {
			emitRank(m)
		}
	}

	// Wait for all ranks; capture the head/driver rc from rank 0 so the pod exit
	// status reflects the workload, not a blocking daemon.
	body.WriteString("# Wait for the head (rank 0 / driver) and capture its rc as the gang result.\n")
	body.WriteString("DRIVER_RC=0\n")
	body.WriteString("if [ \"${#RANK_PIDS[@]}\" -gt 0 ]; then\n")
	body.WriteString("  wait \"${RANK_PIDS[0]}\"; DRIVER_RC=$?\n")
	body.WriteString("fi\n")
	body.WriteString("# Reap remaining ranks so the allocation frees.\n")
	body.WriteString("for pid in \"${RANK_PIDS[@]:1}\"; do kill \"$pid\" 2>/dev/null || true; done\n")
	body.WriteString("wait 2>/dev/null || true\n")
	body.WriteString("echo \"DRIVER_RC=$DRIVER_RC\"\n")
	body.WriteString("exit \"$DRIVER_RC\"\n")
}

// emitSiteLauncher renders the launch section of a gang whose pods name a site
// launcher: `<name>-launcher` runs ONCE from the batch script (on the head's node)
// with the head pod's command as arguments and starts every rank itself. Its exit
// code ends every pod.
//
// Logs: rank i writes to $GANG_LOG_DIR/rank-<i>.out (srun --output=...rank-%n.out),
// which is pod i's log file; whatever the function prints itself goes to rank 0.
func emitSiteLauncher(ctx context.Context, body *strings.Builder, config SlurmConfig, ordered []*BufferedMember, name string) {
	head := ordered[0]
	prefix, appArgs, _, ok := launcherWorkload(head.RuntimeCommands)
	if !ok {
		body.WriteString("echo 'gang launcher: the head pod has no workload container to launch' >&2\n")
		body.WriteString("exit 1\n")
		return
	}
	body.WriteString("# --- site launcher '" + name + "': " + name + launcherFuncSuffix + " starts every rank ---\n")
	// srun no longer propagates cpus-per-task to steps; forward it explicitly.
	body.WriteString(`export SRUN_CPUS_PER_TASK="${SLURM_CPUS_PER_TASK:-}"` + "\n")
	// GANG_CONTAINER = the container-exec prefix (runtime options + image) of the head
	// pod; launchers use it unquoted, e.g. `srun ... $GANG_CONTAINER "$@"`.
	body.WriteString("export GANG_CONTAINER=" + shellescape.Quote(prefix) + "\n")
	body.WriteString("hostname -f > " + shellescape.Quote(head.WorkDir+"/compute-node") + " || true\n")
	// The other members' pods learn their node too, or their shadows never can (and a
	// virtual kubelet that holds a pod until its shadow serves never readies them): rank i
	// runs on the allocation's i-th node, as the site launchers start them (GANG_NODES order).
	for _, m := range ordered[1:] {
		body.WriteString(`srun --overlap -N1 -n1 -w "${nodes[` + strconv.Itoa(m.Rank) + `]}" hostname -f > ` +
			shellescape.Quote(m.WorkDir+"/compute-node") + " || true\n")
	}
	if socketDir := socketDirFor(config.SocketDirRoot, head.PodUID); socketDir != "" {
		body.WriteString("export INTERLINK_SOCKET_DIR=" + shellescape.Quote(socketDir) + "\n")
	}
	// A gang of one node runs the head's pre-exec (the reverse tunnel's set-up) here, in
	// the batch shell on that node, as its job.sh would: what it exports reaches the
	// launcher's steps. On more nodes it would reach ranks whose nodes have no tunnel end.
	if pre := head.Pod.Annotations[preExecAnnotation]; len(ordered) == 1 && strings.TrimSpace(pre) != "" {
		body.WriteString(pre + "\n")
	}

	logDir := head.WorkDir + "/ranks"
	body.WriteString("export GANG_LOG_DIR=" + shellescape.Quote(logDir) + "\n")
	body.WriteString(`mkdir -p "$GANG_LOG_DIR"` + "\n")
	for _, m := range ordered {
		_, _, ctnName, ok := launcherWorkload(m.RuntimeCommands)
		if !ok {
			continue
		}
		rankLog := logDir + "/rank-" + strconv.Itoa(m.Rank) + ".out"
		body.WriteString(": > " + shellescape.Quote(rankLog) + "\n")
		body.WriteString("ln -sfn " + shellescape.Quote(rankLog) + " " + shellescape.Quote(m.WorkDir+"/run-"+ctnName+".out") + "\n")
	}

	// A subshell: a launcher may end in exec, which must not replace the batch shell
	// before the status files below are written.
	setup := ""
	if config.ContainerRuntime == "enroot" {
		setup = gangEnrootImage(ctx, config, head)
	}
	body.WriteString("( " + setup + name + launcherFuncSuffix + " " + shellescapeArgs(appArgs) + " ) >>" +
		shellescape.Quote(logDir+"/rank-0.out") + " 2>&1\n")
	body.WriteString("LAUNCHER_RC=$?\n")
	body.WriteString("echo \"gang launcher '" + name + "' exited rc=$LAUNCHER_RC\"\n")
	for _, m := range ordered {
		if _, _, ctnName, ok := launcherWorkload(m.RuntimeCommands); ok {
			body.WriteString("echo \"$LAUNCHER_RC\" > " + shellescape.Quote(m.WorkDir+"/run-"+ctnName+".status") + " || true\n")
		}
	}
	body.WriteString("exit \"$LAUNCHER_RC\"\n")
}

// gangEnrootImage is what runs before an enroot launcher, each command ending in " && ": the
// image of the head's workload container imported once, into the head's directory, as
// GANG_IMAGE. A launcher path never runs the members' job.sh, which is where a single pod
// imports its image, so the container GANG_CONTAINER names exists on no node: a launcher
// starts GANG_IMAGE itself. A failure is the launcher's exit code.
func gangEnrootImage(ctx context.Context, config SlurmConfig, head *BufferedMember) string {
	for _, rc := range head.RuntimeCommands {
		if rc.isInitContainer {
			continue
		}
		sqsh := shellescape.Quote(head.FilesPath + "/" + rc.containerName + head.PodUID + ".sqsh")
		image := prepareImage(ctx, config, head.Pod.ObjectMeta, rc.containerImage)
		return config.EnrootPath + " import --output " + sqsh + " " + shellescape.Quote(image) + " && " +
			"export GANG_IMAGE=" + sqsh + " && "
	}
	return ""
}

// emitGangSocketDirs creates every member's private socket directory (as a single
// pod's job.sh does): the members' container invocations bind them, and a launcher
// path never runs the members' job.sh. The batch shell removes them on exit.
func emitGangSocketDirs(body *strings.Builder, root string, ordered []*BufferedMember) {
	if root == "" {
		return
	}
	dirs := make([]string, 0, len(ordered))
	body.WriteString("(umask 077 && mkdir -p " + shellescape.Quote(root) + ")\n")
	for _, m := range ordered {
		d := shellescape.Quote(socketDirFor(root, m.PodUID))
		dirs = append(dirs, d)
		body.WriteString("rm -rf " + d + "; (umask 077 && mkdir " + d + " && chmod 0700 " + d + ") || { echo \"interLink: cannot create a private socket directory\" >&2; exit 1; }\n")
	}
	body.WriteString("trap " + shellescape.Quote("rm -rf "+strings.Join(dirs, " ")) + " EXIT\n\n")
}

// isShellEnvName reports whether s is a valid POSIX shell/env variable name:
// [A-Za-z_][A-Za-z0-9_]*. Used to reject unsafe mpi-env keys before they are
// interpolated (unquoted) into an `export` statement.
func isShellEnvName(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		switch {
		case r == '_' || (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z'):
			// always allowed
		case i > 0 && r >= '0' && r <= '9':
			// digits allowed after the first char
		default:
			return false
		}
	}
	return true
}

// gangMPIEnvExports parses the head pod's slurm-job.vk.io/mpi-env annotation
// ("K=V;K=V") into a slice of `export SINGULARITYENV_<K>=<shellescaped V>` lines.
// Empty or malformed pairs (no '=', empty key) are skipped. Returns nil when the
// annotation is absent or yields no valid pairs.
func gangMPIEnvExports(metadata metav1.ObjectMeta) []string {
	names, values := gangMPIEnv(metadata)
	var out []string
	for i, k := range names {
		out = append(out, "export SINGULARITYENV_"+k+"="+shellescape.Quote(values[i]))
	}
	return out
}

// gangMPIEnv returns the names and values of the valid pairs of the
// slurm-job.vk.io/mpi-env annotation.
func gangMPIEnv(metadata metav1.ObjectMeta) (names, values []string) {
	raw := strings.TrimSpace(metadata.Annotations["slurm-job.vk.io/mpi-env"])
	if raw == "" {
		return nil, nil
	}
	for _, pair := range strings.Split(raw, ";") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		k, v, ok := strings.Cut(pair, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			continue
		}
		// The KEY is interpolated unquoted into `export SINGULARITYENV_<K>=...`, so
		// only accept valid shell env-var names ([A-Za-z_][A-Za-z0-9_]*). This drops
		// a hostile key like `X;rm -rf /` before it can break out of the export line
		// (the value is already shellescaped; this hardens the key side too).
		if !isShellEnvName(k) {
			continue
		}
		names, values = append(names, k), append(values, v)
	}
	return names, values
}

// slurmJobGone classifies one squeue probe of a submitted gang's JID and
// reports whether the job is DEFINITIVELY gone from SLURM, so that a group sent
// again under the same name may be submitted afresh. The decision is
// deliberately asymmetric: resubmitting over a live job is the worse failure
// mode (two allocations writing the same member dirs), so anything ambiguous
// reports NOT gone.
//   - stderr "Invalid job id" -> gone: the controller no longer knows the job
//     (it ran and aged out, exactly what a dead gang looks like after MinJobAge).
//   - any OTHER stderr (e.g. a transient SSH failure through the site's squeue
//     shim) -> NOT gone: indeterminate, never risk a double submit.
//   - clean run, empty output -> gone (with --states=all a live job always prints).
//   - terminal StateCompact code -> gone; live or unrecognized codes -> NOT gone.
func slurmJobGone(stdout, stderr string, exitCode int) bool {
	errS := strings.TrimSpace(stderr)
	if errS != "" {
		// rc-independent: squeue exits 1 alongside this message.
		return strings.Contains(errS, "Invalid job id")
	}
	// go-execute v1 returns err=nil for ANY nonzero exit (the failure lives only
	// in ExitCode), so a signal-killed ssh shim surfaces here as nonzero rc with
	// EMPTY stdout and stderr - maximally ambiguous. Without this gate the empty-
	// output branch below would declare a live gang gone and double-submit
	// (found by adversarial review, reproduced against go-execute v0.6.0). On a
	// nonzero exit, distrust stdout too (could be partial pipe output): only the
	// explicit Invalid-job-id marker above may declare gone.
	if exitCode != 0 {
		return false
	}
	out := strings.TrimSpace(stdout)
	if out == "" {
		return true
	}
	switch strings.Fields(out)[0] {
	// Unambiguously terminal squeue StateCompact codes. PR (preempted) is
	// deliberately absent: a preempt-requeued job returns to PD. So is SE: Slurm
	// requeues the job and holds it, and it runs again once released.
	case "CD", "CA", "F", "TO", "NF", "BF", "DL", slurmStateOOM:
		return true
	}
	return false
}

// slurmStateOOM is squeue's compact state of a job killed for running out of memory.
const slurmStateOOM = "OOM"

// squeueNoHeader drops squeue's header line.
const squeueNoHeader = "--noheader"

// gangJobIsGone asks SLURM whether the submitted gang JID still exists, using
// the same squeue invocation shape as Status.go. A failure to even run squeue
// reports NOT gone (see slurmJobGone's asymmetry rationale).
func gangJobIsGone(ctx context.Context, config SlurmConfig, jid string) bool {
	shell := exec.ExecTask{
		Command: config.Squeuepath,
		// "-j", jid as two arguments: a shim that forwards arguments faithfully would
		// otherwise pass squeue a blank job ID.
		Args:  []string{squeueNoHeader, "-a", "--states=all", "-O", "StateCompact", "-j", jid},
		Shell: true,
	}
	execReturn, err := shell.Execute()
	if err != nil {
		log.G(ctx).Warning("Gang staleness probe: could not run squeue for JID "+jid+": ", err, " (treating as alive)")
		return false
	}
	return slurmJobGone(execReturn.Stdout, execReturn.Stderr, execReturn.ExitCode)
}

// gangHeadsDirName is the well-known directory (under DataRootFolder) where a
// gang's batch script publishes the head node's hostname, keyed
// <namespace>-<group name>. Shadow/tunnel pods resolve the head through it
// (they know the group's name but not any pod UID).
const gangHeadsDirName = ".gang-heads"

// gangMarkerFile is the per-member marker file that flags a pod dir as belonging
// to a co-scheduled gang. Its presence (checked by LoadJIDs and Status) is what
// enables the gang-only per-rank status divergence; single-pod jobs never write
// it, so their status behaviour is unchanged.
const gangMarkerFile = "gang.marker"

// readMemberContainerExitCode reads a gang member's OWN per-container exit code
// from run-<ctn>.status (or init-<ctn>.status) WITHOUT ever writing anything.
// It returns (exitCode, found, err):
//   - found=false, err=nil  : no status file yet -> this rank is still running.
//   - found=true            : the rank's container has terminated with exitCode.
//
// It deliberately does NOT reuse getExitCode: that helper, on a missing file,
// synthesises a status file from the shared squeue exit code, which for a still-
// Running gang would wrongly record a terminal state. This read-only variant is
// what lets a single failed rank surface as Failed on its own pod while the
// shared SLURM job (and the other ranks) keep running.
func readMemberContainerExitCode(path, ctName string) (int32, bool, error) {
	return batchsystem.ReadContainerExitCode(path, ctName)
}

// stampJID mirrors handleJidAndPodUid's on-disk bookkeeping for one member so
// LoadJIDs can rehydrate every gang member on plugin restart. It writes
// JobID.jid / PodUID.uid / PodNamespace.ns (and WorkDir.path when the job dir is
// elsewhere) into the member's OWN dir, writes the gang.marker (so this member is
// recognised as a gang member across restarts), and registers the JID in the
// shared JIDs map with Gang=true. The caller MUST hold h.GangMu.
func stampJID(ctx context.Context, jids *map[string]*JidStruct, uid, ns, jid, dir, workDir string) error {
	if err := os.WriteFile(dir+"/JobID.jid", []byte(jid), 0o600); err != nil {
		log.G(ctx).Error("Can't write JobID.jid for ", uid, ": ", err)
		return err
	}
	if err := os.WriteFile(dir+"/PodNamespace.ns", []byte(ns), 0o600); err != nil {
		log.G(ctx).Error("Can't write PodNamespace.ns for ", uid, ": ", err)
		return err
	}
	if err := os.WriteFile(dir+"/PodUID.uid", []byte(uid), 0o600); err != nil {
		log.G(ctx).Error("Can't write PodUID.uid for ", uid, ": ", err)
		return err
	}
	if err := os.WriteFile(dir+"/"+gangMarkerFile, []byte(jid), 0o600); err != nil {
		log.G(ctx).Error("Can't write gang.marker for ", uid, ": ", err)
		return err
	}
	entry := &JidStruct{PodUID: uid, PodNamespace: ns, JID: jid, Gang: true}
	if workDir != dir {
		if err := os.WriteFile(dir+"/WorkDir.path", []byte(workDir), 0o600); err != nil {
			log.G(ctx).Error("Can't write WorkDir.path for ", uid, ": ", err)
			return err
		}
		entry.WorkDir = workDir
	}
	(*jids)[uid] = entry
	return nil
}

// newGangBuffer is the entry of a group whose first pod /create just received.
func newGangBuffer(name string, size int) *GangEntry {
	return &GangEntry{
		Name:      name,
		Size:      size,
		Members:   make(map[string]*BufferedMember),
		Buffering: true,
		CreatedAt: time.Now(),
	}
}

// removeMemberDirs removes the directories renderPod wrote for a member.
func removeMemberDirs(m *BufferedMember) {
	os.RemoveAll(m.FilesPath)
	if m.WorkDir != m.FilesPath {
		os.RemoveAll(m.WorkDir)
	}
}

// gangWaitFile marks the files directory of a member /create buffers. A restart
// loses the buffer: LoadJIDs then fails the members it finds by this file. Their
// job directory, when it is elsewhere, goes with their /delete.
const gangWaitFile = "gang.waiting"

// gangFailedFile, in the files directory of a member whose group was not
// submitted, holds why. /status reports the pod failed with it until /delete
// removes the directory.
const gangFailedFile = "gang.failed"

// ReasonGangNotSubmitted is the reason of the containers of a pod whose group was
// not submitted.
const ReasonGangNotSubmitted = "GangNotSubmitted"

// failGangMember removes a member's files, as removeMemberDirs does, and leaves in
// its files directory only gangFailedFile with reason.
func failGangMember(ctx context.Context, filesPath, workDir, reason string) {
	os.RemoveAll(filesPath)
	if workDir != "" && workDir != filesPath {
		os.RemoveAll(workDir)
	}
	err := os.MkdirAll(filesPath, 0o700)
	if err == nil {
		err = os.WriteFile(filesPath+"/"+gangFailedFile, []byte(reason), 0o600)
	}
	if err != nil {
		log.G(ctx).Warningf("Unable to record in %s that its group was not submitted: %v", filesPath, err)
	}
}

// gangFailure returns why the group of the pod with files directory filesPath was
// not submitted, and when that was recorded, if failGangMember recorded it.
func gangFailure(filesPath string) (string, time.Time, bool) {
	name := filesPath + "/" + gangFailedFile
	info, err := os.Stat(name)
	if err != nil {
		return "", time.Time{}, false
	}
	reason, err := os.ReadFile(name) //nolint:gosec // the path is built from the plugin's data root
	if err != nil {
		return "", time.Time{}, false
	}
	return string(reason), info.ModTime(), true
}

// failLostGangMember fails a member /create had buffered when the plugin stopped:
// the buffer is gone, so its group cannot complete.
func (h *SidecarHandler) failLostGangMember(filesPath string) {
	if _, err := os.Stat(filesPath + "/" + gangWaitFile); err != nil {
		return
	}
	log.G(h.Ctx).Warningf("%s: its group was waiting for its pods when the plugin stopped; failing the pod", filesPath)
	failGangMember(h.Ctx, filesPath, "", "the plugin restarted while the group was waiting for its pods")
}

// gangJobLocked returns the job of a gang member already submitted, or "". The
// caller MUST hold h.GangMu.
func (h *SidecarHandler) gangJobLocked(uid string) string {
	if h.JIDs == nil {
		return ""
	}
	if j, ok := (*h.JIDs)[uid]; ok && j.Gang {
		return j.JID
	}
	return ""
}

// bufferGangMember buffers one rendered member of a group that /create receives
// pod by pod and, if this arrival completes the group, submits ONE sbatch for the
// whole group through submitGang, as /createPodGroup does. It returns
// (jid, submitted, cerr):
//   - submitted=false, jid="" : buffered, gang not yet complete -> caller responds
//     200 with an empty PodJID (pod stays Pending until Status sees its JID).
//   - submitted=true,  jid=<gangJID> : gang complete and submitted; caller responds
//     200 with PodJID=jid for THIS pod (siblings reconcile via Status re-poll).
//
// A member the group does not keep has its directories removed here. The
// caller MUST hold h.GangMu, from before it rendered the member, which also
// guards the JIDs writes.
func (h *SidecarHandler) bufferGangMember(ctx context.Context, member *BufferedMember, size int) (string, bool, *createError) {
	gangName := gangNameFromMeta(member.Pod.ObjectMeta)
	key := gangKey(member.Namespace, gangName)

	if h.GangTable == nil {
		h.GangTable = make(map[string]*GangEntry)
	}
	entry, ok := h.GangTable[key]
	if !ok {
		entry = newGangBuffer(gangName, size)
		h.GangTable[key] = entry
		log.G(ctx).Infof("Gang '%s': created buffer, size=%d", key, size)
	}

	// A pod sent again after its group was complete was rendered again without
	// the group's enroot env.
	if _, known := entry.Members[member.PodUID]; known {
		if err := h.writeEnrootEnv(ctx, entry.EnrootEnv, member); err != nil {
			return "", false, submitFailure(err)
		}
	}

	// Idempotency / re-Create safety: if this UID is already buffered, or the gang
	// is already submitted, do not double-count.
	if entry.Submitted {
		// A re-Create of a UID that WAS part of the submitted gang: idempotently
		// re-stamp and report the shared JID. No squeue probe here - the pod
		// belongs to THIS generation whatever state its job is in (Status.go owns
		// the terminal reporting).
		if _, known := entry.Members[member.PodUID]; known {
			if err := stampJID(ctx, h.JIDs, member.PodUID, member.Namespace, entry.JID, member.FilesPath, member.WorkDir); err != nil {
				return "", false, submitFailure(err)
			}
			log.G(ctx).Infof("Gang '%s': already submitted, returning shared JID %s for re-Created member %s", key, entry.JID, member.PodUID)
			return entry.JID, true, nil
		}

		// A pod UID we have NEVER seen arrives for an already-submitted gang. The
		// job runs only the members it was submitted with, so the pod cannot join
		// it; SLURM tells, by the entry's JID, what to do:
		//   - the job is still ALIVE -> refuse with 503, as /createPodGroup does;
		//     the virtual kubelet fails the pod, and a pod its controller creates
		//     once this job is gone starts the group's next one;
		//   - the job is GONE (ran and aged out of the controller - the squeue
		//     probe echoes "Invalid job id") -> the whole workload was deleted and
		//     recreated under the same group name; the entry is STALE. Handing out
		//     the dead JID would pin every new pod Pending forever (seen on a real
		//     site). Drop the entry and buffer this member as the first of a FRESH
		//     generation.
		// The probe costs one squeue round-trip under GangMu, only on this rare
		// path (never on first-generation Creates), which also serializes
		// concurrent new-generation arrivals so exactly one of them rebuilds the
		// entry.
		if !gangJobIsGone(ctx, h.Config, entry.JID) {
			removeMemberDirs(member)
			return "", false, &createError{code: http.StatusServiceUnavailable, err: fmt.Errorf("group %s still runs as job %s, which pod %s is not part of", gangName, entry.JID, member.Pod.Name)}
		}
		log.G(ctx).Warningf("Gang '%s': submitted JID %s is gone from SLURM; dropping the stale entry and starting a fresh generation with pod %s", key, entry.JID, member.PodUID)
		entry = newGangBuffer(gangName, size)
		h.GangTable[key] = entry
	}
	if !entry.Buffering {
		// sbatch ran for this group, but its job was not recorded: the job may run.
		// The entry goes with the /delete of its pods, the last of which cancels
		// the job if sbatch printed its ID.
		if _, known := entry.Members[member.PodUID]; !known {
			removeMemberDirs(member)
		}
		return "", false, &createError{code: http.StatusServiceUnavailable, err: fmt.Errorf("group %s: sbatch ran but its job was not recorded (%d of %d pods not deleted yet)", gangName, len(entry.Members), entry.Size)}
	}

	_, buffered := entry.Members[member.PodUID]
	if size != entry.Size {
		if !buffered {
			removeMemberDirs(member)
		}
		return "", false, &createError{code: http.StatusBadRequest, err: fmt.Errorf("pod %s gives group %s %d pods, its first pod %d", member.Pod.Name, gangName, size, entry.Size)}
	}
	// Written before the pod is acknowledged, for LoadJIDs (failLostGangMember).
	_ = os.Remove(member.FilesPath + "/" + gangFailedFile)
	if err := os.WriteFile(member.FilesPath+"/"+gangWaitFile, nil, 0o600); err != nil {
		if !buffered {
			removeMemberDirs(member)
		}
		return "", false, &createError{code: http.StatusInternalServerError, err: fmt.Errorf("group %s: %w", gangName, err)}
	}
	entry.Members[member.PodUID] = member

	if len(entry.Members) < entry.Size {
		log.G(ctx).Infof("Gang '%s': buffered pod %s (%d/%d), waiting for quorum", key, member.PodUID, len(entry.Members), entry.Size)
		return "", false, nil
	}

	// Quorum reached: this is the last arrival. Submit ONE sbatch for the group.
	log.G(ctx).Infof("Gang '%s': quorum reached (%d/%d), submitting single co-scheduled sbatch", key, len(entry.Members), entry.Size)

	ordered := assignRanks(entry.Members)
	entry.EnrootEnv = gangEnrootEnv(ctx, h.Config.ContainerRuntime, ordered[0].Pod.ObjectMeta)
	var jid string
	err := h.writeEnrootEnv(ctx, entry.EnrootEnv, ordered...)
	if err == nil {
		jid, err = h.submitGang(ctx, entry, ordered)
	}
	if err != nil && !errors.Is(err, errGangSubmitted) {
		// This member's create fails and its controller replaces it; the others stay
		// buffered, so the replacement completes the quorum again instead of making
		// the gang larger than its size.
		delete(entry.Members, member.PodUID)
		removeMemberDirs(member)
		if len(entry.Members) == 0 {
			delete(h.GangTable, key)
		}
		return "", false, submitFailure(err)
	}
	// sbatch ran: from here on the entry goes with the /delete of its pods.
	entry.Buffering = false
	if err != nil {
		return "", false, submitFailure(err)
	}
	return jid, true, nil
}

// errGangSubmitted marks a failure after the gang's sbatch ran: its job may run.
var errGangSubmitted = errors.New("sbatch ran")

// writeEnrootEnv gives the enroot start of every container of each member the
// `--env` arguments env (the head's gangEnrootEnv) and writes the member's job
// script again: /create renders a member when it arrives, before the head may
// have, so without them. A member whose job.sh runs the job script interLink
// sent is left as renderPod leaves it. A nil env (another runtime) writes
// nothing. The caller MUST hold h.GangMu; at quorum it runs before
// produceGangSLURMScript writes the group's job.slurm over the head's.
func (h *SidecarHandler) writeEnrootEnv(ctx context.Context, env []string, members ...*BufferedMember) error {
	if env == nil {
		return nil
	}
	for _, m := range members {
		if m.JobScript {
			continue
		}
		for i := range m.RuntimeCommands {
			m.RuntimeCommands[i].enrootEnv = env
		}
		// Rendering m.RuntimeCommands again relies on produceSLURMScript not changing them.
		if _, err := produceSLURMScript(ctx, h.Config, m.Pod, m.WorkDir, m.Pod.ObjectMeta, m.RuntimeCommands, m.ResourceLimits, m.IsDefaultCPU, m.IsDefaultRAM, m.Flavor); err != nil {
			return fmt.Errorf("pod %s: writing its job script with the group's enroot env: %w", m.PodUID, err)
		}
	}
	return nil
}

// submitGang submits ONE sbatch for the members of entry, ordered by rank, and
// back-fills every member's JID. A failure after sbatch ran wraps
// errGangSubmitted. The caller MUST hold h.GangMu.
func (h *SidecarHandler) submitGang(ctx context.Context, entry *GangEntry, ordered []*BufferedMember) (string, error) {
	scriptPath, err := produceGangSLURMScript(ctx, h.Config, entry, ordered)
	if err != nil {
		return "", err
	}

	out, err := SLURMBatchSubmit(h.Ctx, h.Config, scriptPath)
	if err != nil {
		log.G(ctx).Error("Gang '"+entry.Name+"': sbatch failed: ", err)
		return "", err
	}
	log.G(ctx).Info(out)

	jid, err := parseJIDFromSubmit(out)
	if err != nil {
		return "", fmt.Errorf("gang %s: %w: %w", entry.Name, errGangSubmitted, err)
	}
	entry.JID = jid

	// Back-fill every member: register the shared JID in JIDs and persist the
	// per-pod bookkeeping files so LoadJIDs rehydrates all N on restart. If a
	// member cannot be stamped, none keeps the JID: the entry alone holds the job,
	// and the delete of its last pod cancels it (removeGangMemberOnDelete).
	for i, m := range ordered {
		if err := stampJID(ctx, h.JIDs, m.PodUID, m.Namespace, jid, m.FilesPath, m.WorkDir); err != nil {
			for _, stamped := range ordered[:i] {
				removeJID(stamped.PodUID, h.JIDs)
			}
			return "", fmt.Errorf("gang %s: %w as job %s: %w", entry.Name, errGangSubmitted, jid, err)
		}
	}
	entry.Submitted = true
	log.G(ctx).Infof("Gang '%s': submitted as SLURM job %s (%d nodes)", entry.Name, jid, len(ordered))

	return jid, nil
}

// removeGangMemberOnDelete drops a deleted pod's UID from its gang entry and
// removes the entry once empty. An entry whose job ID no member holds (sbatch
// ran, then the members could not be stamped) cancels that job when it empties.
// Safe to call for non-gang pods (no-op if the UID is not tracked). Takes
// h.GangMu.
func (h *SidecarHandler) removeGangMemberOnDelete(ctx context.Context, uid string) {
	h.GangMu.Lock()
	defer h.GangMu.Unlock()
	if h.GangTable == nil {
		return
	}
	for name, entry := range h.GangTable {
		if _, ok := entry.Members[uid]; ok {
			delete(entry.Members, uid)
			log.G(ctx).Infof("Gang '%s': removed member %s on delete (%d remaining)", name, uid, len(entry.Members))
			if len(entry.Members) == 0 && !entry.Submitted && entry.JID != "" {
				if err := scancelJob(ctx, h.Config, entry.JID); err != nil {
					log.G(ctx).Errorf("Gang '%s': could not cancel job %s: %v", name, entry.JID, err)
				}
			}
		}
		if len(entry.Members) == 0 {
			delete(h.GangTable, name)
			log.G(ctx).Infof("Gang '%s': entry dropped (empty)", name)
		}
	}
}

// sweepGangsLocked abandons any group /create has buffered for longer than the
// configured timeout: it fails every buffered member (failGangMember) and drops
// the entry. A group whose sbatch ran is never swept: it goes with the /delete of its
// pods. Caller MUST hold h.GangMu.
func (h *SidecarHandler) sweepGangsLocked(ctx context.Context) {
	if h.GangTable == nil {
		return
	}
	timeout := gangGuaranteeTimeout(h.Config)
	for name, entry := range h.GangTable {
		if !entry.Buffering || time.Since(entry.CreatedAt) <= timeout {
			continue
		}
		log.G(ctx).Warningf("Gang '%s' timed out %d/%d after %s; abandoning buffered members", name, len(entry.Members), entry.Size, timeout)
		reason := fmt.Sprintf("group %s got %d of its %d pods within %s", entry.Name, len(entry.Members), entry.Size, timeout)
		for _, m := range entry.Members {
			failGangMember(ctx, m.FilesPath, m.WorkDir, reason)
		}
		delete(h.GangTable, name)
	}
}

// StartGangSweeper launches a background goroutine that periodically abandons
// timed-out incomplete gangs. Started from main.go only when gang scheduling is
// enabled. It exits when ctx is cancelled.
func (h *SidecarHandler) StartGangSweeper(ctx context.Context) {
	timeout := gangGuaranteeTimeout(h.Config)
	// Sweep a few times per timeout window; never faster than every 30s.
	interval := timeout / 4
	if interval < 30*time.Second {
		interval = 30 * time.Second
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		log.G(ctx).Infof("Gang sweeper started (timeout=%s, interval=%s)", timeout, interval)
		for {
			select {
			case <-ctx.Done():
				log.G(ctx).Info("Gang sweeper stopping")
				return
			case <-ticker.C:
				h.GangMu.Lock()
				h.sweepGangsLocked(ctx)
				h.GangMu.Unlock()
			}
		}
	}()
}

// parseJIDFromSubmit extracts the numeric SLURM job ID from sbatch output.
// Mirrors the regex in handleJidAndPodUid.
func parseJIDFromSubmit(output string) (string, error) {
	m := jidSubmitRe.FindStringSubmatch(output)
	if len(m) < 2 {
		return "", fmt.Errorf("could not parse SLURM job ID from sbatch output %q", output)
	}
	return m[1], nil
}

// gangMemberFromCreate packages the data Create.go already rendered for one pod
// into a BufferedMember. The caller sets its Rank and Role.
func gangMemberFromCreate(
	pod v1.Pod,
	filesPath string,
	workDir string,
	runtimeCommands []ContainerCommand,
	resourceLimits ResourceLimits,
	isDefaultCPU bool,
	isDefaultRAM bool,
	flavor *FlavorResolution,
) *BufferedMember {
	return &BufferedMember{
		PodUID:          string(pod.UID),
		Namespace:       pod.Namespace,
		FilesPath:       filesPath,
		WorkDir:         workDir,
		Pod:             pod,
		RuntimeCommands: runtimeCommands,
		ResourceLimits:  resourceLimits,
		IsDefaultCPU:    isDefaultCPU,
		IsDefaultRAM:    isDefaultRAM,
		Flavor:          flavor,
	}
}
