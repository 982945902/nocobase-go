package usage

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/stockdb"
)

func TestUsageRoutes(t *testing.T) {
	t.Run("SQLite", func(t *testing.T) {
		db := openDatabase(t, config.Database{Dialect: "sqlite", Filename: ":memory:"})
		if _, err := stockdb.Install(t.Context(), db); err != nil {
			t.Fatal(err)
		}
		verifyUsageRoutes(t, db)
	})
	t.Run("PostgreSQL", func(t *testing.T) {
		dsn := os.Getenv("AGENTS_USAGE_TEST_POSTGRES")
		if dsn == "" {
			t.Skip("AGENTS_USAGE_TEST_POSTGRES is unset")
		}
		pg, err := pgx.ParseConfig(dsn)
		if err != nil {
			t.Fatal("invalid PostgreSQL integration connection settings")
		}
		admin := stdlib.OpenDB(*pg)
		t.Cleanup(func() { _ = admin.Close() })
		name := fmt.Sprintf("agents_usage_%d", time.Now().UnixNano())
		execute(t, admin, "CREATE DATABASE "+name+" TEMPLATE nocobase_reference")
		t.Cleanup(func() {
			if _, err := admin.ExecContext(context.Background(), "DROP DATABASE "+name); err != nil {
				t.Error(err)
			}
		})
		db := openDatabase(t, config.Database{Dialect: "postgres", Database: name, Host: pg.Host,
			Port: int(pg.Port), Username: pg.User, Password: pg.Password})
		verifyUsageRoutes(t, db)
	})
}

func openDatabase(t *testing.T, cfg config.Database) *sql.DB {
	t.Helper()
	manager, err := database.NewManager(cfg, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	db, err := manager.Open(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func execute(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func verifyUsageRoutes(t *testing.T, db *sql.DB) {
	const stamp = "2026-10-01T00:00:00.000Z"
	at := func(text string) any {
		if database.IsPostgres(db) {
			date, err := time.Parse(time.RFC3339, text)
			if err != nil {
				t.Fatal(err)
			}
			return date
		}
		return text
	}
	for _, id := range []string{"usage-owner", "usage-other"} {
		execute(t, db, `INSERT INTO "user"(id,name,email,created_at,updated_at) VALUES(?,?,?,?,?)`, id, id, id+"@example.test", at(stamp), at(stamp))
	}
	execute(t, db, `INSERT INTO authorization_permission_sets(id,key,grants,created_at,updated_at)
		VALUES('usage-root','root','[]',?,?) ON CONFLICT(key) DO NOTHING`, at(stamp), at(stamp))
	execute(t, db, `INSERT INTO authorization_permission_set_assignments(id,subject_type,subject_id,permission_set_key,
		created_at,updated_at) VALUES('usage-owner-root','user','usage-owner','root',?,?)`, at(stamp), at(stamp))
	for _, r := range []struct{ id, kind, subject, actor, owner string }{
		{"usage-r1", "sample", "item", "usage-owner", "usage-owner"},
		{"usage-r2", "conversation", "private", "usage-other", "usage-other"},
		{"usage-r3", "conversation", "shared-run", "usage-other", "usage-owner"},
	} {
		execute(t, db, `INSERT INTO ag_runs(id,agent_id,subject_kind,subject_id,thread_scope,actor_user_id,
			owner_user_id,created_at,updated_at,duration_ms) VALUES(?, 'usage-agent', ?, ?, 'main', ?, ?, ?, ?, 200)`,
			r.id, r.kind, r.subject, r.actor, r.owner, at(stamp), at(stamp))
	}
	for _, usage := range []struct{ id, run, tool, model, stamp, day string }{
		{"usage-01", "usage-r1", "claude", "provider/usage-sonnet[1m]", stamp, "2026-10-01"},
		{"usage-02", "usage-r1", "claude", "usage-unknown", stamp, "2026-10-01"},
		{"usage-03", "usage-r2", "codex", "usage-model", stamp, "2026-10-01"},
		{"usage-04", "usage-r3", "claude", "provider/usage-sonnet[1m]", "2026-10-02T00:00:00Z", "2026-10-02"},
		{"usage-05", "usage-r3", "claude", "provider/usage-sonnet[1m]", "2026-10-01T23:59:59.999Z", "2026-10-01"},
	} {
		execute(t, db, `INSERT INTO ag_run_usage(id,run_id,tool,model,created_at,day,input_tokens,output_tokens,
			cache_read_tokens,cache_write_tokens,reasoning_tokens) VALUES(?,?,?,?,?,?,1000000,200000,100000,20000,4000)`,
			usage.id, usage.run, usage.tool, usage.model, at(usage.stamp), usage.day)
	}
	execute(t, db, `INSERT INTO ag_model_prices(id,tool,model,model_service,input_per_m,output_per_m,cache_read_per_m,
		cache_write_per_m,currency,created_at,updated_at) VALUES
		('usage-price-run','claude','usage-sonnet',NULL,2,3,1,4,'EUR',?,?),
		('usage-price-online','online','usage-model','usage-service',2,3,1,4,'USD',?,?)`,
		at(stamp), at(stamp), at(stamp), at(stamp))
	execute(t, db, `INSERT INTO ag_tool_subscriptions(tool,created_at) SELECT 'codex',?
		WHERE NOT EXISTS(SELECT 1 FROM ag_tool_subscriptions WHERE tool='codex')`, at(stamp))
	for _, source := range []string{"usage-utility", "agents.online:usage-legacy"} {
		execute(t, db, `INSERT INTO ag_model_usage(id,purpose,source,model_service,model,created_at,day,
			input_tokens,output_tokens,cache_read_tokens,cache_write_tokens,units)
			VALUES(?, 'text', ?, 'usage-service', 'usage-model', ?, '2026-10-01', 1000000, 200000, 100000, 20000, 1)`,
			source, source, at(stamp))
	}
	az := authorization.New(db)
	if err := az.Register(authorization.ActionAccess("agents.prices", "read"), authorization.ActionOptions{}); err != nil {
		t.Fatal(err)
	}
	principal := func(r *http.Request) (authorization.Principal, error) {
		return authorization.Principal{Type: authorization.UserPrincipal, ID: r.Header.Get("X-Usage-Test-User")}, nil
	}
	h := &host.Host{DB: db, Authz: az, Principal: principal}
	h.Permissions = h.Person
	mux := http.NewServeMux()
	if err := RegisterWithSubjects(mux, h, map[string]SubjectReporter{"sample": {
		Describe: func(_ context.Context, _ string, _ []string) (map[string]SubjectFacts, error) {
			return map[string]SubjectFacts{"item": {Label: "Sample item", Visible: true, Group: &Group{ID: "sample-group", Name: "Sample group"}}}, nil
		},
	}}); err != nil {
		t.Fatal(err)
	}
	call := func(user, path string, status int, out any) {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.Header.Set("X-Usage-Test-User", user)
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, request)
		if response.Code != status {
			t.Fatalf("%s status %d, want %d: %s", path, response.Code, status, response.Body)
		}
		if out != nil {
			var envelope struct{ Data json.RawMessage }
			if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(envelope.Data, out); err != nil {
				t.Fatal(err)
			}
		}
	}
	const day = "from=2026-10-01&to=2026-10-01"
	personal := "/api/me/agents/usage"
	settings := "/api/settings/agents/usage"
	var report usageReport
	call("usage-owner", personal+"?"+day+"&groupBy=model&series=true", 200, &report)
	if report.Totals.Runs != 2 || report.Totals.Duration != 400 || report.Totals.PricedRuns != 1 ||
		report.Totals.Cost["EUR"] != 5.56 || report.Totals.Input != 3_000_000 || len(report.Daily) != 1 ||
		len(report.Daily[0].Series) != 2 || report.Rows[0].Key != "claude||provider/usage-sonnet[1m]" ||
		!reflect.DeepEqual(report.UnpricedModels, []string{"usage-unknown (claude)"}) {
		t.Fatalf("unexpected personal report: %+v", report)
	}
	call("usage-owner", settings+"?"+day+"&groupBy=subject", 200, &report)
	if report.Totals.Runs != 3 || report.Totals.PricedRuns != 2 || len(report.Rows) != 3 ||
		report.Rows[2].Key != "" || report.Rows[2].Name != nil {
		t.Fatalf("unexpected settings subjects: %+v", report.Rows)
	}
	call("usage-owner", settings+"?to=2026-10-01&subjectKind=conversation&subjectId=private", 200, &report)
	if report.Totals.Runs != 0 || report.From != "2026-10-01" {
		t.Fatalf("private subject exposed: %+v", report)
	}
	call("usage-owner", settings+"?"+day+"&groupBy=group&groupId=sample-group", 200, &report)
	if len(report.Rows) != 1 || report.Rows[0].Key != "sample-group" || report.Totals.Runs != 1 {
		t.Fatalf("unexpected group report: %+v", report)
	}
	var groups []Group
	for _, prefix := range []string{personal, settings} {
		call("usage-owner", prefix+"/groups?"+day, 200, &groups)
		if !reflect.DeepEqual(groups, []Group{{ID: "sample-group", Name: "Sample group"}}) {
			t.Fatalf("unexpected groups: %+v", groups)
		}
	}
	call("usage-owner", personal+"?"+day+"&userId=usage-other&agentType=runner&agentId=usage-agent&groupBy=person", 200, &report)
	if len(report.Rows) != 1 || report.Rows[0].Key != "usage-other" || report.Rows[0].Name == nil ||
		*report.Rows[0].Name != "usage-other" || report.Totals.Runs != 1 || len(report.Daily[0].Series) != 0 {
		t.Fatalf("unexpected filtered actor report: %+v", report)
	}
	call("usage-owner", personal+"?to=2026-10-02&subjectKind=sample&subjectId=item&groupBy=day", 200, &report)
	if report.From != "2026-10-01" || len(report.Rows) != 1 || report.Daily[0].Day != "2026-10-01" {
		t.Fatalf("unexpected lifetime report: %+v", report)
	}
	call("usage-other", settings+"?"+day, 403, nil)
	var models modelReport
	call("usage-owner", personal+"/models?"+day, 200, &models)
	if len(models.Daily)+len(models.Rows)+len(models.LegacyChat) != 0 {
		t.Fatalf("models exposed in personal report: %+v", models)
	}
	call("usage-owner", settings+"/models?from=2026-10-01&to=2026-10-02", 200, &models)
	if len(models.Daily) != 2 || len(models.Rows) != 1 || len(models.LegacyChat) != 1 ||
		models.Daily[0].Calls != 1 || models.Daily[0].Cost["USD"] != 2.54 || models.Daily[1].Calls != 0 {
		t.Fatalf("unexpected model report: %+v", models)
	}
	call("usage-owner", personal+"?from=2026-02-30", 400, nil)
	call("usage-owner", personal+"?subjectKind=sample", 400, nil)
	call("usage-owner", personal+"?series=unexpected", 400, nil)
	call("usage-owner", personal+"?from="+url.QueryEscape("2026-10-01T00:00:00+08:00"), 400, nil)
	call("usage-owner", personal+"?from=2025-01-01&to=2026-01-02", 400, nil)

	estimated, err := EstimateCosts(t.Context(), db, []TokenBucket{
		{Tool: "claude", Model: sql.NullString{String: "provider/usage-sonnet[1m]", Valid: true},
			InputTokens: 1_000_000, OutputTokens: 200_000, CacheReadTokens: 100_000, CacheWriteTokens: 20_000},
		{Tool: "codex", Model: sql.NullString{String: "usage-model", Valid: true}, InputTokens: 1_000_000},
	})
	if err != nil || !reflect.DeepEqual(estimated, map[string]float64{"EUR": 2.78, "USD": 0}) {
		t.Fatalf("unexpected estimate: %v, %v", estimated, err)
	}
}

func TestDefaultRangeUsesUTCDay(t *testing.T) {
	now := time.Date(2026, 10, 2, 7, 0, 0, 0, time.FixedZone("UTC+8", 8*3600))
	rangeQuery, err := parseQuery(url.Values{}, true, now)
	if err != nil || rangeQuery.start.Format(dayLayout) != "2026-09-02" || rangeQuery.end.Format(dayLayout) != "2026-10-02" {
		t.Fatalf("unexpected UTC range: %+v, %v", rangeQuery, err)
	}
}
