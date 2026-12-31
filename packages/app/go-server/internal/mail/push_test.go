package mail

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/mailtransport"
)

func TestGraphPushLifecycle(t *testing.T) {
	ctx := t.Context()
	db := mailTestDB(t, "sqlite")
	if _, err := migrateMail(t, db).Latest(ctx); err != nil {
		t.Fatal(err)
	}
	s := &service{Host: &host.Host{DB: db}, sql: db}
	account := mailtransport.Account{ID: newID(), Address: "person@example.test", CredentialReference: "graph-fixture"}
	stamp := now()
	execMail(t, db, `INSERT INTO mail_accounts (id,user_id,provider_type,provider_name,address,credential_reference,status,scopes,created_at,updated_at) VALUES (?,?,'microsoft','work',?,?,'active','[]',?,?)`, account.ID, "owner", account.Address, account.CredentialReference, stamp, stamp)
	if err := s.insertCredential(ctx, db, account.CredentialReference, "account", mailtransport.Credential{AccessToken: "fixture"}, nil); err != nil {
		t.Fatal(err)
	}

	calls := make(chan string, 8)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls <- r.Method + " " + r.URL.Path
		if r.Header.Get("Authorization") != "Bearer fixture" {
			t.Error("OAuth credential missing")
		}
		switch r.Method {
		case http.MethodPost, http.MethodPatch:
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			expiration, err := time.Parse(time.RFC3339Nano, body["expirationDateTime"])
			if err != nil || time.Until(expiration) < 47*time.Hour || time.Until(expiration) > 48*time.Hour {
				t.Errorf("incorrect requested Graph expiration: %q", body["expirationDateTime"])
			}
			if r.Method == http.MethodPatch {
				if len(body) != 1 {
					t.Errorf("unexpected renewal options: %+v", body)
				}
				if r.URL.Path == "/v1.0/subscriptions/sub-1" {
					w.WriteHeader(http.StatusGone)
					return
				}
				fmt.Fprint(w, `{}`)
				return
			}
			secret := body["clientState"]
			if body["changeType"] != "created,updated,deleted" || body["resource"] != "me/messages" || body["latestSupportedTlsVersion"] != "v1_2" || body["notificationUrl"] != "https://mail.example.test/notify/"+secret {
				t.Errorf("incorrect Graph notification: %+v", body)
			}
			fmt.Fprintf(w, `{"id":%q,"expirationDateTime":%q}`, secret, body["expirationDateTime"])
		case http.MethodDelete:
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer server.Close()
	client, err := mailtransport.New(mailtransport.Config{Provider: "microsoft", OAuth: mailtransport.OAuthConfig{APIBaseURL: server.URL + "/v1.0", HTTPClient: server.Client()}}, s.credentials)
	if err != nil {
		t.Fatal(err)
	}
	maintain := func(secret, fingerprint string, wantUpdated bool) {
		t.Helper()
		updated, err := s.maintainPushSubscription(ctx, account, client, "https://mail.example.test/notify/"+secret, secret, fingerprint)
		if err != nil || updated != wantUpdated {
			t.Fatalf("maintain subscription: updated=%v, err=%v", updated, err)
		}
	}
	maintain("sub-1", "fingerprint-1", true)
	maintain("sub-1", "fingerprint-1", false)
	execMail(t, db, `UPDATE mail_push_subscriptions SET renew_after=? WHERE account_id=?`, future(-time.Hour), account.ID)
	maintain("sub-2", "fingerprint-1", true)
	execMail(t, db, `UPDATE mail_push_subscriptions SET renew_after=? WHERE account_id=?`, future(-time.Hour), account.ID)
	maintain("sub-2", "fingerprint-1", true)
	maintain("sub-3", "fingerprint-2", true)
	close(calls)
	var got []string
	for call := range calls {
		got = append(got, call)
	}
	want := []string{"POST /v1.0/subscriptions", "PATCH /v1.0/subscriptions/sub-1", "POST /v1.0/subscriptions", "DELETE /v1.0/subscriptions/sub-1", "PATCH /v1.0/subscriptions/sub-2", "DELETE /v1.0/subscriptions/sub-2", "POST /v1.0/subscriptions"}
	if !slices.Equal(got, want) {
		t.Fatalf("provider operations: %v, want %v", got, want)
	}
	row, lease, err := s.claimPushLease(ctx, account, "active")
	if err != nil || lease == "" || row["provider_subscription_id"] != "sub-3" || !pushCurrent(row, "fingerprint-2") {
		t.Fatalf("replacement missing or lease not released: %+v, %v", row, err)
	}
	execMail(t, db, `UPDATE mail_accounts SET status='removing' WHERE id=?`, account.ID)
	execMail(t, db, `INSERT INTO mail_account_removals (account_id,available_at) VALUES (?,?)`, account.ID, now())
	removed, err := s.removeAccounts(ctx)
	if err != nil || removed["accountRemovals"] != 0 {
		t.Fatalf("removal ignored subscription lease: %+v, %v", removed, err)
	}
	s.releasePushLease(ctx, account.ID, lease)
	removed, err = s.removeAccounts(ctx)
	if err != nil || removed["accountRemovals"] != 1 {
		t.Fatalf("removal did not finish after maintenance released the lease: %+v, %v", removed, err)
	}
	row, err = readOne(ctx, db, `SELECT account_id FROM mail_push_subscriptions WHERE account_id=?`, account.ID)
	if err != nil || row != nil {
		t.Fatalf("account removal left subscription state: %+v, %v", row, err)
	}
}
