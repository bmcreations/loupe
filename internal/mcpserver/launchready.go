package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/bmcreations/loupe/internal/httpapi"
)

// capLaunchReady is /api/version's name for a launch's ready wait. A server
// without it ignores ready and answers 200 without waiting.
const capLaunchReady = "launch-ready"

// needLaunchReady refuses a ready this server cannot be shown to honour. A
// call asks it before its claim, so a refusal sends the device nothing.
func (c *Client) needLaunchReady(ctx context.Context) error {
	b, err := c.getJSON(ctx, "/api/version", nil)
	var api *APIError
	// A server older than /api/version answers 404, and cannot wait either.
	if err != nil && !(errors.As(err, &api) && api.Status == http.StatusNotFound) {
		return fmt.Errorf("could not check that the server can wait for a launch, so nothing was sent: %w", err)
	}
	var v httpapi.VersionResponse
	if err != nil || json.Unmarshal(b, &v) != nil || !slices.Contains(v.Capabilities, capLaunchReady) {
		return fmt.Errorf("this server cannot wait for a launch (no %q in /api/version) and would ignore ready, so nothing was sent: update loupe, or call again without ready", capLaunchReady)
	}
	return nil
}

// checkReady holds a launch's 200 to the wait that was asked for: expect is
// whether it named text.
func checkReady(body []byte, expect bool) error {
	var res struct {
		Ready *httpapi.LaunchReady `json:"ready"`
	}
	why := ""
	if err := json.Unmarshal(body, &res); err != nil {
		why = "unreadable answer"
	} else {
		why = unready(res.Ready, expect)
	}
	if why == "" {
		return nil
	}
	return fmt.Errorf("the server answered success without showing the app is ready (%s). The app may already have been launched: check the screen before launching again. This call was not retried", why)
}

// unready is why r is not the result of the wait that was asked for, or "".
func unready(r *httpapi.LaunchReady, expect bool) string {
	if r == nil {
		return "no ready result"
	}
	if *r == (httpapi.LaunchReady{}) {
		return "the ready result is empty"
	}
	want := "auto"
	if expect {
		want = "text"
	}
	s := r.Signals
	switch {
	case r.Readiness != want:
		return fmt.Sprintf("readiness is %q, want %q", r.Readiness, want)
	case !s.Alive:
		return "signals.alive is not true"
	case !s.Foreground:
		return "signals.foreground is not true"
	case s.Drawn != nil && !*s.Drawn:
		return "signals.drawn is false"
	case !s.Tree:
		return "signals.tree is not true"
	case !s.Settled:
		return "signals.settled is not true"
	case expect && (s.Text == nil || !*s.Text):
		return "signals.text is not true"
	}
	return ""
}

// checkInstallReady is checkReady for an install, whose launch has a verdict
// of its own: a launch that failed was never waited for.
func checkInstallReady(body []byte, expect bool) error {
	var res httpapi.InstallResponse
	if json.Unmarshal(body, &res) == nil && res.Launch != nil && !res.Launch.OK {
		why := res.Launch.Error
		if res.Launch.Code != "" {
			why = res.Launch.Code + ": " + why
		}
		return fmt.Errorf("installed, but the launch failed (%s), so ready had nothing to wait for", why)
	}
	return checkReady(body, expect)
}

// checkSequenceReady is checkReady for each launch step that asked to wait, in
// a sequence that answered 200.
func checkSequenceReady(steps []stepIn, body []byte) error {
	var res httpapi.SequenceResponse
	// A body that does not parse leaves no steps, so each wait reads as
	// missing.
	_ = json.Unmarshal(body, &res)
	for i, step := range steps {
		if step.Ready == nil {
			continue
		}
		var out []byte
		if i < len(res.Steps) {
			out = res.Steps[i].Body
		}
		if out == nil {
			out = []byte(`{}`)
		}
		if err := checkReady(out, step.Ready.Expect != ""); err != nil {
			return fmt.Errorf("step %d: %w. Later steps may have run", i, err)
		}
	}
	return nil
}
