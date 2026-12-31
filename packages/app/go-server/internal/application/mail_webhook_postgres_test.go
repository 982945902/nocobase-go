package application

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestPostgresMailWebhook(t *testing.T) {
	secret := rand.Text() + rand.Text()
	config := fmt.Sprintf(`{"mail":{"pushWebhookSecret":%q,"pushWebhookUrl":"https://localhost/main/mail/webhooks","providers":{"graph":{"type":"microsoft","clientId":"fixture","clientSecret":%q},"inbox":{"type":"gmail","clientId":"fixture","clientSecret":%q}}}}`, secret, rand.Text(), rand.Text())
	cfg, _ := stagePostgresPlugins(t, config, "app-plugin-mail-example")
	app, err := Start(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := app.Close(); err != nil {
			t.Error(err)
		}
	}()

	post := func(path, body string, status int) string {
		t.Helper()
		r := httptest.NewRequest("POST", "http://localhost:13000/main/mail/webhooks/"+path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		app.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("webhook status %d, want %d", w.Code, status)
		}
		return w.Body.String()
	}
	path := "microsoft/graph/" + secret
	post("microsoft/graph", "", 401)
	post("microsoft/graph/invalid", "", 401)
	post("gmail/graph/"+secret, "", 404)
	post(path, "{", 400)
	post(path, `{"value":[{}]}`, 400)
	proof := rand.Text() + " +/?"
	if post(path+"?validationToken="+url.QueryEscape(proof), "", 200) != proof {
		t.Fatal("challenge differs")
	}
	empty := `{"value":[]}`
	padded := empty + strings.Repeat(" ", 1000000-len(empty))
	post(path, padded, 202)
	post(path, padded+" ", 413)

	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := app.db.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatal(err)
		}
	}
	fixture := func(typ, name, status, subscription string) string {
		t.Helper()
		id := uuid.NewString()
		until := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
		exec(`INSERT INTO mail_accounts(id,user_id,provider_type,provider_name,address,credential_reference,scopes,status,created_at,updated_at) VALUES(?,'test',?,?,?,'absent','[]',?,now(),now())`, id, typ, name, subscription+"@example.test", status)
		exec(`INSERT INTO mail_push_subscriptions(account_id,provider_type,provider_name,provider_subscription_id,lease_token,lease_expires_at,updated_at) VALUES(?,?,?,?,'held',?,now())`, id, typ, name, subscription, until)

		exec(`INSERT INTO mail_sync_runs(id,account_id,requested_by,mode,phase,status,active_key,policy,lease_token,lease_expires_at,created_at,updated_at) VALUES(?,?,'test','initial','preparing','running',?,'{}','held',?,now(),now())`, uuid.NewString(), id, id, until)
		return id
	}
	graph := fixture("microsoft", "graph", "active", "one")
	fixture("microsoft", "graph", "suspended", "two")
	inbox := fixture("gmail", "inbox", "active", "three")
	count := func(expected int) {
		t.Helper()
		var total, allowed int
		if err := app.db.QueryRowContext(t.Context(), "SELECT count(*), count(*) FILTER (WHERE account_id IN (?,?)) FROM mail_push_pending", graph, inbox).Scan(&total, &allowed); err != nil || total != expected || allowed != total {
			t.Fatal("wrong pending accounts", total, allowed, err)
		}
	}

	item := fmt.Sprintf(`{"subscriptionId":"one","clientState":%q}`, secret)
	batch := func(list ...string) string { return `{"value":[` + strings.Join(list, ",") + "]}" }
	disabled := strings.Replace(item, "one", "two", 1)
	post(path, batch(item, strings.Replace(disabled, secret, "wrong", 1)), 401)
	count(0)
	post(path, batch(strings.Repeat(item+",", 100)+item), 413)
	count(0)
	post(path, batch(item, disabled, item), 202)
	count(1)
	post(path, batch(strings.Repeat(item+",", 99)+item), 202)
	count(1)
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"emailAddress":"Three@example.test"}`))
	post("gmail/inbox/"+secret, `{"message":{"data":"bad"}}`, 400)
	post("gmail/inbox/"+secret, fmt.Sprintf(`{"message":{"data":%q}}`, payload), 202)
	count(2)
}
