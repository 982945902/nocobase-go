package authorization

import (
	"encoding/json"
	"net/http"

	"nocobase.local/server/internal/apierror"
)

// RegisterRoutes mounts the permissions endpoint using the host's session
// resolver. The resolver must verify the session and return the authenticated
// account, or return its normal authentication error.
func (s *Service) RegisterRoutes(mux *http.ServeMux, currentPrincipal func(*http.Request) (Principal, error)) {
	mux.HandleFunc("GET /api/authorization/permissions", func(w http.ResponseWriter, r *http.Request) {
		if currentPrincipal == nil {
			apierror.Write(w, r, unauthenticated())
			return
		}
		principal, err := currentPrincipal(r)
		if err != nil {
			apierror.Write(w, r, err)
			return
		}
		permissions, err := s.Resolve(r.Context(), principal)
		if err != nil {
			apierror.Write(w, r, err)
			return
		}
		snapshot, err := permissions.Snapshot(r.Context())
		if err != nil {
			apierror.Write(w, r, err)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(struct {
			Data Snapshot `json:"data"`
		}{Data: snapshot})
	})
}
