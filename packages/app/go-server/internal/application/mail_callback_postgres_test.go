package application

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
)

func TestPostgresMailCallback(t *testing.T) {
	const child = "NB_MAIL_LOCAL_OAUTH_CHILD"
	if os.Getenv(child) != "1" {
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestPostgresMailCallback$", "-test.v")
		cmd.Env = append(os.Environ(), child+"=1")
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			t.Fatal(err)
		}
		return
	}
	var exchanges atomic.Int32
	var profiles atomic.Int32
	var challenge atomic.Value
	clientSecret, code, access, refresh := rand.Text(), rand.Text(), rand.Text(), rand.Text()

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/token" {
			exchanges.Add(1)
			sum := sha256.Sum256([]byte(r.PostFormValue("code_verifier")))
			if r.Method != "POST" || r.PostFormValue("code") != code || r.PostFormValue("client_secret") != clientSecret || r.PostFormValue("client_id") != "loopback" || r.PostFormValue("redirect_uri") != "http://localhost:13000/main/mail/oauth/callback" || base64.RawURLEncoding.EncodeToString(sum[:]) != challenge.Load() {
				w.WriteHeader(400)
				return
			}
			fmt.Fprintf(w, `{"access_token":%q,"refresh_token":%q,"expires_in":3600}`, access, refresh)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+access {
			w.WriteHeader(401)
			return
		}
		switch r.URL.Path {
		case "/users/me/profile":
			profiles.Add(1)
			fmt.Fprint(w, `{"emailAddress":"owner@example.test","historyId":"5"}`)

		case "/users/me/settings/sendAs":
			fmt.Fprint(w, `{"sendAs":[{"sendAsEmail":"owner@example.test","isPrimary":true,"displayName":"Owner","signature":"<b>First</b>"},{"sendAsEmail":"alias@example.test","verificationStatus":"accepted"}]}`)
		case "/users/me/labels":
			fmt.Fprint(w, `{"labels":[{"id":"INBOX","name":"Inbox"}]}`)
		case "/users/me/messages":
			fmt.Fprint(w, `{"messages":[]}`)
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	transport := srv.Client().Transport.(*http.Transport).Clone()
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != srv.Listener.Addr().String() {
			return nil, fmt.Errorf("external network denied")
		}
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	http.DefaultTransport = transport
	defer transport.CloseIdleConnections()

	config := fmt.Sprintf(`{"mail":{"providers":{"local":{"type":"gmail","clientId":"loopback","clientSecret":%q,"tokenEndpoint":"%s/token","apiBaseUrl":%q}}}}`, clientSecret, srv.URL, srv.URL)
	cfg, password := stagePostgresPlugins(t, config, "app-plugin-mail-example")
	app, err := Start(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := app.Close(); err != nil {
			t.Error(err)
		}
	}()
	request := pluginRequests(t, &app)
	login := request(nil, "POST", "auth/sign-in/username", fmt.Sprintf(`{"username":"testroot","password":%q}`, password), 200, nil)
	peer := request(nil, "POST", "auth/sign-up/email", fmt.Sprintf(`{"username":"other","name":"Other","email":"second@example.test","password":%q}`, rand.Text()), 200, nil)
	const origin = "http://localhost:13000"
	start := func() (string, *http.Cookie) {
		t.Helper()

		r := httptest.NewRequest("POST", origin+"/main/api/me/mail/authorizations", strings.NewReader(`{"type":"gmail","name":"local","syncFolderIds":[],"initialSyncReceivedAfter":"2026-01-01T00:00:00Z"}`))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", origin)
		for _, c := range login {
			r.AddCookie(c)
		}
		w := httptest.NewRecorder()
		app.ServeHTTP(w, r)
		var view mailPluginData[struct{ State, AuthorizationURL string }]
		if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &view) != nil {
			t.Fatal("grant failed", w.Code)
		}
		u, e := url.Parse(view.Data.AuthorizationURL)
		if e != nil {
			t.Fatal("invalid authorization URL")
		}
		challenge.Store(u.Query().Get("code_challenge"))
		for _, c := range w.Result().Cookies() {
			if strings.HasPrefix(c.Name, "nb_mail_oauth_") {
				return view.Data.State, c
			}
		}
		t.Fatal("missing binding")
		return "", nil
	}

	finish := func(state string, binding *http.Cookie, user pluginSession, want string) string {
		t.Helper()
		r := httptest.NewRequest("GET", origin+"/main/mail/oauth/callback?state="+url.QueryEscape(state)+"&code="+url.QueryEscape(code), nil)
		if binding != nil {
			r.AddCookie(binding)
		}
		for _, c := range user {
			r.AddCookie(c)
		}
		w := httptest.NewRecorder()
		app.ServeHTTP(w, r)
		target, e := url.Parse(w.Header().Get("Location"))
		if e != nil || w.Code != 302 || target.Query().Get("mailAuthorization") != want || target.Path != "/main/mailboxes/accounts" {
			var used, accounts, runs int
			if err := app.db.QueryRowContext(t.Context(), "SELECT count(*) FILTER (WHERE consumed_at IS NOT NULL),(SELECT count(*) FROM mail_accounts),(SELECT count(*) FROM mail_sync_runs) FROM mail_authorization_states").Scan(&used, &accounts, &runs); err != nil {
				t.Fatal(err)
			}
			t.Fatalf("OAuth callback status %d, want %s, consumed=%d exchange=%d profile=%d accounts=%d sync=%d", w.Code, want, used, exchanges.Load(), profiles.Load(), accounts, runs)
		}
		for _, secret := range []string{access, refresh, clientSecret, code, state} {
			if strings.Contains(w.Body.String(), secret) || strings.Contains(target.String(), secret) {
				t.Fatal("response exposed a private value")
			}
		}
		return target.Query().Get("mailAccountId")
	}
	state, binding := start()
	finish(state, nil, login, "failure")
	finish(state, binding, peer, "failure")
	if exchanges.Load() != 0 {
		t.Fatal("unbound exchange")
	}

	id := finish(state, binding, login, "success")
	finish(state, binding, nil, "failure")
	if id == "" || exchanges.Load() != 1 {
		t.Fatal("grant not used exactly once")
	}
	state, binding = start()
	if finish(state, binding, nil, "success") != id || exchanges.Load() != 2 {
		t.Fatal("OAuth reconnection did not preserve account")
	}
	var sealed string
	var identities, signatures, credentials, verifiers int
	if err := app.db.QueryRowContext(t.Context(), `SELECT c.value,(SELECT count(*) FROM mail_identities WHERE account_id=a.id AND can_send),(SELECT count(*) FROM mail_signatures WHERE account_id=a.id),(SELECT count(*) FROM mail_credentials WHERE purpose='account'),(SELECT count(*) FROM mail_credentials WHERE purpose='authorization') FROM mail_accounts a JOIN mail_credentials c ON c.reference=a.credential_reference WHERE a.id=? AND a.sync_folder_ids::text='[]'`, id).Scan(&sealed, &identities, &signatures, &credentials, &verifiers); err != nil || identities != 2 || signatures != 1 || credentials != 1 || verifiers != 0 || strings.Contains(sealed, access) || strings.Contains(sealed, refresh) {
		t.Fatal("invalid OAuth identities or vault state", identities, signatures, credentials, verifiers, err)
	}
}
