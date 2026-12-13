package server

import "net/http"

// Handler builds the production HTTP routing table. It lives in the
// server package (main.go just mounts it) so the routing contract —
// including the JSON 404 for unknown /api/v1/* paths (audit #43) — is
// testable with httptest.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", s.Health)
	mux.HandleFunc("/api/v1/join", s.Join)
	mux.HandleFunc("/api/v1/state", s.State)
	mux.HandleFunc("/api/v1/leaderboard", s.Leaderboard)
	mux.HandleFunc("/api/v1/results", s.Results)
	mux.HandleFunc("/api/v1/start", s.Start)
	mux.HandleFunc("/api/v1/stop", s.Stop)
	mux.HandleFunc("/api/v1/pause", s.PauseHTTP)
	mux.HandleFunc("/api/v1/resume", s.ResumeHTTP)
	mux.HandleFunc("/api/v1/remove", s.RemoveHTTP)
	mux.HandleFunc("/ws", s.WebSocket)

	// Viewer routes.
	if v := s.GetViewer(); v != nil {
		mux.HandleFunc("/", v.ServeViewerHandler)
		mux.HandleFunc("/viewer", v.ServeViewerHandler)
		mux.HandleFunc("/api/v1/viewer/", v.ServeViewerHandler)
	} else {
		mux.HandleFunc("/", s.NotFound)
	}

	// Unknown /api/v1/* paths must answer with the JSON error shape, not
	// the viewer HTML the "/" catch-all serves: the exact endpoint
	// patterns above are more specific and keep winning, and the
	// "/api/v1/viewer/" subtree pattern outranks this one for viewer
	// endpoints — the viewer handler answers unknown paths under it with
	// the same envelope (audit #43, #115).
	mux.HandleFunc("/api/v1/", s.NotFound)
	return mux
}

// NotFound answers with the standard JSON error envelope used by the
// other API error responses.
func (s *Server) NotFound(w http.ResponseWriter, r *http.Request) {
	writeUnknownEndpoint(w)
}

// writeUnknownEndpoint is the single implementation of the 404 envelope for
// unknown /api/v1/ paths. Two routing paths have to produce it: the
// "/api/v1/" catch-all above, and the "/api/v1/viewer/" subtree that the
// mux sends to the viewer handler (audit #43, #115).
func writeUnknownEndpoint(w http.ResponseWriter) {
	writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown endpoint"})
}
