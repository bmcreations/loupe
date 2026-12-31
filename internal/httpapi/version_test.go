package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

func getVersion(t *testing.T, s *Server) (VersionResponse, map[string]json.RawMessage) {
	t.Helper()
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/version", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	var got VersionResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	return got, raw
}

func TestVersionReportsWhatWasSet(t *testing.T) {
	s := &Server{}
	s.SetVersion("v0.9.0")
	got, _ := getVersion(t, s)
	if got.Version != "v0.9.0" {
		t.Fatalf("version = %q, want v0.9.0", got.Version)
	}
}

// TestVersionCarriesTheContract pins the fields a client decides on:
// protocol and minProtocol as integers, and the capability list.
func TestVersionCarriesTheContract(t *testing.T) {
	s := &Server{}
	s.SetVersion("dev")
	got, raw := getVersion(t, s)
	if got.Protocol != 1 || got.MinProtocol != 1 {
		t.Fatalf("protocol, minProtocol = %d, %d; want 1, 1", got.Protocol, got.MinProtocol)
	}
	for _, k := range []string{"protocol", "minProtocol"} {
		var n int
		if err := json.Unmarshal(raw[k], &n); err != nil {
			t.Errorf("%s = %s, want a JSON integer: %v", k, raw[k], err)
		}
	}
	want := []string{"apksim", "borrow", "camfeed", "claims", "ext-pages", "extensions", "launch-inject", "launch-ready", "managed-extensions", "overlays", "scoped-disposable", "scoped-tokens", "snapshots"}
	// The embedded view's names come and go with their own features;
	// TestEmbedCapabilitiesMatchTheirRoutes holds them to it.
	embed := []string{CapEmbed, CapFollow, CapEmbedOnlyCodes, CapAutostart}
	got.Capabilities = slices.DeleteFunc(got.Capabilities, func(c string) bool { return slices.Contains(embed, c) })
	if !slices.Equal(got.Capabilities, want) {
		t.Fatalf("capabilities = %v, want %v", got.Capabilities, want)
	}
}

// TestCapabilitiesAreSortedAndUnique keeps the list a client can binary
// search and diff: a name added out of order, or twice, fails here.
func TestCapabilitiesAreSortedAndUnique(t *testing.T) {
	if !slices.IsSorted(Capabilities) {
		t.Fatalf("Capabilities not sorted: %v", Capabilities)
	}
	if len(slices.Compact(slices.Clone(Capabilities))) != len(Capabilities) {
		t.Fatalf("Capabilities has a duplicate: %v", Capabilities)
	}
}

// TestVersionCapabilitiesAreACopy keeps a handler's caller from editing the
// package list through the response.
func TestVersionCapabilitiesAreACopy(t *testing.T) {
	before := slices.Clone(Capabilities)
	got, _ := getVersion(t, &Server{})
	got.Capabilities[0] = "changed"
	if !slices.Equal(Capabilities, before) {
		t.Fatalf("Capabilities changed through the response: %v", Capabilities)
	}
}

func TestVersionDistribution(t *testing.T) {
	for _, tc := range []struct {
		set     string
		want    string
		present bool
	}{
		{"app", "app", true},
		{"brew", "brew", true},
		{"dev", "dev", true},
		{"", "", false},
		{"homebrew", "", false},
		{"APP", "", false},
	} {
		s := &Server{}
		s.SetDistribution(tc.set)
		got, raw := getVersion(t, s)
		_, present := raw["distribution"]
		if got.Distribution != tc.want || present != tc.present {
			t.Errorf("SetDistribution(%q): distribution = %q present=%v, want %q present=%v",
				tc.set, got.Distribution, present, tc.want, tc.present)
		}
	}
}

func TestDistributionFromEnv(t *testing.T) {
	t.Setenv(DistributionEnv, "brew")
	if got := DistributionFromEnv(); got != "brew" {
		t.Fatalf("DistributionFromEnv = %q, want brew", got)
	}
}
