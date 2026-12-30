package httpapi

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/bmcreations/loupe/internal/config"
	"github.com/bmcreations/loupe/internal/pairing"
	"github.com/bmcreations/loupe/internal/wsx"
)

// embedCookie holds the session of a view inside another app's webview. It is
// SameSite=None, which an iframe under a vscode-webview: page needs, so any
// site's request can carry it. embedCheck is what the other cookies get from
// SameSite=Strict.
const embedCookie = "loupe_embed"

func init() {
	AddCapability(CapEmbed)
	AddCapability(CapEmbedOnlyCodes)
}

// embedVerdict is what embedCheck makes of a request that carries the embed
// cookie, before anything reads the cookie's value.
type embedVerdict int

const (
	// embedIgnored: the cookie counts for nothing, as if it had not been sent.
	embedIgnored embedVerdict = iota
	embedForeign
	embedAccepted
)

// embedCheck decides whether a request may use the embed cookie. The browser
// must say, in Fetch Metadata, that the page asking is loupe's own, or that
// this is a plain navigation to a viewer page, which only shows something. An
// API path is no viewer page, so only loupe's own page may navigate to one.
//
// A WebSocket upgrade is the one request that may come without Fetch Metadata,
// because an editor's webview sends none there. It must name loupe's origin
// instead: sameOrigin alone passes a request with no Origin at all. It must
// also be an upgrade wsx.Upgrade would complete, because handleWS acquires the
// target, which can boot it, before it upgrades.
//
// /wt never takes the cookie. An embed streams over /ws.
func embedCheck(r *http.Request) embedVerdict {
	if r.URL.Path == "/wt" {
		return embedIgnored
	}
	if !sameOrigin(r) {
		return embedForeign
	}
	site := r.Header.Get("Sec-Fetch-Site")
	if r.URL.Path == "/ws" {
		if r.Header.Get("Origin") != "" && (site == "" || site == "same-origin") &&
			wsx.CheckHandshake(r) == nil {
			return embedAccepted
		}
		return embedIgnored
	}
	mode, dest := r.Header.Get("Sec-Fetch-Mode"), r.Header.Get("Sec-Fetch-Dest")
	if site == "" || mode == "" || dest == "" {
		return embedIgnored
	}
	if site == "same-origin" {
		return embedAccepted
	}
	if r.Method == http.MethodGet && mode == "navigate" && (dest == "iframe" || dest == "document") && isNavigation(r.URL.Path) {
		return embedAccepted
	}
	return embedIgnored
}

// sessionFromEmbedCookie returns the live embed session the cookie names. An
// ordinary session's token is refused here, as an embed's is everywhere else.
func (s *Server) sessionFromEmbedCookie(r *http.Request) *pairing.Session {
	if s.pairing == nil {
		return nil
	}
	c, err := r.Cookie(embedCookie)
	if err != nil {
		return nil
	}
	if row, ok := s.pairing.Authenticate(c.Value); ok && row.Kind == pairing.KindEmbed {
		return &row
	}
	return nil
}

// setEmbedCookie writes the embed's cookie. Secure even over plain HTTP: a
// browser stores a SameSite=None cookie only with it, and takes it from
// localhost. Partitioned keeps the cookie to the app that framed the page.
func setEmbedCookie(w http.ResponseWriter, token string) {
	http.SetCookie(w, &http.Cookie{
		Name:        embedCookie,
		Value:       token,
		Path:        "/",
		SameSite:    http.SameSiteNoneMode,
		Secure:      true,
		HttpOnly:    true,
		Partitioned: true,
		MaxAge:      int(pairing.SessionTTL.Seconds()),
	})
}

// refreshEmbedCookie is refreshSessionCookie for the embed's cookie.
func (s *Server) refreshEmbedCookie(w http.ResponseWriter, r *http.Request, id string) {
	if !s.cookieStale(id) {
		return
	}
	if c, err := r.Cookie(embedCookie); err == nil {
		setEmbedCookie(w, c.Value)
	}
}

// embedRequested reports whether a page was asked for as an embedded view.
func embedRequested(u *url.URL) bool { return u.Query().Get("embed") == "1" }

// embedAncestors lists who besides loupe itself may frame an embedded view.
func (s *Server) embedAncestors() []string {
	if s.cfg == nil {
		return config.Default().EmbedAncestors
	}
	return s.cfg.EmbedAncestors()
}

// frameAncestors is the CSP directive for a viewer page: loupe's own origin,
// and the embedAncestors setting for an embedded view.
func (s *Server) frameAncestors(r *http.Request) string {
	d := "frame-ancestors 'self'"
	if embedRequested(r.URL) {
		if a := s.embedAncestors(); len(a) > 0 {
			d += " " + strings.Join(a, " ")
		}
	}
	return d
}
