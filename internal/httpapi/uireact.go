package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// metroExtension is the extension that answers /sources, by the name it
// registers under.
const metroExtension = "metro"

const (
	// reactTimeout bounds the /sources call. It sits inside agentTimeout, so
	// an extension that hangs still leaves time to answer with the plain tree.
	reactTimeout = 4 * time.Second
	// maxSourcesBody caps the /sources answer. A 371-view screen measured
	// under 50 KB.
	maxSourcesBody = 1 << 20
	// reactTolerance is how far, in device pixels, an edge React Native
	// measures may sit from the same edge in the accessibility tree. On a
	// still screen they never differed by more.
	reactTolerance = 2
	// maxReactName bounds a component name, a source and a page id.
	maxReactName = 512
)

// reactQuery is what /api/ui?react=1 passes on to the extension: the page
// to read, its optional identity and the port Metro listens on.
type reactQuery struct {
	page, pageIdentity, metro string
}

// parseReactQuery only reads the Metro parameters for react=1.
func parseReactQuery(q url.Values) (rq reactQuery, on bool, err error) {
	if q.Get("react") != "1" {
		return reactQuery{}, false, nil
	}
	rq = reactQuery{page: q.Get("page"), pageIdentity: q.Get("pageIdentity"), metro: q.Get("metro")}
	if len(rq.page) > maxReactName || strings.ContainsFunc(rq.page, isControl) {
		return reactQuery{}, false, errors.New("page is not a Metro page id")
	}
	if q.Has("pageIdentity") && (rq.page == "" || len(q["pageIdentity"]) != 1 || rq.pageIdentity == "" ||
		len(rq.pageIdentity) > maxReactName || strings.ContainsFunc(rq.pageIdentity, isControl)) {
		return reactQuery{}, false, errors.New("pass page= and its pageIdentity from the Metro page list")
	}
	if rq.metro != "" {
		if port, err := strconv.Atoi(rq.metro); err != nil || port < 1024 || port > 65535 {
			return reactQuery{}, false, errors.New("metro must be a port from 1024 to 65535")
		}
	}
	return rq, true, nil
}

func isControl(r rune) bool { return r < 0x20 || r == 0x7f }

// reactSource is one view the extension attributes to a component.
type reactSource struct {
	// Bounds is a slice because encoding/json pads or cuts an array of the
	// wrong length without an error.
	Bounds    []int  `json:"bounds"`
	Component string `json:"component"`
	Source    string `json:"source"`
}

// reactNames names the nodes under ui after the React components that
// rendered them. What went wrong comes back as a string for
// UIResponse.ReactError rather than failing the request.
//
// Asking attaches a debugger to the app, so everything that could make the
// answer wrong or unwelcome is refused before the extension hears of it.
func (s *Server) reactNames(ctx context.Context, r *http.Request, t target.Target, ui *target.UI, rq reactQuery) string {
	// A share reaches /api/ui but no extension, and this must not be a way in.
	if c := credOf(r); c.scope() != nil || c.bound != "" {
		return "a share link cannot read React sources"
	}
	if _, peer := t.(*target.PeerTarget); peer {
		return "ask the loupe server that owns this device: its Metro extension is the one that can see the app"
	}
	var e *registeredExtension
	if s.exts != nil {
		e = s.exts.get(metroExtension)
	}
	if e == nil {
		return "the metro extension is not registered"
	}
	// Only a simulator's name can be matched to a page. An Android page
	// carries the model, which two devices can share.
	if rq.page == "" && !strings.HasPrefix(t.ID(), "sim:") {
		return "name the app with page=: GET /api/ext/metro/pages lists them"
	}
	if ui.Root == nil || ui.Width <= 0 {
		return "the screen has no size to match against"
	}
	sources, err := fetchReactSources(ctx, e, t.ID(), ui.Width, rq)
	if err != nil {
		return err.Error()
	}
	if len(sources) == 0 {
		return "the page has no views from project components"
	}
	if annotateReact(ui.Root, sources) == 0 {
		return "no view lines up with a component: read again once the screen is still, and check the page is the app in front"
	}
	return ""
}

// fetchReactSources asks e which component rendered each view on id's
// screen. Its errors go to the caller, so they never carry e's URL or secret.
func fetchReactSources(ctx context.Context, e *registeredExtension, id string, width int, rq reactQuery) ([]reactSource, error) {
	ctx, cancel := context.WithTimeout(ctx, reactTimeout)
	defer cancel()
	q := url.Values{}
	if rq.metro != "" {
		q.Set("metro", rq.metro)
	}
	if rq.pageIdentity != "" {
		// An older extension would ignore pageIdentity on /sources. Check
		// this registration supports it, even if it changed since the pick.
		b, err := metroGet(ctx, e, "/pages", q)
		if err != nil {
			return nil, err
		}
		type page struct{ ID, Identity string }
		var list struct {
			Pages []page
		}
		if json.Unmarshal(b, &list) != nil || !slices.ContainsFunc(list.Pages, func(p page) bool {
			return p.ID == rq.page && p.Identity == rq.pageIdentity
		}) {
			return nil, errors.New("metro: pageChanged: choose the app again")
		}
		// Metrobridge checks again against the page it will actually use.
		q.Set("pageIdentity", rq.pageIdentity)
	}
	q.Set("target", id)
	q.Set("width", strconv.Itoa(width))
	if rq.page != "" {
		q.Set("page", rq.page)
	}
	b, err := metroGet(ctx, e, "/sources", q)
	if err != nil {
		return nil, err
	}
	var body struct {
		Nodes *[]reactSource `json:"nodes"`
	}
	if json.Unmarshal(b, &body) != nil || body.Nodes == nil {
		return nil, errors.New("the metro extension's answer is not a list of nodes")
	}
	return *body.Nodes, nil
}

func metroGet(ctx context.Context, e *registeredExtension, path string, q url.Values) ([]byte, error) {
	u := *e.target
	u.Path = strings.TrimSuffix(u.Path, "/") + path
	u.RawPath = ""
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, errors.New("the metro extension did not answer")
	}
	if e.secret != "" {
		req.Header.Set(proxySecretHeader, e.secret)
	}
	resp, err := launchSpecClient.Do(req)
	if err != nil {
		return nil, noReactAnswer(ctx)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxSourcesBody+1))
	if err != nil {
		return nil, noReactAnswer(ctx)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, reactRefusal(resp.StatusCode, b)
	}
	if len(b) > maxSourcesBody {
		return nil, errors.New("the metro extension's answer is too large")
	}
	return b, nil
}

func noReactAnswer(ctx context.Context) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return errors.New("the metro extension timed out")
	}
	return errors.New("the metro extension did not answer")
}

// reactRefusal is the extension's own {"error", "message"}, or the status
// when it sent neither.
func reactRefusal(status int, b []byte) error {
	var body struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(b, &body)
	code, msg := oneLine([]byte(body.Error), 64), oneLine([]byte(body.Message), 300)
	switch {
	case code != "" && msg != "":
		return fmt.Errorf("metro: %s: %s", code, msg)
	case code != "" || msg != "":
		return fmt.Errorf("metro: %s", code+msg)
	}
	return fmt.Errorf("the metro extension answered %d", status)
}

// annotateReact sets Component and Source on the nodes under root whose
// bounds match a source's, and returns how many it named.
//
// A node two different components match stays unnamed: a wrong file is worse
// than none, and the page also reports views that are covered or hidden. So
// does one Compose has already named, and root itself, which is the window.
func annotateReact(root *target.Node, sources []reactSource) int {
	usable := make([]reactSource, 0, len(sources))
	for _, src := range sources {
		if len(src.Bounds) != 4 || src.Bounds[2] <= src.Bounds[0] || src.Bounds[3] <= src.Bounds[1] {
			continue
		}
		if src.Component == "" || len(src.Component) > maxReactName || strings.ContainsFunc(src.Component, isControl) {
			continue
		}
		if !safeSource(src.Source) {
			src.Source = ""
		}
		usable = append(usable, src)
	}
	named := 0
	var walk func(n *target.Node)
	walk = func(n *target.Node) {
		if n != root && n.Composable == "" && n.Source == "" {
			if src := reactMatch(n.Bounds, usable); src != nil {
				n.Component, n.Source = src.Component, src.Source
				named++
			}
		}
		for _, c := range n.Children {
			walk(c)
		}
	}
	walk(root)
	return named
}

// reactMatch returns the source whose bounds are b's, or nil when none is or
// when those that are disagree.
func reactMatch(b [4]int, sources []reactSource) *reactSource {
	if b[2] <= b[0] || b[3] <= b[1] {
		return nil
	}
	var found *reactSource
	for i := range sources {
		src := &sources[i]
		if !near(b, src.Bounds) {
			continue
		}
		if found != nil && (found.Component != src.Component || found.Source != src.Source) {
			return nil
		}
		found = src
	}
	return found
}

func near(b [4]int, s []int) bool {
	for i, v := range b {
		// Compared both ways rather than subtracted: s is the extension's,
		// and a huge value would overflow.
		if s[i] < v-reactTolerance || s[i] > v+reactTolerance {
			return false
		}
	}
	return true
}

// safeSource reports whether source is "path:line" with a path an editor may
// look up in its workspace: relative, inside it, and free of glob characters.
func safeSource(source string) bool {
	i := strings.LastIndexByte(source, ':')
	if i <= 0 || len(source) > maxReactName {
		return false
	}
	path, line := source[:i], source[i+1:]
	if strings.Trim(line, "0123456789") != "" {
		return false
	}
	if n, err := strconv.Atoi(line); err != nil || n < 1 {
		return false
	}
	if strings.ContainsAny(path, `\:*?{}`) || strings.ContainsFunc(path, isControl) {
		return false
	}
	for _, part := range strings.Split(path, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}
