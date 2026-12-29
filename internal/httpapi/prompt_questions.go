package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bmcreations/loupe/internal/pairing"
	"github.com/bmcreations/loupe/internal/target"
)

// What waits for a person: a permission prompt an agent was refused over, and
// an agent's request to loosen the prompt policy on the device it holds. A
// paired phone lists them and answers. Nothing here ever answers by itself.

// relayPromptPath is where a hub passes on what a person on one of its paired
// phones did. It is a path of its own so that an owner too old to check who
// is asking answers 404 instead of taking it for an agent's call.
const relayPromptPath = "/api/prompts/relay"

var (
	// promptRecheck is how often the list looks again at a device with a
	// question while somebody waits on it.
	promptRecheck = 2 * time.Second
	// promptPeerTimeout bounds the wait for peers' lists in a call that
	// does not wait itself, and promptPeerRetry the pause after a failure.
	promptPeerTimeout = 3 * time.Second
	promptPeerRetry   = 5 * time.Second
	// promptPeerOld is the pause for a peer that has no list to give.
	promptPeerOld = 30 * time.Second
)

// Policy request states.
const (
	RequestWaiting = "waiting" // nobody has answered
	RequestGranted = "granted" // in force until the claim ends
	RequestSaved   = "saved"   // saved for the device
	RequestDenied  = "denied"
)

// PolicyRequest is a loosening an agent asked a person for, on one device it
// has claimed. It names one change, as PromptPolicyUpdate does.
type PolicyRequest struct {
	ID         string `json:"id"`
	Agent      string `json:"agent,omitempty"`
	Mode       string `json:"mode,omitempty"`
	Permission string `json:"permission,omitempty"`
	Rule       string `json:"rule,omitempty"`
	Clear      string `json:"clear,omitempty"`
	Reason     string `json:"reason"`
	// State is waiting, granted, saved or denied. Granted ends when the
	// agent's claim does; saved stays.
	State string    `json:"state"`
	Since time.Time `json:"since"`
	// Note tells the agent what to do next.
	Note string `json:"note,omitempty"`
}

func (r PolicyRequest) change() PromptPolicyUpdate {
	return PromptPolicyUpdate{Mode: r.Mode, Permission: r.Permission, Rule: r.Rule, Clear: r.Clear}
}

var requestNotes = map[string]string{
	RequestWaiting: "a person has to answer this; the policy has not changed. Do other work and read the policy again later",
	RequestGranted: "in force until you release the device",
	RequestSaved:   "saved for this device",
	RequestDenied:  "a person said no; keep to the policy in force",
}

// PromptQuestion is one thing waiting for a person: a prompt or a request.
type PromptQuestion struct {
	Target string `json:"target"`
	Label  string `json:"label"`
	// Server is the peer the device is on, empty for this Mac's own.
	Server  string         `json:"server,omitempty"`
	Agent   string         `json:"agent,omitempty"`
	Since   time.Time      `json:"since"`
	Prompt  *PromptInfo    `json:"prompt,omitempty"`
	Request *PolicyRequest `json:"request,omitempty"`
	// CanAnswer is whether this caller may answer it.
	CanAnswer bool `json:"canAnswer"`
}

// PromptQuestionsResponse is GET /api/prompts/questions. Seq moves on every
// change; pass it back as ?after= to wait for the next.
type PromptQuestionsResponse struct {
	Seq       int64            `json:"seq"`
	Questions []PromptQuestion `json:"questions"`
}

// PromptAnswerRequest is the body of POST /api/prompts/answer. It names a
// prompt or a request, never both.
type PromptAnswerRequest struct {
	Prompt  string `json:"prompt,omitempty"`
	Request string `json:"request,omitempty"`
	// Choice is one of the prompt's choices, or for a request grant (until
	// the agent's claim ends), always (saved for the device) or deny.
	Choice string `json:"choice"`
	// Always also saves a rule for the prompt's permission on this device.
	Always bool `json:"always,omitempty"`
}

// PromptAnswerResponse says the answer landed. RuleError is set when it did
// but the rule for next time could not be saved.
type PromptAnswerResponse struct {
	OK        bool        `json:"ok"`
	Next      *PromptInfo `json:"next,omitempty"`
	RuleSaved bool        `json:"ruleSaved"`
	RuleError string      `json:"ruleError,omitempty"`
}

// claimAsks is what one claim's holder asked for and got. It is worth nothing
// once that claim ends, even if the same agent claims the device again.
type claimAsks struct {
	key     string
	since   time.Time
	label   string
	request *PolicyRequest
	saving  string // the request being written to the policy file
	denied  []PromptPolicyUpdate
	grants  []PromptPolicyUpdate
}

type peerQuestions struct {
	list []PromptQuestion
	seq  int64
	busy bool
	next time.Time
}

// promptDesk holds the questions. Its zero value is ready to use. Its lock is
// never held while taking the claims' or the policy file's.
type promptDesk struct {
	mu        sync.Mutex
	seq       int64
	changed   chan struct{}
	questions map[string]*PromptQuestion
	looked    map[string]time.Time
	looking   map[string]bool
	asks      map[string]*claimAsks
	peers     map[string]*peerQuestions
}

// lock locks the desk, making its maps on first use.
func (d *promptDesk) lock() {
	d.mu.Lock()
	if d.changed == nil {
		d.seq, d.changed = time.Now().UnixMilli(), make(chan struct{})
		d.questions, d.asks = map[string]*PromptQuestion{}, map[string]*claimAsks{}
		d.looked, d.looking = map[string]time.Time{}, map[string]bool{}
		d.peers = map[string]*peerQuestions{}
	}
}

// bump records a change and wakes the waiters. Called with mu held.
func (d *promptDesk) bump() {
	d.seq = max(d.seq+1, time.Now().UnixMilli())
	close(d.changed)
	d.changed = make(chan struct{})
}

// ask records that agent was refused over p, which a person has to answer. The
// first agent refused over a prompt is the one named.
func (d *promptDesk) ask(id, label, agent string, p *target.Prompt) {
	d.lock()
	defer d.mu.Unlock()
	if q := d.questions[id]; q != nil && q.Prompt.ID == p.ID {
		return
	}
	d.questions[id] = &PromptQuestion{Target: id, Label: label, Agent: agent, Since: time.Now(), Prompt: promptInfo(p)}
	d.bump()
}

// saw brings id's question in line with a look at its screen. The agent still
// waits when another prompt for a person follows the one it was refused over.
func (d *promptDesk) saw(id string, p *target.Prompt) {
	d.lock()
	defer d.mu.Unlock()
	q := d.questions[id]
	switch {
	case q == nil:
	case p == nil || p.AnsweredBy != "person":
		delete(d.questions, id)
		delete(d.looked, id)
		d.bump()
	case q.Prompt.ID != p.ID:
		next := *q
		next.Since, next.Prompt = time.Now(), promptInfo(p)
		d.questions[id] = &next
		d.bump()
	}
}

// drop forgets the prompt on a device that went away.
func (d *promptDesk) drop(id string) { d.saw(id, nil) }

// prompt is the question on id when it is about the prompt named, or nil.
func (d *promptDesk) prompt(id, prompt string) *PromptInfo {
	d.lock()
	defer d.mu.Unlock()
	if q := d.questions[id]; q != nil && q.Prompt.ID == prompt {
		return q.Prompt
	}
	return nil
}

// withAsks runs f, with the desk locked, on what id's claim holder asked for.
// It drops them instead, and reports false, once that claim has ended.
func (d *promptDesk) withAsks(b *claimBook, id string, f func(*claimAsks)) bool {
	for {
		d.lock()
		a := d.asks[id]
		d.mu.Unlock()
		if a == nil {
			return false
		}
		since, held := b.heldSince(id, a.key)
		d.lock()
		if d.asks[id] != a {
			d.mu.Unlock()
			continue
		}
		live := held && since.Equal(a.since)
		if live {
			f(a)
		} else {
			delete(d.asks, id)
			d.bump()
		}
		d.mu.Unlock()
		return live
	}
}

func (d *promptDesk) grants(b *claimBook, id string) (grants []PromptPolicyUpdate) {
	d.withAsks(b, id, func(a *claimAsks) { grants = slices.Clone(a.grants) })
	return grants
}

func (d *promptDesk) request(b *claimBook, id string) (req *PolicyRequest) {
	d.withAsks(b, id, func(a *claimAsks) {
		if a.request != nil {
			c := *a.request
			c.Note = requestNotes[c.State]
			req = &c
		}
	})
	return req
}

// setting names what a change is about: the mode, or one permission's rule.
func (u PromptPolicyUpdate) setting() string {
	if u.Mode != "" {
		return "mode"
	}
	return cmpOr(u.Permission, u.Clear)
}

// ungrant drops the grants for the setting u changes.
func (a *claimAsks) ungrant(u PromptPolicyUpdate) (had bool) {
	n := len(a.grants)
	a.grants = slices.DeleteFunc(a.grants, func(g PromptPolicyUpdate) bool { return g.setting() == u.setting() })
	return len(a.grants) < n
}

// stored drops what a change now in the file replaces.
func (d *promptDesk) stored(id string, u PromptPolicyUpdate) {
	d.lock()
	defer d.mu.Unlock()
	a := d.asks[id]
	if a == nil {
		return
	}
	a.ungrant(u)
	if a.request != nil && a.request.State == RequestWaiting && a.request.change() == u {
		a.request.State = RequestSaved
		d.bump()
	}
}

// regrant narrows the holder's own grant of the same setting to u.
func (d *promptDesk) regrant(b *claimBook, id string, u PromptPolicyUpdate) {
	d.withAsks(b, id, func(a *claimAsks) {
		if a.ungrant(u) {
			a.grants = append(a.grants, u)
		}
	})
}

// file asks a person for u on behalf of the claim that key has held since
// since. One request waits per claim: asking for something else replaces it
// under a new ID, so a tap meant for the old one cannot approve the new.
// denied is whether a person refused the same change under this claim.
func (d *promptDesk) file(id, label, key string, since time.Time, agent string, u PromptPolicyUpdate, reason string) (req PolicyRequest, denied bool) {
	d.lock()
	defer d.mu.Unlock()
	a := d.asks[id]
	if a == nil || a.key != key || !a.since.Equal(since) {
		a = &claimAsks{key: key, since: since, label: label}
		d.asks[id] = a
	}
	if slices.Contains(a.denied, u) {
		return req, true
	}
	if a.request != nil && a.request.State == RequestWaiting && a.request.change() == u {
		return *a.request, false
	}
	var raw [4]byte
	_, _ = rand.Read(raw[:])
	a.request = &PolicyRequest{
		ID: "r_" + hex.EncodeToString(raw[:]), Agent: agent,
		Mode: u.Mode, Permission: u.Permission, Rule: u.Rule, Clear: u.Clear,
		Reason: reason, State: RequestWaiting, Since: time.Now(),
	}
	d.bump()
	return *a.request, false
}

// settle answers the waiting request named, granting or denying it, and
// returns its change, or ok false when it is not there to answer.
func (d *promptDesk) settle(b *claimBook, id, request, to string) (u PromptPolicyUpdate, ok bool) {
	d.withAsks(b, id, func(a *claimAsks) {
		if !a.open(request) {
			return
		}
		u, ok = a.request.change(), true
		a.request.State = to
		if to == RequestGranted {
			a.ungrant(u)
			a.grants = append(a.grants, u)
		} else {
			a.denied = append(a.denied, u)
		}
		d.bump()
	})
	return u, ok
}

// reserve holds the waiting request named for the caller to save, so no other
// answer lands meanwhile. It still reads as waiting: stored marks it saved
// once the file has it. The caller must unreserve it either way.
func (d *promptDesk) reserve(b *claimBook, id, request string) (u PromptPolicyUpdate, ok bool) {
	d.withAsks(b, id, func(a *claimAsks) {
		if a.open(request) {
			u, ok = a.request.change(), true
			a.saving = request
		}
	})
	return u, ok
}

func (d *promptDesk) unreserve(id, request string) {
	d.lock()
	defer d.mu.Unlock()
	if a := d.asks[id]; a != nil && a.saving == request {
		a.saving = ""
	}
}

// open reports whether the request named can be answered now.
func (a *claimAsks) open(request string) bool {
	return a.request != nil && a.request.ID == request && a.request.State == RequestWaiting && a.saving != request
}

// list is everything waiting, oldest first, with this Mac's own only unless
// peers is set.
func (d *promptDesk) list(b *claimBook, peers bool) (list []PromptQuestion, seq int64, changed <-chan struct{}) {
	d.lock()
	ids := make([]string, 0, len(d.asks))
	for id := range d.asks {
		ids = append(ids, id)
	}
	d.mu.Unlock()
	for _, id := range ids {
		d.withAsks(b, id, func(*claimAsks) {}) // drops those whose claim ended
	}
	d.lock()
	defer d.mu.Unlock()
	list = []PromptQuestion{}
	for _, q := range d.questions {
		list = append(list, *q)
	}
	for id, a := range d.asks {
		if a.request != nil && a.request.State == RequestWaiting {
			req := *a.request
			list = append(list, PromptQuestion{Target: id, Label: a.label, Agent: req.Agent, Since: req.Since, Request: &req})
		}
	}
	if peers {
		for _, p := range d.peers {
			list = append(list, p.list...)
		}
	}
	sort.Slice(list, func(i, j int) bool {
		if !list[i].Since.Equal(list[j].Since) {
			return list[i].Since.Before(list[j].Since)
		}
		return list[i].Target < list[j].Target
	})
	return list, d.seq, d.changed
}

// askPerson puts p to a person when it is theirs to answer and c is an agent.
// A peer's owner does this itself.
func (s *Server) askPerson(t target.Target, c inputCaller, p *target.Prompt) {
	if p == nil || p.AnsweredBy != "person" || c.viewer != 0 || c.person || c.phone != "" {
		return
	}
	if _, peer := t.(*target.PeerTarget); peer {
		return
	}
	s.desk.ask(t.ID(), t.Label(), c.agent, p)
}

// recheckQuestions looks again, in the background, at each device with a
// question, so one answered on the device itself leaves the list.
func (s *Server) recheckQuestions() {
	d := &s.desk
	d.lock()
	defer d.mu.Unlock()
	for id := range d.questions {
		if d.looking[id] || time.Since(d.looked[id]) < promptRecheck {
			continue
		}
		d.looking[id] = true
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), promptCheckTimeout)
			defer cancel()
			t, ok := s.mgr.TargetContext(ctx, id)
			pr, reads := t.(target.Prompter)
			if !ok || !reads {
				d.drop(id)
			} else {
				_, _ = s.lookForPrompt(ctx, t, pr) // a failed look says nothing
			}
			d.lock()
			defer d.mu.Unlock()
			delete(d.looking, id)
			if d.questions[id] != nil {
				d.looked[id] = time.Now()
			}
		}()
	}
}

// pollPeers asks each peer for its own list, unless it is being asked. Waiting
// has the peer hold the call until its list changes.
func (s *Server) pollPeers(waiting bool) *sync.WaitGroup {
	var wg sync.WaitGroup
	if s.peers == nil {
		return &wg
	}
	names := s.peers.Names()
	d := &s.desk
	d.lock()
	defer d.mu.Unlock()
	for name, p := range d.peers {
		if !slices.Contains(names, name) {
			delete(d.peers, name)
			if len(p.list) > 0 {
				d.bump()
			}
		}
	}
	for _, name := range names {
		p := d.peers[name]
		if p == nil {
			p = &peerQuestions{}
			d.peers[name] = p
		}
		if time.Now().Before(p.next) || waiting && p.busy {
			continue
		}
		path, timeout := "/api/prompts/questions", promptPeerTimeout
		if waiting {
			p.busy = true
			if p.seq != 0 {
				path += "?after=" + strconv.FormatInt(p.seq, 10) + "&wait=" + txnPeerWaitMax.String()
				timeout += txnPeerWaitMax
			}
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			rep, err := callPeer(ctx, s.peers, name, target.PeerRequest{Method: http.MethodGet, Path: path, Header: http.Header{}})
			var got PromptQuestionsResponse
			if err == nil {
				err = json.Unmarshal(rep.Body, &got)
			}
			d.lock()
			defer d.mu.Unlock()
			if waiting {
				p.busy = false
			}
			var list []PromptQuestion
			if err != nil {
				pause := promptPeerRetry
				var pe *target.PeerError
				if errors.As(err, &pe) && pe.Status == http.StatusNotFound {
					pause = promptPeerOld
				}
				p.seq, p.next = 0, time.Now().Add(pause)
			} else if got.Seq < p.seq {
				return // an older answer that came in late
			} else {
				p.seq = got.Seq
				for _, q := range got.Questions {
					if q.Target == "" || strings.Contains(q.Target, "/") || (q.Prompt == nil) == (q.Request == nil) {
						continue
					}
					q.Target, q.Server = peerRowID(name, q.Target), name
					list = append(list, q)
				}
			}
			if d.peers[name] == p && !reflect.DeepEqual(p.list, list) {
				p.list = list
				d.bump()
			}
		}()
	}
	return &wg
}

// relayingPeer is whether r comes from another Mac's hub under the session its
// owner paired: never an agent's, a share's, or a call made with the token.
func relayingPeer(r *http.Request) bool {
	c := credOf(r)
	return c.session != nil && c.session.Kind == pairing.KindPeer && !c.session.Agent && c.session.Scope == nil &&
		c.bound == "" && c.session.Live(time.Now()) && r.Header.Get(HeaderPeerHop) == "1"
}

// promptPerson names the person r speaks for, or is empty when it is not
// known to be one. Only a paired phone counts, here or through a hub that
// checked the same: the server token is in reach of every agent on the Mac.
func (s *Server) promptPerson(r *http.Request) string {
	if r.Header.Get("Origin") != "" {
		return ""
	}
	if r.URL.Path == relayPromptPath {
		phone := r.Header.Get(headerHandset)
		if _, err := hex.DecodeString(phone); err != nil || len(phone) != 16 || !relayingPeer(r) {
			return ""
		}
		return credOf(r).session.ID + "/" + phone
	}
	if !s.pairedTestViewer(r) {
		return ""
	}
	return credOf(r).session.ID
}

// handlePromptQuestions serves GET /api/prompts/questions, waiting with
// ?after= for the list to change. A peer's hub gets only this Mac's own.
func (s *Server) handlePromptQuestions(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	waiting := q.Has("after")
	var after int64
	if waiting {
		var err error
		if after, err = strconv.ParseInt(q.Get("after"), 10, 64); err != nil {
			writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: fmt.Sprintf("?after= must be a seq, not %q", q.Get("after"))})
			return
		}
	}
	wait, err := txnWait(q.Get("wait"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: err.Error()})
		return
	}
	hub := r.Header.Get(HeaderPeerHop) == ""
	person := s.promptPerson(r) != ""
	if hub && !waiting {
		s.pollPeers(false).Wait()
	}
	timeout := time.NewTimer(wait)
	defer timeout.Stop()
	tick := time.NewTicker(promptRecheck)
	defer tick.Stop()
	for done := !waiting; ; {
		s.recheckQuestions()
		if hub && waiting {
			s.pollPeers(true)
		}
		list, seq, changed := s.desk.list(s.claims, hub)
		if done || seq != after {
			for i := range list {
				if list[i].Server == "" {
					list[i].CanAnswer = person || relayingPeer(r)
				} else {
					list[i].CanAnswer = list[i].CanAnswer && person
				}
			}
			writeJSON(w, http.StatusOK, PromptQuestionsResponse{Seq: seq, Questions: list})
			return
		}
		select {
		case <-changed:
		case <-tick.C:
		case <-timeout.C:
			done = true
		case <-r.Context().Done():
			return
		}
	}
}

// handlePromptRelay serves relayPromptPath, for a hub whose paired phone
// answers (POST) or changes the policy (PUT) on this Mac's device.
func (s *Server) handlePromptRelay(w http.ResponseWriter, r *http.Request) {
	if s.promptPerson(r) == "" {
		refuseUnpaired(w)
		return
	}
	if r.Method == http.MethodPost {
		s.handlePromptAnswer(w, r)
		return
	}
	if r.URL.Query().Get("target") == "" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "missing ?target="})
		return
	}
	s.handlePromptPolicy(w, r)
}

func refuseUnpaired(w http.ResponseWriter) {
	writeJSON(w, http.StatusForbidden, ErrorResponse{
		Code: ErrCodePairedPhoneRequired, Error: "only a person on a paired phone can answer this",
	})
}

// relayPerson sends what a person on this hub's phone did to the Mac that
// owns pt.
func (s *Server) relayPerson(ctx context.Context, pt *target.PeerTarget, method, phone string, body []byte) (*target.PeerResponse, error) {
	hdr := http.Header{}
	hdr.Set("Content-Type", "application/json")
	hdr.Set(headerHandset, phone)
	return callPeer(ctx, s.peers, pt.Server(), target.PeerRequest{
		Method: method, Path: relayPromptPath + "?target=" + url.QueryEscape(pt.OwnerID()), Header: hdr, Body: body,
	})
}

func writePeerReply(w http.ResponseWriter, pt *target.PeerTarget, rep *target.PeerResponse, err error) {
	if err != nil {
		if !writeOwnerError(w, err) {
			writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: err.Error()})
		}
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(rep.Status)
	_, _ = w.Write(pt.HubID(rep.Body))
}

// relayPolicy has pt's owner store a policy change a person made here. It
// reports false, with nothing written, when the owner does not take a
// person's word from this hub; the change can still go as anybody's.
func (s *Server) relayPolicy(w http.ResponseWriter, r *http.Request, pt *target.PeerTarget, phone string, body []byte) bool {
	rep, err := s.relayPerson(r.Context(), pt, http.MethodPut, phone, body)
	var pe *target.PeerError
	if errors.As(err, &pe) && slices.Contains([]int{http.StatusForbidden, http.StatusNotFound, http.StatusMethodNotAllowed}, pe.Status) {
		return false
	}
	writePeerReply(w, pt, rep, err)
	return true
}

// ruleFor is the rule "always" saves for a choice, or empty when a rule would
// give more than the choice did.
func ruleFor(choice string) string {
	switch choice {
	case "deny":
		return "deny"
	case "allow", "allowOnce", "allowWhileUsing", "allowAlways":
		return "allow"
	}
	return ""
}

// handlePromptAnswer serves POST /api/prompts/answer: a person on a paired
// phone answers a prompt or an agent's request. Neither a claim nor hands off
// stands in a person's way.
func (s *Server) handlePromptAnswer(w http.ResponseWriter, r *http.Request) {
	phone := s.promptPerson(r)
	if phone == "" {
		refuseUnpaired(w)
		return
	}
	bad := func(msg string) { writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: msg}) }
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	if err != nil {
		bad(err.Error())
		return
	}
	var req PromptAnswerRequest
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		bad("body: " + err.Error())
		return
	}
	if (req.Prompt == "") == (req.Request == "") || req.Choice == "" || req.Always && req.Request != "" {
		bad(`expected {"prompt","choice","always"?} or {"request","choice"}`)
		return
	}
	t, ok := s.agentTarget(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), agentTimeout)
	defer cancel()
	if pt, ok := t.(*target.PeerTarget); ok {
		if r.URL.Path == relayPromptPath {
			bad("local owner required")
			return
		}
		rep, err := s.relayPerson(ctx, pt, http.MethodPost, phone, raw)
		writePeerReply(w, pt, rep, err)
		return
	}
	if req.Request != "" {
		s.answerRequest(w, r, t, req, phone)
		return
	}
	if !canAnswer(t) {
		writeJSON(w, http.StatusNotImplemented, ErrorResponse{Error: "no permission prompts to answer on " + t.ID(), Code: ErrCodeNotSupported})
		return
	}
	rule, permission := "", ""
	if req.Always {
		if info := s.desk.prompt(t.ID(), req.Prompt); info != nil {
			permission = info.Permission
		} else if p, err := s.lookForPrompt(ctx, t, t.(target.Prompter)); err == nil && p != nil && p.ID == req.Prompt {
			permission = p.Permission
		}
		if rule = ruleFor(req.Choice); rule == "" {
			bad(fmt.Sprintf("%q cannot be kept as a rule; answer it without always", req.Choice))
			return
		}
		if permission != "" && !validPermission(permission) {
			bad("loupe does not know which permission this is, so no rule can cover it; answer it without always")
			return
		}
	}
	c := inputCaller{phone: phone}
	answer, err := s.answerPrompt(ctx, t, InputRequest{Action: "answer", Prompt: req.Prompt, Choice: req.Choice}, c, nil)
	s.traceInputWith(r, t.ID(), "answer", c, err, map[string]any{"prompt": req.Prompt, "choice": req.Choice, "tapped": answer.tapped})
	if answer.at != nil {
		s.publishAgentEvent(ctx, t, InputRequest{Action: "tap", X: answer.at[0], Y: answer.at[1]}, c, err, nil)
	}
	if answer.tapped {
		s.inputs.touch(t.ID(), time.Now())
	}
	if err != nil {
		var aerr *answerError
		if errors.As(err, &aerr) {
			writeJSON(w, aerr.status, aerr.resp)
			return
		}
		writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: err.Error()})
		return
	}
	resp := PromptAnswerResponse{OK: true, Next: answer.next}
	if req.Always {
		err := errors.New("loupe could not tell which permission this was")
		if permission != "" {
			change := PromptPolicyUpdate{Permission: permission, Rule: rule}
			err = s.savePolicy(t.ID(), change)
			s.traceInputWith(r, t.ID(), "promptPolicy", c, err, map[string]any{"change": change})
		}
		if resp.RuleSaved = err == nil; err != nil {
			resp.RuleError = err.Error()
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// answerRequest gives an agent the change it asked for, or does not.
func (s *Server) answerRequest(w http.ResponseWriter, r *http.Request, t target.Target, req PromptAnswerRequest, phone string) {
	to := map[string]string{"grant": RequestGranted, "always": RequestSaved, "deny": RequestDenied}[req.Choice]
	if to == "" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "a request's choice is grant, always or deny"})
		return
	}
	var change PromptPolicyUpdate
	var ok bool
	if to == RequestSaved {
		if change, ok = s.desk.reserve(s.claims, t.ID(), req.Request); ok {
			defer s.desk.unreserve(t.ID(), req.Request)
		}
	} else {
		change, ok = s.desk.settle(s.claims, t.ID(), req.Request, to)
	}
	if !ok {
		writeJSON(w, http.StatusConflict, ErrorResponse{
			Code: ErrCodeRequestGone, Error: "request " + req.Request + " is gone: it was answered or replaced, or the agent released the device",
		})
		return
	}
	var err error
	if to == RequestSaved {
		err = s.savePolicy(t.ID(), change)
	}
	s.traceInputWith(r, t.ID(), "promptPolicyAnswer", inputCaller{phone: phone}, err, map[string]any{
		"request": req.Request, "choice": req.Choice, "change": change,
	})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, PromptAnswerResponse{OK: true, RuleSaved: to == RequestSaved})
}
