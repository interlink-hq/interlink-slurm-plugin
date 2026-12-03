package main

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/intertwin-eu/interlink-slurm-plugin/pkg/batchsystem"
)

type blockingBackend struct {
	batchsystem.Backend
	started chan struct{}
	release chan struct{}
}

func (blockingBackend) Initialize(context.Context) error { return nil }
func (b blockingBackend) SubmitHandler(w http.ResponseWriter, _ *http.Request) {
	close(b.started)
	<-b.release
	w.WriteHeader(http.StatusOK)
}

func TestServeBatchBackendWaitsForActiveHandlersOnShutdown(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "sidecar.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	backend := blockingBackend{started: make(chan struct{}), release: make(chan struct{})}
	serveDone := make(chan struct{})
	go func() {
		serveBatchBackendWithContext(backend, "unix://"+socket, "", ctx)
		close(serveDone)
	}()
	deadline := time.Now().Add(time.Second)
	for {
		if _, err := os.Stat(socket); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("server socket was not created")
		}
		time.Sleep(time.Millisecond)
	}

	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}}
	responseDone := make(chan error, 1)
	go func() {
		response, err := client.Get("http://unix/create")
		if err == nil {
			response.Body.Close()
		}
		responseDone <- err
	}()
	select {
	case <-backend.started:
	case <-time.After(time.Second):
		t.Fatal("request handler did not start")
	}

	cancel()
	select {
	case <-serveDone:
		t.Fatal("server returned before the active handler completed")
	case <-time.After(100 * time.Millisecond):
	}
	close(backend.release)
	select {
	case <-serveDone:
	case <-time.After(time.Second):
		t.Fatal("server did not return after the active handler completed")
	}
	if err := <-responseDone; err != nil {
		t.Fatalf("request failed: %v", err)
	}
}
