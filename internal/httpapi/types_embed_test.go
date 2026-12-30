package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// followCases is testdata/embed/follow-cases.json, for the server's half.
type followCases struct {
	About  string `json:"about"`
	Select []struct {
		Name    string `json:"name"`
		Mode    string `json:"mode"`
		Targets []struct {
			ID        string `json:"id"`
			Available bool   `json:"available"`
			State     string `json:"state"`
			Reason    string `json:"reason"`
			HandsOff  bool   `json:"handsOff"`
			Claim     *struct {
				Agent   string    `json:"agent"`
				Session string    `json:"session"`
				Since   time.Time `json:"since"`
			} `json:"claim"`
			DrivenBy    string     `json:"drivenBy"`
			DrivenSince *time.Time `json:"drivenSince"`
		} `json:"targets"`
		Boots []struct {
			Target  string    `json:"target"`
			Agent   string    `json:"agent"`
			Session string    `json:"session"`
			Since   time.Time `json:"since"`
		} `json:"boots"`
		Want FollowResponse `json:"want"`
	} `json:"select"`
	BadModes []string        `json:"badModes"`
	Client   json.RawMessage `json:"client"`
}

func loadFollowCases(t *testing.T) followCases {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "testdata", "embed", "follow-cases.json"))
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var c followCases
	if err := dec.Decode(&c); err != nil {
		t.Fatal(err)
	}
	return c
}

// TestFollowCasesFitTheContract fails when a case uses a field or a word
// FollowResponse does not have, or picks a target it did not list.
func TestFollowCasesFitTheContract(t *testing.T) {
	cases := loadFollowCases(t)
	if len(cases.Select) == 0 || len(cases.BadModes) == 0 {
		t.Fatal("no cases")
	}
	for _, c := range cases.Select {
		w := c.Want
		if w.Target == nil {
			if w.Reason != FollowNone || w.Readiness != FollowNone || w.Since != nil {
				t.Errorf("%s: a null target with reason %q, readiness %q, since %v", c.Name, w.Reason, w.Readiness, w.Since)
			}
			continue
		}
		if !slices.Contains([]string{FollowClaim, FollowDriven, FollowBoot}, w.Reason) {
			t.Errorf("%s: reason %q", c.Name, w.Reason)
		}
		if !slices.Contains([]string{FollowReady, FollowWaiting, FollowBlocked}, w.Readiness) {
			t.Errorf("%s: readiness %q", c.Name, w.Readiness)
		}
		if w.Since == nil {
			t.Errorf("%s: a target with no since", c.Name)
		}
		found := false
		for _, tg := range c.Targets {
			found = found || tg.ID == *w.Target
		}
		if !found {
			t.Errorf("%s: picks %q, which is not in its targets", c.Name, *w.Target)
		}
	}
}

func TestFollowNeedsACredential(t *testing.T) {
	_, h := pairingServer(t)
	const path = "/api/follow?mode=active&waitMs=1"
	if rec := pdo(h, call{method: http.MethodGet, path: path}); rec.Code != http.StatusUnauthorized {
		t.Errorf("no credential: %d, want 401", rec.Code)
	}
	if rec := pdo(h, call{method: http.MethodGet, path: path, auth: master}); rec.Code == http.StatusUnauthorized || rec.Code == http.StatusNotFound {
		t.Errorf("master token: %d %s", rec.Code, rec.Body)
	}
}

// TestEmbedCapabilitiesMatchTheirRoutes holds each advertised name to a route
// that answers: a host that reads "follow" must not then get a 501.
func TestEmbedCapabilitiesMatchTheirRoutes(t *testing.T) {
	_, h := pairingServer(t)
	follow := pdo(h, call{method: http.MethodGet, path: "/api/follow?mode=active&waitMs=1", auth: master})
	embedOnly := pdo(h, call{method: http.MethodPost, path: "/api/pairings", body: `{"embedOnly":true}`, auth: master})
	ttl := pdo(h, call{method: http.MethodPost, path: "/api/pairings", body: `{"ttlSeconds":120}`, auth: master})
	for _, c := range []struct {
		name string
		code int
	}{{CapFollow, follow.Code}, {CapEmbedOnlyCodes, embedOnly.Code}, {CapEmbedOnlyCodes, ttl.Code}} {
		if built, listed := c.code != http.StatusNotImplemented, slices.Contains(Capabilities, c.name); built != listed {
			t.Errorf("%s: route answered %d, listed = %v", c.name, c.code, listed)
		}
	}
}

// TestPairingLifetimeIsNeverIgnored: a code whose request names ttlSeconds,
// whatever the number, must not come out as an ordinary 300 s code.
func TestPairingLifetimeIsNeverIgnored(t *testing.T) {
	_, h := pairingServer(t)
	for body, want := range map[string]int{
		`{"ttlSeconds":0}`:    http.StatusNotImplemented,
		`{"ttlSeconds":-1}`:   http.StatusNotImplemented,
		`{"ttlSeconds":1}`:    http.StatusNotImplemented,
		`{"ttlSeconds":300}`:  http.StatusNotImplemented,
		`{"ttlSeconds":301}`:  http.StatusNotImplemented,
		`{}`:                  http.StatusCreated,
		`{"ttlSeconds":null}`: http.StatusCreated,
		`{"label":"phone"}`:   http.StatusCreated,
	} {
		if rec := pdo(h, call{method: http.MethodPost, path: "/api/pairings", body: body, auth: master}); rec.Code != want {
			t.Errorf("%s: %d %s, want %d", body, rec.Code, rec.Body, want)
		}
	}
}

func TestAddCapabilityKeepsTheListSortedAndUnique(t *testing.T) {
	before := slices.Clone(Capabilities)
	t.Cleanup(func() { Capabilities = before })
	Capabilities = []string{"claims", "snapshots"}
	for _, name := range []string{CapFollow, CapAutostart, CapFollow} {
		AddCapability(name)
	}
	if want := []string{"autostart", "claims", "follow", "snapshots"}; !slices.Equal(Capabilities, want) {
		t.Fatalf("Capabilities = %v, want %v", Capabilities, want)
	}
}
