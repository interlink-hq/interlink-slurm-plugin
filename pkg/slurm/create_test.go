package slurm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	commonIL "github.com/interlink-hq/interlink/pkg/interlink"
)

// SubmitHandler is what binds the socket directory into every container, outside
// prepareMounts and the env file; job.sh is where the runtime commands end up.
func TestSubmitHandlerBindsSocketDir(t *testing.T) {
	sbatch := filepath.Join(t.TempDir(), "sbatch")
	if err := os.WriteFile(sbatch, []byte("#!/bin/sh\necho 'Submitted batch job 42'\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		root string
		want string // empty: job.sh must not mention INTERLINK_SOCKET_DIR
	}{
		{
			name: "with a root",
			root: socketTestRoot,
			want: "--bind " + socketTestDir + ":" + socketTestDir + " --env INTERLINK_SOCKET_DIR=" + socketTestDir + " " + busyboxImage,
		},
		{name: "without a root"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dataRoot := t.TempDir() + "/"
			data := commonIL.RetrievedPodData{
				Pod: v1.Pod{
					ObjectMeta: metav1.ObjectMeta{Name: socketTestPod, Namespace: metav1.NamespaceDefault, UID: socketTestUID},
					Spec:       v1.PodSpec{Containers: []v1.Container{{Name: "workload", Image: busyboxImage}}},
				},
			}
			body, err := json.Marshal(data)
			if err != nil {
				t.Fatal(err)
			}

			jids := map[string]*JidStruct{}
			h := &SidecarHandler{
				Config: SlurmConfig{
					Sbatchpath:       sbatch,
					ContainerRuntime: singularityRuntime,
					SingularityPath:  singularityRuntime,
					DataRootFolder:   dataRoot,
					SocketDirRoot:    tt.root,
				},
				JIDs: &jids,
				Ctx:  context.Background(),
			}
			rec := httptest.NewRecorder()
			h.SubmitHandler(rec, httptest.NewRequest(http.MethodPost, "/create", bytes.NewReader(body)))

			if rec.Code != http.StatusOK {
				t.Fatalf("SubmitHandler() code = %d, body %q", rec.Code, rec.Body.String())
			}
			raw, err := os.ReadFile(dataRoot + metav1.NamespaceDefault + "-" + socketTestUID + "/job.sh")
			if err != nil {
				t.Fatalf("read job.sh: %v", err)
			}
			jobSh := string(raw)
			if tt.want == "" {
				if strings.Contains(jobSh, "INTERLINK_SOCKET_DIR") {
					t.Errorf("job.sh must not bind a socket directory\n---\n%s", jobSh)
				}
				return
			}
			if !strings.Contains(jobSh, tt.want) {
				t.Errorf("job.sh lacks %q\n---\n%s", tt.want, jobSh)
			}
		})
	}
}

const exitZeroScript = "#!/bin/sh\nexit 0\n"

// Every file that sbatch or the job reads is written through a write-only handle
// and closed before sbatch: rclone's --vfs-cache-mode minimal uploads such a
// file by the time Close returns, and a read-write one only later.
func TestSubmitHandlerJobFilesWriteOnly(t *testing.T) {
	saved := closeJobFile
	t.Cleanup(func() { closeJobFile = saved })
	closed := map[string]bool{}
	closeJobFile = func(f *os.File) error {
		if _, err := f.ReadAt(make([]byte, 1), 0); !errors.Is(err, syscall.EBADF) {
			t.Errorf("%s: read %v, want EBADF: the handle must not read", f.Name(), err)
		}
		closed[filepath.Base(f.Name())] = true
		return f.Close()
	}
	sbatch := filepath.Join(t.TempDir(), "sbatch")
	if err := os.WriteFile(sbatch, []byte("#!/bin/sh\necho 'Submitted batch job 42'\n"), 0o755); err != nil { //nolint:gosec // a fake executable
		t.Fatal(err)
	}
	data := commonIL.RetrievedPodData{
		Pod: v1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: socketTestPod, Namespace: metav1.NamespaceDefault, UID: socketTestUID},
			Spec:       v1.PodSpec{Containers: []v1.Container{{Name: "workload", Image: busyboxImage, Env: []v1.EnvVar{{Name: "A", Value: "1"}}}}},
		},
		JobScript: exitZeroScript,
	}
	body, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	jids := map[string]*JidStruct{}
	h := &SidecarHandler{
		Config: SlurmConfig{Sbatchpath: sbatch, ContainerRuntime: singularityRuntime, SingularityPath: singularityRuntime, DataRootFolder: t.TempDir() + "/"},
		JIDs:   &jids,
		Ctx:    context.Background(),
	}
	rec := httptest.NewRecorder()
	h.SubmitHandler(rec, httptest.NewRequest(http.MethodPost, "/create", bytes.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("SubmitHandler() code = %d, body %q", rec.Code, rec.Body.String())
	}
	for _, name := range []string{"workload_envfile.properties", "jobScript.sh", "job.slurm", "job.sh"} {
		if !closed[name] {
			t.Errorf("%s was not closed before sbatch, closed %v", name, closed)
		}
	}
}

// A failed Close of jobScript.sh or of the env file, how rclone reports a failed
// upload, fails the create before sbatch runs.
func TestSubmitHandlerFailedJobFileClose(t *testing.T) {
	for _, name := range []string{"jobScript.sh", "workload_envfile.properties"} {
		t.Run(name, func(t *testing.T) {
			saved := closeJobFile
			t.Cleanup(func() { closeJobFile = saved })
			closeJobFile = func(f *os.File) error {
				err := f.Close()
				if filepath.Base(f.Name()) == name {
					return errors.New("upload failed")
				}
				return err
			}
			ran := filepath.Join(t.TempDir(), "sbatch-ran")
			sbatch := filepath.Join(t.TempDir(), "sbatch")
			if err := os.WriteFile(sbatch, []byte("#!/bin/sh\ntouch "+ran+"\necho 'Submitted batch job 42'\n"), 0o755); err != nil { //nolint:gosec // a fake executable
				t.Fatal(err)
			}
			data := commonIL.RetrievedPodData{
				Pod: v1.Pod{
					ObjectMeta: metav1.ObjectMeta{Name: socketTestPod, Namespace: metav1.NamespaceDefault, UID: socketTestUID},
					Spec:       v1.PodSpec{Containers: []v1.Container{{Name: "workload", Image: busyboxImage, Env: []v1.EnvVar{{Name: "A", Value: "1"}}}}},
				},
				JobScript: exitZeroScript,
			}
			body, err := json.Marshal(data)
			if err != nil {
				t.Fatal(err)
			}
			jids := map[string]*JidStruct{}
			h := &SidecarHandler{
				Config: SlurmConfig{Sbatchpath: sbatch, ContainerRuntime: singularityRuntime, SingularityPath: singularityRuntime, DataRootFolder: t.TempDir() + "/"},
				JIDs:   &jids,
				Ctx:    context.Background(),
			}
			rec := httptest.NewRecorder()
			h.SubmitHandler(rec, httptest.NewRequest(http.MethodPost, "/create", bytes.NewReader(body)))
			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("SubmitHandler() code = %d, body %q, want 500", rec.Code, rec.Body.String())
			}
			if _, err := os.Stat(ran); err == nil {
				t.Fatalf("sbatch ran after %s failed to close", name)
			}
		})
	}
}

// A job script sent by the virtual kubelet is written to jobScript.sh in the job directory;
// the file must be closed, or a FUSE mount keeps it as .fuse_hidden* after the pod is deleted.
func TestSubmitHandlerClosesJobScript(t *testing.T) {
	if _, err := os.ReadDir("/proc/self/fd"); err != nil {
		t.Skip("needs /proc/self/fd")
	}
	sbatch := filepath.Join(t.TempDir(), "sbatch")
	if err := os.WriteFile(sbatch, []byte("#!/bin/sh\necho 'Submitted batch job 42'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	dataRoot := t.TempDir() + "/"
	data := commonIL.RetrievedPodData{
		Pod: v1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: socketTestPod, Namespace: metav1.NamespaceDefault, UID: socketTestUID},
			Spec:       v1.PodSpec{Containers: []v1.Container{{Name: "workload", Image: busyboxImage}}},
		},
		JobScript: "#!/bin/sh\necho hello\n",
	}
	body, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	jids := map[string]*JidStruct{}
	h := &SidecarHandler{
		Config: SlurmConfig{
			Sbatchpath:       sbatch,
			ContainerRuntime: singularityRuntime,
			SingularityPath:  singularityRuntime,
			DataRootFolder:   dataRoot,
		},
		JIDs: &jids,
		Ctx:  context.Background(),
	}
	rec := httptest.NewRecorder()
	h.SubmitHandler(rec, httptest.NewRequest(http.MethodPost, "/create", bytes.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("SubmitHandler() code = %d, body %q", rec.Code, rec.Body.String())
	}

	workDir := dataRoot + metav1.NamespaceDefault + "-" + socketTestUID
	if raw, err := os.ReadFile(workDir + "/jobScript.sh"); err != nil || string(raw) != data.JobScript {
		t.Fatalf("jobScript.sh = %q, %v; want %q", raw, err, data.JobScript)
	}
	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	for _, fd := range fds {
		if target, err := os.Readlink(filepath.Join("/proc/self/fd", fd.Name())); err == nil && strings.HasPrefix(target, workDir+"/") {
			t.Errorf("left %s open (fd %s)", target, fd.Name())
		}
	}
}

// A pod whose containers set no CPU or memory limit gets its flavor's CPUDefault and
// MemoryDefault in job.slurm, not the 1 CPU / 1 MB fallback. Pod limits and the flags
// annotation rank above the flavor, as the README documents. An init container's limit
// alone does not lower the job below the flavor default: the app containers it precedes
// have no limit.
func TestSubmitHandlerFlavorDefaults(t *testing.T) {
	limits := func(cpu, mem string) v1.ResourceRequirements {
		return v1.ResourceRequirements{Limits: v1.ResourceList{v1.ResourceCPU: resource.MustParse(cpu), v1.ResourceMemory: resource.MustParse(mem)}}
	}
	for _, tc := range []struct {
		name      string
		init      []v1.Container
		app       v1.ResourceRequirements
		flags     string
		cpus, mem string
	}{
		{name: "no limits", cpus: "4", mem: "2048"},
		{name: "init container limits only", init: []v1.Container{{Name: "setup", Image: busyboxImage, Resources: limits("1", "100Mi")}}, cpus: "4", mem: "2048"},
		{name: "init container limits above the flavor", init: []v1.Container{{Name: "setup", Image: busyboxImage, Resources: limits("6", "3Gi")}}, cpus: "6", mem: "3072"},
		{name: "annotation flags", flags: testHeadFlags, cpus: "8", mem: "8192"},
		{name: "init container limits and annotation flags", init: []v1.Container{{Name: "setup", Image: busyboxImage, Resources: limits("16", "16Gi")}}, flags: testHeadFlags, cpus: "16", mem: "16384"},
		{name: "app limits, init container without", init: []v1.Container{{Name: "setup", Image: busyboxImage}}, app: limits("2", "1Gi"), cpus: "2", mem: "1024"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sbatch := filepath.Join(t.TempDir(), "sbatch")
			if err := os.WriteFile(sbatch, []byte("#!/bin/sh\necho 'Submitted batch job 42'\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			dataRoot := t.TempDir() + "/"
			data := commonIL.RetrievedPodData{
				Pod: v1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name: socketTestPod, Namespace: metav1.NamespaceDefault, UID: socketTestUID,
						Annotations: map[string]string{"slurm-job.vk.io/flags": tc.flags},
					},
					Spec: v1.PodSpec{
						InitContainers: tc.init,
						Containers:     []v1.Container{{Name: "workload", Image: busyboxImage, Resources: tc.app}},
					},
				},
				JobScript: "#!/bin/sh\necho hello\n",
			}
			body, err := json.Marshal(data)
			if err != nil {
				t.Fatal(err)
			}
			jids := map[string]*JidStruct{}
			h := &SidecarHandler{
				Config: SlurmConfig{
					Sbatchpath:       sbatch,
					ContainerRuntime: singularityRuntime,
					SingularityPath:  singularityRuntime,
					DataRootFolder:   dataRoot,
					Flavors:          map[string]FlavorConfig{testFlavorSmall: {Name: testFlavorSmall, CPUDefault: 4, MemoryDefault: "2G"}},
					DefaultFlavor:    testFlavorSmall,
				},
				JIDs: &jids,
				Ctx:  context.Background(),
			}
			rec := httptest.NewRecorder()
			h.SubmitHandler(rec, httptest.NewRequest(http.MethodPost, "/create", bytes.NewReader(body)))
			if rec.Code != http.StatusOK {
				t.Fatalf("SubmitHandler() code = %d, body %q", rec.Code, rec.Body.String())
			}

			raw, err := os.ReadFile(dataRoot + metav1.NamespaceDefault + "-" + socketTestUID + "/job.slurm")
			if err != nil {
				t.Fatal(err)
			}
			// every --cpus-per-task and --mem line carries the expected value
			for flag, want := range map[string]string{"--cpus-per-task": tc.cpus, "--mem": tc.mem} {
				var got []string
				for _, line := range strings.Split(string(raw), "\n") {
					if v, ok := strings.CutPrefix(line, "#SBATCH "+flag+"="); ok {
						got = append(got, v)
					}
				}
				if len(got) == 0 || slices.ContainsFunc(got, func(v string) bool { return v != want }) {
					t.Errorf("%s = %q, want %s:\n%s", flag, got, want, raw)
				}
			}
		})
	}
}

// /create answers the last member of a group as /createPodGroup answers a group:
// 503 for what trying again later can fix and 400 for a job Slurm refuses, with
// sbatch's text. The member leaves the group with its directory; the members
// before it stay buffered.
func TestSubmitHandlerAnswersGroupBySbatchRefusal(t *testing.T) {
	tests := []struct {
		name   string
		stderr string
		rc     int
		want   int
	}{
		{"ssh failed", "ssh: connect to host login.hpc-a.example.org port 22: Connection timed out", 255, http.StatusServiceUnavailable},
		{"QOS submit limit", "sbatch: error: QOSMaxSubmitJobPerUserLimit\nsbatch: error: Batch job submission failed: Job violates accounting/QOS policy (job submit limit, user's size and/or time limits)", 1, http.StatusServiceUnavailable},
		{"invalid account", "sbatch: error: Batch job submission failed: Invalid account or account/partition combination specified", 1, http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "stderr"), []byte(tt.stderr+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			firstLine, _, _ := strings.Cut(tt.stderr, "\n")
			h, dataRoot, _, _ := newPodGroupHandler(t, "cat "+filepath.Join(dir, "stderr")+" >&2; exit "+strconv.Itoa(tt.rc))

			var created CreateStruct
			rec := submitPod(t, h, kueueMemberPod("uid-g0", "group", 0, 2))
			if err := json.Unmarshal(rec.Body.Bytes(), &created); rec.Code != http.StatusOK || err != nil || created.PodJID != "" {
				t.Fatalf("first member: %d %q", rec.Code, rec.Body.String())
			}
			rec = submitPod(t, h, kueueMemberPod("uid-g1", "group", 1, 2))
			if rec.Code != tt.want || !strings.Contains(rec.Body.String(), firstLine) {
				t.Fatalf("last member: %d %q, want %d with sbatch's text", rec.Code, rec.Body.String(), tt.want)
			}
			if _, err := os.Stat(memberDir(dataRoot, "uid-g1")); !os.IsNotExist(err) {
				t.Fatalf("the refused member's directory is left: %v", err)
			}
			if e := h.GangTable[gangKey(testNamespace, "group")]; e == nil || len(e.Members) != 1 || e.Members["uid-g0"] == nil {
				t.Fatalf("gang entry %+v, want uid-g0 still buffered", e)
			}
		})
	}
}

// A pod that names its group without the group's size is refused before anything
// is written; with gang scheduling off the same pod is one job.
func TestSubmitHandlerRefusesGroupWithoutSize(t *testing.T) {
	h, dataRoot, _, sbatchCount := newPodGroupHandler(t, "echo 'Submitted batch job 42'")
	pod := kueueMemberPod("uid-g0", "group", 0, 2)
	delete(pod.Annotations, PodGroupTotalCountAnnotation)

	if rec := submitPod(t, h, pod); rec.Code != http.StatusBadRequest {
		t.Fatalf("code %d %q, want 400", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(memberDir(dataRoot, "uid-g0")); !os.IsNotExist(err) {
		t.Fatalf("a refused pod left its directory: %v", err)
	}
	if n := countLines(t, sbatchCount); n != 0 || len(h.GangTable) != 0 {
		t.Fatalf("sbatch ran %d times, gangs %v", n, h.GangTable)
	}

	h.Config.GangSchedulingEnabled = false
	rec := submitPod(t, h, pod)
	var created CreateStruct
	if err := json.Unmarshal(rec.Body.Bytes(), &created); rec.Code != http.StatusOK || err != nil || created.PodJID != "42" {
		t.Fatalf("gang scheduling off: %d %q, want job 42", rec.Code, rec.Body.String())
	}
}

// A body /create cannot parse is the caller's mistake: 400, and no job.
func TestCreateUnparseableBody(t *testing.T) {
	h, _, _, sbatchCount := newPodGroupHandler(t, "echo 'Submitted batch job 43'")
	rec := httptest.NewRecorder()
	h.SubmitHandler(rec, httptest.NewRequest(http.MethodPost, "/create", strings.NewReader("{")))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("code %d %q, want 400", rec.Code, rec.Body.String())
	}
	if n := countLines(t, sbatchCount); n != 0 {
		t.Fatalf("sbatch ran %d times, want 0", n)
	}
}
