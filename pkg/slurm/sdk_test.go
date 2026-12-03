package slurm

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	commonIL "github.com/interlink-hq/interlink/pkg/interlink"
	"github.com/intertwin-eu/interlink-slurm-plugin/pkg/batchsystem"
)

func TestSidecarSDKInitializesAndRegistersRoutes(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	h := &SidecarHandler{
		Config: SlurmConfig{DataRootFolder: filepath.Join(t.TempDir(), "jobs")},
	}
	if err := h.Initialize(ctx); err != nil {
		t.Fatalf("Initialize() error: %v", err)
	}
	if _, err := os.Stat(h.Config.DataRootFolder); err != nil {
		t.Fatalf("Initialize() did not create the data directory: %v", err)
	}
	if h.Ctx != ctx {
		t.Fatal("Initialize() did not retain the supplied context")
	}
	if h.JIDs == nil || h.GangTable == nil {
		t.Fatal("Initialize() did not initialize sidecar state")
	}

	mux := http.NewServeMux()
	batchsystem.RegisterRoutes(mux, h)
	for _, path := range []string{
		"/status",
		"/create",
		"/createPodGroup",
		"/delete",
		"/getLogs",
		"/system-info",
	} {
		_, pattern := mux.Handler(httptest.NewRequest(http.MethodPost, path, nil))
		if pattern != path {
			t.Errorf("route %q matched pattern %q", path, pattern)
		}
	}
}

func TestSDKPodGroupRouteSubmitsOneGang(t *testing.T) {
	h, _, _, sbatchCount := newPodGroupHandler(t, "echo 'Submitted batch job 42'")
	mux := http.NewServeMux()
	batchsystem.RegisterPodGroupCreate(mux, h)
	req := podGroupRequest(2)
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/createPodGroup", bytes.NewReader(body)))
	jids := createdJIDs(t, rec)
	if len(jids) != 2 || jids[0] != "42" || jids[1] != "42" {
		t.Fatalf("group JIDs = %v, want [42 42]", jids)
	}
	if count := countLines(t, sbatchCount); count != 1 {
		t.Fatalf("sbatch ran %d times, want 1", count)
	}
	for _, pod := range req.Pods {
		jid := (*h.JIDs)[string(pod.Pod.UID)]
		if jid == nil || jid.JID != "42" || !jid.Gang {
			t.Fatalf("JID for pod %s = %+v, want gang job 42", pod.Pod.UID, jid)
		}
	}
}

func TestSDKCreateRouteBuffersGang(t *testing.T) {
	h, _, _, sbatchCount := newPodGroupHandler(t, "echo 'Submitted batch job 42'")
	mux := http.NewServeMux()
	batchsystem.RegisterCreate(mux, h)

	for rank, uid := range []string{"head", "worker"} {
		pod := kueueMemberPod(uid, "group", rank, 2)
		body, err := json.Marshal(commonIL.RetrievedPodData{Pod: pod})
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/create", bytes.NewReader(body)))
		if rec.Code != http.StatusOK {
			t.Fatalf("create %s: status %d, body %s", uid, rec.Code, rec.Body.String())
		}
		var result CreateStruct
		if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		want := ""
		if rank == 1 {
			want = "42"
		}
		if result.PodUID != uid || result.PodJID != want {
			t.Fatalf("create %s: result %+v, want JID %q", uid, result, want)
		}
		if count := countLines(t, sbatchCount); count != rank {
			t.Fatalf("after member %d sbatch ran %d times, want %d", rank, count, rank)
		}
	}
	for _, uid := range []string{"head", "worker"} {
		jid := (*h.JIDs)[uid]
		if jid == nil || jid.JID != "42" || !jid.Gang {
			t.Fatalf("JID for pod %s = %+v, want gang job 42", uid, jid)
		}
	}
}

func TestSidecarSDKInitializeReturnsFilesystemErrors(t *testing.T) {
	root := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(root, []byte("file"), 0o600); err != nil {
		t.Fatal(err)
	}

	h := &SidecarHandler{Config: SlurmConfig{DataRootFolder: root}}
	if err := h.Initialize(context.Background()); err == nil {
		t.Fatal("Initialize() succeeded with a file as the data directory")
	}
}
