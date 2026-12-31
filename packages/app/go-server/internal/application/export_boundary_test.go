package application

import (
	"crypto/rand"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"nocobase.local/server/internal/database"
)

func TestPostgresRealtimeTaskExportBoundary(t *testing.T) {
	const (
		limit   = 5000
		exports = "realtimeExample/exports"
		origin  = "http://localhost:13000"
	)
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	cfg, password := stagePostgresPlugins(t, `{"notification":{"channels":{"inApp":{"type":"in-app","provider":"in-app"}}}}`, "app-plugin-notification-example", "app-plugin-realtime-example")
	pools, err := database.NewManager(cfg.Database, cfg.Paths.Storage)
	check(err)
	defer pools.Close()
	db, err := pools.Open(ctx, cfg.Database.Name)
	check(err)
	app, err := Start(ctx, cfg)
	check(err)
	defer func() {
		if err := app.Close(); err != nil {
			t.Error(err)
		}
	}()

	request := func(cookies []*http.Cookie, method, route, body string, want int, out any) []*http.Cookie {
		t.Helper()
		r := httptest.NewRequest(method, origin+"/main/api/"+route, strings.NewReader(body))
		r.Header.Set("Origin", origin)
		r.Header.Set("Content-Type", "application/json")
		for _, cookie := range cookies {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		app.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: got %d want %d: %.512s", method, route, w.Code, want, w.Body.String())
		}
		if out != nil {
			check(json.Unmarshal(w.Body.Bytes(), out))
		}
		return w.Result().Cookies()
	}
	owner := request(nil, "POST", "auth/sign-in/username", `{"username":"testroot","password":"`+password+`"}`, 200, nil)
	peer := request(nil, "POST", "auth/sign-up/email", `{"name":"Peer","username":"peer","email":"peer@example.org","password":"`+rand.Text()+`"}`, 200, nil)
	userID := func(cookies []*http.Cookie) string {
		t.Helper()
		var result struct{ Data struct{ UserID string } }
		request(cookies, "GET", "realtimeExample/state", "", 200, &result)
		if result.Data.UserID == "" {
			t.Fatal("missing user ID")
		}
		return result.Data.UserID
	}
	ownerID, peerID := userID(owner), userID(peer)
	if ownerID == peerID {
		t.Fatal("expected distinct users")
	}

	idFor := func(index int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", index) }
	fixtures := []struct {
		title, description       string
		csvTitle, csvDescription string
	}{
		{`Review, "draft"`, "line one\r\nline two\nline three", `"Review, ""draft"""`, "\"line one\r\nline two\nline three\""},
		{"=SUM(1,2)", " \t+42", `"'=SUM(1,2)"`, "\"' \t+42\""},
		{"\u0001-3", "\u00a0@name", "\"'\u0001-3\"", "\"'\u00a0@name\""},
		{" ", "100+20", `" "`, `"100+20"`},
	}
	tx, err := db.BeginTx(ctx, nil)
	check(err)
	defer tx.Rollback()
	// Odd rows are created by the requester and even rows are assigned to them.
	// Row zero belongs exclusively to the peer and sorts before every visible row.
	_, err = tx.ExecContext(ctx, `
		INSERT INTO notification_example_tasks (id, title, description, creator_id, assignee_id, created_at, updated_at)
		SELECT ('00000000-0000-4000-8000-' || lpad(n::text, 12, '0'))::uuid,
		       CASE WHEN n = 0 THEN 'Hidden task' ELSE 'Task ' || n END, '',
		       CASE WHEN n % 2 = 1 THEN ? ELSE ? END,
		       CASE WHEN n > 0 AND n % 2 = 0 THEN ? ELSE ? END,
		       CURRENT_TIMESTAMP, CURRENT_TIMESTAMP
		FROM generate_series(0, ?::integer) AS n`, ownerID, peerID, ownerID, peerID, limit)
	check(err)
	for i, fixture := range fixtures {
		_, err = tx.ExecContext(ctx, `UPDATE notification_example_tasks SET title = ?, description = ? WHERE id = ?`, fixture.title, fixture.description, idFor(i+1))
		check(err)
	}
	check(tx.Commit())

	type export struct {
		ID, Status       string
		Processed, Total int
		FinishedAt       *time.Time
		Reason           *string
	}
	generate := func() export {
		t.Helper()
		var created struct{ Data export }
		request(owner, "POST", exports, `{}`, 202, &created)
		check(uuid.Validate(created.Data.ID))
		deadline := time.Now().Add(10 * time.Second)
		for {
			var result struct{ Data []export }
			request(owner, "GET", exports, "", 200, &result)
			for _, row := range result.Data {
				if row.ID == created.Data.ID && (row.Status == "completed" || row.Status == "failed") {
					return row
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("export %s did not finish", created.Data.ID)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	completed := generate()
	if completed.Status != "completed" || completed.Processed != limit || completed.Total != limit || completed.Reason != nil || completed.FinishedAt == nil {
		var reason string
		if completed.Reason != nil {
			reason = *completed.Reason
		}
		t.Fatalf("5000 visible tasks and one hidden task: got %+v (reason %q)", completed, reason)
	}
	fileRoute := exports + "/" + completed.ID + "/file"
	request(peer, "GET", fileRoute, "", 404, nil)
	var file struct {
		Data struct{ FileName, Content string }
	}
	request(owner, "GET", fileRoute, "", 200, &file)
	if want := "tasks-" + completed.ID + ".csv"; file.Data.FileName != want {
		t.Fatalf("file name: got %q want %q", file.Data.FileName, want)
	}
	const header = "id,title,description,status,creatorId,assigneeId"
	var prefix strings.Builder
	prefix.WriteString("\uFEFF" + header + "\r\n")
	participants := func(index int) (creator, assignee string) {
		if index%2 == 1 {
			return ownerID, peerID
		}
		return peerID, ownerID
	}
	for i, fixture := range fixtures {
		creator, assignee := participants(i + 1)
		fmt.Fprintf(&prefix, "\"%s\",%s,%s,\"open\",\"%s\",\"%s\"\r\n", idFor(i+1), fixture.csvTitle, fixture.csvDescription, creator, assignee)
	}
	if !strings.HasPrefix(file.Data.Content, prefix.String()) || !strings.HasSuffix(file.Data.Content, "\r\n") {
		t.Fatalf("unexpected CSV encoding: got prefix %.700q, want %q and a final CRLF", file.Data.Content, prefix.String())
	}
	rows, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(file.Data.Content, "\uFEFF"))).ReadAll()
	check(err)
	if len(rows) != limit+1 {
		t.Fatalf("CSV records including header: got %d want %d", len(rows), limit+1)
	}
	for i, row := range rows[1:] {
		index := i + 1
		creator, assignee := participants(index)
		if i < len(fixtures) {
			// The raw prefix already verifies every column for the escaping fixtures.
			continue
		}
		want := []string{idFor(index), fmt.Sprintf("Task %d", index), "", "open", creator, assignee}
		if !slices.Equal(row, want) {
			t.Fatalf("CSV record %d: got %q want %q", index, row, want)
		}
	}

	// The same dataset now exceeds the limit because the hidden row became visible.
	_, err = db.ExecContext(ctx, `UPDATE notification_example_tasks SET assignee_id = ? WHERE id = ?`, ownerID, idFor(0))
	check(err)
	failed := generate()
	if failed.Status != "failed" || failed.Reason == nil || *failed.Reason != "limit" || failed.Processed != 0 || failed.Total != 0 || failed.FinishedAt == nil {
		var reason string
		if failed.Reason != nil {
			reason = *failed.Reason
		}
		t.Fatalf("5001 visible tasks: got %+v (reason %q)", failed, reason)
	}
	var unavailable struct{ Error struct{ Reason string } }
	request(owner, "GET", exports+"/"+failed.ID+"/file", "", 409, &unavailable)
	if unavailable.Error.Reason != "EXPORT_NOT_READY" {
		t.Fatalf("overflow file reason: got %q want EXPORT_NOT_READY", unavailable.Error.Reason)
	}
}
