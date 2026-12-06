package web

import "time"

// SetClock overrides the server clock used for CSRF tokens, the
// maintenance banner and the homepage last-maintenance window.
func (s *Server) SetClock(now func() time.Time) { s.now = now }

// CSRFToken issues a form token as if the /admin page were rendered at
// issued.
func (s *Server) CSRFToken(issued time.Time) string { return s.csrfToken(issued) }
