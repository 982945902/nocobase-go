package demomode

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/users"
)

var cookieValue = regexp.MustCompile(`^[a-zA-Z0-9._-]{1,100}$`)

// VisitorPreferences isolates the three shared-account presentation preferences per browser.
func (s *Service) VisitorPreferences(w http.ResponseWriter, r *http.Request) (users.PreferenceOverlay, error) {
	if !s.Enabled() {
		return nil, nil
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		if s.PreferenceOrigin == nil {
			return nil, fmt.Errorf("demo preference origin validation is unavailable")
		}
		if err := s.PreferenceOrigin(r); err != nil {
			return nil, err
		}
	}
	w.Header().Set("Cache-Control", "private, no-store")
	p := &visitorPreferences{service: s, values: make(map[string]json.RawMessage, len(s.preferences))}
	for key, value := range s.preferences {
		if cookie, err := r.Cookie(s.preferenceCookieName(key)); err == nil && cookieValue.MatchString(cookie.Value) {
			value = cookie.Value
		}
		p.values[key], _ = json.Marshal(value)
	}
	return p, nil
}

func (s *Service) preferenceCookieName(key string) string {
	return "nocobase_demo_" + s.cookieScope + "_" + strings.ReplaceAll(key, ".", "_")
}

// cookieNameScope encodes the complete mount path as a cookie-name component.
func cookieNameScope(path string) string {
	var result strings.Builder
	const hex = "0123456789ABCDEF"
	for i := range len(path) {
		ch := path[i]
		if ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || strings.ContainsRune("-._~", rune(ch)) {
			result.WriteByte(ch)
			continue
		}
		result.WriteByte('%')
		result.WriteByte(hex[ch>>4])
		result.WriteByte(hex[ch&15])
	}
	return result.String()
}

type visitorPreferences struct {
	service *Service
	values  map[string]json.RawMessage
}

func (p *visitorPreferences) Values() map[string]json.RawMessage { return p.values }

func (p *visitorPreferences) Validate(value json.RawMessage) error {
	var text string
	if err := json.Unmarshal(value, &text); err != nil || !cookieValue.MatchString(text) {
		return apierror.New(apierror.Options{Status: apierror.InvalidArgument, Reason: "INVALID_PREFERENCE_VALUE", Domain: "users", Message: "A demo presentation preference must be a non-empty identifier of at most 100 characters."})
	}
	return nil
}

func (p *visitorPreferences) Commit(w http.ResponseWriter, changes map[string]json.RawMessage) {
	for key, value := range changes {
		cookie := &http.Cookie{
			Name: p.service.preferenceCookieName(key), Path: p.service.cookiePath, HttpOnly: true,
			Secure: p.service.secureCookies, Partitioned: p.service.secureCookies, SameSite: http.SameSiteLaxMode,
		}
		if p.service.secureCookies {
			cookie.SameSite = http.SameSiteNoneMode
		}
		if value == nil {
			cookie.MaxAge = -1
		} else {
			_ = json.Unmarshal(value, &cookie.Value)
			p.values[key] = value
		}
		http.SetCookie(w, cookie)
	}
}
