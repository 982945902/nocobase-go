package verification

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authentication"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/migration"
	"nocobase.local/server/internal/notification"
	"nocobase.local/server/internal/stockdb"
	"nocobase.local/server/internal/testmysql"
)

func TestOracleVerification(t *testing.T) {
	root := os.Getenv("NOCOBASE_TEST_ORACLE_EXTRAS_ROOT")
	if root == "" {
		t.Skip("requires an isolated stock Oracle fixture")
	}
	cfg, err := config.Load(config.Options{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	db := openDB(t, cfg.Database)
	runner, err := migration.New(db, migration.Options{Migrations: Migrations(), OnChecksumMismatch: migration.Error})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		if _, err := db.ExecContext(ctx, `DELETE FROM "user" WHERE "id" IN ('verify-owner', 'verify-other')`); err != nil {
			t.Error(err)
		}
		if _, err := runner.Rollback(ctx, false); err != nil {
			t.Error(err)
		}
	})
	verifyPlugin(t, db)
}

func TestSQLiteVerification(t *testing.T) {
	db := openDB(t, config.Database{Dialect: "sqlite", Filename: "verification.sqlite"})
	if _, err := stockdb.Install(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	verifyPlugin(t, db)
}

func TestMySQLVerification(t *testing.T) {
	db := testmysql.Open(t)
	t.Cleanup(func() {
		ctx := context.Background()
		if _, err := db.ExecContext(ctx, `DELETE FROM "user" WHERE id IN ('verify-owner', 'verify-other')`); err != nil {
			t.Error(err)
		}
	})
	runner, err := migration.New(db, migration.Options{Migrations: Migrations(), OnChecksumMismatch: migration.Error})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		result, err := runner.Rollback(ctx, false)
		if err != nil || len(result.RolledBack) != 1 {
			t.Errorf("roll back written verification data: %+v, %v", result, err)
		}
	})
	verifyPlugin(t, db)
}

func TestPostgresVerification(t *testing.T) {
	socket := os.Getenv("NOCOBASE_TEST_VERIFICATION_PG_HOST")
	if socket == "" {
		t.Skip("set NOCOBASE_TEST_VERIFICATION_PG_HOST for the private parity cluster")
	}
	cfg := config.Database{Dialect: "postgres", Host: socket, Database: "postgres", Username: os.Getenv("NOCOBASE_TEST_VERIFICATION_PG_USER")}
	admin := openDB(t, cfg)
	cfg.Database = "nb_verify_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	exec(t, admin, `CREATE DATABASE `+cfg.Database+` TEMPLATE nocobase_reference`)
	t.Cleanup(func() {
		if _, err := admin.ExecContext(context.Background(), `DROP DATABASE `+cfg.Database); err != nil {
			t.Error(err)
		}
	})
	verifyPlugin(t, openDB(t, cfg))
}

func openDB(t *testing.T, cfg config.Database) *sql.DB {
	t.Helper()
	manager, err := database.NewManager(cfg, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := manager.Close(); err != nil {
			t.Error(err)
		}
	})
	db, err := manager.Open(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func exec(t *testing.T, db *sql.DB, statement string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), statement, args...); err != nil {
		t.Fatal(err)
	}
}

type inbox struct {
	sync.Mutex
	messages map[string]string
	sends    int
}

func (i *inbox) deliver(_ context.Context, d notification.Delivery) error {
	phone, ok := d.Recipient.(string)
	params, good := d.Message["params"].(map[string]any)
	if !ok || !good || !codePattern.MatchString(params["code"].(string)) || d.Message["template"] != "otp" {
		return errors.New("unexpected SMS message")
	}
	if phone == "+12025550199" {
		return errors.New("provider refused: " + params["code"].(string))
	}
	i.Lock()
	defer i.Unlock()
	i.messages[phone] = params["code"].(string)
	i.sends++
	return nil
}

func (i *inbox) code(phone string) string {
	i.Lock()
	defer i.Unlock()
	return i.messages[phone]
}

func verifyPlugin(t *testing.T, db *sql.DB) {
	ctx := t.Context()
	runner, err := migration.New(db, migration.Options{Migrations: Migrations(), OnChecksumMismatch: migration.Error})
	if err != nil {
		t.Fatal(err)
	}
	if result, err := runner.Latest(ctx); err != nil || len(result.Executed) != 1 {
		t.Fatalf("verification migration: %+v, %v", result, err)
	}
	if result, err := runner.Rollback(ctx, false); err != nil || len(result.RolledBack) != 1 {
		t.Fatalf("verification rollback: %+v, %v", result, err)
	}
	if _, err := runner.Latest(ctx); err != nil {
		t.Fatal(err)
	}
	for _, user := range []string{"verify-owner", "verify-other"} {
		exec(t, db, `INSERT INTO "user" ("id","name","email","created_at","updated_at") VALUES (?,?,?,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, user, user, user+"@example.test")
	}
	const owner, other = "verify-owner", "verify-other"
	const oldPhone, newPhone = "+12025550101", "+12025550102"
	now := time.Date(2026, 11, 25, 17, 0, 0, 0, time.UTC)
	messages := &inbox{messages: map[string]string{}}
	registry := notification.NewRegistry()
	if err := registry.Register("sms", notification.TransportFunc(messages.deliver)); err != nil {
		t.Fatal(err)
	}
	notices := notification.New(db, registry, nil, notification.Options{Channels: map[string]notification.Channel{
		"sms":      {Type: "sms", Enabled: true},
		"disabled": {Type: "sms", Enabled: false},
	}})
	send := func(ctx context.Context, channel string, message map[string]any) (bool, error) {
		return notices.SendTransientForType(ctx, channel, "sms", message)
	}
	key := config.SecretKey{Version: 1, Key: strings.Repeat("a", 64)}
	cfg := Config{Defaults: CodePolicy{TTLSeconds: 45, ResendSeconds: 10, HourlyLimit: 3, MaxAttempts: 2}, IPHourlyLimit: 4, UserHourlyLimit: 12, StepUpTTLSeconds: 30, BindPhone: &Destination{"sms", "otp"}, StepUp: &Destination{"sms", "otp"}}
	opts := Options{Config: cfg, SecretKeys: []config.SecretKey{key}, Clock: func() time.Time { return now }, SMS: NotificationSMS(send)}
	service, err := New(db, opts)
	if err != nil {
		t.Fatal(err)
	}
	public := Scene{Method: "sms", Channel: "sms", Template: "otp", Audience: AudiencePublic, ShouldDeliver: func(_ context.Context, target string) (bool, error) { return target != "+12025550198", nil }}
	if err := service.RegisterScene("recover", public); err != nil {
		t.Fatal(err)
	}
	// A persisted challenge produced using the Node implementation's scope and code digests.
	exec(t, db, `INSERT INTO "verification_codes" ("id","challenge_id","sent_at","code_hash","key_version","attempts","expires_at") VALUES (?,?,?,?,1,0,?)`,
		"fe9d3d3cf47e5ef6858e98b10940e19ebc13363b66c4c8203fe2b5f816538c5f", "11111111-1111-4111-8111-111111111111", service.dateValue(now),
		"dd52639cfd6c0faa6d0edaa258bc5101b5d10fa2db1bd37a6522c6d4eea9201e", service.dateValue(now.Add(time.Minute)))
	if err := service.Verify(ctx, VerifyInput{Scene: "recover", Target: "+12025550100", Code: "123456"}); err != nil {
		t.Fatalf("cannot consume Node challenge: %v", err)
	}
	if err := service.RegisterScene("disabled", Scene{Method: "sms", Channel: "disabled", Template: "otp", Audience: AudienceSignedIn}); err != nil {
		t.Fatal(err)
	}
	if err := service.RegisterStepUpPurpose("example.action", 20); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	address, err := authentication.NewClientAddress(map[string]any{"ipAddress": map[string]any{"trustedProxies": []any{"192.0.2.0/24"}}})
	if err != nil {
		t.Fatal(err)
	}
	access := Access{Principal: func(r *http.Request) (authorization.Principal, error) {
		if user := r.Header.Get("X-Test-Person"); user != "" {
			return authorization.Principal{Type: authorization.UserPrincipal, ID: user}, nil
		}
		return authorization.Principal{}, apierror.New(apierror.Options{Status: apierror.Unauthenticated, Reason: "AUTHENTICATION_REQUIRED", Domain: "authentication", Message: "Authentication required."})
	}, Credential: func(r *http.Request) (*authorization.Permissions, error) {
		if r.Header.Get("X-Api-Key") == "fixture-key" {
			return new(authorization.Permissions), nil
		}
		return nil, nil
	}, ClientAddress: address}
	if err := service.Mount(mux, access); err != nil {
		t.Fatal(err)
	}
	request := func(method, path, user, body, credential, token, forwarded string, status int, reason string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "/api/verification"+path, strings.NewReader(body))
		r.RemoteAddr = "192.0.2.10:40100"
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Forwarded-For", forwarded)
		r.Header.Set("X-Test-Person", user)
		r.Header.Set("X-API-Key", credential)
		r.Header.Set("X-Verification-Token", token)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if got := w.Header().Get("Cache-Control"); got != "no-store" {
			t.Fatalf("cache header %q", got)
		}
		if w.Code != status {
			t.Fatalf("%s %s: %d, expected %d: %s", method, path, w.Code, status, w.Body.String())
		}
		if reason != "" {
			var body apierror.Body
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body.Error.Reason != reason {
				t.Fatalf("want reason %s, got %+v (%v)", reason, body, err)
			}
		}
		return w
	}
	const sendPath, phonePath, stepUpPath = "/codes/send", "/me/phone", "/stepUpTokens"
	sendBody := func(scene, phone string) string { return `{"scene":"` + scene + `","phone":"` + phone + `"}` }
	bindBody := func(phone, code string) string { return `{"phone":"` + phone + `","code":"` + code + `"}` }
	stepBody := func(purpose, code string) string { return `{"purpose":"` + purpose + `","code":"` + code + `"}` }
	request("GET", phonePath, "", "", "", "", "", 401, "AUTHENTICATION_REQUIRED")
	request("PUT", phonePath, owner, "{}", "fixture-key", "", "", 403, "API_KEY_SESSION_FORBIDDEN")
	request("POST", stepUpPath, owner, "{}", "fixture-key", "", "", 403, "API_KEY_SESSION_FORBIDDEN")
	request("POST", sendPath, owner, "{}", "fixture-key", "", "", 403, "API_KEY_SESSION_FORBIDDEN")
	request("POST", sendPath, "", `{"Scene":"recover"}`, "", "", "198.51.100.1", 400, "INVALID_INPUT")
	request("POST", sendPath, "", sendBody("bindPhone", oldPhone), "", "", "198.51.100.1", 401, "AUTHENTICATION_REQUIRED")
	unbound := request("GET", phonePath, owner, "", "", "", "", 200, "")
	if !strings.Contains(unbound.Body.String(), `"phone":null`) {
		t.Fatal("missing null phone")
	}
	request("POST", sendPath, owner, sendBody("bindPhone", oldPhone), "", "", "", 200, "")
	code := messages.code(oldPhone)
	if code == "" {
		t.Fatal("SMS was not delivered")
	}
	var stored string
	if err := db.QueryRowContext(ctx, `SELECT "code_hash" FROM "verification_codes" WHERE "code_hash" IS NOT NULL`).Scan(&stored); err != nil || len(stored) != 64 || stored == code {
		t.Fatalf("code not protected: %v", err)
	}
	request("PUT", phonePath, other, bindBody(oldPhone, code), "", "", "", 400, "VERIFICATION_CODE_INVALID")
	bound := request("PUT", phonePath, owner, bindBody(oldPhone, code), "", "", "", 200, "")
	if !strings.Contains(bound.Body.String(), "••••0101") || strings.Contains(bound.Body.String(), oldPhone) {
		t.Fatal("response exposed the wrong phone data")
	}
	if phones, err := service.Find(ctx, []string{owner, other}); err != nil || len(phones) != 1 || phones[owner] != oldPhone {
		t.Fatalf("wrong phone directory: %v", err)
	}
	if id, err := service.FindUserIDByPhone(ctx, oldPhone); err != nil || id != owner {
		t.Fatalf("wrong owner: %v", err)
	}
	const bind = `INSERT INTO "user_phones" ("user_id","phone","binding_id","verified_at") VALUES (?,?,?,?)`
	if inserted, err := service.insertIfMissing(ctx, bind, "", other, oldPhone, uuid.NewString(), service.dateValue(now)); err != nil || inserted {
		t.Fatalf("duplicate phone insert: inserted=%v, %v", inserted, err)
	}
	if inserted, err := service.insertIfMissing(ctx, bind, "", "missing-user", "+12025550105", uuid.NewString(), service.dateValue(now)); err == nil || inserted {
		t.Fatalf("phone insert suppressed missing user error: inserted=%v, %v", inserted, err)
	}
	crossScene := request("POST", sendPath, "", sendBody("recover", oldPhone), "", "", "198.51.100.1", 429, "VERIFICATION_SEND_TOO_FREQUENT")
	if crossScene.Header().Get("Retry-After") != "10" {
		t.Fatalf("retry after: %v", crossScene.Header())
	}
	now = now.Add(11 * time.Second)
	request("POST", sendPath, owner, `{"scene":"stepUp","purpose":"verification.changePhone"}`, "", "", "", 200, "")
	issued := request("POST", stepUpPath, owner, stepBody(ChangePhonePurpose, messages.code(oldPhone)), "", "", "", 200, "")
	var response struct{ Data StepUpCredential }
	if err := json.Unmarshal(issued.Body.Bytes(), &response); err != nil || !tokenPattern.MatchString(response.Data.Token) {
		t.Fatalf("invalid step-up response: %v", err)
	}
	proof := response.Data.Token
	if err := db.QueryRowContext(ctx, `SELECT "token_hash" FROM "verification_step_up_tokens"`).Scan(&stored); err != nil || len(stored) != 64 || stored == proof {
		t.Fatalf("proof not protected: %v", err)
	}
	assertReason(t, service.ConsumeStepUp(ctx, owner, "example.action", proof), "VERIFICATION_STEP_UP_REQUIRED")
	request("POST", sendPath, owner, sendBody("bindPhone", newPhone), "", "", "", 200, "")
	newCode := messages.code(newPhone)
	request("PUT", phonePath, owner, bindBody(newPhone, newCode), "", "", "", 403, "VERIFICATION_STEP_UP_REQUIRED")
	wrong := "000000"
	if newCode == wrong {
		wrong = "111111"
	}
	request("PUT", phonePath, owner, bindBody(newPhone, wrong), "", proof, "", 400, "VERIFICATION_CODE_INVALID")
	request("PUT", phonePath, owner, bindBody(newPhone, newCode), "", proof, "", 200, "")
	assertReason(t, service.ConsumeStepUp(ctx, owner, ChangePhonePurpose, proof), "VERIFICATION_STEP_UP_REQUIRED")
	if id, err := service.FindUserIDByPhone(ctx, oldPhone); err != nil || id != "" {
		t.Fatalf("old phone still bound: %v", err)
	}

	for _, phone := range []string{"+12025550198", "+12025550199"} {
		accepted := request("POST", sendPath, "", sendBody("recover", phone), "", "", "198.51.100.2", 200, "")
		if messages.code(phone) != "" || !strings.Contains(accepted.Body.String(), "expiresAt") {
			t.Fatal("public refusal changed the response")
		}
		assertReason(t, service.Verify(ctx, VerifyInput{Scene: "recover", Target: phone, Code: "000000"}), "VERIFICATION_CODE_INVALID")
	}
	now = now.Add(11 * time.Second)
	request("POST", sendPath, owner, sendBody("bindPhone", "+12025550199"), "", "", "", 503, "VERIFICATION_DELIVERY_FAILED")
	request("POST", sendPath, owner, sendBody("disabled", "+12025550197"), "", "", "", 503, "VERIFICATION_DELIVERY_FAILED")
	if messages.code("+12025550197") != "" {
		t.Fatal("disabled channel delivered an OTP")
	}
	// Proxy-spoofed prefixes cannot change the quota bucket for the same first untrusted hop.
	for i, suffix := range []string{"20", "21", "22"} {
		left := "203.0.113.5, 198.51.100.1, 192.0.2.11"
		status, reason := 200, ""
		if i == 2 {
			status, reason = 429, "VERIFICATION_IP_SEND_LIMIT"
		}
		request("POST", sendPath, "", sendBody("recover", "+120255501"+suffix), "", "", left, status, reason)
	}
	var dispatches int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM "notification_dispatches"`).Scan(&dispatches); err != nil || dispatches != 0 {
		t.Fatalf("transient sends wrote dispatch records: %d, %v", dispatches, err)
	}

	// Use fresh target and sender buckets and verify only one request can deliver or consume a code.
	const racePhone = "+12025550129"
	sendsBefore := messages.sends
	if count := successes(t, 8, func() error {
		_, err := service.Send(ctx, SendInput{Scene: "recover", Target: racePhone, ClientAddress: "198.51.100.29"})
		return err
	}, "VERIFICATION_SEND_TOO_FREQUENT", "VERIFICATION_IP_SEND_LIMIT"); count != 1 || messages.sends != sendsBefore+1 {
		t.Fatalf("concurrent sends succeeded %d times", count)
	}
	raceCode := messages.code(racePhone)
	rotatedKey := config.SecretKey{Version: 2, Key: strings.Repeat("b", 64)}
	opts.SecretKeys = []config.SecretKey{rotatedKey, key}
	restarted, err := New(db, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.RegisterScene("recover", public); err != nil {
		t.Fatal(err)
	}
	if count := successes(t, 8, func() error {
		return restarted.Verify(ctx, VerifyInput{Scene: "recover", Target: racePhone, Code: raceCode})
	}, "VERIFICATION_CODE_INVALID"); count != 1 {
		t.Fatalf("concurrent verifications succeeded %d times", count)
	}

	const expiryPhone = "+12025550130"
	if _, err := service.Send(ctx, SendInput{Scene: "recover", Target: expiryPhone, ClientAddress: "198.51.100.30"}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(45 * time.Second)
	assertReason(t, service.Verify(ctx, VerifyInput{Scene: "recover", Target: expiryPhone, Code: messages.code(expiryPhone)}), "VERIFICATION_CODE_INVALID")
	if _, err := service.Send(ctx, SendInput{Scene: "recover", Target: expiryPhone, ClientAddress: "198.51.100.30"}); err != nil {
		t.Fatal(err)
	}
	expected := messages.code(expiryPhone)
	if wrong == expected {
		wrong = "222222"
	}
	for range 2 {
		assertReason(t, service.Verify(ctx, VerifyInput{Scene: "recover", Target: expiryPhone, Code: wrong}), "VERIFICATION_CODE_INVALID")
	}
	assertReason(t, service.Verify(ctx, VerifyInput{Scene: "recover", Target: expiryPhone, Code: expected}), "VERIFICATION_CODE_INVALID")
	for _, kind := range []string{"expired", "concurrent"} {
		if _, err := service.Send(ctx, SendInput{Scene: "stepUp", UserID: owner, Purpose: "example.action"}); err != nil {
			t.Fatal(err)
		}
		step, err := service.IssueStepUp(ctx, owner, "example.action", messages.code(newPhone))
		if err != nil {
			t.Fatal(err)
		}
		if kind == "expired" {
			now = now.Add(20 * time.Second)
			assertReason(t, service.ConsumeStepUp(ctx, owner, "example.action", step.Token), "VERIFICATION_STEP_UP_REQUIRED")
		} else if count := successes(t, 8, func() error { return service.ConsumeStepUp(ctx, owner, "example.action", step.Token) }, "VERIFICATION_STEP_UP_REQUIRED"); count != 1 {
			t.Fatalf("concurrent step-up consumptions succeeded %d times", count)
		}
	}
	limited := request("POST", sendPath, owner, sendBody("bindPhone", newPhone), "", "", "", 429, "VERIFICATION_NUMBER_SEND_LIMIT")
	if limited.Header().Get("Retry-After") != "3524" {
		t.Fatalf("expected the shared hourly number window, got %s", limited.Header().Get("Retry-After"))
	}
	exec(t, db, `DELETE FROM "user" WHERE "id"=?`, owner)
	if id, err := service.FindUserIDByPhone(ctx, newPhone); err != nil || id != "" {
		t.Fatalf("phone did not cascade: %v", err)
	}
}

func assertReason(t *testing.T, err error, reason string) {
	t.Helper()
	if err == nil || apierror.ToError(err).Payload("").Reason != reason {
		t.Fatalf("want %s, got %v", reason, err)
	}
}

func successes(t *testing.T, workers int, run func() error, reasons ...string) int {
	t.Helper()
	results := make(chan error, workers)
	for range workers {
		go func() { results <- run() }()
	}
	var count int
	for range workers {
		if err := <-results; err == nil {
			count++
		} else {
			reason := apierror.ToError(err).Payload("").Reason
			allowed := false
			for _, candidate := range reasons {
				if reason == candidate {
					allowed = true
				}
			}
			if !allowed {
				t.Errorf("unexpected concurrent refusal: %v", err)
			}
		}
	}
	return count
}
