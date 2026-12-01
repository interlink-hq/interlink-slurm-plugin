package slurm

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"al.essio.dev/pkg/shellescape"
	exec2 "github.com/alexellis/go-execute/pkg/v1"
	"github.com/containerd/containerd/log"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	commonIL "github.com/interlink-hq/interlink/pkg/interlink"

	"go.opentelemetry.io/otel/attribute"
	trace "go.opentelemetry.io/otel/trace"
)

type SidecarHandler struct {
	Config SlurmConfig
	JIDs   *map[string]*JidStruct
	Ctx    context.Context

	// Gang scheduling. GangTable holds the pod groups submitted as a single
	// sbatch for the whole group, keyed by the group's name.
	//
	// GangMu serializes gang-scheduling operations against each other: gang-Create
	// vs gang-Create (submission of a group) and gang-Create vs Delete
	// (the refcount/last-holder decision). It does NOT make the JIDs map fully
	// race-free: JIDs is also written by the pre-existing lockless writers in
	// Status.go (StartTime/EndTime updates) and by the single-pod
	// handleJidAndPodUid, neither of which takes GangMu. That pre-existing map
	// raciness predates this change and is out of scope here; GangMu only ensures
	// the gang code's own reads/writes and its scancel decision are consistent
	// with one another.
	GangTable map[string]*GangEntry
	GangMu    sync.Mutex
}

var (
	prefix string
	// jidSubmitRe extracts the numeric SLURM job ID from sbatch output. Shared by
	// handleJidAndPodUid (single-pod) and parseJIDFromSubmit (gang).
	jidSubmitRe = regexp.MustCompile(`Submitted batch job (?P<jid>\d+)`)
)

type JidStruct struct {
	PodUID       string    `json:"PodUID"`
	PodNamespace string    `json:"PodNamespace"`
	JID          string    `json:"JID"`
	StartTime    time.Time `json:"StartTime"`
	EndTime      time.Time `json:"EndTime"`
	WorkDir      string    `json:"WorkDir"`
	// Gang is true when this pod is a member of a co-scheduled gang (several
	// pods sharing one SLURM job ID). It is set at back-fill time (stampJID) and
	// rehydrated at startup by LoadJIDs from the per-pod gang.marker file, so it
	// survives a plugin restart. It is used ONLY by the gang-only status
	// divergence in Status.go; single-pod jobs leave it false and keep their
	// exact previous status behaviour.
	Gang bool `json:"Gang"`
}

// isValidWorkDir reports whether workDir is safe to use as a filesystem path.
// It must be absolute and must not contain any ".." path elements.
func isValidWorkDir(workDir string) bool {
	if !filepath.IsAbs(workDir) {
		return false
	}
	for _, elem := range strings.Split(workDir, string(filepath.Separator)) {
		if elem == ".." {
			return false
		}
	}
	return true
}

// getJobWorkDir returns the job working directory for a pod.
// If the annotation "slurm-job.vk.io/job-workdir" is set, it is used as the
// base directory and the full path is "<annotation>/<namespace>-<podUID>".
// Otherwise the default path "<DataRootFolder><namespace>-<podUID>" is returned.
// The annotation value must be an absolute path without traversal components;
// an invalid value is silently ignored and the default is used instead.
func getJobWorkDir(config SlurmConfig, annotations map[string]string, namespace, podUID string) string {
	if customBase, ok := annotations["slurm-job.vk.io/job-workdir"]; ok && customBase != "" {
		// Reject paths that contain path traversal components before cleaning.
		for _, elem := range strings.Split(customBase, string(filepath.Separator)) {
			if elem == ".." {
				return config.DataRootFolder + namespace + "-" + podUID
			}
		}
		clean := filepath.Clean(customBase)
		if filepath.IsAbs(clean) {
			return filepath.Join(clean, namespace+"-"+podUID)
		}
	}
	return config.DataRootFolder + namespace + "-" + podUID
}

type ResourceLimits struct {
	CPU    int64
	Memory int64
}

// FlavorResolution holds the resolved flavor information
type FlavorResolution struct {
	FlavorName    string
	CPUDefault    int64
	MemoryDefault int64  // in bytes
	UID           *int64 // Optional User ID for this flavor
	SlurmFlags    []string
}

func extractHeredoc(content, marker string) (string, error) {
	// Find the start of the heredoc
	startPattern := fmt.Sprintf("cat <<'%s'", marker)
	startIdx := strings.Index(content, startPattern)
	if startIdx == -1 {
		return "", fmt.Errorf("heredoc start marker not found")
	}

	// Find the line after the cat command (start of actual content)
	contentStart := strings.Index(content[startIdx:], "\n")
	if contentStart == -1 {
		return "", fmt.Errorf("invalid heredoc format")
	}
	contentStart += startIdx + 1

	// Find the end marker
	endMarker := "\n" + marker
	endIdx := strings.Index(content[contentStart:], endMarker)
	if endIdx == -1 {
		return "", fmt.Errorf("heredoc end marker not found")
	}

	// Extract the content between start and end markers
	return content[contentStart : contentStart+endIdx], nil
}

func removeHeredoc(content, marker string) string {
	// Find the start of the heredoc
	startPattern := fmt.Sprintf("cat <<'%s'", marker)
	startIdx := strings.Index(content, startPattern)
	if startIdx == -1 {
		return content // No heredoc found, return as-is
	}

	// Find the line after the cat command (start of actual content)
	contentStart := strings.Index(content[startIdx:], "\n")
	if contentStart == -1 {
		return content // Invalid heredoc format
	}
	contentStart += startIdx + 1

	// Find the end marker
	endMarker := "\n" + marker
	endIdx := strings.Index(content[contentStart:], endMarker)
	if endIdx == -1 {
		return content // Heredoc end marker not found
	}

	// Calculate the actual end position (after the end marker)
	heredocEnd := contentStart + endIdx + len(endMarker)

	// Skip trailing newline if present
	if heredocEnd < len(content) && content[heredocEnd] == '\n' {
		heredocEnd++
	}

	// Remove the heredoc block and return
	return content[:startIdx] + content[heredocEnd:]
}

// stringToHex encodes the provided str string into a hex string and removes all trailing redundant zeroes to keep the output more compact
func stringToHex(str string) string {
	var buffer bytes.Buffer
	for _, char := range str {
		err := binary.Write(&buffer, binary.LittleEndian, char)
		if err != nil {
			fmt.Println("Error converting character:", err)
			return ""
		}
	}

	hexString := hex.EncodeToString(buffer.Bytes())
	hexBytes := []byte(hexString)
	var hexReturn string
	for i := 0; i < len(hexBytes); i += 2 {
		if hexBytes[i] != 48 && hexBytes[i+1] != 48 {
			hexReturn += string(hexBytes[i]) + string(hexBytes[i+1])
		}
	}
	return hexReturn
}

// parsingTimeFromString parses time from a string and returns it into a variable of type time.Time.
// The format time can be specified in the 3rd argument.
func parsingTimeFromString(Ctx context.Context, stringTime string, timestampFormat string) (time.Time, error) {
	parts := strings.Fields(stringTime)
	if len(parts) != 4 {
		err := errors.New("invalid timestamp format")
		log.G(Ctx).Error(err)
		return time.Time{}, err
	}

	parsedTime, err := time.Parse(timestampFormat, stringTime)
	if err != nil {
		log.G(Ctx).Error(err)
		return time.Time{}, err
	}

	return parsedTime, nil
}

// parseMemoryString converts memory string formats (e.g., "16G", "32000M", "1024") to bytes
func parseMemoryString(memStr string) (int64, error) {
	if memStr == "" {
		return 0, nil
	}

	memStr = strings.TrimSpace(strings.ToUpper(memStr))

	// Check for suffix
	if strings.HasSuffix(memStr, "G") || strings.HasSuffix(memStr, "GB") {
		numStr := strings.TrimSuffix(strings.TrimSuffix(memStr, "B"), "G")
		val, err := strconv.ParseInt(numStr, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("invalid memory format %s: %w", memStr, err)
		}
		return val * 1024 * 1024 * 1024, nil
	} else if strings.HasSuffix(memStr, "M") || strings.HasSuffix(memStr, "MB") {
		numStr := strings.TrimSuffix(strings.TrimSuffix(memStr, "B"), "M")
		val, err := strconv.ParseInt(numStr, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("invalid memory format %s: %w", memStr, err)
		}
		return val * 1024 * 1024, nil
	} else if strings.HasSuffix(memStr, "K") || strings.HasSuffix(memStr, "KB") {
		numStr := strings.TrimSuffix(strings.TrimSuffix(memStr, "B"), "K")
		val, err := strconv.ParseInt(numStr, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("invalid memory format %s: %w", memStr, err)
		}
		return val * 1024, nil
	}

	// No suffix, assume bytes
	val, err := strconv.ParseInt(memStr, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid memory format %s: %w", memStr, err)
	}
	return val, nil
}

// detectGPUResources checks if the pod requests GPU resources and returns the GPU count
func detectGPUResources(Ctx context.Context, containers []v1.Container) int64 {
	var totalGPUs int64 = 0

	for _, container := range containers {
		// Check for nvidia.com/gpu
		if gpuLimit, ok := container.Resources.Limits["nvidia.com/gpu"]; ok {
			gpuCount := gpuLimit.Value()
			if gpuCount > 0 {
				log.G(Ctx).Infof("Detected %d NVIDIA GPU(s) requested in container %s", gpuCount, container.Name)
				totalGPUs += gpuCount
			}
		}

		// Check for amd.com/gpu
		if gpuLimit, ok := container.Resources.Limits["amd.com/gpu"]; ok {
			gpuCount := gpuLimit.Value()
			if gpuCount > 0 {
				log.G(Ctx).Infof("Detected %d AMD GPU(s) requested in container %s", gpuCount, container.Name)
				totalGPUs += gpuCount
			}
		}
	}

	return totalGPUs
}

// extractGPUCountFromFlags extracts GPU count from SLURM flags like --gres=gpu:2
func extractGPUCountFromFlags(flags []string) int64 {
	gresPattern := regexp.MustCompile(`--gres=gpu:(\d+)`)
	for _, flag := range flags {
		matches := gresPattern.FindStringSubmatch(flag)
		if len(matches) > 1 {
			if count, err := strconv.ParseInt(matches[1], 10, 64); err == nil {
				return count
			}
		}
	}
	return 0
}

// hasGPUInFlags checks if any SLURM flag contains GPU-related configuration
func hasGPUInFlags(flags []string) bool {
	for _, flag := range flags {
		if strings.Contains(flag, "--gres=gpu") || strings.Contains(flag, "gpu") {
			return true
		}
	}
	return false
}

// gpuRequestFlagKeys are the SLURM flags that request GPUs on their own, i.e.
// without going through --gres. Short aliases (-G) are normalised by slurmFlagKey.
var gpuRequestFlagKeys = map[string]bool{
	"--gpus":             true,
	"--gpus-per-node":    true,
	"--gpus-per-socket":  true,
	"--gpus-per-task":    true,
	"--ntasks-per-gpu":   true,
	"--gpus-per-account": true,
}

// declaresGPUs reports whether a SLURM flag already asks for GPUs. A --gres flag
// only counts when it actually mentions the gpu resource, since --gres is also
// used for unrelated generic resources (e.g. --gres=lscratch:10).
func declaresGPUs(flag string) bool {
	key := slurmFlagKey(flag)
	if gpuRequestFlagKeys[key] {
		return true
	}
	if key == "--gres" {
		return strings.Contains(strings.ToLower(slurmFlagValue(flag)), "gpu")
	}
	return false
}

// slurmFlagValue returns the value of a flag written either as "--flag=value" or
// as "--flag value". It returns an empty string for flags without a value.
func slurmFlagValue(flag string) string {
	parts := splitShellWords(strings.TrimSpace(flag))
	if len(parts) == 0 {
		return ""
	}

	if _, inlineValue, found := strings.Cut(parts[0], "="); found {
		parts[0] = inlineValue
	} else {
		parts = parts[1:]
	}

	return strings.TrimSpace(strings.Join(parts, " "))
}

var slurmFlagAliases = map[string]string{
	"-A": "--account",
	"-C": "--constraint",
	"-D": "--chdir",
	"-G": "--gpus",
	"-J": "--job-name",
	"-N": "--nodes",
	"-c": "--cpus-per-task",
	"-n": "--ntasks",
	"-o": "--output",
	"-p": "--partition",
	"-t": "--time",
	"-w": "--nodelist",
}

func splitShellWords(input string) []string {
	var (
		tokens       []string
		currentToken strings.Builder
		inSingle     bool
		inDouble     bool
		escaping     bool
		tokenStarted bool
	)

	flushToken := func() {
		if tokenStarted {
			tokens = append(tokens, currentToken.String())
			currentToken.Reset()
			tokenStarted = false
		}
	}

	for _, r := range input {
		switch {
		case escaping:
			currentToken.WriteRune(r)
			escaping = false
			tokenStarted = true
		case r == '\\' && !inSingle:
			escaping = true
			tokenStarted = true
		case r == '\'' && !inDouble:
			inSingle = !inSingle
			tokenStarted = true
		case r == '"' && !inSingle:
			inDouble = !inDouble
			tokenStarted = true
		case unicode.IsSpace(r) && !inSingle && !inDouble:
			flushToken()
		default:
			currentToken.WriteRune(r)
			tokenStarted = true
		}
	}

	if escaping {
		currentToken.WriteRune('\\')
	}
	flushToken()

	return tokens
}

func splitSlurmFlags(input string) []string {
	tokens := splitShellWords(input)
	flags := make([]string, 0, len(tokens))

	for i := 0; i < len(tokens); i++ {
		token := strings.TrimSpace(tokens[i])
		if token == "" {
			continue
		}

		if !strings.HasPrefix(token, "-") {
			flags = append(flags, token)
			continue
		}

		flagParts := []string{token}
		for i+1 < len(tokens) && !strings.HasPrefix(tokens[i+1], "-") {
			flagParts = append(flagParts, tokens[i+1])
			i++
		}

		flags = append(flags, strings.Join(flagParts, " "))
	}

	return flags
}

func slurmFlagKey(flag string) string {
	parts := splitShellWords(strings.TrimSpace(flag))
	if len(parts) == 0 {
		return ""
	}

	key := parts[0]
	if strings.Contains(key, "=") {
		key = strings.SplitN(key, "=", 2)[0]
	}

	if alias, ok := slurmFlagAliases[key]; ok {
		return alias
	}

	return key
}

// deduplicateSlurmFlags removes duplicate SLURM flags, keeping the last occurrence
// This implements proper priority: later flags override earlier ones
func deduplicateSlurmFlags(flags []string) []string {
	// Map to track flag keys and their last values
	flagMap := make(map[string]string)
	var order []string // Track order of first appearance

	for _, flag := range flags {
		flag = strings.TrimSpace(flag)
		if flag == "" {
			continue
		}

		key := slurmFlagKey(flag)
		if key == "" {
			continue
		}

		// If we haven't seen this key before, track its order
		if _, exists := flagMap[key]; !exists {
			order = append(order, key)
		}

		// Update the value (later occurrences override earlier ones)
		flagMap[key] = flag
	}

	// Rebuild the slice in original order with deduplicated values
	result := make([]string, 0, len(order))
	for _, key := range order {
		result = append(result, flagMap[key])
	}

	return result
}

// resolveFlavor determines which flavor to use based on annotations, GPU detection, and default flavor
func resolveFlavor(Ctx context.Context, config SlurmConfig, metadata metav1.ObjectMeta, containers []v1.Container) (*FlavorResolution, error) {
	// No flavors configured, return nil
	if len(config.Flavors) == 0 {
		return nil, nil
	}

	var selectedFlavor *FlavorConfig
	var flavorName string

	// Priority 1: Check for explicit flavor annotation
	if annotationFlavor, ok := metadata.Annotations["slurm-job.vk.io/flavor"]; ok {
		if flavor, exists := config.Flavors[annotationFlavor]; exists {
			flavorCopy := flavor
			selectedFlavor = &flavorCopy
			flavorName = annotationFlavor
			log.G(Ctx).Infof("Using flavor '%s' from annotation", flavorName)
		} else {
			log.G(Ctx).Warningf("Flavor '%s' specified in annotation not found, falling back to auto-detection", annotationFlavor)
		}
	}

	// Priority 2: Auto-detect GPU and select GPU flavor
	if selectedFlavor == nil {
		gpuCount := detectGPUResources(Ctx, containers)
		if gpuCount > 0 {
			log.G(Ctx).Infof("Detected %d GPU(s) requested, searching for matching flavor", gpuCount)

			// Find best matching GPU flavor
			// Priority: exact GPU count match > any GPU flavor > name contains "gpu"
			var exactMatchFlavor *FlavorConfig
			var exactMatchName string
			var anyGPUFlavor *FlavorConfig
			var anyGPUName string

			for name, flavor := range config.Flavors {
				if !hasGPUInFlags(flavor.SlurmFlags) && !strings.Contains(strings.ToLower(name), "gpu") {
					continue
				}

				flavorGPUCount := extractGPUCountFromFlags(flavor.SlurmFlags)
				if flavorGPUCount == gpuCount {
					// Exact match - prefer this
					flavorCopy := flavor
					exactMatchFlavor = &flavorCopy
					exactMatchName = name
					break
				} else if hasGPUInFlags(flavor.SlurmFlags) && anyGPUFlavor == nil {
					// Any GPU flavor - use as fallback
					flavorCopy := flavor
					anyGPUFlavor = &flavorCopy
					anyGPUName = name
				}
			}

			if exactMatchFlavor != nil {
				selectedFlavor = exactMatchFlavor
				flavorName = exactMatchName
				log.G(Ctx).Infof("Auto-detected GPU resources, using exact match flavor '%s' with %d GPU(s)", flavorName, gpuCount)
			} else if anyGPUFlavor != nil {
				selectedFlavor = anyGPUFlavor
				flavorName = anyGPUName
				log.G(Ctx).Infof("Auto-detected GPU resources, using GPU flavor '%s' (no exact GPU count match found)", flavorName)
			} else {
				log.G(Ctx).Warningf("GPU resources detected but no GPU flavor found, falling back to default")
			}
		}
	}

	// Priority 3: Use default flavor
	if selectedFlavor == nil && config.DefaultFlavor != "" {
		if flavor, exists := config.Flavors[config.DefaultFlavor]; exists {
			flavorCopy := flavor
			selectedFlavor = &flavorCopy
			flavorName = config.DefaultFlavor
			log.G(Ctx).Infof("Using default flavor '%s'", flavorName)
		}
	}

	// No flavor selected
	if selectedFlavor == nil {
		return nil, nil
	}

	// Parse memory default
	memoryBytes, err := parseMemoryString(selectedFlavor.MemoryDefault)
	if err != nil {
		return nil, fmt.Errorf("failed to parse memory for flavor %s: %w", flavorName, err)
	}

	return &FlavorResolution{
		FlavorName:    flavorName,
		CPUDefault:    selectedFlavor.CPUDefault,
		MemoryDefault: memoryBytes,
		UID:           selectedFlavor.UID,
		SlurmFlags:    selectedFlavor.SlurmFlags,
	}, nil
}

// normalizeVolumeFileContent converts a volume file string value to bytes, normalizing
// literal backslash-n escape sequences (\n) to actual newline characters when the
// string contains no real newlines. This handles a common misconfiguration where the
// VK config has KubernetesApiCaCrt (or any PEM-like field) stored in unquoted YAML
// without a block scalar (|), so the YAML parser never processes the \n escape.
// The normalization is safe because:
//   - If the string already contains real newlines, no change is made (correct YAML).
//   - If the string contains only \n literals (no real newlines), all \n are replaced
//     with real newlines. Legitimate content that intentionally contains \n without
//     real newlines and should NOT be unescaped is extremely unusual in Kubernetes
//     volume file values (all known cases are text or PEM certificates).
func normalizeVolumeFileContent(s string) []byte {
	// If there are already real newlines, or no literal \n sequences, return as-is.
	if !strings.Contains(s, `\n`) || strings.ContainsRune(s, '\n') {
		return []byte(s)
	}
	// The string has literal \n but no real newlines: unescape.
	return []byte(strings.ReplaceAll(s, `\n`, "\n"))
}

// CreateDirectories is just a function to be sure directories exists at runtime
func (h *SidecarHandler) CreateDirectories() error {
	path := h.Config.DataRootFolder
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			err = os.MkdirAll(path, os.ModePerm)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// LoadJIDs loads Job IDs into the main JIDs struct from files in the root folder.
// It's useful went down and needed to be restarded, but there were jobs running, for example.
// Return only error in case of failure
func (h *SidecarHandler) LoadJIDs() error {
	path := h.Config.DataRootFolder

	dir, err := os.Open(path)
	if err != nil {
		log.G(h.Ctx).Error(err)
		return err
	}
	defer dir.Close()

	entries, err := dir.ReadDir(0)
	if err != nil {
		log.G(h.Ctx).Error(err)
		return err
	}

	for _, entry := range entries {
		if entry.IsDir() {
			var podNamespace []byte
			var podUID []byte
			StartedAt := time.Time{}
			FinishedAt := time.Time{}

			JID, err := os.ReadFile(path + entry.Name() + "/" + "JobID.jid")
			if err != nil {
				log.G(h.Ctx).Debug(err)
				h.failLostGangMember(path + entry.Name())
				continue
			} else {
				podUID, err = os.ReadFile(path + entry.Name() + "/" + "PodUID.uid")
				if err != nil {
					log.G(h.Ctx).Debug(err)
					continue
				} else {
					podNamespace, err = os.ReadFile(path + entry.Name() + "/" + "PodNamespace.ns")
					if err != nil {
						log.G(h.Ctx).Debug(err)
						continue
					}
				}

				StartedAtString, err := os.ReadFile(path + entry.Name() + "/" + "StartedAt.time")
				if err != nil {
					log.G(h.Ctx).Debug(err)
				} else {
					StartedAt, err = parsingTimeFromString(h.Ctx, string(StartedAtString), "2006-01-02 15:04:05.999999999 -0700 MST")
					if err != nil {
						log.G(h.Ctx).Debug(err)
					}
				}
			}

			FinishedAtString, err := os.ReadFile(path + entry.Name() + "/" + "FinishedAt.time")
			if err != nil {
				log.G(h.Ctx).Debug(err)
			} else {
				FinishedAt, err = parsingTimeFromString(h.Ctx, string(FinishedAtString), "2006-01-02 15:04:05.999999999 -0700 MST")
				if err != nil {
					log.G(h.Ctx).Debug(err)
				}
			}
			// Rehydrate the gang flag from the per-pod gang.marker written by
			// stampJID, so gang members recovered after a restart still get the
			// gang-only per-rank status divergence. Absent marker => single-pod
			// (Gang=false), behaviour unchanged.
			isGang := false
			if _, err := os.Stat(path + entry.Name() + "/" + gangMarkerFile); err == nil {
				isGang = true
			}

			JIDEntry := JidStruct{PodUID: string(podUID), PodNamespace: string(podNamespace), JID: string(JID), StartTime: StartedAt, EndTime: FinishedAt, Gang: isGang}
			workDirBytes, err := os.ReadFile(path + entry.Name() + "/" + "WorkDir.path")
			if err == nil && len(workDirBytes) > 0 {
				workDir := strings.TrimSpace(string(workDirBytes))
				if workDir != "" && isValidWorkDir(workDir) {
					JIDEntry.WorkDir = workDir
				} else if workDir != "" {
					log.G(h.Ctx).Warn("LoadJIDs: discarding invalid WorkDir.path value: ", workDir)
				}
			}
			(*h.JIDs)[string(podUID)] = &JIDEntry
		}
	}

	return nil
}

// enroot reads the image's /etc/environment before it performs any mount, so an env
// file mounted there is never loaded, and it starts the container without the host
// environment. Every enroot container with Env or EnvFrom instead gets an enroot
// configuration script (--conf) whose environ() prints the lines enroot adds to the
// container's environment: the pod's own variables, and nothing of the host's
// environment. The quoted here-document keeps the pod's values literal, and no line can
// end it because every line holds a "=".
//
// enroot formats that environment twice (common::envfmt, runtime.sh _do_environ and
// again after the hooks in _do_hooks), and each pass removes a pair of quotes around a
// value. Every value is printed inside a pair of single quotes, and one that starts with a
// quote or a backslash inside two, so the second pass cannot strip the value's own quotes
// whatever it counts as a trailing space: the hooks, which read the file between the two
// passes (NVIDIA_*, MELLANOX_*), see plain values unchanged.
const (
	enrootEnvConfHead = "environ() {\n  cat <<'INTERLINK_ENV'\n"
	enrootEnvConfTail = "INTERLINK_ENV\n}\n"
)

// enrootEnvName is the variable name enroot accepts; it drops any other line.
var enrootEnvName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// enrootQuotedValue is a value whose own quotes the second common::envfmt pass could strip.
var enrootQuotedValue = regexp.MustCompile(`^["'\\]`)

// envFileLine renders one variable for the runtime's env file, or reports false when
// the runtime cannot carry it.
func envFileLine(Ctx context.Context, runtime, container, name, value string) (string, bool) {
	if runtime == "enroot" {
		// enroot's environment file holds one variable per line.
		if !enrootEnvName.MatchString(name) || strings.Contains(value, "\n") {
			log.G(Ctx).Warning("-- enroot cannot pass env var " + name + " of container " + container + ": invalid name or a newline in the value; skipped")
			return "", false
		}
		quote := "'"
		if enrootQuotedValue.MatchString(value) {
			quote = "''"
		}
		return name + "=" + quote + value + quote, true
	}
	// The environment variable values can contains all sort of simple/double quote and space and any arbitrary values.
	// singularity reads the env-file and parse it like a shell string, so shellescape will escape any quote properly.
	return name + "=" + shellescape.Quote(value), true
}

// enrootConfOption returns the first -c or --conf in options, or "".
func enrootConfOption(options ...string) string {
	for _, o := range options {
		for _, word := range splitShellWords(o) {
			if word == "-c" || word == "--conf" || strings.HasPrefix(word, "--conf=") {
				return word
			}
		}
	}
	return ""
}

func createEnvFile(Ctx context.Context, config SlurmConfig, podData commonIL.RetrievedPodData, container v1.Container, workDir string) ([]string, []string, error) {
	envs := []string{}
	// For debugging purpose only
	envs_data := []string{}

	envfilePath := workDir + "/" + container.Name + "_envfile.properties"
	log.G(Ctx).Info("-- Appending envs using envfile " + envfilePath)

	switch config.ContainerRuntime {
	case "singularity":
		envs = append(envs, "--env-file")
		envs = append(envs, envfilePath)
	case "enroot":
		envs = append(envs, "--conf", envfilePath)
		if word := enrootConfOption(strings.Join(config.EnrootDefaultOptions, " "), podData.Pod.Annotations["slurm-job.vk.io/enroot-options"]); word != "" {
			log.G(Ctx).Warning("-- Ignoring enroot option " + word + " for container " + container.Name + ": enroot runs only the last --conf, the plugin's, which carries the pod's env")
		}
	}

	envfile, err := os.Create(envfilePath)
	if err != nil {
		log.G(Ctx).Error(err)
		return nil, nil, err
	}
	defer envfile.Close()

	if config.ContainerRuntime == "enroot" {
		if _, err := envfile.WriteString(enrootEnvConfHead); err != nil {
			log.G(Ctx).Error(err)
			return nil, nil, err
		}
	}

	// Handle envFrom: inject all key-value pairs from referenced Secrets and ConfigMaps.
	retrievedContainer, err := getRetrievedContainer(&podData, container.Name)
	if err != nil {
		log.G(Ctx).Warning("-- Could not find retrieved container for envFrom resolution: ", err)
	} else {
		for _, envFrom := range container.EnvFrom {
			prefix := envFrom.Prefix

			if envFrom.SecretRef != nil {
				secret, err := getRetrievedSecret(retrievedContainer, envFrom.SecretRef.Name, container.Name, podData.Pod.Name)
				if err != nil {
					if envFrom.SecretRef.Optional != nil && *envFrom.SecretRef.Optional {
						log.G(Ctx).Warning("-- Optional secret not found for envFrom: ", envFrom.SecretRef.Name)
						continue
					}
					log.G(Ctx).Error(err)
					return nil, nil, err
				}
				for k, v := range secret.Data {
					tmp, ok := envFileLine(Ctx, config.ContainerRuntime, container.Name, prefix+k, string(v))
					if !ok {
						continue
					}
					envs_data = append(envs_data, tmp)
					_, err := envfile.WriteString(tmp + "\n")
					if err != nil {
						log.G(Ctx).Error(err)
						return nil, nil, err
					}
					log.G(Ctx).Debug("---- Written envfile from secret " + envFrom.SecretRef.Name + " key " + k)
				}
			}

			if envFrom.ConfigMapRef != nil {
				configMap, err := getRetrievedConfigMap(retrievedContainer, envFrom.ConfigMapRef.Name, container.Name, podData.Pod.Name)
				if err != nil {
					if envFrom.ConfigMapRef.Optional != nil && *envFrom.ConfigMapRef.Optional {
						log.G(Ctx).Warning("-- Optional configMap not found for envFrom: ", envFrom.ConfigMapRef.Name)
						continue
					}
					log.G(Ctx).Error(err)
					return nil, nil, err
				}
				for k, v := range configMap.Data {
					tmp, ok := envFileLine(Ctx, config.ContainerRuntime, container.Name, prefix+k, v)
					if !ok {
						continue
					}
					envs_data = append(envs_data, tmp)
					_, err := envfile.WriteString(tmp + "\n")
					if err != nil {
						log.G(Ctx).Error(err)
						return nil, nil, err
					}
					log.G(Ctx).Debug("---- Written envfile from configMap " + envFrom.ConfigMapRef.Name + " key " + k)
				}
			}
		}
	}

	// env goes after envFrom: both runtimes keep the last value of a name, and env takes precedence.
	for _, envVar := range container.Env {
		tmp, ok := envFileLine(Ctx, config.ContainerRuntime, container.Name, envVar.Name, envVar.Value)
		if !ok {
			continue
		}

		envs_data = append(envs_data, tmp)

		_, err := envfile.WriteString(tmp + "\n")
		if err != nil {
			log.G(Ctx).Error(err)
			return nil, nil, err
		} else {
			log.G(Ctx).Debug("---- Written envfile file " + envfilePath + " line " + tmp)
		}
	}

	if config.ContainerRuntime == "enroot" {
		if _, err := envfile.WriteString(enrootEnvConfTail); err != nil {
			log.G(Ctx).Error(err)
			return nil, nil, err
		}
	}

	// All env variables are written, we flush it now.
	err = envfile.Sync()
	if err != nil {
		log.G(Ctx).Error(err)
		return nil, nil, err
	}

	// Calling Close() in case of error. If not error, the defer will close it again but it should be idempotent.
	envfile.Close()

	return envs, envs_data, nil
}

// prepareEnvs reads all Environment variables from a container and append them to a envfile.properties. The values are sh-escaped.
// It returns the slice containing, if there are Environment variables, the arguments for envfile and its path, or else an empty array.
func prepareEnvs(Ctx context.Context, config SlurmConfig, podData commonIL.RetrievedPodData, container v1.Container, workDir string) []string {
	start := time.Now().UnixMicro()
	span := trace.SpanFromContext(Ctx)
	span.AddEvent("Preparing ENVs for container " + container.Name)
	var envs []string = []string{}
	// For debugging purpose only
	envs_data := []string{}
	var err error

	if len(container.Env) > 0 || len(container.EnvFrom) > 0 {
		envs, envs_data, err = createEnvFile(Ctx, config, podData, container, workDir)
		if err != nil {
			log.G(Ctx).Error(err)
			return nil
		}
	}

	duration := time.Now().UnixMicro() - start
	span.AddEvent("Prepared ENVs for container "+container.Name, trace.WithAttributes(
		attribute.String("prepareenvs.container.name", container.Name),
		attribute.Int64("prepareenvs.duration", duration),
		attribute.StringSlice("prepareenvs.container.envs", envs),
		attribute.StringSlice("prepareenvs.container.envs_data", envs_data)))

	return envs
}

func getRetrievedContainer(podData *commonIL.RetrievedPodData, containerName string) (*commonIL.RetrievedContainer, error) {
	for _, container := range podData.Containers {
		if container.Name == containerName {
			return &container, nil
		}
	}
	return nil, fmt.Errorf("could not find retrieved container for %s in pod %s", containerName, podData.Pod.Name)
}

func getRetrievedConfigMap(retrievedContainer *commonIL.RetrievedContainer, configMapName string, containerName string, podName string) (*v1.ConfigMap, error) {
	for _, configMap := range retrievedContainer.ConfigMaps {
		if configMap.Name == configMapName {
			return &configMap, nil
		}
	}
	return nil, fmt.Errorf("could not find configMap %s in container %s in pod %s", configMapName, containerName, podName)
}

func getRetrievedProjectedVolumeMap(retrievedContainer *commonIL.RetrievedContainer, projectedVolumeMapName string, containerName string, podName string) (*v1.ConfigMap, error) {
	for _, retrievedProjectedVolumeMap := range retrievedContainer.ProjectedVolumeMaps {
		if retrievedProjectedVolumeMap.Name == projectedVolumeMapName {
			return &retrievedProjectedVolumeMap, nil
		}
	}
	// This should not happen, either this is an error or the flag DisableProjectedVolumes is true in VK. Building context for log.
	return nil, nil
}

func getRetrievedSecret(retrievedContainer *commonIL.RetrievedContainer, secretName string, containerName string, podName string) (*v1.Secret, error) {
	for _, retrievedSecret := range retrievedContainer.Secrets {
		if retrievedSecret.Name == secretName {
			return &retrievedSecret, nil
		}
	}
	return nil, fmt.Errorf("could not find secret %s in container %s in pod %s", secretName, containerName, podName)
}

func getPodVolume(pod *v1.Pod, volumeName string) (*v1.Volume, error) {
	for _, vol := range pod.Spec.Volumes {
		if vol.Name == volumeName {
			return &vol, nil
		}
	}
	return nil, fmt.Errorf("could not find volume %s in pod %s", volumeName, pod.Name)
}

func prepareMountsSimpleVolume(
	Ctx context.Context,
	config SlurmConfig,
	container *v1.Container,
	workingPath string,
	volumeObject interface{},
	volumeMount v1.VolumeMount,
	volume v1.Volume,
	mountedDataSB *strings.Builder,
) error {
	volumesHostToContainerPaths, envVarNames, err := mountData(Ctx, config, container, volumeObject, volumeMount, volume, workingPath)
	if err != nil {
		log.G(Ctx).Error(err)
		return err
	}

	log.G(Ctx).Debug("volumesHostToContainerPaths: ", volumesHostToContainerPaths)

	for filePathIndex, volumesHostToContainerPath := range volumesHostToContainerPaths {
		if os.Getenv("SHARED_FS") != "true" {
			filePathSplitted := strings.Split(volumesHostToContainerPath, ":")
			hostFilePath := filePathSplitted[0]
			// Use filepath.Dir to obtain the correct absolute parent directory.
			// The previous approach (splitting on "/" and re-joining) discarded the
			// leading empty component, producing a relative path such as
			// "tmp/.interlink/…" instead of "/tmp/.interlink/…". With a relative
			// mkdir -p the directory was created relative to the SLURM job's CWD,
			// not at the absolute path used by the subsequent heredoc redirect, so
			// the base64 -d write always failed in SHARED_FS=false mode.
			hostParentDir := filepath.Dir(hostFilePath)

			// Creates parent dir of the file, then create empty file.
			prefix += "\nmkdir -p \"" + hostParentDir + "\" && touch \"" + hostFilePath + "\""

			// Puts content of the file using a base64-encoded heredoc.
			// Note: the envVarNames has the same number and order as volumesHostToContainerPaths.
			// Using a heredoc with base64-encoded content preserves multiline strings (e.g. PEM
			// certificates) because:
			//   1. SLURM may strip newlines when exporting environment variables to compute nodes,
			//      making echo "${VAR}" unreliable for multiline content.
			//   2. Base64 output only uses [A-Za-z0-9+/=] characters, so the heredoc marker
			//      (which contains an underscore) can never appear in the base64 payload,
			//      completely eliminating the risk of premature heredoc termination.
			envVarName := envVarNames[filePathIndex]
			splittedEnvName := strings.Split(envVarName, "_")
			uniqueVolumeID := splittedEnvName[len(splittedEnvName)-1]
			log.G(Ctx).Info(uniqueVolumeID)
			content := os.Getenv(envVarName)
			b64Content := base64.StdEncoding.EncodeToString([]byte(content))
			heredocMarker := "VKDATA_" + uniqueVolumeID
			prefix += "\nbase64 -d <<'" + heredocMarker + "' > \"" + hostFilePath + "\"\n" + b64Content + "\n" + heredocMarker
		}
		switch config.ContainerRuntime {
		case "singularity":
			mountedDataSB.WriteString(" --bind ")
		case "enroot":
			mountedDataSB.WriteString(" --mount ")
		}
		mountedDataSB.WriteString(volumesHostToContainerPath)
	}
	return nil
}

// prepareMounts iterates along the struct provided in the data parameter and checks for ConfigMaps, Secrets and EmptyDirs to be mounted.
// For each element found, the mountData function is called.
// In this context, the general case is given by host and container not sharing the file system, so data are stored within ENVS with matching names.
// The content of these ENVS will be written to a text file by the generated SLURM script later, so the container will be able to mount these files.
// The command to write files is appended in the global "prefix" variable.
// It returns a string composed as the singularity --bind command to bind mount directories and files and the first encountered error.
func prepareMounts(
	Ctx context.Context,
	config SlurmConfig,
	podData *commonIL.RetrievedPodData,
	container *v1.Container,
	workingPath string,
) (string, error) {
	span := trace.SpanFromContext(Ctx)
	start := time.Now().UnixMicro()
	log.G(Ctx).Info(span)
	span.AddEvent("Preparing Mounts for container " + container.Name)

	log.G(Ctx).Info("-- Preparing mountpoints for ", container.Name)
	var mountedDataSB strings.Builder

	err := os.MkdirAll(workingPath, os.ModePerm)
	if err != nil {
		log.G(Ctx).Error(err)
		return "", err
	}
	log.G(Ctx).Info("-- Created directory ", workingPath)
	podName := podData.Pod.Name

	for _, volumeMount := range container.VolumeMounts {
		volumePtr, err := getPodVolume(&podData.Pod, volumeMount.Name)
		volume := *volumePtr
		if err != nil {
			return "", err
		}

		retrievedContainer, err := getRetrievedContainer(podData, container.Name)
		if err != nil {
			return "", err
		}

		switch {
		case volume.ConfigMap != nil:
			retrievedConfigMap, err := getRetrievedConfigMap(retrievedContainer, volume.ConfigMap.Name, container.Name, podName)
			if err != nil {
				return "", err
			}

			err = prepareMountsSimpleVolume(Ctx, config, container, workingPath, *retrievedConfigMap, volumeMount, volume, &mountedDataSB)
			if err != nil {
				return "", err
			}

		case volume.Projected != nil:
			retrievedProjectedVolumeMap, err := getRetrievedProjectedVolumeMap(retrievedContainer, volume.Name, container.Name, podName)
			if err != nil {
				return "", err
			}
			if retrievedProjectedVolumeMap == nil {
				// This should not happen, either this is an error or the flag DisableProjectedVolumes is true in VK. Building context for log.
				var retrievedProjectedVolumeMapKeys []string
				for _, retrievedProjectedVolumeMap := range retrievedContainer.ProjectedVolumeMaps {
					retrievedProjectedVolumeMapKeys = append(retrievedProjectedVolumeMapKeys, retrievedProjectedVolumeMap.Name)
				}
				log.G(Ctx).Warningf("projected volumes not found %s in container %s in pod %s, current projectedVolumeMaps keys %s ."+
					"either this is an error or this is because InterLink VK has DisableProjectedVolumes set to true.",
					volume.Name, container.Name, podName, strings.Join(retrievedProjectedVolumeMapKeys, ","))
			} else {
				err = prepareMountsSimpleVolume(Ctx, config, container, workingPath, *retrievedProjectedVolumeMap, volumeMount, volume, &mountedDataSB)
				if err != nil {
					return "", err
				}
			}

		case volume.Secret != nil:
			retrievedSecret, err := getRetrievedSecret(retrievedContainer, volume.Secret.SecretName, container.Name, podName)
			if err != nil {
				return "", err
			}

			err = prepareMountsSimpleVolume(Ctx, config, container, workingPath, *retrievedSecret, volumeMount, volume, &mountedDataSB)
			if err != nil {
				return "", err
			}

		case volume.EmptyDir != nil:
			// retrievedContainer.EmptyDirs is deprecated in favor of each plugin giving its own emptyDir path, that will be built in mountData().
			edPath, _, err := mountData(Ctx, config, container, "emptyDir", volumeMount, volume, workingPath)
			if err != nil {
				log.G(Ctx).Error(err)
				return "", err
			}

			log.G(Ctx).Debug("edPath: ", edPath)

			for _, mntData := range edPath {
				mountedDataSB.WriteString(mntData)
			}

		case volume.HostPath != nil:

			log.G(Ctx).Info("Handling hostPath volume: ", volume.Name)

			// For hostPath volumes, we just need to bind mount the host path to the container path.
			hostPath := volume.HostPath.Path
			containerPath := volumeMount.MountPath

			if hostPath == "" || containerPath == "" {
				err := fmt.Errorf("hostPath or containerPath is empty for volume %s in pod %s", volume.Name, podName)
				log.G(Ctx).Error(err)
				return "", err
			}

			if volume.Name != volumeMount.Name {
				log.G(Ctx).Warningf("Volume name %s does not match volumeMount name %s in pod %s", volume.Name, volumeMount.Name, podName)
				continue
			}

			if volume.HostPath.Type != nil && *volume.HostPath.Type == v1.HostPathDirectory {
				if _, err := os.Stat(hostPath); os.IsNotExist(err) {
					err := fmt.Errorf("hostPath directory %s does not exist for volume %s in pod %s", hostPath, volume.Name, podName)
					log.G(Ctx).Error(err)
					return "", err
				}
			} else if *volume.HostPath.Type == v1.HostPathDirectoryOrCreate {
				if _, err := os.Stat(hostPath); os.IsNotExist(err) {
					err = os.MkdirAll(hostPath, os.ModePerm)
					if err != nil {
						log.G(Ctx).Error(err)
						return "", err
					}
				}
			} else {
				err := fmt.Errorf("unsupported hostPath type %s for volume %s in pod %s", *volume.HostPath.Type, volume.Name, podName)
				log.G(Ctx).Error(err)
				return "", err
			}

			switch config.ContainerRuntime {
			case "singularity":
				mountedDataSB.WriteString(" --bind ")
			case "enroot":
				mountedDataSB.WriteString(" --mount ")
			}
			if config.ContainerRuntime == "enroot" {
				mountedDataSB.WriteString(enrootMount(hostPath, containerPath, volumeMount.ReadOnly))
			} else {
				mountedDataSB.WriteString(hostPath + ":" + containerPath)

				// if the read-only flag is set, we add it to the mountedDataSB
				if volumeMount.ReadOnly {
					mountedDataSB.WriteString(":ro")
				}
			}

		default:
			// A PersistentVolumeClaim, for one, has nothing to mount on the remote side.
			// Skip only this volume: returning here dropped every other mount of the container.
			log.G(Ctx).Warningf("Ignoring volume %s in pod %s: its type cannot be mounted remotely", volume.Name, podName)
			continue
		}
	}

	mountedData := mountedDataSB.String()
	if last := len(mountedData) - 1; last >= 0 && mountedData[last] == ',' {
		mountedData = mountedData[:last]
	}
	if len(mountedData) == 0 {
		return "", nil
	}
	log.G(Ctx).Debug(mountedData)

	duration := time.Now().UnixMicro() - start
	span.AddEvent("Prepared mounts for container "+container.Name, trace.WithAttributes(
		attribute.String("peparemounts.container.name", container.Name),
		attribute.Int64("preparemounts.duration", duration),
		attribute.String("preparemounts.container.mounts", mountedData)))

	return mountedData, nil
}

// buildSbatchFlags assembles the deduplicated list of #SBATCH flags (without the
// leading "#SBATCH ") from, in increasing priority: flavor flags, the
// slurm-job.vk.io/flags annotation, the resolved UID, and the pod-spec CPU/memory
// resources. It was extracted verbatim from produceSLURMScript so both the
// single-pod path and the gang path (produceGangSLURMScript) share one source of
// truth; the mpi-flags handling, which changes the commands and not the flags,
// stays there. The only new behavior is suppressDefaultMem: when true (gang path on
// sites that reject an explicit --mem), the fallback "--mem=1" is NOT
// emitted when RAM is unset. Passing false reproduces the original behavior
// exactly.
func buildSbatchFlags(
	Ctx context.Context,
	config SlurmConfig,
	pod v1.Pod,
	metadata metav1.ObjectMeta,
	resourceLimits ResourceLimits,
	isDefaultCPU bool,
	isDefaultRam bool,
	flavor *FlavorResolution,
	suppressDefaultMem bool,
) []string {
	cpuLimitSetFromFlags := false
	memoryLimitSetFromFlags := false

	var sbatchFlagsFromArgo []string

	// Add flavor SLURM flags first (lowest priority)
	if flavor != nil && len(flavor.SlurmFlags) > 0 {
		log.G(Ctx).Infof("Applying %d SLURM flag(s) from flavor '%s'", len(flavor.SlurmFlags), flavor.FlavorName)
		sbatchFlagsFromArgo = append(sbatchFlagsFromArgo, flavor.SlurmFlags...)
	}

	// Then process annotation flags (higher priority)
	if slurmFlags, ok := metadata.Annotations["slurm-job.vk.io/flags"]; ok {
		annotationFlags := splitSlurmFlags(slurmFlags)
		for _, annotationFlag := range annotationFlags {
			switch slurmFlagKey(annotationFlag) {
			case "--cpus-per-task":
				if !isDefaultCPU {
					log.G(Ctx).Info("Ignoring --cpus-per-task flag from annotations, since it is set already")
					continue
				}
				cpuLimitSetFromFlags = true
			case "--mem":
				if !isDefaultRam {
					log.G(Ctx).Info("Ignoring --mem flag from annotations, since it is set already")
					continue
				}
				memoryLimitSetFromFlags = true
			}

			sbatchFlagsFromArgo = append(sbatchFlagsFromArgo, annotationFlag)
		}
	}

	// Process UID configuration with priority: pod securityContext > flavor > default
	// RFC: https://github.com/interlink-hq/interlink-slurm-plugin/discussions/58
	var uidValue *int64

	// Start with default UID from global config
	if config.DefaultUID != nil {
		uidValue = config.DefaultUID
		log.G(Ctx).Debugf("Using default UID: %d", *uidValue)
	}

	// Override with flavor UID if available
	if flavor != nil && flavor.UID != nil {
		uidValue = flavor.UID
		log.G(Ctx).Infof("Using UID %d from flavor '%s'", *uidValue, flavor.FlavorName)
	}

	// Override with pod securityContext.runAsUser if present (Kubernetes standard)
	if pod.Spec.SecurityContext != nil && pod.Spec.SecurityContext.RunAsUser != nil {
		runAsUser := *pod.Spec.SecurityContext.RunAsUser
		if runAsUser < 0 {
			log.G(Ctx).Warningf("Invalid RunAsUser '%d' in pod securityContext (must be non-negative), ignoring", runAsUser)
		} else {
			uidValue = &runAsUser
			log.G(Ctx).Infof("Using UID %d from pod spec.securityContext.runAsUser", runAsUser)
		}
	}

	// Add UID flag to sbatch if configured
	if uidValue != nil {
		sbatchFlagsFromArgo = append(sbatchFlagsFromArgo, fmt.Sprintf("--uid=%d", *uidValue))
		log.G(Ctx).Infof("Setting job UID to %d", *uidValue)
	}

	// Add CPU/memory limits as flags (highest priority)
	if !isDefaultCPU {
		sbatchFlagsFromArgo = append(sbatchFlagsFromArgo, "--cpus-per-task="+strconv.FormatInt(resourceLimits.CPU, 10))
		log.G(Ctx).Info("Using CPU limit of " + strconv.FormatInt(resourceLimits.CPU, 10))
	} else {
		log.G(Ctx).Info("Using default CPU limit of 1")
		if !cpuLimitSetFromFlags {
			sbatchFlagsFromArgo = append(sbatchFlagsFromArgo, "--cpus-per-task=1")
		}
	}

	if !isDefaultRam {
		sbatchFlagsFromArgo = append(sbatchFlagsFromArgo, "--mem="+strconv.FormatInt(resourceLimits.Memory/1024/1024, 10))
	} else {
		log.G(Ctx).Info("Using default Memory limit of 1MB")
		// Gang path suppresses the --mem=1 fallback: some sites reject an
		// explicit --mem.
		if !memoryLimitSetFromFlags && !suppressDefaultMem {
			sbatchFlagsFromArgo = append(sbatchFlagsFromArgo, "--mem=1")
		}
	}

	// Map GPU resources from the pod spec (nvidia.com/gpu, amd.com/gpu) to the
	// site's GPU flag (config GPUFlag, --gres by default). An explicit GPU request
	// coming from the flavor or from the annotation flags always wins: it can name a
	// specific model (--gres gpu:nvidia-h100:2), which the pod spec cannot express.
	if gpuCount := detectGPUResources(Ctx, pod.Spec.Containers); gpuCount > 0 {
		gpuGres := "gpu:" + strconv.FormatInt(gpuCount, 10)

		switch {
		case slices.ContainsFunc(sbatchFlagsFromArgo, declaresGPUs):
			log.G(Ctx).Infof("Ignoring the %d GPU(s) requested in the pod resources, GPUs are already requested through SLURM flags", gpuCount)
		case config.GPUFlag == GPUFlagGPUsPerNode || config.GPUFlag == GPUFlagGPUs:
			flag := "--" + config.GPUFlag + "=" + strconv.FormatInt(gpuCount, 10)
			sbatchFlagsFromArgo = append(sbatchFlagsFromArgo, flag)
			log.G(Ctx).Infof("Requesting %d GPU(s) from the pod resources with %s", gpuCount, flag)
		default:
			// Merge into an existing non-GPU --gres (e.g. --gres=lscratch:10) instead
			// of appending a second one, since deduplication keeps only one per flag.
			merged := false
			for i, slurmFlag := range sbatchFlagsFromArgo {
				if slurmFlagKey(slurmFlag) != "--gres" {
					continue
				}
				if existing := slurmFlagValue(slurmFlag); existing != "" {
					sbatchFlagsFromArgo[i] = "--gres=" + existing + "," + gpuGres
				} else {
					sbatchFlagsFromArgo[i] = "--gres=" + gpuGres
				}
				merged = true
				break
			}
			if !merged {
				sbatchFlagsFromArgo = append(sbatchFlagsFromArgo, "--gres="+gpuGres)
			}
			log.G(Ctx).Infof("Requesting %d GPU(s) from the pod resources with --gres=%s", gpuCount, gpuGres)
		}
	}

	// Deduplicate flags - later flags override earlier ones
	// Priority order: flavor flags < annotation flags < pod spec resource flags
	sbatchFlagsFromArgo = deduplicateSlurmFlags(sbatchFlagsFromArgo)
	log.G(Ctx).Debugf("Final deduplicated SLURM flags: %v", sbatchFlagsFromArgo)

	return sbatchFlagsFromArgo
}

// produceSLURMScript generates a SLURM script according to data collected.
// It must be called after ENVS and mounts are already set up since
// it relies on "prefix" variable being populated with needed data and ENVS passed in the commands parameter.
// It returns the path to the generated script and the first encountered error.
func produceSLURMScript(
	Ctx context.Context,
	config SlurmConfig,
	pod v1.Pod,
	path string,
	metadata metav1.ObjectMeta,
	commands []ContainerCommand,
	resourceLimits ResourceLimits,
	isDefaultCPU bool,
	isDefaultRam bool,
	flavor *FlavorResolution,
) (string, error) {
	start := time.Now().UnixMicro()
	span := trace.SpanFromContext(Ctx)
	span.AddEvent("Producing SLURM script")

	podUID := string(pod.UID)

	log.G(Ctx).Info("-- Creating file for the Slurm script")
	prefix = ""
	err := os.MkdirAll(path, os.ModePerm)
	if err != nil {
		log.G(Ctx).Error(err)
		return "", err
	} else {
		log.G(Ctx).Info("-- Created directory " + path)
	}

	// RFC requirement: Set directory ownership if UID is configured
	// This will be applied after files are created to ensure proper ownership
	var jobUID *int64
	if config.DefaultUID != nil {
		jobUID = config.DefaultUID
	}
	if flavor != nil && flavor.UID != nil {
		jobUID = flavor.UID
	}
	if pod.Spec.SecurityContext != nil && pod.Spec.SecurityContext.RunAsUser != nil && *pod.Spec.SecurityContext.RunAsUser >= 0 {
		uid := *pod.Spec.SecurityContext.RunAsUser
		jobUID = &uid
	}

	postfix := ""

	fJob, err := os.Create(path + "/job.slurm")
	if err != nil {
		log.G(Ctx).Error("Unable to create file ", path, "/job.slurm")
		log.G(Ctx).Error(err)
		return "", err
	}
	defer fJob.Close()

	err = os.Chmod(path+"/job.slurm", 0774)
	if err != nil {
		log.G(Ctx).Error("Unable to chmod file ", path, "/job.slurm")
		log.G(Ctx).Error(err)
		return "", err
	} else {
		log.G(Ctx).Debug("--- Created with correct permission file ", path, "/job.slurm")
	}

	f, err := os.Create(path + "/job.sh")
	if err != nil {
		log.G(Ctx).Error("Unable to create file ", path, "/job.sh")
		log.G(Ctx).Error(err)
		return "", err
	}
	defer f.Close()

	err = os.Chmod(path+"/job.sh", 0774)
	if err != nil {
		log.G(Ctx).Error("Unable to chmod file ", path, "/job.sh")
		log.G(Ctx).Error(err)
		return "", err
	} else {
		log.G(Ctx).Debug("--- Created with correct permission file ", path, "/job.sh")
	}

	sbatchFlagsAsString := ""

	if mpiFlags, ok := metadata.Annotations["slurm-job.vk.io/mpi-flags"]; ok {
		if mpiFlags != "true" {
			mpi := append([]string{"mpiexec", "-np", "$SLURM_NTASKS"}, strings.Split(mpiFlags, " ")...)
			for _, containerCommand := range commands {
				containerCommand.runtimeCommand = append(mpi, containerCommand.runtimeCommand...)
			}
		}
	}

	// Assemble the #SBATCH flags (flavor < annotations < pod-spec resources).
	// Extracted into buildSbatchFlags so the gang path can reuse the identical
	// assembly. suppressDefaultMem=false here keeps single-pod output byte-for-byte
	// identical to the pre-refactor behavior.
	sbatchFlagsFromArgo := buildSbatchFlags(Ctx, config, pod, metadata, resourceLimits, isDefaultCPU, isDefaultRam, flavor, false)

	for _, slurmFlag := range sbatchFlagsFromArgo {
		if slurmFlag != "" {
			sbatchFlagsAsString += "\n#SBATCH " + slurmFlag
		}
	}

	if config.Tsocks {
		log.G(Ctx).Debug("--- Adding SSH connection and setting ENVs to use TSOCKS")
		postfix += "\n\nkill -15 $SSH_PID &> log2.txt"

		prefix += "\n\nmin_port=10000"
		prefix += "\nmax_port=65000"
		prefix += "\nfor ((port=$min_port; port<=$max_port; port++))"
		prefix += "\ndo"
		prefix += "\n  temp=$(ss -tulpn | grep :$port)"
		prefix += "\n  if [ -z \"$temp\" ]"
		prefix += "\n  then"
		prefix += "\n    break"
		prefix += "\n  fi"
		prefix += "\ndone"

		prefix += "\nssh -4 -N -D $port " + config.Tsockslogin + " &"
		prefix += "\nSSH_PID=$!"
		prefix += "\necho \"local = 10.0.0.0/255.0.0.0 \nserver = 127.0.0.1 \nserver_port = $port\" >> .tmp/" + podUID + "_tsocks.conf"
		prefix += "\nexport TSOCKS_CONF_FILE=.tmp/" + podUID + "_tsocks.conf && export LD_PRELOAD=" + config.Tsockspath
	}

	if podIP, ok := metadata.Annotations["interlink.eu/pod-ip"]; ok {
		prefix += "\n" + "export POD_IP=" + podIP + "\n"
	}

	if config.Commandprefix != "" {
		prefix += "\n" + config.Commandprefix
	}

	// The pod's private directory for unix sockets, which the shadow tunnel connects
	// to. The job creates it on the node as its own user. rm -rf clears what an
	// earlier run of the same pod left behind (a requeue, or a job killed before its
	// trap ran); it cannot empty a directory another account created, so mkdir
	// without -p then fails and the job fails rather than adopt it. Two jobs of the
	// same pod at once would share this directory, as they already share the job
	// directory. This runs before the compute node is recorded, so a reported node
	// means the directory exists. The trap is set here and not in job.sh, which has
	// its own.
	if socketDir := socketDirFor(config.SocketDirRoot, podUID); socketDir != "" {
		prefix += "\nINTERLINK_SOCKET_DIR=" + shellescape.Quote(socketDir) + "; export INTERLINK_SOCKET_DIR"
		prefix += "\n(umask 077 && mkdir -p " + shellescape.Quote(config.SocketDirRoot) + `); rm -rf "$INTERLINK_SOCKET_DIR" 2>/dev/null`
		prefix += "\n" + `(umask 077 && mkdir "$INTERLINK_SOCKET_DIR" && chmod 0700 "$INTERLINK_SOCKET_DIR") || { echo "interLink: cannot create a private $INTERLINK_SOCKET_DIR: SocketDirRoot must be on a filesystem shared with ssh sessions on the node and writable by this account only" >&2; exit 1; }`
		prefix += "\n" + `trap 'rm -rf "$INTERLINK_SOCKET_DIR"' EXIT`
	}

	// Record the compute node the job landed on, for StatusHandler to report back to
	// interLink. The generator knows the pod's directory, so nothing has to derive it
	// at runtime. Best-effort: a failed write must never take the workload down.
	prefix += "\nhostname -f > " + filepath.Join(path, ComputeNodeFileName) + " || true"

	if wstunnelClientCommands, ok := metadata.Annotations["interlink.eu/wstunnel-client-commands"]; ok {
		prefix += "\n" + wstunnelClientCommands + "\n"
	}

	// mesh.sh sets up the mesh network in an unshared netns and then execs its "$@".
	// The workload has to be that argument, so it must end up on the SAME line as
	// mesh.sh; the default newline separator below would run it after mesh.sh had
	// already exited, outside the netns.
	meshDetected := false
	if preExecAnnotations, ok := metadata.Annotations["slurm-job.vk.io/pre-exec"]; ok {
		// Check if pre-exec contains a heredoc that creates mesh.sh
		if strings.Contains(preExecAnnotations, "cat <<'EOFMESH' > $TMPDIR/mesh.sh") {
			// Extract the heredoc content
			meshScript, err := extractHeredoc(preExecAnnotations, "EOFMESH")
			if err == nil && meshScript != "" {

				meshPath := filepath.Join(path, "mesh.sh")
				err := os.WriteFile(meshPath, []byte(meshScript), 0755)
				if err != nil {
					prefix += "\n" + preExecAnnotations
				} else {
					// wrote mesh.sh, now add pre-exec without the mesh.sh heredoc
					preExecWithoutHeredoc := removeHeredoc(preExecAnnotations, "EOFMESH")
					prefix += "\n" + preExecWithoutHeredoc + "\n" + fmt.Sprintf(" %s", meshPath)
					meshDetected = true
				}

				err = os.Chmod(path+"/mesh.sh", 0774)
				if err != nil {
					log.G(Ctx).Error("Unable to chmod file ", path, "/job.sh")
					log.G(Ctx).Error(err)
					return "", err
				} else {
					log.G(Ctx).Debug("--- Created with correct permission file ", path, "/job.sh")
				}
			} else {
				// Could not extract heredoc, include as-is
				prefix += "\n" + preExecAnnotations
			}
		} else {
			// No heredoc pattern, include pre-exec as-is
			prefix += "\n" + preExecAnnotations
		}
	}

	// NOTE: prefix is separated from f.Name() by a newline, not a space.  When
	// SHARED_FS=false the prefix ends with a base64 heredoc end-marker (e.g.
	// "VKDATA_abc").  If f.Name() were appended on the same line ("VKDATA_abc
	// /path/to/job.sh") bash would not recognise it as the end-of-heredoc, consume
	// the rest of the script into the heredoc, and never execute job.sh.
	//
	// A mesh prefix is the exception: there job.sh must be mesh.sh's argument. The
	// mesh prefix never ends in a heredoc marker, so the two cases cannot collide.
	separator := "\n"
	if meshDetected {
		separator = " "
	}

	sbatch_macros := "#!" + config.BashPath +
		"\n#SBATCH --job-name=" + podUID +
		"\n#SBATCH --output=" + path + "/job.out" +
		sbatchFlagsAsString +
		"\n" +
		prefix + separator + f.Name() +
		"\n"

	log.G(Ctx).Debug("--- Writing SLURM sbatch file")

	var jobStringToBeWritten strings.Builder
	var stringToBeWritten strings.Builder

	jobStringToBeWritten.WriteString(sbatch_macros)
	_, err = fJob.WriteString(jobStringToBeWritten.String())
	if err != nil {
		log.G(Ctx).Error(err)
		return "", err
	} else {
		log.G(Ctx).Debug("---- Written job.slurm file")
	}

	sbatch_common_funcs_macros := `

####
# Functions
####

# Wait for 60 times 2s if the file exist. The file can be a directory or symlink or anything.
waitFileExist() {
  filePath="$1"
  printf "%s\n" "$(date -Is --utc) Checking if file exists: ${filePath} ..."
  i=1
  iMax=60
  while test "${i}" -le "${iMax}" ; do
	if test -e "${filePath}" ; then
	  printf "%s\n" "$(date -Is --utc) attempt ${i}/${iMax} file found ${filePath}"
	  break
	fi
    printf "%s\n" "$(date -Is --utc) attempt ${i}/${iMax} file not found ${filePath}"
	i=$((i + 1))
    sleep 2
  done
}

runInitCtn() {
  ctn="$1"
  shift
  printf "%s\n" "$(date -Is --utc) Running init container ${ctn}..."
  time ( "$@" ) &> ${workingPath}/init-${ctn}.out
  exitCode="$?"
  printf "%s\n" "${exitCode}" > ${workingPath}/init-${ctn}.status
  waitFileExist "${workingPath}/init-${ctn}.status"
  if test "${exitCode}" != 0 ; then
    printf "%s\n" "$(date -Is --utc) InitContainer ${ctn} failed with status ${exitCode}" >&2
    # InitContainers are fail-fast.
    exit "${exitCode}"
  fi
}

runCtn() {
  ctn="$1"
  shift
  # This subshell below is NOT POSIX shell compatible, it needs for example bash.
  time ( "$@" ) >> ${workingPath}/run-${ctn}.out 2>&1 &
  pid="$!"
  printf "%s\n" "$(date -Is --utc) Running in background ${ctn} pid ${pid}..."
  pidCtns="${pidCtns} ${pid}:${ctn}"
}

waitCtns() {
  # POSIX shell substring test below. Also, container name follows DNS pattern (hyphen alphanumeric, so no ":" inside)
  # pidCtn=12345:container-name-rfc-dns
  # ${pidCtn%:*} => 12345
  # ${pidCtn#*:} => container-name-rfc-dns
  for pidCtn in ${pidCtns} ; do
    pid="${pidCtn%:*}"
    ctn="${pidCtn#*:}"
    printf "%s\n" "$(date -Is --utc) Waiting for container ${ctn} pid ${pid}..."
    wait "${pid}"
    exitCode="$?"
    printf "%s\n" "${exitCode}" > "${workingPath}/run-${ctn}.status"
    printf "%s\n" "$(date -Is --utc) Container ${ctn} pid ${pid} ended with status ${exitCode}."
	waitFileExist "${workingPath}/run-${ctn}.status"
  done
  # Compatibility with jobScript, read the result of container .status files
  for filestatus in $(ls ${workingPath}/*.status 2>/dev/null) ; do
    exitCode=$(cat "$filestatus")
    test "${highestExitCode}" -lt "${exitCode}" && highestExitCode="${exitCode}"
  done
}

endScript() {
  printf "%s\n" "$(date -Is --utc) End of script, highest exit code ${highestExitCode}..."
  # Deprecated the sleep in favor of checking the status file with waitFileExist (see above).
  #printf "%s\n" "$(date -Is --utc) Sleeping 30s in case of..."
  # For some reason, the status files does not have the time for being written in some HPC, because slurm kills the job too soon.
  #sleep 30

  exit "${highestExitCode}"
}

####
# Main
####

highestExitCode=0

	`
	stringToBeWritten.WriteString(sbatch_common_funcs_macros)

	// Adding tracability between pod and job ID.
	stringToBeWritten.WriteString("\nprintf '%s\n' \"This pod ")
	stringToBeWritten.WriteString(pod.Name)
	stringToBeWritten.WriteString("/")
	stringToBeWritten.WriteString(podUID)
	stringToBeWritten.WriteString(" has been submitted to SLURM node ${SLURMD_NODENAME}.\"")
	stringToBeWritten.WriteString("\nprintf '%s\n' \"To get more info, please run: scontrol show job ${SLURM_JOBID}.\"")

	// Adding the workingPath as variable.
	stringToBeWritten.WriteString("\nexport workingPath=")
	stringToBeWritten.WriteString(path)
	stringToBeWritten.WriteString("\n")
	stringToBeWritten.WriteString("\nexport SANDBOX=")
	stringToBeWritten.WriteString(path)
	stringToBeWritten.WriteString("\n")

	// Generate probe cleanup script first if any probes exist
	var hasProbes bool
	for _, containerCommand := range commands {
		if len(containerCommand.readinessProbes) > 0 || len(containerCommand.livenessProbes) > 0 || len(containerCommand.startupProbes) > 0 {
			hasProbes = true
			break
		}
	}
	if hasProbes && config.EnableProbes {
		for _, containerCommand := range commands {
			if len(containerCommand.readinessProbes) > 0 || len(containerCommand.livenessProbes) > 0 || len(containerCommand.startupProbes) > 0 {
				cleanupScript := generateProbeCleanupScript(containerCommand.containerName, containerCommand.readinessProbes, containerCommand.livenessProbes, containerCommand.startupProbes)
				stringToBeWritten.WriteString(cleanupScript)
				break // Only need one cleanup script
			}
		}
	}

	// Inject SIGTERM trap for preStop lifecycle hooks if any container defines one.
	if trapScript := generatePreStopTrap(config, commands); trapScript != "" {
		stringToBeWritten.WriteString(trapScript)
	}

	for _, containerCommand := range commands {

		stringToBeWritten.WriteString("\n")

		if config.ContainerRuntime == "enroot" {
			// Import and convert (if necessary) a container image from a specific location to an Enroot image.
			// The resulting image can be unpacked using the create command.
			// Add a custom name of the output image file (defaults to "URI.sqsh")
			// to avoid conflict with other containers in the same pod or with different pod in the same node using the same image.
			// TO DO: make a function to check if image is already present in the node.
			imageOutputName := containerCommand.containerName + podUID + ".sqsh"
			stringToBeWritten.WriteString(config.EnrootPath + " ")
			stringToBeWritten.WriteString("import " + "--output " + imageOutputName + " " + prepareImage(Ctx, config, metadata, containerCommand.containerImage))
			stringToBeWritten.WriteString("\n")
			// Create container unpacking previously created image
			stringToBeWritten.WriteString(config.EnrootPath + " ")
			stringToBeWritten.WriteString("create " + "--name " + containerCommand.containerName + podUID + " " + imageOutputName)
			stringToBeWritten.WriteString("\n")
		}

		if containerCommand.isInitContainer {
			stringToBeWritten.WriteString("runInitCtn ")
		} else {
			// Inject postStart lifecycle hook before launching the container.
			// The hook runs synchronously so that side-effects (e.g. creating
			// marker files) are visible to the container's entrypoint.
			if postStartScript := generatePostStartScript(config, containerCommand); postStartScript != "" {
				stringToBeWritten.WriteString(postStartScript)
				// When a postStart hook is present, add a shared /tmp bind mount to
				// the runtime command so the container sees files written by the hook.
				// Both the hook exec (in generatePostStartScript) and the container
				// mount "${workingPath}/hook-tmp" at /tmp.
				containerCommand.runtimeCommand = injectTmpBindMount(containerCommand.runtimeCommand, config.ContainerRuntime)
			}
			stringToBeWritten.WriteString("runCtn ")
		}
		stringToBeWritten.WriteString(containerCommand.containerName)
		stringToBeWritten.WriteString(" ")
		stringToBeWritten.WriteString(strings.Join(withEnrootEnv(containerCommand.runtimeCommand, containerCommand.enrootEnv), " "))

		if containerCommand.containerCommand != nil {
			// Case the pod specified a container entrypoint array to override.
			for _, commandEntry := range containerCommand.containerCommand {
				stringToBeWritten.WriteString(" ")
				// We convert from GO array to shell command, so escaping is important to avoid space, quote issues and injection vulnerabilities.
				stringToBeWritten.WriteString(shellescape.Quote(commandEntry))
			}
		}
		if containerCommand.containerArgs != nil {
			// Case the pod specified a container command array to override.
			for _, argsEntry := range containerCommand.containerArgs {
				stringToBeWritten.WriteString(" ")
				// We convert from GO array to shell command, so escaping is important to avoid space, quote issues and injection vulnerabilities.
				stringToBeWritten.WriteString(shellescape.Quote(argsEntry))
			}
		}

		// Generate probe scripts if enabled and not an init container
		if config.EnableProbes && !containerCommand.isInitContainer && (len(containerCommand.readinessProbes) > 0 || len(containerCommand.livenessProbes) > 0 || len(containerCommand.startupProbes) > 0) {
			imageName := containerCommand.containerImage

			if imageName != "" {
				// Store probe metadata for status checking
				err := storeProbeMetadata(path, containerCommand.containerName, len(containerCommand.readinessProbes), len(containerCommand.livenessProbes), len(containerCommand.startupProbes))
				if err != nil {
					log.G(Ctx).Error("Failed to store probe metadata: ", err)
				}

				probeScript := generateProbeScript(Ctx, config, containerCommand.containerName, imageName, containerCommand.readinessProbes, containerCommand.livenessProbes, containerCommand.startupProbes)
				stringToBeWritten.WriteString("\n")
				stringToBeWritten.WriteString(probeScript)
			}
		}
	}

	stringToBeWritten.WriteString("\n")
	stringToBeWritten.WriteString(postfix)

	// Waits for all containers to end, then exit with the highest exit code.
	stringToBeWritten.WriteString("\nwaitCtns\nendScript\n\n")

	_, err = f.WriteString(stringToBeWritten.String())

	if err != nil {
		log.G(Ctx).Error(err)
		return "", err
	} else {
		log.G(Ctx).Debug("---- Written job.sh file")
	}

	// RFC requirement: Set file and directory ownership if UID is configured
	// This allows the SLURM job to run as the specified user
	if jobUID != nil {
		uid := int(*jobUID)
		gid := -1 // -1 means don't change group ownership

		// Change ownership of the job directory and all its contents
		if err := os.Chown(path, uid, gid); err != nil {
			log.G(Ctx).Warningf("Failed to chown directory %s to UID %d: %v", path, uid, err)
		} else {
			log.G(Ctx).Debugf("Changed ownership of %s to UID %d", path, uid)
		}

		// Change ownership of job.slurm
		if err := os.Chown(path+"/job.slurm", uid, gid); err != nil {
			log.G(Ctx).Warningf("Failed to chown %s/job.slurm to UID %d: %v", path, uid, err)
		}

		// Change ownership of job.sh
		if err := os.Chown(path+"/job.sh", uid, gid); err != nil {
			log.G(Ctx).Warningf("Failed to chown %s/job.sh to UID %d: %v", path, uid, err)
		}

		log.G(Ctx).Infof("Set ownership of job files to UID %d", uid)
	}

	duration := time.Now().UnixMicro() - start
	span.AddEvent("Produced SLURM script", trace.WithAttributes(
		attribute.String("produceslurmscript.path", fJob.Name()),
		attribute.Int64("preparemounts.duration", duration),
	))

	return fJob.Name(), nil
}

// SLURMBatchSubmit submits the job provided in the path argument to the SLURM queue.
// At this point, it's up to the SLURM scheduler to manage the job.
// Returns the output of the sbatch command and the first encoundered error.
func SLURMBatchSubmit(Ctx context.Context, config SlurmConfig, path string) (string, error) {
	log.G(Ctx).Info("- Submitting Slurm job")
	shell := exec2.ExecTask{
		Command: "sh",
		Args:    []string{"-c", "\"" + config.Sbatchpath + " " + path + "\""},
		Shell:   true,
	}

	execReturn, err := shell.Execute()
	if err != nil {
		log.G(Ctx).Error("Unable to create file " + path)
		return "", err
	}
	execReturn.Stdout = strings.ReplaceAll(execReturn.Stdout, "\n", "")

	if execReturn.Stderr != "" {
		log.G(Ctx).Error("Could not run sbatch: " + execReturn.Stderr)
		return "", &SbatchError{Stderr: execReturn.Stderr, ExitCode: execReturn.ExitCode}
	} else {
		log.G(Ctx).Debug("Job submitted")
	}
	return string(execReturn.Stdout), nil
}

// SbatchError is an sbatch that wrote to stderr. Its text is what sbatch wrote.
// ExitCode is 255 when ssh, not sbatch, failed.
type SbatchError struct {
	Stderr   string
	ExitCode int
}

func (e *SbatchError) Error() string { return e.Stderr }

// handleJidAndPodUid creates a JID file to store the Job ID of the submitted job.
// The output parameter must be the output of SLURMBatchSubmit function and the path
// is the path where to store the JID file.
// It also adds the JID to the JIDs main structure.
// Finally, it stores the namespace and podUID info in the same location, to restore
// status at startup.
// Return the first encountered error.
func handleJidAndPodUid(Ctx context.Context, pod v1.Pod, JIDs *map[string]*JidStruct, output string, filesPath string, workDir string) (string, error) {
	if err := os.MkdirAll(filesPath, 0o755); err != nil {
		return "", err
	}
	jid := jidSubmitRe.FindStringSubmatch(output)
	fJID, err := os.Create(filesPath + "/JobID.jid")
	if err != nil {
		log.G(Ctx).Error("Can't create jid_file")
		return "", err
	}
	defer fJID.Close()

	fNS, err := os.Create(filesPath + "/PodNamespace.ns")
	if err != nil {
		log.G(Ctx).Error("Can't create namespace_file")
		return "", err
	}
	defer fNS.Close()

	fUID, err := os.Create(filesPath + "/PodUID.uid")
	if err != nil {
		log.G(Ctx).Error("Can't create PodUID_file")
		return "", err
	}
	defer fUID.Close()

	_, err = fJID.WriteString(jid[1])
	if err != nil {
		log.G(Ctx).Error(err)
		return "", err
	}

	(*JIDs)[string(pod.UID)] = &JidStruct{PodUID: string(pod.UID), PodNamespace: pod.Namespace, JID: jid[1]}
	log.G(Ctx).Info("Job ID is: " + (*JIDs)[string(pod.UID)].JID)

	_, err = fNS.WriteString(pod.Namespace)
	if err != nil {
		log.G(Ctx).Error(err)
		return "", err
	}

	_, err = fUID.WriteString(string(pod.UID))
	if err != nil {
		log.G(Ctx).Error(err)
		return "", err
	}

	// If the job uses a custom working directory, persist it so it can be
	// recovered across sidecar restarts (see LoadJIDs).
	if workDir != filesPath {
		(*JIDs)[string(pod.UID)].WorkDir = workDir
		if err := os.WriteFile(filesPath+"/WorkDir.path", []byte(workDir), 0o644); err != nil {
			log.G(Ctx).Error("Can't write WorkDir.path: ", err)
			return "", err
		}
	}

	return (*JIDs)[string(pod.UID)].JID, nil
}

// removeJID delete a JID from the structure
func removeJID(podUID string, JIDs *map[string]*JidStruct) {
	delete(*JIDs, podUID)
}

// countJIDReferences returns how many JIDs entries currently carry the given
// SLURM job ID. For a single-pod job that is always 1 (so scancel proceeds
// normally). For a gang, N members share one JID, so the count decreases as
// each member is deleted; scancel is deferred until only the last remains.
// An empty jid returns 0 (never scancel an empty ID).
func countJIDReferences(jids *map[string]*JidStruct, jid string) int {
	if jid == "" {
		return 0
	}
	n := 0
	for _, entry := range *jids {
		if entry != nil && entry.JID == jid {
			n++
		}
	}
	return n
}

// scancelDecideAndRemoveJID performs ONLY the fast, must-be-consistent part of a
// delete: read the pod's JID (if any), decide whether this delete is the
// last-holder that should scancel the (possibly gang-shared) job, run scancel in
// that case, and drop the JID from the map. It does NOT touch the filesystem, so
// callers can hold a lock (h.GangMu) across it without stalling on RemoveAll/sleep.
//
// Gang refcount: several pods may share one SLURM job ID. scancel only when this
// is the LAST pod still referencing that JID; otherwise cancelling would kill the
// whole co-allocated gang while siblings are still live. countJIDReferences
// returns 1 for the ordinary single-pod case, so non-gang behaviour (always
// scancel) is unchanged. Because this runs under the same lock as the gang
// back-fill and every other delete's decision, exactly one delete sees count==1
// and issues the single scancel (no double scancel, no missed scancel).
//
// Returns the captured jid (empty if the pod had no JID entry) and an error if
// scancel failed.
func scancelDecideAndRemoveJID(ctx context.Context, config SlurmConfig, podUID string, jids *map[string]*JidStruct) (string, error) {
	// Not every pod that reaches here has a job: sbatch may have been rejected, or
	// the plugin may have restarted since submission. Both leave no jids entry, and
	// dereferencing the nil *JidStruct panics the whole request handler.
	jid := ""
	if entry := (*jids)[podUID]; entry != nil {
		jid = entry.JID
		if countJIDReferences(jids, jid) <= 1 {
			if err := scancelJob(ctx, config, jid); err != nil {
				return jid, err
			}
		} else {
			log.G(ctx).Infof("- Skipping scancel of shared gang Job %s: other pods still reference it", jid)
		}
	}
	removeJID(podUID, jids)
	return jid, nil
}

// scancelJob cancels a SLURM job.
func scancelJob(ctx context.Context, config SlurmConfig, jid string) error {
	if _, err := exec.Command(config.Scancelpath, jid).Output(); err != nil { //nolint:gosec // scancel from the site config, jid is the numeric job ID
		log.G(ctx).Error(err)
		return err
	}
	log.G(ctx).Info("- Deleted Job ", jid)
	return nil
}

// removeJobFilesWithRetry removes a pod's on-disk dir, retrying once after a
// short sleep because logs may still be open in follow mode. This is the SLOW
// part of a delete (it can sleep 5s) and MUST run without any lock held.
func removeJobFilesWithRetry(ctx context.Context, span trace.Span, podUID, jid, path string) error {
	errFirstAttempt := os.RemoveAll(path)
	span.SetAttributes(
		attribute.String("delete.pod.uid", podUID),
		attribute.String("delete.jid", jid),
	)

	if errFirstAttempt != nil {
		log.G(ctx).Debug("Attempt 1 of deletion failed, not really an error! Probably log file still opened, waiting for close... Error: ", errFirstAttempt)
		// We expect first rm of directory to possibly fail, in case for eg logs are in follow mode, so opened. The removeJID will end the follow loop,
		// maximum after the loop period of 4s. So we ignore the error and attempt a second time after being sure the loop has ended.
		time.Sleep(5 * time.Second)

		errSecondAttempt := os.RemoveAll(path)
		if errSecondAttempt != nil {
			log.G(ctx).Error("Attempt 2 of deletion failed: ", errSecondAttempt)
			span.AddEvent("Failed to delete SLURM Job " + jid + " for Pod " + podUID)
			return errSecondAttempt
		}
		log.G(ctx).Info("Attempt 2 of deletion succeeded!")
	}
	span.AddEvent("SLURM Job " + jid + " for Pod " + podUID + " successfully deleted")

	// We ignore the deletion error because it is already logged, and because InterLink can still be opening files (eg logs in follow mode).
	// Once InterLink will not use files, all files will be deleted then.
	return nil
}

// deleteContainer checks if a Job has not yet been deleted and, in case, calls the scancel command to abort the job execution.
// It then removes the JID from the main JIDs structure and all the related files on the disk.
// Returns the first encountered error.
//
// This self-contained form is used by the single-pod Create.go error-recovery
// path, where no lock is held and the pod is not part of a gang. The per-pod
// Delete handler instead calls the two halves separately (scancelDecideAndRemoveJID
// under h.GangMu, then removeJobFilesWithRetry unlocked) so the 5s retry sleep
// never stalls concurrent gang operations.
func deleteContainer(ctx context.Context, config SlurmConfig, podUID string, jids *map[string]*JidStruct, path string) error {
	log.G(ctx).Info("- Deleting Job for pod " + podUID)
	span := trace.SpanFromContext(ctx)
	jid, err := scancelDecideAndRemoveJID(ctx, config, podUID, jids)
	if err != nil {
		return err
	}
	return removeJobFilesWithRetry(ctx, span, podUID, jid, path)
}

// enrootMount is the --mount argument of enroot start for host path src at dst. enroot reads
// it as an fstab entry with ':' for spaces: src:dst is a bind mount with enroot's default
// options, rbind,x-create=auto. A third field such as "ro" or "rw" replaces those options,
// so the entry is no longer a bind mount; a read-only mount keeps them and adds ro.
func enrootMount(src, dst string, readOnly bool) string {
	if readOnly {
		return src + ":" + dst + ":none:x-create=auto,rbind,ro"
	}
	return src + ":" + dst
}

// For simple volume type like configMap, secret, projectedVolumeMap.
func mountDataSimpleVolume(
	Ctx context.Context,
	runtime string,
	container *v1.Container,
	path string,
	span trace.Span,
	volumeMount v1.VolumeMount,
	mountDataFiles map[string][]byte,
	start int64,
	volumeType string,
	fileMode os.FileMode,
) ([]string, []string, error) {
	span.AddEvent("Preparing " + volumeType + " mount")

	// Slice of elements of "[host path]:[container volume mount path]"
	var volumesHostToContainerPaths []string
	var envVarNames []string

	err := os.RemoveAll(path + "/" + volumeType + "/" + volumeMount.Name)
	if err != nil {
		log.G(Ctx).Error("Unable to delete root folder")
		return []string{}, nil, err
	}

	log.G(Ctx).Info("--- Mounting ", volumeType, ": "+volumeMount.Name)
	podVolumeDir := filepath.Join(path, volumeType, volumeMount.Name)

	for key := range mountDataFiles {
		fullPath := filepath.Join(podVolumeDir, key)
		hexString := stringToHex(fullPath)
		mode := ""
		if volumeMount.ReadOnly {
			mode = ":ro"
		} else {
			mode = ":rw"
		}
		// fullPath += (":" + volumeMount.MountPath + "/" + key + mode + " ")
		// volumesHostToContainerPaths = append(volumesHostToContainerPaths, fullPath)

		var containerPath string
		if volumeMount.SubPath != "" {
			containerPath = volumeMount.MountPath
		} else {
			containerPath = filepath.Join(volumeMount.MountPath, key)
		}

		bind := fullPath + ":" + containerPath + mode + " "
		if runtime == "enroot" {
			bind = enrootMount(fullPath, containerPath, volumeMount.ReadOnly) + " "
		}
		volumesHostToContainerPaths = append(volumesHostToContainerPaths, bind)

		if os.Getenv("SHARED_FS") != "true" {
			currentEnvVarName := string(container.Name) + "_" + volumeType + "_" + hexString
			log.G(Ctx).Debug("---- Setting env " + currentEnvVarName + " to mount the file later")
			err = os.Setenv(currentEnvVarName, string(mountDataFiles[key]))
			if err != nil {
				log.G(Ctx).Error("--- Shared FS disabled, unable to set ENV for ", volumeType, "key: ", key, " env name: ", currentEnvVarName)
				return []string{}, nil, err
			}
			envVarNames = append(envVarNames, currentEnvVarName)
		}
	}

	if os.Getenv("SHARED_FS") == "true" {
		log.G(Ctx).Info("--- Shared FS enabled, files will be directly created before the job submission")
		err := os.MkdirAll(podVolumeDir, os.FileMode(0755)|os.ModeDir)
		if err != nil {
			return []string{}, nil, fmt.Errorf("could not create whole directory of %s root cause %w", podVolumeDir, err)
		}
		log.G(Ctx).Debug("--- Created folder ", podVolumeDir)
		/*
			cmd := []string{"-p " + podVolumeDir}
			shell := exec2.ExecTask{
				Command: "mkdir",
				Args:    cmd,
				Shell:   true,
			}

			execReturn, err := shell.Execute()
			if strings.Compare(execReturn.Stdout, "") != 0 {
				log.G(Ctx).Error(err)
				return []string{}, nil, err
			}
			if execReturn.Stderr != "" {
				log.G(Ctx).Error(execReturn.Stderr)
				return []string{}, nil, err
			} else {
				log.G(Ctx).Debug("--- Created folder " + podVolumeDir)
			}
		*/

		log.G(Ctx).Debug("--- Writing ", volumeType, " files")
		for k, v := range mountDataFiles {
			// TODO: Ensure that these files are deleted in failure cases
			fullPath := filepath.Join(podVolumeDir, k)

			// mode := os.FileMode(0644)
			err := os.WriteFile(fullPath, v, fileMode)
			if err != nil {
				log.G(Ctx).Errorf("Could not write %s file %s", volumeType, fullPath)
				err = os.RemoveAll(fullPath)
				if err != nil {
					log.G(Ctx).Error("Unable to remove file ", fullPath)
					return []string{}, nil, err
				}
				return []string{}, nil, err
			} else {
				log.G(Ctx).Debugf("--- Written %s file %s", volumeType, fullPath)
			}
		}
	}
	duration := time.Now().UnixMicro() - start
	span.AddEvent("Prepared "+volumeType+" mounts", trace.WithAttributes(
		attribute.String("mountdata.container.name", container.Name),
		attribute.Int64("mountdata.duration", duration),
		attribute.StringSlice("mountdata.container."+volumeType, volumesHostToContainerPaths)))
	return volumesHostToContainerPaths, envVarNames, nil
}

/*
mountData is called by prepareMounts and creates files and directory according to their definition in the pod structure.
The data parameter is an interface and it can be of type v1.ConfigMap, v1.Secret and string (for the empty dir).

Returns:
volumesHostToContainerPaths:

	Each path is one file (not a directory). Eg for configMap that contains one file "file1" et one "file2".
	volumesHostToContainerPaths := ["/path/to/file1:/path/container/file1:rw", "/path/to/file2:/path/container/file2:rw",]

envVarNames:

	For SHARED_FS = false mode. Each one is the environment variable name matching each item of volumesHostToContainerPaths (in the same order),
	to be used to create the files inside the container.

error:

	The first encountered error, or nil
*/
func mountData(Ctx context.Context, config SlurmConfig, container *v1.Container, retrievedDataObject interface{}, volumeMount v1.VolumeMount, volume v1.Volume, path string) ([]string, []string, error) {
	span := trace.SpanFromContext(Ctx)
	start := time.Now().UnixMicro()
	if config.ExportPodData {
		// for _, mountSpec := range container.VolumeMounts {
		switch retrievedDataObjectCasted := retrievedDataObject.(type) {
		case v1.ConfigMap:
			var volumeType string
			var defaultMode *int32
			if volume.ConfigMap != nil {
				volumeType = "configMaps"
				defaultMode = volume.ConfigMap.DefaultMode
			} else if volume.Projected != nil {
				volumeType = "projectedVolumeMaps"
				defaultMode = volume.Projected.DefaultMode
			}

			log.G(Ctx).Debugf("in mountData() volume found: %s type: %s", volumeMount.Name, volumeType)

			// Convert map of string to map of []byte
			mountDataConfigMapsAsBytes := make(map[string][]byte)
			for key := range retrievedDataObjectCasted.Data {
				mountDataConfigMapsAsBytes[key] = normalizeVolumeFileContent(retrievedDataObjectCasted.Data[key])
			}
			fileMode := os.FileMode(*defaultMode)
			return mountDataSimpleVolume(Ctx, config.ContainerRuntime, container, path, span, volumeMount, mountDataConfigMapsAsBytes, start, volumeType, fileMode)

		case v1.Secret:
			volumeType := "secrets"
			log.G(Ctx).Debugf("in mountData() volume found: %s type: %s", volumeMount.Name, volumeType)

			fileMode := os.FileMode(*volume.Secret.DefaultMode)
			return mountDataSimpleVolume(Ctx, config.ContainerRuntime, container, path, span, volumeMount, retrievedDataObjectCasted.Data, start, volumeType, fileMode)

		case string:
			span.AddEvent("Preparing EmptyDirs mount")
			var edPaths []string
			if volume.EmptyDir != nil {
				log.G(Ctx).Debugf("in mountData() volume found: %s type: emptyDir", volumeMount.Name)

				// The container already sees the node's /dev/shm, which is memory. A directory
				// of the job (a shared filesystem) mounted there instead breaks what must be
				// memory, e.g. RDMA registration of NCCL's and Ray's shared buffers.
				if volume.EmptyDir.Medium == v1.StorageMediumMemory && filepath.Clean(volumeMount.MountPath) == "/dev/shm" {
					log.G(Ctx).Infof("-- EmptyDir %s in memory at /dev/shm: the node's /dev/shm is used", volume.Name)
					return nil, nil, nil
				}

				var edPath string
				edPath = filepath.Join(path, "emptyDirs", volume.Name)
				log.G(Ctx).Info("-- Creating EmptyDir in ", edPath)
				err := os.MkdirAll(edPath, os.FileMode(0755)|os.ModeDir)
				if err != nil {
					return []string{}, nil, fmt.Errorf("could not create whole directory of %s root cause %w", edPath, err)
				}
				log.G(Ctx).Debug("-- Created EmptyDir in ", edPath)
				/*
					cmd := []string{"-p " + edPath}
					shell := exec2.ExecTask{
						Command: "mkdir",
						Args:    cmd,
						Shell:   true,
					}

					_, err := shell.Execute()
					if err != nil {
						log.G(Ctx).Error(err)
						return []string{}, nil, err
					} else {
						log.G(Ctx).Debug("-- Created EmptyDir in ", edPath)
					}
				*/

				mode := ""
				if volumeMount.ReadOnly {
					mode = ":ro"
				} else {
					mode = ":rw"
				}
				if config.ContainerRuntime == "enroot" {
					edPaths = append(edPaths, " --mount "+enrootMount(edPath, volumeMount.MountPath, volumeMount.ReadOnly)+" ")
				} else {
					edPath += (":" + volumeMount.MountPath + mode + " ")
					edPaths = append(edPaths, " --bind "+edPath+" ")
				}
			}
			duration := time.Now().UnixMicro() - start
			span.AddEvent("Prepared emptydir mounts", trace.WithAttributes(
				attribute.String("mountdata.container.name", container.Name),
				attribute.Int64("mountdata.duration", duration),
				attribute.StringSlice("mountdata.container.emptydirs", edPaths)))
			return edPaths, nil, nil

		default:
			log.G(Ctx).Warningf("in mountData() volume %s with unknown retrievedDataObject", volumeMount.Name)
		}
	}
	return nil, nil, nil
}

// checkIfJidExists checks if a JID is in the main JIDs struct
func checkIfJidExists(ctx context.Context, JIDs *map[string]*JidStruct, uid string) bool {
	span := trace.SpanFromContext(ctx)
	_, ok := (*JIDs)[uid]

	if ok {
		return true
	} else {
		span.AddEvent("Span for PodUID " + uid + " doesn't exist")
		return false
	}
}

// failedJobExitCode gives the exit code to report for a container whose status
// file is missing when the job ended in a failure state, where Slurm's own exit
// code can still read 0. OOM gets 137, as an OOM-killed container in Kubernetes.
func failedJobExitCode(state string) (int32, bool) {
	switch state {
	case slurmStateOOM:
		return 137, true
	case "F", "TO", "PR":
		return 1, true
	default:
		return 0, false
	}
}

// getExitCode returns the exit code read from the .status file of a specific container and returns it as an int32 number
func getExitCode(ctx context.Context, path string, ctName string, exitCodeMatch string, state string, sessionContextMessage string) (int32, error) {
	statusFilePath := path + "/run-" + ctName + ".status"
	exitCode, err := os.ReadFile(statusFilePath)
	if err != nil {
		statusFilePath = path + "/init-" + ctName + ".status"
		exitCode, err = os.ReadFile(statusFilePath)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				// Case job terminated before the container script has the time to write status file (eg: canceled jobs).
				log.G(ctx).Warning(sessionContextMessage, "file ", statusFilePath, " not found despite the job being in terminal state. Workaround: using Slurm job exit code:", exitCodeMatch)

				exitCodeInt, errAtoi := strconv.Atoi(exitCodeMatch)
				if errAtoi != nil {
					errWithContext := fmt.Errorf(sessionContextMessage+"error during Atoi() of getExitCode() of file %s exitCodeMatch: %s error: %s %w", statusFilePath, exitCodeMatch, fmt.Sprintf("%#v", errAtoi), errAtoi)
					log.G(ctx).Error(errWithContext)
					return 11, errWithContext
				}
				// A job that ended in a failure state never succeeded, whatever its exit code says.
				if code, failed := failedJobExitCode(state); failed && exitCodeInt == 0 {
					log.G(ctx).Warning(sessionContextMessage, "job state ", state, " with exit code 0: reporting ", code)
					exitCodeInt = int(code)
				}
				errWriteFile := os.WriteFile(statusFilePath, []byte(strconv.Itoa(exitCodeInt)), 0o600)
				if errWriteFile != nil {
					errWithContext := fmt.Errorf(sessionContextMessage+"error during WriteFile() of getExitCode() of file %s error: %s %w", statusFilePath, fmt.Sprintf("%#v", errWriteFile), errWriteFile)
					log.G(ctx).Error(errWithContext)
					return 12, errWithContext
				}
				return int32(exitCodeInt), nil
			} else {
				errWithContext := fmt.Errorf(sessionContextMessage+"error during ReadFile() of getExitCode() of file %s error: %s %w", statusFilePath, fmt.Sprintf("%#v", err), err)
				return 21, errWithContext
			}
		}
	}
	exitCodeInt, err := strconv.Atoi(strings.Replace(string(exitCode), "\n", "", -1))
	if err != nil {
		log.G(ctx).Error(err)
		return 0, err
	}
	return int32(exitCodeInt), nil
}

func prepareRuntimeCommand(config SlurmConfig, container v1.Container, metadata metav1.ObjectMeta) []string {
	runtimeCommand := make([]string, 0, 1)
	switch config.ContainerRuntime {
	case "singularity":
		singularityMounts := ""
		if singMounts, ok := metadata.Annotations["slurm-job.vk.io/singularity-mounts"]; ok {
			singularityMounts = singMounts
		}

		singularityOptions := ""
		if singOpts, ok := metadata.Annotations["slurm-job.vk.io/singularity-options"]; ok {
			singularityOptions = singOpts
		}

		// See https://github.com/interlink-hq/interlink-slurm-plugin/issues/32#issuecomment-2416031030
		// singularity run will honor the entrypoint/command (if exist) in container image, while exec will override entrypoint.
		// Thus if pod command (equivalent to container entrypoint) exist, we do exec, and other case we do run
		singularityCommand := ""
		if len(container.Command) != 0 {
			singularityCommand = "exec"
		} else {
			singularityCommand = "run"
		}

		// no-eval is important so that singularity does not evaluate env var, because the shellquote has already done the safety check.
		commstr1 := []string{config.SingularityPath, singularityCommand}
		commstr1 = append(commstr1, config.SingularityDefaultOptions...)
		commstr1 = append(commstr1, singularityMounts, singularityOptions)
		runtimeCommand = commstr1
	case "enroot":
		enrootMounts := ""
		if enMounts, ok := metadata.Annotations["slurm-job.vk.io/enroot-mounts"]; ok {
			enrootMounts = enMounts
		}

		enrootOptions := ""
		if enOpts, ok := metadata.Annotations["slurm-job.vk.io/enroot-options"]; ok {
			enrootOptions = enOpts
		}

		enrootCommand := "start"
		commstr1 := []string{config.EnrootPath, enrootCommand}
		commstr1 = append(commstr1, config.EnrootDefaultOptions...)
		commstr1 = append(commstr1, enrootMounts, enrootOptions)
		runtimeCommand = commstr1
	}
	return runtimeCommand
}

func prepareImage(Ctx context.Context, config SlurmConfig, metadata metav1.ObjectMeta, containerImage string) string {
	image := containerImage
	imagePrefix := config.ImagePrefix

	imagePrefixAnnotationFound := false
	if imagePrefixAnnotation, ok := metadata.Annotations["slurm-job.vk.io/image-root"]; ok {
		// This takes precedence over ImagePrefix
		imagePrefix = imagePrefixAnnotation
		imagePrefixAnnotationFound = true
	}
	log.G(Ctx).Info("imagePrefix from annotation? ", imagePrefixAnnotationFound, " value: ", imagePrefix)

	// If imagePrefix begins with "/", then it must be an absolute path instead of for example docker://some/image.
	// The file should be one of https://docs.sylabs.io/guides/3.1/user-guide/cli/singularity_run.html#synopsis format.
	// Check if the image already has a URI scheme (e.g., docker://, oras://, library://, shub://)
	// to avoid double-prefixing (e.g., docker://oras://...).
	hasScheme := regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9+\-.]*://`).MatchString(image)
	if strings.HasPrefix(image, "/") {
		log.G(Ctx).Warningf("image set to %s is an absolute path. Prefix won't be added.", image)
	} else if hasScheme {
		log.G(Ctx).Infof("image %s already has a URI scheme. Prefix won't be added.", image)
	} else if imagePrefix != "" {
		image = imagePrefix + containerImage
	} else {
		log.G(Ctx).Warningf("imagePrefix is empty and image %s has no URI scheme. Image will be used as-is.", image)
	}
	return image
}
