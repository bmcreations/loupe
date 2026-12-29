package httpapi

import (
	"net/http"
	"time"

	"github.com/bmcreations/loupe/internal/pairing"
)

func (s *Server) pairedTestViewer(r *http.Request) bool {
	c := credOf(r)
	return s.pairing != nil && c.bound == "" && c.session != nil && c.session.Kind == pairing.KindBearer &&
		!c.session.Agent && c.session.Scope == nil && c.session.Live(time.Now())
}
