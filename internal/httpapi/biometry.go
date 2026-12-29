package httpapi

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/golang-jwt/jwt/v5"
)

// Each watch can only ask an already running test app about a
// pending request. The token stays here and is never passed to the test app.
type biometricWatch struct{ cancel context.CancelFunc }
type watchKey struct{ session, target string }

func (s *Server) activityRelay(r *http.Request) *activityRelay {
	if !s.pairedTestViewer(r) {
		return nil
	}
	s.hardware.pushOnce.Do(func() { s.hardware.push = loadRelay() })
	return s.hardware.push
}

func (s *Server) watchBiometric(w http.ResponseWriter, r *http.Request, d target.HardwareTarget, id string, viewer uint64, sample target.Sample) {
	relay := s.activityRelay(r)
	if relay == nil {
		writeJSON(w, 403, ErrorResponse{Error: "background updates unavailable"})
		return
	}
	key := watchKey{credOf(r).session.ID, id}
	s.stopWatch(key)
	if sample.ActivityToken != "" {
		status := target.Sample{Action: "biometricStatus", App: sample.App, Automatic: sample.Automatic, TestOwner: sample.TestOwner}
		if _, err := d.Sample(r.Context(), status); err != nil {
			writeJSON(w, 409, ErrorResponse{Error: "test app unavailable"})
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
		watch := &biometricWatch{cancel}
		s.hardware.watches.Store(key, watch)
		go func() {
			defer cancel()
			defer s.hardware.watches.CompareAndDelete(key, watch)
			watchRequests(ctx, sample.ActivityToken, watchInterval(id), relay.send, func() (string, bool) {
				row, ok := s.pairing.Get(key.session)
				if !ok || !row.Live(time.Now()) {
					return "", false
				}
				if sess, ok := s.mgr.Session(id); ok {
					if control := sess.ControlState(); control.Held && control.Holder != viewer {
						return "", false
					}
				}
				reply, err := d.Sample(ctx, status)
				return reply.RequestID, err == nil
			})
		}()
	}
	writeJSON(w, 200, target.SampleReply{})
}

// pushResult says what to do after an update: go on, send it again later, or
// end the watch because no later update can succeed.
type pushResult int

const (
	pushSent pushResult = iota
	pushRetry
	pushGone
)

const (
	firstWatchPoll = 500 * time.Millisecond
	pushRetryDelay = 5 * time.Second
	// maxPeerWatches bounds the watches one peer holds on a device. The peer
	// names its own phones, so the count can't rest on their IDs.
	maxPeerWatches = 8
)

// watchInterval is slower on a physical device, where each poll starts a
// devicectl or adb process.
func watchInterval(id string) time.Duration {
	if strings.HasPrefix(id, "sim:") || strings.HasPrefix(id, "avd:") {
		return 500 * time.Millisecond
	}
	return 2 * time.Second
}

func watchRequests(ctx context.Context, token string, every time.Duration, send func(context.Context, string, bool, time.Time) pushResult, poll func() (string, bool)) {
	tick := time.NewTicker(firstWatchPoll)
	defer tick.Stop()
	first := true
	// APNs can take an update whose answer is lost, so after a failure what
	// the phone shows is unknown until a later send succeeds.
	uncertain := false
	var delivered string
	var lastAlert, lastUpdate, retryAt time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-tick.C:
			if first {
				first = false
				tick.Reset(every)
			}
			id, ok := poll()
			if !ok || ctx.Err() != nil {
				return
			}
			// ActivityKit orders updates by whole seconds. Coalesce rapid
			// changes and rate-limit interruptions from a looping test app.
			if id == delivered && !uncertain || now.Unix() <= lastUpdate.Unix() || now.Before(retryAt) {
				continue
			}
			if id != "" && now.Sub(lastAlert) < 10*time.Second {
				continue
			}
			switch send(ctx, token, id != "", now) {
			case pushGone:
				return
			case pushRetry:
				uncertain, retryAt = true, time.Now().Add(pushRetryDelay)
				continue
			}
			uncertain, lastUpdate = false, now
			if id != "" {
				lastAlert = now
			}
			delivered = id
		}
	}
}

type activityRelay struct {
	client              *http.Client
	host, teamID, keyID string
	key                 *ecdsa.PrivateKey
	mu                  sync.Mutex
	issued              time.Time
	bearer              string
}

func privateFile(path string) []byte {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 16<<10 {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return data
}

func loadRelay() *activityRelay {
	dir, err := os.UserConfigDir()
	if err != nil {
		return nil
	}
	var cfg struct {
		TeamID, KeyID, KeyFile string
		Production             bool
	}
	id := regexp.MustCompile("^[A-Z0-9]{10}$")
	if json.Unmarshal(privateFile(filepath.Join(dir, "loupe", "handset-apns.json")), &cfg) != nil ||
		!id.MatchString(cfg.TeamID) || !id.MatchString(cfg.KeyID) || !filepath.IsAbs(cfg.KeyFile) {
		return nil
	}
	key, err := jwt.ParseECPrivateKeyFromPEM(privateFile(cfg.KeyFile))
	if err != nil || key.Curve.Params().BitSize != 256 {
		return nil
	}
	host := "https://api.sandbox.push.apple.com"
	if cfg.Production {
		host = "https://api.push.apple.com"
	}
	return &activityRelay{key: key, teamID: cfg.TeamID, keyID: cfg.KeyID, host: host,
		client: &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

func (a *activityRelay) providerToken(now time.Time) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.bearer != "" && now.Sub(a.issued) < 50*time.Minute {
		return a.bearer
	}
	t := jwt.NewWithClaims(jwt.SigningMethodES256, jwt.MapClaims{"iss": a.teamID, "iat": now.Unix()})
	t.Header["kid"] = a.keyID
	signed, err := t.SignedString(a.key)
	if err != nil {
		return ""
	}
	a.bearer, a.issued = signed, now
	return signed
}

func (a *activityRelay) send(ctx context.Context, token string, pending bool, now time.Time) pushResult {
	bearer := a.providerToken(now)
	if bearer == "" {
		return pushGone
	}
	aps := map[string]any{"timestamp": now.Unix(), "event": "update", "content-state": map[string]bool{"pending": pending}}
	priority := "5"
	if pending {
		priority = "10"
		aps["stale-date"] = now.Add(30 * time.Second).Unix()
		aps["alert"] = map[string]string{"title": "Handset", "body": "A test app needs confirmation."}
	}
	body, err := json.Marshal(map[string]any{"aps": aps})
	if err != nil {
		return pushGone
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.host+"/3/device/"+token, bytes.NewReader(body))
	if err != nil {
		return pushGone
	}
	req.Header.Set("Authorization", "bearer "+bearer)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("apns-push-type", "liveactivity")
	req.Header.Set("apns-topic", "dev.bmcreations.loupe.handset.push-type.liveactivity")
	req.Header.Set("apns-priority", priority)
	req.Header.Set("apns-expiration", "0")
	resp, err := a.client.Do(req)
	if err != nil {
		return pushRetry
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusOK:
		return pushSent
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		return pushRetry
	}
	// The token, key or topic was rejected. Sending it again can't help.
	return pushGone
}

func (s *Server) stopWatch(key watchKey) {
	if old, ok := s.hardware.watches.LoadAndDelete(key); ok {
		old.(*biometricWatch).cancel()
	}
}

// Only the Mac paired with Handset knows the Live Activity token. The
// owner keeps the existing app-specific poll alive after video disconnects
// and returns changes in pending state over the pinned HTTP connection.
func (s *Server) peerWatch(w http.ResponseWriter, r *http.Request, d target.HardwareTarget, id string, viewer uint64, principal string, sample target.Sample) func() {
	status := target.Sample{Action: "biometricStatus", App: sample.App, Automatic: sample.Automatic, TestOwner: sample.TestOwner}
	if sample.ActivityToken != "" {
		writeJSON(w, 400, ErrorResponse{Error: "unexpected activity token"})
		return nil
	}
	if _, err := d.Sample(r.Context(), status); err != nil {
		writeJSON(w, 409, ErrorResponse{Error: "test app unavailable"})
		return nil
	}
	key := watchKey{principal, id}
	peerID := credOf(r).session.ID
	// The caller holds this device's biometric lease, so the count can't race.
	held := 0
	s.hardware.watches.Range(func(k, _ any) bool {
		if other := k.(watchKey); other != key && other.target == id && strings.HasPrefix(other.session, peerID+"/") {
			held++
		}
		return true
	})
	if held >= maxPeerWatches {
		writeJSON(w, 429, ErrorResponse{Error: "too many background watches"})
		return nil
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Minute)
	watch := &biometricWatch{cancel}
	if old, ok := s.hardware.watches.Swap(key, watch); ok {
		old.(*biometricWatch).cancel()
	}
	return func() {
		defer cancel()
		defer s.hardware.watches.CompareAndDelete(key, watch)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(200)
		control := http.NewResponseController(w)
		if control.Flush() != nil {
			return
		}
		send := func(b byte) bool {
			_, err := w.Write([]byte{b})
			return err == nil && control.Flush() == nil
		}
		last := time.Now()
		watchRequests(ctx, "", watchInterval(id), func(_ context.Context, _ string, pending bool, _ time.Time) pushResult {
			state := byte(0)
			if pending {
				state = 1
			}
			if !send(state) {
				return pushGone
			}
			return pushSent
		}, func() (string, bool) {
			if !s.liveHardwarePair(peerID) {
				return "", false
			}
			if sess, ok := s.mgr.Session(id); ok {
				if state := sess.ControlState(); state.Held && state.Holder != viewer {
					return "", false
				}
			}
			if time.Since(last) > 5*time.Second {
				last = time.Now()
				if !send(2) {
					return "", false
				}
			}
			reply, err := d.Sample(ctx, status)
			return reply.RequestID, err == nil
		})
	}
}

func (s *Server) forwardWatch(w http.ResponseWriter, r *http.Request, pt *target.PeerTarget, path string, hdr http.Header, viewer uint64, body []byte, token string) {
	key := watchKey{credOf(r).session.ID, pt.ID()}
	s.stopWatch(key)
	if token == "" {
		writeJSON(w, 200, target.SampleReply{})
		return
	}
	push := s.activityRelay(r)
	if push == nil {
		writeJSON(w, 403, ErrorResponse{Error: "background updates unavailable"})
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	// Detach only after the owner has checked the current viewer and app.
	interrupted := context.AfterFunc(r.Context(), cancel)
	deadline := time.AfterFunc(8*time.Second, cancel)
	resp, err := s.peerStream(ctx, pt, http.MethodPost, path, hdr, bytes.NewReader(body), int64(len(body)))
	interrupted()
	deadline.Stop()
	if err != nil {
		cancel()
		if !writeOwnerError(w, err) {
			writeJSON(w, 502, ErrorResponse{Error: "owner unavailable"})
		}
		return
	}
	if resp.StatusCode != 200 {
		writePeerStreamError(w, pt, resp)
		cancel()
		return
	}
	if resp.Header.Get("Content-Type") != "application/octet-stream" || !s.hardwareViewerMatches(pt.ID(), viewer, key.session) {
		cancel()
		resp.Body.Close()
		writeJSON(w, 409, ErrorResponse{Error: "request no longer available"})
		return
	}
	watch := &biometricWatch{cancel}
	if old, ok := s.hardware.watches.Swap(key, watch); ok {
		old.(*biometricWatch).cancel()
	}
	go func() {
		defer s.hardware.watches.CompareAndDelete(key, watch)
		defer cancel()
		defer resp.Body.Close()
		// Continue checking the phone's pairing even while the app is quiet.
		go func() {
			tick := time.NewTicker(time.Second)
			defer tick.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
					if !s.liveHardwarePair(key.session) {
						cancel()
						return
					}
					if sess, ok := s.mgr.Session(key.target); ok {
						if state := sess.ControlState(); state.Held && state.Holder != viewer {
							cancel()
							return
						}
					}
				}
			}
		}()
		var state [1]byte
		var latest byte
		unsent := false
		for {
			if _, err := io.ReadFull(resp.Body, state[:]); err != nil || ctx.Err() != nil || state[0] > 2 {
				return
			}
			// The owner sends each change once. Use its heartbeat to retry
			// one that APNs did not take.
			if state[0] != 2 {
				latest, unsent = state[0], true
			}
			if !unsent {
				continue
			}
			if !s.liveHardwarePair(key.session) {
				return
			}
			switch push.send(ctx, token, latest == 1, time.Now()) {
			case pushSent:
				unsent = false
			case pushGone:
				return
			}
		}
	}()
	writeJSON(w, 200, target.SampleReply{})
}
