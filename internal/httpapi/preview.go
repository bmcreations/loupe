package httpapi

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/android"
	"github.com/bmcreations/loupe/internal/target/android/apksim"
)

// Preview error codes. A failed POST /api/preview carries one, or the
// package manager's own code at stage install.
const (
	ErrCodePreviewUnsupported = "previewUnsupported"
	ErrCodeTicketRequired     = "ticketRequired"
	ErrCodeTicketUnknown      = "ticketUnknown"
	ErrCodeSuperseded         = "superseded"
	ErrCodeExpectInvalid      = "expectInvalid"
	ErrCodeCanceled           = "canceled"
	ErrCodeShutdown           = "shutdown"
	ErrCodeEngineExited       = "engineExited"
	ErrCodeCrashed            = "crashed"
	ErrCodeNotReady           = "notReady"
	ErrCodeExpectMissing      = "expectMissing"
	// ErrCodeStale is an install or launch through another route while the
	// run was under way.
	ErrCodeStale = "stale"
)

const (
	previewExpectMax    = 256
	previewReadyDefault = 10 * time.Second
	previewReadyMax     = 2 * time.Minute
	previewInterval     = 25 * time.Millisecond
	previewHold         = 250 * time.Millisecond
	previewFatalEvery   = time.Second
	previewBootBound    = 60 * time.Second
	previewWaitMax      = 30 * time.Second
)

// PreviewStartResponse answers POST /api/preview/start.
type PreviewStartResponse struct {
	Ticket string `json:"ticket"`
	Start  uint64 `json:"start"`
	// Prewarm is booting, running, or skipped while a preview prepares.
	Prewarm string `json:"prewarm"`
}

// PreviewTook is a preview's stage timings, in milliseconds.
type PreviewTook struct {
	Stop    int64 `json:"stop"`
	Boot    int64 `json:"boot"`
	Install int64 `json:"install"`
	Launch  int64 `json:"launch"`
	Ready   int64 `json:"ready"`
	Total   int64 `json:"total"`
}

// PreviewReady answers a POST /api/preview whose build is verified ready.
type PreviewReady struct {
	State string `json:"state"`
	// Readiness is auto, or text when expect was sent and found.
	Readiness string      `json:"readiness"`
	SHA256    string      `json:"sha256"`
	Package   string      `json:"package"`
	Start     uint64      `json:"start"`
	Reused    bool        `json:"reused"`
	Restarted bool        `json:"restarted"`
	Samples   int         `json:"samples"`
	TookMs    PreviewTook `json:"tookMs"`
}

// PreviewSignals is the last readiness sample of a run that failed at stage
// ready: which part of the rule never held.
type PreviewSignals struct {
	Engine  bool  `json:"engine"`
	Answers bool  `json:"answers"`
	Drawn   bool  `json:"drawn"`
	Tree    bool  `json:"tree"`
	Fatal   bool  `json:"fatal"`
	Text    *bool `json:"text,omitempty"`
}

// PreviewFailed answers a POST /api/preview that did not reach ready, with
// the failing stage's status.
type PreviewFailed struct {
	ErrorResponse
	State       string          `json:"state"`
	Stage       string          `json:"stage"`
	SHA256      string          `json:"sha256,omitempty"`
	Package     string          `json:"package,omitempty"`
	Start       uint64          `json:"start"`
	LatestStart uint64          `json:"latestStart"`
	Signals     *PreviewSignals `json:"signals,omitempty"`
}

// PreviewStatus answers GET /api/preview.
type PreviewStatus struct {
	// State is none, preparing, ready, failed, stale or unconfirmed.
	State       string `json:"state"`
	SHA256      string `json:"sha256,omitempty"`
	Package     string `json:"package,omitempty"`
	Readiness   string `json:"readiness,omitempty"`
	Start       uint64 `json:"start"`
	LatestStart uint64 `json:"latestStart"`
	Match       *bool  `json:"match,omitempty"`
	// StaleBy is install, launch or shutdown.
	StaleBy string `json:"staleBy,omitempty"`
	Stage   string `json:"stage,omitempty"`
	Code    string `json:"code,omitempty"`
	Error   string `json:"error,omitempty"`
	Seq     int64  `json:"seq"`
}

// previewRecord is what a target's last preview left.
type previewRecord struct {
	state, sha, pkg, readiness string
	start, bootSeq             uint64
	pid                        int
	staleBy                    string
	stage, code, err           string
}

type previewState struct {
	lock  chan struct{}
	start uint64
	// key signs this state's tickets. A new state, after an unregister or
	// a restart, has a new key, so older tickets read as unknown.
	key []byte
	// runs holds each POST past step 1 and the cancel a newer ticket ends
	// it with. Two POSTs of one ticket are two runs.
	runs    map[*previewRun]context.CancelFunc
	rec     previewRecord
	seq     int64
	changed chan struct{}
	// preparing and armed are the flag lifeInFlight reads and the reopen
	// guard's token, owned by the run owner.
	preparing bool
	armed     time.Time
	owner     *previewRun
	// outside counts installs and launches through other routes, at their
	// start and at their end, and busy is how many are running.
	outside uint64
	busy    int
}

// previewStore holds every apksim target's tickets, record and guard. Its
// zero value is ready to use. Its lock may be held while taking the
// manager's, never the other way round.
type previewStore struct {
	mu   sync.Mutex
	byID map[string]*previewState
	// step, when set, runs at every checkpoint (tests).
	step func(id, stage string)
	// now and sleep stand in for the clock in tests.
	now   func() time.Time
	sleep func(ctx context.Context, d time.Duration) error
	// alive tests a pid with signal 0; tests replace it.
	alive func(pid int) bool
}

func (p *previewStore) pidAlive(pid int) bool {
	if p.alive != nil {
		return p.alive(pid)
	}
	return target.SignalPID(pid, 0) == nil
}

func (p *previewStore) stateLocked(id string) *previewState {
	if p.byID == nil {
		p.byID = map[string]*previewState{}
	}
	st := p.byID[id]
	if st == nil {
		st = &previewState{
			lock: make(chan struct{}, 1), key: make([]byte, 32),
			runs:    map[*previewRun]context.CancelFunc{},
			changed: make(chan struct{}), seq: time.Now().UnixMilli(),
		}
		_, _ = rand.Read(st.key)
		p.byID[id] = st
	}
	return st
}

// bumpLocked wakes every GET waiting on st.
func (st *previewState) bumpLocked() {
	st.seq = max(st.seq+1, time.Now().UnixMilli())
	close(st.changed)
	st.changed = make(chan struct{})
}

// preparing reports whether a preview of id is between its point of no
// return and its end. lifeInFlight reads it, so start=1 and a boot leave
// the guard the preview armed.
func (p *previewStore) preparing(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.byID[id]
	return st != nil && st.preparing
}

// drop forgets id's tickets, record and counters, and ends its runs.
func (p *previewStore) drop(id string) {
	p.mu.Lock()
	st := p.byID[id]
	delete(p.byID, id)
	p.mu.Unlock()
	if st != nil {
		for _, cancel := range st.runs {
			cancel()
		}
		close(st.changed)
	}
}

// stale marks a ready record stale: an install or a launch of another
// package that did not come through the preview.
func (p *previewStore) stale(id, by, pkg string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	staleLocked(p.byID[id], by, pkg)
}

func staleLocked(st *previewState, by, pkg string) {
	if st == nil || st.rec.state != "ready" || (by == "launch" && pkg == st.rec.pkg) {
		return
	}
	st.rec.state, st.rec.staleBy = "stale", by
	st.bumpLocked()
}

// outside marks an install or launch on id that did not come from
// /api/preview, until the returned end runs. A preview under way meanwhile
// fails with stale rather than publish. ok says the change took, which
// makes a ready record stale.
func (p *previewStore) outside(id string) (end func(by, pkg string, ok bool)) {
	if !strings.HasPrefix(id, apksim.Prefix) {
		return func(string, string, bool) {}
	}
	p.mu.Lock()
	st := p.stateLocked(id)
	st.outside++
	st.busy++
	p.mu.Unlock()
	return func(by, pkg string, ok bool) {
		p.mu.Lock()
		defer p.mu.Unlock()
		st.outside++
		st.busy--
		if ok {
			staleLocked(st, by, pkg)
		}
	}
}

func (p *previewStore) clock() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

func (p *previewStore) wait(ctx context.Context, d time.Duration) error {
	if p.sleep != nil {
		return p.sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ticketLocked is start's ticket for id: the start and a MAC over it, so a
// ticket of any age reads back without a table of issued ones.
func (st *previewState) ticketLocked(id string, start uint64) string {
	b := binary.BigEndian.AppendUint64(nil, start)
	return "pv_" + hex.EncodeToString(append(b, st.macLocked(id, b)...))
}

// startOfLocked returns the start ticket was issued for, or false for one
// this state did not sign.
func (st *previewState) startOfLocked(id, ticket string) (uint64, bool) {
	raw, err := hex.DecodeString(strings.TrimPrefix(ticket, "pv_"))
	if !strings.HasPrefix(ticket, "pv_") || err != nil || len(raw) != 8+16 {
		return 0, false
	}
	if !hmac.Equal(raw[8:], st.macLocked(id, raw[:8])) {
		return 0, false
	}
	return binary.BigEndian.Uint64(raw[:8]), true
}

func (st *previewState) macLocked(id string, start []byte) []byte {
	m := hmac.New(sha256.New, st.key)
	m.Write([]byte(id))
	m.Write([]byte{0})
	m.Write(start)
	return m.Sum(nil)[:16]
}

// previewTarget answers 501 for anything but a local apksim target that
// can be previewed, and returns its probe otherwise.
func (s *Server) previewTarget(w http.ResponseWriter, r *http.Request) (target.Target, target.PreviewHost, bool) {
	t, ok := s.agentTarget(w, r)
	if !ok {
		return nil, nil, false
	}
	host, isHost := t.(target.PreviewHost)
	_, isPeer := t.(*target.PeerTarget)
	if isPeer || !isHost || !strings.HasPrefix(t.ID(), apksim.Prefix) {
		writeJSON(w, http.StatusNotImplemented, ErrorResponse{
			Error: fmt.Sprintf("%s cannot take a preview; only a local Android Simulator (apksim:) can", t.ID()),
			Code:  ErrCodePreviewUnsupported,
		})
		return nil, nil, false
	}
	return t, host, true
}

// handlePreviewStart is POST /api/preview/start?target=apksim:<name>, called
// when a build starts. It boots the simulator in the background, as the boot
// route's wait=0 does, and issues the target's newest ticket, which cancels
// any older preview still in flight.
func (s *Server) handlePreviewStart(w http.ResponseWriter, r *http.Request) {
	t, _, ok := s.previewTarget(w, r)
	if !ok {
		return
	}
	id := t.ID()
	c := s.inputCaller(r, id)
	if refused := s.mayAct(r, id, "preview", c); refused != nil {
		writeJSON(w, http.StatusConflict, refused)
		return
	}
	prewarm, ok := s.previewPrewarm(w, r, t, c)
	if !ok {
		return
	}
	p := &s.previews
	p.mu.Lock()
	st := p.stateLocked(id)
	st.start++
	start := st.start
	ticket := st.ticketLocked(id, start)
	for run, cancel := range st.runs {
		if run.start < start {
			cancel()
		}
	}
	st.bumpLocked()
	p.mu.Unlock()
	rec := map[string]any{"kind": "agent", "target": id, "action": "preview-start", "start": start, "prewarm": prewarm}
	c.annotate(rec)
	s.trace.Record(rec)
	writeJSON(w, http.StatusOK, PreviewStartResponse{Ticket: ticket, Start: start, Prewarm: prewarm})
}

// previewPrewarm boots t as the boot route with wait=0 does, lifting the
// shut-down guard, and says what it did. A preview that is preparing is
// left alone. It has written the refusal when it returns false.
func (s *Server) previewPrewarm(w http.ResponseWriter, r *http.Request, t target.Target, c inputCaller) (string, bool) {
	id := t.ID()
	if s.previews.preparing(id) {
		return "skipped", true
	}
	ti, listed := s.mgr.Info(r.Context(), id)
	st, starts := t.(target.Starter)
	switch {
	case !listed || !starts:
		writeJSON(w, http.StatusUnprocessableEntity, ErrorResponse{Error: fmt.Sprintf("%s is not in the target list", id), Code: ErrCodeNotSupported})
		return "", false
	case ti.State == "creating" || !ti.Available:
		writeJSON(w, http.StatusUnprocessableEntity, ErrorResponse{Error: notSupportedReason(ti, id, "boot"), Code: ErrCodeNotSupported})
		return "", false
	case s.stopInFlight(id):
		writeJSON(w, http.StatusConflict, ErrorResponse{Error: fmt.Sprintf("%s is being shut down or deleted", id), Code: ErrCodeBusy})
		return "", false
	}
	unhold, herr := s.claims.hold(id, c.agent, c.session)
	if herr != nil {
		if !lockBusy(w, herr) {
			writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: herr.Error()})
		}
		return "", false
	}
	s.startTarget(true, id)
	if rf, ok := t.(target.StateRefresher); ok {
		rf.RefreshState(r.Context())
	}
	running := !ti.BootsOnOpen
	if b, ok := t.(target.Booter); ok {
		running = !b.BootsOnOpen()
	}
	if bu, ok := t.(bootUnfinisher); ok && bu.BootUnfinished() {
		running = false
	}
	if running {
		unhold()
		return "running", true
	}
	s.bootDetached(r, id, "android", st, c, time.Now(), unhold)
	return "booting", true
}

// handlePreview serves GET (the prepared check) and POST (install a
// finished build) on /api/preview.
func (s *Server) handlePreview(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		s.previewStatus(w, r)
	case http.MethodPost:
		s.previewPost(w, r)
	default:
		writeJSON(w, http.StatusMethodNotAllowed, ErrorResponse{Error: "method not allowed"})
	}
}

// previewRun is one POST /api/preview from its ticket check to its answer.
type previewRun struct {
	s   *Server
	r   *http.Request
	ctx context.Context
	id  string
	// ps is the target's state when the run began. A delete drops it, and
	// the run then finds itself gone rather than reading a new one.
	ps     *previewState
	t      target.Target
	host   target.PreviewHost
	c      inputCaller
	start  uint64
	expect *string
	// seq is the boot sequence the run follows from step 4 on, and gen the
	// manager's lifeGen: a shutdown leaves seq as it was.
	seq, gen uint64
	follows  bool
	// outside is the state's outside count the run follows from step 3 or 4.
	outside uint64
	// noReturn is set once step 4 has marked the record preparing.
	noReturn bool
	// staged is set, under the state lock, once the upload is staged: only
	// such a run is handed the guard, since an upload can stall for good.
	staged   bool
	sha, pkg string
	took     PreviewTook
	trace    map[string]any
}

// previewFail is a run's failure: the status, the stage and the body.
type previewFail struct {
	status  int
	stage   string
	resp    ErrorResponse
	signals *PreviewSignals
}

func (e *previewFail) Error() string { return e.resp.Error }

func failAt(status int, stage, code, msg string) *previewFail {
	return &previewFail{status: status, stage: stage, resp: ErrorResponse{Error: msg, Code: code}}
}

// classify names a run's failure. A cancellation that a newer ticket caused
// is superseded, whatever stage noticed it.
func (run *previewRun) classify(stage string, err error) *previewFail {
	var f *previewFail
	if errors.As(err, &f) {
		return f
	}
	if !run.newest() {
		return failAt(http.StatusConflict, stage, ErrCodeSuperseded, "a newer preview of this target started")
	}
	if run.ctx.Err() != nil {
		return failAt(499, stage, ErrCodeCanceled, "the request was canceled")
	}
	return nil
}

func (run *previewRun) newest() bool {
	p := &run.s.previews
	p.mu.Lock()
	defer p.mu.Unlock()
	return run.ownStateLocked() != nil && run.ps.start == run.start
}

// ownStateLocked is the run's state, or nil once the target was deleted.
func (run *previewRun) ownStateLocked() *previewState {
	if run.s.previews.byID[run.id] != run.ps {
		return nil
	}
	return run.ps
}

// check is the checkpoint that begins steps 3 to 7, and runs before every
// change to the simulator.
func (run *previewRun) check(stage string) *previewFail {
	if f := run.s.previews.step; f != nil {
		f(run.id, stage)
	}
	return run.verify(stage)
}

// verify is check without the test hook. Arbitration can wait out a human
// hold, so the ticket is read after it.
func (run *previewRun) verify(stage string) *previewFail {
	if f := run.admit(stage); f != nil {
		return f
	}
	if f := run.current(stage); f != nil {
		return f
	}
	return run.follow(stage)
}

// current fails a run that a newer ticket, a delete, its own caller or an
// install or launch through another route ended.
func (run *previewRun) current(stage string) *previewFail {
	p := &run.s.previews
	p.mu.Lock()
	defer p.mu.Unlock()
	return run.currentLocked(stage)
}

func (run *previewRun) currentLocked(stage string) *previewFail {
	st := run.ownStateLocked()
	switch {
	case st == nil:
		return failAt(http.StatusConflict, stage, ErrCodeShutdown, run.id+" was deleted")
	case st.start != run.start:
		return failAt(http.StatusConflict, stage, ErrCodeSuperseded, "a newer preview of this target started")
	case run.ctx.Err() != nil:
		return failAt(499, stage, ErrCodeCanceled, "the request was canceled")
	case run.follows && (st.outside != run.outside || st.busy > 0):
		return failAt(http.StatusConflict, stage, ErrCodeStale, "an install or launch through another route changed "+run.id+" during the preview")
	}
	return nil
}

func (run *previewRun) admit(stage string) *previewFail {
	if refused := run.s.mayAct(run.r, run.id, "preview", run.c); refused != nil {
		return &previewFail{status: http.StatusConflict, stage: stage, resp: *refused}
	}
	return nil
}

func (run *previewRun) follow(stage string) *previewFail {
	// seq is 0 between the run's own stop and its boot.
	if run.follows && (run.s.mgr.lifeGen(run.id) != run.gen || run.seq != 0 && run.host.BootSeq() != run.seq || run.s.stopInFlight(run.id)) {
		return failAt(http.StatusConflict, stage, ErrCodeShutdown, run.id+" was shut down or restarted by someone else")
	}
	return nil
}

// checkLocked is verify for a caller that holds the state lock.
func (run *previewRun) checkLocked(stage string) *previewFail {
	if f := run.currentLocked(stage); f != nil {
		return f
	}
	if f := run.admit(stage); f != nil {
		return f
	}
	return run.follow(stage)
}

// previewPost is POST /api/preview?target=&ticket=. See docs/agent-api.md.
func (s *Server) previewPost(w http.ResponseWriter, r *http.Request) {
	began := time.Now()
	t, host, ok := s.previewTarget(w, r)
	if !ok {
		return
	}
	id := t.ID()
	q := r.URL.Query()
	ticket := q.Get("ticket")
	if ticket == "" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "missing ?ticket=; POST /api/preview/start issues one when the build starts", Code: ErrCodeTicketRequired})
		return
	}
	var expect *string
	if q.Has("expect") {
		e := q.Get("expect")
		if e == "" || len(e) > previewExpectMax {
			writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: fmt.Sprintf("?expect= must be 1 to %d bytes", previewExpectMax), Code: ErrCodeExpectInvalid})
			return
		}
		expect = &e
	}
	readyIn := previewReadyDefault
	if v := q.Get("readyMs"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 || time.Duration(n)*time.Millisecond > previewReadyMax {
			writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: fmt.Sprintf("?readyMs= must be 1 to %d", previewReadyMax.Milliseconds())})
			return
		}
		readyIn = time.Duration(n) * time.Millisecond
	}
	if r.ContentLength > maxInstallBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, ErrorResponse{Error: fmt.Sprintf("upload is over %d bytes", maxInstallBytes)})
		return
	}
	inst, isInst := t.(target.Installer)
	insp, isInsp := t.(target.Inspector)
	st, isStarter := t.(target.Starter)
	stopper, isStopper := t.(target.Stopper)
	_, isLauncher := t.(target.Launcher)
	if !isInst || !isInsp || !isStarter || !isStopper || !isLauncher {
		writeJSON(w, http.StatusNotImplemented, ErrorResponse{Error: fmt.Sprintf("%s cannot take a preview", id), Code: ErrCodePreviewUnsupported})
		return
	}

	// Step 1 ends with the run registered, so a newer ticket cancels it
	// from here on.
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	p := &s.previews
	p.mu.Lock()
	ps := p.stateLocked(id)
	start, known := ps.startOfLocked(id, ticket)
	latest := ps.start
	run := &previewRun{s: s, r: r, ctx: ctx, id: id, ps: ps, t: t, host: host, c: s.inputCaller(r, id), start: start, expect: expect}
	if known && start == latest {
		ps.runs[run] = cancel
	}
	p.mu.Unlock()
	switch {
	case !known:
		writeJSON(w, http.StatusConflict, ErrorResponse{Error: "unknown ticket: it is from another target, from before a restart, or was never issued", Code: ErrCodeTicketUnknown})
		return
	case start != latest:
		writeJSON(w, http.StatusConflict, PreviewFailed{
			ErrorResponse: ErrorResponse{Error: "a newer preview of this target started", Code: ErrCodeSuperseded},
			State:         "failed", Stage: "ticket", Start: start, LatestStart: latest,
		})
		return
	}
	run.trace = map[string]any{"kind": "agent", "target": id, "action": "preview", "start": start}
	var dir string
	var fail *previewFail
	var ok200 *PreviewReady
	locked := false
	defer func() {
		if dir != "" {
			os.RemoveAll(dir)
		}
		s.previewEnd(run, fail)
		// After the end, so the next run never sees this one's flag.
		if locked {
			<-ps.lock
		}
		run.took.Total = time.Since(began).Milliseconds()
		rec := run.trace
		rec["tookMs"] = run.took
		if run.sha != "" {
			rec["sha256"] = run.sha
		}
		if run.pkg != "" {
			rec["package"] = run.pkg
		}
		run.c.annotate(rec)
		if fail != nil {
			rec["outcome"], rec["stage"], rec["code"] = "failed", fail.stage, fail.resp.Code
			s.trace.Record(rec)
			s.writePreviewFail(w, run, fail)
			return
		}
		rec["outcome"] = "ready"
		s.trace.Record(rec)
		ok200.TookMs = run.took
		writeJSON(w, http.StatusOK, ok200)
	}()
	if refused := s.mayAct(r, id, "preview", run.c); refused != nil {
		fail = &previewFail{status: http.StatusConflict, stage: "ticket", resp: *refused}
		return
	}
	s.awake.Touch(agentAwake)

	// Step 2: stage and name the build.
	var apks []string
	dir, apks, fail = s.previewStage(w, r, run)
	if fail != nil {
		return
	}
	p.mu.Lock()
	run.staged = true
	p.mu.Unlock()

	// The per-target lock: one run at a time, and the checkpoint after it
	// decides whether this one still may.
	select {
	case ps.lock <- struct{}{}:
		locked = true
	case <-ctx.Done():
		fail = run.classify("stage", ctx.Err())
		return
	}

	// Step 3: reuse.
	if fail = run.check("reuse"); fail != nil {
		return
	}
	if ok200, fail = s.previewReuse(run, insp); fail != nil || ok200 != nil {
		return
	}

	// Step 4: the point of no return.
	if fail = run.check("stop"); fail != nil {
		return
	}
	// restarted means this run's engine replaces an earlier one: the engine
	// it stops below, or the one the record named that has since exited
	// (the app went Back, crashed or hit an ANR). A record with no engine,
	// such as the first build on a prewarmed simulator, leaves it false.
	prev, fail := s.previewPrepare(run)
	if fail != nil {
		return
	}
	restarted := prev != 0
	if s.stopInFlight(id) {
		fail = failAt(http.StatusConflict, "stop", ErrCodeShutdown, id+" is being shut down or deleted by someone else")
		return
	}
	pids, err := host.EnginePIDs()
	if err != nil {
		fail = failAt(http.StatusBadGateway, "stop", "", "reading the process table: "+err.Error())
		return
	}
	// The scan can outlast a newer ticket, a claim or a hold.
	if fail = run.verify("stop"); fail != nil {
		return
	}
	if len(pids) > 0 {
		if !s.lifeBegin(id) {
			fail = failAt(http.StatusConflict, "stop", ErrCodeShutdown, id+" is being shut down or deleted by someone else")
			return
		}
		// A ticket issued from here on comes after this stop, and a shutdown
		// that began and ended since the scan shows in the generation.
		if fail = run.current("stop"); fail == nil && s.mgr.lifeGen(id) != run.gen+1 {
			fail = failAt(http.StatusConflict, "stop", ErrCodeShutdown, id+" was shut down by someone else")
		}
		if fail != nil {
			s.lifeEnd(id)
			return
		}
		run.gen++
		at := time.Now()
		sctx, scancel := context.WithTimeout(context.WithoutCancel(ctx), deviceLifeTimeout)
		err = stopper.Stop(sctx)
		scancel()
		s.lifeEnd(id)
		run.took.Stop = time.Since(at).Milliseconds()
		if err != nil {
			fail = failAt(http.StatusBadGateway, "stop", "", "stopping the old build: "+err.Error())
			return
		}
		restarted, run.seq = true, 0
	}
	if fail = run.check("boot"); fail != nil {
		return
	}
	seq0 := run.seq
	at := time.Now()
	// A boot that a newer ticket cuts short can leave an engine running;
	// that run's own engine scan stops it.
	bctx, bcancel := context.WithTimeout(ctx, previewBootBound)
	finishBoot := s.mgr.follow.boot(id, run.c, at)
	err = st.Boot(bctx)
	finishBoot()
	bcancel()
	run.took.Boot = time.Since(at).Milliseconds()
	if err != nil {
		fail = run.classify("boot", err)
		switch {
		case fail != nil:
		// A shutdown that began during the boot is what ended it.
		case s.mgr.lifeGen(id) != run.gen || s.stopInFlight(id):
			fail = failAt(http.StatusConflict, "boot", ErrCodeShutdown, id+" was shut down while booting: "+err.Error())
		default:
			fail = failAt(http.StatusBadGateway, "boot", "", "booting: "+err.Error())
		}
		return
	}
	run.seq = host.BootSeq()
	if seq0 != 0 && run.seq != seq0 {
		fail = failAt(http.StatusConflict, "boot", ErrCodeShutdown, id+" was restarted by someone else")
		return
	}

	// Step 5: install, then launch.
	if fail = run.check("install"); fail != nil {
		return
	}
	at = time.Now()
	ictx, icancel := context.WithTimeout(ctx, installTimeout)
	_, err = inst.Install(ictx, apks, target.InstallOptions{AllowTest: q.Get("allowTest") == "1", Downgrade: q.Get("downgrade") == "1"})
	icancel()
	run.took.Install = time.Since(at).Milliseconds()
	if err != nil {
		fail = run.classify("install", err)
		refused, isRefused := target.IsInstallRefused(err)
		switch {
		case fail != nil:
		// A shutdown that began during the install is what ended it. On apksim
		// adb then reports a refusal, INSTALL_FAILED_INTERNAL_ERROR "droidsim
		// install exit -15". An engine that left on its own moves neither of
		// these, so it keeps the package manager's code.
		case s.mgr.lifeGen(id) != run.gen || s.stopInFlight(id):
			fail = failAt(http.StatusConflict, "install", ErrCodeShutdown, id+" was shut down while installing: "+err.Error())
		case isRefused:
			fail = failAt(http.StatusUnprocessableEntity, "install", refused.Code, cmpOr(refused.Reason, cmpOr(refused.Output, err.Error())))
		default:
			fail = failAt(http.StatusBadGateway, "install", "", err.Error())
		}
		return
	}
	if fail = run.check("launch"); fail != nil {
		return
	}
	at = time.Now()
	timeout := launchTimeout
	if lb, ok := t.(target.LaunchBudgeter); ok {
		timeout = max(timeout, lb.LaunchBudget())
	}
	_, err = s.launchApp(ctx, t, InputRequest{Action: "launch", Package: run.pkg}, nil, timeout)
	run.took.Launch = time.Since(at).Milliseconds()
	if err != nil {
		if fail = run.classify("launch", err); fail == nil {
			code, status, ok := launchErrCode(err)
			if !ok {
				status = http.StatusBadGateway
			}
			fail = failAt(status, "launch", code, err.Error())
		}
		return
	}

	// Step 6: verify.
	at = time.Now()
	probe := previewProbe{PreviewHost: host, Inspector: insp, alive: s.previews.pidAlive}
	res := sampleReadiness(ctx, probe, sampleOpts{
		pkg: run.pkg, expect: run.expect, deadline: readyIn,
		now: s.previews.clock, sleep: s.previews.wait,
		check: func() *previewFail { return run.check("ready") },
	})
	run.took.Ready = time.Since(at).Milliseconds()
	res.annotate(run.trace)
	if res.fail != nil {
		fail = res.fail
		return
	}

	// Step 7: publish under the state lock, with the checkpoint.
	readiness := "auto"
	if expect != nil {
		readiness = "text"
	}
	if fail = s.previewPublish(run, res.pid, readiness); fail != nil {
		return
	}
	run.trace["readiness"] = readiness
	ok200 = &PreviewReady{
		State: "ready", Readiness: readiness, SHA256: run.sha, Package: run.pkg,
		Start: start, Restarted: restarted, Samples: res.samples,
	}
}

// previewStage stages the upload as /api/install does, hashes it and reads
// its package, all before anything on the simulator changes.
func (s *Server) previewStage(w http.ResponseWriter, r *http.Request, run *previewRun) (string, []string, *previewFail) {
	body := &countingReader{r: http.MaxBytesReader(w, r.Body, maxInstallBytes)}
	dir, err := os.MkdirTemp("", "loupe-preview-")
	if err != nil {
		return "", nil, failAt(http.StatusInternalServerError, "stage", "", err.Error())
	}
	// A newer ticket ends a stalled upload too: the read deadline wakes the
	// blocked read, or closing the body does where the writer has none.
	stop := context.AfterFunc(run.ctx, func() {
		if http.NewResponseController(w).SetReadDeadline(time.Now()) != nil {
			r.Body.Close()
		}
	})
	defer stop()
	apks, err := stageAPKs(r, body, dir)
	var tooBig *http.MaxBytesError
	if err != nil {
		if f := run.classify("stage", err); f != nil {
			return dir, nil, f
		}
	}
	switch {
	case errors.As(err, &tooBig):
		return dir, nil, failAt(http.StatusRequestEntityTooLarge, "stage", "", fmt.Sprintf("upload is over %d bytes", maxInstallBytes))
	case err != nil:
		return dir, nil, failAt(http.StatusBadRequest, "stage", "", err.Error())
	case slices.ContainsFunc(apks, android.IsBundle):
		return dir, nil, failAt(http.StatusBadRequest, "stage", "", "a preview takes APKs, not an .aab; build the APK")
	}
	run.trace["bytes"], run.trace["apks"] = body.n, len(apks)
	if run.sha, err = previewHash(run.ctx, apks); err != nil {
		if f := run.classify("stage", err); f != nil {
			return dir, nil, f
		}
		return dir, nil, failAt(http.StatusInternalServerError, "stage", "", err.Error())
	}
	pkg, pkgErr := s.previewPackage(run.ctx, r, apks)
	if pkgErr != "" || pkg == "" {
		// aapt2 killed by the cancel is no fault of the APK.
		if f := run.classify("stage", nil); f != nil {
			return dir, nil, f
		}
		return dir, nil, failAt(http.StatusUnprocessableEntity, "stage", "", "reading the APK's package: "+cmpOr(pkgErr, "no package"))
	}
	run.pkg = pkg
	return dir, apks, nil
}

// previewPackage is the package every part of the build names. ?package=
// stands in only when there is no aapt2 to read it; with aapt2, a part it
// cannot read fails the run, and ?package= must match.
func (s *Server) previewPackage(ctx context.Context, r *http.Request, apks []string) (string, string) {
	if s.aapt2 == "" {
		return s.installedPackage(ctx, r, apks)
	}
	var pkg string
	for _, apk := range apks {
		name, err := android.APKPackage(ctx, s.aapt2, apk)
		switch {
		case err != nil:
			return "", filepath.Base(apk) + ": " + err.Error()
		case pkg != "" && name != pkg:
			return "", fmt.Sprintf("%s names %s, not %s", filepath.Base(apk), name, pkg)
		}
		pkg = name
	}
	if asked := r.URL.Query().Get("package"); asked != "" && asked != pkg {
		return "", fmt.Sprintf("?package=%s does not match the APK's %s", asked, pkg)
	}
	return pkg, ""
}

// previewHash is the build's identity: the APK's SHA-256, or for a base and
// splits the SHA-256 of their sorted hex hashes, one per line.
func previewHash(ctx context.Context, apks []string) (string, error) {
	var sums []string
	for _, p := range apks {
		f, err := os.Open(p)
		if err != nil {
			return "", err
		}
		h := sha256.New()
		_, err = io.Copy(h, ctxReader{ctx, f})
		f.Close()
		if err != nil {
			return "", err
		}
		sums = append(sums, hex.EncodeToString(h.Sum(nil)))
	}
	if len(sums) == 1 {
		return sums[0], nil
	}
	slices.Sort(sums)
	h := sha256.Sum256([]byte(strings.Join(sums, "\n")))
	return hex.EncodeToString(h[:]), nil
}

// ctxReader stops reading once ctx ends.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// previewReuse is step 3: a ready record of the same build on the same
// boot, with one full sample passing on its engine, answers reused.
func (s *Server) previewReuse(run *previewRun, insp target.Inspector) (*PreviewReady, *previewFail) {
	p := &s.previews
	p.mu.Lock()
	rec := run.ps.rec
	run.gen = s.mgr.lifeGen(run.id)
	run.outside = run.ps.outside
	p.mu.Unlock()
	if rec.state != "ready" || rec.sha != run.sha || rec.bootSeq != run.host.BootSeq() {
		return nil, nil
	}
	probe := previewProbe{PreviewHost: run.host, Inspector: insp, alive: p.pidAlive}
	if !sampleOnce(run.ctx, probe, run.pkg, run.expect, rec.pid) {
		return nil, run.classify("reuse", run.ctx.Err())
	}
	run.seq, run.follows = rec.bootSeq, true
	// The answer says what this call checked; the record keeps text once a
	// run has checked it on this engine.
	readiness, kept := "auto", rec.readiness
	if run.expect != nil {
		readiness, kept = "text", "text"
	}
	if f := s.previewPublish(run, rec.pid, kept); f != nil {
		return nil, f
	}
	run.trace["reused"], run.trace["readiness"] = true, readiness
	return &PreviewReady{
		State: "ready", Readiness: readiness, SHA256: run.sha, Package: run.pkg,
		Start: run.start, Reused: true, Samples: 1,
	}, nil
}

// previewPrepare is step 4: the record becomes preparing and the reopen
// guard is armed, ending the viewers' sessions with reason preview. It
// returns the engine pid the record held before, 0 for none, or the failure
// of a run a newer ticket, a delete or its caller ended first.
func (s *Server) previewPrepare(run *previewRun) (int, *previewFail) {
	p := &s.previews
	p.mu.Lock()
	if f := run.currentLocked("stop"); f != nil {
		p.mu.Unlock()
		return 0, f
	}
	st := run.ps
	if st.busy > 0 {
		p.mu.Unlock()
		return 0, failAt(http.StatusConflict, "stop", ErrCodeStale, "an install or launch through another route is running on "+run.id)
	}
	run.outside = st.outside
	prev := st.rec.pid
	st.preparing = true
	old, wasOwner := st.armed, st.owner != nil
	st.owner = run
	if st.rec.start <= run.start {
		st.rec = previewRecord{state: "preparing", sha: run.sha, pkg: run.pkg, start: run.start}
	}
	st.bumpLocked()
	p.mu.Unlock()
	run.noReturn = true
	run.seq, run.follows = run.host.BootSeq(), true
	// endPreview replaces any guard there but a shutdown's, so the one a run
	// handed over is lifted only if this did not replace it.
	armed, gen, ok := s.mgr.endPreview(run.id)
	if !ok {
		return 0, failAt(http.StatusConflict, "stop", ErrCodeShutdown, run.id+" is being shut down or deleted by someone else")
	}
	run.gen = gen
	if wasOwner {
		s.mgr.ClearEnded(run.id, old)
	}
	p.mu.Lock()
	if run.ownStateLocked() != nil && st.owner == run {
		st.armed = armed
	} else {
		s.mgr.ClearEnded(run.id, armed)
	}
	p.mu.Unlock()
	return prev, nil
}

// previewPublish is step 7: under the state lock, the checkpoint, then the
// record becomes ready and the guard and preparing flag clear in the same
// critical section.
func (s *Server) previewPublish(run *previewRun, pid int, readiness string) *previewFail {
	if f := s.previews.step; f != nil {
		f(run.id, "publish")
	}
	p := &s.previews
	p.mu.Lock()
	defer p.mu.Unlock()
	if f := run.checkLocked("ready"); f != nil {
		return f
	}
	st := run.ps
	st.rec = previewRecord{
		state: "ready", sha: run.sha, pkg: run.pkg, readiness: readiness,
		start: run.start, bootSeq: run.seq, pid: pid,
	}
	s.releaseLocked(run.id, st, run)
	st.bumpLocked()
	return nil
}

// releaseLocked lets go of the guard and preparing flag run owns. A POST
// with the newest ticket that has staged its build and waits takes them
// over, so the stream cannot open between the two.
func (s *Server) releaseLocked(id string, st *previewState, run *previewRun) {
	if st.owner != run || !st.preparing {
		return
	}
	if st.start != run.start {
		for next := range st.runs {
			if next.start == st.start && next.staged {
				st.owner = next
				return
			}
		}
	}
	s.mgr.ClearEnded(id, st.armed)
	st.preparing, st.armed, st.owner = false, time.Time{}, nil
}

// previewEnd is a run's deferred cleanup: it writes a failed record if the
// run passed its point of no return, unless a newer start owns the record,
// and releases what the run armed.
func (s *Server) previewEnd(run *previewRun, fail *previewFail) {
	p := &s.previews
	p.mu.Lock()
	defer p.mu.Unlock()
	st := run.ownStateLocked()
	if st == nil {
		return
	}
	delete(st.runs, run)
	if fail != nil && run.noReturn && st.rec.start <= run.start {
		st.rec = previewRecord{
			state: "failed", sha: run.sha, pkg: run.pkg, start: run.start,
			stage: fail.stage, code: fail.resp.Code, err: fail.resp.Error,
		}
		st.bumpLocked()
	}
	if st.owner == run {
		s.releaseLocked(run.id, st, run)
		st.bumpLocked()
	}
}

func (s *Server) writePreviewFail(w http.ResponseWriter, run *previewRun, f *previewFail) {
	p := &s.previews
	p.mu.Lock()
	latest := run.start
	if st := run.ownStateLocked(); st != nil {
		latest = st.start
	}
	p.mu.Unlock()
	status := f.status
	if status == 499 {
		// The caller is gone; the status is for the trace and the test.
		status = http.StatusConflict
	}
	writeJSON(w, status, PreviewFailed{
		ErrorResponse: f.resp, State: "failed", Stage: f.stage,
		SHA256: run.sha, Package: run.pkg, Start: run.start, LatestStart: latest, Signals: f.signals,
	})
}

// previewProbe is what a readiness sample reads: the apksim engine's own
// signals, its view tree, and whether a pid is alive.
type previewProbe struct {
	target.PreviewHost
	target.Inspector
	alive func(pid int) bool
}

func (p previewProbe) pidAlive(pid int) bool { return p.alive(pid) }

type sampleOpts struct {
	pkg      string
	expect   *string
	deadline time.Duration
	now      func() time.Time
	sleep    func(ctx context.Context, d time.Duration) error
	check    func() *previewFail
}

type sampleResult struct {
	fail    *previewFail
	pid     int
	samples int
	// Each is from the sampler's start, or negative when it never happened.
	firstShown, firstDrawn, settled, expectAt time.Duration
}

func (r sampleResult) annotate(rec map[string]any) {
	rec["samples"] = r.samples
	for k, d := range map[string]time.Duration{"firstShownMs": r.firstShown, "firstDrawnMs": r.firstDrawn, "settledMs": r.settled, "expectMs": r.expectAt} {
		if d >= 0 {
			rec[k] = d.Milliseconds()
		}
	}
}

// sampleReadiness samples every 25 ms until the readiness rule has held for
// 250 ms or the deadline passes. See "How readiness is decided" in
// docs/agent-api.md.
func sampleReadiness(ctx context.Context, p previewProbe, o sampleOpts) sampleResult {
	res := sampleResult{firstShown: -1, firstDrawn: -1, settled: -1, expectAt: -1}
	began := o.now()
	// holdAt and autoAt are when the first sample of the current run of
	// passes, and of passes but for expect, completed. autoProved is set
	// when a run of the second kind held for 250 ms inside the deadline,
	// with one engine and a clean log on its deciding sample, and cleared
	// when that run ends: only then may a deadline blame the text.
	var holdAt, autoAt, fatalAt time.Time
	holding, autoHolding, autoProved, passed := false, false, false, false
	lastDraws := 0
	var last PreviewSignals
	// Engine reads outlive a canceled run: the checkpoint ends it, and a
	// dropped request must not drop the control connection.
	rctx := context.WithoutCancel(ctx)
	for {
		if f := o.check(); f != nil {
			res.fail = f
			return res
		}
		res.samples++
		now := o.now()
		sig := PreviewSignals{}
		if o.expect != nil {
			sig.Text = new(bool)
		}
		// logged is the deciding log read: a completing sample settles only
		// on one that succeeded and found no FATAL EXCEPTION.
		logged, autoDeciding := false, false
		pass := func() bool {
			fatalLogged := func() bool {
				fatalAt = now
				fatal, err := p.FatalLogged(rctx)
				if err == nil && fatal {
					sig.Fatal = true
					res.fail = failAt(http.StatusBadGateway, "ready", ErrCodeCrashed, "the app logged a FATAL EXCEPTION")
				}
				logged = err == nil && !fatal
				return sig.Fatal
			}
			// Until the rule first holds, the log is read on its own clock,
			// whatever the engine and tree reads do.
			if !passed && now.Sub(fatalAt) >= previewFatalEvery && fatalLogged() {
				return false
			}
			if !p.EngineUp() {
				return false
			}
			completing := holding && now.Sub(holdAt) >= previewHold
			// autoDeciding is the sample that would prove the rule but for
			// a missing expect. Without expect, completing covers it.
			autoDeciding = o.expect != nil && !autoProved && autoHolding && now.Sub(autoAt) >= previewHold
			switch {
			case res.pid == 0:
				pids, err := p.EnginePIDs()
				if err != nil || len(pids) != 1 {
					return false
				}
				res.pid = pids[0]
			case completing || autoDeciding || !p.pidAlive(res.pid):
				pids, err := p.EnginePIDs()
				if err == nil && !slices.Contains(pids, res.pid) {
					res.fail = failAt(http.StatusBadGateway, "ready", ErrCodeEngineExited, "the engine exited")
					return false
				}
				if err != nil || len(pids) != 1 {
					return false
				}
			}
			sig.Engine = true
			win, werr := p.AppWindow(rctx, o.pkg)
			ui, uerr := p.Inspect(rctx)
			sig.Answers = werr == nil && uerr == nil
			if !sig.Answers {
				return false
			}
			sig.Tree = treeShown(ui.Root)
			sig.Drawn = win.Shown && win.DrawsFinished > 0
			if win.DrawsFinished < lastDraws {
				holding, autoHolding = false, false
			}
			lastDraws = win.DrawsFinished
			if o.expect != nil {
				*sig.Text = treeHas(ui.Root, *o.expect)
			}
			ok := sig.Drawn && sig.Tree && (sig.Text == nil || *sig.Text)
			// autoDeciding makes the same log read as completing, once per
			// sample; a fatal line ends the run as crashed either way.
			if (ok && completing || sig.Drawn && sig.Tree && autoDeciding) && fatalLogged() {
				return false
			}
			return ok
		}()
		last = sig
		if res.fail != nil {
			res.fail.signals = &last
			return res
		}
		// Times are from when the sample's reads completed, not when it
		// began.
		done := o.now()
		since := done.Sub(began)
		if sig.Tree && res.firstShown < 0 {
			res.firstShown = since
		}
		if sig.Drawn && res.firstDrawn < 0 {
			res.firstDrawn = since
		}
		if sig.Text != nil && *sig.Text && res.expectAt < 0 {
			res.expectAt = since
		}
		switch auto := sig.Engine && sig.Answers && sig.Drawn && sig.Tree; {
		case auto && !autoHolding:
			autoHolding, autoAt, autoProved = true, done, false
		case !auto:
			autoHolding, autoProved = false, false
		case autoDeciding && logged && since <= o.deadline:
			// Like the settling case below: the sample began a full hold
			// after autoAt, its scan listed this run's engine alone, its
			// log read was clean and its reads ended inside the deadline.
			autoProved = true
		}
		switch {
		case pass && holding && now.Sub(holdAt) >= previewHold:
			// The sample began a full hold after the first pass completed,
			// and its own reads passed too.
			if logged && since <= o.deadline {
				res.settled = since
				return res
			}
			// The log could not be read: the hold goes on, and the next
			// sample decides.
		case pass && !holding:
			holding, holdAt, passed = true, done, true
		case !pass:
			holding = false
		}
		if since >= o.deadline {
			code, msg := ErrCodeNotReady, "the app did not render and answer within the deadline"
			if fatal, err := p.FatalLogged(rctx); err == nil && fatal {
				last.Fatal = true
				code, msg = ErrCodeCrashed, "the app logged a FATAL EXCEPTION"
				res.fail = failAt(http.StatusBadGateway, "ready", code, msg)
			} else {
				// An unreadable log here is not a clean one.
				if err == nil && autoProved && last.Text != nil && !*last.Text {
					code, msg = ErrCodeExpectMissing, "the app rendered, but its tree never held the expected text"
				}
				res.fail = failAt(http.StatusGatewayTimeout, "ready", code, msg)
			}
			res.fail.signals = &last
			return res
		}
		if err := o.sleep(ctx, previewInterval); err != nil {
			if f := o.check(); f != nil {
				res.fail = f
				return res
			}
		}
	}
}

// sampleOnce is step 3's single sample on the record's engine: every part
// of the rule, the process table and the log read included.
func sampleOnce(ctx context.Context, p previewProbe, pkg string, expect *string, pid int) bool {
	rctx := context.WithoutCancel(ctx)
	if !p.EngineUp() {
		return false
	}
	pids, err := p.EnginePIDs()
	if err != nil || len(pids) != 1 || pids[0] != pid {
		return false
	}
	win, werr := p.AppWindow(rctx, pkg)
	ui, uerr := p.Inspect(rctx)
	if werr != nil || uerr != nil || !win.Shown || win.DrawsFinished <= 0 || !treeShown(ui.Root) {
		return false
	}
	if expect != nil && !treeHas(ui.Root, *expect) {
		return false
	}
	fatal, err := p.FatalLogged(rctx)
	return err == nil && !fatal
}

// treeShown reports whether the tree has a node with an area on screen.
// apksim's dump leaves out views that are not shown.
func treeShown(n *target.Node) bool {
	if n == nil {
		return false
	}
	if n.Bounds[2] > n.Bounds[0] && n.Bounds[3] > n.Bounds[1] {
		return true
	}
	return slices.ContainsFunc(n.Children, treeShown)
}

// treeHas reports whether a node's text, description or value holds s.
func treeHas(n *target.Node, s string) bool {
	if n == nil {
		return false
	}
	if strings.Contains(n.Text, s) || strings.Contains(n.Desc, s) || strings.Contains(n.Value, s) {
		return true
	}
	return slices.ContainsFunc(n.Children, func(c *target.Node) bool { return treeHas(c, s) })
}

// previewStatus is GET /api/preview: the prepared check. A ready record is
// confirmed with a signal-0 pid test and one tree read, never a windows
// read, and the record is not changed by what they find.
func (s *Server) previewStatus(w http.ResponseWriter, r *http.Request) {
	t, host, ok := s.previewTarget(w, r)
	if !ok {
		return
	}
	id := t.ID()
	q := r.URL.Query()
	var expect *string
	if q.Has("expect") {
		e := q.Get("expect")
		if e == "" || len(e) > previewExpectMax {
			writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: fmt.Sprintf("?expect= must be 1 to %d bytes", previewExpectMax), Code: ErrCodeExpectInvalid})
			return
		}
		expect = &e
	}
	var after int64
	if q.Has("seq") {
		var err error
		if after, err = strconv.ParseInt(q.Get("seq"), 10, 64); err != nil {
			writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: fmt.Sprintf("?seq= must be a seq, not %q", q.Get("seq"))})
			return
		}
	}
	wait, err := parseWait(q.Get("wait"), 0, 24*time.Hour)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: err.Error()})
		return
	}
	wait = min(wait, previewWaitMax)
	p := &s.previews
	p.mu.Lock()
	st := p.stateLocked(id)
	if q.Has("seq") && wait > 0 && st.seq == after {
		changed := st.changed
		p.mu.Unlock()
		timer := time.NewTimer(wait)
		select {
		case <-changed:
		case <-timer.C:
		case <-r.Context().Done():
			timer.Stop()
			return
		}
		timer.Stop()
		p.mu.Lock()
		st = p.stateLocked(id)
	}
	rec, out := st.rec, PreviewStatus{LatestStart: st.start, Seq: st.seq}
	outside := st.outside
	p.mu.Unlock()

	out.State = cmpOr(rec.state, "none")
	out.SHA256, out.Package, out.Readiness, out.Start = rec.sha, rec.pkg, rec.readiness, rec.start
	out.StaleBy, out.Stage, out.Code, out.Error = rec.staleBy, rec.stage, rec.code, rec.err
	if sha := q.Get("sha256"); sha != "" && rec.sha != "" {
		m := strings.EqualFold(sha, rec.sha)
		out.Match = &m
	}
	if rec.state == "ready" {
		switch {
		case host.BootSeq() != rec.bootSeq:
			out.State, out.StaleBy = "stale", "shutdown"
		case !p.pidAlive(rec.pid):
			out.State = "unconfirmed"
		default:
			out.State = "unconfirmed"
			if insp, ok := t.(target.Inspector); ok {
				ui, err := insp.Inspect(r.Context())
				if err == nil && treeShown(ui.Root) && (expect == nil || treeHas(ui.Root, *expect)) {
					out.State = "ready"
				}
			}
		}
	}
	// The tree read can overlap an install or launch through another
	// route; a tree from then vouches for nothing.
	if out.State == "ready" {
		p.mu.Lock()
		if now := p.byID[id]; now != st || now.seq != out.Seq || now.outside != outside || now.busy > 0 {
			out.State = "unconfirmed"
			if now == st && now.rec.state == "stale" {
				out.State, out.StaleBy, out.Seq = "stale", now.rec.staleBy, now.seq
			}
		}
		p.mu.Unlock()
	}
	// A scoped session's share can end during the tree read; its request
	// is canceled then, and like the wait above it answers nothing.
	if r.Context().Err() != nil {
		return
	}
	writeJSON(w, http.StatusOK, out)
}
