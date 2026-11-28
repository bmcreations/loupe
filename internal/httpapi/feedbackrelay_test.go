package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bmcreations/loupe/internal/config"
	"github.com/bmcreations/loupe/internal/dest"
)

// relayCase posts a report to a server with setting and env, and says
// whether the relay got it and what the server answered.
func relayCase(t *testing.T, setting *bool, env config.FeedbackEnv) (Feedback, bool) {
	t.Helper()
	var hits atomic.Int32
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Write([]byte(`{"issue":"https://github.com/bmcreations/loupe/issues/1"}`))
	}))
	t.Cleanup(relay.Close)
	s, dir := feedbackServer(t, nil)
	s.feedback.relay = relay.URL
	cfg := config.Default()
	cfg.FeedbackRelay = setting
	withSettingsEnv(s, dir, cfg, env)
	fb := postFeedback(t, s, feedbackBody)
	s.feedback.sending.Wait()
	return fb, hits.Load() > 0
}

// Each rung of setting > LOUPE_FEEDBACK > LOUPE_INSTALL_SOURCE > on.
func TestFeedbackRelayPrecedence(t *testing.T) {
	handset := config.FeedbackEnv{InstallSource: "handset"}
	cases := []struct {
		name    string
		setting *bool
		env     config.FeedbackEnv
		sent    bool
		reason  string
	}{
		{"installed by the person", nil, config.FeedbackEnv{}, true, ""},
		{"bundled in handset", nil, handset, false, "off: installed by handset"},
		{"LOUPE_FEEDBACK=0", nil, config.FeedbackEnv{Feedback: "0"}, false, "off: LOUPE_FEEDBACK=0"},
		{"LOUPE_FEEDBACK=1 beats handset", nil, config.FeedbackEnv{Feedback: "1", InstallSource: "handset"}, true, ""},
		{"LOUPE_FEEDBACK=0 beats no install source", nil, config.FeedbackEnv{Feedback: "0"}, false, "off: LOUPE_FEEDBACK=0"},
		{"setting on beats LOUPE_FEEDBACK=0 and handset", boolPtr(true), config.FeedbackEnv{Feedback: "0", InstallSource: "handset"}, true, ""},
		{"setting off beats LOUPE_FEEDBACK=1", boolPtr(false), config.FeedbackEnv{Feedback: "1"}, false, "off: the feedbackRelay setting is off"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fb, hit := relayCase(t, c.setting, c.env)
			if hit != c.sent {
				t.Fatalf("relay hit = %v, want %v (report %+v)", hit, c.sent, fb)
			}
			if c.sent {
				if fb.Delivery == nil || fb.Delivery.State != "sending" || fb.NotSent != "" {
					t.Fatalf("delivery = %+v, notSent = %q", fb.Delivery, fb.NotSent)
				}
				return
			}
			if fb.Delivery != nil {
				t.Fatalf("delivery = %+v", fb.Delivery)
			}
			// The agent is told plainly that nothing was reported.
			if !strings.HasPrefix(fb.NotSent, "Not sent:") || !strings.Contains(fb.NotSent, c.reason) || !strings.Contains(fb.NotSent, fb.Dir) {
				t.Fatalf("notSent = %q, want it to give %q and %s", fb.NotSent, c.reason, fb.Dir)
			}
		})
	}
}

// A feedback entry is the person's own choice of where reports go, so it
// still delivers with the relay off, and GET /api/feedback says so.
func TestFeedbackEntryDeliversWithTheRelayOff(t *testing.T) {
	s, dir := feedbackServer(t, &dest.File{
		Commands: []dest.Command{{Name: "keep", Program: "/bin/sh", Args: []string{"-c", "cat > " + filepath.Join(t.TempDir(), "got")}}},
		Feedback: &dest.FeedbackTo{Command: "keep"},
	})
	withSettingsEnv(s, dir, config.Default(), config.FeedbackEnv{InstallSource: "handset"})
	fb := postFeedback(t, s, feedbackBody)
	s.feedback.sending.Wait()
	if fb.Delivery == nil || fb.NotSent != "" {
		t.Fatalf("delivery = %+v, notSent = %q", fb.Delivery, fb.NotSent)
	}
	got := feedbackList(t, s).Sending
	if got.To != "destination" || got.Relay.On || got.Relay.Reason != "off: installed by handset" {
		t.Fatalf("sending = %+v", got)
	}
}

func feedbackList(t *testing.T, s *Server) FeedbackResponse {
	t.Helper()
	var list FeedbackResponse
	if err := json.Unmarshal(serveOn(s, http.MethodGet, "/api/feedback", "", nil).Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	return list
}

func TestFeedbackListSaysWhereReportsGo(t *testing.T) {
	s, dir := feedbackServer(t, nil)
	if got := feedbackList(t, s).Sending; got.To != "none" || got.Relay.On {
		t.Fatalf("no settings: sending = %+v", got)
	}
	withSettingsEnv(s, dir, config.Default(), config.FeedbackEnv{})
	if got := feedbackList(t, s).Sending; got.To != "relay" || got.Relay.Source != config.FeedbackFromDefault {
		t.Fatalf("default: sending = %+v", got)
	}
	withSettingsEnv(s, dir, config.Default(), config.FeedbackEnv{InstallSource: "handset"})
	if got := feedbackList(t, s).Sending; got.To != "none" || got.Relay.Source != config.FeedbackFromInstallSource {
		t.Fatalf("handset: sending = %+v", got)
	}
}

func relayField(t *testing.T, body []byte) configField {
	t.Helper()
	var resp struct {
		Fields []configField `json:"fields"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("%s: %v", body, err)
	}
	for _, f := range resp.Fields {
		if f.Name == "feedbackRelay" {
			return f
		}
	}
	t.Fatalf("no feedbackRelay in %s", body)
	return configField{}
}

// /api/config gives feedbackRelay's value in force as a bool, as Handset
// reads it, and where it came from. A PUT sets it over the environment and
// null hands it back.
func TestConfigReportsFeedbackRelayAndWhy(t *testing.T) {
	s, dir := feedbackServer(t, nil)
	withSettingsEnv(s, dir, config.Default(), config.FeedbackEnv{InstallSource: "handset"})

	f := relayField(t, serveOn(s, http.MethodGet, "/api/config", "", nil).Body.Bytes())
	if f.Value != false || f.FileValue != nil || f.Source != "installSource" || f.Reason != "off: installed by handset" || f.Pinned {
		t.Fatalf("unset under handset: %+v", f)
	}

	// Another setting's PUT saves the file without making feedbackRelay set.
	serveOn(s, http.MethodPut, "/api/config", `{"maxFps":30}`, nil)
	if b, _ := os.ReadFile(filepath.Join(dir, "config.json")); strings.Contains(string(b), "feedbackRelay") {
		t.Fatalf("file holds feedbackRelay after a maxFps PUT: %s", b)
	}

	w := serveOn(s, http.MethodPut, "/api/config", `{"feedbackRelay":true}`, nil)
	f = relayField(t, w.Body.Bytes())
	if f.Value != true || f.FileValue != true || f.Source != "file" || f.Reason != "on: the feedbackRelay setting is on" {
		t.Fatalf("after PUT true: %+v", f)
	}
	if !s.relayOn() {
		t.Fatal("relay off after PUT true")
	}

	w = serveOn(s, http.MethodPut, "/api/config", `{"feedbackRelay":null}`, nil)
	f = relayField(t, w.Body.Bytes())
	if f.Value != false || f.FileValue != nil || f.Source != "installSource" {
		t.Fatalf("after PUT null: %+v", f)
	}
}

// -feedback-relay pins the setting over the file and the environment.
func TestConfigFeedbackRelayFlagPins(t *testing.T) {
	s, dir := feedbackServer(t, nil)
	startup := config.Default()
	startup.FeedbackRelay = boolPtr(true)
	s.cfg = NewConfigStore(filepath.Join(dir, "config.json"), config.Default(), map[string]bool{"feedbackRelay": true}, startup, nil).
		WithFeedbackEnv(config.FeedbackEnv{Feedback: "0", InstallSource: "handset"})
	f := relayField(t, serveOn(s, http.MethodGet, "/api/config", "", nil).Body.Bytes())
	if f.Value != true || f.Source != "flag" || !f.Pinned || f.Reason != "on: the feedbackRelay setting is on" {
		t.Fatalf("pinned: %+v", f)
	}
}
