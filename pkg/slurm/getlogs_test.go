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
)

// twoLines is a log of two lines, each with its newline.
const twoLines = "a\nb\n"

// Tail and LimitBytes select what a kubelet does: the last Tail lines, a last
// line without its newline counted as one, or the first LimitBytes bytes.
func TestCutLogs(t *testing.T) {
	for _, tt := range []struct {
		name, in    string
		tail, limit int
		want        string
	}{
		{"tail of a log ending in a newline", "a\nb\nc\nd\n", 3, 0, "b\nc\nd\n"},
		{"tail with a last line unfinished", "a\nb\nc\nd", 2, 0, "c\nd"},
		{"tail longer than the log", twoLines, 5, 0, twoLines},
		{"tail one more than the lines", twoLines, 3, 0, twoLines},
		{"tail of one", twoLines, 1, 0, "b\n"},
		{"empty log", "", 3, 0, ""},
		{"first bytes", "0123456789", 0, 4, "0123"},
		{"limit as long as the log", "0123", 0, 4, "0123"},
		{"limit longer than the log", "0123", 0, 10, "0123"},
		{"neither", twoLines, 0, 0, twoLines},
	} {
		if got := cutLogs([]byte(tt.in), tt.tail, tt.limit); got != tt.want {
			t.Errorf("%s: cutLogs(%q, %d, %d) = %q, want %q", tt.name, tt.in, tt.tail, tt.limit, got, tt.want)
		}
	}
}

// /getLogs answers a tail of one line more than the log, or a byte limit as long
// as it, with the whole log instead of panicking.
func TestGetLogsTailAndLimitBytes(t *testing.T) {
	dataRoot := t.TempDir() + "/"
	dir := dataRoot + testNamespace + "-uid-logs"
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"job.out": "", "run-" + testContainer + ".out": twoLines} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	jids := map[string]*JidStruct{}
	h := &SidecarHandler{Config: SlurmConfig{DataRootFolder: dataRoot}, JIDs: &jids, Ctx: context.Background()}
	for _, tt := range []struct {
		opts commonIL.ContainerLogOpts
		want string
	}{
		{commonIL.ContainerLogOpts{Tail: 3}, twoLines},
		{commonIL.ContainerLogOpts{Tail: 1}, "b\n"},
		{commonIL.ContainerLogOpts{LimitBytes: 4}, twoLines},
		{commonIL.ContainerLogOpts{LimitBytes: 2}, "a\n"},
	} {
		body, err := json.Marshal(commonIL.LogStruct{Namespace: testNamespace, PodUID: "uid-logs", ContainerName: testContainer, Opts: tt.opts})
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		h.GetLogsHandler(rec, httptest.NewRequest(http.MethodGet, "/getLogs", bytes.NewReader(body)))
		if rec.Code != http.StatusOK || rec.Body.String() != tt.want {
			t.Errorf("tail %d, limit %d: %d %q, want %q", tt.opts.Tail, tt.opts.LimitBytes, rec.Code, rec.Body.String(), tt.want)
		}
	}
}
