package authentication

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"nocobase.local/server/internal/config"
)

func TestPostgresClientAddress(t *testing.T) {
	db := liveAccountDB(t, "postgres")
	options := func(ip string) (Options, error) {
		t.Helper()
		cfg, err := config.PreviewYAML(config.Options{Root: t.TempDir(), BaseEnv: map[string]string{
			"NODE_ENV": "production", "AUTH_SECRET": fixtureSecret,
		}}, "config.yaml", []byte("auth:\n  rateLimit: {enabled: true, window: 60, max: 1}\n  advanced:\n    ipAddress: "+ip+"\n"))
		if err != nil {
			t.Fatal(err)
		}
		return FromConfig(cfg)
	}
	if _, err := options("{trustedProxies: [10.0.0.0/8, proxy, 10.0.0.1/35]}"); err == nil || !strings.Contains(err.Error(), "proxy, 10.0.0.1/35") {
		t.Fatalf("invalid proxy ranges: %v", err)
	}
	start := func(ip string) (*Service, *http.ServeMux) {
		t.Helper()
		opts, err := options(ip)
		if err != nil {
			t.Fatal(err)
		}
		opts.PublicOrigin = testOrigin
		opts.SignUpDisabled, opts.SignUpWithoutSession, opts.RequireEmailVerification = false, false, false
		s, err := New(db, opts)
		if err != nil {
			t.Fatal(err)
		}
		mux := http.NewServeMux()
		s.Register(mux)
		return s, mux
	}
	s, mux := start("{trustedProxies: [10.0.0.0/8, '::ffff:192.0.2.5'], ipAddressHeaders: [x-client, x-forwarded-for], ipv6Subnet: 56}")
	request := func(peer, chain string) *http.Request {
		r := httptest.NewRequest("GET", "/api/auth/ok", nil)
		r.RemoteAddr = peer
		r.Header.Set("X-Forwarded-For", chain)
		return r
	}
	for _, tc := range []struct{ peer, chain, want string }{
		{"198.51.100.1:80", "203.0.113.7, 10.0.0.5", "198.51.100.1"},
		{"10.0.0.2:80", "203.0.113.6, 203.0.113.7, 10.0.0.5", "203.0.113.7"},
		{"192.0.2.5:80", "::ffff:203.0.113.7", "203.0.113.7"},
		{"10.0.0.2:80", "203.0.113.7, unknown, 10.0.0.5", ""},
		{"10.0.0.2:80", "10.0.0.5", ""},
		{"", "203.0.113.7", ""},
		{"[2001:db8:ffff:abcd::5]:80", "", "2001:0db8:ffff:ab00:0000:0000:0000:0000"},
	} {
		if got := s.ClientAddress(request(tc.peer, tc.chain)); got != tc.want {
			t.Fatalf("peer %q chain %q resolved to %q, want %q", tc.peer, tc.chain, got, tc.want)
		}
	}
	check := func(peer, chain string, status int) {
		t.Helper()
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, request(peer, chain))
		if w.Code != status {
			t.Fatalf("peer %q chain %q status %d, want %d", peer, chain, w.Code, status)
		}
	}
	check("198.51.100.1:80", "203.0.113.1", 200)
	check("198.51.100.1:81", "203.0.113.2", 429)
	check("198.51.100.2:80", "203.0.113.1", 200)
	check("10.0.0.1:80", "203.0.113.1", 200)
	check("10.0.0.2:80", "203.0.113.1,10.0.0.1", 429)
	check("10.0.0.1:80", "203.0.113.2", 200)
	check("[2001:db8:ffff:abcd::5]:80", "", 200)
	check("[2001:db8:ffff:ab01::6]:80", "", 429)
	for i := range 2 {
		r := httptest.NewRequest("POST", "/api/auth/sign-up/email", strings.NewReader(fmt.Sprintf(`{"name":"Parity Person","email":"proxy%d@example.test","password":"Example password 123"}`, i)))
		r.Header.Set("Origin", testOrigin)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Client", "203.0.113.7")
		r.Header.Set("X-Forwarded-For", "203.0.113.99")
		r.RemoteAddr = []string{"198.51.100.3:80", "10.0.0.1:80"}[i]
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("sign up returned %d", w.Code)
		}
	}
	var sessions int
	if err := db.QueryRow(`SELECT count(DISTINCT ip_address) FROM "session" WHERE ip_address IN ('198.51.100.3','203.0.113.7')`).Scan(&sessions); err != nil || sessions != 2 {
		t.Fatalf("session addresses: %d, %v", sessions, err)
	}
	for i := range 5 {
		ip := "203.0.113.8"
		if i == 4 {
			ip = "203.0.113.9"
		}
		if s.allowPasswordReset(httptest.NewRecorder(), request("10.0.0.1:80", ip), fmt.Sprintf("reset%d@example.test", i)) != (i != 3) {
			t.Fatalf("reset limit at request %d", i)
		}
	}
	s, mux = start("{disableIpTracking: true}")
	if s.ClientAddress(request("198.51.100.1:80", "")) != "" {
		t.Fatal("address retained with tracking disabled")
	}
	for range 2 {
		check("198.51.100.1:80", "", 200)
	}
}
