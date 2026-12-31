package inapp

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	_ "modernc.org/sqlite"

	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/stockdb"
)

func TestInboxRoutesAndDelivery(t *testing.T) {
	ctx := t.Context()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "inbox.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := stockdb.Install(ctx, db); err != nil {
		t.Fatal(err)
	}
	testInboxRoutesAndDelivery(t, db)
}

func TestPostgresInboxRoutesAndDelivery(t *testing.T) {
	dsn := os.Getenv("NOCOBASE_TEST_INAPP_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set NOCOBASE_TEST_INAPP_POSTGRES_DSN to a PostgreSQL database with the stock schema")
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal("invalid PostgreSQL inbox test DSN")
	}
	manager, err := database.NewManager(config.Database{
		Dialect: "postgres", Database: cfg.Database, Host: cfg.Host, Port: int(cfg.Port),
		Username: cfg.User, Password: cfg.Password, SSL: cfg.TLSConfig != nil,
	}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	db, err := manager.Open(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1) // Keep all statements on the connection with the temporary tables.
	for _, statement := range []string{
		`CREATE TEMP TABLE "user" (LIKE public."user" INCLUDING ALL)`,
		`CREATE TEMP TABLE notification_in_app_items (LIKE public.notification_in_app_items INCLUDING ALL)`,
		`SET TIME ZONE 'Asia/Shanghai'`,
	} {
		if _, err := db.ExecContext(t.Context(), statement); err != nil {
			t.Fatal(err)
		}
	}
	testInboxRoutesAndDelivery(t, db)
}

func TestOracleInboxRoutesAndDelivery(t *testing.T) {
	root := os.Getenv("NOCOBASE_TEST_NOTICES_ORACLE_ROOT")
	if root == "" {
		t.Skip("set NOCOBASE_TEST_NOTICES_ORACLE_ROOT to a dedicated stock Oracle application")
	}
	cfg, err := config.Load(config.Options{Root: root, BaseEnv: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	manager, err := database.NewManager(cfg.Database, cfg.Paths.Storage)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	db, err := manager.Open(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	testInboxRoutesAndDelivery(t, db)
}

func testInboxRoutesAndDelivery(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := t.Context()
	for _, user := range []string{"one", "two"} {
		var date any = "2026-08-01"
		if database.IsOracle(db) {
			date = time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
			t.Cleanup(func() {
				for _, query := range []string{`DELETE FROM "notification_in_app_items" WHERE "user_id"=?`, `DELETE FROM "user" WHERE "id"=?`} {
					if _, err := db.ExecContext(context.Background(), query, user); err != nil {
						t.Error(err)
					}
				}
			})
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO "user" ("id", "name", "email", "created_at", "updated_at") VALUES (?, ?, ?, ?, ?)`, user, user, user+"@example.test", date, date); err != nil {
			t.Fatal(err)
		}
	}
	type published struct {
		userID string
		event  ChangeEvent
	}
	var events []published
	store := NewStore(db, func(_ context.Context, owner string, event ChangeEvent) error {
		events = append(events, published{owner, event})
		return nil
	})
	title := "Review this request"
	delivery := func(id, user, category string) Delivery {
		return Delivery{
			DeliveryID: id, NotificationID: "notification-" + id, UserID: user,
			Title: &title, Body: "Work is ready.", Category: category,
			Target: &Target{Type: "route", Path: "/tasks/123"},
			Kind:   "approval", SourceType: "request", SourceID: "123",
			CreatedAt: time.Date(2026, 8, 26, 9, 0, 0, 123456789, time.FixedZone("UTC+9", 9*60*60)),
		}
	}
	send := func(input Delivery) Item {
		t.Helper()
		item, err := store.Send(ctx, input)
		if err != nil {
			t.Fatal(err)
		}
		return item
	}
	a := send(delivery("a", "one", "approvals"))
	b := send(delivery("b", "one", ""))
	private := send(delivery("c", "two", "approvals"))
	const createdAt = "2026-08-26T00:00:00.123Z"
	if a.CreatedAt != createdAt || a.UpdatedAt != createdAt || a.ReadAt != nil {
		t.Fatalf("created item timestamps: %+v", a)
	}
	if database.IsPostgres(db) {
		// Existing PostgreSQL rows can have precision beyond the public cursor.
		if _, err := db.ExecContext(ctx, `UPDATE notification_in_app_items SET created_at = created_at + interval '400 microseconds' WHERE user_id = ?`, "one"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.Send(ctx, delivery("missing", "nobody", "")); !errors.Is(err, ErrRecipientNotFound) {
		t.Fatalf("missing recipient: %v", err)
	}
	if _, err := store.Deliver(ctx, delivery("a", "two", "")); err == nil {
		t.Fatal("delivery ID reused for another user")
	}
	mux := http.NewServeMux()
	if err := store.Register(mux, func(r *http.Request) (authorization.Principal, error) {
		return authorization.Principal{Type: authorization.UserPrincipal, ID: r.Header.Get("Test-User")}, nil
	}); err != nil {
		t.Fatal(err)
	}
	request := func(method, suffix, user string, status int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, messagesPath+suffix, nil)
		r.Header.Set("Test-User", user)
		r.Header.Set("Accept-Language", "zh-CN")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s: got %d, want %d: %s", method, suffix, w.Code, status, w.Body)
		}
		return w
	}
	type page struct {
		Data []Item `json:"data"`
		Meta struct {
			NextPageToken string `json:"nextPageToken"`
		} `json:"meta"`
	}
	fetchPage := func(suffix string) page {
		t.Helper()
		var result page
		decodeResponse(t, request("GET", suffix, "one", 200), &result)
		return result
	}
	first := fetchPage("?pageSize=1&userId=two")
	if len(first.Data) != 1 || first.Meta.NextPageToken == "" || first.Data[0].UserID != "one" {
		t.Fatalf("first page: %+v", first)
	}
	second := fetchPage("?pageSize=1&pageToken=" + first.Meta.NextPageToken)
	if len(second.Data) != 1 || second.Meta.NextPageToken != "" || second.Data[0].ID >= first.Data[0].ID || second.Data[0].UserID != "one" || second.Data[0].CreatedAt != createdAt {
		t.Fatalf("second page: %+v", second)
	}
	selected := fetchPage("?category=approvals&unreadOnly=true")
	if len(selected.Data) != 1 || selected.Data[0].ID != a.ID || selected.Data[0].SourceID != "123" || selected.Data[0].Target == nil || selected.Data[0].Target.Path != "/tasks/123" {
		t.Fatalf("filtered inbox: %+v", selected)
	}
	request("GET", "", "", 401)
	request("GET", "?pageSize=0", "one", 400)
	request("GET", "?pageSize=1&pageSize=2", "one", 400)
	request("GET", "?category=approvals&category=tasks", "one", 400)
	request("GET", "/unreadCount?byCategory=true&byCategory=false", "one", 400)
	request("GET", "?pageToken=not-a-token", "one", 400)
	for _, action := range []struct{ method, suffix string }{
		{"POST", "/markRead"}, {"POST", "/markUnread"}, {"DELETE", ""},
	} {
		denied := request(action.method, "/"+private.ID+action.suffix, "one", 404)
		if !strings.Contains(denied.Body.String(), "IN_APP_NOTIFICATION_NOT_FOUND") || !strings.Contains(denied.Body.String(), "未找到该站内信。") {
			t.Fatalf("unexpected missing-message response: %s", denied.Body)
		}
	}
	var counts response[struct {
		Count      int             `json:"count"`
		Categories []CategoryCount `json:"categories"`
	}]
	decodeResponse(t, request("GET", "/unreadCount?byCategory=true", "one", 200), &counts)
	if counts.Data.Count != 2 || len(counts.Data.Categories) != 2 || counts.Data.Categories[0].Category != nil {
		t.Fatalf("unexpected category counts: %+v", counts.Data)
	}
	var read response[Item]
	decodeResponse(t, request("POST", "/"+a.ID+"/markRead", "one", 200), &read)
	if read.Data.ReadAt == nil || *read.Data.ReadAt != read.Data.UpdatedAt {
		t.Fatalf("markRead timestamps: %+v", read.Data)
	}
	if _, err := time.Parse(timestampLayout, *read.Data.ReadAt); err != nil {
		t.Fatalf("markRead timestamp format: %v", err)
	}
	retry := send(delivery("a", "one", "other"))
	if retry.ID != a.ID || retry.ReadAt == nil || *retry.ReadAt != *read.Data.ReadAt || retry.UpdatedAt != read.Data.UpdatedAt || retry.Category != "approvals" {
		t.Fatalf("retry changed the original delivery: %+v", retry)
	}
	unread := request("POST", "/"+a.ID+"/markUnread", "one", 200)
	if strings.Contains(unread.Body.String(), `"readAt"`) {
		t.Fatalf("markUnread response exposed readAt: %s", unread.Body)
	}
	if deleted := request("DELETE", "/"+b.ID, "one", 204); deleted.Body.Len() != 0 {
		t.Fatalf("delete returned a body: %s", deleted.Body)
	}
	request("DELETE", "/"+b.ID, "one", 404)
	var updated response[struct {
		Updated int `json:"updated"`
	}]
	decodeResponse(t, request("POST", "/markAllRead", "one", 200), &updated)
	if updated.Data.Updated != 1 {
		t.Fatalf("updated %d messages", updated.Data.Updated)
	}
	decodeResponse(t, request("POST", "/markAllRead", "one", 200), &updated)
	if updated.Data.Updated != 0 || len(fetchPage("?unreadOnly=true").Data) != 0 {
		t.Fatal("markAllRead failed to clear just the unread messages")
	}
	otherCount, err := store.CountUnread(ctx, "two")
	if err != nil || otherCount != 1 {
		t.Fatalf("other inbox: count=%d error=%v", otherCount, err)
	}
	wantChanges := []string{"created", "created", "created", "read", "created", "unread", "deleted", "read-all"}
	wantCounts := []int{1, 2, 1, 1, 1, 2, 1, 0}
	if len(events) != len(wantChanges) {
		t.Fatalf("got %d events: %+v", len(events), events)
	}
	for i, event := range events {
		owner := "one"
		if i == 2 {
			owner = "two"
		}
		if event.userID != owner || event.event.Kind != "inbox.changed" || event.event.Change != wantChanges[i] || event.event.UnreadCount == nil || *event.event.UnreadCount != wantCounts[i] {
			t.Fatalf("event %d has unexpected recipient, change or count: %+v", i, event)
		}
	}
}

func decodeResponse(t *testing.T, w *httptest.ResponseRecorder, dst any) {
	t.Helper()
	if err := json.NewDecoder(w.Body).Decode(dst); err != nil {
		t.Fatal(err)
	}
}
