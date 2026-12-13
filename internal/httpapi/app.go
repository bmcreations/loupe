package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/bmcreations/loupe/internal/target"
)

// AppPIDResponse is GET /api/app?package=<name>'s 200: the app asked about and
// its process ID on the target.
type AppPIDResponse struct {
	Package string `json:"package"`
	PID     int    `json:"pid"`
}

// handleApp reports the foreground activity: what is on screen right now,
// without touching the video path. With ?package=<name> it reports that running
// app's process ID instead, and needs no claim: it reads.
func (s *Server) handleApp(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		writeJSON(w, http.StatusMethodNotAllowed, ErrorResponse{Error: "method not allowed"})
		return
	}

	t, ok := s.agentTarget(w, r)
	if !ok {
		return
	}
	if name := r.URL.Query().Get("package"); name != "" {
		s.appPID(w, r, t, name)
		return
	}
	ai, ok := t.(target.AppInfo)
	if !ok {
		writeJSON(w, http.StatusNotImplemented, ErrorResponse{
			Error: fmt.Sprintf("target %q has no foreground app", t.ID()),
		})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), agentTimeout)
	defer cancel()

	app, err := ai.ForegroundApp(ctx)
	if err != nil {
		s.traceAgent(r, t.ID(), "app", err)
		writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: err.Error()})
		return
	}

	s.traceAgent(r, t.ID(), "app", nil)
	writeJSON(w, http.StatusOK, app)
}

// appPID answers ?package=<name>: 400 for a name that failed its pattern check,
// 409 appNotRunning for an app with no process, 501 for a target that
// cannot look one up.
func (s *Server) appPID(w http.ResponseWriter, r *http.Request, t target.Target, name string) {
	pf, ok := t.(target.AppPIDFinder)
	if !ok {
		writeJSON(w, http.StatusNotImplemented, ErrorResponse{
			Error: fmt.Sprintf("target %q cannot look up an app's process", t.ID()),
		})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), agentTimeout)
	defer cancel()
	pid, err := pf.AppPID(ctx, name)
	s.traceAgent(r, t.ID(), "app", err)
	switch {
	case errors.Is(err, target.ErrBadLaunchName):
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: err.Error()})
	case errors.Is(err, target.ErrAppNotRunning):
		writeJSON(w, http.StatusConflict, ErrorResponse{Error: err.Error(), Code: ErrCodeAppNotRunning})
	case err != nil:
		writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: err.Error()})
	default:
		writeJSON(w, http.StatusOK, AppPIDResponse{Package: name, PID: pid})
	}
}

// AppsResponse is the body of GET /api/apps.
type AppsResponse struct {
	// Apps are the installed apps, sorted by package; empty, not null,
	// when there are none.
	Apps []target.InstalledApp `json:"apps"`
}

// handleApps lists a target's installed apps: 501 for a target that cannot
// list them, 502 when the list cannot be read.
func (s *Server) handleApps(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		writeJSON(w, http.StatusMethodNotAllowed, ErrorResponse{Error: "method not allowed"})
		return
	}
	t, ok := s.agentTarget(w, r)
	if !ok {
		return
	}
	al, ok := t.(target.AppLister)
	if !ok {
		writeJSON(w, http.StatusNotImplemented, ErrorResponse{
			Error: fmt.Sprintf("target %q cannot list its apps", t.ID()),
		})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), agentTimeout)
	defer cancel()
	apps, err := al.InstalledApps(ctx)
	if err != nil {
		s.traceAgent(r, t.ID(), "apps", err)
		writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: err.Error()})
		return
	}
	if apps == nil {
		apps = []target.InstalledApp{}
	}
	s.traceAgent(r, t.ID(), "apps", nil)
	writeJSON(w, http.StatusOK, AppsResponse{Apps: apps})
}
