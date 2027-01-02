package mcpserver

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestCompactScreenDropsBareContainers(t *testing.T) {
	in := `{"target":"t","width":1200,"height":2670,"rotation":0,"nodes":[
	 {"class":"FrameLayout","id":"android:id/content","bounds":[0,0,1200,2670],"center":[600,1335],"children":[
	  {"class":"RecyclerView","id":"app:id/list","bounds":[0,0,1200,2000],"center":[600,1000],"scrollable":true,"scrollForward":true,"children":[
	   {"class":"ViewGroup","bounds":[0,0,1200,300],"center":[600,150],"clickable":true,"children":[
	    {"class":"TextView","text":"Severance","bounds":[0,0,600,100],"center":[300,50]}]}]},
	  {"class":"ImageView","id":"app:id/logo","bounds":[0,2000,100,2100],"center":[50,2050]},
	  {"class":"EditText","text":"Search","id":"app:id/q","bounds":[0,2100,1200,2200],"center":[600,2150],"focused":true,"password":false}]}]}`
	got := compactScreen([]byte(in))
	want := strings.Join([]string{
		"1200x2670 pkg=app",
		"List #list @600,1000 scroll:fwd",
		" Group @600,150 click",
		"  Text \"Severance\"",
		"Img #logo",
		"Input \"Search\" #q @600,2150 focused",
	}, "\n")
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	if strings.Contains(got, "FrameLayout") {
		t.Errorf("bare container kept:\n%s", got)
	}
}

func TestCompactScreenDropsApplicationRootAndImplicitFlags(t *testing.T) {
	in := `{"width":1206,"height":2622,"rotation":90,"nodes":[
	 {"class":"Application","text":"SwiftUIDemo","bounds":[0,0,1206,2622],"center":[603,1311],"children":[
	  {"class":"StaticText","text":"Sign In","desc":"Sign In","bounds":[0,100,1206,200],"center":[603,150]},
	  {"class":"TextField","value":"Email","id":"email-field","clickable":true,"bounds":[60,300,1146,420],"center":[603,360]},
	  {"class":"TextField","value":"Password","id":"password-field","clickable":true,"password":true,"bounds":[60,460,1146,580],"center":[603,520]},
	  {"class":"CheckBox","text":"Remember me","value":"0","id":"remember","clickable":true,"checkable":true,"bounds":[60,620,1146,720],"center":[603,670]},
	  {"class":"CheckBox","text":"Stay signed in","value":"1","clickable":true,"checkable":true,"checked":true,"bounds":[60,740,1146,840],"center":[603,790]},
	  {"class":"Button","text":"Sign In","id":"sign-in-btn","clickable":true,"bounds":[60,880,1146,1000],"center":[603,940]}]}]}`
	got := compactScreen([]byte(in))
	want := strings.Join([]string{
		"1206x2622 rot=90",
		"Text \"Sign In\"",
		"Input =\"Email\" #email-field @603,360",
		"Input =\"Password\" #password-field @603,520 pw",
		"Check \"Remember me\" #remember @603,670",
		"Check \"Stay signed in\" @603,790 checked",
		"Btn \"Sign In\" #sign-in-btn @603,940",
	}, "\n")
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestCompactScreenCollapsesSoftwareKeyboard(t *testing.T) {
	in := `{"width":1170,"height":2532,"rotation":0,"nodes":[
	 {"class":"Application","text":"Demo","bounds":[0,0,1170,2532],"center":[585,1266],"children":[
	  {"class":"Heading","text":"Sign In","bounds":[48,314,371,436],"center":[209,375]},
	  {"class":"Button","text":"q","clickable":true,"center":[71,1782]},
	  {"class":"Button","text":"w","clickable":true,"center":[185,1782]},
	  {"class":"Button","text":"e","clickable":true,"center":[300,1782]},
	  {"class":"Button","text":"r","clickable":true,"center":[415,1782]},
	  {"class":"Button","text":"t","clickable":true,"center":[530,1782]},
	  {"class":"Button","text":"y","clickable":true,"center":[645,1782]},
	  {"class":"Button","text":"u","clickable":true,"center":[760,1782]},
	  {"class":"Button","text":"i","clickable":true,"center":[875,1782]},
	  {"class":"Button","text":"o","clickable":true,"center":[990,1782]},
	  {"class":"Button","text":"p","clickable":true,"center":[1105,1782]},
	  {"class":"Button","text":"shift","id":"shift","clickable":true,"center":[88,2106]},
	  {"class":"Button","text":"delete","id":"delete","clickable":true,"center":[1088,2106]},
	  {"class":"Button","text":"numbers","id":"more","clickable":true,"center":[157,2268]},
	  {"class":"Button","text":"space","id":"space","clickable":true,"center":[588,2268]},
	  {"class":"Button","text":"return","id":"Return","clickable":true,"center":[1019,2268]}]}]}`
	got := compactScreen([]byte(in))
	want := strings.Join([]string{
		"1170x2532",
		"Head \"Sign In\"",
		"Keyboard #Return @1019,2268",
	}, "\n")
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestCompactScreenNamesComposablesAndComposeErrors(t *testing.T) {
	in := `{"width":1080,"height":2400,"rotation":0,"nodes":[
	 {"class":"TextView","text":"Pair","bounds":[0,0,100,50],"center":[50,25],"composable":"Text","source":"PairScreen.kt:88"},
	 {"class":"View","clickable":true,"bounds":[0,50,100,100],"center":[50,75],"composable":"Button"}]}`
	got := compactScreen([]byte(in))
	for _, w := range []string{
		"\nText \"Pair\" compose=Text(PairScreen.kt:88)\n",
		"\nView compose=Button @50,75 click",
	} {
		if !strings.Contains(got, w) {
			t.Errorf("missing %q in:\n%s", w, got)
		}
	}

	in = `{"width":1080,"height":2400,"rotation":0,"composeError":"not debuggable","nodes":[]}`
	if got := compactScreen([]byte(in)); !strings.Contains(got, "\ncompose: no composables named: not debuggable") {
		t.Errorf("composeError not shown:\n%s", got)
	}
}

func TestCompactScreenPassesThroughWhatItCannotParse(t *testing.T) {
	for _, in := range []string{`not json`, `{"error":"noTree"}`} {
		if got := compactScreen([]byte(in)); got != in {
			t.Errorf("compactScreen(%q) = %q", in, got)
		}
	}
}

func TestCompactActionReplies(t *testing.T) {
	screenJSON := `{"width":1206,"height":2622,"rotation":0,"nodes":[{"class":"StaticText","text":"Welcome","bounds":[0,0,1206,200],"center":[603,100]}]}`
	fake := &fakeLoupe{handle: func(w http.ResponseWriter, r *http.Request) bool {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/ui":
			io.WriteString(w, screenJSON)
			return true
		case "/api/input":
			var req map[string]any
			json.NewDecoder(r.Body).Decode(&req)
			switch req["action"] {
			case "tap":
				if m, ok := req["match"].(map[string]any); ok {
					if id, _ := m["id"].(string); id != "" {
						io.WriteString(w, `{"ok":true,"matched":{"class":"TextField","id":"com.demo:id/`+id+`","bounds":[0,0,100,50],"center":[50,25]}}`)
						return true
					}
					if txt, _ := m["text"].(string); txt != "" {
						io.WriteString(w, `{"ok":true,"matched":{"class":"Button","text":"`+txt+`","bounds":[0,0,100,50],"center":[50,25]}}`)
						return true
					}
				}
			case "scroll":
				io.WriteString(w, `{"ok":true,"swipes":2,"atEdge":true,"region":[0,0,1206,2622]}`)
				return true
			case "launch":
				io.WriteString(w, `{"ok":true,"pid":4242,"relaunched":true}`)
				return true
			}
		case "/api/sequence":
			io.WriteString(w, `{"ok":true,"steps":[{"status":200,"body":{"ok":true,"matched":{"class":"Button","id":"sign-in","bounds":[0,0,100,50],"center":[50,25]}}}]}`)
			return true
		}
		return false
	}}
	cs, stop := connect(t, fake)
	defer stop()

	if got := text(call(t, cs, "tap", map[string]any{"target": "e", "x": 10, "y": 20})); got != "ok" {
		t.Errorf("tap x,y = %q, want %q", got, "ok")
	}
	if got := text(call(t, cs, "tap", map[string]any{"target": "e", "id": "email"})); got != "ok #email" {
		t.Errorf("tap id = %q, want %q", got, "ok #email")
	}
	if got := text(call(t, cs, "tap", map[string]any{"target": "e", "text": "Sign In"})); got != `ok "Sign In"` {
		t.Errorf("tap text = %q, want %q", got, `ok "Sign In"`)
	}
	if got := text(call(t, cs, "type_text", map[string]any{"target": "e", "text": "a@b.co"})); got != "ok" {
		t.Errorf("type_text = %q, want %q", got, "ok")
	}
	// launch keeps its full JSON so callers can read pid/relaunched/with.
	if got := text(call(t, cs, "launch", map[string]any{"target": "e", "package": "com.demo"})); !strings.Contains(got, `"pid":4242`) {
		t.Errorf("launch = %q, want JSON with pid", got)
	}
	// scroll returns terse summary + compact screen without "screen now: ".
	scrollRes := call(t, cs, "scroll", map[string]any{"target": "e", "direction": "down"})
	if len(scrollRes.Content) != 2 {
		t.Fatalf("scroll content count = %d, want 2", len(scrollRes.Content))
	}
	if got := text(scrollRes); got != "ok swipes=2 atEdge1206x2622\nText \"Welcome\"" {
		t.Errorf("scroll = %q", got)
	}
	// sequence returns just the compact screen (no per-step JSON wrapper).
	if got := text(call(t, cs, "sequence", map[string]any{"target": "e", "steps": []any{map[string]any{"action": "tap", "x": 1, "y": 2}}})); got != "1206x2622\nText \"Welcome\"" {
		t.Errorf("sequence = %q, want compact screen only", got)
	}
	// sequence with noScreen returns "ok".
	if got := text(call(t, cs, "sequence", map[string]any{"target": "e", "noScreen": true, "steps": []any{map[string]any{"action": "tap", "x": 1, "y": 2}}})); got != "ok" {
		t.Errorf("sequence noScreen = %q, want %q", got, "ok")
	}
	// ui with json: true keeps raw JSON intact.
	if got := text(call(t, cs, "ui", map[string]any{"target": "e", "json": true})); got != screenJSON {
		t.Errorf("ui json = %q, want raw JSON", got)
	}
}

// TestCompactPrompt covers the prompt line everywhere an agent can meet one:
// ui, a refused input, and the answer to the prompt before it.
func TestCompactPrompt(t *testing.T) {
	const contacts = `{"id":"p_1a2b3c4d","permission":"contacts","app":"Spike","choices":["continue","deny"]}`
	const notify = `{"id":"p_5e6f7a8b","permission":"notifications","choices":["allow","deny"]}`
	var answered map[string]any
	fake := &fakeLoupe{handle: func(w http.ResponseWriter, r *http.Request) bool {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/ui":
			io.WriteString(w, `{"width":1206,"height":2622,"rotation":0,"nodes":[{"class":"StaticText","text":"Welcome","bounds":[0,0,1206,200],"center":[603,100]}],"prompt":`+contacts+`}`)
			return true
		case "/api/input":
			var req map[string]any
			json.NewDecoder(r.Body).Decode(&req)
			if req["action"] == "answer" {
				answered = req
				io.WriteString(w, `{"ok":true,"prompt":`+notify+`}`)
				return true
			}
			w.WriteHeader(http.StatusConflict)
			io.WriteString(w, `{"error":"a permission prompt is up","code":"promptBlocked","prompt":`+contacts+`}`)
			return true
		}
		return false
	}}
	cs, stop := connect(t, fake)
	defer stop()

	const line = "prompt p_1a2b3c4d contacts for Spike: continue | deny"
	if got, want := text(call(t, cs, "ui", map[string]any{"target": "e"})), "1206x2622\n"+line+"\nText \"Welcome\""; got != want {
		t.Errorf("ui = %q, want %q", got, want)
	}
	res := call(t, cs, "tap", map[string]any{"target": "e", "x": 10, "y": 20})
	if got := text(res); !res.IsError || !strings.Contains(got, "promptBlocked") || !strings.HasSuffix(got, "\n"+line) {
		t.Errorf("blocked tap = %q (error %v), want promptBlocked and the prompt line", got, res.IsError)
	}
	got := text(call(t, cs, "answer_prompt", map[string]any{"target": "e", "prompt": "p_1a2b3c4d", "choice": "deny"}))
	if want := "ok next prompt p_5e6f7a8b notifications: allow | deny"; got != want {
		t.Errorf("answer_prompt = %q, want %q", got, want)
	}
	if answered["prompt"] != "p_1a2b3c4d" || answered["choice"] != "deny" {
		t.Errorf("answer_prompt sent %v", answered)
	}
}

// ceilDiv4 matches the NoMac-app/simulator-use benchmark's per-call token
// estimate: ceil(chars / 4).
func ceilDiv4(s string) int {
	return (len(s) + 3) / 4
}

// TestSignInFlowTokenBudget models the public NoMac-app/simulator-use
// examples/swiftui-demo sign-in benchmark (read -> email -> password ->
// tap Sign In -> read "Welcome") and guards against output token regressions.
// The benchmark's #1 baseline is RocketSim 17 CLI at 161 tokens (simulator-use
// 0.15.1 is 194 tokens).
func TestSignInFlowTokenBudget(t *testing.T) {
	signInScreen := `{"width":1206,"height":2622,"rotation":0,"nodes":[
	 {"class":"Application","text":"SwiftUIDemo","bounds":[0,0,1206,2622],"center":[603,1311],"children":[
	  {"class":"Group","bounds":[0,0,1206,2622],"center":[603,1311],"children":[
	   {"class":"StaticText","text":"Demo App","bounds":[60,300,1146,400],"center":[603,350]},
	   {"class":"StaticText","text":"Sign in to continue","bounds":[60,420,1146,500],"center":[603,460]},
	   {"class":"TextField","value":"Email","id":"email-field","clickable":true,"bounds":[60,600,1146,720],"center":[603,660]},
	   {"class":"TextField","value":"Password","id":"password-field","clickable":true,"password":true,"bounds":[60,760,1146,880],"center":[603,820]},
	   {"class":"Button","text":"Sign In","id":"sign-in-button","clickable":true,"bounds":[60,940,1146,1060],"center":[603,1000]},
	   {"class":"CheckBox","text":"Remember me","value":"0","id":"remember-toggle","clickable":true,"checkable":true,"bounds":[60,1100,1146,1200],"center":[603,1150]},
	   {"class":"Button","text":"Forgot Password?","clickable":true,"bounds":[60,1240,1146,1340],"center":[603,1290]},
	   {"class":"StaticText","text":"v1.0","bounds":[60,2400,1146,2460],"center":[603,2430]}]}]}]}`

	welcomeScreen := `{"width":1206,"height":2622,"rotation":0,"nodes":[
	 {"class":"Application","text":"SwiftUIDemo","bounds":[0,0,1206,2622],"center":[603,1311],"children":[
	  {"class":"Group","bounds":[0,0,1206,2622],"center":[603,1311],"children":[
	   {"class":"StaticText","text":"Welcome","bounds":[60,300,1146,400],"center":[603,350]},
	   {"class":"StaticText","text":"user@example.com","bounds":[60,420,1146,500],"center":[603,460]},
	   {"class":"StaticText","text":"You are signed in.","bounds":[60,520,1146,600],"center":[603,560]},
	   {"class":"Button","text":"Settings","id":"settings-button","clickable":true,"bounds":[60,700,1146,820],"center":[603,760]},
	   {"class":"Button","text":"Sign Out","id":"sign-out-button","clickable":true,"bounds":[60,860,1146,980],"center":[603,920]}]}]}]}`

	signedIn := false
	fake := &fakeLoupe{handle: func(w http.ResponseWriter, r *http.Request) bool {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/ui":
			if signedIn {
				io.WriteString(w, welcomeScreen)
			} else {
				io.WriteString(w, signInScreen)
			}
			return true
		case "/api/input":
			var req map[string]any
			json.NewDecoder(r.Body).Decode(&req)
			if req["action"] == "tap" {
				if m, ok := req["match"].(map[string]any); ok {
					id, _ := m["id"].(string)
					if id == "sign-in-button" {
						signedIn = true
					}
					io.WriteString(w, `{"ok":true,"matched":{"class":"Button","id":"`+id+`","bounds":[60,940,1146,1060],"center":[603,1000]}}`)
					return true
				}
				if y, _ := req["y"].(float64); y == 1000 {
					signedIn = true
				}
			}
		case "/api/sequence":
			signedIn = true
			io.WriteString(w, `{"ok":true,"steps":[{"status":200,"body":{"ok":true}},{"status":200,"body":{"ok":true}},{"status":200,"body":{"ok":true}},{"status":200,"body":{"ok":true}},{"status":200,"body":{"ok":true}}]}`)
			return true
		}
		return false
	}}
	cs, stop := connect(t, fake)
	defer stop()

	const budget = 160

	// 1. Step-by-step by @x,y
	signedIn = false
	xyTokens := 0
	for _, step := range []struct {
		tool string
		args map[string]any
	}{
		{"ui", map[string]any{"target": "sim:1", "interactive": true}},
		{"tap", map[string]any{"target": "sim:1", "x": 603, "y": 660}},
		{"type_text", map[string]any{"target": "sim:1", "text": "user@example.com"}},
		{"tap", map[string]any{"target": "sim:1", "x": 603, "y": 820}},
		{"type_text", map[string]any{"target": "sim:1", "text": "secret123"}},
		{"tap", map[string]any{"target": "sim:1", "x": 603, "y": 1000}},
		{"ui", map[string]any{"target": "sim:1", "interactive": true}},
	} {
		out := text(call(t, cs, step.tool, step.args))
		xyTokens += ceilDiv4(out)
	}
	t.Logf("sign-in flow (step-by-step @x,y): %d tokens (budget < %d)", xyTokens, budget)
	if xyTokens >= budget {
		t.Errorf("step-by-step @x,y = %d tokens, want < %d", xyTokens, budget)
	}

	// 2. Step-by-step by id
	signedIn = false
	idTokens := 0
	for _, step := range []struct {
		tool string
		args map[string]any
	}{
		{"ui", map[string]any{"target": "sim:1", "interactive": true}},
		{"tap", map[string]any{"target": "sim:1", "id": "email-field"}},
		{"type_text", map[string]any{"target": "sim:1", "text": "user@example.com"}},
		{"tap", map[string]any{"target": "sim:1", "id": "password-field"}},
		{"type_text", map[string]any{"target": "sim:1", "text": "secret123"}},
		{"tap", map[string]any{"target": "sim:1", "id": "sign-in-button"}},
		{"ui", map[string]any{"target": "sim:1", "interactive": true}},
	} {
		out := text(call(t, cs, step.tool, step.args))
		idTokens += ceilDiv4(out)
	}
	t.Logf("sign-in flow (step-by-step #id):  %d tokens (budget < %d)", idTokens, budget)
	if idTokens >= budget {
		t.Errorf("step-by-step #id = %d tokens, want < %d", idTokens, budget)
	}

	// 3. Batched sequence (ui + sequence returning Welcome screen)
	signedIn = false
	seqTokens := ceilDiv4(text(call(t, cs, "ui", map[string]any{"target": "sim:1", "interactive": true})))
	seqOut := text(call(t, cs, "sequence", map[string]any{
		"target": "sim:1",
		"steps": []any{
			map[string]any{"action": "tap", "match": map[string]any{"id": "email-field"}},
			map[string]any{"action": "text", "text": "user@example.com"},
			map[string]any{"action": "tap", "match": map[string]any{"id": "password-field"}},
			map[string]any{"action": "text", "text": "secret123"},
			map[string]any{"action": "tap", "match": map[string]any{"id": "sign-in-button"}},
		},
	}))
	if !strings.Contains(seqOut, `"Welcome"`) {
		t.Fatalf("sequence output missing Welcome:\n%s", seqOut)
	}
	seqTokens += ceilDiv4(seqOut)
	t.Logf("sign-in flow (batched sequence):  %d tokens (budget < %d)", seqTokens, budget)
	if seqTokens >= budget {
		t.Errorf("batched sequence = %d tokens, want < %d", seqTokens, budget)
	}
}

// TestMCPMetadataTokenBudget guards against tools/list + instructions bloat.
// Baseline before trimming was ~13,150 tokens across 46 tools. The three
// preview tools added about 430, answer_prompt about 165, prompt_policy
// about 150 and a launch's ready wait about 150, paid for by terser text.
func TestMCPMetadataTokenBudget(t *testing.T) {
	cs, stop := connect(t, &fakeLoupe{})
	defer stop()
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(res.Tools)
	if err != nil {
		t.Fatal(err)
	}
	ins := cs.InitializeResult().Instructions
	toolsTokens := ceilDiv4(string(b))
	insTokens := ceilDiv4(ins)
	total := toolsTokens + insTokens
	t.Logf("MCP metadata: %d tools (%d tokens) + instructions (%d tokens) = %d tokens", len(res.Tools), toolsTokens, insTokens, total)
	if total > 8400 {
		t.Errorf("MCP metadata = %d tokens, want <= 8400", total)
	}
}

func TestCompactPromptPolicy(t *testing.T) {
	for _, who := range []string{"person", "rule"} {
		got := compactScreen([]byte(`{"width":100,"height":200,"nodes":[{"class":"Button"}],"prompt":{"id":"p_1","permission":"contacts","answeredBy":"` + who + `","choices":["deny"]}}`))
		if !strings.Contains(got, "answeredBy="+who) {
			t.Errorf("missing %s in %s", who, got)
		}
	}
}

func TestCompactProbedScreen(t *testing.T) {
	if got := compactScreen([]byte(`{"width":1920,"height":1080,"nodes":[],"probed":true}`)); !strings.Contains(got, "partial (hit tests)") {
		t.Fatal(got)
	}
}
