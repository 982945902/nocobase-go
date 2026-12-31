package authentication

import (
	"context"
	"net/http"

	"nocobase.local/server/internal/apierror"
)

// CheckMutationOrigin applies the authentication service's origin policy to cookie-bearing writes.
func (s *Service) CheckMutationOrigin(r *http.Request) error {
	code, message := s.originViolation(r, false)
	if code == "" {
		return nil
	}
	return apierror.New(apierror.Options{Status: apierror.PermissionDenied, Reason: code, Domain: "authentication", Message: message})
}

const demoVisitorSessionPrefix = "demo-visitor_"

type demoVisitorKey struct{}

// IssueDemoVisitorSession uses the existing authentication admission and cookie
// policy for an identity selected by the opt-in demo plugin.
func (s *Service) IssueDemoVisitorSession(w http.ResponseWriter, r *http.Request, userID string) (bool, error) {
	if !s.options.EnableDemoPasswordSessions {
		return false, apierror.New(apierror.Options{Status: apierror.PermissionDenied, Reason: "DEMO_MODE_REQUIRED", Domain: "demoMode", Message: "Demo Mode is required."})
	}
	if !s.PrepareExternalSignIn(w, r) {
		return false, nil
	}
	ctx := r.Context()
	if len(r.Header.Values("Cookie")) != 0 {
		if token, _, err := s.authoritativeToken(ctx, r.Header); err == nil && token != "" {
			if identity, err := s.deleteSession(ctx, token); err == nil && identity != nil && s.options.OnSignOut != nil {
				s.options.OnSignOut(ctx, *identity)
			}
		}
	}
	signedIn, err := s.FinishExternalSignIn(w, r.WithContext(context.WithValue(ctx, demoVisitorKey{}, true)), userID, true)
	return signedIn != nil, err
}
