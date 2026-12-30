package httpapi

import "time"

// PairingRequest is POST /api/pairings' body.
type PairingRequest struct {
	// Target is the targets the paired device should open, carried to the
	// pairing link. Not secret, and not a restriction.
	Target []string `json:"target,omitempty"`
	// Label names the device the code is for. The redeemer's own label wins.
	Label string `json:"label,omitempty"`
	// CanPair lets the session the code is redeemed for mint codes itself.
	CanPair bool `json:"canPair,omitempty"`
	// Agent marks the session the code is redeemed for as an AI agent's
	// token, so clients can list agents apart from paired devices.
	Agent bool `json:"agent,omitempty"`
	// EmbedOnly holds the code to an embedded view's session (kind embed).
	// Check for the embedOnlyCodes capability first: an older server ignores
	// the field and mints an ordinary code.
	EmbedOnly bool `json:"embedOnly,omitempty"`
	// TTLSeconds is how long the code can be redeemed, PairingTTLMin to
	// PairingTTLMax. Absent (or null) is 300. A pointer so an explicit 0 is
	// refused as out of range, not taken as absent. Needs the embedOnlyCodes
	// capability.
	TTLSeconds *int `json:"ttlSeconds,omitempty"`
}

// The range PairingRequest.TTLSeconds may name, in seconds.
const (
	PairingTTLMin = 1
	PairingTTLMax = 300
)

// Why GET /api/follow picked its target (FollowResponse.Reason).
const (
	FollowClaim  = "claim"  // it holds the newest matching claim
	FollowDriven = "driven" // no claim matched, and an agent is driving it
	FollowBoot   = "boot"   // nothing else matched, and it is booting
	FollowNone   = "none"   // nothing matched: target is null
)

// Whether a view can stream the picked target (FollowResponse.Readiness).
const (
	FollowReady = "ready"
	// FollowWaiting: booting, or stopped. Opening a stopped target would boot
	// it, which following must not do.
	FollowWaiting = "waiting"
	// FollowBlocked: hands off, or not available. The target's row in
	// GET /api/targets carries the reason to show.
	FollowBlocked = "blocked"
)

// FollowResponse is GET /api/follow's body: the target a following view should
// show. testdata/embed/follow-cases.json holds the selection cases.
type FollowResponse struct {
	// Rev changes whenever the pick may have. Send it back as ?after= to wait
	// for the next change.
	Rev int64 `json:"rev"`
	// Mode is the request's: "active" or "session:<id>".
	Mode string `json:"mode"`
	// Target is null when nothing matches the mode.
	Target *string `json:"target"`
	// Reason is one of the Follow reasons above.
	Reason string `json:"reason"`
	// Agent and Session are whose claim, input or boot picked the target,
	// empty when unknown. Input names an agent but no session.
	Agent   string `json:"agent"`
	Session string `json:"session"`
	// Since is when that claim, input or boot began, null with no target.
	Since *time.Time `json:"since"`
	// State is the device's: "up", "booting" or "stopped", as
	// GET /api/devices/boot says it, and empty with no target.
	State string `json:"state"`
	// Readiness is "ready", "waiting" or "blocked", and "none" with no target.
	Readiness string `json:"readiness"`
	// Paused is always false here. Pausing is the view's own state; the field
	// is present so a view can hand the same object to its host.
	Paused bool `json:"paused"`
}
