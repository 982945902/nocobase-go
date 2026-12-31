package apikeys

import (
	"database/sql"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
)

func TestIdleMetadataProjection(t *testing.T) {
	metadata := `{"idleDisableDays":14,"idleRemindedAt":"1767225600000","expiryRemindedFor":"2026-02-01T00:00:00Z","private":{"value":"hidden"}}`
	wrapped, err := json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{metadata, string(wrapped)} {
		projection := projectIdleMetadata(sql.NullString{String: value, Valid: true})
		got, err := json.Marshal(projection)
		if err != nil {
			t.Fatal(err)
		}
		want := `{"idleDisableDays":14,"idleRemindedAt":"1767225600000","expiryRemindedFor":"2026-02-01T00:00:00Z"}`
		if string(got) != want {
			t.Fatalf("metadata projection = %s", got)
		}
	}
	for _, value := range []string{`invalid`, `[]`, `{"idleDisableDays":"14","idleRemindedAt":{"private":1},"expiryRemindedFor":"hidden"}`} {
		projection := projectIdleMetadata(sql.NullString{String: value, Valid: true})
		if projection.Days != nil || projection.Reminder != nil || projection.Expiry != nil {
			t.Fatalf("unexpected projected value: %+v", projection)
		}
	}
}

func TestPostgresIdleBinding(t *testing.T) {
	host := os.Getenv("NB_DATABASE_TEST_PG_HOST")
	if host != "localhost" && host != "127.0.0.1" && host != "::1" && !strings.HasPrefix(host, "/") {
		t.Skip("requires NB_DATABASE_TEST_PG_HOST pointing to a local PostgreSQL cluster")
	}
	ctx := t.Context()
	manager, err := database.NewManager(config.Database{
		Dialect: "postgres", Database: "postgres", Host: host, Port: 5432, Username: os.Getenv("NB_DATABASE_TEST_PG_USERNAME"),
	}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	db, err := manager.Open(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	read := func(query string, dest ...any) {
		t.Helper()
		if err := db.QueryRowContext(ctx, query).Scan(dest...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TEMP TABLE "apikey" ("id" text PRIMARY KEY, "config_id" text NOT NULL, "key" text NOT NULL,
		"name" text, "reference_id" text NOT NULL, "enabled" boolean NOT NULL, "created_at" timestamp(3) NOT NULL,
		"expires_at" timestamp(3), "last_request" timestamp(3), "updated_at" timestamp(3), "metadata" text)`)
	exec(`CREATE TEMP TABLE "api_key_system_keys" ("identity_id" text PRIMARY KEY, "key_id" text NOT NULL,
		"owner_id" text, "reminded_at" timestamp(3), "managed_by" json)`)
	exec(`CREATE TEMP TABLE "api_key_events" ("id" text PRIMARY KEY, "identity_id" text NOT NULL,
		"action" text NOT NULL, "actor_id" text, "details" json, "created_at" timestamp(3) NOT NULL)`)
	exec(`CREATE TEMP TABLE "api_key_manager_notices" ("id" text PRIMARY KEY, "identity_id" text NOT NULL,
		"managed_by" json CHECK ("managed_by"->>'id' <> 'reject'), "actor_id" text, "how" text NOT NULL,
		"attempts" integer NOT NULL, "created_at" timestamp(3) NOT NULL)`)

	issued := time.Date(2026, 1, 1, 12, 0, 0, 123e6, time.UTC)
	used := issued.Add(24 * time.Hour)
	now := issued.Add(30 * 24 * time.Hour)
	exec(`INSERT INTO "apikey" ("id","config_id","key","reference_id","enabled","created_at","metadata") VALUES
		('personal','default','private-digest','owner',true,?,?),
		('system','default','private-digest','identity',true,?,?),
		('excluded','other','private-digest','owner',true,?,NULL)`, issued,
		`{"idleDisableDays":14,"private":{"counter":9007199254740993}}`, issued,
		`{"idleDisableDays":14,"private":{"credential":"hidden"}}`, issued)
	exec(`INSERT INTO "api_key_system_keys" ("identity_id","key_id","owner_id","managed_by") VALUES
		('identity','system','owner','{"kind":"fixture","id":"reject","title":"Fixture","private":"hidden"}')`)

	s := New(db, nil)
	call := func(method string, payload any, wantErr error) string {
		t.Helper()
		encoded, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		result, err := s.IdleCall(ctx, "apiKeys.idle."+method, encoded)
		if err != wantErr {
			t.Fatalf("%s returned %s, %v (want error %v)", method, result, err, wantErr)
		}
		return string(result)
	}
	assertResult := func(want, got string) {
		t.Helper()
		if got != want {
			t.Fatalf("result = %s, want %s", got, want)
		}
	}
	selectKeys := call("selectKeys", struct{}{}, nil)
	for _, secret := range []string{"private", "excluded", "digest", "credential", "hidden", `"key"`} {
		if strings.Contains(selectKeys, secret) {
			t.Fatal("idle key selection included an unrequested value")
		}
	}
	assertResult(`[{"identityId":"identity","keyId":"system","ownerId":"owner","remindedAt":null}]`, call("selectSystemKeys", struct{}{}, nil))
	call("selectKeys", map[string]string{"column": "key"}, errIdleInvocation)
	call("selectNotices", struct{}{}, errIdleInvocation)

	personal := map[string]any{"id": "personal", "createdAt": issued, "lastRequest": nil}
	personalUpdate := map[string]any{"key": personal, "metadata": map[string]any{"idleRemindedAt": now}}
	assertResult(`{"updatedCount":1}`, call("updateKey", personalUpdate, nil))
	var storedMetadata string
	read(`SELECT "metadata" FROM "apikey" WHERE "id"='personal'`, &storedMetadata)
	if !strings.Contains(storedMetadata, `"private":{"counter":9007199254740993}`) || !strings.Contains(storedMetadata, `"idleDisableDays":14`) {
		t.Fatal("metadata update lost existing values")
	}
	exec(`UPDATE "apikey" SET "last_request"=? WHERE "id"='personal'`, used)
	personalDisable := map[string]any{"key": personal, "updatedAt": now}
	assertResult(`{"updatedCount":0}`, call("updateKey", personalDisable, nil))
	personal["lastRequest"] = used
	assertResult(`{"updatedCount":1}`, call("updateKey", personalDisable, nil))
	assertResult(`{"updatedCount":0}`, call("updateKey", personalDisable, nil))

	system := map[string]any{"id": "system", "createdAt": issued.Add(-time.Hour), "lastRequest": nil}
	systemDisable := map[string]any{"identityId": "identity", "key": system, "days": 14, "now": now}
	assertResult(`false`, call("disableIfIdle", systemDisable, nil))
	system["createdAt"] = issued
	expiryMarker := now.Add(24 * time.Hour)
	assertResult(`{"updatedCount":1}`, call("updateKey", map[string]any{
		"key": system, "metadata": map[string]any{"idleRemindedAt": used, "expiryRemindedFor": expiryMarker},
	}, nil))
	read(`SELECT "metadata" FROM "apikey" WHERE "id"='system'`, &storedMetadata)
	if !strings.Contains(storedMetadata, `"private":{"credential":"hidden"}`) ||
		!strings.Contains(storedMetadata, `"expiryRemindedFor":"`+expiryMarker.Format(time.RFC3339Nano)+`"`) ||
		strings.Contains(storedMetadata, `"idleRemindedAt"`) {
		t.Fatal("system expiry update wrote an unexpected metadata patch")
	}
	assertResult(`{"updatedCount":0}`, call("updateKey", map[string]any{"key": system, "updatedAt": now}, nil))
	call("disableIfIdle", systemDisable, errIdleStorage)
	var enabled bool
	var count int
	read(`SELECT "enabled" FROM "apikey" WHERE "id"='system'`, &enabled)
	read(`SELECT count(*) FROM "api_key_events"`, &count)
	if !enabled || count != 0 {
		t.Fatal("failed notice insertion committed key revocation or its event")
	}

	exec(`UPDATE "api_key_system_keys" SET "managed_by"='{"kind":"fixture","id":"manager","title":"Fixture","private":"hidden"}'`)
	assertResult(`true`, call("disableIfIdle", systemDisable, nil))
	assertResult(`false`, call("disableIfIdle", systemDisable, nil))
	read(`SELECT count(*) FROM "api_key_events" WHERE "identity_id"='identity' AND "action"='disable' AND "actor_id" IS NULL
		AND "details"->>'reason'='idle' AND "details"->>'idleDays'='14'`, &count)
	if count != 1 {
		t.Fatalf("idle disable event count = %d", count)
	}
	var noticeID string
	read(`SELECT "id" FROM "api_key_manager_notices" WHERE "identity_id"='identity' AND "how"='disabled'
		AND "actor_id" IS NULL AND "managed_by"->>'id'='manager' AND ("managed_by"->>'private') IS NULL`, &noticeID)
	assertResult(`0`, call("deliverNotices", map[string]any{"noticeId": noticeID}, nil))
	assertResult(`0`, call("deliverNotices", struct{}{}, nil))
	read(`SELECT "attempts" FROM "api_key_manager_notices"`, &count)
	if count != 0 {
		t.Fatalf("notice attempts without a manager = %d", count)
	}
}
