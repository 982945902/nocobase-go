package parity

import (
	"database/sql"
	"encoding/base64"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestPostgresInboxMutationParity(t *testing.T) {
	upstream, packaged := os.Getenv("NB_EXTENSION_PG_REFERENCE_DIST"), os.Getenv("NB_EXTENSION_PG_DIST")
	if upstream == "" || packaged == "" || os.Getenv("NB_DATABASE_TEST_PG_HOST") == "" || os.Getenv("NB_DATABASE_TEST_PG_USERNAME") == "" {
		t.Skip("requires original and native distributions and a private PostgreSQL Unix socket")
	}
	requirePairedPlugin(t, upstream, packaged, "@nocobase/app-plugin-notification-in-app")
	requirePairedPlugin(t, upstream, packaged, "@nocobase/app-plugin-notification")
	settings := record{"notification": record{"channels": record{
		"inbox": record{"type": "in-app"}, "webPush": record{"type": "web-push", "enabled": false},
	}}}
	original, native, password, dsns := postgresMutationPairWithConfig(t, settings, "")
	var results [2]map[string]record
	for i, app := range []testApp{original, native} {
		t.Run([]string{"original", "native"}[i], func(t *testing.T) {
			db, err := sql.Open("pgx", dsns[i].String())
			if err != nil {
				t.Fatal("could not open disposable inbox database")
			}
			t.Cleanup(func() { db.Close() })
			results[i] = exerciseInboxMutations(t, app, db, password)
		})
	}
	if results[0] != nil && results[1] != nil {
		for step, expected := range results[0] {
			if !reflect.DeepEqual(results[1][step], expected) {
				t.Errorf("%s response differs between the original and native applications", step)
			}
		}
	}
}

func exerciseInboxMutations(t *testing.T, admin testApp, db *sql.DB, password string) map[string]record {
	t.Helper()
	const (
		messages    = "notificationInApp/messages"
		preferences = "notifications/preferences"
		created     = "2025-02-03T10:00:00.000Z"
		older       = "2025-02-03T09:00:00.000Z"
		priorRead   = "2025-02-03T11:00:00.000Z"
		timeLayout  = "2006-01-02T15:04:05.000Z"
	)
	results := map[string]record{}
	same := func(step string, got, want any) {
		t.Helper()
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s did not match the expected value", step)
		}
	}
	call := func(app testApp, step, method, path string, input record, status int) record {
		t.Helper()
		body := mutationRequest(t, app, step, method, path, input, "", "", status)
		results[step] = body
		return body
	}
	login := func(app testApp, username string) {
		t.Helper()
		mutationRequest(t, app, "sign in inbox fixture user", http.MethodPost, "auth/sign-in/username",
			record{"username": username, "password": password}, "", "", http.StatusOK)
	}
	login(admin, "parityroot")
	person := func(username string) (testApp, string) {
		t.Helper()
		key := strconv.FormatInt(time.Now().UnixMilli(), 10) + "." + uuid.NewString()
		createdUser := mutationRequest(t, admin, "create inbox fixture user", http.MethodPost, "users", record{
			"username": username, "name": username, "email": username + "@example.test", "password": password,
		}, key, "", http.StatusCreated)
		app := newTestApp(t, admin.url)
		login(app, username)
		return app, mutationString(t, mutationObject(t, createdUser, "data"), "id")
	}
	owner, ownerID := person("inboxowner")
	other, otherID := person("inboxother")
	anonymous := newTestApp(t, admin.url)

	// Seed the common storage format to isolate inbox behavior from producers.
	seed := func(id, ownerID, at, readAt string, title, category, target any) {
		t.Helper()
		createdAt, err := time.Parse(timeLayout, at)
		if err != nil {
			t.Fatal("invalid fixture creation time")
		}
		updatedAt := createdAt
		var read, kind, sourceType, sourceID any
		if readAt != "" {
			updatedAt, err = time.Parse(timeLayout, readAt)
			if err != nil {
				t.Fatal("invalid fixture read time")
			}
			read = updatedAt
		}
		if category != nil {
			kind, sourceType, sourceID = "inbox.fixture", "fixture", id
		}
		_, err = db.ExecContext(t.Context(), `INSERT INTO notification_in_app_items
			(id, delivery_id, notification_id, user_id, title, body, target, kind, category, source_type, source_id, read_at, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)`,
			id, "delivery-"+id, "notification-"+id, ownerID, title, "Body for "+id, target, kind, category, sourceType, sourceID, read, createdAt, updatedAt)
		if err != nil {
			if failure, ok := err.(interface{ SQLState() string }); ok {
				t.Fatalf("could not seed inbox fixture item (SQLSTATE %s)", failure.SQLState())
			}
			t.Fatal("could not bind inbox fixture item")
		}
	}
	seed("d", ownerID, created, "", "New report", "reports", `{"type":"route","path":"/reports"}`)
	seed("c", ownerID, created, priorRead, "Read report", "reports", nil)
	seed("b", ownerID, created, "", nil, nil, nil)
	seed("a", ownerID, older, "", "Reminder", "reminders", `{"type":"url","url":"https://example.test/reminder"}`)
	seed("foreign", otherID, created, "", "Another user's report", "reports", nil)

	problem := func(app testApp, step, method, path string, input record, status int, reason string) record {
		t.Helper()
		failure := mutationObject(t, call(app, step, method, path, input, status), "error")
		same(step+" code", failure["code"], float64(status))
		if reason != "" {
			same(step+" reason", failure["reason"], reason)
		}
		return failure
	}
	problem(anonymous, "anonymous cannot mark all read", http.MethodPost, messages+"/markAllRead", nil, http.StatusUnauthorized, "")
	problem(anonymous, "anonymous cannot count unread", http.MethodGet, messages+"/unreadCount", nil, http.StatusUnauthorized, "")

	for _, user := range []struct {
		app   testApp
		label string
		email string
	}{{owner, "owner", "inboxowner@example.test"}, {other, "other user", "inboxother@example.test"}} {
		step := user.label + " reads own notification preferences"
		view := mutationObject(t, call(user.app, step, http.MethodGet, preferences, nil, http.StatusOK), "data")
		same(step+" channel types", view["channelTypes"], []any{"in-app"})
		same(step+" email", view["email"], user.email)
		if _, ok := view["kinds"].([]any); !ok {
			t.Fatal("expected notification preference kinds array")
		}
	}
	problem(owner, "empty preferences update is invalid", http.MethodPut, preferences, record{"items": []any{}}, http.StatusBadRequest, "INVALID_INPUT")
	tooMany := make([]record, 501)
	for i := range tooMany {
		tooMany[i] = record{"kind": "inbox.fixture", "channelType": "in-app", "enabled": true}
	}
	problem(owner, "oversized preferences update is invalid", http.MethodPut, preferences, record{"items": tooMany}, http.StatusBadRequest, "INVALID_INPUT")
	var savedPreferences int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM notification_preferences`).Scan(&savedPreferences); err != nil || savedPreferences != 0 {
		t.Fatal("invalid preference updates changed stored preferences")
	}

	// Compare whole message payloads after substituting generated user IDs and mutation times.
	checkItem := func(step string, item record, uid, role string) {
		t.Helper()
		same(step+" recipient", item["userId"], uid)
		item["userId"] = role
		id := mutationString(t, item, "id")
		same(step+" delivery ID", item["deliveryId"], "delivery-"+id)
		same(step+" notification ID", item["notificationId"], "notification-"+id)
		same(step+" body", item["body"], "Body for "+id)
	}
	list := func(app testApp, step, query, uid, role string, ids ...string) ([]any, record) {
		t.Helper()
		body := call(app, step, http.MethodGet, messages+query, nil, http.StatusOK)
		items, ok := body["data"].([]any)
		if !ok || len(items) != len(ids) {
			t.Fatalf("%s: expected %d messages", step, len(ids))
		}
		for i, value := range items {
			item, ok := value.(record)
			if !ok {
				t.Fatalf("%s: expected a message object", step)
			}
			same(step+" message order", item["id"], ids[i])
			checkItem(step, item, uid, role)
		}
		return items, mutationObject(t, body, "meta")
	}
	first, meta := list(owner, "first tied inbox page", "?pageSize=2&userId="+url.QueryEscape(otherID), ownerID, "owner", "d", "c")
	same("route target", first[0].(record)["target"], record{"type": "route", "path": "/reports"})
	same("existing read timestamp", first[1].(record)["readAt"], priorRead)
	pageToken := mutationString(t, meta, "nextPageToken")
	second, last := list(owner, "continuation of tied inbox page", "?pageSize=2&pageToken="+url.QueryEscape(pageToken), ownerID, "owner", "b", "a")
	same("last page metadata", last, record{})
	list(owner, "continuation with a separator in the Base64 token", "?pageSize=2&pageToken="+url.QueryEscape(pageToken[:4]+"#"+pageToken[4:]), ownerID, "owner", "b", "a")
	same("uncategorized row fields", second[0], record{"id": "b", "deliveryId": "delivery-b", "notificationId": "notification-b", "userId": "owner", "title": nil, "body": "Body for b", "createdAt": created, "updatedAt": created})
	same("URL target", second[1].(record)["target"], record{"type": "url", "url": "https://example.test/reminder"})
	list(other, "other user receives only own rows", "", otherID, "other", "foreign")
	list(other, "owner cursor cannot expose owner rows", "?pageToken="+url.QueryEscape(pageToken), otherID, "other")
	list(owner, "category includes read and unread rows", "?category=reports&unreadOnly=false", ownerID, "owner", "d", "c")
	list(owner, "category intersects unread filter", "?category=reports&unreadOnly=true", ownerID, "owner", "d")
	list(owner, "unknown category is empty", "?category=unregistered", ownerID, "owner")

	count := func(app testApp, step, query string, expected float64, categories record) {
		t.Helper()
		body := call(app, step, http.MethodGet, messages+"/unreadCount"+query, nil, http.StatusOK)
		data := mutationObject(t, body, "data")
		same(step+" total", data["count"], expected)
		if categories == nil {
			same(step+" response without breakdown", data, record{"count": expected})
			return
		}
		entries, ok := data["categories"].([]any)
		if !ok || len(entries) != len(categories) {
			t.Fatalf("%s: expected %d category groups", step, len(categories))
		}
		groups := record{}
		for _, value := range entries {
			entry, ok := value.(record)
			if !ok {
				t.Fatalf("%s: expected a category count object", step)
			}
			key := ""
			if _, exists := entry["category"]; exists {
				key = mutationString(t, entry, "category")
			}
			groups[key] = entry
		}
		same(step+" category groups", groups, categories)
		data["categories"] = groups // The upstream grouping query leaves the array order unspecified.
	}
	reports := record{"category": "reports", "count": float64(1)}
	count(owner, "plain inbox count", "?byCategory=false", 3, nil)
	count(owner, "grouped inbox count", "?byCategory=true", 3, record{"": record{"count": float64(1)}, "reports": reports, "reminders": record{"category": "reminders", "count": float64(1)}})
	count(other, "other user's grouped count", "?byCategory=true", 1, record{"reports": reports})

	invalid := problem(owner, "bad cursor rejected", http.MethodGet, messages+"?pageToken=not-a-cursor", nil, http.StatusBadRequest, "IN_APP_NOTIFICATION_INVALID_PAGE_TOKEN")
	same("invalid cursor identifies the page token", invalid["fieldViolations"], []any{record{"field": "pageToken", "description": "pageToken is not a token this list returned."}})
	misnamedCursor := base64.RawURLEncoding.EncodeToString([]byte(`{"CreatedAt":"` + created + `","ID":"c"}`))
	problem(owner, "cursor with misnamed fields rejected", http.MethodGet, messages+"?pageToken="+misnamedCursor, nil, http.StatusBadRequest, "IN_APP_NOTIFICATION_INVALID_PAGE_TOKEN")
	problem(owner, "bad list query rejected", http.MethodGet, messages+"?pageSize=0&pageToken=&unreadOnly=yes&category=", nil, http.StatusBadRequest, "INVALID_INPUT")
	problem(owner, "bad count query rejected", http.MethodGet, messages+"/unreadCount?byCategory=1", nil, http.StatusBadRequest, "INVALID_INPUT")

	missing := "IN_APP_NOTIFICATION_NOT_FOUND"
	foreign := messages + "/foreign"
	problem(owner, "owner cannot mark another user's item read", http.MethodPost, foreign+"/markRead", nil, http.StatusNotFound, missing)
	problem(owner, "owner cannot mark another user's item unread", http.MethodPost, foreign+"/markUnread", nil, http.StatusNotFound, missing)
	problem(owner, "owner cannot delete another user's item", http.MethodDelete, foreign, nil, http.StatusNotFound, missing)
	problem(admin, "administrator cannot delete a personal inbox item", http.MethodDelete, messages+"/d", nil, http.StatusNotFound, missing)

	storedTimes := func(id string) (sql.NullTime, time.Time) {
		t.Helper()
		var read sql.NullTime
		var updated time.Time
		if err := db.QueryRowContext(t.Context(), `SELECT read_at, updated_at FROM notification_in_app_items WHERE id=$1`, id).Scan(&read, &updated); err != nil {
			t.Fatal("could not inspect stored inbox timestamps")
		}
		return read, updated
	}
	checkChange := func(step string, item record, id string, wantRead bool) {
		t.Helper()
		checkItem(step, item, ownerID, "owner")
		same(step+" identity", item["id"], id)
		read, updated := storedTimes(id)
		same(step+" read persisted", read.Valid, wantRead)
		same(step+" updated timestamp", item["updatedAt"], updated.UTC().Format(timeLayout))
		if !updated.After(time.Date(2025, 2, 3, 11, 0, 0, 0, time.UTC)) {
			t.Fatalf("%s: updated timestamp did not advance", step)
		}
		item["updatedAt"] = "changed"
		if wantRead {
			same(step+" read timestamp", item["readAt"], read.Time.UTC().Format(timeLayout))
			item["readAt"] = "changed"
		} else if _, exists := item["readAt"]; exists {
			t.Fatalf("%s: unread item has a read timestamp field", step)
		}
	}
	mark := func(step, id, action string, read bool) {
		t.Helper()
		body := call(owner, step, http.MethodPost, messages+"/"+id+"/"+action, nil, http.StatusOK)
		checkChange(step, mutationObject(t, body, "data"), id, read)
	}
	mark("owner marks a read item unread", "c", "markUnread", false)
	count(owner, "marking unread restores the count", "", 4, nil)
	mark("owner marks the item read again", "c", "markRead", true)
	readBeforeBatch, updatedBeforeBatch := storedTimes("c")
	batch := func(step string, updated float64) {
		t.Helper()
		body := call(owner, step, http.MethodPost, messages+"/markAllRead", nil, http.StatusOK)
		same(step+" updated count", body, record{"data": record{"updated": updated}})
	}
	batch("mark every unread item read in one call", 3)
	batch("repeat batch after reading every item", 0)
	readAfterBatch, updatedAfterBatch := storedTimes("c")
	if !readAfterBatch.Valid || !readAfterBatch.Time.Equal(readBeforeBatch.Time) || !updatedAfterBatch.Equal(updatedBeforeBatch) {
		t.Fatal("batch changed an already-read item")
	}
	for _, id := range []string{"a", "b", "d"} {
		read, _ := storedTimes(id)
		if !read.Valid {
			t.Fatal("batch did not persist a read timestamp")
		}
	}
	count(owner, "grouped count after batch", "?byCategory=true", 0, record{})
	count(other, "owner batch left other inbox unread", "?byCategory=true", 1, record{"reports": reports})
	mark("make one item unread before deleting it", "d", "markUnread", false)
	count(owner, "one unread item before deleting it", "", 1, nil)
	call(owner, "delete an unread item", http.MethodDelete, messages+"/d", nil, http.StatusNoContent)
	problem(owner, "deleted item cannot be marked read", http.MethodPost, messages+"/d/markRead", nil, http.StatusNotFound, missing)
	problem(owner, "deleted item cannot be deleted again", http.MethodDelete, messages+"/d", nil, http.StatusNotFound, missing)
	count(owner, "deleted item no longer contributes to unread", "?byCategory=true", 0, record{})
	list(owner, "no unread messages after deletion", "?unreadOnly=true", ownerID, "owner")
	var rows int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM notification_in_app_items WHERE user_id=$1`, ownerID).Scan(&rows); err != nil || rows != 3 {
		t.Fatal("inbox deletion did not leave exactly three stored owner items")
	}
	return results
}
