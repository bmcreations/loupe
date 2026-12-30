package httpapi

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/bmcreations/loupe/internal/pairing"
)

// PairPagePath is the page that signs a browser in from a link that carries a
// one-use code: /pair?target=<id>#code=<code>, targets optional. With embed=1
// it signs in a view inside another app and forwards it to that view:
// /pair?embed=1&follow=<mode>&target=<id>#code=<code>.
const PairPagePath = "/pair"

// codePageScript redeems a link's one-use code. The code rides in the
// fragment, so it never reaches a log; the script reads it, clears it from
// the address bar and history, trades it for a session cookie, and opens
// loupe on the targets.
//
// With keepSession, a browser that already has more than a share's session
// keeps it, and the code is left to expire. Otherwise a link from someone else
// who can mint codes would move this browser onto a session they named, and
// each `loupe setup` would leave one more session behind.
//
// An embed's query stays in its address, so a webview that reloads the page
// still gets one it may frame.
const codePageScript = `(function () {
  var embed = %t, query = location.search, asked = new URLSearchParams(query);
  var targets = %s || asked.getAll("target");
  var keepSession = %t;
  var msg = document.getElementById("msg");
  var m = /(?:^#|&)code=([^&]+)/.exec(location.hash);
  history.replaceState(null, "", location.pathname + (embed ? query : ""));
  var code = "";
  try { code = m ? decodeURIComponent(m[1]) : ""; } catch (e) {}
  if (!code) { msg.textContent = "This link has no code. Ask for a new link."; return; }
  fetch("/api/pair", {
    method: "POST",
    credentials: "same-origin",
    headers: {"Content-Type": "application/json"},
    body: JSON.stringify({code: code, kind: %q, keepSession: keepSession})
  }).then(function (r) {
    if (r.ok && embed) {
      var follow = asked.get("follow");
      location.replace("/?embed=1" + (follow ? "&follow=" + encodeURIComponent(follow) : "") +
        (targets[0] ? "&target=" + encodeURIComponent(targets[0]) : ""));
      return;
    }
    if (r.ok) {
      location.replace("/" + targets.map(function (t, i) { return (i ? "&" : "?") + "target=" + encodeURIComponent(t); }).join(""));
      return;
    }
    msg.textContent = r.status === 429 ? "Too many tries. Wait a minute and open the link again."
      : embed ? "This view's link was already used or has ended. Open the view again."
      : keepSession ? "This link was already used or has ended, or this browser is signed in to a share that is still open. Ask for a new link, or use another browser."
      : "This link was already used or has ended. Ask for a new link.";
  }).catch(function () { msg.textContent = "Could not reach loupe. Try again."; });
})();`

// ServeCodePage writes the page that redeems a link's code. targets nil takes
// them from the link; opening is what it says meanwhile, plain text loupe
// wrote.
func ServeCodePage(w http.ResponseWriter, targets []string, keepSession bool, opening string) {
	serveCodePage(w, targets, keepSession, false, opening, "frame-ancestors 'none'")
}

func serveCodePage(w http.ResponseWriter, targets []string, keepSession, embed bool, opening, framing string) {
	t, _ := json.Marshal(targets)
	kind := pairing.KindBrowser
	if embed {
		kind = pairing.KindEmbed
	}
	script := fmt.Sprintf(codePageScript, embed, t, keepSession, kind)
	sum := sha256.Sum256([]byte(script))
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'sha256-"+base64.StdEncoding.EncodeToString(sum[:])+
		"'; connect-src 'self'; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'; "+framing)
	fmt.Fprintf(w, `<!DOCTYPE html>
<html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<meta name="referrer" content="no-referrer"><title>loupe</title>
<style>body{font:16px -apple-system,system-ui,sans-serif;background:#111;color:#eee;display:flex;align-items:center;justify-content:center;height:100vh;margin:0}</style>
</head><body><p id="msg">%s</p><script>%s</script></body></html>
`, opening, script)
}

// handlePairPage is GET /pair. It holds nothing secret, so authed lets it
// through with no credential, which is what its visitor has.
func (s *Server) handlePairPage(w http.ResponseWriter, r *http.Request) {
	if embedRequested(r.URL) {
		serveCodePage(w, nil, true, true, "Signing in…", s.frameAncestors(r))
		return
	}
	ServeCodePage(w, nil, true, "Signing in…")
}
