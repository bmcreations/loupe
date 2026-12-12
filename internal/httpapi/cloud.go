package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/bmcreations/loupe/internal/cloud"
	"github.com/bmcreations/loupe/internal/target/firebase"
	"github.com/bmcreations/loupe/internal/target/revyl"
)

// CloudProvidersResponse is GET /api/cloud/providers.
type CloudProvidersResponse struct {
	Providers []cloud.ProviderMeta `json:"providers"`
}

// CloudSessionsResponse is GET and DELETE /api/cloud/{provider}/sessions, and
// POST /api/cloud/{provider}/sessions/extend.
type CloudSessionsResponse struct {
	Sessions []cloud.Session `json:"sessions"`
	// Warning is set when DELETE ?force=true dropped a record whose
	// release failed: the remote session may still be billed.
	Warning string `json:"warning,omitempty"`
}

// SetCloudRegistry attaches the unified cloud provider registry served under
// /api/cloud/*. Calling SetRemoteDevices or SetRevylDevices also registers
// their adapters into this registry.
func (s *Server) SetCloudRegistry(reg *cloud.Registry) {
	s.cloud = reg
	if reg != nil {
		if s.remote != nil {
			reg.Register(firebaseCloudAdapter{rd: s.remote})
		}
		if s.revyl != nil {
			reg.Register(revylCloudAdapter{rv: s.revyl})
		}
	}
}

// CloudRegistry returns the server's cloud provider registry, or nil if none
// has been configured.
func (s *Server) CloudRegistry() *cloud.Registry { return s.cloud }

func (s *Server) ensureCloudRegistry() *cloud.Registry {
	if s.cloud == nil {
		s.cloud = cloud.NewRegistry()
	}
	return s.cloud
}

// decorateCloud attaches Cloud metadata to target rows owned by registered
// cloud providers and appends placeholder rows for devices still starting.
// Rows whose placeholder ID already exists (such as legacy firebase/revyl
// placeholders added by remote.decorate or revyl.decorate) get Cloud attached
// in place without duplicating the row.
func (s *Server) decorateCloud(rows []TargetInfo) []TargetInfo {
	if s.cloud == nil {
		return rows
	}
	for _, p := range s.cloud.All() {
		for _, dec := range p.Decorations() {
			info := dec.Info
			if dec.MatchTargetID != "" {
				for i := range rows {
					if rows[i].ID == dec.MatchTargetID {
						rows[i].Transport = "cloud"
						rows[i].Cloud = &info
						break
					}
				}
				continue
			}
			if dec.Placeholder == nil {
				continue
			}
			ph := dec.Placeholder
			matched := false
			for i := range rows {
				if rows[i].ID == ph.ID {
					rows[i].Transport = "cloud"
					rows[i].Cloud = &info
					matched = true
					break
				}
			}
			if !matched {
				row := TargetInfo{
					ID:    ph.ID,
					Kind:  ph.Kind,
					Label: ph.Label,
					State: ph.State,
					Reason: func() string {
						if ph.Reason != "" {
							return ph.Reason
						}
						return "Starting…"
					}(),
					Cloud: &info,
				}
				row.OS = ph.OS
				row.OSVersion = ph.OSVersion
				row.Transport = "cloud"
				rows = append(rows, row)
			}
		}
	}
	return rows
}

func (s *Server) cloudProvider(w http.ResponseWriter, r *http.Request) (cloud.Provider, bool) {
	if s.cloud == nil {
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: "no cloud providers configured"})
		return nil, false
	}
	id := r.PathValue("provider")
	p, ok := s.cloud.Get(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: "unknown cloud provider " + id})
		return nil, false
	}
	return p, true
}

func writeCloudError(w http.ResponseWriter, err error) {
	writeJSON(w, cloud.HTTPStatus(err), ErrorResponse{Error: cloud.Sanitize(err.Error())})
}

// allowNoAuthCloud guards /api/cloud/* when loupe runs with -no-auth, where
// these routes spend money and hold provider credentials with no token in
// front of them. A browser page on another origin can still reach a
// loopback server, so a present Origin must be this host, and a POST or
// DELETE must be application/json, which a cross-site form or no-cors fetch
// cannot send without a preflight. The Host header is not checked: loupe
// has no helper that knows which names this server answers to.
func allowNoAuthCloud(w http.ResponseWriter, r *http.Request) bool {
	if !sameOrigin(r) {
		writeJSON(w, http.StatusForbidden, ErrorResponse{Error: "cross-origin request refused"})
		return false
	}
	if r.Method == http.MethodPost || r.Method == http.MethodDelete {
		mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || mt != "application/json" {
			writeJSON(w, http.StatusUnsupportedMediaType, ErrorResponse{Error: "Content-Type must be application/json"})
			return false
		}
	}
	return true
}

func (s *Server) handleCloudProviders(w http.ResponseWriter, _ *http.Request) {
	list := []cloud.ProviderMeta{}
	if s.cloud != nil {
		list = s.cloud.List()
	}
	writeJSON(w, http.StatusOK, CloudProvidersResponse{Providers: list})
}

func (s *Server) handleCloudSessions(w http.ResponseWriter, r *http.Request) {
	p, ok := s.cloudProvider(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()

	switch r.Method {
	case http.MethodGet:
		sessions, err := p.Sessions(ctx, r.URL.Query().Get("sync") == "1")
		if err != nil {
			writeCloudError(w, err)
			return
		}
		if sessions == nil {
			sessions = []cloud.Session{}
		}
		writeJSON(w, http.StatusOK, CloudSessionsResponse{Sessions: sessions})
	case http.MethodPost:
		var req cloud.StartRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "bad request body"})
			return
		}
		resp, err := p.Start(ctx, req)
		if err != nil {
			writeCloudError(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, resp)
	case http.MethodDelete:
		// A stop, forced or not, runs to the provider's answer even if the
		// client gives up: one killed halfway leaves a session billing that
		// a force then drops with a warning it did not need.
		cancel()
		ctx, cancel = context.WithTimeout(context.WithoutCancel(r.Context()), 60*time.Second)
		defer cancel()
		id := r.URL.Query().Get("key")
		if id == "" {
			id = r.URL.Query().Get("target")
		}
		// force=1 and force=true force; anything else, force=0 included, is
		// an ordinary stop.
		if f := r.URL.Query().Get("force"); f == "1" || f == "true" {
			ab, ok := p.(cloud.Abandoner)
			if !ok {
				writeJSON(w, http.StatusNotImplemented, ErrorResponse{Error: "provider does not support force-dropping a stuck session"})
				return
			}
			sessions, warning, err := ab.Abandon(ctx, id)
			if err != nil {
				writeCloudError(w, err)
				return
			}
			if sessions == nil {
				sessions = []cloud.Session{}
			}
			writeJSON(w, http.StatusOK, CloudSessionsResponse{Sessions: sessions, Warning: warning})
			return
		}
		sessions, err := p.Stop(ctx, id)
		if err != nil {
			writeCloudError(w, err)
			return
		}
		if sessions == nil {
			sessions = []cloud.Session{}
		}
		writeJSON(w, http.StatusOK, CloudSessionsResponse{Sessions: sessions})
	}
}

func (s *Server) handleCloudSessionsExtend(w http.ResponseWriter, r *http.Request) {
	p, ok := s.cloudProvider(w, r)
	if !ok {
		return
	}
	ext, ok := p.(cloud.Extender)
	if !ok {
		writeJSON(w, http.StatusNotImplemented, ErrorResponse{Error: "provider does not support extending sessions"})
		return
	}
	var req cloud.ExtendRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "bad request body"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	sessions, err := ext.Extend(ctx, req)
	if err != nil {
		writeCloudError(w, err)
		return
	}
	if sessions == nil {
		sessions = []cloud.Session{}
	}
	writeJSON(w, http.StatusOK, CloudSessionsResponse{Sessions: sessions})
}

func (s *Server) handleCloudCatalog(w http.ResponseWriter, r *http.Request) {
	p, ok := s.cloudProvider(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	scope := r.URL.Query().Get("scope")
	if scope == "" {
		scope = r.URL.Query().Get("project")
	}
	cat, err := p.Catalog(ctx, scope)
	if err != nil {
		writeCloudError(w, err)
		return
	}
	if cat.Models == nil {
		cat.Models = []cloud.CatalogModel{}
	}
	writeJSON(w, http.StatusOK, cat)
}

func (s *Server) handleCloudAccount(w http.ResponseWriter, r *http.Request) {
	p, ok := s.cloudProvider(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()

	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, p.Account(ctx))
	case http.MethodPost:
		auth, ok := p.(cloud.Authenticator)
		if !ok {
			writeJSON(w, http.StatusNotImplemented, ErrorResponse{Error: "provider does not support sign-in through loupe"})
			return
		}
		var req cloud.SignInRequest
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8192))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "bad request body"})
			return
		}
		if len(strings.TrimSpace(string(body))) > 0 {
			if err := json.Unmarshal(body, &req); err != nil {
				writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "bad request body"})
				return
			}
		}
		status, acct, err := auth.SignIn(ctx, req)
		if err != nil {
			writeCloudError(w, err)
			return
		}
		if status == 0 {
			status = http.StatusOK
		}
		writeJSON(w, status, acct)
	case http.MethodDelete:
		auth, ok := p.(cloud.Authenticator)
		if !ok {
			writeJSON(w, http.StatusNotImplemented, ErrorResponse{Error: "provider does not support sign-out through loupe"})
			return
		}
		acct, err := auth.SignOut(ctx)
		if err != nil {
			writeCloudError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, acct)
	}
}

func (s *Server) handleCloudCLI(w http.ResponseWriter, r *http.Request) {
	p, ok := s.cloudProvider(w, r)
	if !ok {
		return
	}
	inst, ok := p.(cloud.CLIInstaller)
	if !ok {
		writeJSON(w, http.StatusNotImplemented, ErrorResponse{Error: "provider cannot install a CLI"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	acct, err := inst.InstallCLI(ctx)
	if err != nil {
		writeCloudError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, acct)
}

func (s *Server) handleCloudBilling(w http.ResponseWriter, r *http.Request) {
	p, ok := s.cloudProvider(w, r)
	if !ok {
		return
	}
	biller, ok := p.(cloud.Biller)
	if !ok {
		writeJSON(w, http.StatusNotImplemented, ErrorResponse{Error: "provider does not report billing"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	b, err := biller.Billing(ctx, r.URL.Query().Get("fresh") == "1")
	if err != nil {
		writeCloudError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, b)
}

// ---- Firebase adapter (wraps existing RemoteDevices) ----

type firebaseCloudAdapter struct{ rd *RemoteDevices }

var (
	_ cloud.Provider            = firebaseCloudAdapter{}
	_ cloud.Extender            = firebaseCloudAdapter{}
	_ cloud.CLIInstaller        = firebaseCloudAdapter{}
	_ cloud.Authenticator       = firebaseCloudAdapter{}
	_ cloud.ReverseRelayChecker = firebaseCloudAdapter{}
)

func (a firebaseCloudAdapter) Meta() cloud.ProviderMeta {
	return cloud.ProviderMeta{
		ID:             "firebase",
		Label:          "Firebase Device Streaming",
		Kind:           cloud.KindADBTunnel,
		Platforms:      []string{"android"},
		AuthModes:      []cloud.AuthMode{cloud.AuthCLI},
		CanInstallCLI:  a.rd.tools.canInstallCLI(),
		SupportsExtend: true,
		ScopeLabel:     "Google Cloud project",
	}
}

func (a firebaseCloudAdapter) Account(ctx context.Context) cloud.AccountStatus {
	ra := a.rd.account(ctx)
	return cloud.AccountStatus{
		CLIInstalled:    ra.CLIInstalled,
		CanInstallCLI:   ra.CanInstallCLI,
		CLIInstalling:   ra.CLIInstalling,
		CLIInstallError: ra.CLIInstallError,
		SignedIn:        ra.SignedIn,
		Email:           ra.Account,
		SigningIn:       ra.SigningIn,
		Scopes:          ra.Projects,
	}
}

func (a firebaseCloudAdapter) Catalog(ctx context.Context, scope string) (cloud.Catalog, error) {
	if !firebase.ValidProject(scope) {
		return cloud.Catalog{}, cloud.Errorf(http.StatusBadRequest, "scope must be a Google Cloud project id")
	}
	if !a.rd.Installed() {
		return cloud.Catalog{}, cloud.ErrNotInstalled
	}
	out, stderr, err := a.rd.exec(ctx, "device", "remote", "models", "--project="+scope)
	models := firebase.ParseModels(string(out))
	if err != nil || len(models) == 0 {
		return cloud.Catalog{}, cloud.Errorf(http.StatusBadGateway, "%s", firebase.Failure(string(out), string(stderr), err))
	}
	list := make([]cloud.CatalogModel, 0, len(models))
	for _, m := range models {
		api := 0
		if len(m.APIs) > 0 {
			api = m.APIs[0]
		}
		osVer := ""
		if api > 0 {
			osVer = "API " + strconv.Itoa(api)
		}
		name := m.Model
		if m.Manufacturer != "" && !strings.HasPrefix(strings.ToLower(name), strings.ToLower(m.Manufacturer)) {
			name = m.Manufacturer + " " + name
		}
		list = append(list, cloud.CatalogModel{
			ID:         m.Codename,
			Model:      name,
			Platform:   "android",
			OSVersion:  osVer,
			API:        api,
			RealDevice: true,
			Available:  true,
		})
	}
	return cloud.Catalog{
		Platforms: map[string][]cloud.CatalogModel{"android": list},
		Models:    list,
	}, nil
}

func (a firebaseCloudAdapter) Sessions(_ context.Context, _ bool) ([]cloud.Session, error) {
	return firebaseSessions(a.rd.List()), nil
}

func firebaseSessions(rows []RemoteReservation) []cloud.Session {
	out := make([]cloud.Session, 0, len(rows))
	for _, r := range rows {
		state := r.State
		switch state {
		case remoteReserving:
			state = cloud.StateStarting
		case remoteReleasing:
			state = cloud.StateStopping
		}
		osVer := ""
		if r.API > 0 {
			osVer = "API " + strconv.Itoa(r.API)
		}
		s := cloud.Session{
			Key:       r.Key,
			Provider:  "firebase",
			SessionID: r.Reservation,
			Target:    r.Target,
			Platform:  "android",
			Model:     r.Model,
			OSVersion: osVer,
			Scope:     r.Project,
			State:     state,
			Reason:    r.Reason,
			Error:     r.Error,
			StopError: r.ReleaseError,
			CanExtend: r.State == remoteActive,
			StartedAt: r.StartedAt,
		}
		if !r.ExpiresAt.IsZero() {
			s.ExpiresAt = r.ExpiresAt.UTC().Format(time.RFC3339)
		}
		out = append(out, s)
	}
	return out
}

func (a firebaseCloudAdapter) Start(_ context.Context, req cloud.StartRequest) (cloud.StartResponse, error) {
	codename := req.DeviceID
	if codename == "" {
		codename = req.Model
	}
	key, err := a.rd.Reserve(req.Scope, codename, req.API, req.Model)
	if err != nil {
		switch {
		case errors.Is(err, errBusy):
			return cloud.StartResponse{}, cloud.Errorf(http.StatusConflict, "%v", err)
		case errors.Is(err, errNoCLI), errors.Is(err, errClosing):
			return cloud.StartResponse{}, cloud.Errorf(http.StatusServiceUnavailable, "%v", err)
		default:
			return cloud.StartResponse{}, cloud.Errorf(http.StatusBadRequest, "%v", err)
		}
	}
	return cloud.StartResponse{Key: key}, nil
}

func (a firebaseCloudAdapter) Stop(_ context.Context, keyOrTarget string) ([]cloud.Session, error) {
	key := firebaseStopKey(a.rd.List(), keyOrTarget)
	if err := a.rd.Release(key); err != nil {
		switch {
		case errors.Is(err, errNoReservation):
			return nil, cloud.Errorf(http.StatusNotFound, "%v", err)
		case errors.Is(err, errReleaseRunning), errors.Is(err, errBusy):
			return nil, cloud.Errorf(http.StatusConflict, "%v", err)
		default:
			return nil, cloud.Errorf(http.StatusBadGateway, "%v", err)
		}
	}
	return firebaseSessions(a.rd.List()), nil
}

// firebaseStopKey resolves a stop by key or by serial. Ended rows keep their
// serial, and adb reuses ports, so a serial can match an old ended row as
// well as the live one: a live row (reserving, active or releasing) wins, and
// an ended row is used only when nothing live has that serial.
func firebaseStopKey(rows []RemoteReservation, keyOrTarget string) string {
	ended := ""
	for _, r := range rows {
		if r.Target == "" || r.Target != keyOrTarget {
			continue
		}
		switch r.State {
		case remoteReserving, remoteActive, remoteReleasing:
			return r.Key
		}
		if ended == "" {
			ended = r.Key
		}
	}
	if ended != "" {
		return ended
	}
	return keyOrTarget
}

func (a firebaseCloudAdapter) Extend(_ context.Context, req cloud.ExtendRequest) ([]cloud.Session, error) {
	if err := a.rd.Extend(req.Key, req.Minutes); err != nil {
		switch {
		case errors.Is(err, errNoReservation):
			return nil, cloud.Errorf(http.StatusNotFound, "%v", err)
		case strings.HasPrefix(err.Error(), "minutes must"):
			return nil, cloud.Errorf(http.StatusBadRequest, "%v", err)
		default:
			return nil, cloud.Errorf(http.StatusBadGateway, "%v", err)
		}
	}
	return firebaseSessions(a.rd.List()), nil
}

func (a firebaseCloudAdapter) SignIn(_ context.Context, _ cloud.SignInRequest) (int, cloud.AccountStatus, error) {
	if !a.rd.Installed() {
		return 0, cloud.AccountStatus{}, cloud.ErrNotInstalled
	}
	_ = a.rd.signIn()
	return http.StatusAccepted, cloud.AccountStatus{CLIInstalled: true, SigningIn: true}, nil
}

func (a firebaseCloudAdapter) SignOut(ctx context.Context) (cloud.AccountStatus, error) {
	if !a.rd.Installed() {
		return cloud.AccountStatus{}, cloud.ErrNotInstalled
	}
	if a.rd.holding() {
		return cloud.AccountStatus{}, cloud.Errorf(http.StatusConflict, "%v", errHolding)
	}
	if _, stderr, err := a.rd.exec(ctx, "auth", "logout"); err != nil {
		return cloud.AccountStatus{}, cloud.Errorf(http.StatusBadGateway, "%s", firebase.Failure("", string(stderr), err))
	}
	return cloud.AccountStatus{CLIInstalled: true}, nil
}

func (a firebaseCloudAdapter) InstallCLI(ctx context.Context) (cloud.AccountStatus, error) {
	if !a.rd.tools.canInstallCLI() {
		return cloud.AccountStatus{}, cloud.ErrUnsupported
	}
	a.rd.tools.installCLI()
	return a.Account(ctx), nil
}

func (a firebaseCloudAdapter) Decorations() []cloud.TargetDecoration {
	var out []cloud.TargetDecoration
	for _, r := range a.rd.List() {
		info := cloud.Info{
			Provider:  "firebase",
			Key:       r.Key,
			SessionID: r.Reservation,
			CanExtend: r.State == remoteActive,
			Scope:     r.Project,
		}
		if !r.ExpiresAt.IsZero() {
			info.ExpiresAt = r.ExpiresAt.UTC().Format(time.RFC3339)
		}
		switch r.State {
		case remoteActive:
			if r.Target != "" {
				out = append(out, cloud.TargetDecoration{MatchTargetID: r.Target, Info: info})
			}
		case remoteReserving:
			out = append(out, cloud.TargetDecoration{
				Placeholder: &cloud.PlaceholderRow{
					ID:     "remote:" + r.Key,
					Kind:   "device",
					Label:  r.Model,
					State:  remoteReserving,
					Reason: "Reserving…",
					OS:     "android",
				},
				Info: info,
			})
		}
	}
	return out
}

func (a firebaseCloudAdapter) Watch(ctx context.Context)   { a.rd.Watch(ctx) }
func (a firebaseCloudAdapter) StopAll(ctx context.Context) { a.rd.ReleaseAll(ctx) }
func (a firebaseCloudAdapter) NeedsReverseRelay(targetID string) bool {
	return a.rd.Holds(targetID)
}

// ---- Revyl adapter (wraps existing RevylDevices) ----

type revylCloudAdapter struct{ rv *RevylDevices }

var (
	_ cloud.Provider      = revylCloudAdapter{}
	_ cloud.Biller        = revylCloudAdapter{}
	_ cloud.CLIInstaller  = revylCloudAdapter{}
	_ cloud.Authenticator = revylCloudAdapter{}
)

func (a revylCloudAdapter) Meta() cloud.ProviderMeta {
	return cloud.ProviderMeta{
		ID:              "revyl",
		Label:           "Revyl",
		Kind:            cloud.KindCustom,
		Platforms:       []string{"android", "ios"},
		AuthModes:       []cloud.AuthMode{cloud.AuthDeviceCode, cloud.AuthCLI},
		CanInstallCLI:   a.rv.installer != nil,
		SupportsBilling: true,
		SupportsAdopt:   true,
	}
}

func (a revylCloudAdapter) Account(ctx context.Context) cloud.AccountStatus {
	ra := a.rv.account(ctx)
	return cloud.AccountStatus{
		CLIInstalled:    ra.CLIInstalled,
		CanInstallCLI:   ra.CanInstallCLI,
		CLIInstalling:   ra.CLIInstalling,
		CLIInstallError: ra.CLIInstallError,
		CLIVersion:      ra.CLIVersion,
		CLITooOld:       ra.CLITooOld,
		MinCLIVersion:   ra.MinCLIVersion,
		CLIUpgrade:      ra.CLIUpgrade,
		SignedIn:        ra.SignedIn,
		Email:           ra.Email,
		Org:             ra.Org,
		AuthMethod:      ra.AuthMethod,
		SigningIn:       ra.SigningIn,
		LoginURL:        ra.LoginURL,
		LoginCode:       ra.LoginCode,
		LoginError:      ra.LoginError,
	}
}

func (a revylCloudAdapter) Catalog(ctx context.Context, _ string) (cloud.Catalog, error) {
	cli, ok := a.rv.cli()
	if !ok {
		return cloud.Catalog{}, cloud.ErrNotInstalled
	}
	t, err := cli.Targets(ctx)
	if err != nil {
		return cloud.Catalog{}, cloud.Errorf(http.StatusBadGateway, "%v", err)
	}
	cat := cloud.Catalog{Platforms: map[string][]cloud.CatalogModel{}}
	for p, models := range t {
		if !validRevylPlatform[p] {
			continue
		}
		list := make([]cloud.CatalogModel, 0, len(models))
		for _, m := range models {
			cm := cloud.CatalogModel{
				Model:     m.Model,
				Platform:  p,
				OSVersion: m.Runtime,
				Available: true,
			}
			list = append(list, cm)
			cat.Models = append(cat.Models, cm)
		}
		cat.Platforms[p] = list
	}
	return cat, nil
}

func (a revylCloudAdapter) Sessions(ctx context.Context, sync bool) ([]cloud.Session, error) {
	if sync {
		a.rv.Sync(ctx)
	}
	return revylSessions(a.rv.List()), nil
}

func revylSessions(rows []RevylDevice) []cloud.Session {
	out := make([]cloud.Session, 0, len(rows))
	for _, d := range rows {
		out = append(out, cloud.Session{
			Key:            d.Key,
			Provider:       "revyl",
			SessionID:      d.SessionID,
			Target:         d.Target,
			Platform:       d.Platform,
			Model:          d.Model,
			OSVersion:      d.OSVersion,
			State:          d.State,
			Error:          d.Error,
			StopError:      d.StopError,
			Adopted:        d.Adopted,
			StartedAt:      d.StartedAt,
			IdleTimeoutSec: d.IdleTimeoutSec,
		})
	}
	return out
}

func (a revylCloudAdapter) Start(_ context.Context, req cloud.StartRequest) (cloud.StartResponse, error) {
	key, err := a.rv.Start(StartRevylRequest{Platform: req.Platform, Model: req.Model, OSVersion: req.OSVersion})
	if err != nil {
		switch {
		case errors.Is(err, errRevylNoCLI), errors.Is(err, errRevylClosing):
			return cloud.StartResponse{}, cloud.Errorf(http.StatusServiceUnavailable, "%v", err)
		case errors.Is(err, errRevylBusy):
			return cloud.StartResponse{}, cloud.Errorf(http.StatusConflict, "%v", err)
		default:
			return cloud.StartResponse{}, cloud.Errorf(http.StatusBadRequest, "%v", err)
		}
	}
	return cloud.StartResponse{Key: key}, nil
}

func (a revylCloudAdapter) Stop(ctx context.Context, keyOrTarget string) ([]cloud.Session, error) {
	if keyOrTarget == "" {
		return nil, cloud.Errorf(http.StatusBadRequest, "key or target is required")
	}
	if err := a.rv.Stop(ctx, keyOrTarget); err != nil {
		switch {
		case errors.Is(err, errRevylNoDevice):
			return nil, cloud.Errorf(http.StatusNotFound, "%v", err)
		case errors.Is(err, errRevylStarting), errors.Is(err, errRevylStopping), errors.Is(err, errRevylUnread):
			return nil, cloud.Errorf(http.StatusConflict, "%v", err)
		default:
			return nil, cloud.Errorf(http.StatusBadGateway, "%v", err)
		}
	}
	return revylSessions(a.rv.List()), nil
}

var _ cloud.Abandoner = revylCloudAdapter{}

// Abandon is DELETE ...?force=1 on a device stuck stopping: one more stop,
// then the row is dropped whatever the answer.
func (a revylCloudAdapter) Abandon(ctx context.Context, keyOrTarget string) ([]cloud.Session, string, error) {
	if keyOrTarget == "" {
		return nil, "", cloud.Errorf(http.StatusBadRequest, "key or target is required")
	}
	warning, err := a.rv.Abandon(ctx, keyOrTarget)
	if err != nil {
		switch {
		case errors.Is(err, errRevylNoDevice):
			return nil, "", cloud.Errorf(http.StatusNotFound, "%v", err)
		case errors.Is(err, errRevylStarting), errors.Is(err, errRevylStopping), errors.Is(err, errRevylNotStuck), errors.Is(err, errRevylUnread):
			return nil, "", cloud.Errorf(http.StatusConflict, "%v", err)
		default:
			return nil, "", cloud.Errorf(http.StatusBadGateway, "%v", err)
		}
	}
	return revylSessions(a.rv.List()), warning, nil
}

func (a revylCloudAdapter) SignIn(ctx context.Context, _ cloud.SignInRequest) (int, cloud.AccountStatus, error) {
	acct := a.Account(ctx)
	if !acct.CLIInstalled {
		return 0, cloud.AccountStatus{}, cloud.ErrNotInstalled
	}
	if acct.SignedIn {
		return http.StatusOK, acct, nil
	}
	if err := a.rv.signIn(ctx); err != nil {
		return 0, cloud.AccountStatus{}, cloud.Errorf(http.StatusBadGateway, "%v", err)
	}
	return http.StatusAccepted, a.Account(ctx), nil
}

func (a revylCloudAdapter) SignOut(ctx context.Context) (cloud.AccountStatus, error) {
	cli, ok := a.rv.cli()
	if !ok {
		return cloud.AccountStatus{}, cloud.ErrNotInstalled
	}
	a.rv.cancelLogin()
	if a.rv.holding(true) {
		return cloud.AccountStatus{}, cloud.Errorf(http.StatusConflict, "%v", errRevylHolding)
	}
	if _, err := cli.Run(ctx, nil, "auth", "logout"); err != nil {
		return cloud.AccountStatus{}, cloud.Errorf(http.StatusBadGateway, "%v", err)
	}
	a.rv.mu.Lock()
	a.rv.dropBillingLocked()
	a.rv.mu.Unlock()
	return a.Account(ctx), nil
}

func (a revylCloudAdapter) InstallCLI(ctx context.Context) (cloud.AccountStatus, error) {
	if a.rv.installer == nil {
		return cloud.AccountStatus{}, cloud.ErrUnsupported
	}
	if _, ok := a.rv.cli(); !ok || a.rv.cliTooOld(ctx) {
		a.rv.installCLI()
	}
	return a.Account(ctx), nil
}

func (a revylCloudAdapter) Billing(ctx context.Context, fresh bool) (cloud.BillingStatus, error) {
	b, err := a.rv.billingStatus(ctx, fresh)
	if err != nil {
		switch {
		case errors.Is(err, errRevylNoCLI):
			return cloud.BillingStatus{}, cloud.Errorf(http.StatusConflict, "%v", err)
		case errors.Is(err, revyl.ErrSignedOut):
			return cloud.BillingStatus{}, cloud.Errorf(http.StatusConflict, "%v", errRevylSignedOut)
		case errors.Is(err, revyl.ErrUnsupported):
			return cloud.BillingStatus{}, cloud.ErrUnsupported
		default:
			return cloud.BillingStatus{}, cloud.Errorf(http.StatusBadGateway, "%v", err)
		}
	}
	out := cloud.BillingStatus{
		Plan:       b.Plan,
		PlanName:   b.PlanName,
		PeriodEnd:  b.PeriodEnd,
		BillingURL: b.BillingURL,
	}
	if b.FreeMinutes != nil {
		out.FreeMinutes = map[string]cloud.PlatformMinutes{}
		if b.FreeMinutes.Android != nil {
			out.FreeMinutes["android"] = toPlatformMinutes(b.FreeMinutes.Android)
		}
		if b.FreeMinutes.IOS != nil {
			out.FreeMinutes["ios"] = toPlatformMinutes(b.FreeMinutes.IOS)
		}
	}
	if b.USDPerMinute != nil {
		out.USDPerMinute = map[string]float64{}
		if b.USDPerMinute.Android != nil {
			out.USDPerMinute["android"] = *b.USDPerMinute.Android
		}
		if b.USDPerMinute.IOS != nil {
			out.USDPerMinute["ios"] = *b.USDPerMinute.IOS
		}
	}
	return out, nil
}

func toPlatformMinutes(m *RevylMinutes) cloud.PlatformMinutes {
	var out cloud.PlatformMinutes
	if m.Left != nil {
		out.Remaining = *m.Left
	}
	if m.Total != nil {
		out.Limit = *m.Total
	}
	if out.Limit > 0 && out.Limit >= out.Remaining {
		out.Used = out.Limit - out.Remaining
	}
	return out
}

func (a revylCloudAdapter) Decorations() []cloud.TargetDecoration {
	var out []cloud.TargetDecoration
	for _, d := range a.rv.List() {
		info := cloud.Info{
			Provider:  "revyl",
			Key:       d.Key,
			SessionID: d.SessionID,
		}
		switch d.State {
		case revylActive:
			if d.Target != "" {
				out = append(out, cloud.TargetDecoration{MatchTargetID: d.Target, Info: info})
			}
		case revylStarting:
			label := "Revyl " + d.Model
			if d.Model == "" {
				label = fmt.Sprintf("Revyl %s", d.Platform)
			}
			out = append(out, cloud.TargetDecoration{
				Placeholder: &cloud.PlaceholderRow{
					ID:        "revyl-starting:" + d.Key,
					Kind:      "revyl",
					Label:     label,
					State:     revylStarting,
					Reason:    "Starting…",
					OS:        d.Platform,
					OSVersion: d.OSVersion,
				},
				Info: info,
			})
		}
	}
	return out
}

func (a revylCloudAdapter) Watch(ctx context.Context)   { a.rv.Watch(ctx) }
func (a revylCloudAdapter) StopAll(ctx context.Context) { a.rv.StopAll(ctx) }
