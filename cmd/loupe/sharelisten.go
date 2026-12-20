package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bmcreations/loupe/internal/httpapi"
	"github.com/bmcreations/loupe/internal/pairing"
	"github.com/bmcreations/loupe/web"
)

// shareListener is the only thing a share's tunnel reaches. It binds an
// ephemeral loopback port, answers a short list of routes, and forwards
// those to the loupe server bound to one share (httpapi.HeaderShare), with
// every place the master token could ride stripped first. Anything not on
// the list is a 404 here and never reaches the server.
type shareListener struct {
	ln       net.Listener
	srv      *http.Server
	upstream *url.URL
	proxy    *httputil.ReverseProxy
	limits   *ipLimiter

	// share is the id every forwarded request is bound to. Until it is set,
	// only /healthz answers, so the tunnel can come up before the share is
	// minted.
	share  atomic.Pointer[shareBinding]
	static map[string]bool

	ctx    context.Context
	cancel context.CancelFunc

	mu    sync.Mutex
	conns map[*trackedConn]struct{}

	streams atomic.Int64
	served  chan error
}

type shareBinding struct {
	id, target string
}

// shareStaticAssets are the client's files: every top-level file the server
// embeds (index, scripts, styles, icons) and the two names it serves itself.
// None of it is secret, and the server's manifest carries a token only to a
// master caller, which a bound request never is.
func shareStaticAssets() map[string]bool {
	m := map[string]bool{"/": true, "/manifest.webmanifest": true}
	entries, _ := fs.ReadDir(web.FS, ".")
	for _, e := range entries {
		if !e.IsDir() {
			m["/"+e.Name()] = true
		}
	}
	return m
}

// newShareListener binds 127.0.0.1:0 and forwards to upstream, the loupe
// server. A loopback upstream's certificate is not checked, as adminClient
// does; this transport sends no credential of its own.
func newShareListener(upstream *url.URL) (*shareListener, error) {
	if upstream.Scheme != "https" && upstream.Scheme != "http" {
		return nil, fmt.Errorf("server url %q: want https:// or http://", upstream)
	}
	if ip := net.ParseIP(upstream.Hostname()); upstream.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return nil, fmt.Errorf("server url %q: a share runs beside its server, on loopback", upstream)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	l := &shareListener{
		ln:       ln,
		upstream: upstream,
		limits:   newIPLimiter(),
		static:   shareStaticAssets(),
		ctx:      ctx,
		cancel:   cancel,
		conns:    map[*trackedConn]struct{}{},
		served:   make(chan error, 1),
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	tr.Proxy = nil
	l.proxy = &httputil.ReverseProxy{
		Rewrite:   l.rewrite,
		Transport: tr,
		// ServeHTTP set these already; the server's copies would repeat them.
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Del("Referrer-Policy")
			resp.Header.Del("X-Content-Type-Options")
			return nil
		},
		// The server's own errors pass through; this is only for a server
		// that is not answering, and says nothing about it.
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			writeShareError(w, http.StatusBadGateway, "loupe: the server is not answering")
		},
	}
	l.srv = &http.Server{
		Handler:           l,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    32 << 10,
		BaseContext:       func(net.Listener) context.Context { return ctx },
		// Errors would name a visitor's address, and nothing in them helps.
		ErrorLog: nil,
	}
	go func() { l.served <- l.srv.Serve(&trackingListener{Listener: ln, l: l}) }()
	return l, nil
}

// Origin is the URL the tunnel points at.
func (l *shareListener) Origin() string { return "http://" + l.ln.Addr().String() }

// Bind sets the share every forwarded request carries. It is set once.
func (l *shareListener) Bind(id, target string) {
	l.share.Store(&shareBinding{id: id, target: target})
}

// Streams is how many upgraded connections (/ws) are open now.
func (l *shareListener) Streams() int64 { return l.streams.Load() }

// Served answers when the listener stops serving.
func (l *shareListener) Served() <-chan error { return l.served }

// Close stops the listener and closes every connection it holds, the
// upgraded streams included: http.Server.Close does not know about a
// hijacked connection, so the tracked set closes them here.
func (l *shareListener) Close() error {
	l.cancel()
	err := l.srv.Close()
	l.mu.Lock()
	for c := range l.conns {
		_ = c.Conn.Close()
	}
	l.mu.Unlock()
	return err
}

// shareRoute is the listener's allowlist, narrower than the server's own
// (httpapi scopedRoute): exact paths only, and no /wt, which a tunnel
// cannot carry.
func (l *shareListener) shareRoute(method, path string) bool {
	get := method == http.MethodGet || method == http.MethodHead
	switch path {
	case "/healthz", "/api/version", "/api/auth", "/api/targets", "/ws",
		"/api/screenshot", "/api/ui", "/api/frame", "/api/frame/asset":
		return get
	case "/api/pair", "/api/input", "/api/sequence", "/api/control/release":
		return method == http.MethodPost
	case "/api/claims":
		return get || method == http.MethodPost || method == http.MethodDelete
	}
	return get && l.static[path]
}

const (
	shareMaxBody = 4 << 20
	// shareStreamsPerIP bounds the /ws streams one visitor holds open.
	shareStreamsPerIP = 8
)

func (l *shareListener) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	ip := visitorIP(r)
	bind := l.share.Load()

	if r.URL.Path == "/healthz" && bind == nil {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}` + "\n"))
		return
	}
	if r.URL.Path == "/share" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		if !l.limits.allow(ip, false) {
			writeShareError(w, http.StatusTooManyRequests, "loupe: too many requests; wait a minute")
			return
		}
		if bind == nil {
			writeShareError(w, http.StatusServiceUnavailable, "loupe: this share is starting")
			return
		}
		serveSharePage(w, bind.target)
		return
	}
	if !l.shareRoute(r.Method, r.URL.Path) {
		writeShareError(w, http.StatusNotFound, "loupe: not part of this share")
		return
	}
	if bind == nil {
		writeShareError(w, http.StatusServiceUnavailable, "loupe: this share is starting")
		return
	}
	pair := r.URL.Path == "/api/pair"
	if !l.limits.allow(ip, pair) {
		writeShareError(w, http.StatusTooManyRequests, "loupe: too many requests; wait a minute")
		return
	}
	if r.URL.Path == "/ws" {
		if !l.limits.openStream(ip) {
			writeShareError(w, http.StatusTooManyRequests, "loupe: too many streams open from here")
			return
		}
		l.streams.Add(1)
		defer func() {
			l.streams.Add(-1)
			l.limits.closeStream(ip)
		}()
	}
	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, shareMaxBody)
	}
	l.proxy.ServeHTTP(w, withVisitor(r, ip, bind.id))
}

type visitorKey struct{}

type visitor struct{ ip, share string }

func withVisitor(r *http.Request, ip, share string) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), visitorKey{}, visitor{ip: ip, share: share}))
}

// relayHeadersIn are headers a visitor could send to pass as someone else
// or as a proxy the server trusts. Every one is dropped and the ones the
// server reads are set again from what the listener knows.
var relayHeadersIn = []string{
	"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto",
	"X-Real-IP", "Tailscale-User-Login", "Tailscale-User-Name", "Tailscale-User-Profile-Pic",
	"Cf-Connecting-Ip", "True-Client-IP", httpapi.HeaderShare, "X-Loupe-Session",
}

// rewrite builds the forwarded request: same path and query minus ?token=,
// the public Host kept so the server's same-origin check compares against
// the name the visitor's browser used, the share binding set fresh, and the
// master token's carriers removed.
func (l *shareListener) rewrite(pr *httputil.ProxyRequest) {
	v, _ := pr.In.Context().Value(visitorKey{}).(visitor)
	pr.SetURL(l.upstream)
	pr.Out.Host = pr.In.Host
	h := pr.Out.Header
	for _, k := range relayHeadersIn {
		h.Del(k)
	}
	stripMasterCarriers(pr.Out)
	h.Set(httpapi.HeaderShare, v.share)
	h.Set("Cf-Connecting-Ip", v.ip)
	h.Set("X-Forwarded-For", v.ip)
	h.Set("X-Forwarded-Proto", "https")
	h.Set("X-Forwarded-Host", pr.In.Host)
}

// stripMasterCarriers removes ?token=, the loupe_token cookie, and an
// Authorization that is not a session bearer (lsn_…). The server strips the
// same again on any bound request; neither copy trusts the other.
func stripMasterCarriers(r *http.Request) {
	if q := r.URL.Query(); q.Has("token") {
		q.Del("token")
		r.URL.RawQuery = q.Encode()
	}
	if a := r.Header.Get("Authorization"); a != "" {
		const p = "Bearer "
		if len(a) <= len(p) || !strings.EqualFold(a[:len(p)], p) || !strings.HasPrefix(strings.TrimSpace(a[len(p):]), pairing.SessionPrefix) {
			r.Header.Del("Authorization")
		}
	}
	if cookies := r.Cookies(); len(cookies) > 0 {
		r.Header.Del("Cookie")
		for _, c := range cookies {
			if c.Name != "loupe_token" {
				r.AddCookie(c)
			}
		}
	}
}

// visitorIP is the address a request came from: Cloudflare's
// CF-Connecting-IP when it parses, since through the tunnel every request
// arrives from cloudflared on loopback, otherwise the peer address.
func visitorIP(r *http.Request) string {
	if cf := strings.TrimSpace(r.Header.Get("Cf-Connecting-Ip")); cf != "" {
		if ip := net.ParseIP(cf); ip != nil {
			return ip.String()
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func writeShareError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(httpapi.ErrorResponse{Error: msg})
}

// sharePageScript redeems the link's one-use code. The code rides in the
// fragment, so it never reaches a log; the script reads it, clears it from
// the address bar and history, trades it for the share's session cookie,
// and opens the shared target.
const sharePageScript = `(function () {
  var target = %s;
  var msg = document.getElementById("msg");
  var m = /(?:^#|&)code=([^&]+)/.exec(location.hash);
  history.replaceState(null, "", location.pathname);
  if (!m) { msg.textContent = "This link has no code. Ask for a new link."; return; }
  fetch("/api/pair", {
    method: "POST",
    credentials: "same-origin",
    headers: {"Content-Type": "application/json"},
    body: JSON.stringify({code: decodeURIComponent(m[1]), kind: "browser"})
  }).then(function (r) {
    if (r.ok) { location.replace("/?target=" + encodeURIComponent(target)); return; }
    msg.textContent = r.status === 429 ? "Too many tries. Wait a minute and open the link again."
      : "This link was already used or has ended. Ask for a new link.";
  }, function () { msg.textContent = "Could not reach the device. Try again."; });
})();`

func serveSharePage(w http.ResponseWriter, target string) {
	t, _ := json.Marshal(target)
	script := fmt.Sprintf(sharePageScript, t)
	sum := sha256.Sum256([]byte(script))
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'sha256-"+base64.StdEncoding.EncodeToString(sum[:])+
		"'; connect-src 'self'; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	fmt.Fprintf(w, `<!DOCTYPE html>
<html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<meta name="referrer" content="no-referrer"><title>loupe</title>
<style>body{font:16px -apple-system,system-ui,sans-serif;background:#111;color:#eee;display:flex;align-items:center;justify-content:center;height:100vh;margin:0}</style>
</head><body><p id="msg">Opening the shared device…</p><script>%s</script></body></html>
`, script)
}

// ipLimiter bounds what one visitor can ask for: requests per minute, a
// much tighter count for POST /api/pair, and open streams. It forgets a
// visitor after a quiet minute and holds at most ipLimiterMax of them; past
// that, new visitors are refused until old ones age out.
type ipLimiter struct {
	mu   sync.Mutex
	now  func() time.Time
	seen map[string]*ipBucket
}

type ipBucket struct {
	window  time.Time
	reqs    int
	pairs   int
	streams int
}

const (
	ipLimiterMax    = 4096
	ipReqsPerMinute = 600
	ipPairPerMinute = 10
)

func newIPLimiter() *ipLimiter {
	return &ipLimiter{now: time.Now, seen: map[string]*ipBucket{}}
}

func (l *ipLimiter) bucket(ip string) *ipBucket {
	now := l.now()
	b := l.seen[ip]
	if b == nil {
		if len(l.seen) >= ipLimiterMax {
			for k, o := range l.seen {
				if o.streams == 0 && now.Sub(o.window) >= time.Minute {
					delete(l.seen, k)
				}
			}
			if len(l.seen) >= ipLimiterMax {
				return nil
			}
		}
		b = &ipBucket{window: now}
		l.seen[ip] = b
	}
	if now.Sub(b.window) >= time.Minute {
		b.window, b.reqs, b.pairs = now, 0, 0
	}
	return b
}

func (l *ipLimiter) allow(ip string, pair bool) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.bucket(ip)
	if b == nil {
		return false
	}
	b.reqs++
	if pair {
		b.pairs++
	}
	return b.reqs <= ipReqsPerMinute && (!pair || b.pairs <= ipPairPerMinute)
}

func (l *ipLimiter) openStream(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.bucket(ip)
	if b == nil || b.streams >= shareStreamsPerIP {
		return false
	}
	b.streams++
	return true
}

func (l *ipLimiter) closeStream(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if b := l.seen[ip]; b != nil && b.streams > 0 {
		b.streams--
	}
}

// trackingListener wraps every accepted connection, so Close can reach the
// ones a handler hijacked: Hijack hands back this same wrapper.
type trackingListener struct {
	net.Listener
	l *shareListener
}

func (t *trackingListener) Accept() (net.Conn, error) {
	c, err := t.Listener.Accept()
	if err != nil {
		return nil, err
	}
	tc := &trackedConn{Conn: c, l: t.l}
	t.l.mu.Lock()
	closed := t.l.ctx.Err() != nil
	if !closed {
		t.l.conns[tc] = struct{}{}
	}
	t.l.mu.Unlock()
	if closed {
		_ = c.Close()
		return nil, errors.New("share listener closed")
	}
	return tc, nil
}

type trackedConn struct {
	net.Conn
	l    *shareListener
	once sync.Once
}

func (c *trackedConn) Close() error {
	c.once.Do(func() {
		c.l.mu.Lock()
		delete(c.l.conns, c)
		c.l.mu.Unlock()
	})
	return c.Conn.Close()
}
