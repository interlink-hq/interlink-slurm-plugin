package htcondor

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	commonIL "github.com/interlink-hq/interlink/pkg/interlink"
	"github.com/intertwin-eu/interlink-slurm-plugin/pkg/batchsystem"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
)

func writeExecutable(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
}

func setup(t *testing.T) (*Handler, string) {
	t.Helper()
	root := t.TempDir()
	data := filepath.Join(root, "jobs")
	bin := filepath.Join(root, "bin")
	if err := os.Mkdir(bin, 0700); err != nil {
		t.Fatal(err)
	}
	writeExecutable(t, filepath.Join(bin, "submit"), fmt.Sprintf("echo submit >> %s\nprintf '%%s\\n' \"$@\" > %s\nprintf '123.0 - 123.0\\n'", filepath.Join(root, "submissions"), filepath.Join(root, "submit.args")))
	writeExecutable(t, filepath.Join(bin, "queue"), fmt.Sprintf("printf '%%s\\n' \"$@\" > %s\ncat %s", filepath.Join(root, "queue.args"), filepath.Join(root, "queue.json")))
	writeExecutable(t, filepath.Join(bin, "history"), "cat "+filepath.Join(root, "history.json"))
	writeExecutable(t, filepath.Join(bin, "remove"), fmt.Sprintf("if [ -f %s ]; then echo failed >&2; exit 1; fi", filepath.Join(root, "fail-remove")))
	writeExecutable(t, filepath.Join(bin, "status"), "test \"$1\" = -total || exit 1\necho available")
	writeExecutable(t, filepath.Join(bin, "tail"), fmt.Sprintf(`while [ "$#" -gt 0 ]; do
 case "$1" in
  -pool|-name) shift 2 ;;
  -no-stdout) seen=1; shift ;;
  -maxbytes) size="$2"; shift 2 ;;
  *) shift; file="$1"; break ;;
 esac
done
test "$seen" = 1 || exit 1
tail -c "$size" %s/"$file"`, filepath.Join(root, "sandbox")))
	writeExecutable(t, filepath.Join(bin, "runtime"), `shift
while [ "$#" -gt 0 ]; do
  case "$1" in
    --bind) src="${2%%:*}"; test -e "$src" || exit 99; shift 2 ;;
    --*) shift ;;
    *) shift; break ;;
  esac
done
exec "$@"`)
	for name, content := range map[string]string{"queue.json": "[]", "history.json": "[]"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	h := &Handler{Config: Config{
		DataRootFolder: data, SingularityPath: filepath.Join(bin, "runtime"),
		SubmitPath: filepath.Join(bin, "submit"), QueuePath: filepath.Join(bin, "queue"),
		HistoryPath: filepath.Join(bin, "history"), RemovePath: filepath.Join(bin, "remove"),
		StatusPath: filepath.Join(bin, "status"), TailPath: filepath.Join(bin, "tail"),
	}}
	if err := h.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	return h, root
}

func call(t *testing.T, handler http.HandlerFunc, body any) *httptest.ResponseRecorder {
	t.Helper()
	payload, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	handler(w, httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(payload)))
	return w
}

func copySandboxInputs(t *testing.T, dir, sandbox string) {
	t.Helper()
	submit, err := os.ReadFile(filepath.Join(dir, "job.sub"))
	if err != nil {
		t.Fatal(err)
	}
	var inputs string
	for _, line := range strings.Split(string(submit), "\n") {
		if strings.HasPrefix(line, "transfer_input_files = ") {
			inputs = strings.TrimPrefix(line, "transfer_input_files = ")
		}
	}
	if inputs == "" {
		t.Fatal("missing transfer_input_files")
	}
	if err := os.Mkdir(sandbox, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range strings.Split(inputs, ",") {
		if !filepath.IsLocal(name) {
			t.Fatalf("unsafe input %q", name)
		}
		src, dst := filepath.Join(dir, name), filepath.Join(sandbox, name)
		info, err := os.Stat(src)
		if err != nil {
			t.Fatal(err)
		}
		if info.IsDir() {
			if err := os.Mkdir(dst, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.CopyFS(dst, os.DirFS(src)); err != nil {
				t.Fatal(err)
			}
		} else {
			data, err := os.ReadFile(src)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(dst, data, info.Mode().Perm()); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func samplePod() commonIL.RetrievedPodData {
	return commonIL.RetrievedPodData{
		Pod: v1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "default", UID: types.UID("uid-123")},
			Spec: v1.PodSpec{
				InitContainers: []v1.Container{{Name: "init", Image: "busybox", Command: []string{"sh", "-c", "echo initialized"}}},
				Containers: []v1.Container{{
					Name: "app", Image: "busybox", Command: []string{"sh", "-c", `printf '%s\n' "$APPTAINERENV_TOKEN" "$1"`, "sh"},
					Args:    []string{"$(TOKEN)"},
					EnvFrom: []v1.EnvFromSource{{SecretRef: &v1.SecretEnvSource{LocalObjectReference: v1.LocalObjectReference{Name: "secret"}}}},
				}},
			},
		},
		Containers: []commonIL.RetrievedContainer{{Name: "app", Secrets: []v1.Secret{{
			ObjectMeta: metav1.ObjectMeta{Name: "secret"}, Data: map[string][]byte{"TOKEN": []byte("hello 'world'")},
		}}}},
	}
}

func TestLifecycleAndPersistence(t *testing.T) {
	h, root := setup(t)
	data := samplePod()
	response := call(t, h.SubmitHandler, data)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"PodJID":"123.0"`) {
		t.Fatalf("submit: %d %s", response.Code, response.Body.String())
	}
	dir := filepath.Join(h.Config.DataRootFolder, "default", "uid-123")
	info, err := os.Stat(filepath.Join(dir, "container-app.sh"))
	if err != nil || info.Mode().Perm() != 0700 {
		t.Fatalf("private container script: %v %v", info, err)
	}
	submit, err := os.ReadFile(filepath.Join(dir, "job.sub"))
	if err != nil || !strings.Contains(string(submit), "should_transfer_files = YES") ||
		!strings.Contains(string(submit), "transfer_output_files = pod.state,init-init.out,run-app.out") ||
		!strings.Contains(string(submit), "request_cpus = 1") {
		t.Fatalf("invalid submit file %s: %v", submit, err)
	}
	sandbox := filepath.Join(root, "sandbox")
	copySandboxInputs(t, dir, sandbox)
	if err := os.Rename(dir, dir+".offline"); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/bash", "job.sh")
	cmd.Dir = sandbox
	out, runErr := cmd.CombinedOutput()
	if err := os.Rename(dir+".offline", dir); err != nil {
		t.Fatal(err)
	}
	if runErr != nil {
		t.Fatalf("job failed: %v: %s", runErr, out)
	}
	if err := os.WriteFile(filepath.Join(root, "queue.json"), []byte(`[{"JobStatus":2}]`), 0600); err != nil {
		t.Fatal(err)
	}
	logs := call(t, h.GetLogsHandler, commonIL.LogStruct{Namespace: "default", PodUID: "uid-123", ContainerName: "app"})
	if logs.Code != http.StatusOK || !strings.HasPrefix(logs.Body.String(), "hello 'world'\nhello 'world'\n") {
		t.Fatalf("logs: %d %q", logs.Code, logs.Body.String())
	}
	for _, name := range []string{"pod.state", "init-init.out", "run-app.out"} {
		content, err := os.ReadFile(filepath.Join(sandbox, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), content, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "queue.json"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "history.json"), []byte(`[{"JobStatus":4,"ExitCode":0,"JobStartDate":100,"CompletionDate":200}]`), 0600); err != nil {
		t.Fatal(err)
	}
	status := call(t, h.StatusHandler, []v1.Pod{data.Pod})
	var statuses []commonIL.PodStatus
	if status.Code != 200 || json.Unmarshal(status.Body.Bytes(), &statuses) != nil || len(statuses) != 1 {
		t.Fatalf("status: %d %s", status.Code, status.Body.String())
	}
	if len(statuses[0].InitContainers) != 1 || statuses[0].InitContainers[0].State.Terminated == nil || statuses[0].Containers[0].State.Terminated == nil || statuses[0].Containers[0].State.Terminated.ExitCode != 0 {
		t.Fatalf("unexpected container statuses: %+v", statuses[0])
	}
	// A fresh handler must rediscover the persisted job without submitting it again.
	fresh := &Handler{Config: h.Config}
	if err := fresh.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := call(t, fresh.SubmitHandler, data); got.Code != 200 {
		t.Fatalf("retry: %d %s", got.Code, got.Body.String())
	}
	count, err := os.ReadFile(filepath.Join(root, "submissions"))
	if err != nil || string(count) != "submit\n" {
		t.Fatalf("duplicate submit: %q %v", count, err)
	}
	if err := os.WriteFile(filepath.Join(root, "fail-remove"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "queue.json"), []byte(`[{"JobStatus":2}]`), 0600); err != nil {
		t.Fatal(err)
	}
	if got := call(t, fresh.StopHandler, data.Pod); got.Code != http.StatusBadGateway {
		t.Fatalf("failed removal: %d %s", got.Code, got.Body.String())
	}
	if _, err := readJobID(dir); err != nil {
		t.Fatalf("job mapping lost after failed removal: %v", err)
	}
	if err := os.Remove(filepath.Join(root, "fail-remove")); err != nil {
		t.Fatal(err)
	}
	if got := call(t, fresh.StopHandler, data.Pod); got.Code != 200 {
		t.Fatalf("delete: %d %s", got.Code, got.Body.String())
	}
	if got := call(t, fresh.StopHandler, data.Pod); got.Code != 200 {
		t.Fatalf("repeat delete: %d %s", got.Code, got.Body.String())
	}
}

func TestMaterializeVolumes(t *testing.T) {
	h, root := setup(t)
	data := samplePod()
	data.Pod.Spec.Volumes = []v1.Volume{
		{Name: "scratch", VolumeSource: v1.VolumeSource{EmptyDir: &v1.EmptyDirVolumeSource{}}},
		{Name: "token", VolumeSource: v1.VolumeSource{Projected: &v1.ProjectedVolumeSource{}}},
		{Name: "settings", VolumeSource: v1.VolumeSource{ConfigMap: &v1.ConfigMapVolumeSource{LocalObjectReference: v1.LocalObjectReference{Name: "config"}, Items: []v1.KeyToPath{{Key: "key", Path: "nested/file"}}}}},
	}
	data.Pod.Spec.InitContainers[0].VolumeMounts = []v1.VolumeMount{{Name: "scratch", MountPath: "/scratch"}}
	data.Pod.Spec.Containers[0].VolumeMounts = []v1.VolumeMount{
		{Name: "scratch", MountPath: "/scratch"},
		{Name: "token", MountPath: "/var/run/secrets", ReadOnly: true},
		{Name: "settings", MountPath: "/config"},
	}
	data.Containers[0].ProjectedVolumeMaps = []v1.ConfigMap{{ObjectMeta: metav1.ObjectMeta{Name: "token"}, Data: map[string]string{"token": "private"}}}
	data.Containers[0].ConfigMaps = []v1.ConfigMap{{ObjectMeta: metav1.ObjectMeta{Name: "config"}, Data: map[string]string{"key": "value"}}}
	if got := call(t, h.SubmitHandler, data); got.Code != 200 {
		t.Fatalf("submit: %d %s", got.Code, got.Body.String())
	}
	dir := filepath.Join(h.Config.DataRootFolder, "default", "uid-123")
	token := filepath.Join(dir, "volumes", "app", "token", "token")
	content, err := os.ReadFile(token)
	info, statErr := os.Stat(token)
	if err != nil || statErr != nil || string(content) != "private" || info.Mode().Perm() != 0600 {
		t.Fatalf("token: %q, %v, %v", content, err, statErr)
	}
	config, err := os.ReadFile(filepath.Join(dir, "volumes", "app", "settings", "nested", "file"))
	if err != nil || string(config) != "value" {
		t.Fatalf("config: %q %v", config, err)
	}
	for _, name := range []string{"app", "init"} {
		wrapper, err := os.ReadFile(filepath.Join(dir, "container-"+name+".sh"))
		if err != nil || !strings.Contains(string(wrapper), "volumes/shared/scratch:/scratch") || strings.Contains(string(wrapper), dir) {
			t.Fatalf("shared volume in %s: %s %v", name, wrapper, err)
		}
	}
	sandbox := filepath.Join(root, "sandbox")
	copySandboxInputs(t, dir, sandbox)
	if err := os.Rename(dir, dir+".offline"); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/bash", "job.sh")
	cmd.Dir = sandbox
	out, runErr := cmd.CombinedOutput()
	if err := os.Rename(dir+".offline", dir); err != nil {
		t.Fatal(err)
	}
	if runErr != nil {
		t.Fatalf("sandboxed volume job failed: %v: %s", runErr, out)
	}
}

func TestPodResourceAllocation(t *testing.T) {
	pod := samplePod().Pod
	pod.Spec.Containers = append(pod.Spec.Containers, v1.Container{Name: "other", Image: "busybox"})
	pod.Spec.Containers[0].Resources.Limits = v1.ResourceList{
		v1.ResourceCPU: resource.MustParse("1500m"), v1.ResourceMemory: resource.MustParse("256Mi"),
		"nvidia.com/gpu": resource.MustParse("1"),
	}
	pod.Spec.InitContainers[0].Resources.Limits = v1.ResourceList{
		v1.ResourceCPU: resource.MustParse("4"), v1.ResourceMemory: resource.MustParse("64Mi"),
	}
	got, err := batchsystem.PodResources(pod)
	if err != nil || got != (batchsystem.WorkloadResources{CPUMilli: 4000, Memory: 384 * 1024 * 1024, GPU: 1}) {
		t.Fatalf("resources: %+v, %v", got, err)
	}
}

func TestProjectedMissingToken(t *testing.T) {
	h, _ := setup(t)
	data := samplePod()
	data.Pod.Spec.Volumes = []v1.Volume{{Name: "token", VolumeSource: v1.VolumeSource{
		Projected: &v1.ProjectedVolumeSource{Sources: []v1.VolumeProjection{{ServiceAccountToken: &v1.ServiceAccountTokenProjection{Path: "token"}}}},
	}}}
	data.Pod.Spec.Containers[0].VolumeMounts = []v1.VolumeMount{{Name: "token", MountPath: "/var/run/secrets"}}
	data.Containers[0].ProjectedVolumeMaps = []v1.ConfigMap{{ObjectMeta: metav1.ObjectMeta{Name: "token"}}}
	if got := call(t, h.SubmitHandler, data); got.Code != http.StatusBadRequest || !strings.Contains(got.Body.String(), "missing") {
		t.Fatalf("missing token: %d %s", got.Code, got.Body.String())
	}
}

func TestRejectUnsupportedAndAmbiguousSubmission(t *testing.T) {
	h, root := setup(t)
	data := samplePod()
	data.Pod.Spec.Containers[0].ReadinessProbe = &v1.Probe{ProbeHandler: v1.ProbeHandler{HTTPGet: &v1.HTTPGetAction{Port: intstr.FromInt32(80)}}}
	if got := call(t, h.SubmitHandler, data); got.Code != http.StatusBadRequest {
		t.Fatalf("probe was not rejected: %d", got.Code)
	}
	data = samplePod()
	writeExecutable(t, h.Config.SubmitPath, "exit 1")
	if got := call(t, h.SubmitHandler, data); got.Code != http.StatusBadGateway {
		t.Fatalf("submit failure: %d %s", got.Code, got.Body.String())
	}
	writeExecutable(t, h.Config.SubmitPath, "echo '123.0 - 123.0'")
	if got := call(t, h.SubmitHandler, data); got.Code != http.StatusConflict {
		t.Fatalf("ambiguous retry: %d %s", got.Code, got.Body.String())
	}
	if got := call(t, h.StopHandler, data.Pod); got.Code != http.StatusConflict {
		t.Fatalf("ambiguous delete: %d %s", got.Code, got.Body.String())
	}
	if _, err := os.Stat(filepath.Join(root, "jobs", "default", "uid-123")); err != nil {
		t.Fatalf("ambiguous job directory removed: %v", err)
	}
}

func TestLogTailAndByteLimit(t *testing.T) {
	h, root := setup(t)
	data := samplePod()
	if got := call(t, h.SubmitHandler, data); got.Code != 200 {
		t.Fatalf("submit: %s", got.Body.String())
	}
	dir := filepath.Join(h.Config.DataRootFolder, "default", "uid-123")
	content := strings.Repeat("x", 5000) + "\nsecond\nthird"
	if err := os.WriteFile(filepath.Join(dir, "run-app.out"), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "queue.json"), []byte(`[{"JobStatus":4,"ExitCode":0}]`), 0600); err != nil {
		t.Fatal(err)
	}
	req := commonIL.LogStruct{Namespace: "default", PodUID: "uid-123", ContainerName: "app", Opts: commonIL.ContainerLogOpts{Tail: 2}}
	if got := call(t, h.GetLogsHandler, req); got.Code != 200 || got.Body.String() != "second\nthird" {
		t.Fatalf("tail: %d %q", got.Code, got.Body.String())
	}
	req.Opts = commonIL.ContainerLogOpts{LimitBytes: 3}
	if got := call(t, h.GetLogsHandler, req); got.Code != 200 || got.Body.String() != "xxx" {
		t.Fatalf("byte limit: %d %q", got.Code, got.Body.String())
	}
}

func TestRemoteSpoolRetrievesOutputOnce(t *testing.T) {
	h, root := setup(t)
	h.Config.ScheddName = "schedd.example"
	h.Config.CollectorHost = "collector.example"
	h.Config.TransferPath = filepath.Join(root, "bin", "transfer")
	data := samplePod()
	if got := call(t, h.SubmitHandler, data); got.Code != 200 {
		t.Fatalf("remote submit: %d %s", got.Code, got.Body.String())
	}
	args, err := os.ReadFile(filepath.Join(root, "submit.args"))
	if err != nil || !strings.Contains(string(args), "-pool\ncollector.example\n-remote\nschedd.example") {
		t.Fatalf("remote submit args: %q %v", args, err)
	}
	dir := filepath.Join(h.Config.DataRootFolder, "default", "uid-123")
	sandbox := filepath.Join(root, "sandbox")
	copySandboxInputs(t, dir, sandbox)
	cmd := exec.Command("/bin/bash", "job.sh")
	cmd.Dir = sandbox
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sandbox job: %v %s", err, out)
	}
	writeExecutable(t, h.Config.TransferPath, fmt.Sprintf("echo transfer >> %s\ncp %s/pod.state %s/run-app.out %s/init-init.out %s/",
		filepath.Join(root, "transfers"), sandbox, sandbox, sandbox, dir))
	if err := os.WriteFile(filepath.Join(root, "queue.json"), []byte(`[{"JobStatus":4,"ExitCode":0}]`), 0600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		got := call(t, h.StatusHandler, []v1.Pod{data.Pod})
		if got.Code != 200 || !strings.Contains(got.Body.String(), `"exitCode":0`) {
			t.Fatalf("spooled status: %d %s", got.Code, got.Body.String())
		}
	}
	logs := call(t, h.GetLogsHandler, commonIL.LogStruct{Namespace: "default", PodUID: "uid-123", ContainerName: "app"})
	if logs.Code != 200 || !strings.HasPrefix(logs.Body.String(), "hello 'world'") {
		t.Fatalf("retrieved logs: %d %q", logs.Code, logs.Body.String())
	}
	count, err := os.ReadFile(filepath.Join(root, "transfers"))
	if err != nil || string(count) != "transfer\n" {
		t.Fatalf("repeated transfer: %q %v", count, err)
	}
	args, err = os.ReadFile(filepath.Join(root, "queue.args"))
	if err != nil || !strings.Contains(string(args), "-pool\ncollector.example\n-name\nschedd.example") {
		t.Fatalf("remote queue args: %q %v", args, err)
	}
}

func TestRemoteSpoolFailureRequiresReconciliation(t *testing.T) {
	h, root := setup(t)
	h.Config.ScheddName = "schedd.example"
	h.Config.TransferPath = filepath.Join(root, "bin", "transfer")
	writeExecutable(t, h.Config.TransferPath, "exit 1")
	data := samplePod()
	if got := call(t, h.SubmitHandler, data); got.Code != 200 {
		t.Fatalf("submit: %d %s", got.Code, got.Body.String())
	}
	if err := os.WriteFile(filepath.Join(root, "queue.json"), []byte(`[{"JobStatus":4,"ExitCode":0}]`), 0600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		got := call(t, h.StatusHandler, []v1.Pod{data.Pod})
		if got.Code != http.StatusBadGateway || !strings.Contains(got.Body.String(), "reconciliation") {
			t.Fatalf("ambiguous transfer: %d %s", got.Code, got.Body.String())
		}
	}
}

func TestStatusAndLogErrors(t *testing.T) {
	h, root := setup(t)
	data := samplePod()
	if got := call(t, h.SubmitHandler, data); got.Code != 200 {
		t.Fatalf("submit: %s", got.Body.String())
	}
	if got := call(t, h.StatusHandler, []v1.Pod{data.Pod}); got.Code != http.StatusBadGateway {
		t.Fatalf("missing job must not be reported as success: %d", got.Code)
	}
	if err := os.WriteFile(filepath.Join(root, "queue.json"), []byte(`[{"JobStatus":5,"HoldReason":"out of resources"}]`), 0600); err != nil {
		t.Fatal(err)
	}
	got := call(t, h.StatusHandler, []v1.Pod{data.Pod})
	if got.Code != 200 || !strings.Contains(got.Body.String(), "JobHeld") {
		t.Fatalf("held job: %d %s", got.Code, got.Body.String())
	}
	logs := commonIL.LogStruct{Namespace: "default", PodUID: "uid-123", ContainerName: "app", Opts: commonIL.ContainerLogOpts{Follow: true}}
	if got := call(t, h.GetLogsHandler, logs); got.Code != http.StatusNotImplemented {
		t.Fatalf("follow must be rejected: %d", got.Code)
	}
}
