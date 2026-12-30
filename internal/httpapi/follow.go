package httpapi

import "net/http"

// handleFollow is GET /api/follow, which answers FollowResponse once it is
// built. Until then CapFollow is absent from Capabilities.
func (s *Server) handleFollow(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusNotImplemented, ErrorResponse{Error: "this loupe cannot follow an agent's device"})
}
