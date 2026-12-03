package batchsystem

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

type fakeSystem struct{}

func (fakeSystem) Initialize(context.Context) error { return nil }
func (fakeSystem) SubmitHandler(w http.ResponseWriter, _ *http.Request) {
	w.Write([]byte("create"))
}
func (fakeSystem) CreatePodGroupHandler(w http.ResponseWriter, _ *http.Request) {
	w.Write([]byte("group"))
}
func (fakeSystem) StopHandler(w http.ResponseWriter, _ *http.Request) {
	w.Write([]byte("delete"))
}
func (fakeSystem) StatusHandler(w http.ResponseWriter, _ *http.Request) {
	w.Write([]byte("status"))
}
func (fakeSystem) GetLogsHandler(w http.ResponseWriter, _ *http.Request) {
	w.Write([]byte("logs"))
}
func (fakeSystem) SystemInfoHandler(w http.ResponseWriter, _ *http.Request) {
	w.Write([]byte("info"))
}

var _ Backend = fakeSystem{}

type legacySystem struct{}

func (legacySystem) Initialize(context.Context) error { return nil }
func (legacySystem) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/legacy", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
}

var _ System = legacySystem{}

func TestLegacySystemRegistration(t *testing.T) {
	var system System = legacySystem{}
	mux := http.NewServeMux()
	system.RegisterRoutes(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/legacy", nil))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("got status %d, want %d", rec.Code, http.StatusNoContent)
	}
}

func TestRegisterOperations(t *testing.T) {
	system := fakeSystem{}
	tests := []struct {
		path, want string
		register   func(*http.ServeMux)
	}{
		{"/create", "create", func(m *http.ServeMux) { RegisterCreate(m, struct{ Creator }{system}) }},
		{"/createPodGroup", "group", func(m *http.ServeMux) { RegisterPodGroupCreate(m, struct{ PodGroupCreator }{system}) }},
		{"/delete", "delete", func(m *http.ServeMux) { RegisterDelete(m, struct{ Deleter }{system}) }},
		{"/status", "status", func(m *http.ServeMux) { RegisterStatus(m, struct{ StatusProvider }{system}) }},
		{"/getLogs", "logs", func(m *http.ServeMux) { RegisterLogs(m, struct{ LogProvider }{system}) }},
		{"/system-info", "info", func(m *http.ServeMux) { RegisterSystemInfo(m, struct{ SystemInfoProvider }{system}) }},
	}

	for _, tc := range tests {
		t.Run(tc.path, func(t *testing.T) {
			mux := http.NewServeMux()
			tc.register(mux)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, tc.path, nil))
			if rec.Code != http.StatusOK || rec.Body.String() != tc.want {
				t.Fatalf("got status %d and body %q, want 200 and %q", rec.Code, rec.Body.String(), tc.want)
			}
			for _, other := range tests {
				if other.path != tc.path {
					rec := httptest.NewRecorder()
					mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, other.path, nil))
					if rec.Code != http.StatusNotFound {
						t.Errorf("unregistered path %q returned %d", other.path, rec.Code)
					}
				}
			}
		})
	}

	t.Run("all", func(t *testing.T) {
		mux := http.NewServeMux()
		RegisterRoutes(mux, struct{ Operations }{system})
		for _, tc := range tests {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, tc.path, nil))
			if rec.Code != http.StatusOK || rec.Body.String() != tc.want {
				t.Errorf("%s: got status %d and body %q, want 200 and %q", tc.path, rec.Code, rec.Body.String(), tc.want)
			}
		}
	})
}
