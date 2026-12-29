package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// PromptInfo is a system permission prompt on a target's screen, as
// /api/ui, a refused input and an answer that led to another prompt report
// it.
type PromptInfo struct {
	// ID names this prompt for the answer action. It changes when the prompt
	// does, so an answer meant for one prompt never lands on the next.
	ID string `json:"id"`
	// App is who is asking: the package name on Android, and on iOS the app's
	// name as the prompt shows it, which is the only name it carries.
	App string `json:"app,omitempty"`
	// Permission is loupe's name for what is asked, the same on both
	// platforms: contacts, location, notifications and so on, or unknown.
	Permission string `json:"permission"`
	// Message is the prompt's title as shown, in the device's language.
	Message string `json:"message"`
	// Choices are the answers the prompt offers, in the order drawn: allow,
	// deny, allowOnce and so on. A button loupe has no name for goes by its
	// label.
	Choices []string `json:"choices"`
	// AnsweredBy is who may answer. It is always agent.
	AnsweredBy string `json:"answeredBy"`
}

// PromptAnsweredByAgent is PromptInfo.AnsweredBy for a prompt the agent
// driving the target answers.
const PromptAnsweredByAgent = "agent"

func promptInfo(p *target.Prompt) *PromptInfo {
	if p == nil {
		return nil
	}
	return &PromptInfo{
		ID: p.ID, App: p.App, Permission: p.Permission, Message: p.Message,
		Choices: p.ChoiceNames(), AnsweredBy: PromptAnsweredByAgent,
	}
}

// promptID is p's ID, empty for no prompt.
func promptID(p *target.Prompt) string {
	if p == nil {
		return ""
	}
	return p.ID
}

const (
	// promptCheckTimeout bounds the look for a prompt before an agent's
	// input. A look that fails or runs out lets the input through.
	promptCheckTimeout = 3 * time.Second
	// promptAnsweredHold is how long after an answer the same prompt still on
	// screen may be the one on its way out.
	promptAnsweredHold = 2 * time.Second
	promptPollEvery    = 100 * time.Millisecond
)

// promptLeaveWait is how long input waits for an answered prompt to finish
// leaving, and promptAnswerWait how long an answer waits to see that it took.
// promptBetweenWait is the part of either spent on a screen that shows neither
// a prompt nor an app, which some system sheets never stop doing. Variables so tests need not wait them out.
var (
	promptLeaveWait  = 1500 * time.Millisecond
	promptAnswerWait = 3 * time.Second

	promptBetweenWait = time.Second
)

// promptBook gives each target's prompt its ID, remembers when it was
// answered, and lets one caller at a time answer on a target. The zero value
// is ready to use.
type promptBook struct {
	mu    sync.Mutex
	up    map[string]promptState
	turns map[string]chan struct{}
}

type promptState struct {
	// app is empty until a look could tell who is asking.
	id, fingerprint, app string
	answeredAt           time.Time
}

// turn waits until nobody else is answering a prompt on targetID. The caller
// calls done when its tap is out.
func (b *promptBook) turn(ctx context.Context, targetID string) (done func(), err error) {
	b.mu.Lock()
	ch, ok := b.turns[targetID]
	if !ok {
		ch = make(chan struct{}, 1)
		if b.turns == nil {
			b.turns = map[string]chan struct{}{}
		}
		b.turns[targetID] = ch
	}
	b.mu.Unlock()
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// see records what a look at targetID's screen found. It sets p's ID: the one
// it had when it is the prompt last seen there, and a new one otherwise. A look
// that could not tell the asking app does not make it another prompt. A nil p
// forgets the last one.
func (b *promptBook) see(targetID string, p *target.Prompt) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if p == nil {
		delete(b.up, targetID)
		return
	}
	fp := p.Fingerprint()
	st, ok := b.up[targetID]
	if !ok || st.fingerprint != fp || (st.app != "" && p.App != "" && st.app != p.App) {
		st = promptState{id: newPromptID(), fingerprint: fp}
		if b.up == nil {
			b.up = map[string]promptState{}
		}
	}
	if p.App != "" {
		st.app = p.App
	}
	b.up[targetID] = st
	p.ID = st.id
}

// answered records that prompt id on targetID is being answered now.
func (b *promptBook) answered(targetID, id string, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if st, ok := b.up[targetID]; ok && st.id == id {
		st.answeredAt = now
		b.up[targetID] = st
	}
}

// leaving reports whether the prompt last seen on targetID was answered so
// recently that it may only be animating out.
func (b *promptBook) leaving(targetID string, now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	st, ok := b.up[targetID]
	return ok && !st.answeredAt.IsZero() && now.Sub(st.answeredAt) < promptAnsweredHold
}

func newPromptID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return "p_" + hex.EncodeToString(b)
}

// promptIn is the prompt in a tree just read from t, with its ID, or nil. A
// peer target's prompt came with its tree, under its owner's ID.
func (s *Server) promptIn(ctx context.Context, t target.Target, ui *target.UI) *target.Prompt {
	if ui == nil {
		return nil
	}
	if ui.Prompt != nil {
		return ui.Prompt
	}
	pr, ok := t.(target.Prompter)
	if !ok {
		return nil
	}
	p := pr.PromptIn(ctx, ui)
	s.prompts.see(t.ID(), p)
	return p
}

// lookForPrompt reads t's screen for a prompt and gives it its ID.
func (s *Server) lookForPrompt(ctx context.Context, t target.Target, pr target.Prompter) (*target.Prompt, error) {
	p, err := pr.FindPrompt(ctx)
	if err != nil {
		return nil, err
	}
	s.prompts.see(t.ID(), p)
	return p, nil
}

// promptGated are the actions a permission prompt swallows. A launch, a
// terminate and an openURL work whatever is on the screen, and rotating under
// a prompt is a thing to test.
var promptGated = map[string]bool{
	"tap": true, "swipe": true, "pinch": true, "longPress": true,
	"text": true, "key": true, "button": true, "drop": true,
}

// promptGate reports whether an agent's input may go to t, which it may not
// while a permission prompt covers the app. A tap whose match or expect names
// one of the prompt's buttons is an answer and goes through, where a bare
// point was planned on the screen underneath. matched is the node req.Match
// found, and foundOn the ID of the prompt that was up in the tree the match or
// expect was found in, empty for none: a tap planned on one prompt, or on the
// app, never lands on another prompt. A person is never refused. When
// it refuses, it has written the response and traced it. The caller calls done
// once the input is out: until then nobody else answers a prompt on t. A peer
// target's owner runs this itself, on the forwarded call.
func (s *Server) promptGate(w http.ResponseWriter, r *http.Request, t target.Target, req InputRequest, c inputCaller, matched *target.Node, foundOn string) (done func(), ok bool) {
	done = func() {}
	pr, prompts := t.(target.Prompter)
	if !prompts || c.viewer != 0 || c.person || !promptGated[req.Action] {
		return done, true
	}
	named := req.Action == "tap" && (req.Match != nil || req.Expect != nil)
	if named {
		// The wait has no limit of its own: whoever is answering has one.
		release, err := s.prompts.turn(r.Context(), t.ID())
		if err != nil {
			return done, false // the caller hung up
		}
		defer func() {
			if !ok {
				release()
			}
		}()
		done = release
	}
	ctx, cancel := context.WithTimeout(r.Context(), promptCheckTimeout)
	defer cancel()
	p, err := s.lookForPrompt(ctx, t, pr)
	if (p != nil || errors.Is(err, target.ErrScreenBetween)) && s.prompts.leaving(t.ID(), time.Now()) {
		p, err = s.promptAfter(ctx, t, pr, p, promptLeaveWait)
	}
	if p == nil && foundOn != "" && (err == nil || errors.Is(err, target.ErrScreenBetween)) {
		s.refuseGone(w, r, t, req.Action, c, foundOn)
		return done, false
	}
	if err != nil || p == nil {
		return done, true
	}
	if named && p.ID == foundOn && namesChoice(p, req, matched) {
		s.prompts.answered(t.ID(), p.ID, time.Now())
		return done, true
	}
	s.refuseForPrompt(w, r, t, req.Action, c, p)
	return done, false
}

// namesChoice reports whether req, a tap by match or expect, is meant for the
// button of p it would land on. A node of the app can sit where a button of a
// prompt that came up since does, so the name has to fit the button, and the
// node a match found has to lie within it.
func namesChoice(p *target.Prompt, req InputRequest, matched *target.Node) bool {
	ch := p.ChoiceAt(req.X, req.Y)
	if ch == nil || ch.Node == nil {
		return false
	}
	if req.Expect != nil && !req.Expect.Names(ch.Node) {
		return false
	}
	if req.Match == nil {
		return true
	}
	if matched == nil || !req.Match.Names(ch.Node) {
		return false
	}
	m, b := matched.Bounds, ch.Bounds
	return m[0] >= b[0] && m[1] >= b[1] && m[2] <= b[2] && m[3] <= b[3]
}

// promptAfter looks at t until prompt p is gone or replaced, for up to wait,
// and returns what is up then: nil, another prompt, or p itself. Gone means
// the app is back, so the next input finds it, or that promptBetweenWait
// passed without it. p is nil when it is already closing. An error means the
// last look failed.
func (s *Server) promptAfter(ctx context.Context, t target.Target, pr target.Prompter, p *target.Prompt, wait time.Duration) (*target.Prompt, error) {
	deadline := time.Now().Add(wait)
	var between time.Time
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(promptPollEvery):
		}
		next, err := s.lookForPrompt(ctx, t, pr)
		if errors.Is(err, target.ErrScreenBetween) {
			if between.IsZero() {
				between = time.Now()
			}
			if time.Since(between) < promptBetweenWait && time.Now().Before(deadline) {
				continue
			}
			s.prompts.see(t.ID(), nil)
			return nil, nil
		}
		if err == nil && (next == nil || p == nil || next.ID != p.ID) {
			return next, nil
		}
		if !time.Now().Before(deadline) {
			return next, err
		}
	}
}

// refuseGone answers a tap whose node was on prompt id, which is gone: 409
// promptGone, traced and shown like an arbiter's refusal.
func (s *Server) refuseGone(w http.ResponseWriter, r *http.Request, t target.Target, action string, c inputCaller, id string) {
	rec := map[string]any{
		"kind": "agent", "target": t.ID(), "action": action,
		"ua": r.UserAgent(), "refused": ErrCodePromptGone, "prompt": id,
	}
	c.annotate(rec)
	s.trace.Record(rec)
	s.noteRefusal(t.ID(), action, c, ErrCodePromptGone)
	writeJSON(w, http.StatusConflict, ErrorResponse{
		Error: fmt.Sprintf("the node was on prompt %s, which is gone; nothing was tapped", id), Code: ErrCodePromptGone,
	})
}

// refuseForPrompt answers an agent's action that a prompt stands in the way
// of: 409 promptBlocked, traced and shown like an arbiter's refusal.
func (s *Server) refuseForPrompt(w http.ResponseWriter, r *http.Request, t target.Target, action string, c inputCaller, p *target.Prompt) {
	rec := map[string]any{
		"kind": "agent", "target": t.ID(), "action": action,
		"ua": r.UserAgent(), "refused": ErrCodePromptBlocked,
		"prompt": p.ID, "permission": p.Permission,
	}
	c.annotate(rec)
	s.trace.Record(rec)
	s.noteRefusal(t.ID(), action, c, ErrCodePromptBlocked)
	writePromptBlocked(w, p, describePrompt(p)+"; answer it first")
}

func writePromptBlocked(w http.ResponseWriter, p *target.Prompt, msg string) {
	writeJSON(w, http.StatusConflict, ErrorResponse{Error: msg, Code: ErrCodePromptBlocked, Prompt: promptInfo(p)})
}

func describePrompt(p *target.Prompt) string {
	if p.Permission == "" || p.Permission == target.PromptUnknown {
		return fmt.Sprintf("a permission prompt is up: %q", p.Message)
	}
	app := p.App
	if app == "" {
		app = "an app"
	}
	return fmt.Sprintf("%s is asking for %s", app, p.Permission)
}

// missedBehindPrompt answers a touch whose match or expect found nothing
// because prompt p covers the app, and reports whether it did. A person's tap
// keeps the plain miss. Whoever else holds the target comes first, as it does
// for a tap that found its node.
func (s *Server) missedBehindPrompt(w http.ResponseWriter, r *http.Request, t target.Target, action string, p *target.Prompt) bool {
	c := s.inputCaller(r, t.ID())
	if p == nil || c.viewer != 0 || c.person {
		return false
	}
	if s.arbitrate(w, r, t.ID(), action, c) {
		if pt, ok := t.(*target.PeerTarget); !ok || !s.ownerRefuses(w, r, pt, action, c) {
			s.refuseForPrompt(w, r, t, action, c, p)
		}
		s.agentFailed(t.ID(), action, c)
	}
	return true
}

// ownerRefuses reports whether a peer target's owner refuses c for a reason
// other than its prompt, such as another agent's claim, and then has written
// that refusal. The missed input was never forwarded, so it asks with an
// answer to a prompt that does not exist, which the owner arbitrates like any
// input and which can never touch the device.
func (s *Server) ownerRefuses(w http.ResponseWriter, r *http.Request, pt *target.PeerTarget, action string, c inputCaller) bool {
	ctx, cancel := context.WithTimeout(target.WithPeerAs(r.Context(), s.peerInputAs(pt, c)), agentTimeout)
	defer cancel()
	_, err := forwardAnswer(ctx, pt, []byte(`{"action":"answer","prompt":"none","choice":"none"}`))
	if err == nil {
		return false
	}
	var pe *target.PeerError
	if errors.As(err, &pe) {
		var er ErrorResponse
		if json.Unmarshal(pe.Body, &er) == nil && (er.Code == ErrCodePromptBlocked || er.Code == ErrCodePromptGone) {
			return false
		}
	}
	s.traceInputWith(r, pt.ID(), action, c, err, nil)
	return writeOwnerError(w, err)
}

// canAnswer reports whether prompts on t can be answered through this server.
// A physical device's are not read yet.
func canAnswer(t target.Target) bool {
	if _, ok := t.(*target.PeerTarget); ok {
		return true
	}
	_, prompts := t.(target.Prompter)
	_, acts := t.(target.Actuator)
	return prompts && acts && t.Kind() != target.KindDevice
}

// answerError is an answer that did not settle the prompt it named.
type answerError struct {
	status int
	resp   ErrorResponse
}

func (e *answerError) Error() string { return e.resp.Error }

// promptAnswer is what an answer did.
type promptAnswer struct {
	// tapped is set once the button was touched, whatever came of it; at is
	// where, unknown for a peer target.
	tapped bool
	at     *[2]int
	// next is a different prompt that came up in place of the one answered.
	next *PromptInfo
}

// answerPrompt taps the button named choice on prompt id. It reads the screen
// again first and touches nothing when the prompt is not the one named, then
// waits for it to go. Answers on one target take turns, so a second one finds
// what the first left.
func (s *Server) answerPrompt(ctx context.Context, t target.Target, id, choice string) (promptAnswer, error) {
	var out promptAnswer
	pr, act := t.(target.Prompter), t.(target.Actuator)
	done, err := s.prompts.turn(ctx, t.ID())
	if err != nil {
		return out, err
	}
	defer done()
	p, err := s.lookForPrompt(ctx, t, pr)
	if p != nil && s.prompts.leaving(t.ID(), time.Now()) {
		p, err = s.promptAfter(ctx, t, pr, p, promptLeaveWait)
	}
	if err != nil && !errors.Is(err, target.ErrScreenBetween) {
		return out, err
	}
	if p == nil {
		return out, &answerError{http.StatusConflict, ErrorResponse{
			Error: fmt.Sprintf("prompt %s is gone; no permission prompt is up", id), Code: ErrCodePromptGone,
		}}
	}
	if p.ID != id {
		return out, &answerError{http.StatusConflict, ErrorResponse{
			Error: fmt.Sprintf("prompt %s is gone; now %s", id, describePrompt(p)),
			Code:  ErrCodePromptBlocked, Prompt: promptInfo(p),
		}}
	}
	ch := p.Choice(choice)
	if ch == nil {
		return out, &answerError{http.StatusBadRequest, ErrorResponse{
			Error: fmt.Sprintf("prompt %s has no choice %q; it offers %s", id, choice, strings.Join(p.ChoiceNames(), ", ")),
		}}
	}
	s.prompts.answered(t.ID(), id, time.Now())
	if err := act.Tap(ctx, ch.Center[0], ch.Center[1]); err != nil {
		return out, err
	}
	out.tapped, out.at = true, &ch.Center
	next, err := s.promptAfter(ctx, t, pr, p, promptAnswerWait)
	switch {
	case err != nil:
		return out, fmt.Errorf("tapped %q, but could not see whether the prompt closed: %w", ch.Label, err)
	case next != nil && next.ID == id:
		return out, &answerError{http.StatusConflict, ErrorResponse{
			Error: fmt.Sprintf("tapped %q, but the prompt is still up", ch.Label),
			Code:  ErrCodePromptBlocked, Prompt: promptInfo(next),
		}}
	}
	out.next = promptInfo(next)
	return out, nil
}

// forwardAnswer has a peer target's owner answer its prompt.
func forwardAnswer(ctx context.Context, pt *target.PeerTarget, body []byte) (promptAnswer, error) {
	var out promptAnswer
	status, raw, retry, err := pt.Forward(ctx, http.MethodPost, "/api/input", nil, body)
	if err != nil {
		return out, err
	}
	if status != http.StatusOK {
		return out, &target.PeerError{Status: status, Body: raw, RetryAfter: retry}
	}
	var ir InputResponse
	if err := json.Unmarshal(raw, &ir); err != nil {
		return out, fmt.Errorf("%s answered /api/input with something else: %w", pt.Server(), err)
	}
	out.tapped, out.next = true, ir.Prompt
	return out, nil
}

// tapPeer taps a point on a peer target. The hub looked up a match or checked
// an expect itself, so the owner sees a bare point, which it refuses on a
// permission prompt. A node that was on one, foundOn, is sent with that
// prompt's ID, and the owner taps only while that prompt is up.
func tapPeer(ctx context.Context, pt *target.PeerTarget, req InputRequest, foundOn string) error {
	if foundOn == "" {
		return pt.Tap(ctx, req.X, req.Y)
	}
	expect := req.Match
	if expect == nil {
		expect = req.Expect
	}
	m := *expect
	m.Index, m.WaitMs = nil, 0
	return pt.TapOnPrompt(ctx, req.X, req.Y, m, foundOn)
}
