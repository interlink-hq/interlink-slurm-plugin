package pbs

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
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func executable(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
}

func setup(t *testing.T) (*Handler, string) {
	t.Helper()
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.Mkdir(bin, 0700); err != nil {
		t.Fatal(err)
	}
	executable(t, filepath.Join(bin, "qsub"), fmt.Sprintf("printf '%%s\\n' \"$@\" > %s\nprintf '123.server\\n'", filepath.Join(root, "args")))
	executable(t, filepath.Join(bin, "qstat"), "cat "+filepath.Join(root, "status.json"))
	executable(t, filepath.Join(bin, "qdel"), fmt.Sprintf("if [ -f %s ]; then echo failed >&2; exit 1; fi", filepath.Join(root, "fail-delete")))
	executable(t, filepath.Join(bin, "runtime"), "shift 5\nexec \"$@\"")
	if err := os.WriteFile(filepath.Join(root, "status.json"), []byte(`{"Jobs":{"123.server":{"job_state":"Q"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	h := &Handler{Config: Config{
		DataRootFolder: filepath.Join(root, "jobs"), SingularityPath: filepath.Join(bin, "runtime"),
		QsubPath: filepath.Join(bin, "qsub"), QstatPath: filepath.Join(bin, "qstat"),
		QdelPath: filepath.Join(bin, "qdel"), Queue: "test",
	}}
	if err := h.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	return h, root
}

func call(t *testing.T, handler http.HandlerFunc, body any) *httptest.ResponseRecorder {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	handler(w, httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(data)))
	return w
}

func pod() commonIL.RetrievedPodData {
	return commonIL.RetrievedPodData{Pod: v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: types.UID("uid-123")},
		Spec: v1.PodSpec{
			InitContainers: []v1.Container{{Name: "init", Image: "busybox", Command: []string{"sh", "-c", "echo init"}}},
			Containers: []v1.Container{{Name: "app", Image: "busybox", Command: []string{"sh", "-c", "printf hello"},
				Resources: v1.ResourceRequirements{Limits: v1.ResourceList{v1.ResourceCPU: resource.MustParse("1500m"), v1.ResourceMemory: resource.MustParse("256Mi")}}}},
		},
	}}
}

func setJob(t *testing.T, root, state string, exit int) {
	t.Helper()
	text := fmt.Sprintf(`{"Jobs":{"123.server":{"job_state":%q,"Exit_status":%d}}}`, state, exit)
	if err := os.WriteFile(filepath.Join(root, "status.json"), []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestPBSLifecycle(t *testing.T) {
	h, root := setup(t)
	data := pod()
	got := call(t, h.SubmitHandler, data)
	if got.Code != 200 || !strings.Contains(got.Body.String(), `"PodJID":"123.server"`) {
		t.Fatalf("submit: %d %s", got.Code, got.Body.String())
	}
	args, err := os.ReadFile(filepath.Join(root, "args"))
	if err != nil || !strings.Contains(string(args), "select=1:ncpus=2:mem=256mb") || !strings.Contains(string(args), "-q\ntest") {
		t.Fatalf("qsub args: %q %v", args, err)
	}
	if !strings.Contains(string(args), "-r\nn\n") {
		t.Fatalf("qsub did not disable reruns: %q", args)
	}
	dir := filepath.Join(h.Config.DataRootFolder, "default", "uid-123")
	if err := os.WriteFile(filepath.Join(dir, "pod.state"), []byte("start init\nexit init 0\nstart app\n"), 0600); err != nil {
		t.Fatal(err)
	}
	setJob(t, root, "R", 0)
	status := call(t, h.StatusHandler, []v1.Pod{data.Pod})
	var statuses []commonIL.PodStatus
	if status.Code != 200 || json.Unmarshal(status.Body.Bytes(), &statuses) != nil || len(statuses) != 1 ||
		statuses[0].Containers[0].State.Running == nil || statuses[0].InitContainers[0].State.Terminated == nil {
		t.Fatalf("running status: %d %s", status.Code, status.Body.String())
	}
	if err := os.WriteFile(filepath.Join(dir, "pod.state"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("/bin/bash", filepath.Join(dir, "job.pbs")).CombinedOutput(); err != nil {
		t.Fatalf("job failed: %v: %s", err, out)
	}
	setJob(t, root, "F", 0)
	status = call(t, h.StatusHandler, []v1.Pod{data.Pod})
	if status.Code != 200 || json.Unmarshal(status.Body.Bytes(), &statuses) != nil ||
		statuses[0].Containers[0].State.Terminated == nil || statuses[0].Containers[0].State.Terminated.ExitCode != 0 {
		t.Fatalf("completed status: %d %s", status.Code, status.Body.String())
	}
	logs := call(t, h.GetLogsHandler, commonIL.LogStruct{Namespace: "default", PodUID: "uid-123", ContainerName: "app"})
	if logs.Code != 200 || !strings.HasPrefix(logs.Body.String(), "hello") {
		t.Fatalf("logs: %d %q", logs.Code, logs.Body.String())
	}
	restarted := &Handler{Config: h.Config}
	if err := restarted.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := call(t, restarted.SubmitHandler, data); got.Code != 200 || !strings.Contains(got.Body.String(), "123.server") {
		t.Fatalf("recovery: %d %s", got.Code, got.Body.String())
	}
	setJob(t, root, "R", 0)
	if err := os.WriteFile(filepath.Join(root, "fail-delete"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if got := call(t, restarted.StopHandler, data.Pod); got.Code != http.StatusBadGateway {
		t.Fatalf("failed qdel: %d %s", got.Code, got.Body.String())
	}
	if _, err := readJobID(dir); err != nil {
		t.Fatalf("mapping removed after failed qdel: %v", err)
	}
	setJob(t, root, "F", 0)
	if got := call(t, restarted.StopHandler, data.Pod); got.Code != 200 {
		t.Fatalf("completed job deletion: %d %s", got.Code, got.Body.String())
	}
	if got := call(t, restarted.StopHandler, data.Pod); got.Code != 200 {
		t.Fatalf("repeat deletion: %d %s", got.Code, got.Body.String())
	}
}

func TestFailureAndReconciliation(t *testing.T) {
	h, root := setup(t)
	data := pod()
	executable(t, h.Config.QsubPath, "exit 1")
	if got := call(t, h.SubmitHandler, data); got.Code != http.StatusBadGateway {
		t.Fatalf("qsub failure: %d %s", got.Code, got.Body.String())
	}
	if got := call(t, h.SubmitHandler, data); got.Code != http.StatusConflict {
		t.Fatalf("ambiguous retry: %d %s", got.Code, got.Body.String())
	}
	if got := call(t, h.StopHandler, data.Pod); got.Code != http.StatusConflict {
		t.Fatalf("ambiguous deletion: %d %s", got.Code, got.Body.String())
	}
	if _, err := os.Stat(filepath.Join(root, "jobs", "default", "uid-123")); err != nil {
		t.Fatal(err)
	}
}

func TestPBSInvalidStateAndUnsupportedFeatures(t *testing.T) {
	h, root := setup(t)
	data := pod()
	data.Pod.Spec.Containers[0].ReadinessProbe = &v1.Probe{}
	if got := call(t, h.SubmitHandler, data); got.Code != http.StatusBadRequest {
		t.Fatalf("probe was not rejected: %d", got.Code)
	}
	data = pod()
	if got := call(t, h.SubmitHandler, data); got.Code != 200 {
		t.Fatalf("submit: %s", got.Body.String())
	}
	setJob(t, root, "?", 0)
	if got := call(t, h.StatusHandler, []v1.Pod{data.Pod}); got.Code != http.StatusBadGateway {
		t.Fatalf("invalid scheduler state: %d", got.Code)
	}
	req := commonIL.LogStruct{Namespace: "default", PodUID: "uid-123", ContainerName: "app", Opts: commonIL.ContainerLogOpts{Follow: true}}
	if got := call(t, h.GetLogsHandler, req); got.Code != http.StatusNotImplemented {
		t.Fatalf("unsupported follow: %d", got.Code)
	}
}
