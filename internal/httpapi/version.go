package httpapi

import (
	"log"
	"net/http"
	"os"
	"slices"
)

// APIProtocol is the HTTP API's protocol number. It goes up only when an
// existing route changes in a way an old client cannot follow; a new route,
// field or capability does not move it. It is unrelated to the session wire
// protocol in docs/protocol.md.
const APIProtocol = 1

// APIMinProtocol is the oldest client protocol this server still serves. A
// client that speaks protocol p proceeds when APIMinProtocol <= p <= APIProtocol.
const APIMinProtocol = 1

const capBorrow = "borrow"

// Capabilities names each feature a client may need to switch on, sorted. A
// name is added in the change that adds its feature and is never reused for
// another. It is the same for every run of one build: whether a feature is on
// right now (a helper missing, a setting off) is the feature's own route's
// answer, not this list's.
var Capabilities = []string{
	"apksim",
	capBorrow,
	"camfeed",
	"claims",
	"ext-pages",
	"extensions",
	"launch-inject",
	"launch-ready",
	"managed-extensions",
	"overlays",
	"scoped-disposable",
	"scoped-tokens",
	"snapshots",
}

// Capabilities of the embedded view. Each is absent from Capabilities until
// the change that implements it calls AddCapability, so a host never sees one
// whose route still answers 501.
const (
	// CapEmbed: ?embed=1 pages sign in from a cross-site iframe and speak the
	// host bridge.
	CapEmbed = "embed"
	// CapFollow: GET /api/follow answers.
	CapFollow = "follow"
	// CapEmbedOnlyCodes: POST /api/pairings honours embedOnly and ttlSeconds.
	// Servers without it may ignore both fields and mint an ordinary code, so
	// a host checks for it before it asks.
	CapEmbedOnlyCodes = "embedOnlyCodes"
	// CapAutostart: this build's `loupe start` starts the server on demand.
	CapAutostart = "autostart"
)

// AddCapability adds name to Capabilities, in order and at most once. Call it
// only from an init function: handlers read the list without a lock.
func AddCapability(name string) {
	if i, found := slices.BinarySearch(Capabilities, name); !found {
		Capabilities = slices.Insert(Capabilities, i, name)
	}
}

// distributions are the values Distribution may hold.
var distributions = map[string]bool{"app": true, "brew": true, "dev": true}

// DistributionEnv is the environment variable whoever launches loupe sets to
// say how it was installed: Loupe.app's agent sets "app", the Homebrew
// service "brew", a checkout's loupe-supervisor.sh "dev".
const DistributionEnv = "LOUPE_DISTRIBUTION"

// VersionResponse is GET /api/version's body.
type VersionResponse struct {
	// Version is what `loupe version` prints: the release tag set with
	// -ldflags "-X main.version=...", or "dev" for a plain go build. It is for
	// display only: a client never orders or compares it.
	Version string `json:"version"`
	// Protocol is APIProtocol.
	Protocol int `json:"protocol"`
	// MinProtocol is APIMinProtocol.
	MinProtocol int `json:"minProtocol"`
	// Capabilities is the sorted Capabilities list.
	Capabilities []string `json:"capabilities"`
	// Distribution is "app", "brew" or "dev", as the launcher set it, and
	// absent when it did not say.
	Distribution string `json:"distribution,omitempty"`
}

// SetVersion sets the display version /api/version reports.
func (s *Server) SetVersion(v string) { s.version = v }

// SetDistribution sets what /api/version reports as distribution. A value
// other than app, brew or dev is dropped with a log line, so the field is
// absent rather than wrong.
func (s *Server) SetDistribution(d string) {
	if d != "" && !distributions[d] {
		log.Printf("version: ignoring %s=%q: want app, brew or dev", DistributionEnv, d)
		d = ""
	}
	s.distribution = d
}

// DistributionFromEnv is SetDistribution's argument read from DistributionEnv.
func DistributionFromEnv() string { return os.Getenv(DistributionEnv) }

func (s *Server) handleVersion(w http.ResponseWriter, r *http.Request) {
	w.Header().Set(HeaderServerID, s.ServerID())
	writeJSON(w, http.StatusOK, VersionResponse{
		Version:      s.version,
		Protocol:     APIProtocol,
		MinProtocol:  APIMinProtocol,
		Capabilities: append([]string(nil), Capabilities...),
		Distribution: s.distribution,
	})
}
