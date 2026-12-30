package httpapi

import (
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"sync"

	"github.com/bmcreations/loupe/internal/config"
)

// maxConfigBody bounds a PUT. The document is a short list of settings;
// anything larger is a mistake or an attempt at one.
const maxConfigBody = 64 << 10

// ConfigStore is the server's half of the settings contract: it owns the file,
// applies what can be applied without a restart, and knows which settings a
// command-line flag is overriding.
//
// The flag set is the part that is easy to leave out and expensive to leave
// out. A flag beats the file at startup, so a UI that writes maxFps to the file
// while -max-fps is on the command line has changed nothing the running server
// will read. Saying so in the response is the difference between a setting that
// did not apply and a setting that appears to have applied.
type ConfigStore struct {
	path   string
	pinned map[string]bool
	apply  func(config.Config)

	mu  sync.Mutex
	cur config.Config
	// startup is the configuration in force at boot, flags included.
	startup config.Config
	// feedbackEnv is what the environment said about feedback at boot.
	feedbackEnv config.FeedbackEnv
}

// NewConfigStore builds a store over path, starting from cur. pinned names the
// settings a flag is overriding, and apply receives every accepted change so
// the live settings reach the manager.
func NewConfigStore(path string, cur config.Config, pinned map[string]bool, startup config.Config, apply func(config.Config)) *ConfigStore {
	if pinned == nil {
		pinned = map[string]bool{}
	}
	if apply == nil {
		apply = func(config.Config) {}
	}
	return &ConfigStore{path: path, pinned: pinned, apply: apply, cur: cur.Clone(), startup: startup.Clone()}
}

// WithFeedbackEnv sets what the server's environment says about feedback,
// which decides feedbackRelay while the person has not set it.
func (s *ConfigStore) WithFeedbackEnv(env config.FeedbackEnv) *ConfigStore {
	s.feedbackEnv = env
	return s
}

// FeedbackRelay is whether reports go to the maintainer's relay now, and why.
func (s *ConfigStore) FeedbackRelay() config.FeedbackRelayState {
	s.mu.Lock()
	setting := s.cur.FeedbackRelay
	if s.pinned["feedbackRelay"] {
		setting = s.startup.FeedbackRelay
	}
	s.mu.Unlock()
	return config.ResolveFeedbackRelay(setting, s.feedbackEnv)
}

// EmbedAncestors is the embedAncestors list in force: the flag's when one
// pinned it, else the file's.
func (s *ConfigStore) EmbedAncestors() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pinned["embedAncestors"] {
		return s.startup.Clone().EmbedAncestors
	}
	return s.cur.Clone().EmbedAncestors
}

// Path is where the configuration is persisted.
func (s *ConfigStore) Path() string { return s.path }

// Current returns a copy of the live configuration.
func (s *ConfigStore) Current() config.Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cur.Clone()
}

// inForce is cur with each pinned setting put back to the value the command
// line gave it: what the running server uses while the file says cur.
func (s *ConfigStore) inForce(cur config.Config) config.Config {
	values := cur.Values()
	startup := s.startup.Values()
	for name, on := range s.pinned {
		if !on {
			continue
		}
		if v, ok := startup[name]; ok {
			values[name] = v
		} else {
			delete(values, name) // omitempty: the flag left it unset
		}
	}
	// Decoded into a fresh value, so cur's pointers (feedbackRelay) are not
	// written through. Values uses the same json tags, so nothing is lost.
	var out config.Config
	b, _ := json.Marshal(values)
	_ = json.Unmarshal(b, &out)
	return out
}

// configField is one setting as the API reports it.
type configField struct {
	Name string `json:"name"`
	// Value is what the server is actually using. FileValue is what is
	// persisted. They differ exactly when a flag pins the setting, and a UI
	// that shows only the second renders a number the server is not using.
	Value     any          `json:"value"`
	FileValue any          `json:"fileValue"`
	Applies   config.Apply `json:"applies"`
	Doc       string       `json:"doc"`
	Source    string       `json:"source"`
	Pinned    bool         `json:"pinned"`
	// Reason says why Value is what it is, where more than the file
	// decides it: feedbackRelay's "off: installed by handset".
	Reason string `json:"reason,omitempty"`
}

type ConfigResponse struct {
	Path   string        `json:"path"`
	Fields []configField `json:"fields"`
	// HostPasteboard names the Mac whose pasteboard this server mirrors into
	// the shared clipboard (clipshare.HostID), so Handset joins unless it is
	// on that same Mac. Absent when the server mirrors none.
	HostPasteboard string `json:"hostPasteboard,omitempty"`
	// HostModel is the kind of machine the server runs on, for Handset's
	// server icon: the model name macOS reports ("Mac mini", "MacBook
	// Pro"), or "Linux". Absent on any other OS, or when macOS does not say.
	HostModel string `json:"hostModel,omitempty"`
}

type PutResponse struct {
	Changed         []string      `json:"changed"`
	RestartRequired []string      `json:"restartRequired"`
	Pinned          []string      `json:"pinned"`
	Fields          []configField `json:"fields"`
}

// handleConfig reads and writes the persisted configuration.
func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	if s.cfg == nil {
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: "configuration is not enabled"})
		return
	}
	switch r.Method {
	case http.MethodGet:
		resp := ConfigResponse{Path: s.cfg.Path(), Fields: s.cfg.fields()}
		if s.clipShare != nil {
			resp.HostPasteboard = s.clipShare.MirroredHost()
		}
		if s.hostModel != nil {
			resp.HostModel = s.hostModel()
		}
		w.Header().Set(HeaderServerID, s.ServerID())
		writeJSON(w, http.StatusOK, resp)
	case http.MethodPut:
		s.cfg.put(w, r)
	default:
		w.Header().Set("Allow", "GET, PUT")
		writeJSON(w, http.StatusMethodNotAllowed, ErrorResponse{Error: "method not allowed"})
	}
}

// fields renders the current configuration with, for each setting, where its
// value came from.
func (s *ConfigStore) fields() []configField {
	cur := s.Current()
	values := cur.Values()
	inForce := s.inForce(cur).Values()
	def := config.Default().Values()

	out := make([]configField, 0, len(config.Fields()))
	for _, f := range config.Fields() {
		source := "default"
		switch {
		case s.pinned[f.Name]:
			source = "flag"
		case !reflect.DeepEqual(values[f.Name], def[f.Name]):
			source = "file"
		}
		// A pinned setting keeps the value the command line gave it for the
		// life of the process, however many times the file is rewritten.
		field := configField{
			Name:      f.Name,
			Value:     inForce[f.Name],
			FileValue: values[f.Name],
			Applies:   f.Applies,
			Doc:       f.Doc,
			Source:    source,
			Pinned:    s.pinned[f.Name],
		}
		if f.Name == "feedbackRelay" {
			// Value stays a bool, the one in force: Handset reads it so.
			// Unset, the environment decides, and Source says which part.
			st := s.FeedbackRelay()
			field.Value = st.On
			field.Reason = st.Reason
			if st.Source != config.FeedbackFromSetting {
				field.Source = st.Source
			}
		}
		out = append(out, field)
	}
	return out
}

// put validates a partial update, persists it, and applies what it can.
//
// Nothing is written and nothing is applied unless the whole patch is valid.
// A half-applied settings change is worse than a rejected one: the caller has
// no way to find out which half landed.
func (s *ConfigStore) put(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxConfigBody))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "read body: " + err.Error()})
		return
	}

	s.mu.Lock()
	next, changed, err := config.Merge(s.cur, body)
	if err != nil {
		s.mu.Unlock()
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: err.Error()})
		return
	}
	// The file takes the patch; the running server keeps what flags pin.
	applied := s.inForce(next)
	if err := config.SimulatorIdle(applied.SimulatorPauseSec, applied.SimulatorShutdownSec); err != nil {
		s.mu.Unlock()
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "with the flags in force: " + err.Error()})
		return
	}
	if err := config.Save(s.path, next); err != nil {
		s.mu.Unlock()
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: "save: " + err.Error()})
		return
	}
	s.cur = next
	s.mu.Unlock()

	s.apply(applied)

	applies := map[string]config.Apply{}
	for _, f := range config.Fields() {
		applies[f.Name] = f.Applies
	}
	if changed == nil {
		// config.Merge's changedFields returns nil, not [], when the patch
		// left every field equal to what it already was. Changed carries no
		// omitempty, so the schema promises an array; nil would marshal as
		// null and break a caller that ranges over it unconditionally.
		changed = []string{}
	}
	resp := PutResponse{
		Changed:         changed,
		RestartRequired: []string{},
		Pinned:          []string{},
		Fields:          s.fields(),
	}
	for _, name := range changed {
		if applies[name] == config.AppliesRestart {
			resp.RestartRequired = append(resp.RestartRequired, name)
		}
		if s.pinned[name] {
			resp.Pinned = append(resp.Pinned, name)
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// SetConfig attaches a settings store. Without one, /api/config answers 404
// rather than pretending to have settings it cannot persist.
func (s *Server) SetConfig(store *ConfigStore) { s.cfg = store }
