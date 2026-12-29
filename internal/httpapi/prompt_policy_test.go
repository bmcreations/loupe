package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/trace"
)

const policyRoute = "/api/prompts/policy"
const appTap = `{"action":"tap","x":100,"y":110}`
const namedTap = `{"action":"tap","match":{"text":"Allow it"}}`
const expectedTap = `{"action":"tap","x":100,"y":510,"expect":{"text":"Allow it"}}`

func policyFile(t *testing.T, s *Server, contents string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "prompt-policy.json")
	if contents != "" {
		editPolicy(t, path, contents)
	}
	s.SetPromptPolicyPath(path)
	return path
}

func editPolicy(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
}

func policyCall(s *Server, query, body string) *httptest.ResponseRecorder {
	method := http.MethodGet
	if body != "" {
		method = http.MethodPut
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest(method, policyRoute+query, strings.NewReader(body)))
	return w
}

func currentPrompt(t *testing.T, s *Server) *PromptInfo {
	t.Helper()
	w := httptest.NewRecorder()
	s.handleUI(w, httptest.NewRequest(http.MethodGet, "/api/ui?target=sim1", nil))
	p := decode[UIResponse](t, w).Prompt
	if p == nil {
		t.Fatalf("no prompt: %s", w.Body)
	}
	return p
}

func TestPromptPolicyPrecedenceAndHandEdits(t *testing.T) {
	s, ft := promptServer(t, "Contacts?")
	path := policyFile(t, s, "")
	for _, tc := range []struct{ file, who string }{
		{"", "agent"},
		{`{"mode":"ask"}`, "person"},
		{`{"mode":"ask","targets":{"sim1":{"mode":"full"}}}`, "agent"},
		{`{"rules":{"contacts":"ask"},"targets":{"sim1":{"mode":"auto"}}}`, "person"},
		{`{"rules":{"contacts":"deny"},"targets":{"sim1":{"rules":{"contacts":"agent"}}}}`, "agent"},
		{`{"mode":"ask","rules":{"contacts":"allow"}}`, "rule"},
	} {
		if tc.file != "" {
			editPolicy(t, path, tc.file)
		}
		if got := currentPrompt(t, s).AnsweredBy; got != tc.who {
			t.Errorf("%s: got %s, want %s", tc.file, got, tc.who)
		}
	}
	ft.show("Unknown?")
	if got := currentPrompt(t, s).AnsweredBy; got != "person" {
		t.Errorf("unknown: %s", got)
	}
	if got := ft.tapped(); len(got) != 0 {
		t.Errorf("reads tapped %v", got)
	}
}

func TestPromptPolicyChoices(t *testing.T) {
	for _, tc := range []struct{ choices, want string }{
		{"allow allowAlways allowWhileUsing allowOnce", "allowOnce"},
		{"allow allowWhileUsing", "allowWhileUsing"},
		{"allowAlways allow", "allow"},
		{"allowAlways continue deny", ""},
		{"allowLimited continue", ""},
	} {
		p := &target.Prompt{Permission: "location"}
		for _, name := range strings.Fields(tc.choices) {
			p.AddChoice(name, button(name, allowAt))
		}
		policy := PromptPolicy{Mode: "ask", Rules: map[string]string{"location": "allow"}}
		who, choice := policy.decision("sim1", p)
		if choice != tc.want || (choice == "" && who != "person") || (choice != "" && who != "rule") {
			t.Errorf("%s: got %s %s, want %q", tc.choices, who, choice, tc.want)
		}
	}
}

func TestPromptPolicyAsk(t *testing.T) {
	s, ft := promptServer(t, "Contacts?")
	policyFile(t, s, `{"mode":"ask"}`)
	p := currentPrompt(t, s)
	for _, body := range []string{answerBody(p.ID, "deny"), namedTap, expectedTap, appTap, `{"action":"tap","match":{"text":"Go"}}`} {
		w := agentInput(s, body)
		if blocked(t, w).AnsweredBy != "person" || !strings.Contains(w.Body.String(), "do other work") || !strings.Contains(w.Body.String(), "check back") {
			t.Errorf("%s: %s", body, w.Body)
		}
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/sequence?target=sim1", strings.NewReader(`{"steps":[`+namedTap+`,`+appTap+`]}`))
	s.handleSequence(w, r)
	if blocked(t, w).AnsweredBy != "person" || len(ft.tapped()) != 0 {
		t.Fatalf("sequence: %s, taps %v", w.Body, ft.tapped())
	}
	sess, err := s.mgr.Acquire(t.Context(), "sim1")
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	id, _ := sess.AddViewer()
	w = postInputAs(s, "sim1", expectedTap, map[string]string{HeaderViewer: strconv.FormatUint(id, 10)})
	if w.Code != 200 || !reflect.DeepEqual(ft.tapped(), [][2]int{allowAt}) {
		t.Fatalf("viewer: %d %s %v", w.Code, w.Body, ft.tapped())
	}
}

func TestPromptPolicyRulesBeforeInput(t *testing.T) {
	for _, body := range []string{appTap, `{"action":"tap","match":{"text":"Go"}}`, `{"action":"tap","x":100,"y":110,"expect":{"text":"Go"}}`} {
		s, ft := promptServer(t, "Contacts?", "Location?")
		policyFile(t, s, `{"rules":{"contacts":"deny","location":"allow"}}`)
		w := agentInput(s, body)
		if w.Code != 200 || !reflect.DeepEqual(ft.tapped(), [][2]int{denyAt, allowAt, goAt}) {
			t.Errorf("%s: %d %s taps %v", body, w.Code, w.Body, ft.tapped())
		}
	}
}

func TestPromptPolicyRuleStops(t *testing.T) {
	for _, body := range []string{namedTap, expectedTap} {
		s, ft := promptServer(t, "Contacts?", "Location?")
		policyFile(t, s, `{"rules":{"contacts":"deny","location":"allow"}}`)
		w := agentInput(s, body)
		if w.Code != 409 || errBody(t, w).Code != ErrCodePromptGone || !reflect.DeepEqual(ft.tapped(), [][2]int{denyAt}) {
			t.Errorf("named: %d %s taps %v", w.Code, w.Body, ft.tapped())
		}
	}
	s, ft := promptServer(t, "Contacts?", "Location?")
	policyFile(t, s, `{"mode":"ask","rules":{"contacts":"allow"}}`)
	if p := blocked(t, agentInput(s, appTap)); p.AnsweredBy != "person" || p.Permission != "location" {
		t.Errorf("next = %+v", p)
	}
	ft.show("Contacts?")
	ft.stuck = true
	if p := blocked(t, agentInput(s, appTap)); p.AnsweredBy != "rule" || len(ft.tapped()) != 2 {
		t.Errorf("stuck = %+v, taps %v", p, ft.tapped())
	}
}

func TestPromptPolicyAnswer(t *testing.T) {
	for _, tc := range []struct {
		rule, choice string
		status       int
		want         [][2]int
	}{
		{"deny", "allow", 409, nil},
		{"allow", "allowAlways", 409, nil},
		{"allow", "deny", 200, [][2]int{denyAt, denyAt}},
		{"allow", "allow", 200, [][2]int{allowAt, denyAt}},
		{"deny", "deny", 200, [][2]int{denyAt, denyAt}},
	} {
		s, ft := promptServer(t, "Contacts?", "Location?")
		policyFile(t, s, `{"rules":{"contacts":"`+tc.rule+`","location":"deny"}}`)
		w := agentInput(s, answerBody(currentPrompt(t, s).ID, tc.choice))
		if w.Code != tc.status || !reflect.DeepEqual(ft.tapped(), tc.want) {
			t.Errorf("%+v: %d %s taps %v", tc, w.Code, w.Body, ft.tapped())
		}
		if tc.status == 409 {
			blocked(t, w)
		}
	}
}

func TestPromptPolicyConcurrentAgents(t *testing.T) {
	s, ft := promptServer(t, "Contacts?")
	policyFile(t, s, `{"rules":{"contacts":"deny"}}`)
	start, release := make(chan struct{}), make(chan struct{})
	ft.onTap = func() { close(start); <-release }
	results := make(chan *httptest.ResponseRecorder, 2)
	send := func(agent string) {
		results <- postInputAs(s, "sim1", `{"action":"text","text":"a"}`, map[string]string{HeaderAgent: agent})
	}
	go send("a")
	select {
	case <-start:
	case w := <-results:
		t.Fatalf("no rule tap: %s", w.Body)
	}
	go send("b")
	close(release)
	for range 2 {
		if w := <-results; w.Code != 200 {
			t.Errorf("%d %s", w.Code, w.Body)
		}
	}
	if !reflect.DeepEqual(ft.tapped(), [][2]int{denyAt}) || len(ft.texts) != 2 {
		t.Errorf("taps %v texts %v", ft.tapped(), ft.texts)
	}
}

func TestPromptPolicyInvalidFile(t *testing.T) {
	s, ft := promptServer(t, "Contacts?")
	path := policyFile(t, s, "")
	for _, bad := range []string{
		`{`,
		`null`,
		`{"mode":"typo"}`,
		`{"Mode":"auto"}`,
		`{"rules":null}`,
		`{"rules":{"unknown":"allow"}}`,
		`{"rules":{"contact":"allow"}}`,
		`{"mode":"ask","mode":"full"}`,
		`{"targets":{"":{"mode":"auto"}}}`,
		`{"targets":{"sim1":{"rules":{"contacts":"yes"}}}}`,
	} {
		editPolicy(t, path, bad)
		w := policyCall(s, "", "")
		var got struct{ Mode, Error string }
		if json.Unmarshal(w.Body.Bytes(), &got) != nil || got.Mode != "ask" || got.Error == "" {
			t.Errorf("%s: %d %s", bad, w.Code, w.Body)
		}
		if blocked(t, agentInput(s, namedTap)).AnsweredBy != "person" {
			t.Errorf("accepted %s", bad)
		}
		if w := policyCall(s, "", `{"mode":"ask"}`); w.Code < 400 {
			t.Errorf("overwrote %s", bad)
		}
	}
	if len(ft.tapped()) != 0 {
		t.Errorf("taps %v", ft.tapped())
	}
}

func TestPromptPolicyAPI(t *testing.T) {
	s, _ := promptServer(t)
	path := policyFile(t, s, "")
	for _, tc := range []struct {
		query, body string
		status      int
	}{
		{"", "", 200},
		{"?target=sim1", `{"mode":"ask"}`, 200},
		{"", `{"permission":"contacts","rule":"agent"}`, 403},
		{"", `{"permission":"contacts","rule":"deny"}`, 200},
		{"", `{"clear":"contacts"}`, 403},
		{"?target=sim1", `{"permission":"contacts","rule":"ask"}`, 403},
		{"?target=sim1", `{"clear":"mode"}`, 403},
		{"", `{"mode":"ask"}`, 200},
		{"?target=sim1", `{"clear":"mode"}`, 200},
		{"", `{"mode":"full"}`, 403},
		{"", `{"permission":"camera","rule":"allow"}`, 403},
	} {
		w := policyCall(s, tc.query, tc.body)
		if w.Code != tc.status || tc.status == 403 && (errBody(t, w).Code != "promptPolicyLoosening" || !strings.Contains(w.Body.String(), path)) {
			t.Errorf("%+v: %d %s", tc, w.Code, w.Body)
		}
	}
	w := policyCall(s, "?target=sim1", "")
	if !strings.Contains(w.Body.String(), `"mode":"ask"`) || !strings.Contains(w.Body.String(), `"contacts":"deny"`) || strings.Contains(w.Body.String(), `"targets"`) {
		t.Errorf("effective %s", w.Body)
	}
	editPolicy(t, path, `{"mode":"ask","rules":{"contacts":"agent"},"targets":{"offline":{"mode":"full"}}}`)
	if w := policyCall(s, "", `{"clear":"contacts"}`); w.Code != 200 {
		t.Errorf("tightening clear: %s", w.Body)
	}
	if w := policyCall(s, "", `{"permission":"contacts","rule":"agent"}`); w.Code != 403 {
		t.Errorf("unlisted target: %s", w.Body)
	}
}

// auto and full match on a simulator, but the file also holds the policy for
// physical devices, where auto asks a person.
func TestPromptPolicyLooseningForPhysicalDevices(t *testing.T) {
	s, _ := promptServer(t)
	path := policyFile(t, s, "")
	for _, query := range []string{"", "?target=sim1"} {
		for _, body := range []string{`{"mode":"full"}`, `{"permission":"contacts","rule":"agent"}`} {
			if w := policyCall(s, query, body); w.Code != 403 || errBody(t, w).Code != ErrCodePromptPolicyLoosening {
				t.Errorf("%s %s: %d %s", query, body, w.Code, w.Body)
			}
		}
	}
	editPolicy(t, path, `{"mode":"full"}`)
	if w := policyCall(s, "", `{"clear":"mode"}`); w.Code != 200 || !strings.Contains(w.Body.String(), `"mode":"auto"`) {
		t.Errorf("full to auto: %d %s", w.Code, w.Body)
	}
}

func TestPromptPolicyStrictPUT(t *testing.T) {
	s, _ := promptServer(t)
	policyFile(t, s, "")
	for _, bad := range []string{
		`{}`,
		`null`,
		`{"mode":"bogus"}`,
		`{"Mode":"ask"}`,
		`{"mode":null}`,
		`{"mode":"ask","mode":"ask"}`,
		`{"mode":"ask","permission":"sms","rule":"deny"}`,
		`{"mode":"ask","bad":1}`,
		`{"mode":"ask"}{}`,
		`{"clear":"unknown"}`,
		`{"permission":"contacts"}`,
		`{"rule":"deny"}`,
		`{"permission":"sms","rule":"auto"}`,
		`{"permission":"unknown","rule":"deny"}`,
	} {
		if w := policyCall(s, "", bad); w.Code != 400 {
			t.Errorf("%s: %d %s", bad, w.Code, w.Body)
		}
	}
	for _, query := range []string{"?target=", "?target=sim1&target=sim1", "?targte=sim1"} {
		if w := policyCall(s, query, `{"mode":"ask"}`); w.Code != 400 {
			t.Errorf("%s: %d %s", query, w.Code, w.Body)
		}
	}
}

func TestPromptPolicyHub(t *testing.T) {
	_, ft := promptServer(t, "Contacts?")
	p := newPair(t, false)
	p.o.mgr.Register(ft)
	eventually(t, "mini/sim1 listed", func() bool { return find(p.h.targets(t, ""), "mini/sim1") != nil })
	policyFile(t, p.h.Server, `{"mode":"ask"}`)
	path := policyFile(t, p.o.Server, `{"rules":{"contacts":"allow"}}`)
	const query = "?target=mini/sim1"
	if w := p.hub("PUT", policyRoute+query, `{"mode":`); w.Code != 400 {
		t.Errorf("bad policy: %d %s", w.Code, w.Body)
	}
	for _, method := range []string{"GET", "PUT"} {
		body := ""
		if method == "PUT" {
			body = `{"permission":"contacts","rule":"deny"}`
		}
		if w := p.hub(method, policyRoute+query, body); w.Code != 200 || !strings.Contains(w.Body.String(), "contacts") {
			t.Fatalf("%s: %d %s", method, w.Code, w.Body)
		}
	}
	if w := p.hub("GET", "/api/ui"+query, ""); decode[UIResponse](t, w).Prompt.AnsweredBy != "rule" {
		t.Fatalf("ui: %s", w.Body)
	}
	if w := p.hub("POST", "/api/input"+query, `{"action":"tap","match":{"text":"Go"}}`); w.Code != 200 || !reflect.DeepEqual(ft.tapped(), [][2]int{denyAt, goAt}) {
		t.Errorf("tap: %d %s %v", w.Code, w.Body, ft.tapped())
	}
	editPolicy(t, path, `{"mode":"ask"}`)
	ft.show("Contacts?")
	if got := blocked(t, p.hub("POST", "/api/input"+query, namedTap)); got.AnsweredBy != "person" {
		t.Errorf("owner: %+v", got)
	}
}

func TestPromptPolicyShare(t *testing.T) {
	f := newShareFixture(t)
	sh := f.create(t, `{"target":"dev","agent":true}`)
	for _, method := range []string{"GET", "PUT"} {
		w := pdo(f.h, call{method: method, path: policyRoute, auth: "Bearer " + sh.AgentToken})
		if !isOutsideScope(w) {
			t.Errorf("%s: %d %s", method, w.Code, w.Body)
		}
	}
}

func TestPromptPolicyDelayedNamedTap(t *testing.T) {
	s, ft := promptServer(t, "Contacts?", "Location?")
	policyFile(t, s, `{"rules":{"contacts":"deny"}}`)
	id := currentPrompt(t, s).ID
	if next := blocked(t, agentInput(s, appTap)); next.Permission != "location" {
		t.Fatal(next)
	}
	w := agentInput(s, `{"action":"tap","match":{"text":"Allow it"},"prompt":"`+id+`"}`)
	if w.Code != 409 || errBody(t, w).Code != ErrCodePromptGone || !reflect.DeepEqual(ft.tapped(), [][2]int{denyAt}) {
		t.Fatalf("%d %s taps %v", w.Code, w.Body, ft.tapped())
	}
}

func TestPromptPolicyRecheck(t *testing.T) {
	for _, change := range []string{"prompt", "policy"} {
		s, ft := promptServer(t, "Contacts?")
		path := policyFile(t, s, `{"rules":{"contacts":"allow","location":"allow"}}`)
		ft.onFind = func() {
			if ft.looks == 1 {
				if change == "policy" {
					editPolicy(t, path, `{"mode":"ask"}`)
				} else {
					ft.show("Location?")
				}
			}
		}
		p := blocked(t, agentInput(s, appTap))
		if len(ft.tapped()) != 0 || change == "policy" && p.AnsweredBy != "person" || change == "prompt" && p.Permission != "location" {
			t.Errorf("%s: %+v taps %v", change, p, ft.tapped())
		}
	}
}

func TestPromptPolicyBound(t *testing.T) {
	s, ft := promptServer(t, "One", "Two", "Three", "Four", "Five")
	policyFile(t, s, `{"rules":{"contacts":"allow"}}`)
	if p := blocked(t, agentInput(s, appTap)); p.Message != "Five" || len(ft.tapped()) != 4 {
		t.Errorf("prompt %+v taps %v", p, ft.tapped())
	}
}

func TestPromptPolicyPhysicalDevice(t *testing.T) {
	for _, kind := range []target.Kind{target.KindDevice, target.KindIOSDevice} {
		s, ft := promptServer(t, "Contacts?")
		ft.kind = kind
		policyFile(t, s, `{"mode":"ask"}`)
		if w := agentInput(s, answerBody("p_1", "allow")); w.Code != 501 || errBody(t, w).Code != ErrCodeNotSupported {
			t.Errorf("%s: %d %s", kind, w.Code, w.Body)
		}
		if w := agentInput(s, appTap); w.Code != 200 || ft.looks != 0 {
			t.Errorf("%s: %d %s looks %d", kind, w.Code, w.Body, ft.looks)
		}
	}
}

func TestPromptPolicyViewerAnswer(t *testing.T) {
	s, ft := promptServer(t, "Contacts?")
	policyFile(t, s, `{"mode":"ask"}`)
	sess, err := s.mgr.Acquire(t.Context(), "sim1")
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	id, _ := sess.AddViewer()
	w := postInputAs(s, "sim1", answerBody(currentPrompt(t, s).ID, "deny"), map[string]string{HeaderViewer: strconv.FormatUint(id, 10)})
	if w.Code != 200 || !reflect.DeepEqual(ft.tapped(), [][2]int{denyAt}) {
		t.Fatalf("viewer: %d %s %v", w.Code, w.Body, ft.tapped())
	}
}

// The trace names each answer a rule gave, so a permission nobody remembers
// granting can be explained.
func TestPromptPolicyTrace(t *testing.T) {
	s, _ := promptServer(t, "Contacts?", "Location?")
	policyFile(t, s, `{"rules":{"contacts":"deny","location":"allow"}}`)
	path := filepath.Join(t.TempDir(), "trace.jsonl")
	tw, err := trace.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	s.trace = tw
	if w := agentInput(s, appTap); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	tw.Close()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var rec struct{ Action, AnsweredBy, Permission, Choice, Prompt, Agent string }
		if json.Unmarshal([]byte(line), &rec) == nil && rec.AnsweredBy == "rule" {
			if rec.Action != "answer" || rec.Prompt == "" || rec.Agent != "claude" {
				t.Errorf("record %s", line)
			}
			got = append(got, rec.Permission+" "+rec.Choice)
		}
	}
	if !reflect.DeepEqual(got, []string{"contacts deny", "location allow"}) {
		t.Errorf("answers %q in %s", got, raw)
	}
}
