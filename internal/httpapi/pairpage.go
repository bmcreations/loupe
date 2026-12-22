package httpapi

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
)

// PairPagePath is the page that signs a browser in from a link that carries a
// one-use code: /pair?target=<id>#code=<code>, targets optional.
const PairPagePath = "/pair"

// codePageScript redeems a link's one-use code. The code rides in the
// fragment, so it never reaches a log; the script reads it, clears it from
// the address bar and history, trades it for a session cookie, and opens
// loupe on the targets.
//
// With skipSignedIn, a browser that already has more than a share's session
// keeps it: the code is left to expire. Otherwise a link from someone else
// who can mint codes would move this browser onto a session they named, and
// each `loupe setup` would leave one more session behind.
const codePageScript = `(function () {
  var targets = %s || new URLSearchParams(location.search).getAll("target");
  var skipSignedIn = %t;
  var msg = document.getElementById("msg");
  var m = /(?:^#|&)code=([^&]+)/.exec(location.hash);
  history.replaceState(null, "", location.pathname);
  if (!m) { msg.textContent = "This link has no code. Ask for a new link."; return; }
  function open() {
    location.replace("/" + targets.map(function (t, i) { return (i ? "&" : "?") + "target=" + encodeURIComponent(t); }).join(""));
  }
  function redeem() {
    return fetch("/api/pair", {
      method: "POST",
      credentials: "same-origin",
      headers: {"Content-Type": "application/json"},
      body: JSON.stringify({code: decodeURIComponent(m[1]), kind: "browser"})
    }).then(function (r) {
      if (r.ok) { open(); return; }
      msg.textContent = r.status === 429 ? "Too many tries. Wait a minute and open the link again."
        : "This link was already used or has ended. Ask for a new link.";
    });
  }
  var signedIn = skipSignedIn
    ? fetch("/api/auth", {credentials: "same-origin"}).then(function (r) { return r.json(); })
        .then(function (a) { return a.method !== "none" && !a.scope; })
    : Promise.resolve(false);
  signedIn.then(function (yes) { return yes ? open() : redeem(); })
    .catch(function () { msg.textContent = "Could not reach loupe. Try again."; });
})();`

// ServeCodePage writes the page that redeems a link's code. targets nil takes
// them from the link; opening is what it says meanwhile, plain text loupe
// wrote.
func ServeCodePage(w http.ResponseWriter, targets []string, skipSignedIn bool, opening string) {
	t, _ := json.Marshal(targets)
	script := fmt.Sprintf(codePageScript, t, skipSignedIn)
	sum := sha256.Sum256([]byte(script))
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'sha256-"+base64.StdEncoding.EncodeToString(sum[:])+
		"'; connect-src 'self'; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	fmt.Fprintf(w, `<!DOCTYPE html>
<html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<meta name="referrer" content="no-referrer"><title>loupe</title>
<style>body{font:16px -apple-system,system-ui,sans-serif;background:#111;color:#eee;display:flex;align-items:center;justify-content:center;height:100vh;margin:0}</style>
</head><body><p id="msg">%s</p><script>%s</script></body></html>
`, opening, script)
}

// handlePairPage is GET /pair. It holds nothing secret, so authed lets it
// through with no credential, which is what its visitor has.
func (s *Server) handlePairPage(w http.ResponseWriter, _ *http.Request) {
	ServeCodePage(w, nil, true, "Signing in…")
}
