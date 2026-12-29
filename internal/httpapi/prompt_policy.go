package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/bmcreations/loupe/internal/target"
)

// PromptPolicy is the policy on the owning Mac. With ?target= it contains
// just the effective mode and rules for that target.
type PromptPolicy struct {
	Mode    string                    `json:"mode"`
	Rules   map[string]string         `json:"rules,omitempty"`
	Targets map[string]PromptSettings `json:"targets,omitempty"`
	Error   string                    `json:"error,omitempty"`
}

// PromptSettings overrides individual defaults for one local target.
type PromptSettings struct {
	Mode  string            `json:"mode,omitempty"`
	Rules map[string]string `json:"rules,omitempty"`
}

// PromptPolicyUpdate changes one setting. Clear names "mode" or a permission.
type PromptPolicyUpdate struct {
	Mode       string `json:"mode,omitempty"`
	Permission string `json:"permission,omitempty"`
	Rule       string `json:"rule,omitempty"`
	Clear      string `json:"clear,omitempty"`
}

// Only the names mapped explicitly by the two detectors take rules.
// Other iOS services and unknown follow the mode.
var promptPermissions = []string{
	"bluetooth", "calendar", "callLog", "camera", "contacts", "criticalAlerts",
	"faceID", "focusStatus", "home", "location", "mediaLibrary", "microphone",
	"motion", "nearbyDevices", "nearbyInteraction", "notifications", "phone",
	"photos", "photosAdd", "reminders", "sensors", "siri", "sms", "speechRecognition",
	"storage", "tracking", target.PromptUnknown,
}

func validPermission(name string) bool {
	return name != target.PromptUnknown && slices.Contains(promptPermissions, name)
}

// effective is the policy enforced on one device. The rules for all devices
// stop at simulators and emulators, so a physical phone takes only its own,
// and every mode asks a person there: full is to hand prompts to the agent
// only until its claim is released, and nothing ends it then yet.
func (p PromptPolicy) effective(id string, physical bool) PromptPolicy {
	if physical {
		p.Rules = nil
	}
	p = p.merged(id)
	if physical {
		p.Mode = "ask"
	}
	return p
}

// merged lays the overrides for id over the defaults.
func (p PromptPolicy) merged(id string) PromptPolicy {
	local := p.Targets[id]
	p.Targets = nil
	if local.Mode != "" {
		p.Mode = local.Mode
	}
	if len(local.Rules) > 0 {
		rules := map[string]string{}
		maps.Copy(rules, p.Rules)
		maps.Copy(rules, local.Rules)
		p.Rules = rules
	}
	return p
}

// outcome is ask, agent, deny or allow for a prompt that offers a grant an
// allow rule may pick (allowOnce, allowWhileUsing, allow) or offers none, in
// which case the mode decides in place of the rule.
func (p PromptPolicy) outcome(permission string, grant bool) string {
	rule := p.Rules[permission]
	if permission != target.PromptUnknown && rule != "" && (rule != "allow" || grant) {
		return rule
	}
	if p.Mode == "ask" {
		return "ask"
	}
	return "agent"
}

// decision is who answers prompt on the device id, and a rule's choice.
func (p PromptPolicy) decision(id string, physical bool, prompt *target.Prompt) (who, choice string) {
	grant := ""
	for _, name := range []string{"allowOnce", "allowWhileUsing", "allow"} {
		if prompt.Choice(name) != nil {
			grant = name
			break
		}
	}
	switch p.effective(id, physical).outcome(prompt.Permission, grant != "") {
	case "ask":
		return "person", ""
	case "deny":
		return "rule", "deny"
	case "allow":
		return "rule", grant
	}
	return PromptAnsweredByAgent, ""
}

// views are the policies p can amount to for id. The file does not say
// whether id is a physical device, so it counts as both. The last is a
// physical device once full means something there: full is already looser
// than auto, so that no agent can store it before then.
func (p PromptPolicy) views(id string) []PromptPolicy {
	later := p.effective(id, true)
	if p.merged(id).Mode == "full" {
		later.Mode = "full"
	}
	return []PromptPolicy{p.effective(id, false), p.effective(id, true), later}
}

// loosens reports whether p is looser than old for any permission on any
// target: those either overrides, and "" for one with no overrides. Unknown
// compares the modes, even when every other permission has a rule.
func (p PromptPolicy) loosens(old PromptPolicy) bool {
	ids := map[string]bool{"": true}
	for id := range old.Targets {
		ids[id] = true
	}
	for id := range p.Targets {
		ids[id] = true
	}
	rank := []string{"deny", "ask", "agent", "allow"} // tightest first
	for id := range ids {
		before, after := old.views(id), p.views(id)
		for i := range before {
			for _, perm := range promptPermissions {
				for _, grant := range []bool{true, false} {
					if slices.Index(rank, after[i].outcome(perm, grant)) > slices.Index(rank, before[i].outcome(perm, grant)) {
						return true
					}
				}
			}
		}
	}
	return false
}

// policyObject rejects duplicate and misspelled keys instead of accepting
// encoding/json's last value or case-insensitive struct field match.
func policyObject(raw []byte, allowed ...string) (map[string]json.RawMessage, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') || !utf8.Valid(raw) {
		return nil, errors.New("expected a JSON object")
	}
	fields := map[string]json.RawMessage{}
	for d.More() {
		tok, err := d.Token()
		if err != nil {
			return nil, err
		}
		name, ok := tok.(string)
		if !ok || fields[name] != nil || len(allowed) > 0 && !slices.Contains(allowed, name) {
			return nil, fmt.Errorf("invalid or repeated field %q", name)
		}
		var value json.RawMessage
		if err := d.Decode(&value); err != nil {
			return nil, err
		}
		if string(value) == "null" || string(value) == `""` {
			return nil, fmt.Errorf("empty %q", name)
		}
		fields[name] = value
	}
	if _, err := d.Token(); err != nil {
		return nil, err
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, errors.New("unexpected data after object")
	}
	return fields, nil
}

func validMode(m string) bool { return m == "ask" || m == "auto" || m == "full" }
func validRule(r string) bool { return r == "ask" || r == "agent" || r == "allow" || r == "deny" }

func parseSettings(fields map[string]json.RawMessage) (PromptSettings, error) {
	var s PromptSettings
	if raw := fields["mode"]; raw != nil {
		if json.Unmarshal(raw, &s.Mode) != nil || !validMode(s.Mode) {
			return s, errors.New("mode must be ask, auto or full")
		}
	}
	if raw := fields["rules"]; raw != nil {
		if _, err := policyObject(raw); err != nil {
			return s, err
		}
		if err := json.Unmarshal(raw, &s.Rules); err != nil {
			return s, err
		}
		for name, rule := range s.Rules {
			if !validPermission(name) || !validRule(rule) {
				return s, fmt.Errorf("invalid permission rule %q for %q", rule, name)
			}
		}
	}
	return s, nil
}

func parsePolicy(raw []byte) (PromptPolicy, error) {
	var p PromptPolicy
	fields, err := policyObject(raw, "mode", "rules", "targets")
	if err != nil {
		return p, err
	}
	defaults, err := parseSettings(fields)
	if err != nil {
		return p, err
	}
	p.Mode, p.Rules = defaults.Mode, defaults.Rules
	if p.Mode == "" {
		p.Mode = "auto"
	}
	if raw := fields["targets"]; raw != nil {
		targets, err := policyObject(raw)
		if err != nil {
			return p, err
		}
		p.Targets = make(map[string]PromptSettings, len(targets))
		for id, data := range targets {
			if id == "" || strings.TrimSpace(id) != id || strings.ContainsAny(id, "/\x00\r\n\t") {
				return p, fmt.Errorf("invalid local target %q", id)
			}
			f, err := policyObject(data, "mode", "rules")
			if err != nil {
				return p, err
			}
			s, err := parseSettings(f)
			if err != nil {
				return p, fmt.Errorf("target %q: %w", id, err)
			}
			p.Targets[id] = s
		}
	}
	return p, nil
}

func parsePolicyUpdate(raw []byte) (PromptPolicyUpdate, error) {
	var u PromptPolicyUpdate
	fields, err := policyObject(raw, "mode", "permission", "rule", "clear")
	if err != nil {
		return u, err
	}
	if err := json.Unmarshal(raw, &u); err != nil {
		return u, err
	}
	if len(fields) == 1 && (validMode(u.Mode) || u.Clear == "mode" || validPermission(u.Clear)) ||
		len(fields) == 2 && validPermission(u.Permission) && validRule(u.Rule) {
		return u, nil
	}
	return u, errors.New("set mode (ask, auto, full), permission and rule (allow, deny, ask, agent), or clear (mode or a permission)")
}

func (p PromptPolicy) updated(id string, u PromptPolicyUpdate) PromptPolicy {
	s := p.Targets[id]
	if id == "" {
		s = PromptSettings{Mode: p.Mode, Rules: p.Rules}
	}
	s.Rules = maps.Clone(s.Rules)
	switch {
	case u.Mode != "":
		s.Mode = u.Mode
	case u.Clear == "mode":
		s.Mode = ""
	case u.Clear != "":
		delete(s.Rules, u.Clear)
	default:
		if s.Rules == nil {
			s.Rules = map[string]string{}
		}
		s.Rules[u.Permission] = u.Rule
	}
	if id == "" {
		p.Mode, p.Rules = s.Mode, s.Rules
		if p.Mode == "" {
			p.Mode = "auto"
		}
	} else {
		p.Targets = maps.Clone(p.Targets)
		if p.Targets == nil {
			p.Targets = map[string]PromptSettings{}
		}
		if s.Mode == "" && len(s.Rules) == 0 {
			delete(p.Targets, id)
		} else {
			p.Targets[id] = s
		}
	}
	return p
}

// SetPromptPolicyPath sets the file read on each decision and API request.
func (s *Server) SetPromptPolicyPath(path string) { s.promptPolicyPath = path }

func (s *Server) readPromptPolicy() PromptPolicy {
	if s.promptPolicyPath == "" {
		return PromptPolicy{Mode: "auto"}
	}
	raw, err := os.ReadFile(s.promptPolicyPath)
	if os.IsNotExist(err) {
		return PromptPolicy{Mode: "auto"}
	}
	if err == nil {
		var p PromptPolicy
		p, err = parsePolicy(raw)
		if err == nil {
			return p
		}
	}
	return PromptPolicy{Mode: "ask", Error: fmt.Sprintf("%s: %v", s.promptPolicyPath, err)}
}

func (s *Server) handlePromptPolicy(w http.ResponseWriter, r *http.Request) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	q.Del("token")
	if err != nil || len(q) > 0 && (len(q) != 1 || len(q["target"]) != 1 || q.Get("target") == "") {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "expected only one optional ?target=<id>"})
		return
	}
	var update PromptPolicyUpdate
	if r.Method == http.MethodPut {
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: err.Error()})
			return
		}
		update, err = parsePolicyUpdate(raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: err.Error()})
			return
		}
		// A peer's transport needs well-formed JSON before it can forward it.
		r.Body = io.NopCloser(bytes.NewReader(raw))
	}
	id, physical := q.Get("target"), false
	if id != "" {
		t, ok := s.agentTarget(w, r)
		if !ok {
			return
		}
		if pt, ok := t.(*target.PeerTarget); ok {
			r = r.Clone(r.Context())
			r.URL.RawQuery = q.Encode()
			s.forwardToOwner(w, r, pt, "/api/prompts/policy", "", "")
			return
		}
		id, physical = t.ID(), physicalTarget(t)
	}
	var p PromptPolicy
	if r.Method == http.MethodPut {
		if s.promptPolicyPath == "" {
			writeJSON(w, http.StatusServiceUnavailable, ErrorResponse{Error: "no prompt policy path configured"})
			return
		}
		// Use the same lock as claims so two servers sharing a config
		// compare against the latest policy before either replaces the file.
		unlock, err := (&claimFile{path: s.promptPolicyPath}).lock(claimLockWait)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: err.Error()})
			return
		}
		defer unlock()
		old := s.readPromptPolicy()
		if old.Error != "" {
			writeJSON(w, http.StatusConflict, ErrorResponse{Error: old.Error})
			return
		}
		p = old.updated(id, update)
		if p.loosens(old) {
			writeJSON(w, http.StatusForbidden, ErrorResponse{Code: ErrCodePromptPolicyLoosening, Error: "to loosen the policy, edit " + s.promptPolicyPath + " on the Mac that owns the device"})
			return
		}
		if err := writeJSONFile(s.promptPolicyPath, p); err != nil {
			writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: err.Error()})
			return
		}
	} else {
		p = s.readPromptPolicy()
	}
	if id != "" {
		p = p.effective(id, physical)
	}
	writeJSON(w, http.StatusOK, p)
}
