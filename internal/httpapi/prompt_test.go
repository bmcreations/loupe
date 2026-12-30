package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// fakePromptTarget is a simulator whose app has one button, "Go", and whose
// prompts cover it. Each prompt is a title; its buttons are always the same
// two. A tap on a button takes the first prompt off, unless stuck, and leaves
// the screen between a prompt and an app for closing.
type fakePromptTarget struct {
	id   string
	kind target.Kind

	mu      sync.Mutex
	prompts []string
	stuck   bool
	closing time.Duration
	between time.Time
	findErr error
	looks   int
	taps    [][2]int
	texts   []string
	// app is who asks, "Spike" when empty. noApp is a look that cannot tell.
	app   string
	noApp bool
	// appButton is the app's button, "Go" at goAt when nil. onFind runs before
	// each look for a prompt, and onTap before each tap.
	appButton     *target.Node
	onFind, onTap func()
}

var (
	allowAt = [2]int{100, 510}
	denyAt  = [2]int{100, 610}
	goAt    = [2]int{100, 110}
)

func (f *fakePromptTarget) ID() string { return f.id }
func (f *fakePromptTarget) Kind() target.Kind {
	if f.kind == "" {
		return target.KindSimulator
	}
	return f.kind
}
func (f *fakePromptTarget) Label() string { return f.id }
func (f *fakePromptTarget) Open(context.Context, target.Options) (target.Stream, error) {
	return &stubStream{frames: make(chan target.Frame)}, nil
}

func (f *fakePromptTarget) Tap(_ context.Context, x, y int) error {
	if f.onTap != nil {
		f.onTap()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.taps = append(f.taps, [2]int{x, y})
	if len(f.prompts) > 0 && !f.stuck && (y == allowAt[1] || y == denyAt[1]) {
		f.prompts = f.prompts[1:]
		f.between = time.Now().Add(f.closing)
	}
	return nil
}
func (f *fakePromptTarget) Swipe(context.Context, int, int, int, int, int) error { return nil }
func (f *fakePromptTarget) TypeText(_ context.Context, s string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.texts = append(f.texts, s)
	return nil
}
func (f *fakePromptTarget) LongPress(context.Context, int, int, int) error { return nil }
func (f *fakePromptTarget) PressKey(context.Context, int) error            { return nil }

func button(label string, at [2]int) *target.Node {
	return &target.Node{
		Class: "Button", Text: label, Clickable: true,
		Bounds: [4]int{0, at[1] - 10, 200, at[1] + 10}, Center: at,
	}
}

func (f *fakePromptTarget) Inspect(context.Context) (*target.UI, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	root := &target.Node{Class: "Root", Bounds: [4]int{0, 0, 200, 800}, Center: [2]int{100, 400}}
	if len(f.prompts) == 0 {
		root.Children = []*target.Node{button("Go", goAt)}
		if f.appButton != nil {
			root.Children = []*target.Node{f.appButton}
		}
	} else {
		root.Children = []*target.Node{
			{Class: "StaticText", Text: f.prompts[0], Bounds: [4]int{0, 400, 200, 450}, Center: [2]int{100, 425}},
			button("Allow it", allowAt), button("No", denyAt),
		}
	}
	return &target.UI{Width: 200, Height: 800, Root: root}, nil
}

func (f *fakePromptTarget) PromptIn(_ context.Context, ui *target.UI) *target.Prompt {
	c := ui.Root.Children
	if len(c) != 3 {
		return nil
	}
	f.mu.Lock()
	app := f.app
	if app == "" {
		app = "Spike"
	}
	if f.noApp {
		app = ""
	}
	f.mu.Unlock()
	p := &target.Prompt{App: app, Permission: "contacts", Message: c[0].Text}
	switch p.Message {
	case "Location?":
		p.Permission = "location"
	case "Unknown?":
		p.Permission = target.PromptUnknown
	}
	first := "allow"
	if p.Message == "More to ask?" {
		first = "continue"
	}
	p.AddChoice(first, c[1])
	p.AddChoice("deny", c[2])
	return p
}

func (f *fakePromptTarget) FindPrompt(ctx context.Context) (*target.Prompt, error) {
	if f.onFind != nil {
		f.onFind()
	}
	f.mu.Lock()
	f.looks++
	err := f.findErr
	if err == nil && time.Now().Before(f.between) {
		err = target.ErrScreenBetween
	}
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	ui, _ := f.Inspect(ctx)
	return f.PromptIn(ctx, ui), nil
}

func (f *fakePromptTarget) tapped() [][2]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][2]int(nil), f.taps...)
}

func (f *fakePromptTarget) show(prompts ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prompts = prompts
}

func promptServer(t *testing.T, prompts ...string) (*Server, *fakePromptTarget) {
	t.Helper()
	leave, answer, between, follow := promptLeaveWait, promptAnswerWait, promptBetweenWait, promptFollowWait
	promptLeaveWait, promptAnswerWait, promptBetweenWait = 250*time.Millisecond, 250*time.Millisecond, 200*time.Millisecond
	promptFollowWait = 600 * time.Millisecond
	t.Cleanup(func() {
		promptLeaveWait, promptAnswerWait, promptBetweenWait, promptFollowWait = leave, answer, between, follow
	})
	ft := &fakePromptTarget{id: "sim1", prompts: prompts}
	m := NewManager(target.Options{})
	m.Register(ft)
	return &Server{mgr: m}, ft
}

var promptAgent = map[string]string{HeaderAgent: "claude", HeaderSession: "s1"}

func agentInput(s *Server, body string) *httptest.ResponseRecorder {
	return postInputAs(s, "sim1", body, promptAgent)
}

func answerBody(id, choice string) string {
	b, _ := json.Marshal(map[string]string{"action": "answer", "prompt": id, "choice": choice})
	return string(b)
}

// blocked requires a 409 promptBlocked and returns the prompt it names.
func blocked(t *testing.T, rec *httptest.ResponseRecorder) *PromptInfo {
	t.Helper()
	e := errBody(t, rec)
	if rec.Code != http.StatusConflict || e.Code != ErrCodePromptBlocked || e.Prompt == nil {
		t.Fatalf("got %d %s; want 409 promptBlocked with a prompt", rec.Code, rec.Body)
	}
	return e.Prompt
}

func TestUIReportsThePromptWithAStableID(t *testing.T) {
	s, ft := promptServer(t, "Contacts?")
	read := func() *PromptInfo {
		t.Helper()
		w := httptest.NewRecorder()
		s.handleUI(w, httptest.NewRequest(http.MethodGet, "/api/ui?target=sim1", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("ui = %d %s", w.Code, w.Body)
		}
		var ui UIResponse
		if err := json.Unmarshal(w.Body.Bytes(), &ui); err != nil {
			t.Fatal(err)
		}
		return ui.Prompt
	}
	first := read()
	if first == nil {
		t.Fatal("no prompt")
	}
	want := PromptInfo{ID: first.ID, App: "Spike", Permission: "contacts", Message: "Contacts?",
		Choices: []string{"allow", "deny"}, AnsweredBy: "agent"}
	if !strings.HasPrefix(first.ID, "p_") || !reflect.DeepEqual(*first, want) {
		t.Fatalf("prompt = %+v, want %+v", *first, want)
	}
	if again := read(); again == nil || again.ID != first.ID {
		t.Errorf("second read = %+v, want the same ID %s", again, first.ID)
	}
	ft.show()
	if p := read(); p != nil {
		t.Errorf("prompt after it closed = %+v", p)
	}
	ft.show("Contacts?")
	if p := read(); p == nil || p.ID == first.ID {
		t.Errorf("the same prompt shown again = %+v, want a new ID", p)
	}
}

func TestAPromptBlocksAnAgentsInput(t *testing.T) {
	for _, body := range []string{
		`{"action":"tap","x":100,"y":110}`,
		// A bare point on a button was planned on the screen underneath.
		`{"action":"tap","x":100,"y":510}`,
		`{"action":"swipe","x":1,"y":2,"x2":3,"y2":4}`,
		`{"action":"longPress","x":1,"y":2}`,
		`{"action":"text","text":"hi"}`,
		`{"action":"key","keycode":66}`,
		`{"action":"button","button":"home"}`,
		`{"action":"tap","match":{"text":"Go"}}`,
		`{"action":"longPress","match":{"text":"Go"}}`,
		`{"action":"tap","x":100,"y":110,"expect":{"text":"Go"}}`,
	} {
		t.Run(body, func(t *testing.T) {
			s, ft := promptServer(t, "Contacts?")
			if p := blocked(t, agentInput(s, body)); p.Permission != "contacts" {
				t.Errorf("prompt = %+v", p)
			}
			if len(ft.tapped()) != 0 || len(ft.texts) != 0 {
				t.Errorf("input reached the device: taps %v, texts %v", ft.taps, ft.texts)
			}
		})
	}
}

func TestInputGoesThroughWhenNoPromptIsSeen(t *testing.T) {
	s, ft := promptServer(t)
	if rec := agentInput(s, `{"action":"tap","x":100,"y":110}`); rec.Code != http.StatusOK {
		t.Fatalf("no prompt: %d %s", rec.Code, rec.Body)
	}
	ft.show("Contacts?")
	ft.findErr = errors.New("tree read failed")
	if rec := agentInput(s, `{"action":"tap","x":100,"y":110}`); rec.Code != http.StatusOK {
		t.Fatalf("failed look: %d %s", rec.Code, rec.Body)
	}
}

func TestAPersonsTapIsNotBlockedByAPrompt(t *testing.T) {
	s, ft := promptServer(t, "Contacts?")
	sess, err := s.mgr.Acquire(t.Context(), "sim1")
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	id, _ := sess.AddViewer()
	rec := postInputAs(s, "sim1", `{"action":"tap","x":100,"y":510}`, map[string]string{HeaderViewer: strconv.FormatUint(id, 10)})
	if rec.Code != http.StatusOK || len(ft.tapped()) != 1 {
		t.Fatalf("viewer tap: %d %s, taps %v", rec.Code, rec.Body, ft.taps)
	}
	if ft.looks != 0 {
		t.Errorf("a person's tap cost %d looks", ft.looks)
	}
}

func TestATapThatNamesAPromptButtonGoesThrough(t *testing.T) {
	for _, body := range []string{
		`{"action":"tap","match":{"text":"No"}}`,
		`{"action":"tap","x":100,"y":610,"expect":{"text":"No"}}`,
	} {
		s, ft := promptServer(t, "Contacts?")
		if rec := agentInput(s, body); rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", body, rec.Code, rec.Body)
		}
		if got := ft.tapped(); !reflect.DeepEqual(got, [][2]int{denyAt}) {
			t.Errorf("%s: taps = %v", body, got)
		}
	}
}

func TestAMissedWaitCarriesThePrompt(t *testing.T) {
	s, _ := promptServer(t, "Contacts?")
	rec := agentInput(s, `{"action":"wait","match":{"text":"Go"}}`)
	e := errBody(t, rec)
	if rec.Code != http.StatusNotFound || e.Code != ErrCodeNoMatch || e.Prompt == nil {
		t.Fatalf("got %d %s; want 404 noMatch with the prompt", rec.Code, rec.Body)
	}
}

func TestAnotherAgentsClaimComesBeforeThePrompt(t *testing.T) {
	s, _ := promptServer(t, "Contacts?")
	s.claims = newClaimBook(func(map[string]any) {})
	if _, holder, err := s.claims.take("sim1", "codex", "s2", ""); holder != nil || err != nil {
		t.Fatalf("claim: %+v %v", holder, err)
	}
	for _, body := range []string{
		`{"action":"tap","x":1,"y":2}`,
		`{"action":"tap","match":{"text":"Go"}}`,
		answerBody("p_1", "allow"),
	} {
		if rec := agentInput(s, body); rec.Code != http.StatusConflict || errBody(t, rec).Code != ErrCodeClaimed {
			t.Errorf("%s: %d %s; want claimedBy", body, rec.Code, rec.Body)
		}
	}
}

func TestAnswerTapsTheChoice(t *testing.T) {
	s, ft := promptServer(t, "Contacts?")
	sess, err := s.mgr.Acquire(t.Context(), "sim1")
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	p := blocked(t, agentInput(s, `{"action":"tap","x":100,"y":110}`))
	before := len(sess.EventsAfter(0))
	rec := agentInput(s, answerBody(p.ID, "deny"))
	if rec.Code != http.StatusOK {
		t.Fatalf("answer: %d %s", rec.Code, rec.Body)
	}
	if got := ft.tapped(); !reflect.DeepEqual(got, [][2]int{denyAt}) {
		t.Fatalf("taps = %v", got)
	}
	events := sess.EventsAfter(0)[before:]
	if len(events) != 1 || events[0].Kind != "tap" || events[0].Source != "agent" {
		t.Errorf("events = %+v; want the one tap", events)
	}
	if rec := agentInput(s, `{"action":"tap","x":100,"y":110}`); rec.Code != http.StatusOK {
		t.Errorf("tap after the answer: %d %s", rec.Code, rec.Body)
	}
}

func TestAnswerReportsThePromptThatFollows(t *testing.T) {
	s, _ := promptServer(t, "Contacts?", "Location?")
	p := blocked(t, agentInput(s, `{"action":"tap","x":100,"y":110}`))
	rec := agentInput(s, answerBody(p.ID, "allow"))
	var ir InputResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &ir); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("answer: %d %s", rec.Code, rec.Body)
	}
	if ir.Prompt == nil || ir.Prompt.Message != "Location?" || ir.Prompt.ID == p.ID {
		t.Errorf("next prompt = %+v", ir.Prompt)
	}
}

// iOS shows the app for about a second between the two contacts prompts.
func TestContinueWaitsForThePromptItLeadsTo(t *testing.T) {
	for name, c := range map[string]struct {
		choice string
		after  time.Duration
		want   string
	}{
		"the second prompt comes up": {"continue", 300 * time.Millisecond, "Location?"},
		"none does":                  {"continue", time.Hour, ""},
		"another choice":             {"deny", 300 * time.Millisecond, ""},
	} {
		t.Run(name, func(t *testing.T) {
			s, ft := promptServer(t, "More to ask?")
			p := blocked(t, agentInput(s, `{"action":"tap","x":100,"y":110}`))
			var once sync.Once
			ft.onTap = func() {
				once.Do(func() {
					timer := time.AfterFunc(c.after, func() { ft.show("Location?") })
					t.Cleanup(func() { timer.Stop() })
				})
			}
			rec := agentInput(s, answerBody(p.ID, c.choice))
			var ir InputResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &ir); err != nil || rec.Code != http.StatusOK {
				t.Fatalf("answer: %d %s", rec.Code, rec.Body)
			}
			got := ""
			if ir.Prompt != nil {
				got = ir.Prompt.Message
			}
			if got != c.want {
				t.Errorf("next prompt = %q, want %q", got, c.want)
			}
			if len(ft.tapped()) != 1 {
				t.Errorf("taps = %v; want one", ft.taps)
			}
		})
	}
}

func TestALookThatHangsDoesNotHideThePromptAfterContinue(t *testing.T) {
	s, ft := promptServer(t, "More to ask?")
	p := blocked(t, agentInput(s, `{"action":"tap","x":100,"y":110}`))
	ft.onTap = func() {
		looks := 0
		ft.onFind = func() {
			switch looks++; looks {
			case 2: // the first look after the tap saw the app
				time.Sleep(promptFollowWait + 50*time.Millisecond)
			case 3:
				ft.show("Location?")
			}
		}
	}
	rec := agentInput(s, answerBody(p.ID, "continue"))
	var ir InputResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &ir); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("answer: %d %s", rec.Code, rec.Body)
	}
	if ir.Prompt == nil || ir.Prompt.Message != "Location?" {
		t.Errorf("next prompt = %+v", ir.Prompt)
	}
}

func TestAnswersThatDoNotSettleThePrompt(t *testing.T) {
	s, ft := promptServer(t, "Contacts?")
	p := blocked(t, agentInput(s, `{"action":"tap","x":100,"y":110}`))

	rec := agentInput(s, answerBody(p.ID, "allowOnce"))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "allow, deny") {
		t.Errorf("unknown choice: %d %s", rec.Code, rec.Body)
	}
	if now := blocked(t, agentInput(s, answerBody("p_old", "allow"))); now.ID != p.ID {
		t.Errorf("stale ID: prompt = %+v", now)
	}
	if len(ft.tapped()) != 0 {
		t.Fatalf("taps = %v; want none", ft.taps)
	}

	ft.stuck = true
	if now := blocked(t, agentInput(s, answerBody(p.ID, "allow"))); now.ID != p.ID {
		t.Errorf("still up: prompt = %+v", now)
	}
	if len(ft.tapped()) != 1 {
		t.Errorf("taps = %v; want one", ft.taps)
	}

	ft.show()
	rec = agentInput(s, answerBody(p.ID, "allow"))
	if rec.Code != http.StatusConflict || errBody(t, rec).Code != ErrCodePromptGone {
		t.Errorf("gone: %d %s", rec.Code, rec.Body)
	}
}

// The prompt animates out after its button is tapped, and input sent
// meanwhile waits for it instead of being refused.
func TestInputWaitsForAnAnsweredPromptToLeave(t *testing.T) {
	s, ft := promptServer(t, "Contacts?")
	ft.stuck = true
	if rec := agentInput(s, `{"action":"tap","match":{"text":"Allow it"}}`); rec.Code != http.StatusOK {
		t.Fatalf("tap: %d %s", rec.Code, rec.Body)
	}
	go func() {
		time.Sleep(50 * time.Millisecond)
		ft.show()
	}()
	if rec := agentInput(s, `{"action":"text","text":"hi"}`); rec.Code != http.StatusOK {
		t.Fatalf("text: %d %s", rec.Code, rec.Body)
	}
}

// While a prompt closes the screen shows neither it nor the app, so a match
// sent right after the answer would find nothing.
func TestAnswerWaitsForTheAppToComeBack(t *testing.T) {
	for name, act := range map[string]func(*Server, string) *httptest.ResponseRecorder{
		"answer": func(s *Server, id string) *httptest.ResponseRecorder {
			return agentInput(s, answerBody(id, "deny"))
		},
		"input after a matched tap": func(s *Server, _ string) *httptest.ResponseRecorder {
			agentInput(s, `{"action":"tap","match":{"text":"No"}}`)
			return agentInput(s, `{"action":"text","text":"hi"}`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, ft := promptServer(t, "Contacts?")
			ft.closing = 120 * time.Millisecond
			p := blocked(t, agentInput(s, `{"action":"tap","x":100,"y":110}`))
			if rec := act(s, p.ID); rec.Code != http.StatusOK {
				t.Fatalf("%d %s", rec.Code, rec.Body)
			}
			if _, err := ft.FindPrompt(t.Context()); err != nil {
				t.Errorf("returned before the app was back: %v", err)
			}
		})
	}
}

// A system screen loupe cannot read never shows an app, and an answer that
// opened one still succeeds, without holding up the input after it.
func TestAnswerDoesNotWaitForeverForTheApp(t *testing.T) {
	s, ft := promptServer(t, "Contacts?")
	ft.closing = time.Hour
	p := blocked(t, agentInput(s, `{"action":"tap","x":100,"y":110}`))
	if rec := agentInput(s, answerBody(p.ID, "allow")); rec.Code != http.StatusOK {
		t.Fatalf("answer: %d %s", rec.Code, rec.Body)
	}
	looks := ft.looks
	if rec := agentInput(s, `{"action":"tap","x":100,"y":110}`); rec.Code != http.StatusOK {
		t.Fatalf("tap: %d %s", rec.Code, rec.Body)
	}
	if ft.looks != looks+1 {
		t.Errorf("the tap looked %d times; want once", ft.looks-looks)
	}
	rec := agentInput(s, answerBody(p.ID, "allow"))
	if rec.Code != http.StatusConflict || errBody(t, rec).Code != ErrCodePromptGone {
		t.Errorf("answer again: %d %s", rec.Code, rec.Body)
	}
}

func TestAPeersPromptIsReadRefusedAndAnsweredThroughTheHub(t *testing.T) {
	_, ft := promptServer(t, "Contacts?") // for the short waits
	p := newPair(t, false)
	p.o.mgr.Register(ft)
	eventually(t, "mini/sim1 listed", func() bool { return find(p.h.targets(t, ""), "mini/sim1") != nil })
	hdr := []string{HeaderAgent, "claude", HeaderSession, "s1"}
	input := func(body string) *httptest.ResponseRecorder {
		return p.hub(http.MethodPost, "/api/input?target=mini/sim1", body, hdr...)
	}

	w := p.hub(http.MethodGet, "/api/ui?target=mini/sim1", "")
	var ui UIResponse
	if err := json.Unmarshal(w.Body.Bytes(), &ui); err != nil || ui.Prompt == nil {
		t.Fatalf("ui = %d %s", w.Code, w.Body)
	}
	if got := blocked(t, input(`{"action":"tap","x":100,"y":110}`)); !reflect.DeepEqual(got, ui.Prompt) {
		t.Errorf("refusal names %+v, ui %+v", got, ui.Prompt)
	}
	if got := blocked(t, input(`{"action":"tap","match":{"text":"Go"}}`)); got.ID != ui.Prompt.ID {
		t.Errorf("missed match names %+v", got)
	}
	if n := len(ft.tapped()); n != 0 {
		t.Fatalf("%d taps reached the device", n)
	}

	if w := input(answerBody(ui.Prompt.ID, "deny")); w.Code != http.StatusOK {
		t.Fatalf("answer = %d %s", w.Code, w.Body)
	}
	ft.show("Contacts?")
	if w := input(`{"action":"tap","match":{"text":"Allow it"}}`); w.Code != http.StatusOK {
		t.Fatalf("tap by match = %d %s", w.Code, w.Body)
	}
	if got := ft.tapped(); !reflect.DeepEqual(got, [][2]int{denyAt, allowAt}) {
		t.Errorf("taps = %v", got)
	}
}

// Two Android apps can share a display name, and so show the same prompt.
func TestAnAnswerDoesNotReachAnotherAppsIdenticalPrompt(t *testing.T) {
	s, ft := promptServer(t, "Allow Maps to access your contacts?")
	ft.app = "com.example.one"
	first := blocked(t, agentInput(s, `{"action":"tap","x":100,"y":110}`))

	ft.noApp = true
	if p := blocked(t, agentInput(s, `{"action":"tap","x":100,"y":110}`)); p.ID != first.ID {
		t.Errorf("a look that could not tell the app gave ID %s, want %s", p.ID, first.ID)
	}

	ft.noApp, ft.app = false, "com.example.two"
	now := blocked(t, agentInput(s, answerBody(first.ID, "allow")))
	if now.ID == first.ID || now.App != "com.example.two" {
		t.Errorf("prompt now = %+v, first %+v", now, first)
	}
	if n := len(ft.tapped()); n != 0 {
		t.Errorf("%d taps reached the device", n)
	}
}

// Only the first of two answers sent together may touch the device: the
// other's button is by then the next prompt's, or the app's.
func TestAnswersSentTogetherTapOnce(t *testing.T) {
	for name, second := range map[string]func(id string) string{
		"answer":  func(id string) string { return answerBody(id, "allow") },
		"matched": func(string) string { return `{"action":"tap","match":{"text":"Allow it"}}` },
		"expected": func(string) string {
			return `{"action":"tap","x":100,"y":510,"expect":{"text":"Allow it"}}`
		},
	} {
		for _, next := range [][]string{nil, {"Location?"}} {
			for _, matchedFirst := range []bool{false, true} {
				t.Run(name+strings.Join(next, "")+strconv.FormatBool(matchedFirst), func(t *testing.T) {
					s, ft := promptServer(t, append([]string{"Contacts?"}, next...)...)
					p := blocked(t, agentInput(s, `{"action":"tap","x":100,"y":110}`))
					tapping, release := make(chan struct{}), make(chan struct{})
					var once sync.Once
					ft.onTap = func() {
						once.Do(func() {
							close(tapping)
							<-release
						})
					}
					first := answerBody(p.ID, "allow")
					if matchedFirst {
						first = second("")
						if name == "answer" {
							first = `{"action":"tap","match":{"text":"Allow it"}}`
						}
					}
					res := make(chan *httptest.ResponseRecorder, 1)
					go func() { res <- agentInput(s, first) }()
					<-tapping
					other := make(chan *httptest.ResponseRecorder, 1)
					go func() { other <- agentInput(s, second(p.ID)) }()
					// Long enough for the second to have found its node.
					time.Sleep(100 * time.Millisecond)
					close(release)
					if rec := <-res; rec.Code != http.StatusOK {
						t.Errorf("first: %d %s", rec.Code, rec.Body)
					}
					if rec := <-other; rec.Code == http.StatusOK {
						t.Errorf("second went through: %s", rec.Body)
					}
					if got := ft.tapped(); !reflect.DeepEqual(got, [][2]int{allowAt}) {
						t.Errorf("taps = %v; want one", got)
					}
				})
			}
		}
	}
}

// The app's button is found, then a prompt comes up with one of its own at the
// same point.
func TestATapOnAnAppsNodeDoesNotAnswerAPromptThatCameUpSince(t *testing.T) {
	small := button("Allow it", allowAt)
	big := button("Allow it", allowAt)
	big.Bounds[1] -= 5
	for name, c := range map[string]struct {
		app  *target.Node
		body string
	}{
		"match":           {button("Continue", allowAt), `{"action":"tap","match":{"text":"Continue"}}`},
		"expect":          {button("Continue", allowAt), `{"action":"tap","x":100,"y":510,"expect":{"text":"Continue"}}`},
		"same label":      {big, `{"action":"tap","match":{"text":"Allow it"}}`},
		"match by id too": {small, `{"action":"tap","match":{"id":"go","text":"Allow it"}}`},
	} {
		t.Run(name, func(t *testing.T) {
			s, ft := promptServer(t)
			c.app.ID = "go"
			ft.appButton = c.app
			ft.onFind = func() { ft.show("Contacts?") }
			blocked(t, agentInput(s, c.body))
			if n := len(ft.tapped()); n != 0 {
				t.Errorf("%d taps reached the device", n)
			}
		})
	}
}

func TestAMissedMatchOnAPeerNamesTheOwnersClaimFirst(t *testing.T) {
	_, ft := promptServer(t, "Contacts?")
	p := newPair(t, false)
	p.o.mgr.Register(ft)
	eventually(t, "mini/sim1 listed", func() bool { return find(p.h.targets(t, ""), "mini/sim1") != nil })
	if _, holder, err := p.o.claims.take("sim1", "codex", "s2", ""); holder != nil || err != nil {
		t.Fatalf("claim: %+v %v", holder, err)
	}
	for _, body := range []string{
		`{"action":"tap","match":{"text":"Go"}}`,
		`{"action":"tap","x":100,"y":110,"expect":{"text":"Go"}}`,
	} {
		rec := p.hub(http.MethodPost, "/api/input?target=mini/sim1", body, HeaderAgent, "claude", HeaderSession, "s1")
		e := errBody(t, rec)
		if rec.Code != http.StatusConflict || e.Code != ErrCodeClaimed || e.Claim == nil || e.Claim.Agent != "codex" {
			t.Errorf("%s: %d %s; want codex's claim", body, rec.Code, rec.Body)
		}
	}
	if n := len(ft.tapped()); n != 0 {
		t.Errorf("%d taps reached the device", n)
	}
}

func TestABlockedSequenceCarriesThePrompt(t *testing.T) {
	s, _ := promptServer(t, "Contacts?")
	req := httptest.NewRequest(http.MethodPost, "/api/sequence?target=sim1", strings.NewReader(`{"steps":[{"action":"wait","ms":1},{"action":"tap","match":{"text":"Go"}}]}`))
	for k, v := range promptAgent {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	s.handleSequence(w, req)
	var resp SequenceResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusConflict || resp.Code != ErrCodePromptBlocked || resp.Prompt == nil || resp.Prompt.ID == "" {
		t.Fatalf("%d %s; want the step's prompt", w.Code, w.Body)
	}
}

// A first tap's prompt is still on screen when a second tap finds its node
// there, and the next prompt has a button of the same name at the same point.
func TestATapFoundOnOnePromptDoesNotAnswerTheNext(t *testing.T) {
	for name, body := range map[string]string{
		"match":  `{"action":"tap","match":{"text":"Allow it"}}`,
		"expect": `{"action":"tap","x":100,"y":510,"expect":{"text":"Allow it"}}`,
	} {
		for _, next := range [][]string{nil, {"Location?"}} {
			t.Run(name+strings.Join(next, ""), func(t *testing.T) {
				s, ft := promptServer(t, "Contacts?")
				ft.appButton = button("Allow it", allowAt)
				ft.stuck = true
				if rec := agentInput(s, body); rec.Code != http.StatusOK {
					t.Fatalf("first: %d %s", rec.Code, rec.Body)
				}
				ft.onFind = func() { ft.show(next...) }
				rec := agentInput(s, body)
				if e := errBody(t, rec); next == nil && (rec.Code != http.StatusConflict || e.Code != ErrCodePromptGone) {
					t.Errorf("second: %d %s; want promptGone", rec.Code, rec.Body)
				} else if next != nil {
					blocked(t, rec)
				}
				if got := ft.tapped(); len(got) != 1 {
					t.Errorf("taps = %v; want one", got)
				}
			})
		}
	}
}

// The hub finds the node, then the prompt it was on goes before the owner
// taps.
func TestAHubsTapFoundOnOnePromptLandsNowhereElse(t *testing.T) {
	for name, body := range map[string]string{
		"match":  `{"action":"tap","match":{"text":"Allow it"}}`,
		"expect": `{"action":"tap","x":100,"y":510,"expect":{"text":"Allow it"}}`,
	} {
		for _, next := range [][]string{nil, {"Location?"}} {
			t.Run(name+strings.Join(next, ""), func(t *testing.T) {
				_, ft := promptServer(t, "Contacts?")
				ft.appButton = button("Allow it", allowAt)
				ft.onFind = func() { ft.show(next...) }
				p := newPair(t, false)
				p.o.mgr.Register(ft)
				eventually(t, "mini/sim1 listed", func() bool { return find(p.h.targets(t, ""), "mini/sim1") != nil })
				rec := p.hub(http.MethodPost, "/api/input?target=mini/sim1", body, HeaderAgent, "claude", HeaderSession, "s1")
				if e := errBody(t, rec); rec.Code != http.StatusConflict || (e.Code != ErrCodePromptGone && e.Code != ErrCodePromptBlocked) {
					t.Errorf("%d %s; want a refusal", rec.Code, rec.Body)
				}
				if n := len(ft.tapped()); n != 0 {
					t.Errorf("%d taps reached the device", n)
				}
			})
		}
	}
}

// The hub finds an app's node, then a prompt comes up with a button of the
// same name at the same point.
func TestAHubsTapOnTheAppDoesNotAnswerAPrompt(t *testing.T) {
	_, ft := promptServer(t)
	ft.appButton = button("Allow it", allowAt)
	ft.onFind = func() { ft.show("Contacts?") }
	p := newPair(t, false)
	p.o.mgr.Register(ft)
	eventually(t, "mini/sim1 listed", func() bool { return find(p.h.targets(t, ""), "mini/sim1") != nil })
	blocked(t, p.hub(http.MethodPost, "/api/input?target=mini/sim1", `{"action":"tap","match":{"text":"Allow it"}}`, HeaderAgent, "claude", HeaderSession, "s1"))
	if n := len(ft.tapped()); n != 0 {
		t.Errorf("%d taps reached the device", n)
	}
}

func TestATapCanNameThePromptItIsFor(t *testing.T) {
	s, ft := promptServer(t, "Contacts?")
	p := blocked(t, agentInput(s, `{"action":"tap","x":100,"y":110}`))
	if rec := agentInput(s, `{"action":"tap","x":100,"y":510,"prompt":"`+p.ID+`"}`); rec.Code != http.StatusBadRequest {
		t.Errorf("bare point: %d %s; want 400", rec.Code, rec.Body)
	}
	blocked(t, agentInput(s, `{"action":"tap","match":{"text":"Allow it"},"prompt":"p_other"}`))
	if n := len(ft.tapped()); n != 0 {
		t.Fatalf("%d taps reached the device", n)
	}
	if rec := agentInput(s, `{"action":"tap","match":{"text":"Allow it"},"prompt":"`+p.ID+`"}`); rec.Code != http.StatusOK {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
}
