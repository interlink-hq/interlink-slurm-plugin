package pbs

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/intertwin-eu/interlink-slurm-plugin/pkg/batchsystem"
)

// Handler implements the InterLink sidecar API for OpenPBS.
type Handler struct {
	Config Config
	mu     sync.Mutex
}

var _ batchsystem.Backend = (*Handler)(nil)
var jobIDPattern = regexp.MustCompile(`^[0-9]+(?:\.[A-Za-z0-9][A-Za-z0-9._-]*)?$`)
var queuePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

func (h *Handler) Initialize(context.Context) error {
	if err := h.Config.validate(); err != nil {
		return err
	}
	return batchsystem.InitializeWorkloadRoot(h.Config.DataRootFolder)
}

func (h *Handler) run(ctx context.Context, program string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, program, args...)
	out, err := cmd.Output()
	if err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			return nil, fmt.Errorf("%s failed: %w: %s", program, err, strings.TrimSpace(string(exit.Stderr)))
		}
		return nil, fmt.Errorf("%s failed: %w", program, err)
	}
	return out, nil
}

func readJobID(dir string) (string, error) {
	data, err := os.ReadFile(filepath.Join(dir, "job.id"))
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(data))
	if !jobIDPattern.MatchString(id) {
		return "", fmt.Errorf("invalid PBS job ID %q", id)
	}
	return id, nil
}

type job struct {
	State      string `json:"job_state"`
	ExitStatus *int32 `json:"Exit_status"`
	Comment    string `json:"comment"`
}

func (h *Handler) lookup(ctx context.Context, id string) (job, error) {
	out, err := h.run(ctx, h.Config.QstatPath, "-xf", "-F", "json", id)
	if err != nil {
		return job{}, err
	}
	var response struct {
		Jobs map[string]job `json:"Jobs"`
	}
	if err := json.Unmarshal(out, &response); err != nil {
		return job{}, fmt.Errorf("invalid qstat response: %w", err)
	}
	j, ok := response.Jobs[id]
	if !ok {
		return job{}, fmt.Errorf("job %s not found in qstat response", id)
	}
	switch j.State {
	case "Q", "W", "T", "R", "E", "H", "S", "U", "F", "C", "M":
		return j, nil
	default:
		return job{}, fmt.Errorf("unknown PBS job state %q for %s", j.State, id)
	}
}

func ceilDiv(n, d int64) int64 {
	if n%d == 0 {
		return n / d
	}
	return n/d + 1
}
