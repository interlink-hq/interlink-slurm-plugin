package slurm

import (
	"context"
	"net/http"

	"github.com/intertwin-eu/interlink-slurm-plugin/pkg/batchsystem"
)

var _ batchsystem.System = (*SidecarHandler)(nil)
var _ batchsystem.Backend = (*SidecarHandler)(nil)

// Initialize prepares the sidecar's persistent state and starts background
// gang maintenance when gang scheduling is enabled.
func (h *SidecarHandler) Initialize(ctx context.Context) error {
	if ctx != nil {
		h.Ctx = ctx
	}
	if h.Ctx == nil {
		h.Ctx = context.Background()
	}
	if h.JIDs == nil {
		jids := make(map[string]*JidStruct)
		h.JIDs = &jids
	}
	if h.GangTable == nil {
		h.GangTable = make(map[string]*GangEntry)
	}
	if err := h.CreateDirectories(); err != nil {
		return err
	}
	if err := h.LoadJIDs(); err != nil {
		return err
	}
	if h.Config.GangSchedulingEnabled {
		h.StartGangSweeper(h.Ctx)
	}
	return nil
}

// RegisterRoutes mounts the existing sidecar API handlers.
func (h *SidecarHandler) RegisterRoutes(mux *http.ServeMux) {
	batchsystem.RegisterRoutes(mux, h)
}
