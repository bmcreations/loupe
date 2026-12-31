package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/bmcreations/loupe/internal/pairing"
	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/android/apksim"
)

// ScopedPairingRequest goes to its own route so an older server cannot
// silently ignore the restrictions and issue an ordinary pairing code.
type ScopedPairingRequest struct {
	Kind           string   `json:"kind"`
	Label          string   `json:"label,omitempty"`
	Targets        []string `json:"targets,omitempty"`
	Prefixes       []string `json:"prefixes,omitempty"`
	Perm           string   `json:"perm"`
	NoInstall      bool     `json:"noInstall,omitempty"`
	DisposableOnly bool     `json:"disposableOnly,omitempty"`
	TTLSeconds     int      `json:"ttlSeconds,omitempty"`
}

func (s *Server) handleScopedPairing(w http.ResponseWriter, r *http.Request) {
	if s.pairingOff(w) {
		return
	}
	if credOf(r).method != credMaster || s.token == "" {
		writeJSON(w, http.StatusForbidden, ErrorResponse{Error: "scoped pairing requires the master token"})
		return
	}
	var req ScopedPairingRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	dec.DisallowUnknownFields()
	if dec.Decode(&req) != nil || dec.Decode(new(any)) != io.EOF ||
		req.TTLSeconds < 0 || req.TTLSeconds > int(pairing.MaxScopeTTL/time.Second) {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "invalid scoped pairing request or unsupported restriction"})
		return
	}
	sc := pairing.Scope{Targets: req.Targets, Prefixes: req.Prefixes, Perm: req.Perm, NoInstall: req.NoInstall, DisposableOnly: req.DisposableOnly}
	if !sc.ValidSelectors() {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "use view, control or develop with 1 to 32 local targets or valid prefixes. disposableOnly requires develop"})
		return
	}
	for i, id := range sc.Targets {
		t, ok := s.mgr.TargetContext(r.Context(), id)
		if !ok {
			writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "unknown local target: " + id})
			return
		}
		if _, peer := t.(*target.PeerTarget); peer {
			writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "pair on the target's owner"})
			return
		}
		sc.Targets[i] = t.ID()
	}
	code, raw, err := s.pairing.MintScoped(req.Kind, req.Label, sc, time.Duration(req.TTLSeconds)*time.Second)
	if errors.Is(err, pairing.ErrBadScope) {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "invalid kind or scope, expected agent or peer"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: "saving the code: " + err.Error()})
		return
	}
	resp := PairingResponse{ID: code.ID, Code: raw, ExpiresAt: code.ExpiresAt, Scope: scopeInfo(code.Scope)}
	if req.Kind == pairing.KindPeer {
		resp.Warning = "Scoped peers cannot use the Handset hardware relay. Sensors are unavailable."
	}
	writeJSON(w, http.StatusCreated, resp)
}

// scopedTarget pins an alias to the manager's current id before any
// handler uses it. A serial can belong to a different AVD on its next boot.
func (s *Server) scopedTarget(ctx context.Context, sc *pairing.Scope, id string) (string, bool) {
	if id == "" {
		id = sc.DefaultTarget()
	}
	if id == "" {
		return "", false
	}
	if sc.Target != "" && id != sc.Target {
		return "", false
	}
	t, ok := s.mgr.TargetContext(ctx, id)
	if !ok {
		return "", false
	}
	if _, peer := t.(*target.PeerTarget); peer {
		return "", false
	}
	return t.ID(), s.scopeMatcher(sc)(t.ID())
}

// A stopped APK simulator can install a build on boot, including when
// a recording opens it. A no-install token can still view a running one.
func changesAPKSim(r *http.Request, id string, noInstall bool) bool {
	// Booting a glos target launches its APK.
	if strings.HasPrefix(id, apksim.GlosPrefix) && r.URL.Path == "/api/devices/boot" && r.Method == http.MethodPost {
		return true
	}
	if !noInstall {
		return false
	}
	if !strings.HasPrefix(id, apksim.Prefix) && !strings.HasPrefix(id, apksim.GlosPrefix) {
		return false
	}
	switch r.URL.Path {
	case "/api/devices/boot", "/api/devices/shutdown", "/api/record", "/api/settings":
		return r.Method != http.MethodGet
	}
	return false
}
