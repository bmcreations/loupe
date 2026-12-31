package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// ready is the opt-in wait on a launch: ready=1 on POST /api/install and
// "ready" on a launch through POST /api/input. It samples what the target's
// target.ReadyHost reports until every signal has held, and sends the app no
// input. See "Waiting for a launched app" in docs/agent-api.md.

// Codes of a launch with ready that did not get there. ErrCodeExpectInvalid,
// ErrCodeExpectMissing, ErrCodeCanceled and ErrCodePromptBlocked are used too.
const (
	// ErrCodeNotForeground is a 504: the app was not in front in the last
	// sample. Front names what was, where the platform says.
	ErrCodeNotForeground = "notForeground"
	// ErrCodeNoTree is a 504: no sample read a view tree with a shown node.
	ErrCodeNoTree = "noTree"
	// ErrCodeUnsettled is a 504: the signals did not hold together over one
	// unchanging tree.
	ErrCodeUnsettled = "unsettled"
	// ErrCodeNotDrawn is a 504: an app started cold completed no new frame.
	ErrCodeNotDrawn = "notDrawn"
	// ErrCodeExited is a 504: the launched process ended during the wait.
	ErrCodeExited = "exited"
	// ErrCodeReadyUnsupported is a 501 sent before anything is installed or
	// launched: this target cannot say when an app is ready.
	ErrCodeReadyUnsupported = "readyUnsupported"
)

// capLaunchReady is /api/version's name for this wait. A hub asks a peer for
// it before forwarding ready: an older owner would ignore the parameter and
// answer 200 without waiting.
const capLaunchReady = "launch-ready"

// ReadyRequest is a launch's "ready" on POST /api/input. {} waits for the
// signals alone.
type ReadyRequest struct {
	// Expect is text the app's tree must hold, 1 to 256 bytes.
	Expect *string `json:"expect,omitempty"`
	// Ms is the deadline from the launch, 10000 by default, at most 120000.
	Ms *int `json:"ms,omitempty"`
}

// limits checks the request against /api/preview's limits and returns its
// deadline. name is how the caller spelled expect and ms.
func (q *ReadyRequest) limits(expectName, msName string) (time.Duration, *ErrorResponse) {
	if q.Expect != nil && (*q.Expect == "" || len(*q.Expect) > previewExpectMax) {
		return 0, &ErrorResponse{Error: fmt.Sprintf("%s must be 1 to %d bytes", expectName, previewExpectMax), Code: ErrCodeExpectInvalid}
	}
	if q.Ms == nil {
		return previewReadyDefault, nil
	}
	if *q.Ms <= 0 || int64(*q.Ms) > previewReadyMax.Milliseconds() {
		return 0, &ErrorResponse{Error: fmt.Sprintf("%s must be 1 to %d", msName, previewReadyMax.Milliseconds())}
	}
	return time.Duration(*q.Ms) * time.Millisecond, nil
}

// readyQuery is the ready an install's query asks for, nil for none. expect
// and readyMs imply ready=1.
func readyQuery(q url.Values) (*ReadyRequest, *ErrorResponse) {
	switch v := q.Get("ready"); v {
	case "", "0":
		if !q.Has("expect") && !q.Has("readyMs") {
			return nil, nil
		}
	case "1":
	default:
		// Ignoring it would answer as though the wait had happened.
		return nil, &ErrorResponse{Error: "?ready= must be 1"}
	}
	if q.Get("launch") != "1" {
		return nil, &ErrorResponse{Error: "?ready= waits for a launch: add launch=1"}
	}
	out := &ReadyRequest{}
	if q.Has("expect") {
		e := q.Get("expect")
		out.Expect = &e
	}
	if v := q.Get("readyMs"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			n = -1
		}
		out.Ms = &n
	}
	return out, nil
}

// ReadySignals is what a sample read. Drawn is absent where the target cannot
// say, and Text unless expect was sent.
type ReadySignals struct {
	Alive      bool  `json:"alive"`
	Foreground bool  `json:"foreground"`
	Drawn      *bool `json:"drawn,omitempty"`
	Tree       bool  `json:"tree"`
	Settled    bool  `json:"settled"`
	Text       *bool `json:"text,omitempty"`
}

// LaunchReady is the "ready" object of a launch that got there. Times are
// milliseconds from the launcher's return to the first sample that read each
// signal, or to the settling one.
type LaunchReady struct {
	// Readiness is "auto", or "text" when expect was sent.
	Readiness    string       `json:"readiness"`
	Signals      ReadySignals `json:"signals"`
	Samples      int          `json:"samples"`
	TookMs       int64        `json:"tookMs"`
	ForegroundMs int64        `json:"foregroundMs"`
	DrawnMs      *int64       `json:"drawnMs,omitempty"`
	SettledMs    int64        `json:"settledMs"`
	ExpectMs     *int64       `json:"expectMs,omitempty"`
	// DrawnOmitted says why an Android launch reports no drawn signal:
	// "alreadyRunning" or "noFrameSource".
	DrawnOmitted string `json:"drawnOmitted,omitempty"`
}

// ReadyFailed is every answer for a launch that was sent and did not become
// ready. The launch is not undone and not repeated.
type ReadyFailed struct {
	ErrorResponse
	Stage    string `json:"stage"`
	Launched bool   `json:"launched"`
	// Launch is the launch's own answer: /api/install's "launch" object, or
	// /api/input's 200 body.
	Launch  any           `json:"launch,omitempty"`
	Signals *ReadySignals `json:"signals,omitempty"`
	// Front is the app in front, with ErrCodeNotForeground, where known.
	Front   string `json:"front,omitempty"`
	Samples int    `json:"samples"`
	TookMs  int64  `json:"tookMs"`
}

// readyResult is a finished wait: ok, or else failed with its status.
type readyResult struct {
	ok     *LaunchReady
	status int
	failed ReadyFailed
}

// record is the result on the launch's trace record.
func (r readyResult) record() any {
	if r.ok != nil {
		return r.ok
	}
	f := r.failed
	return map[string]any{"code": f.Code, "signals": f.Signals, "front": f.Front, "samples": f.Samples, "tookMs": f.TookMs}
}

// writeFailed answers a wait that failed, with launch as the launch's answer.
func (r readyResult) writeFailed(w http.ResponseWriter, launch any) {
	r.failed.Launch = launch
	writeJSON(w, r.status, r.failed)
}

// readyHost is t's adapter, or why a launch on it cannot wait. It sends the
// device nothing that changes it.
func readyHost(ctx context.Context, t target.Target) (target.ReadyHost, error) {
	h, ok := t.(target.ReadyHost)
	if !ok {
		return nil, fmt.Errorf("target %q cannot say when a launched app is ready", t.ID())
	}
	cctx, cancel := context.WithTimeout(ctx, agentTimeout)
	defer cancel()
	if err := h.CheckReady(cctx); err != nil {
		return nil, err
	}
	return h, nil
}

// newWait is q's wait on a launch on t. It writes the answer and returns false
// for a target that cannot wait.
func (s *Server) newWait(w http.ResponseWriter, ctx context.Context, t target.Target, q *ReadyRequest, deadline time.Duration) (*launchWait, bool) {
	host, err := readyHost(ctx, t)
	if err != nil {
		writeJSON(w, http.StatusNotImplemented, ErrorResponse{Error: err.Error(), Code: ErrCodeReadyUnsupported})
		return nil, false
	}
	return &launchWait{s: s, t: t, host: host, expect: q.Expect, deadline: deadline}, true
}

// installWait is the wait ?ready= asks an install for, nil for none. It writes
// the answer and returns false when the request or the target cannot have one.
func (s *Server) installWait(w http.ResponseWriter, r *http.Request, t target.Target) (*launchWait, bool) {
	q, deadline, bad := installReady(r.URL.Query())
	switch {
	case bad != nil:
		writeJSON(w, http.StatusBadRequest, bad)
		return nil, false
	case q == nil:
		return nil, true
	}
	return s.newWait(w, r.Context(), t, q, deadline)
}

// installReady is readyQuery held to limits.
func installReady(values url.Values) (*ReadyRequest, time.Duration, *ErrorResponse) {
	q, bad := readyQuery(values)
	if q == nil || bad != nil {
		return nil, 0, bad
	}
	deadline, bad := q.limits("?expect=", "?readyMs=")
	return q, deadline, bad
}

// checkPeerReady asks a peer's owner for capLaunchReady before ready is
// forwarded to it. It writes the answer and returns false when the owner
// cannot be asked or does not have it.
func checkPeerReady(w http.ResponseWriter, ctx context.Context, pt *target.PeerTarget) bool {
	cctx, cancel := context.WithTimeout(ctx, agentTimeout)
	defer cancel()
	status, body, _, err := pt.Forward(cctx, http.MethodGet, "/api/version", nil, nil)
	if err != nil {
		if !writeOwnerError(w, err) {
			writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: err.Error()})
		}
		return false
	}
	var v VersionResponse
	if status != http.StatusOK || json.Unmarshal(body, &v) != nil || !slices.Contains(v.Capabilities, capLaunchReady) {
		writeJSON(w, http.StatusNotImplemented, ErrorResponse{
			Error: fmt.Sprintf("the server that owns target %q cannot wait for a launched app: update loupe there", pt.ID()),
			Code:  ErrCodeReadyUnsupported,
		})
		return false
	}
	return true
}

// checkAnswer holds the ready a peer's owner sent with a success to what a
// wait that got there says. A nil q asked for no wait and takes anything.
func (q *ReadyRequest) checkAnswer(got *LaunchReady, kind target.Kind) error {
	if q == nil {
		return nil
	}
	if got == nil {
		return errors.New("without ready, so it did not wait")
	}
	sig := got.Signals
	readiness, textOK := "auto", sig.Text == nil && got.ExpectMs == nil
	if q.Expect != nil {
		readiness, textOK = "text", sig.Text != nil && *sig.Text && got.ExpectMs != nil
	}
	var drawnOK bool
	if sig.Drawn != nil {
		drawnOK = *sig.Drawn && got.DrawnOmitted == ""
	} else {
		// Android says why it reports no draw.
		android := kind == target.KindEmulator || kind == target.KindDevice
		drawnOK = got.DrawnMs == nil && (!android || got.DrawnOmitted != "")
	}
	if got.Readiness != readiness || !textOK || !drawnOK || got.Samples < 1 ||
		!sig.Alive || !sig.Foreground || !sig.Tree || !sig.Settled {
		return errors.New("with a ready that does not show the launch got there")
	}
	return nil
}

// checkInstalled is checkAnswer on a peer owner's 200 for an install. A launch
// that failed had nothing to wait for, and carries no ready.
func (q *ReadyRequest) checkInstalled(body []byte, kind target.Kind) error {
	var got InstallResponse
	if err := json.Unmarshal(body, &got); err != nil {
		return fmt.Errorf("with an invalid install response: %w", err)
	}
	switch {
	case !got.OK || got.Launch == nil:
		return errors.New("without saying it installed and launched")
	case got.Launch.OK:
		return q.checkAnswer(got.Ready, kind)
	case got.Ready != nil:
		return errors.New("with a ready for a launch that failed")
	}
	return nil
}

// launchWait is one launch's wait on a target of this server, from before the
// launch is sent until it is answered.
type launchWait struct {
	s        *Server
	t        target.Target
	host     target.ReadyHost
	pkg      string
	expect   *string
	deadline time.Duration
	// c is who launched: a prompt that stops the wait is put to a person as
	// one that stops their input is.
	c inputCaller

	// watch is what a target.DrawnHost saw before the launch.
	watch    target.DrawWatch
	watchErr error
}

// beforeLaunch prepares the frame watch and passes it to this launch only.
func (w *launchWait) beforeLaunch(ctx context.Context) context.Context {
	if w == nil {
		return ctx
	}
	d, ok := w.host.(target.DrawnHost)
	if !ok {
		return ctx
	}
	cctx, cancel := context.WithTimeout(ctx, agentTimeout)
	defer cancel()
	w.watch, w.watchErr = bounded(cctx, func(ctx context.Context) (target.DrawWatch, error) {
		return d.WatchDraw(ctx, w.pkg)
	})
	if w.watchErr != nil || w.watch.AtLaunch == nil {
		return ctx
	}
	w.watchErr = errors.New("no frame baseline at launch dispatch")
	return w.watch.AtLaunch(ctx, func(err error) { w.watchErr = err })
}

// drawn is how this launch's drawn signal counts: fresh reads it, nil when
// there is nothing to read; required keeps the launch from being ready
// without it; omitted says why it is not reported.
func (w *launchWait) drawn(relaunched bool) (fresh func(context.Context, int) (bool, error), required bool, omitted string) {
	if _, ok := w.host.(target.DrawnHost); !ok {
		if k := w.t.Kind(); k == target.KindEmulator || k == target.KindDevice {
			return nil, false, "noFrameSource"
		}
		return nil, false, ""
	}
	if err := w.watchErr; err != nil {
		// Nothing says whether the app was running or whether its frames can
		// be read, so the draw stays required and is never shown.
		return func(context.Context, int) (bool, error) { return false, err }, true, ""
	}
	if w.watch.Fresh == nil {
		return nil, false, "noFrameSource"
	}
	if w.watch.Cold || relaunched {
		return w.watch.Fresh, true, ""
	}
	return w.watch.Fresh, false, "alreadyRunning"
}

// readySample is what one sample read.
type readySample struct {
	ReadySignals
	front  string
	exited bool
	prompt *target.Prompt
}

// androidTreeFrom checks every node because ParseUI merges windows, and
// any of them can supply the expected text while pkg stays top-resumed.
func androidTreeFrom(n *target.Node, pkg string) bool {
	if n == nil || n.AndroidPackage == "" || n.AndroidPackage != pkg {
		return false
	}
	for _, child := range n.Children {
		if !androidTreeFrom(child, pkg) {
			return false
		}
	}
	return true
}

// run waits for the launch out made, which returned at launched. ctx is the
// request's: a caller that goes away ends the wait.
func (w *launchWait) run(ctx context.Context, launched time.Time, out launchOutcome) readyResult {
	pid := 0
	if out.Result != nil {
		pid = out.Result.PID
	}
	fresh, drawnRequired, drawnOmitted := w.drawn(out.Relaunched)
	clock := w.s.previews.clock

	var (
		// sample is the one being read, last the last one the deadline did
		// not cut short, which decides a failure's code.
		sample, last                     readySample
		samples, complete                int
		cut, drawn, sawTree              bool
		foregroundAt, drawnAt, expectAt  time.Duration = -1, -1, -1
		autoHolding, autoProved, stopped bool
		autoAt                           time.Time
		autoKey, key                     string
	)
	loop := &settleLoop{
		interval: matchPollEvery, hold: previewHold, deadline: w.deadline, noLate: true,
		began: launched, now: clock, sleep: w.s.previews.wait,
		stop: func() bool {
			stopped = ctx.Err() != nil
			return stopped
		},
	}
	read := func(start time.Time) sampled {
		samples++
		sample = readySample{}
		if w.expect != nil {
			sample.Text = new(bool)
		}
		// Every read of the sample shares what is left of the deadline.
		rctx, cancel := context.WithTimeout(ctx, max(w.deadline-start.Sub(launched), 0))
		defer func() {
			cut = rctx.Err() != nil
			cancel()
		}()

		alive, err := bounded(rctx, func(ctx context.Context) (bool, error) {
			return w.host.AppAlive(ctx, w.pkg, pid)
		})
		if err == nil && !alive {
			sample.exited = true
			return sampled{done: true}
		}
		sample.Alive = err == nil

		// A USB phone identifies the app from the same dump Inspect returns.
		// Keep that pair local to this sample, even across concurrent waits.
		host := w.host
		if h, ok := host.(interface{ ReadySample() target.ReadyHost }); ok {
			host = h.ReadySample()
		}
		front, err := bounded(rctx, host.FrontApp)
		if err == nil {
			sample.front = front
			sample.Foreground = front != "" && front == w.pkg
		}

		// A tree that cannot be read, "no frontmost application" included,
		// fails the sample and not the wait.
		ui, err := bounded(rctx, host.Inspect)
		key = ""
		if err == nil && ui != nil {
			// A permission controller can own the tree. Still check it for
			// prompts even when it cannot count toward readiness.
			kind := w.t.Kind()
			android := kind == target.KindDevice || kind == target.KindEmulator
			sample.Tree = (!android || androidTreeFrom(ui.Root, w.pkg)) && treeShown(ui.Root)
			if sample.Tree {
				key = treeSignature(ui)
			}
			p, perr := bounded(rctx, func(ctx context.Context) (*target.Prompt, error) {
				return w.s.promptIn(ctx, w.t, ui), nil
			})
			if perr == nil && p != nil {
				sample.prompt = p
				return sampled{done: true}
			}
		}
		if w.expect != nil {
			*sample.Text = sample.Tree && treeHas(ui.Root, *w.expect)
		}

		if fresh != nil && !drawn {
			ok, err := bounded(rctx, func(ctx context.Context) (bool, error) { return fresh(ctx, pid) })
			drawn = err == nil && ok
		}
		if fresh != nil && (drawnRequired || drawn) {
			d := drawn
			sample.Drawn = &d
		}

		// A read the context ended proves nothing, the prompt probe least: it
		// finds no prompt when it is cut off.
		pass := rctx.Err() == nil && sample.Alive && sample.Foreground && sample.Tree &&
			(!drawnRequired || drawn) && (sample.Text == nil || *sample.Text)
		return sampled{pass: pass, key: key}
	}
	seen := func(end time.Time, since time.Duration) {
		if !cut || complete == 0 {
			last = sample
		}
		if !cut {
			complete++
		}
		sawTree = sawTree || sample.Tree
		first := func(at *time.Duration, seen bool) {
			if seen && *at < 0 {
				*at = since
			}
		}
		first(&foregroundAt, sample.Foreground)
		first(&drawnAt, drawn)
		first(&expectAt, sample.Text != nil && *sample.Text)
		// auto is every signal but the text, over one tree. Only a run of it
		// that held lets a deadline blame the text, as in /api/preview.
		switch auto := sample.Alive && sample.Foreground && sample.Tree && (!drawnRequired || drawn); {
		case cut:
			// The deadline cut the reads: they say nothing about the screen.
		case !auto:
			autoHolding, autoProved = false, false
		case !autoHolding || key != autoKey:
			autoHolding, autoAt, autoKey, autoProved = true, end, key, false
		case end.Sub(autoAt) >= previewHold && since <= w.deadline:
			autoProved = true
		}
	}

	end, _ := loop.run(ctx, read, seen)
	took := clock().Sub(launched)
	signals := func(s readySample) ReadySignals {
		out := s.ReadySignals
		if fresh != nil && (drawnRequired || drawn) {
			d := drawn
			out.Drawn = &d
		}
		return out
	}
	// A reported drawn needs no reason for being absent.
	omitted := drawnOmitted
	if drawn {
		omitted = ""
	}

	if end == loopSettled {
		sig := signals(sample)
		sig.Settled = true
		ok := &LaunchReady{
			Readiness: "auto", Signals: sig, Samples: samples, TookMs: took.Milliseconds(),
			ForegroundMs: foregroundAt.Milliseconds(), SettledMs: took.Milliseconds(), DrawnOmitted: omitted,
		}
		if sig.Drawn != nil && drawnAt >= 0 {
			ms := drawnAt.Milliseconds()
			ok.DrawnMs = &ms
		}
		if w.expect != nil {
			ms := expectAt.Milliseconds()
			ok.Readiness, ok.ExpectMs = "text", &ms
		}
		return readyResult{ok: ok}
	}

	fail := func(status int, code, msg string, s readySample) readyResult {
		sig := signals(s)
		return readyResult{status: status, failed: ReadyFailed{
			ErrorResponse: ErrorResponse{Error: msg, Code: code},
			Stage:         "ready", Launched: true, Signals: &sig,
			Samples: samples, TookMs: took.Milliseconds(),
		}}
	}
	switch {
	case sample.exited:
		// Alive is false in the sample that found it gone, which read nothing
		// else.
		s := last
		s.Alive = false
		return fail(http.StatusGatewayTimeout, ErrCodeExited, "the app's process ended while waiting for it to be ready", s)
	case sample.prompt != nil:
		r := fail(http.StatusConflict, ErrCodePromptBlocked, promptInstruction(sample.prompt), sample)
		r.failed.Prompt = promptInfo(sample.prompt)
		w.s.askPerson(w.t, w.c, sample.prompt)
		return r
	case stopped:
		return fail(http.StatusConflict, ErrCodeCanceled, "the request was canceled while waiting", last)
	}
	within := fmt.Sprintf("within %d ms of the launch", w.deadline.Milliseconds())
	switch {
	case !last.Foreground:
		r := fail(http.StatusGatewayTimeout, ErrCodeNotForeground, "the app was not in front "+within, last)
		r.failed.Front = last.front
		return r
	case !sawTree:
		return fail(http.StatusGatewayTimeout, ErrCodeNoTree, "no view tree with a shown node was read "+within, last)
	case drawnRequired && !drawn:
		msg := "the app completed no new frame " + within
		if w.watchErr != nil {
			msg = "the frame baseline could not be read before the launch, so no new frame was shown " + within
		}
		return fail(http.StatusGatewayTimeout, ErrCodeNotDrawn, msg, last)
	case w.expect != nil && autoProved && expectAt < 0:
		return fail(http.StatusGatewayTimeout, ErrCodeExpectMissing, "the app held still, but its tree never held the expected text", last)
	}
	return fail(http.StatusGatewayTimeout, ErrCodeUnsettled, "the app was not ready over one unchanging tree "+within, last)
}

// bounded runs read and gives up when ctx ends, so a read that ignores its
// context cannot outlast the deadline. An abandoned read finishes on its own
// goroutine and its result is dropped.
func bounded[T any](ctx context.Context, read func(context.Context) (T, error)) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	type got struct {
		v   T
		err error
	}
	ch := make(chan got, 1)
	go func() {
		v, err := read(ctx)
		ch <- got{v, err}
	}()
	select {
	case g := <-ch:
		return g.v, g.err
	case <-ctx.Done():
		return zero, ctx.Err()
	}
}
