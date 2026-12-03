package slurm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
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
	h.RegisterRoutes(mux)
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
