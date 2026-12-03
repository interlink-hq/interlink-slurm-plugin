package slurm

import (
	"context"
	"net/http"
)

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

// RegisterRoutes mounts the existing sidecar API handlers. Keeping the HTTP
// handlers as the implementation preserves shared behavior such as gang
// scheduling without duplicating lifecycle operations in an SDK adapter.
func (h *SidecarHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/status", h.StatusHandler)
	mux.HandleFunc("/create", h.SubmitHandler)
	mux.HandleFunc("/createPodGroup", h.CreatePodGroupHandler)
	mux.HandleFunc("/delete", h.StopHandler)
	mux.HandleFunc("/getLogs", h.GetLogsHandler)
	mux.HandleFunc("/system-info", h.SystemInfoHandler)
}
