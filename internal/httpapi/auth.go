package httpapi

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"html"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
)

// tokenCookie holds the shared token once a request has presented it in the
// query string, so a phone can open one bookmarked link and keep working.
const tokenCookie = "loupe_token"

// NewToken returns a fresh shared secret. 32 bytes because this guards a
// device someone can drive, not a page they can read.
func NewToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic("loupe: no entropy for a token: " + err.Error())
	}
	return hex.EncodeToString(b)
}

// SetToken enables authentication. An empty token disables it, which is what
// -no-auth does; the warning belongs at startup, not here.
func (s *Server) SetToken(t string) { s.token = t }

// authed wraps a handler with the token check.
//
// Three ways in, because three kinds of caller cannot all use the same one:
// an agent sends Authorization, a browser that has already been here sends the
// cookie, and a freshly opened link carries the token in the query string. The
// query form is how a phone bookmark works at all, so it is not optional -- it
// is also the leakiest, which is why a browser navigation is redirected to
// strip it once the cookie is set.
//
// The cookie is the one credential a browser attaches on its own, so it is the
// one that needs an Origin check. SameSite=Strict stops another site, but a
// site is scheme and registrable domain: a page on another port of this host
// is same-site and its requests carry the cookie. Bearer and ?token= need no
// check, because a page that can present the token was not forged by someone
// who lacks it.
//
// A paired device presents a session instead (pairing.go): an lsn_ token as
// Bearer, or the loupe_session cookie, which gets the same Origin check. The
// handler finds which credential it was on the request's context (credOf).
//
// A view embedded in another app presents the loupe_embed cookie, which other
// sites' requests can carry too; embedCheck (embed.go) says which count.
func (s *Server) authed(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Every response, because the token rides in the first URL a phone
		// opens and in the /wt URL, and a Referer would carry it to whatever
		// the page links to.
		w.Header().Set("Referrer-Policy", "no-referrer")
		// A token redirect or a rejected asset request never reaches handleRoot.
		if isNavigation(r.URL.Path) {
			setNoStore(w)
		}

		// Through a share's listener: only that share's credentials, and
		// before -no-auth, so a tunnel never carries the master token's
		// authority even on a server that runs without one.
		if share := r.Header.Get(HeaderShare); share != "" {
			s.serveBound(w, r, share, next)
			return
		}

		// -no-auth: every caller holds what the master token would give,
		// pairing included.
		if s.token == "" {
			if strings.HasPrefix(r.URL.Path, "/api/cloud/") && !allowNoAuthCloud(w, r) {
				return
			}
			next.ServeHTTP(w, withCred(r, credential{method: credMaster}))
			return
		}
		if r.URL.Path == "/healthz" || r.URL.Path == PairPagePath || isHomeScreenAsset(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}

		if s.tokenMatches(bearer(r)) {
			next.ServeHTTP(w, withCred(r, credential{method: credMaster}))
			return
		}
		// A session sent as Bearer: a Handset install, a peer hub, a remote
		// agent paired with `loupe pair -bearer`. It carries the master
		// token's authority (the pairing spec's "Not in this spec": scopes).
		// A scoped one (a share's) is held to its scope (share.go).
		if sess := s.sessionFromBearer(r); sess != nil {
			s.serveSession(w, r, sess, next)
			return
		}

		q := r.URL.Query().Get("token")
		if s.tokenMatches(cookieToken(r)) && !s.tokenMatches(q) {
			if !sameOrigin(r) {
				forbidCrossOriginCookie(w, r)
				return
			}
			next.ServeHTTP(w, withCred(r, credential{method: credMaster}))
			return
		}
		// A browser paired with a code. Not when ?token= came along: that
		// branch below sets the master cookie and strips the query, as it
		// always has.
		if !s.tokenMatches(q) {
			if sess := s.sessionFromCookie(r); sess != nil {
				if !sameOrigin(r) {
					forbidCrossOriginCookie(w, r)
					return
				}
				// A scoped cookie was set to end at the share's deadline
				// and is never stretched.
				if sess.Scope == nil {
					s.refreshSessionCookie(w, r, sess.ID)
				}
				s.serveSession(w, r, sess, next)
				return
			}
			if verdict := embedCheck(r); verdict != embedIgnored {
				if sess := s.sessionFromEmbedCookie(r); sess != nil {
					if verdict == embedForeign {
						forbidCrossOriginCookie(w, r)
						return
					}
					s.refreshEmbedCookie(w, r, sess.ID)
					s.serveSession(w, r, sess, next)
					return
				}
			}
		}

		if s.tokenMatches(q) {
			http.SetCookie(w, &http.Cookie{
				Name:  tokenCookie,
				Value: s.token,
				Path:  "/",
				// Strict rather than Lax: /api/input drives a real device, and
				// a cookie is attached by the browser whoever asked for the
				// request. Strict is what stops another page on the tailnet
				// from issuing one.
				SameSite: http.SameSiteStrictMode,
				// Secure when the client reached us over TLS (directly or via
				// a loopback TLS-terminating proxy). Setting it on a plain-http
				// run would make the cookie unstorable, and since the redirect
				// below strips the token from the URL, the next request would
				// arrive with neither and 401.
				Secure: isHTTPS(r),
				// Readable by script on purpose. The client has to put the
				// token on the /wt URL itself, because WebTransport sends no
				// cookies, and the token is in the address bar of the link
				// that got here anyway.
				HttpOnly: false,
				MaxAge:   int((30 * 24 * 60 * 60)),
			})
			// Only a page load is worth redirecting. Rewriting a transport or
			// API URL would turn one round trip into two and, for /wt, would
			// drop the token the handler still needs.
			if r.Method == http.MethodGet && isNavigation(r.URL.Path) {
				stripped := *r.URL
				vals := stripped.Query()
				vals.Del("token")
				stripped.RawQuery = vals.Encode()
				http.Redirect(w, r, stripped.RequestURI(), http.StatusSeeOther)
				return
			}
			next.ServeHTTP(w, withCred(r, credential{method: credMaster}))
			return
		}

		// The code exchange and the auth probe answer callers with no
		// credential; everything else stops here.
		if isOpenAuthPath(r.URL.Path) {
			next.ServeHTTP(w, withCred(r, credential{method: credNone}))
			return
		}

		w.Header().Set("WWW-Authenticate", `Bearer realm="loupe"`)
		if r.Method == http.MethodGet && isNavigation(r.URL.Path) {
			w.Header().Set("Content-Security-Policy", s.frameAncestors(r))
			// Never the token form inside another app's window: the master
			// token must not be typed there.
			if embedRequested(r.URL) {
				http.Error(w, "loupe: this view is not signed in, or was signed out. "+
					"Open it again from the app that showed it.", http.StatusUnauthorized)
				return
			}
			if acceptsHTML(r) {
				writeTokenPrompt(w, r, q != "")
				return
			}
		}
		http.Error(w, "loupe: a token is required. Open the link the server "+
			"printed at startup, or send Authorization: Bearer <token>.",
			http.StatusUnauthorized)
	})
}

func acceptsHTML(r *http.Request) bool {
	return strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/html")
}

// writeTokenPrompt serves a minimal sign-in form on 401 for browser
// navigations that arrive without a cookie or valid ?token= (such as CI live
// viewer links). Submitting sends ?token= to the same path, which sets the
// cookie and 303-redirects to strip the token from the address bar.
func writeTokenPrompt(w http.ResponseWriter, r *http.Request, invalid bool) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusUnauthorized)

	var hidden strings.Builder
	q := r.URL.Query()
	keys := make([]string, 0, len(q))
	for k := range q {
		if k == "token" {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		for _, v := range q[k] {
			hidden.WriteString(`<input type="hidden" name="`)
			hidden.WriteString(html.EscapeString(k))
			hidden.WriteString(`" value="`)
			hidden.WriteString(html.EscapeString(v))
			hidden.WriteString(`">`)
		}
	}

	var errBlock string
	if invalid {
		errBlock = `<p class="err" role="alert">That token was rejected. Check your token and try again.</p>`
	}
	var targetNote string
	if target := q.Get("target"); target != "" {
		targetNote = `<p class="sub">Target: <code>` + html.EscapeString(target) + `</code></p>`
	} else {
		targetNote = `<p class="sub">Enter this server's access token to open the viewer.</p>`
	}

	page := `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>Sign in — loupe</title>
<style>
  :root { color-scheme: dark; }
  * { box-sizing: border-box; }
  body {
    margin: 0; min-height: 100vh; display: grid; place-items: center; padding: 24px;
    background: #0b0d12; color: #f3f4f6;
    font: 15px/1.5 -apple-system, BlinkMacSystemFont, "SF Pro Text", "Segoe UI", sans-serif;
  }
  main {
    width: 100%; max-width: 380px; padding: 28px 24px 24px;
    background: #141821; border: 1px solid #262c3a; border-radius: 14px;
    box-shadow: 0 18px 48px rgba(0, 0, 0, .45);
  }
  h1 { margin: 0 0 6px; font-size: 19px; font-weight: 600; letter-spacing: -0.01em; }
  .sub { margin: 0 0 18px; font-size: 13.5px; color: #9ca3af; }
  .sub code {
    font-family: ui-monospace, SFMono-Regular, Menlo, monospace; font-size: 12.5px;
    color: #e5e7eb; background: #1f2533; padding: 2px 6px; border-radius: 5px;
  }
  .err {
    margin: 0 0 14px; padding: 9px 11px; font-size: 13px; border-radius: 8px;
    background: rgba(239, 68, 68, .12); border: 1px solid rgba(239, 68, 68, .35); color: #fca5a5;
  }
  label { display: block; margin-bottom: 6px; font-size: 13px; color: #d1d5db; }
  input[type=password] {
    width: 100%; padding: 10px 12px; border-radius: 8px; border: 1px solid #323a4d;
    background: #0d1017; color: #f9fafb; font: 14px ui-monospace, SFMono-Regular, Menlo, monospace;
    outline: none;
  }
  input[type=password]:focus { border-color: #38bdf8; box-shadow: 0 0 0 3px rgba(56, 189, 248, .18); }
  button {
    width: 100%; margin-top: 14px; padding: 10px 14px; border: 0; border-radius: 8px;
    background: #38bdf8; color: #082f49; font: 600 14px/1.2 inherit; cursor: pointer;
  }
  button:hover { background: #7dd3fc; }
</style>
</head>
<body>
<main>
  <h1>Sign in to loupe</h1>` + targetNote + errBlock + `
  <form method="GET" action="` + html.EscapeString(r.URL.Path) + `">` + hidden.String() + `
    <label for="token">Access token</label>
    <input id="token" name="token" type="password" autocomplete="current-password" required autofocus placeholder="Paste token">
    <button type="submit">Continue</button>
  </form>
</main>
</body>
</html>`
	_, _ = w.Write([]byte(page))
}

func forbidCrossOriginCookie(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusForbidden, ErrorResponse{
		Error: "loupe: the cookie was sent from another origin (" +
			r.Header.Get("Origin") + "). Open this server's own page, " +
			"or send Authorization: Bearer <token>.",
	})
}

// sameOrigin reports whether a request's Origin, if it sent one, is this
// server as the request reached it: the scheme the connection used, and the
// Host it asked for. A missing Origin passes, because the native Mac app's
// URLSession sends none and a browser always does on the requests that
// matter here -- a POST, a WebSocket upgrade, a WebTransport CONNECT.
// "null", from a sandboxed frame or a file:// page, is an origin and fails.
func sameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	scheme := "http"
	if isHTTPS(r) {
		scheme = "https"
	}
	return strings.EqualFold(u.Scheme, scheme) &&
		strings.EqualFold(withPort(u.Host, scheme), withPort(r.Host, scheme))
}

// isHTTPS reports whether the client reached this server over TLS: directly
// (r.TLS != nil) or through a TLS-terminating reverse proxy running on
// loopback (cloudflared, tailscale serve, caddy, nginx) that sets
// X-Forwarded-Proto: https. A non-loopback peer's X-Forwarded-Proto header is
// ignored so a remote plain-HTTP caller cannot spoof HTTPS.
func isHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	if !isLoopbackRemote(r.RemoteAddr) {
		return false
	}
	proto := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0])
	return strings.EqualFold(proto, "https")
}

func isLoopbackRemote(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// withPort spells out the scheme's default port, so https://host and
// https://host:443 compare equal.
func withPort(host, scheme string) string {
	if u := (&url.URL{Host: host}); u.Port() != "" {
		return host
	}
	if scheme == "https" {
		return host + ":443"
	}
	return host + ":80"
}

// isHomeScreenAsset reports whether a path is one of the files iOS reads to
// add the page to the Home Screen. They are open because nothing says Safari
// sends the cookie when it fetches them, and a 401 there leaves a screenshot
// of the page where the icon should be. None of them is secret: the manifest
// carries the token only when the request that asked for it already held
// one (see handleManifest).
func isHomeScreenAsset(path string) bool {
	switch path {
	case manifestPath, "/icon.svg", "/icon-180.png", "/icon-192.png", "/icon-512.png":
		return true
	}
	return false
}

// isNavigation reports whether a path is a page a browser is displaying, as
// opposed to a transport endpoint or an API call.
func isNavigation(path string) bool {
	switch path {
	case "/ws", "/wt":
		return false
	}
	return !strings.HasPrefix(path, "/api/")
}

// tokenMatches compares in constant time. The lengths are equal in every real
// case, and ConstantTimeCompare returns 0 rather than leaking when they are not.
func (s *Server) tokenMatches(got string) bool {
	if got == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(s.token)) == 1
}

func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}

func cookieToken(r *http.Request) string {
	c, err := r.Cookie(tokenCookie)
	if err != nil {
		return ""
	}
	return c.Value
}

// secretParams are the query and fragment keys whose values are
// credentials: the master token, a stream ticket, and a pairing code (which
// a pairing link carries in its fragment).
var secretParams = []string{"token", "ticket", "code"}

func isSecretParam(k string) bool {
	for _, p := range secretParams {
		if k == p {
			return true
		}
	}
	return false
}

// holdsSecretParam is a cheap test for whether a string might carry one of
// secretParams, before it is parsed as a URL.
func holdsSecretParam(s string) bool {
	for _, p := range secretParams {
		if strings.Contains(s, p+"=") {
			return true
		}
	}
	return false
}

// redactQuery returns a raw query string with every secret value replaced by
// REDACTED, for writing a URL anywhere that outlives the request: the trace
// and the logs are files on disk, and the token in them would be as good as
// the one in the token file. The rest of the query is kept byte for byte.
func redactQuery(raw string) string {
	if raw == "" {
		return raw
	}
	parts := strings.Split(raw, "&")
	for i, p := range parts {
		k, _, _ := strings.Cut(p, "=")
		if uk, err := url.QueryUnescape(k); err == nil {
			k = uk
		}
		if isSecretParam(k) {
			parts[i] = k + "=REDACTED"
		}
	}
	return strings.Join(parts, "&")
}

// redactURL is redactQuery for a whole URL string, as a client sends one in a
// record: the query between ? and #, and the fragment, which is where a
// pairing link carries its code.
func redactURL(u string) string {
	rest, frag, hasFrag := strings.Cut(u, "#")
	out := rest
	if base, q, ok := strings.Cut(rest, "?"); ok {
		out = base + "?" + redactQuery(q)
	}
	if hasFrag {
		out += "#" + redactQuery(frag)
	}
	return out
}
