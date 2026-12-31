package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/android"
	"github.com/bmcreations/loupe/internal/target/ios"
	"github.com/bmcreations/loupe/internal/target/revyl"
)

// A launch carries extensions that registered with "launch": true. With no
// with, it carries every one of them that its checks leave, and launches
// without the rest, saying why in each one's skipped. With names, it
// carries those or fails: nothing is launched until every named extension
// has answered and every answer has passed. Either way loupe asks each
// extension what the launch should carry by POSTing <its url>/launch-spec,
// and hands the answers to the target's LaunchWith. See docs/extensions.md,
// "Launch-time injection".

const (
	// launchSpecTimeout bounds one extension's answer. It may compile what
	// it hands back on its first call.
	launchSpecTimeout = 60 * time.Second
	// maxLaunchSpecBody bounds an extension's answer.
	maxLaunchSpecBody = 64 << 10
	// maxLaunchSpecError bounds how much of a refusal's body the error
	// repeats.
	maxLaunchSpecError = 512
	// launchWithTimeout is the device's budget for a launch with
	// extensions: the launch, the wait for the process, the pushes and
	// the attach. The extensions' answers have their own.
	launchWithTimeout = launchTimeout + time.Minute
)

// launchSpecClient calls extensions. It follows no redirect: the extension
// answers at the URL it registered, and a redirect is a failed answer.
var launchSpecClient = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// launchSpecRequest is what loupe POSTs to <extension url>/launch-spec.
type launchSpecRequest struct {
	Target     string `json:"target"`
	Platform   string `json:"platform"`
	Package    string `json:"package"`
	UDID       string `json:"udid,omitempty"`
	IOSVersion string `json:"iosVersion,omitempty"`
	Team       string `json:"team,omitempty"`
	ABI        string `json:"abi,omitempty"`
	SDK        int    `json:"sdk,omitempty"`
}

// launchSpecResponse is an extension's answer: env for an iOS simulator,
// env, files and marker for a physical iPhone, agent and reverse for
// Android, args and tunnel for a Revyl iOS simulator.
type launchSpecResponse struct {
	Env   map[string]string `json:"env"`
	Files []struct {
		Src string `json:"src"`
		Dst string `json:"dst"`
	} `json:"files"`
	Marker string `json:"marker"`
	Agent  *struct {
		SO      string            `json:"so"`
		Dex     string            `json:"dex"`
		Options map[string]string `json:"options"`
	} `json:"agent"`
	Reverse string `json:"reverse"`
	// Args are launch arguments, key and value pairs. Tunnel asks for a
	// tunnel from the session to the extension's registered tunnelUrl.
	Args   []string `json:"args"`
	Tunnel bool     `json:"tunnel"`
}

// launchWithError is a launch with extensions refused with status. plain
// keeps the launch's error codes off it: a refusal that wraps a camera error
// is not about the camera.
type launchWithError struct {
	status int
	err    error
	plain  bool
}

func (e *launchWithError) Error() string { return e.err.Error() }
func (e *launchWithError) Unwrap() error { return e.err }

func launchWithErrorf(status int, format string, a ...any) *launchWithError {
	return &launchWithError{status: status, err: fmt.Errorf(format, a...)}
}

// noExtensions is the with entry that names no extension. The registry
// refuses it as a name.
const noExtensions = "none"

// normalizeWith turns a launch's with into what the launch does: nil
// leaves the choice to loupe, and ["none"] becomes the empty list, which
// names no extension. none beside a name is an error.
func normalizeWith(w *[]string) (*[]string, error) {
	if w == nil {
		return nil, nil
	}
	if !slices.Contains(*w, noExtensions) {
		return w, nil
	}
	if len(*w) > 1 {
		return nil, errors.New("none cannot be combined with other names")
	}
	return &[]string{}, nil
}

// launchExtensions checks a launch's with list before arbitration: that t
// can launch with extensions and that each name is registered for launch,
// once. It returns the registrations it found, which the launch then
// uses, so one that is renewed or dropped meanwhile does not change it.
func (s *Server) launchExtensions(t target.Target, names []string) ([]*registeredExtension, *launchWithError) {
	if _, ok := t.(target.LaunchInjector); !ok {
		return nil, launchWithErrorf(http.StatusNotImplemented, "target %q cannot launch with extensions", t.ID())
	}
	seen := map[string]bool{}
	exts := make([]*registeredExtension, 0, len(names))
	for _, name := range names {
		if seen[name] {
			return nil, launchWithErrorf(http.StatusBadRequest, "extension %q is named twice in with", name)
		}
		seen[name] = true
		e := s.exts.get(name)
		if e == nil {
			return nil, launchWithErrorf(http.StatusBadRequest, "extension %q is not registered", name)
		}
		if !e.Launch {
			return nil, launchWithErrorf(http.StatusBadRequest, `extension %q did not register with "launch": true`, name)
		}
		exts = append(exts, e)
	}
	return exts, nil
}

// The reasons a launch gives for going ahead without an extension.
const (
	skipNoInjector    = "target cannot load extensions"
	skipArgsEnv       = "launch has args or env"
	skipRunning       = "app is running; relaunch to load it"
	skipNotDebuggable = "app is not debuggable"
	// A phone takes no relaunch, but a launch naming the extension
	// restarts the app.
	skipRunningNamed = "app is running; name the extension in with to restart the app with it"
)

// errDeclined is an extension's 204 to /launch-spec: it has nothing for
// this launch. The launch goes ahead without it, named or not.
var errDeclined = errors.New("declined")

// launchSpecs asks each extension in turn what a launch of pkg on t should
// carry and checks every answer. An extension that declines is skipped.
// Any other failure is an error when strict, which a launch naming its
// extensions is, and a skip with the failure as its reason when not.
func launchSpecs(ctx context.Context, t target.LaunchInjector, id, pkg string, exts []*registeredExtension, strict bool) ([]target.LaunchExtension, []target.LaunchedExtension, *launchWithError) {
	var skips []target.LaunchedExtension
	var facts target.LaunchFacts
	var err error
	timeout := agentTimeout
	af, appFacts := t.(target.AppLaunchFacter)
	if b, ok := t.(target.LaunchWithBudgeter); ok && appFacts {
		// A phone's facts can launch the app to find its team.
		timeout = max(timeout, b.LaunchWithBudget())
	}
	fctx, cancel := context.WithTimeout(ctx, timeout)
	if appFacts {
		facts, err = af.AppLaunchFacts(fctx, pkg)
	} else {
		facts, err = t.LaunchFacts(fctx)
	}
	cancel()
	if err != nil {
		if strict {
			return nil, nil, launchTargetError(pkg, err)
		}
		return nil, skipAll(exts, launchTargetError(pkg, err).Error()), nil
	}
	body, err := json.Marshal(launchSpecRequest{
		Target: id, Platform: facts.Platform, Package: pkg,
		UDID: facts.UDID, IOSVersion: facts.IOSVersion, Team: facts.Team, ABI: facts.ABI, SDK: facts.SDK,
	})
	if err != nil {
		return nil, nil, &launchWithError{status: http.StatusInternalServerError, err: err}
	}
	specs := make([]target.LaunchExtension, 0, len(exts))
	for _, e := range exts {
		le, err := launchSpec(ctx, e, body, facts.Platform)
		switch {
		case err == nil:
			specs = append(specs, le)
		case errors.Is(err, errDeclined):
			skips = append(skips, target.LaunchedExtension{Name: e.Name, Skipped: errDeclined.Error()})
		case strict:
			return nil, nil, launchWithErrorf(http.StatusBadGateway, "extension %s: %v", e.Name, err)
		default:
			skips = append(skips, target.LaunchedExtension{Name: e.Name, Skipped: err.Error()})
		}
	}
	if facts.Platform == target.LaunchIOSDevice {
		// What one answer cannot show alone: files and markers that
		// collide across extensions, and the launch's file count and size.
		if err := target.CheckPhoneLaunch(specs); err != nil {
			if strict {
				return nil, nil, launchWithErrorf(http.StatusBadGateway, "%v", err)
			}
			for _, le := range specs {
				skips = append(skips, target.LaunchedExtension{Name: le.Name, Skipped: err.Error()})
			}
			return nil, skips, nil
		}
	}
	return specs, skips, nil
}

// launchSpec is e's answer to body, checked for platform.
func launchSpec(ctx context.Context, e *registeredExtension, body []byte, platform string) (target.LaunchExtension, error) {
	spec, err := fetchLaunchSpec(ctx, e, body)
	if err != nil {
		return target.LaunchExtension{}, err
	}
	le := target.LaunchExtension{Name: e.Name, Env: spec.Env, Reverse: spec.Reverse, Marker: spec.Marker}
	for _, f := range spec.Files {
		le.Files = append(le.Files, target.LaunchFile{Src: f.Src, Dst: f.Dst})
	}
	if spec.Agent != nil {
		le.Agent = &target.LaunchAgent{SO: spec.Agent.SO, Dex: spec.Agent.Dex, Options: spec.Agent.Options}
	}
	if spec.Reverse != "" {
		// The extension's own registered port, never one it answered
		// with: a reverse to any other port would let it point the app
		// at something else on this Mac.
		le.ReversePort = extensionPort(e)
	}
	le.Args = spec.Args
	if spec.Tunnel {
		// The same rule as reverse: the tunnel goes to the port the
		// extension registered, never one it answers with.
		if e.tunnel == nil {
			return target.LaunchExtension{}, errors.New("tunnel: true needs a tunnelUrl at registration")
		}
		le.Tunnel, le.TunnelPort = true, tunnelPort(e)
	}
	if err := le.Validate(platform); err != nil {
		return target.LaunchExtension{}, err
	}
	return le, nil
}

// skipAll is exts, each skipped for reason.
func skipAll(exts []*registeredExtension, reason string) []target.LaunchedExtension {
	out := make([]target.LaunchedExtension, 0, len(exts))
	for _, e := range exts {
		out = append(out, target.LaunchedExtension{Name: e.Name, Skipped: reason})
	}
	return out
}

// fetchLaunchSpec POSTs body to e's /launch-spec, with none of loupe's
// credentials, and decodes a 2xx answer. A 204 is errDeclined. Anything
// else is an error naming what the extension said.
func fetchLaunchSpec(ctx context.Context, e *registeredExtension, body []byte) (*launchSpecResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, launchSpecTimeout)
	defer cancel()
	u := *e.target
	u.Path = strings.TrimSuffix(u.Path, "/") + "/launch-spec"
	u.RawPath = ""
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := launchSpecClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxLaunchSpecBody+1))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusNoContent {
		return nil, errDeclined
	}
	if resp.StatusCode/100 != 2 {
		msg := oneLine(b, maxLaunchSpecError)
		if msg == "" {
			msg = resp.Status
		}
		return nil, errors.New(msg)
	}
	if len(b) > maxLaunchSpecBody {
		return nil, fmt.Errorf("launch spec is over %d KiB", maxLaunchSpecBody>>10)
	}
	var spec launchSpecResponse
	if err := json.Unmarshal(b, &spec); err != nil {
		return nil, fmt.Errorf("launch spec: %v", err)
	}
	return &spec, nil
}

// extensionPort is the port of e's registered URL, its scheme's default
// when the URL names none.
func extensionPort(e *registeredExtension) int {
	if p, err := strconv.Atoi(e.target.Port()); err == nil {
		return p
	}
	if e.target.Scheme == "https" {
		return 443
	}
	return 80
}

// tunnelPort is the port of e's registered tunnelUrl, which registration
// requires to name one.
func tunnelPort(e *registeredExtension) int {
	p, _ := strconv.Atoi(e.tunnel.Port())
	return p
}

// oneLine is b with control characters as spaces, trimmed, and cut to at
// most max bytes, for an error message.
func oneLine(b []byte, max int) string {
	if len(b) > max {
		b = b[:max]
	}
	s := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, string(b))
	return strings.TrimSpace(strings.ToValidUTF8(s, ""))
}

// launchOutcome is what a launch did: the target's answer, whether it
// stopped a running process first, and each extension's part, skips
// included, by name.
type launchOutcome struct {
	Result     *target.LaunchResult
	Relaunched bool
	With       []target.LaunchedExtension
}

// launchApp launches req.Package on t with the extensions it can carry:
// named, the ones launchExtensions found for req.With, which it carries or
// fails; with req.With nil, every launch extension the checks leave. ctx
// has no deadline of its own: each extension's answer has
// launchSpecTimeout, and the device has timeout, or launchWithTimeout when
// extensions go along. An error is a *launchWithError for a launch that
// carried, or would have carried, extensions, and the target's own error
// for a plain launch.
//
// before, when not nil, runs once, just before the launch is sent to the
// device.
func (s *Server) launchApp(ctx context.Context, t target.Target, req InputRequest, named []*registeredExtension, timeout time.Duration, before func(context.Context) context.Context) (launchOutcome, error) {
	dispatch := func() {
		if before != nil {
			ctx = before(ctx)
			before = nil
		}
	}
	var out launchOutcome
	strict := req.With != nil && len(*req.With) > 0
	exts := named
	var skips []target.LaunchedExtension
	switch {
	case strict:
		if lerr := checkDebuggable(ctx, t, req.Package); lerr != nil {
			return out, lerr
		}
	case req.With == nil:
		exts, skips = s.defaultLaunchExtensions(ctx, t, req)
	}
	var specs []target.LaunchExtension
	if len(exts) > 0 {
		var more []target.LaunchedExtension
		var lerr *launchWithError
		specs, more, lerr = launchSpecs(ctx, t.(target.LaunchInjector), t.ID(), req.Package, exts, strict)
		if lerr != nil {
			return out, lerr
		}
		skips = append(skips, more...)
	}
	if s.remote.Holds(t.ID()) || (s.cloud != nil && s.cloud.NeedsReverseRelay(t.ID())) {
		// Firebase's (and any other cloud adb proxy's) reverse daemon may
		// run in a domain apps cannot connect to: see docs/extensions.md,
		// "Reverse on Firebase devices".
		for i := range specs {
			specs[i].Relay = specs[i].Reverse != ""
		}
	}
	if len(specs) > 0 {
		stopped := false
		if req.Relaunch {
			var lerr *launchWithError
			if stopped, lerr = stopForRelaunch(ctx, t, req.Package); lerr != nil {
				out.With = byName(skips)
				return out, lerr
			}
		}
		dispatch()
		res, lerr := launchWith(ctx, t.(target.LaunchInjector), req, specs, max(timeout, launchWithTimeout))
		if lerr == nil || !lerr.plain || strict {
			out.Relaunched = stopped
			if res != nil {
				out.Result, out.Relaunched = &res.LaunchResult, res.Relaunched || stopped
				out.With = res.With
			}
			out.With = byName(append(out.With, skips...))
			if lerr != nil {
				return out, lerr
			}
			return out, nil
		}
		// The app can take none of them, which a phone may find only at
		// the launch: launch it without them, as a check before would have.
		for _, le := range specs {
			skips = append(skips, target.LaunchedExtension{Name: le.Name, Skipped: lerr.Error()})
		}
	}
	out.With = byName(skips)
	dispatch()
	dctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var err error
	if opts := launchOptions(req); opts.Empty() {
		out.Result, err = t.(target.Launcher).Launch(dctx, req.Package, req.Activity)
	} else {
		// handleInput checked that t takes them.
		out.Result, out.Relaunched, err = t.(target.OptionLauncher).LaunchWithOptions(dctx, req.Package, req.Activity, opts)
	}
	return out, err
}

// stopForRelaunch stops a running app before a launch with extensions on
// Android, where am start alone brings the old process forward and the
// agents would attach to nothing new. A simulator's LaunchWith already
// stops the app. It reports whether an app was stopped.
func stopForRelaunch(ctx context.Context, t target.Target, pkg string) (bool, *launchWithError) {
	if t.Kind() == target.KindSimulator {
		return false, nil
	}
	finder, ok := t.(target.AppPIDFinder)
	term, ok2 := t.(target.Terminator)
	if !ok || !ok2 {
		return false, nil
	}
	cctx, cancel := context.WithTimeout(ctx, agentTimeout)
	defer cancel()
	if _, err := finder.AppPID(cctx, pkg); errors.Is(err, target.ErrAppNotRunning) {
		return false, nil
	} else if err != nil {
		return false, &launchWithError{status: http.StatusBadGateway, err: fmt.Errorf("relaunch %s: %w", pkg, err)}
	}
	if err := term.Terminate(cctx, pkg); err != nil {
		return false, &launchWithError{status: http.StatusBadGateway, err: fmt.Errorf("relaunch %s: stopping it: %w", pkg, err)}
	}
	return true, nil
}

// defaultLaunchExtensions is what a launch with no with carries: every
// launch extension, unless a check finds the launch cannot carry any, and
// then none, each skipped with the check's reason. The checks run before
// any extension is asked, and a target with no launch extension registered
// is asked nothing.
func (s *Server) defaultLaunchExtensions(ctx context.Context, t target.Target, req InputRequest) ([]*registeredExtension, []target.LaunchedExtension) {
	exts := s.exts.launchDefaults()
	if len(exts) == 0 {
		return nil, nil
	}
	if _, ok := t.(target.LaunchInjector); !ok {
		return nil, skipAll(exts, skipNoInjector)
	}
	if len(req.Args) > 0 || len(req.Env) > 0 {
		return nil, skipAll(exts, skipArgsEnv)
	}
	timeout := agentTimeout
	if t.Kind() == target.KindIOSDevice {
		// The check is two devicectl calls, which may wait out a wake.
		timeout = max(timeout, ios.DeviceInputDeadline())
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// Loading an extension into a running app would mean starting it
	// again, which only a relaunch, or on a phone a launch naming the
	// extension, asks for.
	if pf, ok := t.(target.AppPIDFinder); ok && !req.Relaunch {
		pid, err := pf.AppPID(cctx, req.Package)
		switch {
		case err == nil && pid > 0:
			return nil, skipAll(exts, skipRunning)
		case err != nil && !errors.Is(err, target.ErrAppNotRunning):
			return nil, skipAll(exts, err.Error())
		}
	}
	if rc, ok := t.(target.AppRunningChecker); ok && !req.Relaunch {
		running, err := rc.AppRunning(cctx, req.Package)
		switch {
		case err != nil:
			return nil, skipAll(exts, launchTargetError(req.Package, err).Error())
		case running:
			return nil, skipAll(exts, skipRunningNamed)
		}
	}
	if dc, ok := t.(target.DebuggableChecker); ok {
		d, err := dc.Debuggable(cctx, req.Package)
		switch {
		case err != nil:
			return nil, skipAll(exts, err.Error())
		case !d:
			return nil, skipAll(exts, skipNotDebuggable)
		}
	}
	return exts, nil
}

// checkDebuggable refuses a launch naming extensions of an app that cannot
// load an agent, before any extension is asked and before anything
// launches.
func checkDebuggable(ctx context.Context, t target.Target, pkg string) *launchWithError {
	dc, ok := t.(target.DebuggableChecker)
	if !ok {
		return nil
	}
	cctx, cancel := context.WithTimeout(ctx, agentTimeout)
	defer cancel()
	d, err := dc.Debuggable(cctx, pkg)
	switch {
	case err != nil:
		return &launchWithError{status: http.StatusBadGateway, err: err}
	case !d:
		return &launchWithError{status: http.StatusBadRequest, err: notDebuggable(pkg)}
	}
	return nil
}

// launchWith launches req.Package on t carrying specs, within budget.
func launchWith(ctx context.Context, t target.LaunchInjector, req InputRequest, specs []target.LaunchExtension, budget time.Duration) (*target.LaunchWithResult, *launchWithError) {
	if b, ok := t.(target.LaunchWithBudgeter); ok {
		budget = max(budget, b.LaunchWithBudget())
	}
	dctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	res, err := t.LaunchWith(dctx, req.Package, req.Activity, specs)
	if err == nil {
		return res, nil
	}
	if errors.Is(err, android.ErrNotDebuggable) {
		// The app was launched by now, without the agents.
		return nil, &launchWithError{status: http.StatusBadRequest, err: notDebuggable(req.Package)}
	}
	return nil, launchTargetError(req.Package, err)
}

// byName sorts with by extension name.
func byName(with []target.LaunchedExtension) []target.LaunchedExtension {
	slices.SortFunc(with, func(a, b target.LaunchedExtension) int { return strings.Compare(a.Name, b.Name) })
	return with
}

// launchTargetError is the status for an error from the target's side of a
// launch with extensions: its facts or its launch.
func launchTargetError(pkg string, err error) *launchWithError {
	switch {
	case errors.Is(err, target.ErrBadLaunchName):
		return &launchWithError{status: http.StatusBadRequest, err: err}
	case errors.Is(err, ios.ErrNotDevSigned):
		// Nothing an extension answers can reach the app.
		return &launchWithError{status: http.StatusBadRequest, err: notDevSigned(pkg), plain: true}
	case errors.Is(err, ios.ErrNoTeam):
		// plain, so it stays the 400 docs/agent-api.md gives it rather than
		// the plain launch's noCameraShim.
		return &launchWithError{status: http.StatusBadRequest, err: err, plain: true}
	case errors.Is(err, revyl.ErrTunnel):
		// plain, so a launch that named no extension goes ahead without
		// them rather than not at all.
		return &launchWithError{status: http.StatusBadGateway, err: err, plain: true}
	}
	return &launchWithError{status: http.StatusBadGateway, err: err}
}

// notDevSigned is a phone launch's refusal of an app dyld takes no
// environment for, in the words docs/extensions.md gives it.
type notDevSigned string

func (p notDevSigned) Error() string { return string(p) + " is not development-signed" }
func (notDevSigned) Unwrap() error   { return ios.ErrNotDevSigned }

// notDebuggable is a launch's refusal of an app run-as will not enter, in
// the words docs/extensions.md gives it.
type notDebuggable string

func (p notDebuggable) Error() string { return string(p) + " is not debuggable" }
func (notDebuggable) Unwrap() error   { return android.ErrNotDebuggable }

// launchWithTrace adds a launch's extensions to its trace record: the
// names it carried, and the ones it skipped with why.
func launchWithTrace(rec map[string]any, with []target.LaunchedExtension) map[string]any {
	var names []string
	skipped := map[string]string{}
	for _, e := range with {
		if e.Skipped != "" {
			skipped[e.Name] = e.Skipped
			continue
		}
		names = append(names, e.Name)
	}
	if len(names) > 0 {
		rec["with"] = names
	}
	if len(skipped) > 0 {
		rec["skipped"] = skipped
	}
	return rec
}
