package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"mime"
	"net/http"

	"github.com/bmcreations/loupe/internal/extmgr"
)

// Managed extensions are ones loupe fetches, builds and runs itself, as
// children it restarts and stops with it (internal/extmgr). They register
// here like any other extension; these routes only add and remove them.
//
// Adding one runs code from a repository on this Mac with loupe's token, so
// only the master token, in the Authorization header, from this machine may:
// not a paired session, not a caller on the LAN or tailnet, not a request a
// proxy relayed, and not a web page. See docs/extensions.md, "Managed
// extensions".

// ManagedExtensions is what the routes need of extmgr.Manager.
type ManagedExtensions interface {
	Add(ctx context.Context, req extmgr.AddRequest) (extmgr.Status, error)
	Remove(ctx context.Context, name string) error
	List() []extmgr.Status
}

// ManagedExtensionRequest is POST /api/extensions/managed's body.
type ManagedExtensionRequest struct {
	// Name is the extension's name: one loupe's index lists, or, with URL,
	// the name to give it. Empty with URL takes it from the repo's name.
	Name string `json:"name,omitempty"`
	// URL is a repository the index doesn't list.
	URL string `json:"url,omitempty"`
	// Ref is a branch, tag or commit to track in place of the index's pin,
	// or the repo's default branch for one added by URL.
	Ref string `json:"ref,omitempty"`
	// Env is what the build and the extension run with, beyond loupe's
	// own: only JAVA_HOME, ANDROID_HOME, ANDROID_SDK_ROOT, ANDROID_NDK_HOME
	// and PATH.
	Env map[string]string `json:"env,omitempty"`
}

// maxManagedBody bounds POST /api/extensions/managed's body. Env carries a
// PATH, so it is larger than the registry's.
const maxManagedBody = 64 << 10

// SetManagedExtensions gives the server the extensions it manages. Call it
// before serving.
func (s *Server) SetManagedExtensions(m ManagedExtensions) { s.managed = m }

// RegisteredExtensions is every live registration, as name to the URL it
// registered from: what extmgr checks a name against before it starts one.
func (s *Server) RegisteredExtensions() map[string]string {
	x := s.exts
	x.mu.Lock()
	defer x.mu.Unlock()
	x.expireLocked()
	out := make(map[string]string, len(x.all))
	for name, e := range x.all {
		out[name] = e.target.String()
	}
	return out
}

// DropExtension removes name's registration, for an extension extmgr has
// stopped without it saying so itself.
func (s *Server) DropExtension(name string) { s.exts.remove(name) }

// managedList is what GET /api/extensions reports as managed.
func (s *Server) managedList() []extmgr.Status {
	if s.managed == nil {
		return nil
	}
	return s.managed.List()
}

// handleManagedExtensions adds or removes a managed extension.
//
//	POST   /api/extensions/managed  {"name", "url", "ref", "env"}
//	DELETE /api/extensions/managed?name=
func (s *Server) handleManagedExtensions(w http.ResponseWriter, r *http.Request) {
	if why := s.managedRefusal(r); why != "" {
		writeJSON(w, http.StatusForbidden, ErrorResponse{Error: why})
		return
	}
	if s.managed == nil {
		writeJSON(w, http.StatusServiceUnavailable, ErrorResponse{Error: "this loupe does not manage extensions"})
		return
	}
	switch r.Method {
	case http.MethodPost:
		if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/json" {
			writeJSON(w, http.StatusUnsupportedMediaType, ErrorResponse{Error: "the body must be application/json"})
			return
		}
		var req ManagedExtensionRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxManagedBody)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "bad body: " + err.Error()})
			return
		}
		st, err := s.managed.Add(r.Context(), extmgr.AddRequest{Name: req.Name, URL: req.URL, Ref: req.Ref, Env: req.Env})
		if err != nil {
			writeManagedError(w, err, http.StatusBadGateway)
			return
		}
		writeJSON(w, http.StatusOK, st)
	case http.MethodDelete:
		if err := s.managed.Remove(r.Context(), r.URL.Query().Get("name")); err != nil {
			writeManagedError(w, err, http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, OKResponse{OK: true})
	}
}

// relayHeaders are set by a reverse proxy, such as tailscale serve, whose
// requests reach loupe from loopback on behalf of a caller elsewhere.
var relayHeaders = []string{"X-Forwarded-For", "Forwarded", "X-Real-IP", "Tailscale-User-Login"}

// managedRefusal answers why r may not add or remove a managed extension, or
// "" when it may. The token must be the master token in the Authorization
// header, which a browser does not send on its own: a cookie or ?token= would
// let any page the person opens make the request.
func (s *Server) managedRefusal(r *http.Request) string {
	if s.token == "" {
		return "managed extensions are off while loupe runs with -no-auth"
	}
	if !s.tokenMatches(bearer(r)) || !isLoopbackAddr(r.RemoteAddr) {
		return "managed extensions take the master token from this machine"
	}
	for _, h := range relayHeaders {
		if r.Header.Get(h) != "" {
			return "managed extensions take no request a proxy relayed (" + h + ")"
		}
	}
	if r.Header.Get("Origin") != "" {
		return "managed extensions take no request from a web page"
	}
	return ""
}

// writeManagedError answers with the status extmgr's error calls for, or
// otherwise: a fetch, build or start that failed for Add, and a stop or
// store write for Remove.
func writeManagedError(w http.ResponseWriter, err error, otherwise int) {
	body := ErrorResponse{Error: err.Error()}
	status := otherwise
	if _, ok := errors.AsType[*extmgr.InvalidError](err); ok {
		status = http.StatusBadRequest
	} else if u, ok := errors.AsType[*extmgr.UnknownError](err); ok {
		status, body.Names = http.StatusNotFound, u.Names
	} else if errors.Is(err, extmgr.ErrNotManaged) {
		status = http.StatusNotFound
	} else if _, ok := errors.AsType[*extmgr.RegisteredElsewhereError](err); ok {
		status = http.StatusConflict
	} else if errors.Is(err, extmgr.ErrShutdown) {
		status = http.StatusServiceUnavailable
	}
	writeJSON(w, status, body)
}
