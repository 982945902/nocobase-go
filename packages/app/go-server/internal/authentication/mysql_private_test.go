package authentication

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/stockmysql"
	"nocobase.local/server/internal/submission"
)

func TestNativeMySQLAuthentication(t *testing.T) {
	paths := os.Getenv("NOCOBASE_MYSQL_AUTH_DSN_FILES")
	if paths == "" {
		t.Skip("set NOCOBASE_MYSQL_AUTH_DSN_FILES to test with dedicated migrated MySQL databases")
	}
	for index, path := range strings.Split(paths, ",") {
		t.Run(fmt.Sprint(index), func(t *testing.T) {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal("read private MySQL DSN")
			}
			dsn, err := mysql.ParseDSN(strings.TrimSpace(string(data)))
			if err != nil || dsn.Net != "unix" || dsn.DBName != "nb_auth" {
				t.Fatal("expected dedicated MySQL auth schema on a local socket")
			}
			cfg := config.Database{Name: "auth", Connections: map[string]map[string]any{"auth": {"dialect": "mysql", "username": dsn.User, "password": dsn.Passwd, "socketPath": dsn.Addr, "database": dsn.DBName}}}
			manager, err := database.NewManager(cfg, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer manager.Close()
			ctx := t.Context()
			db, err := manager.Open(ctx, "")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := stockmysql.Install(ctx, db); err != nil {
				t.Fatal(err)
			}
			runMySQLAuthFlow(t, db)
			t.Run("device", func(t *testing.T) {
				defer func() {
					for _, query := range []string{
						`DELETE FROM device_code WHERE user_id IN ('device-owner','device-other')`,
						`DELETE FROM session WHERE user_id IN ('device-owner','device-other')`,
						`DELETE FROM "user" WHERE id IN ('device-owner','device-other')`,
						`DELETE FROM config_entries WHERE path = 'auth.authenticators.device.enabled'`,
					} {
						if _, err := db.Exec(query); err != nil {
							t.Error(err)
						}
					}
				}()
				testDeviceGrantLifecycle(t, db)
			})
		})
	}
}

func runMySQLAuthFlow(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := t.Context()
	suffix := uuid.NewString()
	email := "native-auth-" + suffix + "@example.org"
	changedEmail := "native-changed-" + suffix + "@example.org"
	mail := make(chan AccountEmail, 1)
	var signedOut []Identity
	service, err := New(db, Options{Secret: fixtureSecret, PublicOrigin: testOrigin,
		SendPasswordReset: func(_ context.Context, delivery AccountEmail) error { mail <- delivery; return nil },
		OnSignOut:         func(_ context.Context, identity Identity) { signedOut = append(signedOut, identity) },
	})
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.NewString()
	defer func() {
		for _, query := range []string{`DELETE FROM device_code WHERE user_id = ?`, `DELETE FROM verification WHERE value = ?`, `DELETE FROM apikey WHERE reference_id = ?`, `DELETE FROM session WHERE user_id = ?`, `DELETE FROM account WHERE user_id = ?`, `DELETE FROM authorization_permission_set_assignments WHERE subject_id = ?`, `DELETE FROM "user" WHERE id = ?`} {
			if _, err := db.Exec(query, id); err != nil {
				t.Error(err)
			}
		}
	}()
	memberID := uuid.NewString()
	defer func() {
		if _, err := db.Exec(`DELETE FROM authorization_permission_sets WHERE id = ?`, memberID); err != nil {
			t.Error(err)
		}
	}()
	if _, err := db.Exec(`INSERT INTO authorization_permission_sets (id, "key", grants, created_at, updated_at) VALUES (?, 'member', '[]', NOW(3), NOW(3)) ON DUPLICATE KEY UPDATE id = id`, memberID); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	service.Register(mux)
	signUp := fmt.Sprintf(`{"name":"Native Auth","email":%q,"password":"old password 123"}`, email)
	response := fetch(mux, "POST", "/api/auth/sign-up/email", signUp, "")
	checkResponse(t, response, 200, `"user"`)
	var identity struct {
		User  struct{ ID string }
		Token string
	}
	if err := json.Unmarshal(response.Body.Bytes(), &identity); err != nil {
		t.Fatal(err)
	}
	if identity.User.ID == "" || identity.Token == "" {
		t.Fatal("sign-up omitted identity or session")
	}
	id = identity.User.ID
	response = fetch(mux, "POST", "/api/auth/sign-up/email", signUp, "")
	checkResponse(t, response, 422, `USER_ALREADY_EXISTS_USE_ANOTHER_EMAIL`)
	perms, err := authorization.New(db).Resolve(ctx, authorization.Principal{Type: "user", ID: id})
	if err != nil {
		t.Fatal(err)
	}
	if got := perms.PermissionSets(); len(got) != 1 || got[0] != "member" {
		t.Fatalf("permission sets = %v", got)
	}
	if _, err := authorization.New(db).RecordCollections(ctx); err != nil {
		t.Fatal(err)
	}
	testMySQLRecordAuthorization(t, db, id)
	if lookedUp, err := service.findIdentity(ctx, identity.Token+" ", time.Now()); err != nil || lookedUp != nil {
		t.Fatalf("padded token was not rejected: %v", err)
	}
	found, err := service.findSession(ctx, identity.Token)
	if err != nil || found == nil {
		t.Fatalf("session read: %v", err)
	}
	for range 2 {
		updated, err := service.updateUserFields(ctx, `name = ?, updated_at = ?`, id, found.Session.ID, []any{found.User.Name, found.User.UpdatedAt.Time})
		if err != nil || !updated {
			t.Fatalf("profile retry: %v %v", updated, err)
		}
	}
	testMySQLLegacyKey(t, db, service, id)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = service.updateEmailVerified(ctx, tx, found.User)
	if err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	found.User.EmailVerified = true
	if changed, err := service.saveEmailChange(ctx, found.User, changedEmail, found, true); err != nil || !changed {
		t.Fatalf("email change: %v %v", changed, err)
	}
	var accountID string
	if err := db.QueryRow(`SELECT id FROM account WHERE user_id = ?`, id).Scan(&accountID); err != nil {
		t.Fatal(err)
	}
	if removed, last, err := service.deleteLinkedAccount(ctx, id, accountID, nil); err != nil || removed || !last {
		t.Fatalf("last account: %v %v %v", removed, last, err)
	}
	response = fetch(mux, "POST", "/api/auth/request-password-reset", fmt.Sprintf(`{"email":%q,"redirectTo":"/reset"}`, changedEmail), "")
	checkResponse(t, response, 200, `"status":true`)
	var delivery AccountEmail
	select {
	case delivery = <-mail:
	case <-time.After(2 * time.Second):
		t.Fatal("password reset email was not sent")
	}
	response = fetch(mux, "POST", "/api/auth/reset-password?token="+delivery.Token, `{"newPassword":"new password 123"}`, "")
	checkResponse(t, response, 200, `"status":true`)
	response = fetch(mux, "POST", "/api/auth/reset-password?token="+delivery.Token, `{"newPassword":"new password 123"}`, "")
	if response.Code == 200 {
		t.Fatal("password reset token could be reused")
	}
	response = fetch(mux, "POST", "/api/auth/sign-in/email", fmt.Sprintf(`{"email":%q,"password":"new password 123"}`, changedEmail), "")
	checkResponse(t, response, 200, `"user"`)
	var signedIn struct{ Token string }
	if err := json.Unmarshal(response.Body.Bytes(), &signedIn); err != nil {
		t.Fatal(err)
	}
	if err := service.deleteOwnSessions(httptest.NewRequest("POST", "/", nil), `user_id = ?`, []any{id}, id); err != nil {
		t.Fatal(err)
	}
	if len(signedOut) == 0 {
		t.Fatal("session revocation did not disconnect")
	}
	if found, err := service.findSession(ctx, signedIn.Token); err != nil || found != nil {
		t.Fatalf("session was not revoked: %v", err)
	}

	testMySQLMutationReceipt(t, db, id)
}

func testMySQLMutationReceipt(t *testing.T, db *sql.DB, userID string) {
	t.Helper()
	ctx := t.Context()
	const operation = "test:receipt"
	key := fmt.Sprintf("%d.%s", time.Now().UnixMilli(), uuid.NewString())
	identity, err := json.Marshal([]string{userID, operation, key})
	if err != nil {
		t.Fatal(err)
	}
	id := fmt.Sprintf("%x", sha256.Sum256(identity))
	defer func() {
		if _, err := db.Exec(`DELETE FROM mutation_receipts WHERE id = ?`, id); err != nil {
			t.Error(err)
		}
	}()
	failed := errors.New("business operation failed")
	if _, _, err := submission.Execute(ctx, db, key, userID, operation, "input", nil, func(*sql.Tx) (int, error) {
		return 0, failed
	}); !errors.Is(err, failed) {
		t.Fatalf("receipt rollback: %v", err)
	}
	var writes atomic.Int32
	var group sync.WaitGroup
	for range 6 {
		group.Go(func() {
			value, _, err := submission.Execute(ctx, db, key, userID, operation, "input", nil, func(*sql.Tx) (int, error) {
				return int(writes.Add(1)), nil
			})
			if err != nil || value != 1 {
				t.Errorf("receipt result = %d, %v", value, err)
			}
		})
	}
	group.Wait()
	if writes.Load() != 1 {
		t.Errorf("receipt executed %d times", writes.Load())
	}
	execFixture(t, db, `UPDATE mutation_receipts SET expires_at = ? WHERE id = ?`, time.Now().Add(-time.Hour), id)
	if count, err := submission.Prune(ctx, db, 1); err != nil || count != 1 {
		t.Fatalf("receipt pruning: %d %v", count, err)
	}
	var exists bool
	if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM mutation_receipts WHERE id = ?)`, id).Scan(&exists); err != nil || exists {
		t.Fatalf("expired receipt remained: %v", err)
	}
}

func testMySQLRecordAuthorization(t *testing.T, db *sql.DB, userID string) {
	t.Helper()
	ctx := t.Context()
	id := uuid.NewString()
	defer func() {
		for _, query := range []string{
			`DELETE FROM authorization_default_access_rules WHERE id = ?`,
			`DELETE FROM authorization_permission_set_assignments WHERE id = ?`,
			`DELETE FROM authorization_permission_sets WHERE id = ?`,
		} {
			if _, err := db.Exec(query, id); err != nil {
				t.Error(err)
			}
		}
	}()
	grants := fmt.Sprintf(`[{"resource":{"type":"resource","id":%q},"actions":[{"action":"view"}]}]`, id)
	execFixture(t, db, `INSERT INTO authorization_permission_sets (id, "key", grants, created_at, updated_at) VALUES (?, ?, ?, NOW(3), NOW(3))`, id, id, grants)
	execFixture(t, db, `INSERT INTO authorization_permission_set_assignments (id, subject_type, subject_id, permission_set_key, created_at, updated_at) VALUES (?, 'user', ?, ?, NOW(3), NOW(3))`, id, userID, id)
	actions := fmt.Sprintf(`[{"action":"view","scopeKey":"user","selection":{"type":"records","ids":[%q]}}]`, userID)
	execFixture(t, db, `INSERT INTO authorization_default_access_rules (id, "key", resource_type, resource_id, actions, created_at, updated_at) VALUES (?, ?, 'resource', ?, ?, NOW(3), NOW(3))`, id, id, id, actions)
	service := authorization.New(db)
	check := authorization.ActionAccess(id, "view")
	if err := service.Register(check, authorization.ActionOptions{Collection: "user", Operation: "read"}); err != nil {
		t.Fatal(err)
	}
	permissions, err := service.Resolve(ctx, authorization.Principal{Type: "user", ID: userID})
	if err != nil {
		t.Fatal(err)
	}
	decision := permissions.ExplainAuthorization(ctx, check)
	if decision.Conditions == nil || len(decision.Conditions.IDs) != 1 || decision.Conditions.IDs[0] != userID {
		t.Fatalf("record rule decision: %+v", decision)
	}
}

func testMySQLLegacyKey(t *testing.T, db *sql.DB, service *Service, userID string) {
	t.Helper()
	ctx := t.Context()
	id := uuid.NewString()
	secret := "native-" + id + id
	now := service.dateValue(time.Now())
	key, err := service.writeLegacyKey(ctx, `INSERT INTO apikey (id, "key", reference_id, created_at, updated_at) VALUES (?, ?, ?, ?, ?)`, id, userID, id, legacyKeyHash(secret), userID, now, now)
	if err != nil || !key.Enabled {
		t.Fatalf("insert legacy key: %v", err)
	}
	var fault legacyKeyError
	if err := service.legacyKeyHeaderError(ctx, secret); !errors.As(err, &fault) || fault.code != "API_KEY_SESSION_FORBIDDEN" {
		t.Fatalf("enabled legacy key policy: %v", err)
	}
	key, err = service.writeLegacyKey(ctx, `UPDATE apikey SET enabled = FALSE WHERE `+legacyKeyOwner, id, userID, id, userID)
	if err != nil || key.Enabled {
		t.Fatalf("disable legacy key: %v", err)
	}
	if err := service.legacyKeyHeaderError(ctx, secret); !errors.As(err, &fault) || fault.code != "KEY_DISABLED" {
		t.Fatalf("disabled legacy key policy: %v", err)
	}
}
