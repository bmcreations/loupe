package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/pairing"
	"github.com/bmcreations/loupe/internal/target"
)

const reactSim = "sim:0F5B2C1E-0000-4000-8000-000000000001"

// tipCardUI is a screen with the fixture's card, a caption inside it and a
// button below, none of them named.
func tipCardUI() *target.UI {
	full := [4]int{0, 0, 1206, 2622}
	caption := &target.Node{Class: "StaticText", Text: "Tip", Bounds: [4]int{80, 340, 400, 390}}
	card := &target.Node{Class: "Other", Bounds: [4]int{48, 300, 1158, 700}, Children: []*target.Node{caption}}
	button := &target.Node{Class: "Button", Text: "Send", Clickable: true, Bounds: [4]int{48, 800, 1158, 950}}
	return &target.UI{Width: 1206, Height: 2622, Root: &target.Node{
		Class: "Application", Bounds: full, Children: []*target.Node{card, button},
	}}
}

// metroStub is a registered metro extension that records what it was asked.
type metroStub struct {
	*httptest.Server
	reqs   []*http.Request
	status int
	body   string
	pages  string
}

func newMetroStub(t *testing.T, body string) *metroStub {
	t.Helper()
	m := &metroStub{status: http.StatusOK, body: body}
	m.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.reqs = append(m.reqs, r)
		if r.URL.Path == "/base/pages" {
			fmt.Fprint(w, m.pages)
			return
		}
		w.WriteHeader(m.status)
		fmt.Fprint(w, m.body)
	}))
	t.Cleanup(m.Close)
	return m
}

const metroSecret = "proxy-secret-0123456789abcdef0123456789"

// reactServer is a loupe with ui on id, and the metro extension registered
// at extURL unless that is empty.
func reactServer(t *testing.T, id string, ui *target.UI, extURL string) *Server {
	t.Helper()
	m := NewManager(target.Options{})
	m.Register(&fakeInspectorTarget{id: id, ui: ui})
	s := &Server{mgr: m, token: "secret", exts: newExtensionRegistry()}
	if extURL != "" {
		body := fmt.Sprintf(`{"name":"metro","url":%q,"proxySecret":%q}`, extURL, metroSecret)
		if rec := extDo(s, http.MethodPost, "/api/extensions", body); rec.Code != http.StatusOK {
			t.Fatalf("register: %d %s", rec.Code, rec.Body)
		}
	}
	return s
}

func reactUI(t *testing.T, s *Server, id, query string) (UIResponse, string) {
	t.Helper()
	rec := extDo(s, http.MethodGet, "/api/ui?target="+url.QueryEscape(id)+query, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	var resp UIResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	return resp, rec.Body.String()
}

const tipCardNode = `{"bounds":[48,300,1158,700],"component":"TipCard","source":"src/components/TipCard.tsx:12"}`

func sourcesOf(nodes ...string) string { return `{"nodes":[` + strings.Join(nodes, ",") + `]}` }

func TestUIReactNamesNodes(t *testing.T) {
	ext := newMetroStub(t, sourcesOf(tipCardNode,
		`{"bounds":[48,800,1158,950],"component":"SendButton","source":"src/SendButton.tsx:4"}`))
	s := reactServer(t, reactSim, tipCardUI(), ext.URL+"/base")
	resp, _ := reactUI(t, s, reactSim, "&react=1")
	if resp.ReactError != "" {
		t.Fatalf("reactError = %q", resp.ReactError)
	}
	card := resp.Nodes[0].Children[0]
	if card.Component != "TipCard" || card.Source != "src/components/TipCard.tsx:12" {
		t.Errorf("card = %q %q", card.Component, card.Source)
	}
	if c := card.Children[0]; c.Component != "" || c.Source != "" {
		t.Errorf("caption took a name it has no source for: %q %q", c.Component, c.Source)
	}

	if len(ext.reqs) != 1 {
		t.Fatalf("%d calls to the extension, want 1", len(ext.reqs))
	}
	req := ext.reqs[0]
	if want := "target=" + url.QueryEscape(reactSim) + "&width=1206"; req.URL.Path != "/base/sources" || req.URL.RawQuery != want {
		t.Errorf("asked %s?%s, want /base/sources?%s", req.URL.Path, req.URL.RawQuery, want)
	}
	if req.Header.Get(proxySecretHeader) != metroSecret {
		t.Error("the proxy secret was not sent")
	}
	if req.Header.Get("Authorization") != "" || req.Header.Get("Cookie") != "" {
		t.Error("loupe's credentials reached the extension")
	}

	// Pruning copies nodes, so the names have to be there first.
	if _, raw := reactUI(t, s, reactSim, "&react=1&interactive=1"); !strings.Contains(raw, `"component":"SendButton"`) {
		t.Errorf("the pruned tree lost the button's component: %s", raw)
	}
}

func TestUIWithoutReactNeverAsksTheExtension(t *testing.T) {
	ext := newMetroStub(t, sourcesOf(tipCardNode))
	s := reactServer(t, reactSim, tipCardUI(), ext.URL)
	for _, q := range []string{"", "&react=0", "&compose=1", "&page=p1&metro=nonsense"} {
		if resp, _ := reactUI(t, s, reactSim, q); resp.ReactError != "" {
			t.Errorf("%q: reactError = %q", q, resp.ReactError)
		}
	}
	if len(ext.reqs) != 0 {
		t.Errorf("%d calls to the extension, want none", len(ext.reqs))
	}
}

func TestUIReactRefusesBeforeAskingTheExtension(t *testing.T) {
	ext := newMetroStub(t, sourcesOf(tipCardNode))
	for _, id := range []string{"emulator-5554", "avd:Pixel_9", "ios:00008110-000A"} {
		s := reactServer(t, id, tipCardUI(), ext.URL)
		resp, _ := reactUI(t, s, id, "&react=1")
		if !strings.Contains(resp.ReactError, "page=") || len(resp.Nodes) != 1 {
			t.Errorf("%s: reactError = %q, %d nodes", id, resp.ReactError, len(resp.Nodes))
		}
	}
	noWidth := tipCardUI()
	noWidth.Width = 0
	if resp, _ := reactUI(t, reactServer(t, reactSim, noWidth, ext.URL), reactSim, "&react=1"); resp.ReactError == "" {
		t.Error("a screen with no width was sent on")
	}
	s := reactServer(t, reactSim, tipCardUI(), ext.URL)
	for _, q := range []string{
		"&metro=80", "&metro=x", "&metro=70000", "&page=a%0Ab", "&page=" + strings.Repeat("p", maxReactName+1),
		"&pageIdentity=abc", "&page=p&pageIdentity=", "&page=p&pageIdentity=a%0Ab",
		"&page=p&pageIdentity=a&pageIdentity=b", "&page=p&pageIdentity=" + strings.Repeat("x", maxReactName+1),
	} {
		if rec := extDo(s, http.MethodGet, "/api/ui?target="+reactSim+"&react=1"+q, ""); rec.Code != http.StatusBadRequest {
			t.Errorf("%.20s: status %d, want 400", q, rec.Code)
		}
	}
	if len(ext.reqs) != 0 {
		t.Errorf("%d calls to the extension, want none", len(ext.reqs))
	}

	if resp, _ := reactUI(t, reactServer(t, reactSim, tipCardUI(), ""), reactSim, "&react=1"); !strings.Contains(resp.ReactError, "not registered") {
		t.Errorf("unregistered: reactError = %q", resp.ReactError)
	}
}

func TestUIReactPassesPageAndMetro(t *testing.T) {
	ext := newMetroStub(t, sourcesOf(tipCardNode))
	s := reactServer(t, "emulator-5554", tipCardUI(), ext.URL)
	resp, _ := reactUI(t, s, "emulator-5554", "&react=1&page=a%26b-1&metro=8088")
	if resp.ReactError != "" || resp.Nodes[0].Children[0].Component != "TipCard" {
		t.Fatalf("reactError = %q", resp.ReactError)
	}
	if q := ext.reqs[0].URL.Query(); q.Get("page") != "a&b-1" || q.Get("metro") != "8088" {
		t.Errorf("query = %s", ext.reqs[0].URL.RawQuery)
	}
}

func TestUIReactBindsSelectedPage(t *testing.T) {
	const query = "&react=1&page=a%26b&metro=8088&pageIdentity=chosen"
	for _, listing := range []string{
		`{"pages":[{"id":"a&b","identity":"other"}]}`,
		`{"pages":[{"id":"other","identity":"chosen"}]}`,
		`{"pages":[{"id":"a&b"}]}`, // older extension would ignore pageIdentity
		`{"pages":[]}`,
	} {
		ext := newMetroStub(t, sourcesOf(tipCardNode))
		ext.pages = listing
		resp, raw := reactUI(t, reactServer(t, reactSim, tipCardUI(), ext.URL+"/base"), reactSim, query)
		if !strings.Contains(resp.ReactError, "pageChanged") || strings.Contains(raw, `"component"`) ||
			len(ext.reqs) != 1 || ext.reqs[0].URL.Path != "/base/pages" {
			t.Errorf("%s: %s, requests %v", listing, raw, ext.reqs)
		}
	}
	ext := newMetroStub(t, sourcesOf(tipCardNode))
	ext.pages = `{"pages":[{"id":"a&b","identity":"chosen"}]}`
	s := reactServer(t, reactSim, tipCardUI(), ext.URL+"/base")
	resp, _ := reactUI(t, s, reactSim, query)
	if resp.ReactError != "" || len(ext.reqs) != 2 {
		t.Fatalf("reactError = %q, requests %v", resp.ReactError, ext.reqs)
	}
	for _, r := range ext.reqs {
		if r.URL.Query().Get("metro") != "8088" || r.Header.Get(proxySecretHeader) != metroSecret {
			t.Errorf("missing port or secret on %s", r.URL.Path)
		}
	}
	req := ext.reqs[1]
	if q := req.URL.Query(); req.URL.Path != "/base/sources" || q.Get("page") != "a&b" || q.Get("pageIdentity") != "chosen" {
		t.Errorf("sources request = %s", req.URL)
	}
}

func TestUIReactRefusesSharesAndPeers(t *testing.T) {
	ext := newMetroStub(t, sourcesOf(tipCardNode))
	s := reactServer(t, reactSim, tipCardUI(), ext.URL)
	scoped := &pairing.Session{Scope: &pairing.Scope{Share: "share"}}
	for name, c := range map[string]credential{
		"share":       {method: credSession, session: scoped},
		"bound peer":  {method: credSession, session: &pairing.Session{}, bound: "share"},
		"bound token": {method: credMaster, bound: "share"},
	} {
		req := withCred(httptest.NewRequest(http.MethodGet, "/api/ui", nil), c)
		ui := tipCardUI()
		if got := s.reactNames(context.Background(), req, &fakeInspectorTarget{id: reactSim}, ui, reactQuery{}); !strings.Contains(got, "share") {
			t.Errorf("%s: %q", name, got)
		}
	}
	peer := target.NewPeerTarget("studio", reactSim, target.KindDevice, "iPhone", nil, nil)
	req := withCred(httptest.NewRequest(http.MethodGet, "/api/ui", nil), credential{method: credMaster})
	if got := s.reactNames(context.Background(), req, peer, tipCardUI(), reactQuery{page: "p1"}); !strings.Contains(got, "owns this device") {
		t.Errorf("peer: %q", got)
	}
	if len(ext.reqs) != 0 {
		t.Errorf("%d calls to the extension, want none", len(ext.reqs))
	}
}

func TestUIReactFailuresKeepTheTree(t *testing.T) {
	for name, c := range map[string]struct {
		status int
		body   string
		want   string
	}{
		"refusal":      {409, `{"error":"ambiguousPage","message":"2 pages match,\npass page="}`, "metro: ambiguousPage: 2 pages match, pass page="},
		"code alone":   {409, `{"error":"exclusiveDebugger"}`, "metro: exclusiveDebugger"},
		"not JSON":     {500, `<html>`, "answered 500"},
		"no sources":   {404, `404 page not found`, "answered 404"},
		"redirect":     {302, ``, "answered 302"},
		"malformed":    {200, `{"nodes":`, "not a list"},
		"no nodes":     {200, `{}`, "not a list"},
		"wrong type":   {200, `{"nodes":[{"bounds":[1.5,2,3,4],"component":"A"}]}`, "not a list"},
		"too large":    {200, sourcesOf(tipCardNode) + strings.Repeat(" ", maxSourcesBody), "too large"},
		"nothing":      {200, `{"nodes":[]}`, "no views"},
		"nothing near": {200, sourcesOf(`{"bounds":[0,0,10,10],"component":"A","source":"a.tsx:1"}`), "lines up"},
	} {
		t.Run(name, func(t *testing.T) {
			ext := newMetroStub(t, c.body)
			ext.status = c.status
			s := reactServer(t, reactSim, tipCardUI(), ext.URL)
			resp, raw := reactUI(t, s, reactSim, "&react=1")
			if !strings.Contains(resp.ReactError, c.want) {
				t.Errorf("reactError = %q, want %q in it", resp.ReactError, c.want)
			}
			if len(resp.Nodes) != 1 || len(resp.Nodes[0].Children) != 2 || strings.Contains(raw, `"component"`) {
				t.Errorf("not the plain tree: %s", raw)
			}
			if s.exts.get("metro") == nil {
				t.Error("the registration was dropped")
			}
		})
	}
}

func TestUIReactErrorsKeepTheExtensionPrivate(t *testing.T) {
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	resp, raw := reactUI(t, reactServer(t, reactSim, tipCardUI(), gone.URL), reactSim, "&react=1")
	if !strings.Contains(resp.ReactError, "did not answer") {
		t.Errorf("reactError = %q", resp.ReactError)
	}
	if strings.Contains(raw, "127.0.0.1") || strings.Contains(raw, metroSecret) {
		t.Errorf("the answer names the extension's address or secret: %s", raw)
	}
}

func TestUIReactTimesOut(t *testing.T) {
	release := make(chan struct{})
	hung := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer hung.Close()
	defer close(release)
	s := reactServer(t, reactSim, tipCardUI(), hung.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	req := httptest.NewRequest(http.MethodGet, "/api/ui", nil)
	if got := s.reactNames(ctx, req, &fakeInspectorTarget{id: reactSim}, tipCardUI(), reactQuery{}); !strings.Contains(got, "timed out") {
		t.Errorf("reactError = %q", got)
	}
}

func TestAnnotateReactMatchesWithinTolerance(t *testing.T) {
	card := func(l, t, r, b int) []reactSource {
		return []reactSource{{Bounds: []int{l, t, r, b}, Component: "TipCard", Source: "TipCard.tsx:12"}}
	}
	for name, c := range map[string]struct {
		src  []reactSource
		want string
	}{
		"exact":        {card(48, 300, 1158, 700), "TipCard"},
		"2 px off":     {card(46, 302, 1160, 698), "TipCard"},
		"3 px off":     {card(48, 303, 1158, 700), ""},
		"3 px short":   {card(48, 300, 1158, 697), ""},
		"three edges":  {[]reactSource{{Bounds: []int{48, 300, 1158}, Component: "TipCard"}}, ""},
		"five edges":   {[]reactSource{{Bounds: []int{48, 300, 1158, 700, 0}, Component: "TipCard"}}, ""},
		"no component": {[]reactSource{{Bounds: []int{48, 300, 1158, 700}, Source: "TipCard.tsx:12"}}, ""},
		"same twice":   {append(card(48, 300, 1158, 700), card(47, 300, 1158, 700)...), "TipCard"},
		"two components": {append(card(48, 300, 1158, 700),
			reactSource{Bounds: []int{48, 300, 1158, 701}, Component: "Screen", Source: "Screen.tsx:3"}), ""},
		"two files": {append(card(48, 300, 1158, 700),
			reactSource{Bounds: []int{48, 300, 1158, 700}, Component: "TipCard", Source: "old/TipCard.tsx:12"}), ""},
	} {
		root := tipCardUI().Root
		n := annotateReact(root, c.src)
		if got := root.Children[0].Component; got != c.want || (n > 0) != (c.want != "") {
			t.Errorf("%s: component %q (named %d), want %q", name, got, n, c.want)
		}
	}

	// The window and a node with no area are never a component's.
	root := tipCardUI().Root
	root.Children = append(root.Children, &target.Node{Class: "Other"})
	if n := annotateReact(root, []reactSource{
		{Bounds: []int{0, 0, 1206, 2622}, Component: "App", Source: "App.tsx:1"},
		{Bounds: []int{0, 0, 1, 1}, Component: "Dot", Source: "Dot.tsx:1"},
	}); n != 0 {
		t.Errorf("named %d nodes, want none", n)
	}
}

func TestAnnotateReactLeavesComposeNamesAlone(t *testing.T) {
	root := tipCardUI().Root
	card, button := root.Children[0], root.Children[1]
	card.Composable, card.Source = "TipRow", "TipRow.kt:9"
	button.Composable = "Send"
	n := annotateReact(root, []reactSource{
		{Bounds: []int{48, 300, 1158, 700}, Component: "TipCard", Source: "TipCard.tsx:12"},
		{Bounds: []int{48, 800, 1158, 950}, Component: "SendButton", Source: "SendButton.tsx:4"},
	})
	if n != 0 || card.Composable != "TipRow" || card.Source != "TipRow.kt:9" || card.Component != "" ||
		button.Component != "" || button.Source != "" {
		t.Errorf("named %d: card %+v button %+v", n, card, button)
	}
}

func TestSafeSource(t *testing.T) {
	for _, ok := range []string{"App.tsx:1", "src/components/TipCard.tsx:12", "app/(tabs)/[id].tsx:3", "a b/c.js:20", "..a/b.ts:1"} {
		if !safeSource(ok) {
			t.Errorf("%q refused", ok)
		}
	}
	for _, bad := range []string{
		"", "App.tsx", "App.tsx:", ":3", "App.tsx:0", "App.tsx:-1", "App.tsx:+1", "App.tsx:1x", "App.tsx:99999999999999999999",
		"/etc/passwd:1", "../secret.ts:1", "src/../../x.ts:1", "./a.ts:1", "a//b.ts:1", "a/:1",
		`C:\app\a.ts:1`, `a\b.ts:1`, "file:///a.ts:1", "http://x/a.ts:1", "**/a.ts:1", "a?.ts:1", "{a,b}.ts:1", "a\n.ts:1",
		strings.Repeat("a", maxReactName) + ".ts:1",
	} {
		if safeSource(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
	// The name is still right when its file cannot be opened.
	root := tipCardUI().Root
	annotateReact(root, []reactSource{{Bounds: []int{48, 300, 1158, 700}, Component: "TipCard", Source: "../TipCard.tsx:12"}})
	if card := root.Children[0]; card.Component != "TipCard" || card.Source != "" {
		t.Errorf("card = %q %q", card.Component, card.Source)
	}
}
