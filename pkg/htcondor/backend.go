package htcondor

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

// Handler implements the InterLink sidecar API for HTCondor.
type Handler struct {
	Config Config
	mu     sync.Mutex
}

var _ batchsystem.Backend = (*Handler)(nil)
var jobIDPattern = regexp.MustCompile(`^[0-9]+\.0$`)

func (h *Handler) Initialize(context.Context) error {
	if err := h.Config.validate(); err != nil {
		return err
	}
	return batchsystem.InitializeWorkloadRoot(h.Config.DataRootFolder)
}

func (h *Handler) podDir(namespace, uid string) (string, error) {
	return batchsystem.WorkloadDirectory(h.Config.DataRootFolder, namespace, uid)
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

func (h *Handler) schedulerArgs(includeSchedd bool) []string {
	var args []string
	if h.Config.CollectorHost != "" {
		args = append(args, "-pool", h.Config.CollectorHost)
	}
	if includeSchedd && h.Config.ScheddName != "" {
		args = append(args, "-name", h.Config.ScheddName)
	}
	return args
}

func (h *Handler) retrieveOutput(ctx context.Context, dir, id string, ad jobAd) error {
	if ad.JobStatus != 4 {
		return nil
	}
	if _, err := os.Stat(filepath.Join(dir, "job.spool")); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	complete := filepath.Join(dir, "output.retrieved")
	if _, err := os.Stat(complete); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	pending := filepath.Join(dir, "output.retrieving")
	file, err := os.OpenFile(pending, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		if os.IsExist(err) {
			return fmt.Errorf("spooled output retrieval requires reconciliation")
		}
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	args := append(h.schedulerArgs(true), id)
	if _, err := h.run(ctx, h.Config.TransferPath, args...); err != nil {
		return fmt.Errorf("spooled output retrieval outcome unknown; reconciliation required: %w", err)
	}
	if err := os.Rename(pending, complete); err != nil {
		return fmt.Errorf("spooled output retrieved but completion could not be recorded: %w", err)
	}
	return nil
}

func readJobID(dir string) (string, error) {
	data, err := os.ReadFile(filepath.Join(dir, "job.id"))
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(data))
	if !jobIDPattern.MatchString(id) {
		return "", fmt.Errorf("invalid persisted HTCondor job ID %q", id)
	}
	return id, nil
}

type jobAd struct {
	JobStatus      int    `json:"JobStatus"`
	ExitCode       *int32 `json:"ExitCode"`
	ExitBySignal   bool   `json:"ExitBySignal"`
	ExitSignal     int32  `json:"ExitSignal"`
	JobStartDate   int64  `json:"JobStartDate"`
	CompletionDate int64  `json:"CompletionDate"`
	HoldReason     string `json:"HoldReason"`
}

func (h *Handler) lookup(ctx context.Context, id string) (jobAd, error) {
	for _, command := range []string{h.Config.QueuePath, h.Config.HistoryPath} {
		args := append(h.schedulerArgs(true), id, "-json")
		out, err := h.run(ctx, command, args...)
		if err != nil {
			return jobAd{}, err
		}
		// condor_q -json emits no output when there are no matching jobs.
		if len(strings.TrimSpace(string(out))) == 0 {
			continue
		}
		var ads []jobAd
		if err := json.Unmarshal(out, &ads); err != nil {
			return jobAd{}, fmt.Errorf("invalid %s response: %w", command, err)
		}
		if len(ads) > 1 {
			return jobAd{}, fmt.Errorf("%s returned multiple jobs for %s", command, id)
		}
		if len(ads) == 1 {
			if ads[0].JobStatus < 1 || ads[0].JobStatus > 7 {
				return jobAd{}, fmt.Errorf("%s returned invalid job status %d for %s", command, ads[0].JobStatus, id)
			}
			return ads[0], nil
		}
	}
	return jobAd{}, fmt.Errorf("job %s not found in queue or history", id)
}
