package batchsystem

import (
	"context"
	"net/http"
)

// Initializer prepares the backend before it serves requests.
type Initializer interface {
	Initialize(context.Context) error
}

// Creator handles creation of individual pods, including buffered gang members.
type Creator interface {
	SubmitHandler(http.ResponseWriter, *http.Request)
}

// PodGroupCreator handles creation of complete pod groups.
type PodGroupCreator interface {
	CreatePodGroupHandler(http.ResponseWriter, *http.Request)
}

// Deleter handles pod deletion.
type Deleter interface {
	StopHandler(http.ResponseWriter, *http.Request)
}

// StatusProvider handles pod status and cluster resource requests.
type StatusProvider interface {
	StatusHandler(http.ResponseWriter, *http.Request)
}

// LogProvider handles container log requests, including streaming responses.
type LogProvider interface {
	GetLogsHandler(http.ResponseWriter, *http.Request)
}

// SystemInfoProvider handles system health requests.
type SystemInfoProvider interface {
	SystemInfoHandler(http.ResponseWriter, *http.Request)
}

// Operations combines the sidecar's HTTP operations. Each can also be
// registered separately using its narrower interface.
type Operations interface {
	Creator
	PodGroupCreator
	Deleter
	StatusProvider
	LogProvider
	SystemInfoProvider
}

// System is the original initialization and route registration contract.
type System interface {
	Initializer
	RegisterRoutes(*http.ServeMux)
}

// Backend combines initialization and the individual sidecar HTTP operations.
type Backend interface {
	Initializer
	Operations
}

// RegisterCreate registers the individual pod creation endpoint.
func RegisterCreate(mux *http.ServeMux, handler Creator) {
	mux.HandleFunc("/create", handler.SubmitHandler)
}

// RegisterPodGroupCreate registers the pod group creation endpoint.
func RegisterPodGroupCreate(mux *http.ServeMux, handler PodGroupCreator) {
	mux.HandleFunc("/createPodGroup", handler.CreatePodGroupHandler)
}

// RegisterDelete registers the pod deletion endpoint.
func RegisterDelete(mux *http.ServeMux, handler Deleter) {
	mux.HandleFunc("/delete", handler.StopHandler)
}

// RegisterStatus registers the pod status endpoint.
func RegisterStatus(mux *http.ServeMux, handler StatusProvider) {
	mux.HandleFunc("/status", handler.StatusHandler)
}

// RegisterLogs registers the container logs endpoint.
func RegisterLogs(mux *http.ServeMux, handler LogProvider) {
	mux.HandleFunc("/getLogs", handler.GetLogsHandler)
}

// RegisterSystemInfo registers the system health endpoint.
func RegisterSystemInfo(mux *http.ServeMux, handler SystemInfoProvider) {
	mux.HandleFunc("/system-info", handler.SystemInfoHandler)
}

// RegisterRoutes registers the full set of sidecar endpoints on mux.
func RegisterRoutes(mux *http.ServeMux, system Operations) {
	RegisterCreate(mux, system)
	RegisterPodGroupCreate(mux, system)
	RegisterDelete(mux, system)
	RegisterStatus(mux, system)
	RegisterLogs(mux, system)
	RegisterSystemInfo(mux, system)
}
