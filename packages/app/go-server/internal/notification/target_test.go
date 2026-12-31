package notification

import (
	"testing"

	"nocobase.local/server/internal/config"
)

func TestPublicNotificationTargets(t *testing.T) {
	cfg := &config.Config{}
	s := &Service{options: Options{DefaultLocale: "en-US", AccountMailConfig: cfg}}
	for _, tc := range []struct{ origin, base, path, want string }{
		{"https://portal.example.org/", "/main/", "/tasks/1?q=ok#edit", "https://portal.example.org/main/tasks/1?q=ok#edit"},
		{"https://portal.example.org", "main", "/tasks/1", "https://portal.example.org/main/tasks/1"},
		{"https://portal.example.org", "@elsewhere.org", "/tasks", "https://portal.example.org/@elsewhere.org/tasks"},
		{"https://portal.example.org", "/app?query", "/tasks", ""},
		{"https://portal.example.org", "/app#part", "/tasks", ""},
		{"https://portal.example.org", "/app name", "/tasks", ""},
		{"https://portal.example.org", "/app", "//elsewhere.org/", ""},
		{"https://portal.example.org", "/app", "/%2E%2e%2ftasks", ""},
		{"https://portal.example.org", "/app", "/%5celsewhere", ""},
		{"https://portal.example.org#", "", "/tasks", ""},
		{"https://portal.example.org/path", "", "/tasks", ""},
		{"https://user@portal.example.org", "", "/tasks", ""},
		{"https://dev.localhost.", "", "/tasks", ""},
		{"", "", "/tasks", ""},
	} {
		cfg.App.PublicOrigin, cfg.App.PublicBasePath = tc.origin, tc.base
		got := s.RenderOptions(map[string]string{"type": "route", "path": tc.path})
		if got["targetUrl"] != tc.want || got["locale"] != "en-US" {
			t.Errorf("%+v => %v", tc, got)
		}
	}
	for _, address := range []string{"javascript:alert(1)", "https://localhost/", "https://user@domain.test/", "https://domain.test/../x", "https://domain.test/x%2f..", "https://domain.test/path\\bad"} {
		if s.RenderOptions(map[string]string{"type": "url", "url": address})["targetUrl"] != "" {
			t.Error(address)
		}
	}
}
