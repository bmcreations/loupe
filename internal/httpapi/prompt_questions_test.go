package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/pairing"
	"github.com/bmcreations/loupe/internal/target"
)

// deskServer is a Mac with one simulator, a policy file and a paired phone.
type deskServer struct {
	*Server
	t     *testing.T
	ft    *fakePromptTarget
	file  string
	phone string
}

func newDesk(t *testing.T, policy string, prompts ...string) *deskServer {
	t.Helper()
	recheck := promptRecheck
	promptRecheck = 20 * time.Millisecond
	t.Cleanup(func() { promptRecheck = recheck })
	s, ft := promptServer(t, prompts...)
	s.claims = newClaimBook(nil)
	s.token = "secret"
	d := &deskServer{Server: s, t: t, ft: ft, file: policyFile(t, s, policy)}
	_, d.phone = hardwarePair(t, s, pairing.KindBearer)
	return d
}

func deskCall(h http.Handler, method, path, body, token string, hdr ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

var asClaude = []string{HeaderAgent, "claude", HeaderSession, "s1"}

func (d *deskServer) agent(method, path, body string, want int) *httptest.ResponseRecorder {
	d.t.Helper()
	w := deskCall(d.Handler(), method, path, body, "secret", asClaude...)
	if w.Code != want {
		d.t.Fatalf("agent %s %s %s: got %d %s, want %d", method, path, body, w.Code, w.Body, want)
	}
	return w
}

func (d *deskServer) person(method, path, body string, want int) *httptest.ResponseRecorder {
	d.t.Helper()
	w := deskCall(d.Handler(), method, path, body, d.phone)
	if w.Code != want {
		d.t.Fatalf("phone %s %s %s: got %d %s, want %d", method, path, body, w.Code, w.Body, want)
	}
	return w
}

func (d *deskServer) claim()   { d.t.Helper(); d.agent("POST", "/api/claims?target=sim1", "", 200) }
func (d *deskServer) release() { d.t.Helper(); d.agent("DELETE", "/api/claims?target=sim1", "", 204) }

func (d *deskServer) questions() []PromptQuestion {
	d.t.Helper()
	return decode[PromptQuestionsResponse](d.t, d.person("GET", "/api/prompts/questions", "", 200)).Questions
}

func (d *deskServer) waiting() PromptQuestion {
	d.t.Helper()
	qs := d.questions()
	if len(qs) != 1 {
		d.t.Fatalf("questions: %+v, want one", qs)
	}
	return qs[0]
}

const (
	deskPolicy = "/api/prompts/policy?target=sim1"
	deskAnswer = "/api/prompts/answer?target=sim1"
	askFull    = `{"mode":"full","reason":"testing sign up"}`
)

// ask files a policy request as the agent and returns it.
func (d *deskServer) ask(body string) PolicyRequest {
	d.t.Helper()
	p := decode[PromptPolicy](d.t, d.agent("PUT", deskPolicy, body, 202))
	if p.Request == nil {
		d.t.Fatal("202 without a request")
	}
	return *p.Request
}

func (d *deskServer) policy() PromptPolicy {
	d.t.Helper()
	return decode[PromptPolicy](d.t, d.agent("GET", deskPolicy, "", 200))
}

func requestAnswer(id, choice string) string {
	b, _ := json.Marshal(PromptAnswerRequest{Request: id, Choice: choice})
	return string(b)
}

func answerPromptBody(id, choice string, always bool) string {
	b, _ := json.Marshal(PromptAnswerRequest{Prompt: id, Choice: choice, Always: always})
	return string(b)
}

func TestPromptQuestionLifecycle(t *testing.T) {
	d := newDesk(t, `{"mode":"ask"}`, "Contacts?")
	if qs := d.questions(); len(qs) != 0 {
		t.Fatalf("a prompt no agent met is a question: %+v", qs)
	}
	p := blocked(t, agentInput(d.Server, `{"action":"tap","x":1,"y":1}`))
	q := d.waiting()
	if q.Target != "sim1" || q.Agent != "claude" || q.Prompt == nil || q.Prompt.ID != p.ID || q.Request != nil || !q.CanAnswer {
		t.Fatalf("question: %+v", q)
	}
	d.ft.show("Location?")
	eventually(t, "the next prompt replaces it", func() bool {
		qs := d.questions()
		return len(qs) == 1 && qs[0].Prompt.ID != p.ID && qs[0].Agent == "claude"
	})
	d.ft.show()
	eventually(t, "answered on the device", func() bool { return len(d.questions()) == 0 })
	eventually(t, "the desk forgets the device", func() bool {
		d.desk.lock()
		defer d.desk.mu.Unlock()
		return len(d.desk.looked) == 0 && len(d.desk.looking) == 0
	})
}

func TestPromptQuestionOnlyForAPerson(t *testing.T) {
	d := newDesk(t, `{"mode":"auto"}`, "Contacts?")
	blocked(t, agentInput(d.Server, `{"action":"tap","x":1,"y":1}`))
	if qs := d.questions(); len(qs) != 0 {
		t.Fatalf("the agent answers this one itself: %+v", qs)
	}
}

func TestPromptAnswerFromPhone(t *testing.T) {
	d := newDesk(t, `{"mode":"ask"}`, "Contacts?")
	d.claim()
	p := blocked(t, agentInput(d.Server, `{"action":"tap","x":1,"y":1}`))
	if w := agentInput(d.Server, answerBody(p.ID, "allow")); w.Code != http.StatusConflict {
		t.Fatalf("agent answered: %d %s", w.Code, w.Body)
	}
	got := decode[PromptAnswerResponse](t, d.person("POST", deskAnswer, answerPromptBody(p.ID, "allow", false), 200))
	if !got.OK || got.RuleSaved || got.RuleError != "" {
		t.Fatalf("answer: %+v", got)
	}
	if taps := d.ft.tapped(); len(taps) != 1 || taps[0] != allowAt {
		t.Fatalf("taps: %v", taps)
	}
	if qs := d.questions(); len(qs) != 0 {
		t.Fatalf("still waiting: %+v", qs)
	}
	if w := agentInput(d.Server, `{"action":"tap","x":1,"y":1}`); w.Code != http.StatusOK {
		t.Fatalf("agent cannot carry on: %d %s", w.Code, w.Body)
	}
}

// Everything that is not a paired phone in a person's hand is turned away
// before anything is tapped or stored.
func TestPromptAnswerRefusesOthers(t *testing.T) {
	d := newDesk(t, `{"mode":"ask"}`, "Contacts?")
	d.claim()
	p := blocked(t, agentInput(d.Server, `{"action":"tap","x":1,"y":1}`))
	req := d.ask(askFull)
	_, peer := hardwarePair(t, d.Server, pairing.KindPeer)
	mint := func(m pairing.MintRequest) string {
		t.Helper()
		_, code, err := d.pairing.Mint(m)
		if err != nil {
			t.Fatal(err)
		}
		_, tok, _, err := d.pairing.Redeem(code, pairing.RedeemRequest{Kind: pairing.KindBearer})
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	w := deskCall(d.Handler(), "POST", "/api/shares", `{"target":"sim1","agent":true}`, "secret")
	if w.Code != 201 {
		t.Fatalf("share: %d %s", w.Code, w.Body)
	}
	share := decode[ShareResponse](t, w)
	for name, c := range map[string]struct {
		token string
		hdr   []string
	}{
		"server token":            {"secret", nil},
		"agent":                   {"secret", asClaude},
		"share":                   {share.AgentToken, nil},
		"agent session":           {mint(pairing.MintRequest{Agent: true}), nil},
		"peer":                    {peer, nil},
		"peer hop":                {peer, []string{HeaderPeerHop, "1"}},
		"peer naming a phone":     {peer, []string{HeaderPeerHop, "1", headerHandset, "0011223344556677"}},
		"phone token from a page": {d.phone, []string{"Origin", "http://example.com"}},
		"no session":              {"nope", nil},
	} {
		for _, body := range []string{answerPromptBody(p.ID, "allow", true), requestAnswer(req.ID, "always")} {
			if w := deskCall(d.Handler(), "POST", deskAnswer, body, c.token, c.hdr...); w.Code != 403 && w.Code != 401 {
				t.Errorf("%s: %s got %d %s", name, body, w.Code, w.Body)
			}
		}
		if name == "peer naming a phone" {
			continue // the one caller the relay path is for
		}
		hdr := append([]string{headerHandset, "0011223344556677"}, c.hdr...)
		for _, m := range [][2]string{{"POST", requestAnswer(req.ID, "always")}, {"PUT", `{"mode":"full"}`}} {
			w := deskCall(d.Handler(), m[0], relayPromptPath+"?target=sim1", m[1], c.token, hdr...)
			if name == "peer hop" {
				continue // now it names a phone
			}
			if w.Code != 403 && w.Code != 401 {
				t.Errorf("%s relay %s: got %d %s", name, m[0], w.Code, w.Body)
			}
		}
	}
	if taps := d.ft.tapped(); len(taps) != 0 {
		t.Fatalf("tapped: %v", taps)
	}
}

func TestPromptQuestionsSayWhoCanAnswer(t *testing.T) {
	d := newDesk(t, `{"mode":"ask"}`, "Contacts?")
	blocked(t, agentInput(d.Server, `{"action":"tap","x":1,"y":1}`))
	got := decode[PromptQuestionsResponse](t, d.agent("GET", "/api/prompts/questions", "", 200)).Questions
	if len(got) != 1 || got[0].CanAnswer {
		t.Fatalf("the server token's list: %+v", got)
	}
}

func TestPromptAnswerAlways(t *testing.T) {
	for _, c := range []struct {
		choice, rule string
		at           [2]int
	}{{"allow", "allow", allowAt}, {"deny", "deny", denyAt}} {
		t.Run(c.choice, func(t *testing.T) {
			d := newDesk(t, `{"mode":"ask"}`, "Contacts?")
			p := blocked(t, agentInput(d.Server, `{"action":"tap","x":1,"y":1}`))
			got := decode[PromptAnswerResponse](t, d.person("POST", deskAnswer, answerPromptBody(p.ID, c.choice, true), 200))
			if !got.OK || !got.RuleSaved {
				t.Fatalf("answer: %+v", got)
			}
			file := d.readPromptPolicy()
			if file.Targets["sim1"].Rules["contacts"] != c.rule || len(file.Rules) != 0 {
				t.Fatalf("file: %+v", file)
			}
			if taps := d.ft.tapped(); len(taps) != 1 || taps[0] != c.at {
				t.Fatalf("taps: %v", taps)
			}
		})
	}
}

func TestPromptAnswerAlwaysOnUnknownPermission(t *testing.T) {
	d := newDesk(t, `{"mode":"ask"}`, "Unknown?")
	p := blocked(t, agentInput(d.Server, `{"action":"tap","x":1,"y":1}`))
	d.person("POST", deskAnswer, answerPromptBody(p.ID, "allow", true), 400)
	if len(d.ft.tapped()) != 0 {
		t.Fatal("tapped an answer it refused")
	}
	d.person("POST", deskAnswer, answerPromptBody(p.ID, "allow", false), 200)
}

func TestPromptAnswerAlwaysReportsAnUnsavedRule(t *testing.T) {
	d := newDesk(t, `{"mode":"ask"}`, "Contacts?")
	p := blocked(t, agentInput(d.Server, `{"action":"tap","x":1,"y":1}`))
	editPolicy(t, d.file, `{`)
	got := decode[PromptAnswerResponse](t, d.person("POST", deskAnswer, answerPromptBody(p.ID, "allow", true), 200))
	if !got.OK || got.RuleSaved || got.RuleError == "" {
		t.Fatalf("answer: %+v", got)
	}
}

func TestPromptAnswerStrictBody(t *testing.T) {
	d := newDesk(t, `{"mode":"ask"}`, "Contacts?")
	for _, body := range []string{
		`{}`, `{"choice":"allow"}`, `{"prompt":"p"}`, `{"prompt":"p","request":"r","choice":"allow"}`,
		`{"request":"r","choice":"always","always":true}`, `{"prompt":"p","choice":"allow","extra":1}`, `[`,
	} {
		d.person("POST", deskAnswer, body, 400)
	}
	d.claim()
	req := d.ask(askFull)
	d.person("POST", deskAnswer, requestAnswer(req.ID, "allow"), 400)
	d.person("POST", deskAnswer, requestAnswer("r_00000000", "grant"), 409)
}

func TestPolicyRequestNeedsClaimAndReason(t *testing.T) {
	d := newDesk(t, `{"mode":"ask"}`)
	if e := errBody(t, d.agent("PUT", deskPolicy, `{"mode":"full"}`, 403)); e.Code != ErrCodePromptPolicyLoosening || !strings.Contains(e.Error, "reason") {
		t.Fatalf("no reason: %+v", e)
	}
	d.agent("PUT", deskPolicy, askFull, 409)
	d.agent("PUT", "/api/prompts/policy", askFull, 403)
	for _, reason := range []string{strings.Repeat("x", policyReasonMax+1), "two\nlines", " padded", "right\u202eto left"} {
		b, _ := json.Marshal(PromptPolicyUpdate{Mode: "full", Reason: reason})
		d.agent("PUT", deskPolicy, string(b), 400)
	}
	deskCall(d.Handler(), "POST", "/api/claims?target=sim1", "", "secret", HeaderAgent, "codex", HeaderSession, "s2")
	if e := errBody(t, d.agent("PUT", deskPolicy, askFull, 409)); e.Code == "" {
		t.Fatalf("held by another: %+v", e)
	}
	if qs := d.questions(); len(qs) != 0 {
		t.Fatalf("filed anyway: %+v", qs)
	}
}

// On a simulator auto already lets the agent answer everything full would, so
// there is nothing to bother a person with.
func TestPolicyRequestAlreadyCovered(t *testing.T) {
	d := newDesk(t, "")
	d.claim()
	if p := decode[PromptPolicy](t, d.agent("PUT", deskPolicy, askFull, 200)); p.Mode != "auto" || p.Request != nil {
		t.Fatalf("policy: %+v", p)
	}
	if qs := d.questions(); len(qs) != 0 {
		t.Fatalf("asked: %+v", qs)
	}
}

func TestPolicyRequestUntilRelease(t *testing.T) {
	d := newDesk(t, `{"mode":"ask"}`)
	d.claim()
	req := d.ask(askFull)
	if req.State != RequestWaiting || req.Reason != "testing sign up" || req.Mode != "full" || req.Note == "" {
		t.Fatalf("request: %+v", req)
	}
	if p := d.policy(); p.Mode != "ask" || p.Request == nil {
		t.Fatalf("changed before an answer: %+v", p)
	}
	if again := d.ask(askFull); again.ID != req.ID {
		t.Fatal("asking twice made two requests")
	}
	q := d.waiting()
	if q.Request == nil || q.Request.ID != req.ID || q.Prompt != nil || !q.CanAnswer || q.Agent != "claude" {
		t.Fatalf("question: %+v", q)
	}
	d.person("POST", deskAnswer, requestAnswer(req.ID, "grant"), 200)
	if p := d.policy(); p.Mode != "full" || p.Request.State != RequestGranted {
		t.Fatalf("granted: %+v", p)
	}
	if file := d.readPromptPolicy(); file.Mode != "ask" || len(file.Targets) != 0 {
		t.Fatalf("a grant reached the file: %+v", file)
	}
	d.agent("PUT", deskPolicy, `{"mode":"full"}`, 200)
	d.person("POST", deskAnswer, requestAnswer(req.ID, "always"), 409)

	d.release()
	if p := d.policy(); p.Mode != "ask" || p.Request != nil {
		t.Fatalf("outlived the claim: %+v", p)
	}
	d.claim()
	if p := d.policy(); p.Mode != "ask" || p.Request != nil {
		t.Fatalf("came back with the next claim: %+v", p)
	}
}

func TestPolicyRequestAlways(t *testing.T) {
	d := newDesk(t, `{"mode":"ask"}`)
	d.claim()
	req := d.ask(`{"permission":"camera","rule":"allow","reason":"scan a code"}`)
	d.person("POST", deskAnswer, requestAnswer(req.ID, "always"), 200)
	d.release()
	if p := d.policy(); p.Rules["camera"] != "allow" || p.Mode != "ask" {
		t.Fatalf("after release: %+v", p)
	}
	if file := d.readPromptPolicy(); len(file.Rules) != 0 || file.Targets["sim1"].Rules["camera"] != "allow" {
		t.Fatalf("file: %+v", file)
	}
}

func TestPolicyRequestAlwaysThatCannotBeSaved(t *testing.T) {
	d := newDesk(t, `{"mode":"ask"}`)
	d.claim()
	req := d.ask(askFull)
	editPolicy(t, d.file, `{`)
	d.person("POST", deskAnswer, requestAnswer(req.ID, "always"), 500)
	editPolicy(t, d.file, `{"mode":"ask"}`)
	if p := d.policy(); p.Mode != "ask" || p.Request.State != RequestWaiting {
		t.Fatalf("after a failed save: %+v", p)
	}
	d.person("POST", deskAnswer, requestAnswer(req.ID, "always"), 200)
}

// Nobody hears "saved" before the file has the change, and no second answer
// lands while it is being written.
func TestPolicyRequestAlwaysWaitsForTheFile(t *testing.T) {
	d := newDesk(t, `{"mode":"ask"}`)
	d.claim()
	req := d.ask(askFull)
	unlock, err := d.lockPolicy()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan int, 1)
	go func() {
		done <- deskCall(d.Handler(), "POST", deskAnswer, requestAnswer(req.ID, "always"), d.phone).Code
	}()
	eventually(t, "the save starts", func() bool {
		d.desk.lock()
		defer d.desk.mu.Unlock()
		return d.desk.asks["sim1"].saving == req.ID
	})
	if p := d.policy(); p.Mode != "ask" || p.Request.State != RequestWaiting {
		t.Errorf("before the write: %+v", p)
	}
	d.person("POST", deskAnswer, requestAnswer(req.ID, "deny"), 409)
	unlock()
	if code := <-done; code != 200 {
		t.Fatalf("always: %d", code)
	}
	if p := d.policy(); p.Mode != "full" || p.Request.State != RequestSaved {
		t.Fatalf("after the write: %+v", p)
	}
}

func TestPolicyRequestDenied(t *testing.T) {
	d := newDesk(t, `{"mode":"ask"}`)
	d.claim()
	req := d.ask(askFull)
	d.person("POST", deskAnswer, requestAnswer(req.ID, "deny"), 200)
	if p := d.policy(); p.Mode != "ask" || p.Request.State != RequestDenied {
		t.Fatalf("denied: %+v", p)
	}
	d.agent("PUT", deskPolicy, `{"mode":"full","reason":"please"}`, 403)
	if qs := d.questions(); len(qs) != 0 {
		t.Fatalf("asked again: %+v", qs)
	}
	d.ask(`{"permission":"camera","rule":"allow","reason":"scan a code"}`)
}

// A tap meant for one request cannot approve the one that replaced it.
func TestPolicyRequestReplaced(t *testing.T) {
	d := newDesk(t, `{"mode":"ask"}`)
	d.claim()
	first := d.ask(`{"permission":"camera","rule":"allow","reason":"scan a code"}`)
	second := d.ask(askFull)
	if first.ID == second.ID {
		t.Fatal("same ID")
	}
	if e := errBody(t, d.person("POST", deskAnswer, requestAnswer(first.ID, "grant"), 409)); e.Code != ErrCodeRequestGone {
		t.Fatalf("%+v", e)
	}
	if p := d.policy(); p.Mode != "ask" || len(p.Rules) != 0 {
		t.Fatalf("policy: %+v", p)
	}
}

func TestPolicyRequestGoesWithTheClaim(t *testing.T) {
	d := newDesk(t, `{"mode":"ask"}`)
	d.claim()
	req := d.ask(askFull)
	d.release()
	if qs := d.questions(); len(qs) != 0 {
		t.Fatalf("still waiting: %+v", qs)
	}
	d.claim()
	d.person("POST", deskAnswer, requestAnswer(req.ID, "always"), 409)
	if file := d.readPromptPolicy(); len(file.Targets) != 0 {
		t.Fatalf("stored: %+v", file)
	}
}

// A grant to one agent is not something another may build on.
func TestPolicyGrantDoesNotReachTheFile(t *testing.T) {
	d := newDesk(t, `{"mode":"ask"}`)
	d.claim()
	d.person("POST", deskAnswer, requestAnswer(d.ask(askFull).ID, "grant"), 200)
	d.agent("PUT", deskPolicy, `{"permission":"camera","rule":"agent"}`, 200)
	if file := d.readPromptPolicy(); file.Mode != "ask" || len(file.Targets) != 0 {
		t.Fatalf("file: %+v", file)
	}
	w := deskCall(d.Handler(), "PUT", deskPolicy, `{"mode":"full"}`, "secret", HeaderAgent, "codex", HeaderSession, "s2")
	if w.Code != 403 {
		t.Fatalf("another agent: %d %s", w.Code, w.Body)
	}
	d.agent("PUT", deskPolicy, `{"mode":"ask"}`, 200)
	if p := d.policy(); p.Mode != "ask" {
		t.Fatalf("tightening did not end the grant: %+v", p)
	}
}

func TestPolicyRequestOnPhysicalPhone(t *testing.T) {
	d := newDesk(t, `{"mode":"full"}`)
	d.ft.kind = target.KindDevice
	d.claim()
	if p := d.policy(); p.Mode != "ask" {
		t.Fatalf("the default reached a phone: %+v", p)
	}
	req := d.ask(askFull)
	d.person("POST", deskAnswer, requestAnswer(req.ID, "grant"), 200)
	if p := d.policy(); p.Mode != "full" {
		t.Fatalf("granted: %+v", p)
	}
	d.release()
	if p := d.policy(); p.Mode != "ask" {
		t.Fatalf("after release: %+v", p)
	}
}

func TestPolicyLoosenedFromPhone(t *testing.T) {
	d := newDesk(t, `{"mode":"ask"}`)
	d.person("PUT", deskPolicy, `{"mode":"full"}`, 200)
	d.person("PUT", "/api/prompts/policy", `{"mode":"auto"}`, 200)
	if file := d.readPromptPolicy(); file.Mode != "auto" || file.Targets["sim1"].Mode != "full" {
		t.Fatalf("file: %+v", file)
	}
}

func TestPromptQuestionsLongPoll(t *testing.T) {
	d := newDesk(t, `{"mode":"ask"}`)
	d.claim()
	first := decode[PromptQuestionsResponse](t, d.person("GET", "/api/prompts/questions", "", 200))
	after := "/api/prompts/questions?after=" + strconv.FormatInt(first.Seq, 10)
	if got := decode[PromptQuestionsResponse](t, d.person("GET", after+"&wait=50ms", "", 200)); got.Seq != first.Seq || got.Questions == nil {
		t.Fatalf("nothing changed: %+v", got)
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- deskCall(d.Handler(), "GET", after+"&wait=5s", "", d.phone) }()
	time.Sleep(50 * time.Millisecond)
	d.ask(askFull)
	select {
	case w := <-done:
		if got := decode[PromptQuestionsResponse](t, w); got.Seq <= first.Seq || len(got.Questions) != 1 {
			t.Fatalf("woke with %+v", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("did not wake")
	}
	d.person("GET", "/api/prompts/questions?after=x", "", 400)
}

func TestPromptQuestionsAcrossMacs(t *testing.T) {
	recheck, retry := promptRecheck, promptPeerRetry
	promptRecheck, promptPeerRetry = 20*time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { promptRecheck, promptPeerRetry = recheck, retry })
	_, ft := promptServer(t, "Contacts?")
	o := startQUICOwner(t, serveReal)
	o.mgr.Register(ft)
	o.SetPromptPolicyPath(filepath.Join(t.TempDir(), "prompt-policy.json"))
	editPolicy(t, o.promptPolicyPath, `{"mode":"ask"}`)
	_, peerToken := hardwarePair(t, o.Server, pairing.KindPeer)
	h := quicHub(t)
	if w := h.add(t, "mini", o.url, peerToken); w.Code != 201 {
		t.Fatal(w.Code, w.Body)
	}
	const id = "mini/sim1"
	eventually(t, "listed", func() bool { return find(h.targets(t, ""), id) != nil })
	h.token = "local-test"
	_, phone := hardwarePair(t, h.Server, pairing.KindBearer)

	call := func(token, method, path, body string, want int, hdr ...string) *httptest.ResponseRecorder {
		t.Helper()
		w := deskCall(h.h, method, path, body, token, hdr...)
		if w.Code != want {
			t.Fatalf("%s %s %s: got %d %s, want %d", method, path, body, w.Code, w.Body, want)
		}
		return w
	}
	const policy, answer = "/api/prompts/policy?target=" + id, "/api/prompts/answer?target=" + id
	call("local-test", "POST", "/api/claims?target="+id, "", 200, asClaude...)
	p := blocked(t, call("local-test", "POST", "/api/input?target="+id, `{"action":"tap","x":1,"y":1}`, 409, asClaude...))
	req := decode[PromptPolicy](t, call("local-test", "PUT", policy, `{"permission":"camera","rule":"allow","reason":"scan"}`, 202, asClaude...)).Request

	list := func(token string) []PromptQuestion {
		t.Helper()
		return decode[PromptQuestionsResponse](t, call(token, "GET", "/api/prompts/questions", "", 200)).Questions
	}
	qs := list(phone)
	if len(qs) != 2 {
		t.Fatalf("questions: %+v", qs)
	}
	for _, q := range qs {
		if q.Target != id || q.Server != "mini" || !q.CanAnswer {
			t.Fatalf("question: %+v", q)
		}
	}
	for _, q := range list("local-test") {
		if q.CanAnswer {
			t.Fatal("the hub's own token can answer")
		}
	}
	call("local-test", "POST", answer, answerPromptBody(p.ID, "allow", false), 403)
	call("local-test", "PUT", policy, `{"mode":"full"}`, 403)
	call(phone, "POST", answer, answerPromptBody(p.ID, "allow", true), 200)
	call(phone, "POST", answer, requestAnswer(req.ID, "grant"), 200)
	if taps := ft.tapped(); len(taps) != 1 || taps[0] != allowAt {
		t.Fatalf("taps: %v", taps)
	}
	got := decode[PromptPolicy](t, call("local-test", "GET", policy, "", 200, asClaude...))
	if got.Rules["contacts"] != "allow" || got.Rules["camera"] != "allow" {
		t.Fatalf("policy: %+v", got)
	}
	call(phone, "PUT", policy, `{"mode":"full"}`, 200)
	if file := o.readPromptPolicy(); file.Targets["sim1"].Mode != "full" || file.Targets["sim1"].Rules["camera"] != "" {
		t.Fatalf("owner's file: %+v", file)
	}

	// A waiting phone hears about a change on the other Mac.
	first := decode[PromptQuestionsResponse](t, call(phone, "GET", "/api/prompts/questions", "", 200))
	if len(first.Questions) != 0 {
		t.Fatalf("left over: %+v", first.Questions)
	}
	call(phone, "PUT", policy, `{"mode":"ask"}`, 200)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- deskCall(h.h, "GET", "/api/prompts/questions?wait=8s&after="+strconv.FormatInt(first.Seq, 10), "", phone)
	}()
	time.Sleep(100 * time.Millisecond)
	call("local-test", "PUT", policy, `{"mode":"full","reason":"again"}`, 202, asClaude...)
	select {
	case w := <-done:
		if got := decode[PromptQuestionsResponse](t, w); len(got.Questions) != 1 || got.Questions[0].Target != id {
			t.Fatalf("woke with %+v", got)
		}
	case <-time.After(9 * time.Second):
		t.Fatal("did not wake")
	}
	// Let the hub's next wait on the owner end, or its server cannot close.
	o.desk.lock()
	o.desk.bump()
	o.desk.mu.Unlock()
}
