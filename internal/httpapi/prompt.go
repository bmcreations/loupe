package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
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
	// AnsweredBy is who may answer. It is agent, rule or person.
	AnsweredBy string `json:"answeredBy"`
}

// PromptAnsweredByAgent is PromptInfo.AnsweredBy for a prompt the agent
// driving the target answers.
const PromptAnsweredByAgent = "agent"

func promptInfo(p *target.Prompt) *PromptInfo {
	if p == nil {
		return nil
	}
	who := p.AnsweredBy
	if who == "" { // An older peer leaves it out.
		who = PromptAnsweredByAgent
	}
	return &PromptInfo{
		ID: p.ID, App: p.App, Permission: p.Permission, Message: p.Message,
		Choices: p.ChoiceNames(), AnsweredBy: who,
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
	maxRuleAnswers     = 4
	promptPollEvery    = 100 * time.Millisecond
)

// promptLeaveWait is how long input waits for an answered prompt to finish
// leaving, and promptAnswerWait how long an answer waits to see that it took.
// promptBetweenWait is the part of either spent on a screen that shows neither
// a prompt nor an app, which some system sheets never stop doing. Variables so
// tests need not wait them out.
var (
	promptLeaveWait  = 1500 * time.Millisecond
	promptAnswerWait = 3 * time.Second

	promptBetweenWait = time.Second

	// promptFollowWait is how long an answer of "continue" waits for the prompt
	// it leads to. iOS shows the app for about a second in between.
	promptFollowWait = 3 * time.Second
)

// promptBook gives each target's prompt its ID, remembers when it was
// answered, and lets one caller at a time answer on a target. The zero value
// is ready to use.
type promptBook struct {
	mu    sync.Mutex
	up    map[string]promptState
	turns map[string]chan struct{}
	// Keep the last chain of rule answers so a named tap waiting its
	// turn gets promptGone even when another prompt is already up.
	ruleAnswers map[string][]string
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

func (b *promptBook) answeredByRule(targetID, id string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ruleAnswers == nil {
		b.ruleAnswers = map[string][]string{}
	}
	ids := append(b.ruleAnswers[targetID], id)
	b.ruleAnswers[targetID] = ids[max(0, len(ids)-maxRuleAnswers):]
}

func (b *promptBook) wasRuleAnswer(targetID, id string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Contains(b.ruleAnswers[targetID], id)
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
	if !ok || !readsPrompts(t) {
		return nil
	}
	p := pr.PromptIn(ctx, ui)
	s.recordPrompt(t, p)
	return p
}

// readsPrompts reports whether loupe looks for permission prompts on t. An
// iPhone's are not read yet.
func readsPrompts(t target.Target) bool {
	switch t.Kind() {
	case target.KindSimulator, target.KindEmulator, target.KindDevice:
		return true
	}
	return false
}

func physicalTarget(t target.Target) bool {
	return t.Kind() == target.KindDevice || t.Kind() == target.KindIOSDevice
}

func (s *Server) recordPrompt(t target.Target, p *target.Prompt) {
	s.prompts.see(t.ID(), p)
	if p != nil {
		p.AnsweredBy, p.RuleChoice = s.policyFor(t.ID()).decision(t.ID(), physicalTarget(t), p)
	}
	s.desk.saw(t.ID(), p)
}

// lookForPrompt reads t's screen for a prompt and gives it its ID.
func (s *Server) lookForPrompt(ctx context.Context, t target.Target, pr target.Prompter) (*target.Prompt, error) {
	p, err := pr.FindPrompt(ctx)
	if err != nil {
		return nil, err
	}
	s.recordPrompt(t, p)
	return p, nil
}

// promptGated are the actions a permission prompt swallows. A launch, a
// terminate and an openURL work whatever is on the screen, and rotating under
// a prompt is a thing to test.
var promptGated = map[string]bool{
	"tap": true, "swipe": true, "pinch": true, "longPress": true,
	"text": true, "key": true, "button": true, "drop": true,
}

// promptGate checks agent input on the owning Mac. Only an agent-owned
// prompt lets a named tap through. foundOn identifies the prompt in the
// tree where match or expect found the node, empty for the app. The caller
// holds the turn until done for a named tap. A rule answers in that same
// turn and never reuses a point found on the prompt.
func (s *Server) promptGate(w http.ResponseWriter, r *http.Request, t target.Target, req InputRequest, c inputCaller, matched *target.Node, foundOn string) (done func(), ok bool) {
	done = func() {}
	pr, prompts := t.(target.Prompter)
	if !prompts || !readsPrompts(t) || c.viewer != 0 || c.person || !promptGated[req.Action] {
		return done, true
	}
	named := req.Action == "tap" && (req.Match != nil || req.Expect != nil)
	// Hold the turn through a named tap. For other input the turn ends
	// once any rule answers have settled.
	release, err := s.prompts.turn(r.Context(), t.ID())
	if err != nil {
		return done, false
	}
	defer func() {
		if !ok || !named {
			release()
		}
	}()
	if named {
		done = release
	}
	ctx, cancel := context.WithTimeout(r.Context(), promptCheckTimeout)
	defer cancel()
	p, err := s.lookForPrompt(ctx, t, pr)
	if (p != nil || errors.Is(err, target.ErrScreenBetween)) && s.prompts.leaving(t.ID(), time.Now()) {
		p, err = s.promptAfter(ctx, t, pr, p, promptLeaveWait)
	}
	if foundOn != "" && (p == nil || p.ID != foundOn && s.prompts.wasRuleAnswer(t.ID(), foundOn)) {
		s.refuseGone(w, r, t, req.Action, c, foundOn)
		return done, false
	}
	if err != nil && physicalTarget(t) {
		s.refuseUnchecked(w, r, t, req.Action, c, err)
		return done, false
	}
	if err != nil || p == nil {
		return done, true
	}
	if p.AnsweredBy == "rule" {
		if foundOn != "" && foundOn != p.ID {
			s.refuseGone(w, r, t, req.Action, c, foundOn)
			return done, false
		}
		return done, s.applyPromptRules(w, r, t, req.Action, c, p, foundOn)
	}
	if p.AnsweredBy == PromptAnsweredByAgent && named && p.ID == foundOn && namesChoice(p, req, matched) {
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
// passed without it. On a physical phone that wait running out is an error: a
// prompt loupe does not know may be up. p is nil when it is already closing.
// Any other error means the last look failed.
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
			s.recordPrompt(t, nil)
			if physicalTarget(t) {
				return nil, err
			}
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

// promptFollowing looks at t until a prompt comes up, for up to
// promptFollowWait, and returns nil when none did. The app being there, or a
// look that failed, does not end it. The last look starts after that time, so
// one that hung while the prompt came up does not hide it.
func (s *Server) promptFollowing(ctx context.Context, t target.Target, pr target.Prompter) (*target.Prompt, error) {
	deadline := time.Now().Add(promptFollowWait)
	for last := false; !last; {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(promptPollEvery):
		}
		last = !time.Now().Before(deadline)
		if p, err := s.lookForPrompt(ctx, t, pr); err == nil && p != nil {
			return p, nil
		}
	}
	return nil, ctx.Err()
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
		Error: fmt.Sprintf("the node was on prompt %s, which is gone; the requested tap was not sent", id), Code: ErrCodePromptGone,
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
	s.askPerson(t, c, p)
	writePromptBlocked(w, p, promptInstruction(p))
}

// refuseUnchecked refuses input to a physical phone whose screen could not be
// checked: it may show a prompt that is a person's to answer. Simulators and
// emulators let such input through.
func (s *Server) refuseUnchecked(w http.ResponseWriter, r *http.Request, t target.Target, action string, c inputCaller, err error) {
	rec := map[string]any{
		"kind": "agent", "target": t.ID(), "action": action,
		"ua": r.UserAgent(), "refused": ErrCodePromptBlocked, "err": err.Error(),
	}
	c.annotate(rec)
	s.trace.Record(rec)
	s.noteRefusal(t.ID(), action, c, ErrCodePromptBlocked)
	writeJSON(w, http.StatusConflict, ErrorResponse{
		Error: fmt.Sprintf("could not check the phone for a permission prompt, so the input was not sent; try again, and ask a person to look at the phone if it keeps failing: %v", err),
		Code:  ErrCodePromptBlocked,
	})
}

func promptInstruction(p *target.Prompt) string {
	switch p.AnsweredBy {
	case "person":
		return describePrompt(p) + ". A person has to answer. Please do other work and check back."
	case "rule":
		return describePrompt(p) + ". A rule must answer it."
	}
	return describePrompt(p) + "; answer it first"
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

// A missed match or expect can be retried on a fresh tree once a rule
// has cleared the screen. A nil body means that retry has already happened.
func (s *Server) missedBehindPrompt(w http.ResponseWriter, r *http.Request, t target.Target, req InputRequest, body []byte, p *target.Prompt) (handled, retry bool) {
	c := s.inputCaller(r, t.ID())
	gone := req.Prompt != "" && s.prompts.wasRuleAnswer(t.ID(), req.Prompt)
	if (p == nil && !gone) || c.viewer != 0 || c.person {
		return false, false
	}
	if !s.arbitrate(w, r, t.ID(), req.Action, c) {
		return true, false
	}
	defer s.agentFailed(t.ID(), req.Action, c)
	if gone {
		s.refuseGone(w, r, t, req.Action, c, req.Prompt)
		return true, false
	}
	pt, peer := t.(*target.PeerTarget)
	if p.AnsweredBy == "rule" && body != nil && req.Prompt == "" {
		if peer {
			// Only the owner can answer and resolve the original selector.
			ctx, cancel := context.WithTimeout(target.WithPeerAs(r.Context(), s.peerInputAs(pt, c)), agentTimeout)
			defer cancel()
			status, raw, retryAfter, err := pt.Forward(ctx, http.MethodPost, "/api/input", nil, body)
			if err == nil && status != http.StatusOK {
				err = &target.PeerError{Status: status, Body: raw, RetryAfter: retryAfter}
			}
			if err != nil {
				if !writeOwnerError(w, err) {
					writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: err.Error()})
				}
			} else {
				writeJSON(w, status, json.RawMessage(raw))
			}
			return true, false
		}
		release, err := s.prompts.turn(r.Context(), t.ID())
		if err != nil {
			return true, false
		}
		defer release()
		return true, s.applyPromptRules(w, r, t, req.Action, c, p, "")
	}
	if !peer || !s.ownerRefuses(w, r, pt, req.Action, c) {
		s.refuseForPrompt(w, r, t, req.Action, c, p)
	}
	return true, false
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
func canAnswer(t target.Target) bool {
	if _, ok := t.(*target.PeerTarget); ok {
		return true
	}
	_, prompts := t.(target.Prompter)
	_, acts := t.(target.Actuator)
	return prompts && acts && readsPrompts(t)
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

func blockedAnswer(p *target.Prompt, msg string) *answerError {
	return &answerError{http.StatusConflict, ErrorResponse{Error: msg, Code: ErrCodePromptBlocked, Prompt: promptInfo(p)}}
}

// applyPromptRules runs with the turn held. A tap found on the prompt
// belongs to that prompt alone, even if its button also exists underneath.
func (s *Server) applyPromptRules(w http.ResponseWriter, r *http.Request, t target.Target, action string, c inputCaller, p *target.Prompt, foundOn string) bool {
	ctx, cancel := context.WithTimeout(r.Context(), agentTimeout)
	defer cancel()
	out, err := s.answerPrompt(ctx, t, InputRequest{Action: action, Prompt: foundOn}, c, p)
	if out.tapped {
		s.inputs.touch(t.ID(), time.Now())
	}
	if err != nil {
		var ae *answerError
		if errors.As(err, &ae) && ae.resp.Prompt != nil {
			writeJSON(w, ae.status, ae.resp)
		} else {
			writePromptBlocked(w, p, err.Error())
		}
		return false
	}
	if foundOn != "" {
		s.refuseGone(w, r, t, action, c, foundOn)
		return false
	}
	// A person may have taken over while the prompts closed.
	return s.arbitrate(w, r, t.ID(), action, c)
}

// answerPrompt takes a turn for an explicit answer. For an automatic
// answer the caller already holds it and passes the prompt it saw. Each
// tap needs a fresh read with the same ID and a still applicable choice.
func (s *Server) answerPrompt(ctx context.Context, t target.Target, req InputRequest, c inputCaller, seen *target.Prompt) (promptAnswer, error) {
	var out promptAnswer
	pr, act := t.(target.Prompter), t.(target.Actuator)
	id := req.Prompt
	explicit := seen == nil
	if explicit {
		release, err := s.prompts.turn(ctx, t.ID())
		if err != nil {
			return out, err
		}
		defer release()
	} else {
		id = seen.ID
	}
	viewer := c.viewer != 0 || c.phone != ""
	for range maxRuleAnswers {
		p, err := s.lookForPrompt(ctx, t, pr)
		if p != nil && s.prompts.leaving(t.ID(), time.Now()) {
			p, err = s.promptAfter(ctx, t, pr, p, promptLeaveWait)
		}
		if seen != nil && (err != nil || p == nil) {
			return out, blockedAnswer(seen, "could not confirm the rule still applies")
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
			s.askPerson(t, c, p)
			return out, blockedAnswer(p, fmt.Sprintf("prompt %s is gone; %s", id, promptInstruction(p)))
		}
		choice := req.Choice
		switch {
		case viewer:
			// A viewer can choose any offered button, just as with a tap.
		case p.AnsweredBy == "person":
			s.askPerson(t, c, p)
			return out, blockedAnswer(p, promptInstruction(p))
		case seen != nil:
			if p.AnsweredBy != "rule" || p.RuleChoice != seen.RuleChoice {
				return out, blockedAnswer(p, promptInstruction(p))
			}
			choice = p.RuleChoice
		case p.AnsweredBy == "rule" && choice != p.RuleChoice && choice != "deny":
			msg := "the rule permits only deny"
			if p.RuleChoice != "deny" {
				msg = "the rule permits only " + p.RuleChoice + " or deny"
			}
			return out, blockedAnswer(p, msg)
		}
		ch := p.Choice(choice)
		if ch == nil {
			msg := fmt.Sprintf("prompt %s has no choice %q; it offers %s", id, choice, strings.Join(p.ChoiceNames(), ", "))
			if p.AnsweredBy == "rule" {
				return out, blockedAnswer(p, msg)
			}
			return out, &answerError{http.StatusBadRequest, ErrorResponse{Error: msg}}
		}
		s.prompts.answered(t.ID(), id, time.Now())
		err = act.Tap(ctx, ch.Center[0], ch.Center[1])
		if seen != nil {
			s.traceRuleAnswer(t.ID(), c, p, choice, err)
		}
		if err != nil {
			if p.AnsweredBy == "rule" {
				return out, blockedAnswer(p, err.Error())
			}
			return out, err
		}
		out.tapped = true
		if seen == nil {
			out.at = &ch.Center
		} else {
			s.publishAgentEvent(ctx, t, InputRequest{Action: "tap", X: ch.Center[0], Y: ch.Center[1]}, c, nil, nil)
		}
		next, err := s.promptAfter(ctx, t, pr, p, promptAnswerWait)
		if err == nil && next == nil && choice == "continue" {
			next, err = s.promptFollowing(ctx, t, pr)
		}
		if err != nil {
			err = fmt.Errorf("tapped %q, but could not see whether the prompt closed: %w", ch.Label, err)
			if p.AnsweredBy == "rule" {
				return out, blockedAnswer(p, err.Error())
			}
			return out, err
		}
		if next != nil && next.ID == id {
			return out, blockedAnswer(next, fmt.Sprintf("tapped %q, but the prompt is still up", ch.Label))
		}
		if seen != nil {
			s.prompts.answeredByRule(t.ID(), id)
		}
		if next == nil || (!explicit && req.Prompt != "") {
			return out, nil
		}
		if viewer || next.AnsweredBy != "rule" {
			s.askPerson(t, c, next)
			if !explicit {
				return out, blockedAnswer(next, promptInstruction(next))
			}
			out.next = promptInfo(next)
			return out, nil
		}
		seen, id = next, next.ID
	}
	return out, blockedAnswer(seen, "four prompts answered; another permission prompt is up")
}

// traceRuleAnswer records an answer a rule gave. The input that set it off has
// a record of its own.
func (s *Server) traceRuleAnswer(targetID string, c inputCaller, p *target.Prompt, choice string, err error) {
	rec := map[string]any{
		"kind": "agent", "target": targetID, "action": "answer", "answeredBy": "rule",
		"prompt": p.ID, "permission": p.Permission, "choice": choice,
	}
	c.annotate(rec)
	if err != nil {
		rec["err"] = err.Error()
	}
	s.trace.Record(rec)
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
