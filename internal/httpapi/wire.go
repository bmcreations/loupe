package httpapi

import "github.com/bmcreations/loupe/internal/target"

// ErrorResponse is the body every JSON error response on this API shares:
// one string naming what went wrong. It replaces what used to be an ad hoc
// map[string]string{"error": ...} built fresh at each call site -- the two
// marshal identically, but only a named type gives apischema (see
// internal/apischema) something to point a $ref at, and a caller something
// to unmarshal into without guessing the shape.
//
// The handful of plain-text 405s built with http.Error directly ("POST
// only", "GET only" in agent.go and events.go) are not this type: they
// predate it, are not JSON, and are left alone deliberately -- see
// internal/apischema's endpoints table for where they are named instead of
// schematized.
type ErrorResponse struct {
	Error string `json:"error"`
	// Code names an error a client acts on rather than only shows. It is
	// empty for every error but the ErrCode constants below.
	Code string `json:"code,omitempty"`
	// RetryAfterMs is how long to wait before trying again, set only with
	// ErrCodeHumanHeld.
	RetryAfterMs int64 `json:"retryAfterMs,omitempty"`
	// ID names the recording that caused an ErrCodeRecording 409 on a start,
	// when it is known, and the flag behind an ErrCodeInterrupted or
	// ErrCodeUnreadInterrupt 409.
	ID string `json:"id,omitempty"`
	// Claim is the claim that caused an ErrCodeClaimed 409.
	Claim *ClaimInfo `json:"claim,omitempty"`
	// Fingerprint is the certificate an ErrCodeConfirmFingerprint 409 asks
	// to have confirmed, as hex SHA-256 of its DER.
	Fingerprint string `json:"fingerprint,omitempty"`
	// Candidates are the nodes behind an ErrCodeAmbiguous 409, without
	// their children, or an ErrCodeNoMatch 404's when an index ran past
	// them.
	Candidates []*target.Node `json:"candidates,omitempty"`
	// Listeners and Active are the sessions an ErrCodeToRequired 409's flag
	// could be sent to, as GET /api/flags/listeners lists them.
	Listeners []FlagListener `json:"listeners,omitempty"`
	Active    []FlagListener `json:"active,omitempty"`
	// At is the node found at the tap's point behind an ErrCodeExpectMismatch
	// 409, without its children. It is absent when no node holds the point.
	At *target.Node `json:"at,omitempty"`
	// Names are the extensions loupe's index lists, behind a 404 from POST
	// /api/extensions/managed for a name it doesn't.
	Names []string `json:"names,omitempty"`
	// Prompt is the permission prompt behind an ErrCodePromptBlocked 409, or
	// one that was up when a wait or an ambiguous match gave up.
	Prompt *PromptInfo `json:"prompt,omitempty"`
}

// ErrCodeHubHeld is POST /api/input's 409 when Device Hub holds an iOS
// simulator's buttons and keyboard and this server has not claimed it. The
// action that takes them back, "reclaim", closes that simulator's apps, so a
// client asks its user before sending it.
const ErrCodeHubHeld = "hubHeld"

// ErrCodeTouchRejected is POST /api/input's 409 when a tap or swipe reached
// the device and Android's input dispatcher threw it away, usually because a
// pointer is stuck down (docs/internals/traps.md, trap 50). The error carries the
// dispatcher's reason. Nothing moved on the screen.
const ErrCodeTouchRejected = "touchRejected"

// ErrCodeNoMatch is POST /api/input's 404 when a tap's match names no node
// on the screen, after waiting waitMs for one. Nothing was touched.
const ErrCodeNoMatch = "noMatch"

// ErrCodeAmbiguous is POST /api/input's 409 when a tap's match names more
// than one node and no index. Candidates lists them; nothing was touched.
const ErrCodeAmbiguous = "ambiguous"

// ErrCodeExpectMismatch is POST /api/input's 409 when a tap's expect names
// no node that holds its x and y: the screen is not the one the caller
// planned the tap on. At names what is there instead; nothing was touched.
const ErrCodeExpectMismatch = "expectMismatch"

// ErrCodePromptBlocked is the 409 for input stopped by a permission
// prompt. Prompt says who answers and which choices the prompt offers.
// The requested input was not sent, but an answer may have been: Error says
// so when one was tapped and the prompt stayed up.
const ErrCodePromptBlocked = "promptBlocked"

// ErrCodePromptGone is the 409 when the named prompt has gone, including
// when a rule answered it before the requested tap could be sent.
const ErrCodePromptGone = "promptGone"

// ErrCodePromptPolicyLoosening is the 403 for a change that would loosen
// the policy for any permission on any target.
const ErrCodePromptPolicyLoosening = "promptPolicyLoosening"

// ErrCodePairedPhoneRequired is the 403 for an answer from anything but a
// paired phone. An agent's credential, a share and the server token all get it.
const ErrCodePairedPhoneRequired = "pairedPhoneRequired"

// ErrCodeRequestGone is the 409 when the named policy request was already
// answered or replaced, or ended with the agent's claim.
const ErrCodeRequestGone = "requestGone"

// ErrCodePhoneUnreachable is POST /api/input's 503 when a physical iPhone did
// not accept the input: CoreDevice refused it before anything was sent, the
// server woke the tunnel with devicectl and sent it once more, and CoreDevice
// refused again. Nothing reached the phone, so retrying is safe. `error` has
// CoreDevice's text and devicectl's outcome. It never covers a send that went
// out; that is ErrCodePhoneDeliveryUnknown.
const ErrCodePhoneUnreachable = "phoneUnreachable"

// ErrCodePhoneDeliveryUnknown is POST /api/input's 503 when a send to a
// physical iPhone went out and whether the phone received it is unknown:
// simcap reported a failure after sending, or did not reply in its budget.
// The input may have landed, so do not retry blindly: a second try could tap
// twice, press Home twice or double a character. CoreDevice gives no delivery
// receipt, so even a 200 means sent and the capability still answered.
const ErrCodePhoneDeliveryUnknown = "phoneDeliveryUnknown"

// ErrCodeRunnerStarting is POST /api/input's 503 when a touch on an iPhone
// below iOS 27 found its XCUITest runner not answering yet. Nothing was sent
// and the touch started the runner, so retrying in a few seconds is safe.
const ErrCodeRunnerStarting = "runnerStarting"

// ErrCodeRunnerUnavailable is POST /api/input's 422 when a touch on an
// iPhone below iOS 27 cannot reach a runner at all: none is built, or the
// phone is on Wi-Fi, which usbmuxd does not carry. `error` says which.
const ErrCodeRunnerUnavailable = "runnerUnavailable"

// ErrCodeHumanHeld is POST /api/input's 409 when a viewer has used the target
// within the human hold, or has a finger down on it now. Nothing was sent to
// the device. RetryAfterMs says when the hold lapses if nobody touches it
// again, and the Retry-After header says the same in whole seconds.
const ErrCodeHumanHeld = "humanHeld"

// ErrCodeInterrupted is POST /api/input's 409 when the person interrupted the
// caller with a flag (kind "interrupt") it has not read since. ID is the
// flag's. The device may have changed under the caller: it reads the flag
// with GET /api/flags?id=, which lifts the refusal, and decides from the
// screen as it is now whether what it was doing still applies.
const ErrCodeInterrupted = "interrupted"

// ErrCodeUnreadInterrupt is DELETE /api/flags's 409 when a flag it would
// delete is an interrupt its agent has not read: deleting it would lift the
// person's stop unread. ID is the flag's. Nothing was deleted, not even a
// ?target='s other flags. Reading it with GET /api/flags?id= once it has
// ended, as the agent it stops, lifts the interrupt and the delete then goes
// through.
const ErrCodeUnreadInterrupt = "unreadInterrupt"

// ErrCodeToRequired is POST /api/flags's 409 for a flag that names no `to`
// and that loupe found no session for: none holds the target, none called
// about it in the last 15 minutes, and not exactly one listens. Nothing was
// stored. Listeners and Active are who it could be sent to; send it again
// with `to`. POST /api/flags/end answers it too, for an interrupt's end that
// carries a note or region and still has nobody, and leaves the flag open.
const ErrCodeToRequired = "toRequired"

// ErrCodeClaimed is the 409 an agent gets for input on a target another agent
// has claimed, and for claiming or releasing one. `claim` names the holder.
// Nothing was sent to the device. There is no retry time: the claim lasts
// until its holder releases it or stops calling for claimLease.
const ErrCodeClaimed = "claimedBy"

// ErrCodeClaimLapsed is the 409 a caller gets for input on a target it held
// until its claim lapsed (no call for claimLease) and nobody has claimed
// since. Nothing was sent to the device. It repeats on each input until the
// caller claims the target again, or claimLapsedFor after the lapse; any
// other agent's claim answers ErrCodeClaimed instead.
const ErrCodeClaimLapsed = "claimLapsed"

// ErrCodeClaimLockBusy is the 503 for a claim, a release or a boot by the
// holder when another loupe server on the machine has held the claims file's
// lock for claimLockWait, as a server stopped mid-change does. Nothing was
// claimed, released or booted. Retry-After says when to try again; the lock is
// free once that server goes on or exits.
const ErrCodeClaimLockBusy = "claimLockBusy"

// ErrCodeHandsOff is the 409 every agent gets for input on a target the
// person has marked hands off. It lasts until they clear it.
const ErrCodeHandsOff = "handsOff"

// ErrCodeNotInstalled is the launch action's 404 when the target has no app
// by that name.
const ErrCodeNotInstalled = "notInstalled"

// ErrCodeNoLaunchActivity is the launch action's 422 when the package is
// installed and has no launcher activity, so it opens only with "activity"
// named.
const ErrCodeNoLaunchActivity = "noLaunchActivity"

// ErrCodeAppNotRunning is GET /api/app?package=<name> for an app with no
// process on the target: a 409, since launching it is what changes the
// answer.
const ErrCodeAppNotRunning = "appNotRunning"

// ErrCodeNoSuchActivity is the launch action's 404 when the named activity
// is not one the package declares.
const ErrCodeNoSuchActivity = "noSuchActivity"

// ErrCodeNoURLHandler is the openURL action's 422 when nothing on the device
// handles the URL, such as a custom scheme whose app is not installed.
const ErrCodeNoURLHandler = "noHandler"

// ErrCodeOfflineUnconfirmed means the launched app did not acknowledge the change.
const ErrCodeOfflineUnconfirmed = "offlineUnconfirmed"

// ErrCodeNoCameraShim is the launch action's 422 on a physical iPhone with a
// camera image staged, when the app cannot be given the camera shim: it is
// not development-signed, or no local identity shares its team.
const ErrCodeNoCameraShim = "noCameraShim"

// ErrCodeRecording is POST /api/record's 409 when the target is already
// recording, and the 409 for fetching the MP4, a contact sheet or a DELETE
// of a recording that has not ended. Stop it first.
const ErrCodeRecording = "recording"

// ErrCodeBusy is POST /api/devices/shutdown's and DELETE /api/devices's 409
// while another shutdown or delete of the same target is still running, and
// POST /api/claims's 409 for a new claim made while one is.
const ErrCodeBusy = "busy"

// ErrCodeNotSupported is POST /api/devices/shutdown's and DELETE
// /api/devices's 422 when the target is not an AVD or simulator this server
// can act on, or is not in a state the action applies to (a shut-down AVD
// has nothing to shut down). It is also GET /api/logcat's 422 for a
// format or a since the target's log cannot give.
const ErrCodeNotSupported = "notSupported"

// ErrCodeNoPaste is a /api/drop where no Paste item appeared: the point is
// not a field that takes an image. The client falls back to /api/media.
const ErrCodeNoPaste = "noPaste"

// ErrCodePasteFailed is a /api/drop where Paste was tapped and the field's
// value did not change, after a second try.
const ErrCodePasteFailed = "pasteFailed"

// ErrCodeSimcapOutdated is /api/drop's 501 when simcap was built before it
// could put an image on the pasteboard. Rebuilding it (make simcap) fixes it;
// it is 501 like ErrCodeNoFFmpeg, a tool this server lacks, not a device that
// failed.
const ErrCodeSimcapOutdated = "simcapOutdated"

// ErrCodeUnsupported is a /api/drop on a target that cannot paste an image.
// It is not ErrCodeNotSupported because the client was written against
// "unsupported".
const ErrCodeUnsupported = "unsupported"

// ErrCodeNoFFmpeg is GET /api/record/{id}/frames's 501 when ffmpeg is not
// on PATH, in /opt/homebrew/bin or in /usr/local/bin.
const ErrCodeNoFFmpeg = "noFFmpeg"

// ErrCodeSharedClipboardOff is /api/clipboard/shared's 409 while this
// server's sharedClipboard is off, including a long-poll that was waiting
// when it was turned off.
const ErrCodeSharedClipboardOff = "disabled"

// OKResponse is the body a handler sends when there is nothing to report but
// success -- /healthz and a successful /api/input action. Like
// ErrorResponse, this replaces an ad hoc map literal built at each call site
// so apischema has a named type to describe.
type OKResponse struct {
	OK bool `json:"ok"`
}

// ErrCodeServerDown is POST /api/servers' 502 when the peer cannot be
// reached, and the reason on the rows of a peer that stopped answering.
const ErrCodeServerDown = "serverDown"

// ErrCodeUnsupportedProtocol is POST /api/servers' 502 when the owner ends the
// stream connection with session.EndedUnsupportedProtocol: it speaks no
// version of the session protocol this server does.
const ErrCodeUnsupportedProtocol = "unsupportedProtocol"

// ErrCodeCertChanged is POST /api/servers' 502 when the peer's certificate
// does not match its pin. Removing the server and adding it
// again takes the new certificate.
const ErrCodeCertChanged = "certChanged"

// ErrCodeConfirmFingerprint is POST /api/servers' 409 when the peer's
// certificate does not verify against the system roots, or no longer matches
// the fingerprint the request carried. No token has been sent to the peer.
// Sending the request again with the answer's fingerprint pins it.
const ErrCodeConfirmFingerprint = "confirmFingerprint"

// ErrCodePeerAuthFailed is a forwarded peer call's 502 when the owner
// rejected the hub's credentials (401), such as a revoked peer session.
// Returning 502 rather than 401 prevents hub clients from treating the
// hub's own auth token as revoked.
const ErrCodePeerAuthFailed = "peerAuthFailed"
