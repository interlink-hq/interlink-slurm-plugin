package batchsystem

import (
	"context"
	"net/http"
)

// System is a batch-system implementation that can be initialized and mounted
// into the InterLink API server without exposing its internal lifecycle logic.
type System interface {
	Initialize(context.Context) error
	RegisterRoutes(*http.ServeMux)
}
