package server

import (
	"net/http"
	"strings"

	"github.com/amuhak/lockin/internal/db"
)

// parseAdmins normalizes a comma-separated username list (case-insensitive, blanks dropped).
func parseAdmins(names []string) map[string]bool {
	out := map[string]bool{}
	for _, n := range names {
		for _, part := range strings.Split(n, ",") {
			if p := strings.ToLower(strings.TrimSpace(part)); p != "" {
				out[p] = true
			}
		}
	}
	return out
}

// adminEnabled reports whether the admin page exists. Hosted servers need LOCKIN_ADMINS; local
// servers always have it (their operator is the admin).
func (s *Server) adminEnabled() bool {
	return !s.opts.Hosted || len(s.admins) > 0
}

// isAdmin reports whether the request comes from an admin: the machine's operator in local mode,
// a registered account listed in LOCKIN_ADMINS when hosted.
func (s *Server) isAdmin(r *http.Request, user *db.User) bool {
	if !s.opts.Hosted {
		return s.isTrustedLocalOperator(r)
	}
	if user == nil || user.IsGuest || user.Username == nil {
		return false
	}
	return s.admins[strings.ToLower(*user.Username)]
}

// requestIsAdmin is isAdmin for a request that may carry no session.
func (s *Server) requestIsAdmin(r *http.Request) bool {
	user, _, err := s.auth.AuthenticateRequest(r)
	if err != nil {
		user = nil
	}
	return s.isAdmin(r, user)
}

func (s *Server) handleMyStats(w http.ResponseWriter, r *http.Request) {
	user, _, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	st, err := s.db.GetMyStats(user.ID)
	if err != nil {
		writeErrorJSON(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, r, http.StatusOK, st)
}

func (s *Server) handleAdminStats(w http.ResponseWriter, r *http.Request) {
	if !s.adminEnabled() {
		http.NotFound(w, r)
		return
	}
	if s.opts.Hosted {
		user, _, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		if !s.isAdmin(r, user) {
			writeErrorJSON(w, r, http.StatusForbidden, "admin only")
			return
		}
	} else if !s.isAdmin(r, nil) {
		writeErrorJSON(w, r, http.StatusForbidden, "admin only")
		return
	}
	st, err := s.db.GetAdminStats()
	if err != nil {
		writeErrorJSON(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, r, http.StatusOK, st)
}

// handleAdminHTML serves the UI shell for /admin (404 when the admin page is disabled). The
// stats themselves stay behind /api/admin/stats.
func (s *Server) handleAdminHTML(w http.ResponseWriter, r *http.Request) {
	if !s.adminEnabled() {
		http.NotFound(w, r)
		return
	}
	r2 := r.Clone(r.Context())
	r2.URL.Path = "/"
	s.handleStatic(w, r2)
}
