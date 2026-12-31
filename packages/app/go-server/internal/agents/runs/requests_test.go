package runs

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/inapp"
)

func TestRunRequestConsent(t *testing.T) {
	t.Run("Postgres", func(t *testing.T) {
		db := testDB(t, true)
		ctx := t.Context()
		at := database.UTCDateTime(instant())
		exec := func(stmt string, args ...any) {
			t.Helper()
			if _, err := db.ExecContext(ctx, stmt, args...); err != nil {
				t.Fatal(err)
			}
		}
		for _, id := range []string{"consent-owner", "consent-asker", "consent-other"} {
			exec(`INSERT INTO "user" ("id","name","email","created_at","updated_at") VALUES (?,?,?,?,?)`, id, id, id+"@example.test", at, at)
		}
		const owner, asker, other = "consent-owner", "consent-asker", "consent-other"
		exec(`INSERT INTO "ag_agents" ("id","name","owner_user_id","tool","created_at","updated_at") VALUES ('consent-agent','Consent Coder',?,'codex',?,?)`, owner, at, at)
		exec(`INSERT INTO "ag_conversations" ("id","user_id","agent_id","title_source","category","source","last_message_at","created_at","updated_at") VALUES ('consent-chat',?,'consent-agent','agent','chat','panel',?,?,?)`, owner, at, at, at)
		in := EnqueueInput{AgentID: "consent-agent", SubjectKind: "sample", SubjectID: "consent-subject", RequestedByUserID: asker, ResponsibleUserID: owner, OwnerUserID: owner, Text: "Run this", InputActorID: "event-author", InputActorName: "Event Author", InputActorKind: "user", Requires: []string{" checkout ", "checkout"}, MaxAttempts: 2, FreshSession: true, AvailableAt: timestamp(time.Now().Add(time.Hour)), Payload: object{"n": 7}}
		enqueue := func(in EnqueueInput) string {
			t.Helper()
			id, err := Enqueue(ctx, db, in)
			if err != nil {
				t.Fatal(err)
			}
			return id
		}
		row := func(table, id string) object {
			t.Helper()
			r, err := lookup(ctx, db, table, id, table)
			if err != nil {
				t.Fatal(err)
			}
			return r
		}
		authz := authorization.New(db)
		h := &host.Host{DB: db, Permissions: func(r *http.Request) (*authorization.Permissions, error) {
			person := authorization.Principal{Type: authorization.UserPrincipal, ID: r.Header.Get("Test-Person")}
			if r.Header.Get("Test-Key") != "" {
				return authz.ResolveCredential(r.Context(), person, authorization.CredentialScope{FollowsPerson: true, Allows: func(authorization.Check) bool { return true }})
			}
			return authz.Resolve(r.Context(), person)
		}}
		mux := http.NewServeMux()
		const base = "/api/agents/runRequests"
		serve(mux, "GET "+base+"/{requestId}", requestRoute(h, ""))
		for _, action := range []string{"confirm", "reject", "withdraw", "runAsMe"} {
			serve(mux, "POST "+base+"/{requestId}/"+action, requestRoute(h, action))
		}
		call := func(method, path, person string, key bool) (int, object) {
			r := httptest.NewRequest(method, base+path, nil)
			r.Header.Set("Test-Person", person)
			if key {
				r.Header.Set("Test-Key", "fixture")
			}
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, r)
			var body object
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Error(err)
			}
			return w.Code, body
		}

		requestID := enqueue(in)
		original := row(`"ag_run_requests"`, requestID)
		retry := in
		retry.Requires = []string{"checkout"}
		retry.Payload = object{"n": float64(7)}
		duplicates := make(chan string, 2)
		for range 2 {
			go func() {
				id, err := Enqueue(ctx, db, retry)
				if err != nil {
					t.Error(err)
				}
				duplicates <- id
			}()
		}
		for range 2 {
			if repeated := <-duplicates; repeated != requestID {
				t.Fatal("identical snapshot created another request")
			}
		}
		if repeated := row(`"ag_run_requests"`, requestID); repeated["expires_at"] != original["expires_at"] || repeated["updated_at"] != original["updated_at"] {
			t.Fatal("retry renewed a pending request")
		}
		retry.FreshSession = false
		if enqueue(retry) == requestID {
			t.Fatal("a distinct snapshot was deduplicated")
		}
		if result, err := one(ctx, db, `SELECT COUNT(*) AS "count" FROM "ag_runs" WHERE "agent_id"=?`, in.AgentID); err != nil || number(result["count"]) != 0 {
			t.Fatal("pending consent created a run", err)
		}
		for _, attempt := range []struct {
			method, suffix, actor string
			key                   bool
			want                  int
		}{
			{http.MethodGet, "", owner, true, http.StatusForbidden},
			{http.MethodPost, "/confirm", owner, true, http.StatusForbidden},
			{http.MethodGet, "", other, false, http.StatusNotFound},
			{http.MethodPost, "/confirm", asker, false, http.StatusForbidden},
			{http.MethodPost, "/withdraw", owner, false, http.StatusForbidden},
		} {
			if code, _ := call(attempt.method, "/"+requestID+attempt.suffix, attempt.actor, attempt.key); code != attempt.want {
				t.Fatalf("%s %s as %s returned %d, expected %d", attempt.method, attempt.suffix, attempt.actor, code, attempt.want)
			}
		}

		for _, id := range []string{owner, asker} {
			exec(`UPDATE "user" SET "disabled_at"=? WHERE "id"=?`, at, id)
			if _, err := Enqueue(ctx, db, in); err == nil {
				t.Fatalf("disabled party %s was admitted", id)
			}
			exec(`UPDATE "user" SET "disabled_at"=NULL WHERE "id"=?`, id)
		}
		consultation := in
		consultation.ParentRunID = "parent"
		if _, err := Enqueue(ctx, db, consultation); err == nil {
			t.Fatal("consultation was allowed to wait for consent")
		}
		stale := in
		stale.SubjectKind, stale.SubjectID = "conversation", "consent-chat"
		staleID := enqueue(stale)
		exec(`UPDATE "ag_conversations" SET "user_id"=? WHERE "id"=?`, other, stale.SubjectID)
		for _, action := range []string{"confirm", "reject"} {
			if code, _ := call(http.MethodPost, "/"+staleID+"/"+action, owner, false); code != http.StatusForbidden {
				t.Fatalf("old owner could %s", action)
			}
		}
		exec(`UPDATE "ag_agents" SET "status"='disabled' WHERE "id"=?`, in.AgentID)
		if code, body := call(http.MethodPost, "/"+requestID+"/confirm", owner, false); code < 400 || obj(body["error"])["reason"] != "AGENT_NOT_ENABLED" || row(`"ag_run_requests"`, requestID)["status"] != "pending" {
			t.Fatal("confirm accepted a disabled agent or settled its request")
		}
		exec(`UPDATE "ag_agents" SET "status"='enabled' WHERE "id"=?`, in.AgentID)

		type settlement struct {
			code int
			body object
		}
		confirmations := make(chan settlement, 2)
		for range 2 {
			go func() {
				code, body := call(http.MethodPost, "/"+requestID+"/confirm", owner, false)
				confirmations <- settlement{code, body}
			}()
		}
		var accepted object
		for range 2 {
			result := <-confirmations
			if result.code == http.StatusOK && accepted == nil {
				accepted = obj(result.body["data"])
			} else if obj(result.body["error"])["reason"] != "RUN_REQUEST_SETTLED" {
				t.Fatal("concurrent confirm did not have a single winner", result.code)
			}
		}
		if accepted == nil {
			t.Fatal("no confirm succeeded")
		}
		runResult := obj(accepted["run"])
		run := row(`"ag_runs"`, text(runResult["runId"]))
		if runResult["outcome"] != "created" || run["actor_user_id"] != owner || run["confirmed_by_user_id"] != owner || run["requested_by_user_id"] != asker || run["available_at"] != in.AvailableAt || number(run["max_attempts"]) != 2 || !truth(run["fresh_session"]) {
			t.Fatal("confirmed work did not preserve its actor or scheduling snapshot")
		}
		input := row(`"ag_run_inputs"`, text(runResult["inputId"]))
		if input["run_id"] != run["id"] || input["actor_id"] != in.InputActorID || input["actor_name"] != in.InputActorName || input["text"] != in.Text {
			t.Fatal("confirmed input lost its original attribution")
		}

		in.Text, in.AvailableAt = "Run as requester", ""
		expiring := enqueue(in)
		insertRunner := func(id, trust, ownerID string) {
			exec(`INSERT INTO "ag_runners" ("id","name","hostname","os","arch","version","protocol_version","tools","features","trust","owner_user_id","last_seen_at","created_at","updated_at") VALUES (?,?,'fixture','linux','x64','1',1,?,?,?,?,?,?,?)`, id, id, `[{"kind":"codex","authenticated":true}]`, `["checkout","secrets"]`, trust, ownerID, at, at, at)
		}
		insertRunner("consent-owner-runner", "ownerOnly", owner)
		mine := in
		mine.Execution = "mine"
		if _, err := Enqueue(ctx, db, mine); err == nil {
			t.Fatal("requester used the owner's personal runner")
		}
		insertRunner("consent-asker-runner", "ownerOnly", asker)
		exec(`INSERT INTO "ag_secrets" ("id","scope","scope_id","name","value_encrypted","created_at","updated_at","team_runners_only") VALUES ('consent-secret','agent',?,'CONSENT_TEST','fixture',?,?,TRUE)`, in.AgentID, at, at)
		if code, body := call(http.MethodPost, "/"+expiring+"/runAsMe", asker, false); code < 400 || obj(body["error"])["reason"] != "NO_RUNNER_AVAILABLE" {
			t.Fatal("requester used a personal runner for team-only variables")
		}

		now := time.Now().UTC()
		exec(`UPDATE "ag_run_requests" SET "expires_at"=? WHERE "id"=?`, database.UTCDateTime(timestamp(now.Add(-time.Minute))), expiring)
		if enqueue(in) == expiring {
			t.Fatal("a due request was reused")
		}
		changes := make(chan string, 4)
		h.Inbox = inapp.NewStore(db, func(ctx context.Context, userID string, _ inapp.ChangeEvent) error {
			var status string
			if err := db.QueryRowContext(ctx, `SELECT "status" FROM "ag_run_requests" WHERE "id"=?`, expiring).Scan(&status); err != nil {
				return err
			}
			if status != "expired" {
				t.Error("inbox change published before request expiry committed")
			}
			changes <- userID
			return nil
		})
		exec(`ALTER TABLE "notification_in_app_items" ADD CONSTRAINT consent_notice_failure CHECK ("kind" <> 'run_request_expired')`)
		if err := expireRunRequests(ctx, h, now); err == nil || row(`"ag_run_requests"`, expiring)["status"] != "pending" {
			t.Fatal("failed inbox insert did not roll back expiry")
		}
		exec(`ALTER TABLE "notification_in_app_items" DROP CONSTRAINT consent_notice_failure`)
		expired := make(chan error, 2)
		for range 2 {
			go func() { expired <- expireRunRequests(ctx, h, now) }()
		}
		for range 2 {
			if err := <-expired; err != nil {
				t.Fatal(err)
			}
		}
		if len(changes) != 1 || <-changes != asker {
			t.Fatal("expiry should publish exactly one event for the requester")
		}
		items, err := h.Inbox.List(ctx, asker, inapp.ListOptions{Limit: 10})
		if err != nil || len(items) != 1 || items[0].Kind != "run_request_expired" || items[0].SourceID != expiring {
			t.Fatal("expiry should create one durable requester inbox item", err)
		}
		insertRunner("consent-team-runner", "team", other)
		if code, body := call(http.MethodPost, "/"+expiring+"/runAsMe", asker, false); code != http.StatusOK {
			t.Fatal("requester could not run expired work with an eligible runner", code, obj(body["error"])["reason"])
		} else {
			result := obj(body["data"])
			if obj(result["request"])["status"] != "expired" || row(`"ag_runs"`, text(obj(result["run"])["runId"]))["actor_user_id"] != asker {
				t.Fatal("expired request did not run as the requester")
			}
		}
		if code, _ := call(http.MethodPost, "/"+expiring+"/runAsMe", asker, false); code < 400 {
			t.Fatal("expired work could be run twice")
		}
		if run := row(`"ag_runs"`, enqueue(mine)); run["actor_user_id"] != asker || run["confirmed_by_user_id"] != nil {
			t.Fatal("explicit requester execution was attributed to the responsible user")
		}
		reject := in
		reject.SubjectID = "rejected-subject"
		if code, body := call(http.MethodPost, "/"+enqueue(reject)+"/reject", owner, false); code != http.StatusOK || obj(body["data"])["status"] != "rejected" {
			t.Fatal("responsible user could not reject a pending request")
		}
		withdraw := in
		withdraw.SubjectID = "withdrawn-subject"
		if code, body := call(http.MethodPost, "/"+enqueue(withdraw)+"/withdraw", asker, false); code != http.StatusOK || obj(body["data"])["status"] != "withdrawn" {
			t.Fatal("requester could not withdraw a pending request")
		}
	})
}
