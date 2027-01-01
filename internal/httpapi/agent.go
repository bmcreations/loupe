package httpapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/bmcreations/loupe/internal/target/ios"

	"github.com/bmcreations/loupe/internal/target/android"

	"github.com/bmcreations/loupe/internal/composetree"
	"github.com/bmcreations/loupe/internal/session"
	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/revyl"
)

// InputActions lists every action handleInput's switch dispatches on, in the
// order that switch checks them. It exists so nothing else has to copy the
// list by hand: apischema builds POST /api/input's request schema directly
// from it (see internal/apischema/schema.go's inputActionSchemas), and
// TestEveryInputActionDispatches drives each entry through handleInput and
// requires it not fall through to the "unknown action" branch -- so an
// action added to the switch and forgotten here fails a test rather than
// silently shipping a schema an agent's generated client cannot see.
var InputActions = []string{"tap", "swipe", "pinch", "longPress", "text", "key", "button", "rotate", "reclaim", "hardwareKeyboard", "launch", "terminate", "openURL", "answer", "move", "wait", "scroll"}

// InputRequiredFields names the JSON fields handleInput requires present --
// not merely non-zero, since x=0 and keycode=0 are both coordinates and
// codes a caller can genuinely mean -- for each action in InputActions.
// validateInputRequest checks the raw decoded body against this table
// before the switch below ever runs, and apischema builds POST /api/input's
// oneOf request schema from the same table (inputActionSchemas), so the
// wire contract and the handler's own validation cannot drift apart. A
// field named here and missing from the request is a 400 naming it; ms and
// to, which no action requires, stay optional (a swipe with no ms takes
// defaultSwipeMs, and a rotate with no to cycles from the current
// rotation). A tap's match stands in for its x and y: see InputMatchFields.
var InputRequiredFields = map[string][]string{
	"tap":   {"x", "y"},
	"swipe": {"x", "y", "x2", "y2"},
	"pinch": {"x", "y", "scale"},
	// ms stays optional: without it the finger is held defaultLongPressMs.
	"longPress": {"x", "y"},
	"text":      {"text"},
	"key":       {"keycode"},
	"button":    {"button"},
	"rotate":    nil,
	"reclaim":   nil,
	// on is required rather than defaulting: a switch with a default
	// direction would flip a simulator's keyboard for a caller that forgot
	// which way it meant.
	"hardwareKeyboard": {"on"},
	// activity stays optional: without it the launcher activity opens.
	"launch": {"package"},
	// A terminate names its app the way a launch does.
	"terminate": {"package"},
	"openURL":   {"url"},
	// An answer names the prompt it is for, so one that changed is not
	// answered by mistake.
	"answer": {"prompt", "choice"},
	"move":   {"x", "y"},
	// A wait with ms pauses that long; with a match instead it waits for
	// the node to appear (InputMatchFields).
	"wait": {"ms"},
	// x and y are optional: they pick which scrollable a scroll drags in.
	"scroll": {"direction"},
}

// InputMatchFields names the actions that can find their point in the view
// hierarchy instead of being given one, and the fields that do it. A body
// carrying any of them is checked against this set rather than
// InputRequiredFields, and must not also carry the fields it replaces: a
// tap with both a match and an x would leave the caller guessing which one
// won. apischema gives each of these actions a second oneOf variant from
// this table, so the schema and validateInputRequest agree.
var InputMatchFields = map[string][]string{
	"tap":       {"match"},
	"longPress": {"match"},
	"wait":      {"match"},
}

// defaultLongPressMs is how long a longPress holds its finger when the
// caller gives no ms: past the half second a system long press waits for.
const defaultLongPressMs = 1000

// MaxLongPressMs bounds a longPress's ms. The request's own timeout grows by
// the hold, so this is also how long one call can keep a finger down.
const MaxLongPressMs = 10_000

// defaultWaitMs is how long a wait for a node looks when its match gives no
// waitMs. A wait that looked once would not be a wait.
const defaultWaitMs = 10_000

// launchTimeout covers am start -W, which waits for the activity to draw.
// A cold start of a large debug build runs to several seconds, past
// agentTimeout.
const launchTimeout = 30 * time.Second

// agentTimeout bounds a device round trip. uiautomator has to wait for the
// window to go idle before it can dump, which on a busy screen is not instant,
// and `input` spawns app_process. Ten seconds is generous for both and still
// short enough that a wedged device fails rather than hangs.
const agentTimeout = 10 * time.Second

// UIResponse is what /api/ui returns. Width and Height are on the wire because
// every coordinate below them is a device pixel, and a caller that wants to
// reason about a fraction of the screen cannot get there from the tree alone.
type UIResponse struct {
	Target   string         `json:"target"`
	Width    int            `json:"width"`
	Height   int            `json:"height"`
	Rotation int            `json:"rotation"`
	Nodes    []*target.Node `json:"nodes"`
	// Prompt is the system permission prompt covering the app, absent when
	// none is up. Physical devices do not report one.
	Prompt *PromptInfo `json:"prompt,omitempty"`
	// Composables and ComposeError are set only for ?compose=1. A compose
	// failure never fails the request: the uiautomator tree still comes
	// back, with ComposeError saying why it carries no names.
	Composables  []*composetree.Composable `json:"composables,omitempty"`
	ComposeError string                    `json:"composeError,omitempty"`
	// ReactError is set only for ?react=1, and like ComposeError says why
	// the tree carries no component names.
	ReactError string `json:"reactError,omitempty"`
}

// handleUI reports the on-screen view hierarchy.
//
// This is the read half of driving a device without looking at the video. A
// caller locating a button in a decoded frame is doing image work to recover
// something the accessibility tree states outright, and the tree survives a
// theme change, a resolution change and a MaxSize downscale, none of which the
// pixels do.
func (s *Server) handleUI(w http.ResponseWriter, r *http.Request) {
	t, ok := s.agentTarget(w, r)
	if !ok {
		return
	}
	insp, ok := t.(target.Inspector)
	if !ok {
		writeJSON(w, http.StatusNotImplemented, ErrorResponse{
			Error: fmt.Sprintf("target %q has no view hierarchy", t.ID()),
		})
		return
	}
	react, wantReact, err := parseReactQuery(r.URL.Query())
	if err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: err.Error()})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), agentTimeout)
	defer cancel()
	ctx = s.peerReadCtx(ctx, r, t)

	ui, err := insp.Inspect(ctx)
	if err != nil {
		s.traceAgent(r, t.ID(), "ui", err)
		writeInspectError(w, err)
		return
	}

	resp := UIResponse{
		Target: t.ID(), Width: ui.Width, Height: ui.Height, Rotation: ui.Rotation,
		Prompt: promptInfo(s.promptIn(ctx, t, ui)),
	}
	if r.URL.Query().Get("compose") == "1" {
		// Before pruning: Prune copies nodes, so names set afterwards would
		// land on the full tree and never reach an interactive=1 caller.
		resp.Composables, resp.ComposeError = composables(ctx, t, ui.Root)
	}
	if wantReact {
		// After compose, whose names it leaves alone, and before pruning.
		resp.ReactError = s.reactNames(ctx, r, t, ui, react)
	}
	// Full tree by default. A hierarchy is mostly layout containers, so the
	// pruned form is the one worth reading, but defaulting to it would make
	// the endpoint lossy in a way the caller could not detect.
	if r.URL.Query().Get("interactive") == "1" {
		resp.Nodes = target.Prune(ui.Root)
		if resp.Nodes == nil {
			// Prune returns nil, not [], when pruning leaves nothing -- an
			// interesting-free tree is rare but not impossible (a blank
			// activity). Nodes carries no omitempty, so the schema promises
			// an array; a nil slice would marshal as null and break a caller
			// that assumes it can range over the field unconditionally.
			resp.Nodes = []*target.Node{}
		}
	} else {
		resp.Nodes = []*target.Node{ui.Root}
	}
	s.traceAgent(r, t.ID(), "ui", nil)
	writeJSON(w, http.StatusOK, resp)
}

// composeStableEvery is how often /api/ui?compose=1 re-asks the agent while
// the tree is still growing. A first reply right after attach is short
// (trap 53); a few hundred ms later it has settled.
const composeStableEvery = 150 * time.Millisecond

// composables reads the composable tree of t's foreground app and names the
// nodes under root after it. The error comes back as a string for
// UIResponse.ComposeError rather than failing the request.
func composables(ctx context.Context, t target.Target, root *target.Node) ([]*composetree.Composable, string) {
	ci, ok := t.(target.ComposeInspector)
	if !ok {
		return nil, "target has no compose inspector"
	}
	dump, err := ci.ComposeDump(ctx)
	if err != nil {
		return nil, err.Error()
	}
	comps, err := composetree.Stable(ctx, dump.Fetch, composeStableEvery)
	if err != nil {
		return nil, dump.Package + ": " + err.Error()
	}
	android.AnnotateComposables(root, comps)
	return comps, ""
}

// screenshotTimeout is separate from agentTimeout because screencap is a
// different shape of wait: it does not block on window idle the way uiautomator
// does, but it copies a full framebuffer back over the adb transport, which on
// a high-resolution device is several megabytes.
const screenshotTimeout = 15 * time.Second

// handleScreenshot returns one PNG of the device screen.
//
// It exists because /api/ui answers structure and labels and nothing else.
// Colour, spacing, custom-drawn surfaces and anything rendered outside the
// accessibility tree need pixels, and before this the only way to get a pixel
// out of loupe was to open a stream and decode it.
//
// It reads the framebuffer rather than the video path deliberately. A frame off
// the canvas has been through MaxSize and through the encoder, and it only
// exists while a viewer is attached; this needs no session and is the device's
// own resolution.
func (s *Server) handleScreenshot(w http.ResponseWriter, r *http.Request) {
	t, ok := s.agentTarget(w, r)
	if !ok {
		return
	}
	shot, ok := t.(target.Screenshotter)
	if !ok {
		writeJSON(w, http.StatusNotImplemented, ErrorResponse{
			Error: fmt.Sprintf("target %q cannot be captured", t.ID()),
		})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), screenshotTimeout)
	defer cancel()
	ctx = s.peerReadCtx(ctx, r, t)

	png, err := shot.Screenshot(ctx)
	if err != nil {
		s.traceAgent(r, t.ID(), "screenshot", err)
		if writeOwnerError(w, err) {
			return
		}
		writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: err.Error()})
		return
	}

	s.traceAgent(r, t.ID(), "screenshot", nil)
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	// Named so a browser save and a share sheet both produce something
	// identifiable rather than "screenshot.png" from three devices.
	w.Header().Set("Content-Disposition",
		fmt.Sprintf("inline; filename=%q", screenshotName(t.ID(), time.Now())))
	w.Write(png)
}

// screenshotName builds a filename that sorts by time and says which device it
// came from. Target ids can contain characters a filename should not, so
// anything outside a conservative set becomes a dash.
func screenshotName(targetID string, now time.Time) string {
	safe := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			return r
		default:
			return '-'
		}
	}, targetID)
	return fmt.Sprintf("loupe-%s-%s.png", safe, now.Format("20060102-150405"))
}

// defaultSwipeMs is the swipe duration used when a caller omits Ms or sends
// zero. It lives here, not in android.Device.Swipe, so handleInput can
// resolve it before the call and publish the duration that actually ran
// rather than a zero the target silently replaced (opus review item 6).
const defaultSwipeMs = 300

// InputToMin and InputToMax bound the rotate action's "to" field -- quarter
// turns clockwise, so 0..3 is the whole range a display can report. Both
// handleInput's own check and apischema's generated schema (fieldOverrides,
// internal/apischema/schema.go) read these constants rather than repeating
// the numbers, so TestRotateToRangeMatchesTheConstants can catch the two
// drifting apart at the type rather than only at whatever cases a test
// happened to try.
const (
	InputToMin = 0
	InputToMax = 3
)

// InputRequest is one action in device pixels, the same space /api/ui
// reports. Action is the only field with no omitempty, but it is not the
// only one handleInput requires: which of X/Y/X2/Y2/Text/Keycode/Button are
// required depends on Action, and handleInput checks their presence in the
// decoded JSON body, not their Go zero value here (see
// validateInputRequest and InputRequiredFields) -- x=0 and keycode=0 are
// both values a caller can legitimately mean, and a struct field alone
// cannot distinguish "sent 0" from "omitted". Every field still defaults to
// its Go zero value when the action does not require it (a "tap" with no
// Ms/Text/Keycode is exactly as valid as one that sends them and gets zeros
// back), which is why they keep omitempty regardless. apischema builds POST
// /api/input's request schema as a oneOf, one variant per InputActions
// entry with InputRequiredFields[action] required, so a generated client
// sees this as a sealed type rather than one flat object with everything
// optional.
type InputRequest struct {
	Action string `json:"action"`
	X      int    `json:"x,omitempty"`
	Y      int    `json:"y,omitempty"`
	X2     int    `json:"x2,omitempty"`
	Y2     int    `json:"y2,omitempty"`
	// Scale is the pinch action's zoom: above 1 spreads two fingers apart,
	// below 1 brings them together. See target.Simulator.Pinch for the
	// spreads it becomes.
	Scale float64 `json:"scale,omitempty"`
	// Ms is the swipe or pinch duration. Zero takes the default; a swipe that is too
	// fast is read as a fling and scrolls further than asked.
	Ms      int    `json:"ms,omitempty"`
	Text    string `json:"text,omitempty"`
	Keycode int    `json:"keycode,omitempty"`
	// Modifiers are held while a key action's keycode is pressed: shift,
	// ctrl, alt and meta (also control, option, cmd). A target that cannot
	// hold them answers 501 rather than pressing the plain key.
	Modifiers []string `json:"modifiers,omitempty"`
	// To is the rotate action's target, 0..3 quarter turns. Nil means "the
	// next one": handleInput reads the current rotation and adds one, mod 4,
	// which is what a rotate button with no state of its own needs to cycle
	// the display. A pointer so an explicit 0 (back to portrait) is
	// distinguishable from "not given" -- a plain int could not tell those
	// apart.
	To *int `json:"to,omitempty"`
	// Button names a device button for the "button" action -- see
	// target.ButtonKeycode. Distinct from Keycode/"key": a button press names
	// what it presses, not a raw code, so an iOS target could resolve the
	// same name to its own HID event.
	Button string `json:"button,omitempty"`
	// On is the hardwareKeyboard action's direction: true connects a
	// hardware keyboard, which hides the target's on-screen one. A pointer
	// so a missing field is told apart from an explicit false.
	On *bool `json:"on,omitempty"`
	// Package is the launch action's app: an Android package name, or an
	// iOS simulator's bundle ID.
	Package string `json:"package,omitempty"`
	// Activity is the launch action's Android activity, qualified or
	// starting with "."; empty opens the launcher activity.
	Activity string `json:"activity,omitempty"`
	// With names the extensions a launch carries, each registered with
	// "launch": true. Loupe asks each, at its /launch-spec, for the
	// environment (iOS simulator) or the JVMTI agent and reverse (Android)
	// to launch with, and launches nothing unless every answer passes. An
	// empty list, or ["none"], names none. See docs/extensions.md,
	// "Launch-time injection".
	With *[]string `json:"with,omitempty"`
	// Args are the launch action's process arguments for the app, each
	// its own argv entry. iOS only.
	Args []string `json:"args,omitempty"`
	// Env is the launch action's environment for the app, checked by the
	// rules an extension's env follows. iOS only.
	Env map[string]string `json:"env,omitempty"`
	// Relaunch makes the launch action stop a running app first, so it
	// starts a new process. Args or env imply it.
	Relaunch bool `json:"relaunch,omitempty"`
	Offline  bool `json:"offline,omitempty"`
	// URL is the openURL action's link, handed to whatever the device has
	// registered for it. Only its scheme and host are traced.
	URL string `json:"url,omitempty"`
	// Match is a tap's node, named by its id, text or desc instead of a
	// point. handleInput dumps the view hierarchy, taps the one node it
	// names at its center, and answers with that node. See InputMatchFields.
	Match *target.Match `json:"match,omitempty"`
	// Expect guards a tap given as a point: the tap is sent only when a
	// node it names holds x and y, and is refused with ErrCodeExpectMismatch
	// otherwise. Its waitMs keeps looking that long for such a node; it takes
	// no index. See checkExpect.
	Expect *target.Match `json:"expect,omitempty"`
	// Direction is a scroll's heading, toward the content it reveals: up,
	// down, left or right. See handleScroll.
	Direction string `json:"direction,omitempty"`
	// Until "edge" keeps a scroll going until the list stops moving.
	Until string `json:"until,omitempty"`
	// Find keeps a scroll going until this node is on screen.
	Find *target.Match `json:"find,omitempty"`
	// Max bounds a scroll's swipes: 1 by default, 20 with until or find.
	Max int `json:"max,omitempty"`
	// Prompt is the answer action's permission prompt, by the id /api/ui or a
	// promptBlocked 409 gave, and Choice is one of its choices. On a tap with a
	// match or an expect it is the prompt the named button is on, and the tap
	// is refused unless that prompt is up.
	Prompt string `json:"prompt,omitempty"`
	Choice string `json:"choice,omitempty"`
	// Ready makes the launch action wait until the app is ready before it
	// answers. {} waits for the signals alone.
	Ready *ReadyRequest `json:"ready,omitempty"`
}

// InputResponse is POST /api/input's 200. Matched is the node a tap with a
// match landed on, without its children, so a caller can see what it hit.
type InputResponse struct {
	OK      bool         `json:"ok"`
	Matched *target.Node `json:"matched,omitempty"`
	// Swipes, AtEdge and Region answer a scroll: the strokes it made,
	// whether the last one moved nothing because the list was already at
	// its edge, and the rectangle it dragged in and watched. A found node
	// is in Matched.
	Swipes int     `json:"swipes,omitempty"`
	AtEdge bool    `json:"atEdge,omitempty"`
	Region *[4]int `json:"region,omitempty"`
	// Relaunched and With answer a launch with extensions: whether the app
	// was running and was started again, and what each extension's part
	// did.
	Relaunched bool                       `json:"relaunched,omitempty"`
	With       []target.LaunchedExtension `json:"with,omitempty"`
	// PID is a launch's app process ID on the target, absent where the
	// target could not tell it.
	PID int `json:"pid,omitempty"`
	// Prompt is a different permission prompt that came up in place of the
	// one an answer closed.
	Prompt *PromptInfo `json:"prompt,omitempty"`
	// Ready is a launch's wait when it got there; a wait that did not is a
	// ReadyFailed with its own status.
	Ready *LaunchReady `json:"ready,omitempty"`
}

// validateInputRequest checks that body -- the raw request bytes, decoded
// separately from InputRequest -- names every field InputRequiredFields
// requires for action. It reads the raw JSON rather than the already-decoded
// InputRequest because a Go int field cannot distinguish an omitted x from
// an explicit x:0, and 0 is a legitimate coordinate, keycode or rotation
// target -- a caller that means the top-left corner or the hardware key 0
// must not be rejected the same way one that forgot the field is.
//
// action not appearing in InputRequiredFields (an unrecognised action) is
// not an error here: it is left for handleInput's own switch to report as
// "unknown action", which already names the actions it accepts.
func validateInputRequest(body []byte, action string) error {
	required, ok := InputRequiredFields[action]
	if !ok {
		return nil
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		// The body already decoded once into InputRequest above, so a second
		// decode into a map cannot fail on the same bytes; this is here only
		// so the function has no silent failure mode if that ever changes.
		return err
	}
	present := func(field string) bool {
		v, ok := raw[field]
		return ok && string(v) != "null"
	}
	if present("match") {
		alt, ok := InputMatchFields[action]
		if !ok {
			return fmt.Errorf("action %q takes no match", action)
		}
		for _, field := range required {
			if present(field) {
				return fmt.Errorf("action %q takes a match or %s, not both", action, strings.Join(required, " and "))
			}
		}
		required = alt
	}
	if present("modifiers") && action != "key" {
		return fmt.Errorf("action %q takes no modifiers", action)
	}
	if present("expect") {
		if action != "tap" {
			return fmt.Errorf("action %q takes no expect", action)
		}
		if present("match") {
			return errors.New("a tap takes a match or an expect, not both: a match already taps the node it names")
		}
	}
	if action == "tap" && present("prompt") && !present("match") && !present("expect") {
		return errors.New("a tap takes a prompt only with a match or an expect that names one of its buttons")
	}
	for _, field := range required {
		v, present := raw[field]
		if !present || string(v) == "null" {
			return fmt.Errorf("action %q requires %q", action, field)
		}
	}
	return nil
}

// handleInput injects one action.
//
// It goes through adb rather than the live scrcpy control channel on purpose.
// Stream input is in stream coordinates, which exist only while something is
// streaming and which MaxSize rescales; these are device pixels, so what
// /api/ui reported is what gets tapped, with no session required and no scale
// factor to get wrong. It costs a few hundred milliseconds per call.
// agentAwake is how long one /api/input keeps the Mac from idle-sleeping.
const agentAwake = 2 * time.Minute

func (s *Server) handleInput(w http.ResponseWriter, r *http.Request) {
	began := time.Now()
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	t, ok := s.agentTarget(w, r)
	if !ok {
		return
	}
	// An agent's requests come seconds apart with no connection held between
	// them, so each one keeps the Mac awake for a while after it.
	s.awake.Touch(agentAwake)

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: err.Error()})
		return
	}

	var req InputRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: err.Error()})
		return
	}

	if err := validateInputRequest(body, req.Action); err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: err.Error()})
		return
	}
	// A share drives the screen as a person would, and nothing past it:
	// no launch, terminate, openURL or reclaim, and so no extensions. Every
	// /api/sequence step comes through here too.
	if credOf(r).scope() != nil && !scopedInputActions[req.Action] {
		s.outsideScope(w, r, credOf(r).scope())
		return
	}

	if req.With != nil && req.Action != "launch" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "with is only for the launch action"})
		return
	}
	if req.With, err = normalizeWith(req.With); err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: err.Error()})
		return
	}
	var readyDeadline time.Duration
	if req.Ready != nil {
		if req.Action != "launch" {
			writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "ready is only for the launch action"})
			return
		}
		d, bad := req.Ready.limits("ready.expect", "ready.ms")
		if bad != nil {
			writeJSON(w, http.StatusBadRequest, bad)
			return
		}
		readyDeadline = d
	}
	// wait is set for a launch with ready on a target of this server; a
	// peer's owner does its own waiting.
	var wait *launchWait
	// A launch the target cannot do, or one naming something that is not
	// a package, is answered before arbitration: under a hold it would
	// otherwise be a 409 that no retry can turn into a launch. So are the
	// extensions it names, for the same reason.
	if req.Offline {
		if _, ok := t.(*ios.Simulator); !ok || req.Action != "launch" {
			writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "offline requires a local simulator launch"})
			return
		}
		req.Relaunch = true
	}
	var launchExts []*registeredExtension
	if req.Action == "launch" {
		if pt, isPeer := t.(*target.PeerTarget); isPeer {
			if req.With != nil && len(*req.With) > 0 {
				writeJSON(w, http.StatusNotImplemented, ErrorResponse{
					Error: "launch extensions are local to a server and cannot run on a peer target",
					Code:  ErrCodeNotSupported,
				})
				return
			}
			if req.Ready != nil && !checkPeerReady(w, r.Context(), pt) {
				return
			}
		} else {
			ln, ok := t.(target.Launcher)
			if !ok {
				writeJSON(w, http.StatusNotImplemented, ErrorResponse{
					Error: fmt.Sprintf("target %q cannot launch an app", t.ID()),
				})
				return
			}
			if err := ln.CheckLaunch(req.Package, req.Activity); err != nil {
				// A launch the target has no way to make is 501 like any
				// other call it cannot make; a bad name is the caller's 400.
				status := http.StatusBadRequest
				if errors.Is(err, target.ErrNoControl) {
					status = http.StatusNotImplemented
				}
				writeJSON(w, status, ErrorResponse{Error: err.Error()})
				return
			}
			if opts := launchOptions(req); !opts.Empty() {
				// A simulator's launch with extensions already starts a new
				// process with their env; mixing the request's args and env in
				// is not built. Relaunch is: it stops the app first.
				if req.With != nil && len(*req.With) > 0 && (len(req.Args) > 0 || len(req.Env) > 0) {
					writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "args and env do not combine with with"})
					return
				}
				ol, ok := t.(target.OptionLauncher)
				if !ok {
					writeJSON(w, http.StatusNotImplemented, ErrorResponse{
						Error: fmt.Sprintf("target %q takes no args, env or relaunch on a launch", t.ID()),
					})
					return
				}
				if err := ol.CheckLaunchOptions(opts); err != nil {
					writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: err.Error()})
					return
				}
			}
			if req.With != nil && len(*req.With) > 0 {
				exts, lerr := s.launchExtensions(t, *req.With)
				if lerr != nil {
					writeJSON(w, lerr.status, ErrorResponse{Error: lerr.Error()})
					return
				}
				launchExts = exts
			}
			if req.Ready != nil {
				if wait, ok = s.newWait(w, r.Context(), t, req.Ready, readyDeadline); !ok {
					return
				}
				wait.pkg = req.Package
			}
		}
	}
	// A terminate the same way: its app is named as a launch names one.
	if req.Action == "terminate" {
		if _, ok := t.(target.Terminator); !ok {
			writeJSON(w, http.StatusNotImplemented, ErrorResponse{
				Error: fmt.Sprintf("target %q cannot terminate an app", t.ID()),
			})
			return
		}
		if ln, ok := t.(target.Launcher); ok {
			if err := ln.CheckLaunch(req.Package, ""); err != nil {
				writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: err.Error()})
				return
			}
		}
	}
	// A longPress too, so a hold out of range or on a target with no way to
	// keep a finger down is not a 409 under a person's hold.
	if req.Action == "longPress" {
		if _, ok := t.(target.LongPresser); !ok {
			writeJSON(w, http.StatusNotImplemented, ErrorResponse{
				Error: fmt.Sprintf("target %q cannot hold a finger down", t.ID()),
			})
			return
		}
		if req.Ms < 0 || req.Ms > MaxLongPressMs {
			writeJSON(w, http.StatusBadRequest, ErrorResponse{
				Error: fmt.Sprintf("longPress ms %d out of range [0,%d]", req.Ms, MaxLongPressMs),
			})
			return
		}
		if req.Ms == 0 {
			req.Ms = defaultLongPressMs
		}
	}
	if req.Action == "answer" && !canAnswer(t) {
		writeJSON(w, http.StatusNotImplemented, ErrorResponse{
			Error: fmt.Sprintf("loupe cannot answer permission prompts on %q; it does on Android devices, emulators and iOS simulators", t.ID()),
			Code:  ErrCodeNotSupported,
		})
		return
	}
	// openURL the same way, for the same reason.
	if req.Action == "openURL" {
		uo, ok := t.(target.URLOpener)
		if !ok {
			writeJSON(w, http.StatusNotImplemented, ErrorResponse{
				Error: fmt.Sprintf("target %q cannot open a url", t.ID()),
			})
			return
		}
		if err := uo.CheckURL(req.URL); err != nil {
			writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: err.Error()})
			return
		}
	}

	// A match is looked up before arbitration, like a launch's names: a
	// node that is not on the screen is a 404 whoever holds the target,
	// and reading the tree is never refused.
	var matched *target.Node
	// foundOn is the permission prompt that was up where the node was found.
	var foundOn string
	if req.Action == "wait" && req.Match != nil && req.Match.WaitMs == 0 {
		req.Match.WaitMs = defaultWaitMs
	}
	if req.Match != nil {
		n, on, ok := s.resolveMatch(w, r, t, req, body)
		if !ok {
			return
		}
		foundOn = on
		matched = n.Leaf()
		req.X, req.Y = n.Center[0], n.Center[1]
	}
	if req.Expect != nil {
		on, ok := s.checkExpect(w, r, t, req, body)
		if !ok {
			return
		}
		foundOn = on
	}
	if req.Action == "tap" && req.Prompt != "" {
		foundOn = req.Prompt
	}
	// A match hands back the node it last saw when its request is cancelled,
	// which is neither a wait that passed nor leave to touch the device.
	if (req.Match != nil || req.Expect != nil) && r.Context().Err() != nil {
		return
	}

	// A wait touches nothing, so like the match it may have looked up it is
	// answered before arbitration and never enters the event log.
	switch req.Action {
	case "wait":
		if matched == nil {
			if req.Ms < 0 || req.Ms > target.MaxMatchWaitMs {
				writeJSON(w, http.StatusBadRequest, ErrorResponse{
					Error: fmt.Sprintf("wait ms %d out of range [0,%d]", req.Ms, target.MaxMatchWaitMs),
				})
				return
			}
			select {
			case <-r.Context().Done():
				return
			case <-time.After(time.Duration(req.Ms) * time.Millisecond):
			}
		}
		s.traceAgent(r, t.ID(), "wait", nil)
		writeJSON(w, http.StatusOK, InputResponse{OK: true, Matched: matched})
		return
	case "scroll":
		// A scroll is made of swipes, each sent back through this handler
		// and arbitrated on its own, so the scroll itself is not.
		s.handleScroll(w, r, t, req)
		return
	}

	c := s.inputCaller(r, t.ID())
	if !s.arbitrate(w, r, t.ID(), req.Action, c) {
		return
	}
	// Every return from here that is not the 200 below is an action that
	// did not reach the device.
	acted := false
	defer func() {
		if !acted {
			s.agentFailed(t.ID(), req.Action, c)
		}
	}()
	promptDone, ok := s.promptGate(w, r, t, req, c, matched, foundOn)
	if !ok {
		return
	}
	defer promptDone()

	timeout := agentTimeout
	if req.Action == "launch" || req.Action == "openURL" {
		timeout = launchTimeout
	}
	if _, isPeer := t.(*target.PeerTarget); isPeer && (req.Action == "launch" || req.Action == "terminate") {
		timeout = max(timeout, launchTimeout+15*time.Second)
		if t.Kind() == target.KindIOSDevice {
			timeout = max(timeout, 60*time.Second)
		}
	}
	if t.Kind() == target.KindIOSDevice {
		// A phone's call can run a timed-out command, a devicectl wake and a
		// retry; agentTimeout would end it with a bare context error first.
		timeout = max(timeout, ios.DeviceInputDeadline())
	}
	if lb, ok := t.(target.LaunchBudgeter); ok && req.Action == "launch" {
		timeout = max(timeout, lb.LaunchBudget())
	}
	// A peer's owner waits inside the forwarded call, so it gets the deadline
	// on top of the launch.
	if _, isPeer := t.(*target.PeerTarget); isPeer && req.Ready != nil {
		timeout += readyDeadline
	}
	// A hold spends its ms waiting, so the round trips get agentTimeout on
	// top of it.
	if req.Action == "longPress" {
		timeout += time.Duration(req.Ms) * time.Millisecond
	}
	// An Actuator method takes only a context, so a peer target reads who is
	// acting from it. base has no deadline: a launch hands its parts their
	// own.
	base := r.Context()
	if pt, ok := t.(*target.PeerTarget); ok {
		base = target.WithPeerAs(base, s.peerInputAs(pt, c))
	}
	ctx, cancel := context.WithTimeout(base, timeout)
	defer cancel()

	// A zero Ms is resolved to the swipe default here, before the call, so
	// what gets published is the duration that actually ran rather than a
	// caller-omitted zero the event log would misreport (opus review item 6).
	// android.Device.Swipe no longer substitutes one of its own.
	if (req.Action == "swipe" || req.Action == "pinch") && req.Ms <= 0 {
		req.Ms = defaultSwipeMs
	}

	var redaction *textRedaction
	// extra is added to this action's trace record.
	var extra map[string]any
	// launchOK is InputResponse.OK; only a peer launch whose owner explicitly
	// answered {"ok":false} clears it.
	launchOK := true
	// launchPID is a launch's app process ID, 0 where the target cannot tell.
	var launchPID int
	// relaunched is a launch that stopped a running process.
	var relaunched bool
	// launchedWith is each extension's part in a launch, skips included.
	var launchedWith []target.LaunchedExtension
	var answer promptAnswer
	// out and launched are a local launch and when its launcher returned, and
	// peerReady the wait a peer's owner ran.
	var out launchOutcome
	var launched time.Time
	var peerReady *LaunchReady
	switch req.Action {
	case "tap", "swipe", "text", "key", "button":
		// All five need an Actuator: tap/swipe/text/key run one of its
		// methods directly, and "button" resolves to a PressKey call once
		// its name is known to be one of the ones this target has.
		act, ok := t.(target.Actuator)
		if !ok {
			writeJSON(w, http.StatusNotImplemented, ErrorResponse{
				Error: fmt.Sprintf("target %q does not accept input", t.ID()),
			})
			return
		}
		switch req.Action {
		case "tap":
			// The trace says what the tap was looking for, not only where
			// it landed, so a match that hit the wrong node can be read back.
			if matched != nil {
				extra = map[string]any{"match": req.Match.String(), "matchedId": matched.ID, "matchedText": matched.Text, "matchedDesc": matched.Desc}
			}
			// A caller that named a node had no point to send a move with
			// first, so the cursor is sent here, on its way as the touch is.
			if matched != nil && c.viewer == 0 {
				s.publishCursor(ctx, t, InputRequest{Action: "move", X: req.X, Y: req.Y}, c)
			}
			if pt, isPeer := t.(*target.PeerTarget); isPeer {
				err = tapPeer(ctx, pt, req, foundOn)
			} else {
				err = act.Tap(ctx, req.X, req.Y)
			}
		case "swipe":
			err = act.Swipe(ctx, req.X, req.Y, req.X2, req.Y2, req.Ms)
		case "text":
			// The dump has to happen before TypeText, not after: typing can
			// move focus itself (an IME "next" action on the last field of a
			// form is the ordinary case), so reading focus afterwards could
			// name the wrong field entirely. It costs an adb call only when a
			// session exists to publish to -- the same gate publishAgentEvent
			// applies below -- so a bare /api/input still costs exactly one
			// adb call.
			if req.Text != "" && !ownerPublishes(t, c, nil) {
				if _, ok := s.mgr.Session(t.ID()); ok {
					red := redactionForFocusedField(ctx, t, req.Text)
					redaction = &red
				}
			}
			err = act.TypeText(ctx, req.Text)
		case "key":
			mods, merr := target.ParseMods(req.Modifiers)
			if merr != nil {
				writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: merr.Error()})
				return
			}
			if mods == 0 {
				err = act.PressKey(ctx, req.Keycode)
				break
			}
			mp, ok := t.(target.ModKeyPresser)
			if !ok {
				writeJSON(w, http.StatusNotImplemented, ErrorResponse{
					Error: fmt.Sprintf("target %q cannot press a key with modifiers", t.ID()),
				})
				return
			}
			err = mp.PressKeyMods(ctx, req.Keycode, mods)
		case "button":
			// A target with its own buttons names them itself: an iOS
			// simulator's home is a HID button, not keycode 3.
			if bp, isBP := t.(target.ButtonPresser); isBP {
				err = bp.PressButton(ctx, req.Button)
				if errors.Is(err, target.ErrUnknownButton) {
					writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: err.Error()})
					return
				}
				break
			}
			code, bok := android.ButtonKeycode(req.Button)
			if !bok {
				writeJSON(w, http.StatusBadRequest, ErrorResponse{
					Error: fmt.Sprintf("unknown button %q; want %s",
						req.Button, strings.Join(android.ButtonNames(), ", ")),
				})
				return
			}
			err = act.PressKey(ctx, code)
		}
	case "pinch":
		pn, ok := t.(target.Pincher)
		if !ok {
			writeJSON(w, http.StatusNotImplemented, ErrorResponse{
				Error: fmt.Sprintf("target %q cannot take two fingers", t.ID()),
			})
			return
		}
		if req.Scale <= 0 {
			writeJSON(w, http.StatusBadRequest, ErrorResponse{
				Error: fmt.Sprintf("scale %g must be above 0", req.Scale),
			})
			return
		}
		err = pn.Pinch(ctx, req.X, req.Y, req.Scale, req.Ms)
	case "longPress":
		// The target and ms were checked above, and ms resolved to the
		// default there, so the event log reports the hold that ran.
		if matched != nil {
			extra = map[string]any{"match": req.Match.String(), "matchedId": matched.ID, "matchedText": matched.Text, "matchedDesc": matched.Desc}
		}
		if matched != nil && c.viewer == 0 {
			s.publishCursor(ctx, t, InputRequest{Action: "move", X: req.X, Y: req.Y}, c)
		}
		err = t.(target.LongPresser).LongPress(ctx, req.X, req.Y, req.Ms)
	case "rotate":
		rot, ok := t.(target.Rotator)
		if !ok {
			writeJSON(w, http.StatusNotImplemented, ErrorResponse{
				Error: fmt.Sprintf("target %q cannot rotate", t.ID()),
			})
			return
		}
		to := req.To
		// An explicit out-of-range "to" is rejected here, before the Rotator
		// is ever called and before any event is published. Leaving this to
		// the target (rotateCommands is android.Device's own backstop) means a
		// non-ADB Rotator can accept -1 or 7 with a 200, and a real device
		// rejecting it comes back as a 502 with a stray event on the log
		// rather than the request simply being wrong.
		if to != nil && (*to < InputToMin || *to > InputToMax) {
			writeJSON(w, http.StatusBadRequest, ErrorResponse{
				Error: fmt.Sprintf("rotation %d out of range [%d,%d]", *to, InputToMin, InputToMax),
			})
			return
		}
		if to == nil {
			var cur int
			cur, err = rot.Rotation(ctx)
			if err == nil {
				v := (cur + 1) % 4
				to = &v
			}
		}
		if err == nil {
			err = rot.Rotate(ctx, *to)
		}
		// Publish what actually ran, not the caller-omitted nil -- the same
		// reasoning defaultSwipeMs above applies to Ms.
		req.To = to
	case "reclaim":
		// Takes an iOS simulator's buttons and keyboard back from Device Hub.
		// It restarts SpringBoard and closes every app but the one in front,
		// which it reopens. A simulator this server booted or already
		// reclaimed is taken back without asking; any other answers a button
		// or key with ErrCodeHubHeld, and this is what the client sends once
		// its user agrees.
		rc, ok := t.(target.Reclaimer)
		if !ok {
			writeJSON(w, http.StatusNotImplemented, ErrorResponse{
				Error: fmt.Sprintf("target %q has nothing to reclaim", t.ID()),
			})
			return
		}
		err = rc.Reclaim(ctx)
	case "hardwareKeyboard":
		// The viewer sends this when its user chooses to type on their own
		// phone's keyboard, and again each time it connects. An Android
		// target attaches its keyboard through the open session, so without
		// one this is a 409 (target.ErrNoSession).
		hk, ok := t.(target.HardwareKeyboarder)
		if !ok {
			writeJSON(w, http.StatusNotImplemented, ErrorResponse{
				Error: fmt.Sprintf("target %q has no hardware keyboard to connect", t.ID()),
			})
			return
		}
		err = hk.SetHardwareKeyboard(ctx, *req.On)
	case "launch":
		// A launch replaces what is on the screen, so it is held while a
		// person is using the target, the same as a tap: arbitrated() is
		// true for it, and an agent's launch during the hold is a 409
		// humanHeld before anything reaches the device. Whether it can
		// launch at all, and the names, were checked above.
		if pt, isPeer := t.(*target.PeerTarget); isPeer {
			var status int
			var rawOut []byte
			var retry string
			status, rawOut, retry, err = pt.Forward(ctx, http.MethodPost, "/api/input", nil, body)
			if err == nil && status != http.StatusOK {
				err = &target.PeerError{Status: status, Body: rawOut, RetryAfter: retry}
				// A wait that failed is still a launch that reached the device.
				var failed ReadyFailed
				if req.Ready != nil && json.Unmarshal(rawOut, &failed) == nil && failed.Launched {
					acted = true
					s.agentActed(t.ID(), req.Action, c)
				}
			}
			if err == nil {
				var ir struct {
					OK         *bool                      `json:"ok"`
					PID        int                        `json:"pid"`
					Relaunched bool                       `json:"relaunched"`
					With       []target.LaunchedExtension `json:"with"`
					Ready      *LaunchReady               `json:"ready"`
				}
				if uerr := json.Unmarshal(rawOut, &ir); uerr != nil {
					err = fmt.Errorf("%s answered /api/input with invalid launch response: %w", pt.Server(), uerr)
				} else if ir.OK == nil {
					err = fmt.Errorf("%s answered /api/input without ok", pt.Server())
				} else if ir.PID < 0 {
					err = fmt.Errorf("%s answered /api/input with invalid pid %d", pt.Server(), ir.PID)
				} else if req.Ready != nil && !*ir.OK {
					err = fmt.Errorf("%s answered /api/input with ok false, so it did not wait", pt.Server())
				} else if cerr := req.Ready.checkAnswer(ir.Ready, pt.Kind()); cerr != nil {
					err = fmt.Errorf("%s answered /api/input %w", pt.Server(), cerr)
				} else {
					peerReady = ir.Ready
					launchOK = *ir.OK
					launchPID = ir.PID
					relaunched = ir.Relaunched
					launchedWith = ir.With
				}
			}
			extra = launchTrace(req.Package, req.Activity, &target.LaunchResult{PID: launchPID}, began)
			launchOptionsTrace(extra, launchOptions(req), relaunched)
			launchWithTrace(extra, launchedWith)
			break
		}
		// Another app in front of a prepared build makes it stale.
		end := s.previews.outside(t.ID())
		var change settingsChange
		if req.Offline {
			change, err = s.claimOfflineLaunch(base, r, t.(*ios.Simulator), req.Package)
			if err != nil {
				change.unlock()
				end("launch", req.Package, false)
				writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: err.Error()})
				return
			}
			base = ios.WithOfflineLaunch(base)
		}
		out, err = s.launchApp(base, t, req, launchExts, timeout, wait.beforeLaunch)
		if req.Offline {
			if err != nil && change.rollback != nil {
				if e := change.rollback(nil); e != nil {
					s.trace.Record(map[string]any{"action": "settingsRollbackFailed", "target": t.ID(), "err": e.Error()})
				}
			}
			change.unlock()
		}
		launched = s.previews.clock()
		end("launch", req.Package, err == nil)
		if out.Result != nil {
			launchPID = out.Result.PID
		}
		relaunched, launchedWith = out.Relaunched, out.With
		extra = launchTrace(req.Package, req.Activity, out.Result, began)
		launchOptionsTrace(extra, launchOptions(req), relaunched)
		launchWithTrace(extra, launchedWith)
		var lerr *launchWithError
		if errors.As(err, &lerr) {
			if req.With != nil && len(*req.With) > 0 {
				extra["with"] = *req.With
			}
			s.traceInputWith(r, t.ID(), req.Action, c, lerr, extra)
			if code, status, ok := launchErrCode(lerr); ok && !lerr.plain {
				writeJSON(w, status, ErrorResponse{Error: lerr.Error(), Code: code})
				return
			}
			writeJSON(w, lerr.status, ErrorResponse{Error: lerr.Error()})
			return
		}
		if errors.Is(err, target.ErrBadLaunchName) || errors.Is(err, target.ErrBadLaunchOptions) {
			s.traceInputWith(r, t.ID(), req.Action, c, err, extra)
			writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: err.Error()})
			return
		}
	case "terminate":
		// Held like launch, since it takes the app off the screen. The
		// target and the name were checked above.
		err = t.(target.Terminator).Terminate(ctx, req.Package)
		extra = map[string]any{"package": req.Package}
	case "answer":
		if pt, isPeer := t.(*target.PeerTarget); isPeer {
			answer, err = forwardAnswer(ctx, pt, body)
		} else {
			answer, err = s.answerPrompt(ctx, t, req, c, nil)
		}
		extra = map[string]any{"prompt": req.Prompt, "choice": req.Choice, "tapped": answer.tapped}
	case "openURL":
		// Held like launch, since it replaces what is on the screen. The
		// URL was checked above, and every error the target returns names
		// only its scheme and host.
		var res *target.LaunchResult
		res, err = t.(target.URLOpener).OpenURL(ctx, req.URL)
		extra = openURLTrace(req.URL, res, began)
	case "move":
		// Points without touching: nothing reaches the device, so it needs
		// no Actuator and cannot fail. A viewer's own move would only draw
		// an agent cursor for a person, so it publishes nothing.
		if c.viewer == 0 {
			s.publishCursor(ctx, t, req, c)
		}
	default:
		writeJSON(w, http.StatusBadRequest, ErrorResponse{
			Error: fmt.Sprintf("unknown action %q; want %s", req.Action, strings.Join(InputActions, ", ")),
		})
		return
	}
	// A keyboard switch moves nothing on the screen, so it stays out of
	// the event log; the trace below still records it. A move went out
	// above as a MsgCursor, which is not history either. A launch has no
	// field in the event format to name its app, nor openURL its link, so
	// each is traced only.
	// A peer's owner publishes its own, which the relay brings here.
	// An answer is the tap it made, and nothing when it made none.
	event := req
	if answer.at != nil {
		event = InputRequest{Action: "tap", X: answer.at[0], Y: answer.at[1]}
	}
	if event.Action != "answer" && req.Action != "hardwareKeyboard" && req.Action != "launch" && req.Action != "terminate" && req.Action != "openURL" && req.Action != "move" &&
		!ownerPublishes(t, c, err) {
		s.publishAgentEvent(ctx, t, event, c, err, redaction)
	}
	s.traceReclaim(r, t, began)
	if answer.tapped {
		// The button was touched even when what followed is an error.
		acted = true
		s.inputs.touch(t.ID(), time.Now())
		s.agentActed(t.ID(), req.Action, c)
	}

	if err != nil {
		safeErr := sanitizeActionErr(req, err, redaction)
		s.traceInputWith(r, t.ID(), req.Action, c, safeErr, extra)
		// The owner's own refusal or silence comes before anything this
		// server would say about the error.
		if writeOwnerError(w, err) {
			return
		}
		var aerr *answerError
		if errors.As(err, &aerr) {
			writeJSON(w, aerr.status, aerr.resp)
			return
		}
		if code, status, ok := launchErrCode(err); ok {
			writeJSON(w, status, ErrorResponse{Error: safeErr.Error(), Code: code})
			return
		}
		// A Revyl device types at the last tap, so typing before one is
		// asked out of turn, like input with no session.
		if errors.Is(err, android.ErrNoSession) || errors.Is(err, revyl.ErrNeedsTap) {
			writeJSON(w, http.StatusConflict, ErrorResponse{Error: safeErr.Error()})
			return
		}
		// A key or button the target has no way to press is a missing
		// capability, the same 501 as a target with no input at all, not
		// a device failure.
		if errors.Is(err, target.ErrNoControl) || errors.Is(err, target.ErrModsUnsupported) {
			writeJSON(w, http.StatusNotImplemented, ErrorResponse{Error: safeErr.Error()})
			return
		}
		if errors.Is(err, ios.ErrHubHoldsInput) {
			writeJSON(w, http.StatusConflict, ErrorResponse{Error: safeErr.Error(), Code: ErrCodeHubHeld})
			return
		}
		if errors.Is(err, android.ErrTouchRejected) {
			writeJSON(w, http.StatusConflict, ErrorResponse{Error: safeErr.Error(), Code: ErrCodeTouchRejected})
			return
		}
		if errors.Is(err, ios.ErrRunnerStarting) {
			writeJSON(w, http.StatusServiceUnavailable, ErrorResponse{Error: safeErr.Error(), Code: ErrCodeRunnerStarting})
			return
		}
		if errors.Is(err, ios.ErrRunnerNotBuilt) || errors.Is(err, ios.ErrTouchNeedsCable) {
			writeJSON(w, http.StatusUnprocessableEntity, ErrorResponse{Error: safeErr.Error(), Code: ErrCodeRunnerUnavailable})
			return
		}
		if errors.Is(err, ios.ErrPhoneUnreachable) {
			writeJSON(w, http.StatusServiceUnavailable, ErrorResponse{Error: safeErr.Error(), Code: ErrCodePhoneUnreachable})
			return
		}
		if errors.Is(err, ios.ErrPhoneDeliveryUnknown) {
			writeJSON(w, http.StatusServiceUnavailable, ErrorResponse{Error: safeErr.Error(), Code: ErrCodePhoneDeliveryUnknown})
			return
		}
		writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: safeErr.Error()})
		return
	}
	if launchOK && !acted {
		acted = true
		switch {
		case req.Action == "tap" || req.Action == "longPress":
			s.inputs.touchTap(t.ID(), time.Now(), req.X, req.Y)
		case movesScreen(req.Action):
			s.inputs.touch(t.ID(), time.Now())
		}
		s.agentActed(t.ID(), req.Action, c)
	}
	resp := InputResponse{OK: launchOK, Matched: matched, PID: launchPID, Relaunched: relaunched, With: launchedWith, Prompt: answer.next, Ready: peerReady}
	if peerReady != nil {
		extra["ready"] = peerReady
	}
	// The wait sends the device nothing. It runs on the request's context, not
	// the launch's: it has a deadline of its own.
	if wait != nil {
		wait.c = c
		got := wait.run(r.Context(), launched, out)
		extra["ready"] = got.record()
		if got.ok == nil {
			s.traceInputWith(r, t.ID(), req.Action, c, nil, extra)
			got.writeFailed(w, resp)
			return
		}
		resp.Ready = got.ok
	}
	s.traceInputWith(r, t.ID(), req.Action, c, nil, extra)
	writeJSON(w, http.StatusOK, resp)
}

// matchPollEvery is the pause between hierarchy dumps while a match waits
// for its node. An Android dump takes ~250ms warm and can pass 2s cold, but
// a simulator's takes 60-100ms, so a longer pause would leave a pushed
// screen waiting most of a poll after its node appeared.
const matchPollEvery = 50 * time.Millisecond

// resolveMatch finds the node m names on t's screen, dumping the hierarchy
// again until m.WaitMs runs out while nothing matches, or while the only
// matches are several nodes whose content-desc holds m.Text: a later dump
// may hold the node with that text, as the screen on its way out gives way.
// Once the time is up it answers as one look would.
//
// A wait, which does not act, also looks again when its one hit
// came from a content-desc, holds the point the target was last tapped at,
// and that tap is under tappedDescHold old: the icon just tapped is still on
// the screen being left, and a label that lives in its description would
// pass the wait before the next screen has drawn. A hit in node text
// returns at once, and so does one the tap did not touch. A control whose
// label lives only in its description, tapped and still there, is answered
// when the hold ends or the deadline arrives. The whole dump counts as a
// miss, not just that node, so two such icons keep polling as they always
// have. It writes the error response itself: 404 noMatch, 409 ambiguous with
// the candidates, 409 promptBlocked when a permission prompt is what hid the
// node of a match that acts, or what /api/ui would answer for the dump. When the match acts on the node and t
// took input within settleAfter, or the node was missing from an earlier
// dump, a found node is returned only once the tree has held still for
// settleQuiet (settle.go). A wait whose node arrived late counts as input
// instead, so the step after it is held the same way.
// foundOn is the ID of the permission prompt up in the dump a node to act on
// was found in, empty for none.
func (s *Server) resolveMatch(w http.ResponseWriter, r *http.Request, t target.Target, req InputRequest, body []byte) (node *target.Node, foundOn string, ok bool) {
	m, action := *req.Match, req.Action
	acts := action != "wait"
	if m.Empty() {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "match needs an id, text or desc"})
		return nil, "", false
	}
	if m.WaitMs < 0 || m.WaitMs > target.MaxMatchWaitMs {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{
			Error: fmt.Sprintf("match waitMs %d out of range [0,%d]", m.WaitMs, target.MaxMatchWaitMs),
		})
		return nil, "", false
	}
	insp, ok := t.(target.Inspector)
	if !ok {
		writeJSON(w, http.StatusNotImplemented, ErrorResponse{
			Error: fmt.Sprintf("target %q has no view hierarchy to match in", t.ID()),
		})
		return nil, "", false
	}
	wait := time.Duration(m.WaitMs) * time.Millisecond
	ctx, cancel := context.WithTimeout(r.Context(), agentTimeout+wait)
	defer cancel()
	ctx = s.peerReadCtx(ctx, r, t)
	deadline := time.Now().Add(wait)
	gate := acts && s.inputs.recent(t.ID(), time.Now())
	polled := false
	var settleBy, changed time.Time
	var prevSig string
	miss := func(ui *target.UI, err error, found []*target.Node) (retry bool) {
		if r.Context().Err() != nil {
			return // cut short, so not a miss
		}
		s.traceAgent(r, t.ID(), "match", err)
		p := s.promptIn(ctx, t, ui)
		status, code := http.StatusNotFound, ErrCodeNoMatch
		if errors.Is(err, target.ErrAmbiguousMatch) {
			status, code = http.StatusConflict, ErrCodeAmbiguous
		} else if acts {
			if handled, retry := s.missedBehindPrompt(w, r, t, req, body, p); handled {
				return retry
			}
		}
		writeJSON(w, status, ErrorResponse{Error: err.Error(), Code: code, Candidates: leaves(found), Prompt: promptInfo(p)})
		return false
	}
	// Only a node about to be tapped needs to say which prompt it was on.
	on := func(ui *target.UI) string {
		if !acts {
			return ""
		}
		return promptID(s.promptIn(ctx, t, ui))
	}
	for {
		ui, err := insp.Inspect(ctx)
		if err != nil {
			s.traceAgent(r, t.ID(), "match", err)
			writeInspectError(w, err)
			return nil, "", false
		}
		n, found, inDesc, err := target.PickVia(ui.Root, m)
		// A node seen while settling may drop out of one dump mid-animation,
		// so it keeps its chance until settleBy even past a short waitMs.
		last := time.Now().Add(matchPollEvery).After(deadline) && (settleBy.IsZero() || time.Now().After(settleBy))
		if err == nil && !acts && inDesc && !last && s.heldUnderTap(t.ID(), n) {
			polled = true
			select {
			case <-ctx.Done():
				return n, on(ui), true
			case <-time.After(matchPollEvery):
			}
			continue
		}
		switch {
		case err == nil && !gate && polled && !acts:
			s.inputs.touch(t.ID(), time.Now())
			return n, on(ui), true
		case err == nil && (gate || polled):
			gate = true
			sig, now := treeSignature(ui), time.Now()
			switch {
			case settleBy.IsZero():
				settleBy = now.Add(settleMax)
				changed = now
			case now.After(settleBy):
				return n, on(ui), true
			case sig != prevSig:
				changed = now
			case now.Sub(changed) >= settleQuiet:
				return n, on(ui), true
			}
			prevSig = sig
			select {
			case <-ctx.Done():
				return n, on(ui), true
			case <-time.After(matchPollEvery):
			}
			continue
		case err == nil:
			return n, on(ui), true
		case errors.Is(err, target.ErrAmbiguousMatch) && (!inDesc || last):
			miss(ui, err, found)
			return nil, "", false
		}
		if last {
			if miss(ui, err, found) {
				body = nil // A single retry, with a fresh tree after the rule.
				continue
			}
			return nil, "", false
		}
		polled = true
		select {
		case <-ctx.Done():
			miss(ui, err, found)
			return nil, "", false
		case <-time.After(matchPollEvery):
		}
	}
}

// heldUnderTap reports whether n, a node a wait found by its content-desc,
// holds the point t was last tapped at, within tappedDescHold.
func (s *Server) heldUnderTap(targetID string, n *target.Node) bool {
	x, y, ok := s.inputs.lastTap(targetID, time.Now())
	return ok && n.Holds(x, y)
}

// checkExpect reports whether a tap at (x, y) on t's screen reaches a node m
// names (see target.Match.Reaches), looking again until m.WaitMs runs out
// while it does not. When t took input
// within settleAfter it first waits, up to settleMax, for the tree to hold
// still for settleQuiet, so a screen still animating away from the last
// input is not the one judged. It writes the error response itself: 400 for
// a bad expect, 409 ErrCodeExpectMismatch naming the node at the point, 409
// ErrCodePromptBlocked when a permission prompt covers the app, or
// what /api/ui would answer for the dump. foundOn is as resolveMatch has it.
// The screen can still change between this look and the tap.
func (s *Server) checkExpect(w http.ResponseWriter, r *http.Request, t target.Target, req InputRequest, body []byte) (foundOn string, ok bool) {
	m, x, y := *req.Expect, req.X, req.Y
	if m.Empty() {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "expect needs an id, text or desc"})
		return "", false
	}
	if m.Index != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "expect takes no index: any node it names may hold the point"})
		return "", false
	}
	if m.WaitMs < 0 || m.WaitMs > target.MaxMatchWaitMs {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{
			Error: fmt.Sprintf("expect waitMs %d out of range [0,%d]", m.WaitMs, target.MaxMatchWaitMs),
		})
		return "", false
	}
	insp, ok := t.(target.Inspector)
	if !ok {
		writeJSON(w, http.StatusNotImplemented, ErrorResponse{
			Error: fmt.Sprintf("target %q has no view hierarchy to check an expect in", t.ID()),
		})
		return "", false
	}
	wait := time.Duration(m.WaitMs) * time.Millisecond
	ctx, cancel := context.WithTimeout(r.Context(), agentTimeout+wait+settleMax)
	defer cancel()
	ctx = s.peerReadCtx(ctx, r, t)
	deadline := time.Now().Add(wait)
	settling := s.inputs.recent(t.ID(), time.Now())
	var settleBy, changed time.Time
	var prevSig string
	for {
		ui, err := insp.Inspect(ctx)
		if err != nil {
			s.traceAgent(r, t.ID(), "expect", err)
			writeInspectError(w, err)
			return "", false
		}
		now := time.Now()
		if settling {
			sig := treeSignature(ui)
			switch {
			case settleBy.IsZero():
				settleBy, changed = now.Add(settleMax), now
				deadline = deadline.Add(settleMax)
			case sig != prevSig:
				changed = now
			}
			prevSig = sig
			if now.Sub(changed) >= settleQuiet || now.After(settleBy) {
				settling = false
			}
		}
		if !settling {
			ok, at := m.Reaches(ui.Root, x, y)
			if ok {
				s.traceAgent(r, t.ID(), "expect", nil)
				return promptID(s.promptIn(ctx, t, ui)), true
			}
			if !now.Add(matchPollEvery).Before(deadline) {
				err := fmt.Errorf("a tap at %d,%d reaches no node matching %s", x, y, m)
				s.traceAgent(r, t.ID(), "expect", err)
				if handled, retry := s.missedBehindPrompt(w, r, t, req, body, s.promptIn(ctx, t, ui)); handled {
					if retry {
						body = nil
						continue
					}
					return "", false
				}
				resp := ErrorResponse{Error: err.Error(), Code: ErrCodeExpectMismatch}
				switch {
				case at == nil:
				case at == ui.Root:
					// Root holds every point, so naming it would read as a match.
					resp.At = at.Leaf()
					resp.Error += "; only the screen's root is there"
				default:
					resp.At = at.Leaf()
					resp.Error += fmt.Sprintf("; %s is there", describeNode(at))
				}
				writeJSON(w, http.StatusConflict, resp)
				return "", false
			}
		}
		select {
		case <-ctx.Done():
			s.traceAgent(r, t.ID(), "expect", ctx.Err())
			writeJSON(w, http.StatusGatewayTimeout, ErrorResponse{Error: "expect: " + ctx.Err().Error()})
			return "", false
		case <-time.After(matchPollEvery):
		}
	}
}

// describeNode names n for an error message by the first of its id, text
// and desc that is more than whitespace, or by its class when it has none.
func describeNode(n *target.Node) string {
	switch {
	case strings.TrimSpace(n.ID) != "":
		return fmt.Sprintf("id %q", n.ID)
	case strings.TrimSpace(n.Text) != "":
		return fmt.Sprintf("text %q", n.Text)
	case strings.TrimSpace(n.Desc) != "":
		return fmt.Sprintf("desc %q", n.Desc)
	case n.Class != "":
		return fmt.Sprintf("a %s with no id, text or desc", n.Class)
	default:
		return "a node with no id, text or desc"
	}
}

// leaves strips each node's children, for a list of candidates.
func leaves(ns []*target.Node) []*target.Node {
	out := make([]*target.Node, len(ns))
	for i, n := range ns {
		out[i] = n.Leaf()
	}
	return out
}

// errInputFailed replaces a text action's own error everywhere it could
// otherwise reach a log or a response: the trace, and (below) the event
// published to viewers. ADB.ExecOut already folds its command's args into the
// errors it returns, so a shell failure on `input text <secret>` could echo
// the secret straight back through any of those paths.
var errInputFailed = errors.New("input failed")

// sanitizeActionErr replaces a text action's error with a fixed one whenever
// the field it was typed into is not affirmatively known to be a
// non-password one -- the same fail-closed rule redactionForFocusedField
// applies to the event itself. redaction is nil when no session exists to
// publish to, in which case nothing dumped the hierarchy and the field's
// kind is simply unknown, so this also redacts.
//
// A physical iPhone's two 503 errors are the exception. Their messages are
// built in ios.Device.do from CoreDevice's reply, devicectl's wake
// result and fixed words, and leave out the command line (which for a typed
// character names the key), so they cannot carry the text. Redacting them
// would drop what a caller needs to tell a retry-safe failure from one that
// may have landed.
//
// A target.NoSessionError and revyl.ErrNeedsTap say what to do
// first, in fixed words. Only those words are returned, without whatever
// wrapped them, so they cannot carry the text either.
func sanitizeActionErr(req InputRequest, err error, redaction *textRedaction) error {
	if err == nil || req.Action != "text" {
		return err
	}
	if errors.Is(err, ios.ErrPhoneUnreachable) || errors.Is(err, ios.ErrPhoneDeliveryUnknown) {
		return err
	}
	if ns, ok := errors.AsType[android.NoSessionError](err); ok {
		return ns
	}
	if errors.Is(err, revyl.ErrNeedsTap) {
		return revyl.ErrNeedsTap
	}
	if redaction != nil && !redaction.redacted {
		return err
	}
	return errInputFailed
}

// eventTextRunes bounds how much of a text action's payload the event log
// keeps. The log is for seeing what happened, not archiving it -- the trace
// already records the action -- so a long string is cut, not kept whole.
const eventTextRunes = 64

// passwordDumpTimeout bounds the view-hierarchy dump made to decide whether a
// text action targets a password field. It is a fraction of agentTimeout, not
// agentTimeout itself, so a slow dump still leaves the TypeText call that
// follows it room to run inside the same request; a dump that does not
// finish within it is treated as inconclusive and redacts (see
// redactionForFocusedField). A var, not a const, so a test can shrink it
// rather than wait out the real value.
var passwordDumpTimeout = 5 * time.Second

// passwordMarker replaces a redacted text event's Text. It is fixed and
// carries no information about length -- that is what TextLen is for -- so
// two redacted events are indistinguishable from each other on the wire.
const passwordMarker = session.TextMarker

// textRedaction is what handleInput decides, before typing, about whether a
// text action's event should carry the characters or withhold them.
// publishAgentEvent applies it when building the event.
type textRedaction struct {
	// redacted is true unless a dump positively identified the focused node
	// as not a password field. Every failure mode -- no Inspector, a dump
	// error, a dump timeout, no focused node -- leaves it true: a benign
	// string losing its detail on the log is fine, a password in the trace
	// is not.
	redacted bool
	// textLen is the rune count of the text actually typed, published
	// alongside a redacted event so a viewer can see how much was entered
	// without seeing what it was.
	textLen int
}

// redactionForFocusedField decides whether text is going into a password
// field, by dumping the view hierarchy and checking every node currently
// focused (a dump can carry more than one -- see target.FocusedAll). It must
// be called before the text is typed -- typing can move focus itself, e.g. an
// IME "next" action -- and it fails closed: anything short of a dump that
// positively names every focused node as non-password redacts.
func redactionForFocusedField(ctx context.Context, t target.Target, text string) textRedaction {
	red := textRedaction{redacted: true, textLen: len([]rune(text))}

	insp, ok := t.(target.Inspector)
	if !ok {
		return red
	}

	dctx, cancel := context.WithTimeout(ctx, passwordDumpTimeout)
	defer cancel()

	ui, err := insp.Inspect(dctx)
	if err != nil {
		return red
	}

	nodes := target.FocusedAll(ui)
	if len(nodes) == 0 {
		return red
	}
	// Any focused node naming itself a password field redacts, not just the
	// first or the deepest: a WebView or Compose host can mark itself focused
	// alongside the leaf actually receiving keystrokes, and a dialog's window
	// can leave a focused node behind it in another window. Checking only one
	// of them lets the wrong one answer for the field the user is typing
	// into.
	for _, n := range nodes {
		if n.Password {
			red.redacted = true
			return red
		}
	}
	red.redacted = false
	return red
}

// ownerPublishes reports whether an agent's call on a peer target leaves its
// event to the owner. The owner publishes one for every call it acts on, and
// the relay brings it to this server's session (Session.watchRelayed), so
// publishing here too would log the tap twice. A hub viewer's own call stays
// here: the owner's copy carries the relay's viewer id, which the relay
// drops. So does a call that never reached the owner, which published
// nothing. err is the action's result, nil before it has run.
func ownerPublishes(t target.Target, c inputCaller, err error) bool {
	if _, ok := t.(*target.PeerTarget); !ok || c.viewer != 0 {
		return false
	}
	return !errors.Is(err, target.ErrPeerDown)
}

// publishAgentEvent turns one /api/input call into an Event and publishes it
// to the target's session, if one exists.
//
// It never opens or creates a session: unlike a viewer, /api/input works with
// no session running (CLAUDE.md's Agent API), and a call that exists only to
// have somewhere to publish would defeat that -- Manager.Session looks up
// without acquiring for exactly this reason.
//
// actionErr is the action's own result. A failed action still publishes --
// otherwise the event log shows a device that never moved rather than a tap
// that was attempted and rejected -- with Err set to say so.
func (s *Server) publishAgentEvent(ctx context.Context, t target.Target, req InputRequest, c inputCaller, actionErr error, redaction *textRedaction) {
	sess, ok := s.mgr.Session(t.ID())
	if !ok {
		return
	}

	// An empty text action has nothing to log -- TypeText itself no-ops on
	// empty input (input.go), so an event with no text and no error would be
	// pure noise on the log.
	if req.Action == "text" && req.Text == "" {
		return
	}

	e := session.Event{Source: "agent", Kind: req.Action}
	// A viewer's own /api/input -- an iOS button, a rotation -- is the
	// human's, so it is published as theirs: touches.js then skips it on
	// the viewer that sent it and draws it as a viewer's everywhere else.
	if c.viewer != 0 {
		e.Source, e.Viewer = "viewer", c.viewer
	} else if c.phone != "" {
		e.Source = "viewer"
	} else {
		e.Agent = c.agent
	}
	if actionErr != nil {
		e.Err = sanitizeActionErr(req, actionErr, redaction).Error()
	}

	// The screen size is read only for tap and swipe. text and key carry no
	// coordinate, so asking a target for one -- android.Device.ScreenSize costs an
	// adb connection -- would be spent for nothing (opus review item 4). A
	// swipe reads it once and reuses it for both ends, so its two ends agree
	// and the target is asked at most once per action.
	switch req.Action {
	case "tap":
		w, h := agentScreenSize(ctx, t)
		pt, outside := fractionalPoint(w, h, req.X, req.Y)
		e.From = pt
		// The action's own error takes priority: publishing "outside the
		// screen" over an adb failure would bury what actually went wrong.
		// A swipe landing past an edge is ordinary (it is clamped with no
		// Err below); a tap starting there usually means the caller is
		// working from a stale screen size.
		if outside && actionErr == nil {
			e.Err = fmt.Sprintf("outside the screen (%dx%d)", w, h)
		}
	case "swipe":
		w, h := agentScreenSize(ctx, t)
		e.From, _ = fractionalPoint(w, h, req.X, req.Y)
		e.To, _ = fractionalPoint(w, h, req.X2, req.Y2)
		e.Ms = req.Ms
	case "pinch":
		w, h := agentScreenSize(ctx, t)
		e.From, _ = fractionalPoint(w, h, req.X, req.Y)
		e.Scale = req.Scale
		e.Ms = req.Ms
	case "longPress":
		w, h := agentScreenSize(ctx, t)
		e.From, _ = fractionalPoint(w, h, req.X, req.Y)
		e.Ms = req.Ms
	case "text":
		// redaction is decided in handleInput, before the characters were
		// typed, because typing can move focus. Its absence here (should not
		// happen once a session exists to publish to) redacts the same way
		// every other inconclusive case does -- see redactionForFocusedField.
		if redaction == nil || redaction.redacted {
			e.Text = passwordMarker
			e.Redacted = true
			if redaction != nil {
				e.TextLen = redaction.textLen
			} else {
				e.TextLen = len([]rune(req.Text))
			}
		} else {
			e.Text = truncateRunes(req.Text, eventTextRunes)
		}
	case "key":
		// A keycode that names a device button (target.ButtonForKeycode)
		// publishes as kind:"button" with the name, matching what the
		// "button" action itself publishes and what ViewerKey publishes for
		// the same keycode arriving from a viewer. An unnamed keycode stays
		// kind:"key" with the raw code -- see the known gap in Task 5: this
		// path is not covered by the text-action password redaction, so a
		// PIN typed one digit at a time as key actions is not redacted.
		if name, ok := android.ButtonForKeycode(req.Keycode); ok {
			e.Kind = "button"
			e.Button = name
		} else {
			e.Keycode = req.Keycode
			if m, err := target.ParseMods(req.Modifiers); err == nil {
				e.Modifiers = m.Names()
			}
		}
	case "button":
		e.Button = req.Button
	case "rotate":
		e.Rotation = req.To
	}

	sess.PublishEvent(e)
}

// publishCursor sends an agent's move to the target's viewers, as a
// fraction of the screen like every agent event. With no session there is
// no one to show it to, and with no screen size there is nowhere to put it.
func (s *Server) publishCursor(ctx context.Context, t target.Target, req InputRequest, c inputCaller) {
	sess, ok := s.mgr.Session(t.ID())
	if !ok {
		return
	}
	w, h := agentScreenSize(ctx, t)
	pt, _ := fractionalPoint(w, h, req.X, req.Y)
	if pt == nil {
		return
	}
	sess.PublishCursor(session.Event{Source: "agent", Agent: c.agent, Kind: "move", From: pt})
}

// agentScreenSize reports the target's current on-screen size in device
// pixels, or 0, 0 if it cannot: the target does not implement ScreenSizer,
// or the read failed, or it reported a non-positive size. All three are
// "unknown" and treated identically -- fractionalPoint's job is to turn that
// into "no coordinate on the event" rather than a guessed or divide-by-zero
// one.
func agentScreenSize(ctx context.Context, t target.Target) (int, int) {
	sizer, ok := t.(target.ScreenSizer)
	if !ok {
		return 0, 0
	}
	w, h, err := sizer.ScreenSize(ctx)
	if err != nil || w <= 0 || h <= 0 {
		return 0, 0
	}
	return w, h
}

// fractionalPoint is session.NormPoint clamped to [0,1], the range
// Event.From/To carry for an agent action. outside is NormPoint's, reported
// before clamping: a swipe's far end landing past an edge is ordinary, but a
// tap starting there usually means the caller is working from a stale screen
// size, so the caller decides whether it is worth an Err.
func fractionalPoint(w, h, x, y int) (pt *session.Point, outside bool) {
	pt, outside = session.NormPoint(x, y, w, h)
	if pt != nil {
		pt.X, pt.Y = clamp01(pt.X), clamp01(pt.Y)
	}
	return pt, outside
}

// clamp01 restricts f to [0, 1].
func clamp01(f float64) float64 {
	switch {
	case f < 0:
		return 0
	case f > 1:
		return 1
	default:
		return f
	}
}

// truncateRunes cuts s to at most n runes, not bytes, so a multi-byte
// character at the boundary is never split into invalid UTF-8.
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// agentTarget resolves the ?target= parameter, writing the error response
// itself so both handlers report a missing target identically.
func (s *Server) agentTarget(w http.ResponseWriter, r *http.Request) (target.Target, bool) {
	id := r.URL.Query().Get("target")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{
			Error: "missing ?target=; GET /api/targets lists them",
		})
		return nil, false
	}
	t, ok := s.mgr.TargetContext(r.Context(), id)
	if !ok {
		writeJSON(w, http.StatusNotFound, ErrorResponse{
			Error: fmt.Sprintf("no target %q", id),
		})
		return nil, false
	}
	// Loop prevention for peer targets: refuse any already-forwarded hop
	// (508) and any owner ID containing '/' (400) before any handler dials
	// an upstream peer.
	if pt, peer := t.(*target.PeerTarget); peer {
		if r.Header.Get(HeaderPeerHop) != "" {
			writeJSON(w, http.StatusLoopDetected, ErrorResponse{
				Error: "peer forwarding loop detected",
			})
			return nil, false
		}
		if strings.Contains(pt.OwnerID(), "/") {
			writeJSON(w, http.StatusBadRequest, ErrorResponse{
				Error: fmt.Sprintf("invalid peer target id %q", pt.ID()),
			})
			return nil, false
		}
	}
	// Any call from a claim's holder renews it, reads included. A peer
	// target's claim is the owner's, and the call forwarded to it carries the
	// same headers, so it renews there.
	agent, session := agentName(r.Header.Get(HeaderAgent)), agentName(r.Header.Get(HeaderSession))
	if _, peer := t.(*target.PeerTarget); !peer {
		s.claims.seen(t.ID(), agent, session)
	}
	// So the person can send a flag to a session that drives over HTTP
	// and never waits on flags.
	s.flags.saw(agent, session, t.ID())
	return t, true
}

// traceAgent records every agent action in the same trace as the video
// counters. A device that a human and a process are both driving will produce
// behaviour neither of them can explain alone, and this is what puts the taps
// on the same timeline as the frames.
// traceReclaim records a Device Hub reclaim that happened inside this
// request. A button or key on a claimed simulator takes input back on its
// own, and that press then takes around ten seconds and restarts
// SpringBoard; without this the trace shows only a slow press.
func (s *Server) traceReclaim(r *http.Request, t target.Target, since time.Time) {
	rc, ok := t.(target.Reclaimer)
	if !ok {
		return
	}
	last, ok := rc.LastReclaim()
	if !ok || last.At.Before(since) {
		return
	}
	s.trace.Record(map[string]any{
		"kind": "agent", "target": t.ID(), "action": "reclaimed",
		"tookMs": last.Took.Milliseconds(), "reopened": last.Reopened,
	})
}

func (s *Server) traceAgent(r *http.Request, targetID, action string, err error) {
	s.traceInput(r, targetID, action, inputCaller{}, err)
}

// traceInput is traceAgent for /api/input, which also names who sent it: a
// person pressing Home through the viewer and an agent doing the same are
// otherwise one record.
func (s *Server) traceInput(r *http.Request, targetID, action string, c inputCaller, err error) {
	s.traceInputWith(r, targetID, action, c, err, nil)
}

// traceInputWith is traceInput with fields of the action's own added.
func (s *Server) traceInputWith(r *http.Request, targetID, action string, c inputCaller, err error, extra map[string]any) {
	rec := map[string]any{
		"kind": "agent", "target": targetID, "action": action,
		"ua": r.UserAgent(),
	}
	for k, v := range extra {
		rec[k] = v
	}
	if c != (inputCaller{}) {
		c.annotate(rec)
	}
	if err != nil {
		rec["err"] = err.Error()
	}
	s.trace.Record(rec)
}

// maxInstallBytes bounds an APK upload. A debug build of a large app runs to
// a few hundred megabytes; anything past this is more likely a wrong file
// than an app. A var so a test can shrink it.
var maxInstallBytes int64 = 1 << 30

// installTimeout covers streaming the APK to the device and the package
// manager's dexopt, which on a large app is most of a minute.
const installTimeout = 5 * time.Minute

// zipMagic starts every APK, which is a zip. Checked before anything is
// staged, so a JSON body or an HTML error page sent by mistake is a 400
// rather than a minute of adb telling the same thing less clearly.
var zipMagic = []byte("PK\x03\x04")

// ErrCodeNoBundletool is /api/install's 501 for an .aab on a Mac without
// bundletool; ErrCodeNoJava, for bundletool as a jar with no Java to run it;
// ErrCodeNoDebugKeystore, for a Mac with no debug keystore to sign the APKs
// bundletool builds. The error says what to install or create each time.
const (
	ErrCodeNoBundletool    = "noBundletool"
	ErrCodeNoJava          = "noJava"
	ErrCodeNoDebugKeystore = "noDebugKeystore"
)

// InstallResponse is what POST /api/install answers, on success (200) and
// when the package manager refused the APK (422). Output is adb's own text
// either way. Code is the INSTALL_FAILED_* reason, which is what a caller
// branches on; it is empty on success.
type InstallResponse struct {
	Target string `json:"target"`
	OK     bool   `json:"ok"`
	Output string `json:"output"`
	Code   string `json:"code,omitempty"`
	Reason string `json:"reason,omitempty"`
	Bytes  int64  `json:"bytes"`
	TookMs int64  `json:"tookMs"`
	// Package is the installed app's package name, read from the APK with
	// aapt2, or ?package= when aapt2 could not read it. Empty when neither
	// gave one; PackageError then says why.
	Package      string `json:"package,omitempty"`
	PackageError string `json:"packageError,omitempty"`
	// Splits names the APKs bundletool built for the device when the upload
	// was an App Bundle (.aab), base first. Absent for an APK upload.
	Splits []string `json:"splits,omitempty"`
	// Hint says what to do next when the refusal has a known way past it,
	// which Output and Reason, being adb's own text, do not.
	Hint string `json:"hint,omitempty"`
	// Launch is present when ?launch=1 asked to open the app. It is a
	// separate verdict: the install above stands whatever it says.
	Launch *LaunchResponse `json:"launch,omitempty"`
	// Ready is present when ?ready=1 waited for that launch and the app got
	// there. A wait that did not is a ReadyFailed with its own status.
	Ready *LaunchReady `json:"ready,omitempty"`
	// Spans says where the request's time went.
	Spans *InstallSpans `json:"spans,omitempty"`
}

// InstallSpans splits an install request into consecutive spans in
// milliseconds, counted from the handler's start. What the request takes
// after the last one, writing the response and removing the staged upload, is
// in the trace's request record.
type InstallSpans struct {
	// StageMs is reading the body and writing it to disk.
	StageMs int64 `json:"stage"`
	// UnpackMs is unpacking an iOS archive, or building APKs from an .aab. It
	// is 0 for an APK, and for a refused iOS install, whose InstallMs holds it.
	UnpackMs int64 `json:"unpack"`
	// InstallMs is the package manager, simctl or devicectl.
	InstallMs int64 `json:"install"`
	// GapMs is from the install to the launch, or to the response when there
	// is no launch.
	GapMs    int64 `json:"gap"`
	LaunchMs int64 `json:"launch"`
}

// slowInstallSpan is how long a span takes before the log names it.
const slowInstallSpan = 2 * time.Second

// installClock holds an install's boundaries between spans.
type installClock struct {
	began, staged, unpacked, installed time.Time
}

// Keep the original install response for callers that requested neither
// readiness nor timings. Slow phases are still logged.
func (c installClock) responseSpans(r *http.Request, wait *launchWait, id string, launching, done time.Time) *InstallSpans {
	spans := c.spans(id, launching, done)
	if wait == nil && r.URL.Query().Get("timings") != "1" {
		return nil
	}
	return spans
}

// spans closes the clock and logs any slow span. launching and done are the
// same instant when nothing was launched. Each span is a difference of
// offsets from began, so rounding does not lose time between them.
func (c installClock) spans(target string, launching, done time.Time) *InstallSpans {
	at := func(t time.Time) int64 { return t.Sub(c.began).Milliseconds() }
	sp := &InstallSpans{
		StageMs:   at(c.staged),
		UnpackMs:  at(c.unpacked) - at(c.staged),
		InstallMs: at(c.installed) - at(c.unpacked),
		GapMs:     at(launching) - at(c.installed),
		LaunchMs:  at(done) - at(launching),
	}
	for _, s := range []struct {
		name string
		ms   int64
	}{{"stage", sp.StageMs}, {"unpack", sp.UnpackMs}, {"install", sp.InstallMs}, {"gap", sp.GapMs}, {"launch", sp.LaunchMs}} {
		if s.ms > slowInstallSpan.Milliseconds() {
			log.Printf("install %s: %s took %d ms", target, s.name, s.ms)
		}
	}
	return sp
}

// LaunchResponse is the outcome of ?launch=1 on /api/install. Code is
// notInstalled, noLaunchActivity or humanHeld when it is one of those.
type LaunchResponse struct {
	OK           bool   `json:"ok"`
	Activity     string `json:"activity,omitempty"`
	PID          int    `json:"pid,omitempty"`
	Error        string `json:"error,omitempty"`
	Code         string `json:"code,omitempty"`
	RetryAfterMs int64  `json:"retryAfterMs,omitempty"`
	TookMs       int64  `json:"tookMs"`
	// With is the launch extensions this launch carried or skipped, as
	// for POST /api/input's launch with no with.
	With []target.LaunchedExtension `json:"with,omitempty"`
}

// handleInstall installs the request body as an APK, or a multipart body as
// a base and its splits, replacing any version already installed. ?allowTest=1 accepts a test-only APK, which is what
// Android Studio's Run builds. It is the step between building an app and driving it
// that otherwise needs its own adb invocation on the Mac.
//
// ?launch=1 then opens the installed app's launcher activity, so a PR build
// is installed and in front in one request. The status is the install's: a
// launch that fails, or that a person at a viewer holds off, is reported in
// the response's launch object with a 200, because the APK is on the device
// either way and a 409 or 502 would read as the install failing.
func (s *Server) handleInstall(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodDelete {
		s.handleUninstall(w, r)
		return
	}
	began := time.Now()
	t, ok := s.agentTarget(w, r)
	if !ok {
		return
	}
	if pt, isPeer := t.(*target.PeerTarget); isPeer {
		s.peerInstall(w, r, pt, began)
		return
	}
	inst, ok := t.(target.Installer)
	appInst, isIOS := t.(target.AppInstaller)
	if !ok && !isIOS {
		writeJSON(w, http.StatusNotImplemented, ErrorResponse{
			Error: fmt.Sprintf("target %q cannot install an app", t.ID()),
		})
		return
	}
	// -d is an adb flag; simctl and devicectl have no equivalent, so an iOS
	// target is told so before a byte of the archive is staged.
	downgrade := r.URL.Query().Get("downgrade") == "1"
	if downgrade && isIOS {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{
			Error: fmt.Sprintf("target %q cannot take downgrade=1: it is Android only (adb install -d). Drop it", t.ID()),
			Code:  ErrCodeUnsupported,
		})
		return
	}
	// A target that cannot say when an app is ready refuses ?ready= here,
	// before anything is staged or installed.
	wait, ok := s.installWait(w, r, t)
	if !ok {
		return
	}
	// A declared length past the limit is refused before a byte is staged.
	// A chunked body has none, and MaxBytesReader catches it mid-copy.
	if r.ContentLength > maxInstallBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, ErrorResponse{
			Error: fmt.Sprintf("APK is over %d bytes", maxInstallBytes),
		})
		return
	}
	s.awake.Touch(agentAwake)

	body := &countingReader{r: http.MaxBytesReader(w, r.Body, maxInstallBytes)}
	dir, err := os.MkdirTemp("", "loupe-install-")
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: err.Error()})
		return
	}
	defer os.RemoveAll(dir)
	var apks []string
	if isIOS {
		apks, err = stageIPA(r, body, dir)
	} else {
		apks, err = stageAPKs(r, body, dir)
	}
	var tooBig *http.MaxBytesError
	switch {
	case errors.As(err, &tooBig):
		s.trace.Record(map[string]any{
			"kind": "agent", "target": t.ID(), "action": "install", "ua": r.UserAgent(),
			"bytes": body.n, "tookMs": time.Since(began).Milliseconds(), "outcome": "tooLarge",
		})
		writeJSON(w, http.StatusRequestEntityTooLarge, ErrorResponse{
			Error: fmt.Sprintf("upload is over %d bytes", maxInstallBytes),
		})
		return
	case err != nil:
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: err.Error()})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), installTimeout)
	defer cancel()

	if isIOS {
		s.installIOS(w, r, t, appInst, ctx, apks[0], body.n, began, wait)
		return
	}
	// An .aab is a zip like an APK, so staging let it through, and adb would
	// take it for an APK and fail on its manifest. bundletool builds the APKs
	// this device takes from it, and those install like any base and splits.
	clock := installClock{began: began, staged: time.Now()}
	var splits []string
	if slices.ContainsFunc(apks, android.IsBundle) {
		if apks, ok = s.bundleAPKs(w, r, t, ctx, apks, dir, body.n, began); !ok {
			return
		}
		for _, p := range apks {
			splits = append(splits, filepath.Base(p))
		}
	}
	clock.unpacked = time.Now()
	opts := target.InstallOptions{AllowTest: r.URL.Query().Get("allowTest") == "1", Downgrade: downgrade}
	// An install outside the preview leaves its prepared build stale.
	end := s.previews.outside(t.ID())
	res, err := inst.Install(ctx, apks, opts)
	clock.installed = time.Now()
	end("install", "", err == nil)
	resp := InstallResponse{Target: t.ID(), Bytes: body.n, TookMs: clock.installed.Sub(began).Milliseconds(), Splits: splits}
	rec := map[string]any{
		"kind": "agent", "target": t.ID(), "action": "install",
		"ua": r.UserAgent(), "bytes": body.n, "apks": len(apks), "tookMs": resp.TookMs,
	}
	if splits != nil {
		rec["bundle"] = true
	}
	if opts.AllowTest {
		rec["allowTest"] = true
	}
	if opts.Downgrade {
		rec["downgrade"] = true
	}
	switch refused, isRefused := target.IsInstallRefused(err); {
	case err == nil:
		rec["outcome"] = "ok"
		resp.OK, resp.Output = true, res.Output
		resp.Package, resp.PackageError = s.installedPackage(ctx, r, apks)
		if resp.Package != "" {
			rec["package"] = resp.Package
		}
		s.trace.Record(rec)
		s.writeInstalled(w, r, t, resp, resp.PackageError, wait, clock)
	case isRefused:
		rec["outcome"], rec["code"] = "refused", refused.Code
		s.trace.Record(rec)
		resp.Output, resp.Code, resp.Reason = refused.Output, refused.Code, refused.Reason
		resp.Hint = installHint(refused.Code, opts.Downgrade, splits != nil)
		now := time.Now()
		resp.Spans = clock.responseSpans(r, wait, t.ID(), now, now)
		writeJSON(w, http.StatusUnprocessableEntity, resp)
	default:
		rec["outcome"], rec["err"] = "error", err.Error()
		s.trace.Record(rec)
		writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: err.Error()})
	}
}

// bundleAPKs turns a staged App Bundle into the APKs bundletool builds for
// t. When it cannot, it writes the response itself and returns false: a 400
// for a bundle sent with other files, a 501 for a target or a Mac that cannot
// build APKs from one, a 422 for a bundle bundletool refuses, and a 502 for
// the device or adb failing on the way.
func (s *Server) bundleAPKs(w http.ResponseWriter, r *http.Request, t target.Target, ctx context.Context,
	staged []string, dir string, n int64, began time.Time) ([]string, bool) {
	rec := map[string]any{
		"kind": "agent", "target": t.ID(), "action": "install",
		"ua": r.UserAgent(), "bytes": n, "bundle": true,
	}
	fail := func(status int, outcome string, v any) ([]string, bool) {
		rec["outcome"], rec["tookMs"] = outcome, time.Since(began).Milliseconds()
		s.trace.Record(rec)
		writeJSON(w, status, v)
		return nil, false
	}
	if len(staged) != 1 {
		return fail(http.StatusBadRequest, "bundleWithParts", ErrorResponse{
			Error: fmt.Sprintf("an .aab is a whole app and is installed alone, but this upload has %d files: send the .aab by itself, or the APKs without it", len(staged)),
		})
	}
	bi, ok := t.(target.BundleInstaller)
	if !ok {
		return fail(http.StatusNotImplemented, "bundleUnsupported", ErrorResponse{
			Error: fmt.Sprintf("target %q cannot install an .aab: send the APKs built from it", t.ID()),
			Code:  ErrCodeUnsupported,
		})
	}
	find := s.bundletool
	if find == nil {
		find = func() ([]string, error) { return nil, android.ErrNoBundletool }
	}
	bundletool, err := find()
	if err != nil {
		code := ErrCodeNoBundletool
		if errors.Is(err, android.ErrNoJava) {
			code = ErrCodeNoJava
		}
		return fail(http.StatusNotImplemented, code, ErrorResponse{Error: err.Error(), Code: code})
	}
	// bundletool reads a bundle under any name; .aab is for whoever reads
	// its errors.
	aab := strings.TrimSuffix(staged[0], ".apk") + ".aab"
	if err := os.Rename(staged[0], aab); err != nil {
		return fail(http.StatusInternalServerError, "error", ErrorResponse{Error: err.Error()})
	}
	apks, err := bi.BundleAPKs(ctx, bundletool, aab, dir)
	if refused, isRefused := target.IsInstallRefused(err); isRefused {
		rec["code"] = refused.Code
		return fail(http.StatusUnprocessableEntity, "refused", InstallResponse{
			Target: t.ID(), Bytes: n, TookMs: time.Since(began).Milliseconds(),
			Output: refused.Output, Code: refused.Code, Reason: refused.Reason,
		})
	}
	if errors.Is(err, android.ErrNoDebugKeystore) {
		return fail(http.StatusNotImplemented, ErrCodeNoDebugKeystore, ErrorResponse{Error: err.Error(), Code: ErrCodeNoDebugKeystore})
	}
	if err != nil {
		rec["err"] = err.Error()
		return fail(http.StatusBadGateway, "error", ErrorResponse{Error: err.Error()})
	}
	return apks, true
}

// installHint names the way past a refusal that has one. A lower versionCode
// is the case that sent callers to raw adb: -d fixes it for a debuggable app
// and nothing but an uninstall fixes it for any other. APKs bundletool built
// from a bundle are signed with the debug keystore; BundleAPKs stops before
// the device when there is none, so this hint is for a bundletool whose
// warning it did not recognise.
func installHint(code string, downgrade, bundle bool) string {
	if bundle && code == "INSTALL_PARSE_FAILED_NO_CERTIFICATES" {
		return "bundletool signs the APKs it builds from an .aab with ~/.android/debug.keystore and leaves them unsigned when that file is missing. If it is, build any app once with a Gradle debug build to create it, then install again"
	}
	if code != "INSTALL_FAILED_VERSION_DOWNGRADE" {
		return ""
	}
	if downgrade {
		return "downgrade=1 was sent and the package manager still refused, so the installed app is not debuggable. Uninstall it first with DELETE /api/install?target=<id>&package=<name> (app data is lost), then install again"
	}
	return "the APK's versionCode is lower than the installed one. Retry with downgrade=1 if the installed app is debuggable, or uninstall it first with DELETE /api/install?target=<id>&package=<name> (app data is lost)"
}

// UninstallResponse is what DELETE /api/install answers.
type UninstallResponse struct {
	Target  string `json:"target"`
	OK      bool   `json:"ok"`
	Package string `json:"package"`
	Output  string `json:"output,omitempty"`
	// Code is the package manager's DELETE_FAILED_* reason on a 422.
	Code   string `json:"code,omitempty"`
	Reason string `json:"reason,omitempty"`
	TookMs int64  `json:"tookMs"`
}

// handleUninstall is DELETE /api/install?target=&package=: remove an Android
// app and its data. It is the way past a downgrade a release build refuses.
// Unlike an install it destroys state, so it is claimed and held like a tap:
// another agent's claim, a hands-off mark and a person using the device each
// refuse it with a 409 before anything reaches the device.
func (s *Server) handleUninstall(w http.ResponseWriter, r *http.Request) {
	began := time.Now()
	t, ok := s.agentTarget(w, r)
	if !ok {
		return
	}
	if pt, isPeer := t.(*target.PeerTarget); isPeer {
		s.peerUninstall(w, r, pt, began)
		return
	}
	// Each refusal no retry can change comes before arbitration, so a claim
	// or a hold never hides it.
	un, ok := t.(target.Uninstaller)
	if !ok && t.Kind() == target.KindAPKSim {
		// An apksim simulator is Android, so the 400 below would be wrong:
		// it is a call this kind cannot make, 501 like long press.
		writeJSON(w, http.StatusNotImplemented, ErrorResponse{
			Error: fmt.Sprintf("target %q cannot uninstall an app: an apksim simulator has no uninstall", t.ID()),
		})
		return
	}
	if !ok {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{
			Error: fmt.Sprintf("target %q cannot uninstall an app through loupe: Android only", t.ID()),
			Code:  ErrCodeUnsupported,
		})
		return
	}
	pkg := r.URL.Query().Get("package")
	if !android.ValidPackageName(pkg) {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{
			Error: fmt.Sprintf("?package= must be an Android package name such as com.example.app, got %q", pkg),
		})
		return
	}
	c := s.inputCaller(r, t.ID())
	if !s.arbitrate(w, r, t.ID(), "uninstall", c) {
		return
	}
	s.awake.Touch(agentAwake)
	ctx, cancel := context.WithTimeout(r.Context(), installTimeout)
	defer cancel()
	res, err := un.Uninstall(ctx, pkg)
	resp := UninstallResponse{Target: t.ID(), Package: pkg, TookMs: time.Since(began).Milliseconds()}
	rec := map[string]any{
		"kind": "agent", "target": t.ID(), "action": "uninstall",
		"ua": r.UserAgent(), "package": pkg, "tookMs": resp.TookMs,
	}
	c.annotate(rec)
	refused, isRefused := target.IsInstallRefused(err)
	switch {
	case err == nil:
		rec["outcome"] = "ok"
		s.trace.Record(rec)
		s.agentActed(t.ID(), "uninstall", c)
		resp.OK, resp.Output = true, res.Output
		writeJSON(w, http.StatusOK, resp)
	case errors.Is(err, target.ErrAppNotInstalled):
		rec["outcome"] = "notInstalled"
		s.trace.Record(rec)
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: err.Error(), Code: "notInstalled"})
	case isRefused:
		rec["outcome"], rec["code"] = "refused", refused.Code
		s.trace.Record(rec)
		s.agentFailed(t.ID(), "uninstall", c)
		resp.Output, resp.Code, resp.Reason = refused.Output, refused.Code, refused.Reason
		writeJSON(w, http.StatusUnprocessableEntity, resp)
	default:
		rec["outcome"], rec["err"] = "error", err.Error()
		s.trace.Record(rec)
		s.agentFailed(t.ID(), "uninstall", c)
		writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: err.Error()})
	}
}

// installIOS is handleInstall for a simulator or an iPhone: one archive,
// an .ipa or a zipped .app. Package is the bundle ID, read from the app's
// Info.plist, so ?launch=1 opens it the same way. A body that holds no app,
// or one that cannot be unpacked safely (an entry stored under a link, two
// entries on one name, a link out of the bundle), is a 400; one that unpacks
// to over ios.maxAppBytes is a 413, as an upload over maxInstallBytes is;
// the device refusing an app, a 422 naming CoreDevice's or simctl's error.
func (s *Server) installIOS(w http.ResponseWriter, r *http.Request, t target.Target, inst target.AppInstaller,
	ctx context.Context, archive string, n int64, began time.Time, wait *launchWait) {
	clock := installClock{began: began, staged: time.Now()}
	res, err := inst.InstallApp(ctx, archive)
	clock.installed = time.Now()
	clock.unpacked = clock.staged
	if res != nil {
		clock.unpacked = clock.staged.Add(res.Unpack)
	}
	resp := InstallResponse{Target: t.ID(), Bytes: n, TookMs: clock.installed.Sub(began).Milliseconds()}
	rec := map[string]any{
		"kind": "agent", "target": t.ID(), "action": "install",
		"ua": r.UserAgent(), "bytes": n, "tookMs": resp.TookMs,
	}
	refused, isRefused := target.IsInstallRefused(err)
	switch {
	case err == nil:
		rec["outcome"], rec["package"] = "ok", res.BundleID
		s.trace.Record(rec)
		resp.OK, resp.Output, resp.Package = true, res.Output, res.BundleID
		s.writeInstalled(w, r, t, resp, "", wait, clock)
	case errors.Is(err, ios.ErrAppTooLarge):
		rec["outcome"] = "tooLarge"
		s.trace.Record(rec)
		writeJSON(w, http.StatusRequestEntityTooLarge, ErrorResponse{Error: err.Error()})
	case errors.Is(err, ios.ErrNotIOSApp):
		rec["outcome"] = "notApp"
		s.trace.Record(rec)
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: err.Error()})
	case isRefused:
		rec["outcome"], rec["code"] = "refused", refused.Code
		s.trace.Record(rec)
		resp.Output, resp.Code, resp.Reason = refused.Output, refused.Code, refused.Reason
		now := time.Now()
		resp.Spans = clock.responseSpans(r, wait, t.ID(), now, now)
		writeJSON(w, http.StatusUnprocessableEntity, resp)
	default:
		rec["outcome"], rec["err"] = "error", err.Error()
		s.trace.Record(rec)
		writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: err.Error()})
	}
}

// stageIPA stages an iOS upload: the raw body, or a multipart body's one
// file part. Two files is a 400, since an app is one bundle.
func stageIPA(r *http.Request, body io.Reader, dir string) ([]string, error) {
	paths, err := stageAPKs(r, body, dir)
	var tooBig *http.MaxBytesError
	switch {
	case errors.As(err, &tooBig):
		return nil, err
	case err != nil && strings.Contains(err.Error(), "not an APK"):
		return nil, errors.New("not an .ipa or zipped .app (no zip signature)")
	case err != nil:
		return nil, err
	}
	if len(paths) != 1 {
		return nil, fmt.Errorf("%d files in one install; send one .ipa or zipped .app", len(paths))
	}
	return paths, nil
}

// installedPackage names the app an install put on the device. aapt2 reads
// it from the first APK; a config split carries its base's package name, so
// which one is first does not matter. ?package= is the fallback for a Mac
// without SDK build-tools, and is checked against the APK when aapt2 can
// read it, since a launch of the wrong package would open some other app.
func (s *Server) installedPackage(ctx context.Context, r *http.Request, apks []string) (string, string) {
	asked := r.URL.Query().Get("package")
	name, err := android.APKPackage(ctx, s.aapt2, apks[0])
	switch {
	case err == nil && asked != "" && asked != name:
		return name, fmt.Sprintf("?package=%s does not match the APK's %s", asked, name)
	case err == nil:
		return name, ""
	case asked != "" && android.ValidPackageName(asked):
		return asked, ""
	case asked != "":
		return "", fmt.Sprintf("%q is not a package name", asked)
	}
	return "", err.Error()
}

// writeInstalled answers an install that went through, after ?launch=1 and
// its ?ready= wait when they were asked for.
func (s *Server) writeInstalled(w http.ResponseWriter, r *http.Request, t target.Target, resp InstallResponse, pkgErr string, wait *launchWait, clock installClock) {
	launching := time.Now()
	done := launching
	if r.URL.Query().Get("launch") == "1" {
		launch, ready := s.launchInstalled(r, t, resp.Package, pkgErr, wait)
		resp.Launch = launch
		done = time.Now()
		if ready != nil {
			done = launching.Add(time.Duration(launch.TookMs) * time.Millisecond)
			if ready.ok == nil {
				clock.spans(t.ID(), launching, done)
				ready.writeFailed(w, launch)
				return
			}
			resp.Ready = ready.ok
		}
	}
	resp.Spans = clock.responseSpans(r, wait, t.ID(), launching, done)
	writeJSON(w, http.StatusOK, resp)
}

// launchInstalled is ?launch=1: the launch action of /api/input, arbitrated
// and traced the same way, against the package the install just put there.
// wait, when not nil, then waits for the app; a launch that failed has none.
func (s *Server) launchInstalled(r *http.Request, t target.Target, pkg, pkgErr string, wait *launchWait) (out *LaunchResponse, ready *readyResult) {
	began := time.Now()
	out = &LaunchResponse{}
	// TookMs is the launch's: the wait after it is not part of it.
	var returned time.Time
	defer func() {
		if returned.IsZero() {
			returned = time.Now()
		}
		out.TookMs = returned.Sub(began).Milliseconds()
	}()
	if pkg == "" || pkgErr != "" {
		out.Error = "not launched: " + pkgErr
		return out, nil
	}
	if _, ok := t.(target.Launcher); !ok {
		out.Error = fmt.Sprintf("target %q cannot launch an app", t.ID())
		return out, nil
	}
	c := s.inputCaller(r, t.ID())
	if refused := s.mayAct(r, t.ID(), "launch", c); refused != nil {
		out.Error, out.Code, out.RetryAfterMs = refused.Error, refused.Code, refused.RetryAfterMs
		return out, nil
	}
	timeout := launchTimeout
	if lb, ok := t.(target.LaunchBudgeter); ok {
		timeout = max(timeout, lb.LaunchBudget())
	}
	// The launch POST /api/input runs with no with: every launch extension
	// that can serve it, the rest skipped.
	var before func(context.Context) context.Context
	if wait != nil {
		wait.pkg, wait.c = pkg, c
		before = wait.beforeLaunch
	}
	end := s.previews.outside(t.ID())
	res, err := s.launchApp(r.Context(), t, InputRequest{Action: "launch", Package: pkg}, nil, timeout, before)
	launched := s.previews.clock()
	end("launch", pkg, err == nil)
	extra := launchTrace(pkg, "", res.Result, began)
	launchWithTrace(extra, res.With)
	out.With = res.With
	if err != nil {
		s.traceInputWith(r, t.ID(), "launch", c, err, extra)
		s.agentFailed(t.ID(), "launch", c)
		out.Error = err.Error()
		out.Code, _, _ = launchErrCode(err)
		return out, nil
	}
	s.inputs.touch(t.ID(), time.Now())
	s.agentActed(t.ID(), "launch", c)
	out.OK = true
	if res.Result != nil {
		out.Activity, out.PID = res.Result.Activity, res.Result.PID
	}
	returned = time.Now()
	if wait != nil {
		got := wait.run(r.Context(), launched, res)
		ready, extra["ready"] = &got, got.record()
	}
	s.traceInputWith(r, t.ID(), "launch", c, nil, extra)
	return out, ready
}

// stageAPKs writes the upload into dir and returns the paths, in the order
// they arrived. A raw body is one APK. A multipart/form-data body is a base
// and its splits, one file part each under any field name, and goes to
// `adb install-multiple`; the package manager finds the base by its manifest,
// so the order does not matter.
//
// Each file is named by its index rather than by the part's filename, so a
// caller's name never reaches a path. adb only needs the .apk suffix.
func stageAPKs(r *http.Request, body io.Reader, dir string) ([]string, error) {
	mediaType, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mediaType != "multipart/form-data" {
		p, err := stageAPK(body, dir, 0)
		if err != nil {
			return nil, err
		}
		return []string{p}, nil
	}
	mr := multipart.NewReader(body, params["boundary"])
	var apks []string
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read multipart body: %w", err)
		}
		if part.FileName() == "" {
			part.Close()
			continue
		}
		if len(apks) == maxInstallParts {
			return nil, fmt.Errorf("more than %d APKs in one install", maxInstallParts)
		}
		p, err := stageAPK(part, dir, len(apks))
		part.Close()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", part.FileName(), err)
		}
		apks = append(apks, p)
	}
	if len(apks) == 0 {
		return nil, errors.New("multipart body has no file parts; send each APK as a file")
	}
	return apks, nil
}

// maxInstallParts bounds the splits in one install. A bundle's config splits
// are one per ABI, density and language the device needs, plus one per
// dynamic feature, which is a handful rather than hundreds.
const maxInstallParts = 64

// stageAPK copies one APK into dir after checking its zip signature, so a
// JSON body or an HTML error page sent by mistake is a 400 rather than an
// adb error.
func stageAPK(src io.Reader, dir string, i int) (string, error) {
	br := bufio.NewReader(src)
	head, err := br.Peek(len(zipMagic))
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		return "", err
	}
	if err != nil || !bytes.Equal(head, zipMagic) {
		return "", errors.New("not an APK (no zip signature)")
	}
	p := filepath.Join(dir, fmt.Sprintf("%d.apk", i))
	f, err := os.Create(p)
	if err != nil {
		return "", err
	}
	if err := copyStaged(f, br); err != nil {
		f.Close()
		return "", err
	}
	return p, f.Close()
}

// stageWriteChunk is how much of an upload goes to the disk in one write. An
// upload arrives a few KiB at a time, and each write call can stall for
// milliseconds on a busy disk.
const stageWriteChunk = 1 << 20

// copyStaged copies an upload to dst, stageWriteChunk at a time.
func copyStaged(dst io.Writer, src io.Reader) error {
	// Only Write: given a file's ReadFrom, w would hand it src and buffer
	// nothing.
	w := bufio.NewWriterSize(struct{ io.Writer }{dst}, stageWriteChunk)
	if _, err := io.Copy(w, src); err != nil {
		return err
	}
	return w.Flush()
}

// countingReader counts what an upload delivered, for the trace and the
// response.
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

const (
	defaultLogcatLines = 500
	maxLogcatLines     = 20000
	// logcatDumpTimeout bounds a dump. A filtered dump widens its reads
	// back through the buffer until this would cut them.
	logcatDumpTimeout = 15 * time.Second
	// maxLogFilterLen bounds ?tag= and ?text=, in bytes.
	maxLogFilterLen = 256
)

// maxLogcatBytes bounds a dump held in memory before it is trimmed to the
// lines asked for. A full main buffer is a few megabytes. Past it the dump
// keeps its newest bytes, since a log comes oldest first. A var so tests
// can shrink it.
var maxLogcatBytes = 32 << 20

// HeaderLogTruncated is set on a dump that holds fewer lines than were
// asked for because loupe stopped reading, not because the log has no
// more: "size" when it passed maxLogcatBytes, "time" when a dump read in
// widening windows ran out of time reading further back. Either way the
// lines are the newest.
const HeaderLogTruncated = "X-Loupe-Log-Truncated"

// logcatQuery reads GET /api/logcat's parameters. since takes a duration
// back from now ("30s", "5m") or an RFC 3339 time; either is compared
// against the device's clock, which on an emulator is the Mac's.
func logcatQuery(q url.Values, now time.Time) (target.LogcatQuery, error) {
	lq := target.LogcatQuery{Lines: defaultLogcatLines, Follow: q.Get("follow") == "1"}
	if v := q.Get("lines"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxLogcatLines {
			return lq, fmt.Errorf("lines %q: want 1 to %d", v, maxLogcatLines)
		}
		lq.Lines = n
	}
	if v := q.Get("since"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			lq.Since = now.Add(-d)
		} else if at, err := time.Parse(time.RFC3339Nano, v); err == nil {
			lq.Since = at
		} else {
			return lq, fmt.Errorf("since %q: want a duration such as 5m or an RFC 3339 time", v)
		}
	}
	named := 0
	if v := q.Get("pid"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return lq, fmt.Errorf("pid %q is not a pid", v)
		}
		lq.PID = n
		named++
	}
	if v := q.Get("package"); v != "" {
		// An Android package or an Apple bundle ID; each target checks
		// its own rule again before using it.
		if !android.ValidPackageName(v) && !ios.ValidBundleID(v) {
			return lq, fmt.Errorf("package %q is not a package name or bundle ID", v)
		}
		lq.Package = v
		named++
	}
	if q.Get("foreground") == "1" {
		lq.Foreground = true
		named++
	}
	if named > 1 {
		return lq, errors.New("give at most one of pid, package and foreground")
	}
	switch v := q.Get("format"); v {
	case "", "text":
	case ios.LogFormatNDJSON:
		lq.Format = v
	default:
		return lq, fmt.Errorf("format %q: want text or %s", v, ios.LogFormatNDJSON)
	}
	// tag and text are matched on the host against what the device
	// printed, so any printable text is allowed; neither reaches a shell.
	var err error
	if lq.Tag, err = logFilterParam(q, "tag", true); err != nil {
		return lq, err
	}
	if lq.Text, err = logFilterParam(q, "text", false); err != nil {
		return lq, err
	}
	return lq, nil
}

// logFilterParam reads ?tag= or ?text=: printable UTF-8 up to
// maxLogFilterLen bytes, a tag without the spaces around it.
func logFilterParam(q url.Values, name string, trim bool) (string, error) {
	v := q.Get(name)
	if trim {
		v = strings.TrimSpace(v)
	}
	if len(v) > maxLogFilterLen {
		return "", fmt.Errorf("%s is %d bytes; want at most %d", name, len(v), maxLogFilterLen)
	}
	if !utf8.ValidString(v) || strings.ContainsFunc(v, unicode.IsControl) {
		return "", fmt.Errorf("%s %q: want printable text on one line", name, v)
	}
	return v, nil
}

// handleLogcat returns the device log as text, one line per entry
// (logcat's threadtime on Android, the unified log's compact style on a
// simulator), or with ?format=ndjson one JSON object per line where the
// target has that form: the last ?lines= of it, or everything since ?since=, narrowed to
// one process by ?pid=, ?package= or ?foreground=1, and to the entries
// whose tag is ?tag= and whose message holds ?text=, both ignoring case.
// lines counts the entries those keep. With ?follow=1 it stays open and
// streams new lines until the caller hangs up.
//
// The process it narrowed to is in X-Loupe-Pid and X-Loupe-Package, since
// ?foreground=1 names whichever app is in front and the caller cannot know
// that in advance. A pid is fixed when the log opens, so a follow on an app
// that restarts keeps reading the process that died.
func (s *Server) handleLogcat(w http.ResponseWriter, r *http.Request) {
	t, ok := s.agentTarget(w, r)
	if !ok {
		return
	}
	if pt, isPeer := t.(*target.PeerTarget); isPeer {
		s.peerLogcat(w, r, pt)
		return
	}
	lc, ok := t.(target.Logcatter)
	if !ok {
		writeJSON(w, http.StatusNotImplemented, ErrorResponse{
			Error: fmt.Sprintf("target %q has no log to read", t.ID()),
		})
		return
	}
	q, err := logcatQuery(r.URL.Query(), time.Now())
	if err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: err.Error()})
		return
	}
	s.awake.Touch(agentAwake)

	ctx := r.Context()
	if !q.Follow {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, logcatDumpTimeout)
		defer cancel()
	}
	log, err := lc.Logcat(ctx, q)
	if err != nil {
		s.traceAgent(r, t.ID(), "logcat", err)
		if errors.Is(err, ios.ErrLogQueryUnsupported) {
			writeJSON(w, http.StatusUnprocessableEntity, ErrorResponse{Error: err.Error(), Code: ErrCodeNotSupported})
			return
		}
		status := http.StatusBadGateway
		if errors.Is(err, target.ErrAppNotRunning) {
			status = http.StatusConflict
		}
		writeJSON(w, status, ErrorResponse{Error: err.Error()})
		return
	}
	defer log.Close()

	h := w.Header()
	if q.Format == ios.LogFormatNDJSON {
		h.Set("Content-Type", "application/x-ndjson")
	} else {
		h.Set("Content-Type", "text/plain; charset=utf-8")
	}
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	if log.PID > 0 {
		h.Set("X-Loupe-Pid", strconv.Itoa(log.PID))
	}
	if log.Package != "" {
		h.Set("X-Loupe-Package", log.Package)
	}

	if q.Follow {
		s.traceAgent(r, t.ID(), "logcat", nil)
		followLogcat(w, log)
		return
	}

	// Read to the end, keeping the newest maxLogcatBytes. A dump its
	// deadline stops holds the oldest part instead, and Close reports that
	// as an error rather than letting it pass for the newest.
	tail := &tailBuffer{limit: maxLogcatBytes}
	_, err = io.Copy(tail, log)
	if cerr := log.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		h.Del("Content-Type")
		s.traceAgent(r, t.ID(), "logcat", err)
		writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: err.Error()})
		return
	}
	s.traceAgent(r, t.ID(), "logcat", nil)
	raw := tail.Bytes()
	// A target may return more than lines for a since or filtered dump
	// (target.LogcatQuery.Lines), so both are trimmed here.
	if !q.Since.IsZero() || q.Filtered() {
		raw = lastLines(raw, q.Lines)
	}
	switch {
	case log.Cut != "":
		h.Set(HeaderLogTruncated, log.Cut)
	case tail.dropped && bytes.Count(raw, []byte{'\n'}) < q.Lines:
		h.Set(HeaderLogTruncated, target.LogCutSize)
	}
	w.Write(raw)
}

// tailBuffer keeps the last limit bytes written to it, in a ring once it
// is full.
type tailBuffer struct {
	limit   int
	buf     []byte
	start   int // the oldest byte, once buf is full
	dropped bool
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if room := t.limit - len(t.buf); room > 0 {
		k := min(room, len(p))
		t.buf = append(t.buf, p[:k]...)
		p = p[k:]
	}
	if len(p) == 0 {
		return n, nil
	}
	t.dropped = true
	if len(p) > t.limit {
		p = p[len(p)-t.limit:]
	}
	k := copy(t.buf[t.start:], p)
	copy(t.buf, p[k:])
	t.start = (t.start + len(p)) % t.limit
	return n, nil
}

// Bytes is what was kept, oldest first. Once anything was dropped it
// starts after the first newline, so it never opens partway through a
// line.
func (t *tailBuffer) Bytes() []byte {
	b := t.buf
	if t.start > 0 {
		b = append(append(make([]byte, 0, len(t.buf)), t.buf[t.start:]...), t.buf[:t.start]...)
	}
	if !t.dropped {
		return b
	}
	i := bytes.IndexByte(b, '\n')
	if i < 0 {
		return nil
	}
	return b[i+1:]
}

// followLogcat copies a following log to the response, flushing after each
// read so a line reaches the caller when logcat prints it rather than when
// a buffer fills. It returns when the caller hangs up, which cancels the
// request context and with it adb.
func followLogcat(w http.ResponseWriter, log io.Reader) {
	rc := http.NewResponseController(w)
	w.WriteHeader(http.StatusOK)
	rc.Flush()
	buf := make([]byte, 32<<10)
	for {
		n, err := log.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			if rc.Flush() != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// lastLines keeps the last n lines of b, and logcat's "--------- beginning
// of" buffer markers only when they fall inside them.
func lastLines(b []byte, n int) []byte {
	end := len(b)
	if end > 0 && b[end-1] == '\n' {
		end--
	}
	seen := 0
	for i := end - 1; i >= 0; i-- {
		if b[i] == '\n' {
			seen++
			if seen == n {
				return b[i+1:]
			}
		}
	}
	return b
}

// launchTrace is what a launch adds to its kind:"agent" record: the app,
// the activity asked for and the one that came up, and how long it took
// from the request's start.
func launchTrace(pkg, activity string, res *target.LaunchResult, began time.Time) map[string]any {
	rec := map[string]any{"package": pkg, "tookMs": time.Since(began).Milliseconds()}
	if activity != "" {
		rec["activity"] = activity
	}
	if res != nil && res.Activity != "" {
		rec["started"] = res.Activity
	}
	if res != nil && res.PID != 0 {
		rec["pid"] = res.PID
	}
	if res != nil && res.TimedOut {
		rec["timedOut"] = true
	}
	return rec
}

// launchOptions is the launch options req carries.
func launchOptions(req InputRequest) target.LaunchOptions {
	return target.LaunchOptions{Args: req.Args, Env: req.Env, Relaunch: req.Relaunch}
}

// launchOptionsTrace adds o to a launch's trace record: how many args and
// which env keys, never their values, which can carry a token.
func launchOptionsTrace(rec map[string]any, o target.LaunchOptions, relaunched bool) {
	if len(o.Args) > 0 {
		rec["args"] = len(o.Args)
	}
	if len(o.Env) > 0 {
		keys := make([]string, 0, len(o.Env))
		for k := range o.Env {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		rec["envKeys"] = keys
	}
	if o.Relaunch {
		rec["relaunch"] = true
	}
	if relaunched {
		rec["relaunched"] = true
	}
}

// openURLTrace is launchTrace for openURL. It records the scheme, the host
// and the length, never the URL: a deep link's path and query routinely
// carry a token.
func openURLTrace(u string, res *target.LaunchResult, began time.Time) map[string]any {
	scheme, host := target.URLParts(u)
	rec := map[string]any{"scheme": scheme, "urlLen": len(u), "tookMs": time.Since(began).Milliseconds()}
	if host != "" {
		rec["host"] = host
	}
	if res != nil && res.Activity != "" {
		rec["started"] = res.Activity
	}
	if res != nil && res.TimedOut {
		rec["timedOut"] = true
	}
	return rec
}

// launchErrCode maps a launch the target refused to its status and code. A
// missing app or activity is 404 and an app with nothing to open is 422: each
// is the request naming the wrong thing, not the device failing.
func launchErrCode(err error) (code string, status int, ok bool) {
	switch {
	case errors.Is(err, target.ErrOfflineUnconfirmed):
		return ErrCodeOfflineUnconfirmed, http.StatusGatewayTimeout, true
	case errors.Is(err, target.ErrAppNotInstalled):
		return ErrCodeNotInstalled, http.StatusNotFound, true
	case errors.Is(err, android.ErrNoLaunchActivity):
		return ErrCodeNoLaunchActivity, http.StatusUnprocessableEntity, true
	case errors.Is(err, android.ErrNoSuchActivity):
		return ErrCodeNoSuchActivity, http.StatusNotFound, true
	case errors.Is(err, target.ErrNoURLHandler):
		return ErrCodeNoURLHandler, http.StatusUnprocessableEntity, true
	case errors.Is(err, ios.ErrNotDevSigned), errors.Is(err, ios.ErrShimNotLoaded), errors.Is(err, ios.ErrNoTeam):
		// ErrNoTeam: this Mac has nothing to sign the shim with for the
		// app's team, which a keychain change fixes, not a retry.
		return ErrCodeNoCameraShim, http.StatusUnprocessableEntity, true
	}
	return "", 0, false
}

// peerInstall streams POST /api/install directly to the owner without
// buffering the artifact in RAM or on hub disk, up to maxInstallBytes (1 GiB).
func (s *Server) peerInstall(w http.ResponseWriter, r *http.Request, pt *target.PeerTarget, began time.Time) {
	if r.ContentLength > maxInstallBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, ErrorResponse{
			Error: fmt.Sprintf("upload is over %d bytes", maxInstallBytes),
		})
		return
	}
	// The owner waits; this server refuses what it could not forward before
	// it reads the body.
	ready, readyDeadline, bad := installReady(r.URL.Query())
	if bad != nil {
		writeJSON(w, http.StatusBadRequest, bad)
		return
	}
	if ready != nil && !checkPeerReady(w, r.Context(), pt) {
		return
	}
	s.awake.Touch(agentAwake)

	q := url.Values{"target": {pt.OwnerID()}}
	for _, key := range []string{"allowTest", "downgrade", "launch", "package", "timings"} {
		if v := r.URL.Query().Get(key); v != "" {
			q.Set(key, v)
		}
	}
	if ready != nil {
		q.Set("ready", "1")
		if ready.Expect != nil {
			q.Set("expect", *ready.Expect)
		}
		if ready.Ms != nil {
			q.Set("readyMs", strconv.Itoa(*ready.Ms))
		}
	}
	c := s.inputCaller(r, pt.ID())
	hdr := peerForwardHeaders(s.peerInputAs(pt, c))
	if ct := r.Header.Get("Content-Type"); ct != "" {
		hdr.Set("Content-Type", ct)
	}

	body := &countingReader{r: http.MaxBytesReader(w, r.Body, maxInstallBytes)}
	ctx, cancel := context.WithTimeout(r.Context(), installTimeout+30*time.Second+readyDeadline)
	defer cancel()
	resp, err := s.peerStream(ctx, pt, http.MethodPost, "/api/install?"+q.Encode(), hdr, body, r.ContentLength)
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			s.trace.Record(map[string]any{
				"kind": "agent", "target": pt.ID(), "action": "install", "ua": r.UserAgent(),
				"bytes": body.n, "tookMs": time.Since(began).Milliseconds(), "outcome": "tooLarge",
			})
			writeJSON(w, http.StatusRequestEntityTooLarge, ErrorResponse{
				Error: fmt.Sprintf("upload is over %d bytes", maxInstallBytes),
			})
			return
		}
		s.trace.Record(map[string]any{
			"kind": "agent", "target": pt.ID(), "action": "install", "ua": r.UserAgent(),
			"bytes": body.n, "tookMs": time.Since(began).Milliseconds(), "outcome": "error", "err": err.Error(),
		})
		if !writeOwnerError(w, err) {
			writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: err.Error()})
		}
		return
	}
	if resp.StatusCode == http.StatusUnauthorized {
		_ = resp.Body.Close()
		s.trace.Record(map[string]any{
			"kind": "agent", "target": pt.ID(), "action": "install", "ua": r.UserAgent(),
			"bytes": body.n, "tookMs": time.Since(began).Milliseconds(), "outcome": "error", "code": ErrCodePeerAuthFailed,
		})
		writeJSON(w, http.StatusBadGateway, ErrorResponse{
			Error: fmt.Sprintf("peer %s rejected credentials (session may have been revoked)", pt.Server()),
			Code:  ErrCodePeerAuthFailed,
		})
		return
	}
	respBody, rerr := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	_ = resp.Body.Close()
	if rerr != nil {
		s.trace.Record(map[string]any{
			"kind": "agent", "target": pt.ID(), "action": "install", "ua": r.UserAgent(),
			"bytes": body.n, "tookMs": time.Since(began).Milliseconds(), "outcome": "error", "err": rerr.Error(),
		})
		writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: rerr.Error(), Code: ErrCodeServerDown})
		return
	}
	var unwaited error
	if ready != nil && resp.StatusCode == http.StatusOK {
		unwaited = ready.checkInstalled(respBody, pt.Kind())
	}
	record := map[string]any{
		"kind": "agent", "target": pt.ID(), "action": "install", "ua": r.UserAgent(),
		"bytes": body.n, "tookMs": time.Since(began).Milliseconds(), "outcome": "ok",
	}
	if resp.StatusCode != http.StatusOK || unwaited != nil {
		record["outcome"] = "error"
	}
	if unwaited != nil {
		record["err"] = unwaited.Error()
	}
	s.trace.Record(record)
	if unwaited != nil {
		writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: fmt.Sprintf(
			"%s answered /api/install %v: the app may be installed and launched, so read the screen before trying again",
			pt.Server(), unwaited)})
		return
	}
	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = "application/json"
	}
	w.Header().Set("Content-Type", ct)
	if ra := resp.Header.Get("Retry-After"); ra != "" {
		w.Header().Set("Retry-After", ra)
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(pt.HubID(respBody))
}

// peerUninstall forwards DELETE /api/install to the peer's owner.
func (s *Server) peerUninstall(w http.ResponseWriter, r *http.Request, pt *target.PeerTarget, began time.Time) {
	c := s.inputCaller(r, pt.ID())
	if !s.arbitrate(w, r, pt.ID(), "uninstall", c) {
		return
	}
	s.awake.Touch(agentAwake)

	q := url.Values{"target": {pt.OwnerID()}}
	if pkg := r.URL.Query().Get("package"); pkg != "" {
		q.Set("package", pkg)
	}
	hdr := peerForwardHeaders(s.peerInputAs(pt, c))
	ctx, cancel := context.WithTimeout(r.Context(), installTimeout)
	defer cancel()
	resp, err := s.peerStream(ctx, pt, http.MethodDelete, "/api/install?"+q.Encode(), hdr, nil, 0)
	if err != nil {
		s.agentFailed(pt.ID(), "uninstall", c)
		s.traceInputWith(r, pt.ID(), "uninstall", c, err, map[string]any{"tookMs": time.Since(began).Milliseconds()})
		if !writeOwnerError(w, err) {
			writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: err.Error()})
		}
		return
	}
	if resp.StatusCode != http.StatusOK {
		s.agentFailed(pt.ID(), "uninstall", c)
		s.traceInputWith(r, pt.ID(), "uninstall", c, fmt.Errorf("owner answered %d", resp.StatusCode), map[string]any{"tookMs": time.Since(began).Milliseconds()})
		writePeerStreamError(w, pt, resp)
		return
	}
	respBody, rerr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	_ = resp.Body.Close()
	if rerr != nil {
		s.agentFailed(pt.ID(), "uninstall", c)
		s.traceInputWith(r, pt.ID(), "uninstall", c, rerr, map[string]any{"tookMs": time.Since(began).Milliseconds()})
		writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: rerr.Error(), Code: ErrCodeServerDown})
		return
	}
	s.agentActed(pt.ID(), "uninstall", c)
	s.traceInputWith(r, pt.ID(), "uninstall", c, nil, map[string]any{"tookMs": time.Since(began).Milliseconds()})
	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = "application/json"
	}
	w.Header().Set("Content-Type", ct)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(pt.HubID(respBody))
}

// peerLogcat forwards GET /api/logcat in dump mode (bounded by
// logcatDumpTimeout+5s and maxLogcatBytes) or follow mode (unbounded stream
// cancelled when the hub client disconnects).
func (s *Server) peerLogcat(w http.ResponseWriter, r *http.Request, pt *target.PeerTarget) {
	s.awake.Touch(agentAwake)
	q := r.URL.Query()
	q.Set("target", pt.OwnerID())
	follow := q.Get("follow") == "1"
	hdr := peerForwardHeaders(target.PeerAs{
		Agent:   agentName(r.Header.Get(HeaderAgent)),
		Session: agentName(r.Header.Get(HeaderSession)),
	})

	ctx := r.Context()
	if !follow {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, logcatDumpTimeout+5*time.Second)
		defer cancel()
	}
	resp, err := s.peerStream(ctx, pt, http.MethodGet, "/api/logcat?"+q.Encode(), hdr, nil, 0)
	if err != nil {
		s.traceAgent(r, pt.ID(), "logcat", err)
		if !writeOwnerError(w, err) {
			writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: err.Error()})
		}
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		s.traceAgent(r, pt.ID(), "logcat", fmt.Errorf("owner answered %d", resp.StatusCode))
		writePeerStreamError(w, pt, resp)
		return
	}

	h := w.Header()
	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = "text/plain; charset=utf-8"
	}
	h.Set("Content-Type", ct)
	h.Set("X-Content-Type-Options", "nosniff")
	if pid := resp.Header.Get("X-Loupe-Pid"); pid != "" {
		h.Set("X-Loupe-Pid", pid)
	}
	if pkg := resp.Header.Get("X-Loupe-Package"); pkg != "" {
		h.Set("X-Loupe-Package", pkg)
	}
	if follow {
		h.Set("Cache-Control", "no-cache")
		s.traceAgent(r, pt.ID(), "logcat", nil)
		followLogcat(w, resp.Body)
		return
	}
	h.Set("Cache-Control", "no-store")
	if trunc := resp.Header.Get(HeaderLogTruncated); trunc != "" {
		h.Set(HeaderLogTruncated, trunc)
	}
	s.traceAgent(r, pt.ID(), "logcat", nil)
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, io.LimitReader(resp.Body, int64(maxLogcatBytes)))
}
