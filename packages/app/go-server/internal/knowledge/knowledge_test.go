package knowledge

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/drive"
	"nocobase.local/server/internal/migration"
	"nocobase.local/server/internal/stockdb"
	"nocobase.local/server/internal/stockmysql"
)

type fixtureSpaceAccess struct{}

func (fixtureSpaceAccess) ResolveSpace(_ context.Context, ref Space) (Space, bool, error) {
	return ref, (ref.Scope == "default" || ref.Scope == "system" || ref.Scope == "global") && ref.ScopeID == "", nil
}

func (fixtureSpaceAccess) SpaceAccess(ctx context.Context, p *authorization.Permissions, _ Space) (Level, error) {
	if p.IsUnrestricted() {
		return Manage, nil
	}
	for level := Manage; level >= Read; level-- {
		name := levelNames[level]
		if p.Can(ctx, authorization.ActionAccess("kb.knowledge", name+".all")) || p.Can(ctx, authorization.ActionAccess("kb.knowledge", name+".related")) {
			return level, nil
		}
	}
	return NoAccess, nil
}

func (fixtureSpaceAccess) InheritedSpaces(context.Context, Space) ([]Space, error) {
	return nil, nil
}

func (fixtureSpaceAccess) SpaceTitle(context.Context, Space) (any, error) {
	return "Knowledge", nil
}

func TestKnowledgeLifecycle(t *testing.T) {
	for _, name := range []string{"SQLite", "PostgreSQL"} {
		t.Run(name, func(t *testing.T) { exerciseKnowledge(t, knowledgeDB(t, name == "PostgreSQL")) })
	}
}

func TestMySQLKnowledge(t *testing.T) {
	for _, server := range []struct{ name, env string }{
		{"MySQL", "NOCOBASE_KNOWLEDGE_MYSQL_DSN_FILE"},
		{"MariaDB", "NOCOBASE_KNOWLEDGE_MARIADB_DSN_FILE"},
	} {
		t.Run(server.name, func(t *testing.T) {
			ctx := t.Context()
			path := os.Getenv(server.env)
			if path == "" {
				t.Skipf("%s is unset", server.env)
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			dsn, err := mysql.ParseDSN(strings.TrimSpace(string(raw)))
			if err != nil || dsn.Net != "unix" || dsn.DBName != "nb_knowledge" {
				t.Fatal("expected a private unix socket DSN for nb_knowledge")
			}
			db := openKnowledgeDB(t, config.Database{Name: "local", Connections: map[string]map[string]any{
				"local": {"dialect": "mysql", "socketPath": dsn.Addr, "username": dsn.User, "password": dsn.Passwd, "database": dsn.DBName},
			}})
			if _, err := stockmysql.Install(ctx, db); err != nil {
				t.Fatal(err)
			}
			for _, scenario := range []struct {
				name string
				run  func(*testing.T, *sql.DB)
			}{{"Lifecycle", exerciseKnowledge}, {"StockVectorWorker", exerciseStockVectorWorker}} {
				t.Run(scenario.name, func(t *testing.T) {
					runner := migrateKnowledge(t, db)
					t.Cleanup(func() {
						ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
						defer cancel()
						if result, err := runner.Rollback(ctx, false); err != nil || len(result.RolledBack) != 2 {
							t.Errorf("clean up knowledge migrations: %+v %v", result, err)
						}
					})
					scenario.run(t, db)
				})
			}
		})
	}
}

func TestOracleKnowledge(t *testing.T) {
	root := os.Getenv("NOCOBASE_ORACLE_KNOWLEDGE_TEST_ROOT")
	if root == "" {
		t.Skip("set NOCOBASE_ORACLE_KNOWLEDGE_TEST_ROOT to a disposable, initialized Oracle app root")
	}
	cfg, err := config.Load(config.Options{Root: root, BaseEnv: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	db := openKnowledgeDB(t, cfg.Database)
	if !database.IsOracle(db) {
		t.Fatal("app root did not open an Oracle database")
	}
	for _, scenario := range []struct {
		name string
		run  func(*testing.T, *sql.DB)
	}{
		{"Lifecycle", exerciseKnowledge},
		{"DriveLifecycle", exerciseKnowledgeDrive},
		{"StockWithoutInstance", exerciseStockIndexWithoutConfiguredInstance},
		{"StockVectorWorker", exerciseStockVectorWorker},
		{"IndexJobsRecoverAndDrop", exerciseKnowledgeIndexJobsRecoverAndDrop},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			runner := migrateKnowledge(t, db)
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				if result, err := runner.Rollback(ctx, false); err != nil || len(result.RolledBack) != 2 {
					t.Errorf("clean up knowledge migrations: %+v %v", result, err)
				}
			})
			scenario.run(t, db)
		})
	}
}

func knowledgeDB(t *testing.T, postgres bool) *sql.DB {
	t.Helper()
	ctx := t.Context()
	dbConfig := config.Database{Dialect: "sqlite", Filename: filepath.Join(t.TempDir(), "knowledge.sqlite")}
	if postgres {
		socket := os.Getenv("NOCOBASE_KNOWLEDGE_PG_SOCKET")
		if socket == "" {
			t.Skip("NOCOBASE_KNOWLEDGE_PG_SOCKET is unset")
		}
		admin, err := pgx.Connect(ctx, "host="+socket+" user=nbparity dbname=postgres sslmode=disable")
		if err != nil {
			t.Fatal(err)
		}
		name := "knowledge_test_" + strings.ReplaceAll(newID(), "-", "")
		if _, err := admin.Exec(ctx, "CREATE DATABASE "+name+" TEMPLATE nocobase_reference"); err != nil {
			admin.Close(ctx)
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if _, err := admin.Exec(ctx, "DROP DATABASE "+name); err != nil {
				t.Error(err)
			}
			if err := admin.Close(ctx); err != nil {
				t.Error(err)
			}
		})
		dbConfig = config.Database{Dialect: "postgres", Host: socket, Username: "nbparity", Database: name}
	}
	db := openKnowledgeDB(t, dbConfig)
	if !postgres {
		if _, err := stockdb.Install(ctx, db); err != nil {
			t.Fatal(err)
		}
	}
	migrateKnowledge(t, db)
	return db
}

func openKnowledgeDB(t *testing.T, dbConfig config.Database) *sql.DB {
	t.Helper()
	manager, err := database.NewManager(dbConfig, t.TempDir())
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

func migrateKnowledge(t *testing.T, db *sql.DB) *migration.Runner {
	t.Helper()
	ctx := t.Context()
	runner, err := migration.New(db, migration.Options{Migrations: Migrations(), OnChecksumMismatch: migration.Error})
	if err != nil {
		t.Fatal(err)
	}
	if result, err := runner.Latest(ctx); err != nil || len(result.Executed) != 2 {
		t.Fatalf("install knowledge: %+v %v", result, err)
	}
	if result, err := runner.Rollback(ctx, false); err != nil || len(result.RolledBack) != 2 {
		t.Fatalf("roll back knowledge: %+v %v", result, err)
	}
	if result, err := runner.Latest(ctx); err != nil || len(result.Executed) != 2 {
		t.Fatalf("reinstall knowledge: %+v %v", result, err)
	}
	return runner
}

func knowledgeHost(t *testing.T, db *sql.DB) *host.Host {
	t.Helper()
	ctx := t.Context()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	if database.IsMySQL(db) || database.IsOracle(db) {
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			for _, query := range []string{
				`DELETE FROM "authorization_permission_set_assignments" WHERE "id"='knowledge-owner'`,
				`DELETE FROM "authorization_permission_sets" WHERE "id"='knowledge-root'`,
				`DELETE FROM "user" WHERE "id" IN ('kb-owner','kb-reader')`,
			} {
				if _, err := db.ExecContext(ctx, query); err != nil {
					t.Error(err)
				}
			}
		})
	}
	exec(`INSERT INTO "authorization_permission_sets"("id","key","grants","created_at","updated_at") VALUES ('knowledge-root','knowledge-root','[]',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`)
	for _, id := range []string{"kb-owner", "kb-reader"} {
		exec(`INSERT INTO "user"("id","name","email","kind","created_at","updated_at") VALUES (?,?,?,'person',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, id, id, id+"@example.invalid")
	}
	exec(`INSERT INTO "authorization_permission_set_assignments"("id","subject_type","subject_id","permission_set_key","created_at","updated_at") VALUES ('knowledge-owner','user','kb-owner','knowledge-root',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`)
	authz, err := authorization.NewWithRootSet(db, "knowledge-root")
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{Paths: config.Paths{Storage: t.TempDir()}}
	return &host.Host{DB: db, Authz: authz, Config: cfg, Drive: drive.New(cfg, db), Principal: func(r *http.Request) (authorization.Principal, error) {
		return authorization.Principal{Type: authorization.UserPrincipal, ID: r.Header.Get("X-Actor")}, nil
	}}
}

func exerciseKnowledge(t *testing.T, db *sql.DB) {
	t.Helper()
	h := knowledgeHost(t, db)
	ctx := t.Context()
	mux := http.NewServeMux()
	if err := RegisterWithOptions(mux, h, Options{Access: fixtureSpaceAccess{}}); err != nil {
		t.Fatal(err)
	}
	call := func(method, path, actor, contentType string, body io.Reader, code int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "/api/knowledge"+path, body)
		r.Header.Set("Content-Type", contentType)
		if strings.HasPrefix(actor, "Bearer ") {
			r.Header.Set("Authorization", actor)
			actor = "ticket holder"
		} else {
			r.Header.Set("X-Actor", actor)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != code {
			t.Fatalf("%s %s for %s: got %d, want %d: %s", method, path, actor, w.Code, code, w.Body.String())
		}
		return w
	}
	decoded := func(w *httptest.ResponseRecorder) record {
		t.Helper()
		var value record
		if err := json.Unmarshal(w.Body.Bytes(), &value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	j := func(method, path, actor, body string, code int) record {
		t.Helper()
		return decoded(call(method, path, actor, "application/json", strings.NewReader(body), code))
	}
	data := func(result record) record { t.Helper(); return result["data"].(map[string]any) }
	owner, reader := "kb-owner", "kb-reader"
	folder := str(data(j("POST", "/docs", owner, `{"scope":"default","kind":"folder","title":"Ops"}`, 201))["id"])
	doc := data(j("POST", "/docs", owner, `{"scope":"default","parentId":"`+folder+`","title":"Operations guide","content":"# Deploy safely\n\nA rolling deployment uses rings.\n\n## Recovery\nRun the checksum check."}`, 201))
	id := str(doc["id"])
	if doc["slug"] != "operations-guide" || integer(doc["version"]) != 1 || len(doc["breadcrumbs"].([]any)) != 1 {
		t.Fatalf("invalid create result: %+v", doc)
	}
	moved := data(j("POST", "/docs/"+id+"/move", owner, `{"parentId":null}`, 200))
	if moved["parentId"] != nil || len(moved["breadcrumbs"].([]any)) != 0 {
		t.Fatalf("invalid move result: %+v", moved)
	}
	j("POST", "/docs/"+id+"/move", owner, `{"parentId":"`+folder+`"}`, 200)
	j("GET", "/docs/"+id, reader, "", 404)
	j("PUT", "/docs/"+folder+"/permissions", owner, `{"mode":"custom","entries":[{"subject":{"type":"user","id":"kb-reader"},"level":"propose"}]}`, 200)
	index := data(j("GET", "/docs/"+id+"/index", reader, "", 200))
	if index["enabled"] != false || integer(index["total"]) != 2 {
		t.Fatalf("wrong lexical section count: %+v", index)
	}
	results := j("GET", "/search?q=checksum+check&scope=default", reader, "", 200)["data"].([]any)
	if len(results) != 1 {
		t.Fatalf("search returned %+v", results)
	}
	hit := results[0].(map[string]any)
	if hit["anchor"] != "recovery" || hit["docId"] != id || hit["excerpt"] != "## Recovery Run the checksum check." {
		t.Fatalf("unexpected lexical result %+v", hit)
	}
	if found := j("GET", "/search?q=rolling", reader, "", 200)["data"].([]any); len(found) != 1 {
		t.Fatalf("global search: %+v", found)
	}
	if found := j("GET", "/search?q=%25", reader, "", 200)["data"].([]any); len(found) != 0 {
		t.Fatalf("literal wildcard matched: %+v", found)
	}
	j("PATCH", "/docs/"+id, reader, `{"expectedVersion":1,"content":"forbidden"}`, 403)
	proposal := data(j("POST", "/proposals", reader, `{"kind":"update","reason":"Update the command","docId":"`+id+`","content":"# New recovery\n\nUse the recovery script."}`, 201))
	proposalID := str(proposal["id"])
	j("PATCH", "/docs/"+id, owner, `{"expectedVersion":1,"content":"# General\n\nEdited while reviewing."}`, 200)
	stale := j("PATCH", "/docs/"+id, owner, `{"expectedVersion":1,"content":"Obsolete version"}`, 409)["error"].(map[string]any)
	if stale["domain"] != "knowledge" || stale["status"] != "ABORTED" || stale["metadata"].(map[string]any)["currentVersion"] != float64(2) {
		t.Fatalf("unexpected conflict: %+v", stale)
	}
	unchanged := data(j("PATCH", "/docs/"+id, owner, `{"expectedVersion":2,"content":"# General\n\nEdited while reviewing."}`, 200))
	if integer(unchanged["version"]) != 2 {
		t.Fatalf("unchanged version: %+v", unchanged)
	}
	j("POST", "/proposals/"+proposalID+"/accept", owner, `{}`, 409)
	accepted := data(j("POST", "/proposals/"+proposalID+"/accept", owner, `{"confirmStale":true}`, 200))
	if accepted["status"] != "accepted" || integer(accepted["appliedVersion"]) != 3 {
		t.Fatalf("accept: %+v", accepted)
	}
	j("GET", "/docs/"+id+"/versions/1", reader, "", 200)
	versions := j("GET", "/docs/"+id+"/versions?page=2&pageSize=1", reader, "", 200)["data"].([]any)
	if len(versions) != 1 || integer(versions[0].(map[string]any)["version"]) != 2 {
		t.Fatalf("unexpected version page: %+v", versions)
	}
	if found := j("GET", "/search?q=checksum", reader, "", 200)["data"].([]any); len(found) != 0 {
		t.Fatalf("stale version was searchable: %+v", found)
	}
	j("POST", "/docs/"+folder+"/archive", owner, "", 409)
	j("POST", "/docs/"+id+"/archive", owner, "", 200)
	if found := j("GET", "/search?q=recovery", reader, "", 200)["data"].([]any); len(found) != 0 {
		t.Fatalf("archived document was searchable: %+v", found)
	}
	j("POST", "/docs/"+id+"/restore", owner, "", 200)
	j("GET", "/spaces?scope=default", reader, "", 200)
	j("GET", "/subjects?scope=default&q=kb-reader", owner, "", 200)
	j("GET", "/search?q=recovery&explain=true", owner, "", 400)

	uploadFile := func(title, filename, content string) record {
		t.Helper()
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		for key, value := range map[string]string{"scope": "default", "parentId": folder, "title": title} {
			if err := form.WriteField(key, value); err != nil {
				t.Fatal(err)
			}
		}
		part, err := form.CreateFormFile("file", filename)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(part, content); err != nil {
			t.Fatal(err)
		}
		if err := form.Close(); err != nil {
			t.Fatal(err)
		}
		return data(decoded(call("POST", "/docs/upload", owner, form.FormDataContentType(), &body, 200)))
	}
	uploaded := "# Checklist\n\nFermata verifies ingestion.\n\n" + strings.Repeat("Recheck the status before closing the ticket.\n\n", 1500)
	file := uploadFile("Ingested checklist", "checklist.md", uploaded)
	fileID := str(file["id"])
	fileInfo := file["file"].(map[string]any)
	if file["content"] != uploaded || fileInfo["parseStatus"] != "ready" || integer(fileInfo["size"]) != len(uploaded) {
		t.Fatalf("ingestion result: %+v", file)
	}
	if downloaded := call("GET", "/docs/"+fileID+"/file", reader, "", nil, 200).Body.String(); downloaded != uploaded {
		t.Fatalf("downloaded content: %s", downloaded)
	}
	if found := j("GET", "/search?q=fermata", reader, "", 200)["data"].([]any); len(found) != 1 {
		t.Fatalf("ingested file was not searchable: %+v", found)
	}
	broken := uploadFile("Broken archive", "broken.docx", "invalid archive")
	if broken["file"].(map[string]any)["parseStatus"] != "failed" {
		t.Fatalf("invalid archive was parsed: %+v", broken)
	}
	reparsed := data(j("POST", "/docs/"+str(broken["id"])+"/reparse", owner, `{}`, 200))
	if reparsed["file"].(map[string]any)["parseStatus"] != "failed" {
		t.Fatalf("reparse changed invalid archive status: %+v", reparsed)
	}
	permissions, err := h.Authz.Resolve(ctx, authorization.Principal{Type: authorization.UserPrincipal, ID: reader})
	if err != nil {
		t.Fatal(err)
	}
	ticket, err := IssueUploadTicket(ctx, h, Options{Access: fixtureSpaceAccess{}}, permissions, authorization.Principal{}, "", UploadTicketRequest{Kind: "create", Reason: "Record the work", ParentID: folder, Filename: "handoff.txt"})
	if err != nil {
		t.Fatal(err)
	}
	path := "/tickets/" + ticket.ID + "/redeem"
	ticketProposal := data(decoded(call("POST", path, "Bearer "+ticket.Token, "text/plain", strings.NewReader("A persisted handoff."), 200)))
	if ticketProposal["status"] != "pending" || ticketProposal["file"] == nil {
		t.Fatalf("ticket proposal: %+v", ticketProposal)
	}
	call("POST", path, "Bearer "+ticket.Token, "text/plain", strings.NewReader("again"), 401)
	acceptedFile := data(j("POST", "/proposals/"+str(ticketProposal["id"])+"/accept", owner, `{}`, 200))
	if fileDoc := data(j("GET", "/docs/"+str(acceptedFile["docId"]), reader, "", 200)); fileDoc["content"] != "A persisted handoff." {
		t.Fatalf("accepted file proposal: %+v", fileDoc)
	}
	if report, err := newService(h, Options{}).cleanupUploads(ctx, 0); err != nil || report["files"] != 0 {
		t.Fatalf("cleanup removed referenced uploads: %+v %v", report, err)
	}
}

// This backend stores a revisioned projection in the test database. It also
// exercises providers that need the same database connection as Knowledge.
type indexedProjection struct{ db *sql.DB }

func (p indexedProjection) Instances(ctx context.Context) ([]IndexInstance, error) {
	var count int
	err := p.db.QueryRowContext(ctx, `SELECT count(*) FROM kb_indexing_settings`).Scan(&count)
	return []IndexInstance{{Key: "fixture", Name: "Fixture", Type: "projection", Channels: []IndexChannel{{"semantic", "vector"}}, Available: count == 1}}, err
}
func (indexedProjection) EmbeddingModels(context.Context) ([]EmbeddingService, error) {
	return nil, nil
}
func (indexedProjection) Validate(context.Context, IndexConfig) error { return nil }
func (p indexedProjection) Open(ctx context.Context, _ IndexGeneration) (map[string]any, int, error) {
	_, err := p.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS test_projection(generation_id text,doc_id text,revision bigint,chunk_id text,primary key(generation_id,doc_id))`)
	return map[string]any{"table": "test_projection"}, 1, err
}
func (p indexedProjection) Replace(ctx context.Context, g IndexGeneration, doc IndexDocument) error {
	chunkID := ""
	if len(doc.Chunks) > 0 {
		chunkID = doc.Chunks[0].ID
	}
	_, err := p.db.ExecContext(ctx, `INSERT INTO test_projection(generation_id,doc_id,revision,chunk_id) VALUES (?,?,?,?) ON CONFLICT(generation_id,doc_id) DO UPDATE SET revision=excluded.revision,chunk_id=excluded.chunk_id WHERE excluded.revision>=test_projection.revision`, g.ID, doc.ID, doc.Revision, chunkID)
	return err
}
func (p indexedProjection) Drop(ctx context.Context, g IndexGeneration) error {
	_, err := p.db.ExecContext(ctx, `DELETE FROM test_projection WHERE generation_id=?`, g.ID)
	return err
}
func (p indexedProjection) SearchIndex(ctx context.Context, g IndexGeneration, _ []SearchSpace, _ string, limit int) ([]SearchRank, error) {
	rows, err := p.db.QueryContext(ctx, `SELECT chunk_id FROM test_projection WHERE generation_id=? AND chunk_id<>'' LIMIT ?`, g.ID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ranks []SearchRank
	for rows.Next() {
		var chunk string
		if err := rows.Scan(&chunk); err != nil {
			return nil, err
		}
		ranks = append(ranks, SearchRank{chunk, 1})
	}
	return ranks, rows.Err()
}

func TestSemanticIndexPublishesAndFilters(t *testing.T) {
	exerciseSemanticIndex(t, knowledgeDB(t, false))
}

func TestPostgresSemanticIndexPublishesAndFilters(t *testing.T) {
	exerciseSemanticIndex(t, knowledgeDB(t, true))
}

func exerciseSemanticIndex(t *testing.T, db *sql.DB) {
	h := knowledgeHost(t, db)
	provider := indexedProjection{db}
	mux := http.NewServeMux()
	if err := RegisterWithOptions(mux, h, Options{Access: fixtureSpaceAccess{}, Index: provider}); err != nil {
		t.Fatal(err)
	}
	call := func(method, path, body string, status int) any {
		t.Helper()
		r := httptest.NewRequest(method, "/api/knowledge"+path, strings.NewReader(body))
		r.Header.Set("X-Actor", "kb-owner")
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s: got %d, want %d: %s", method, path, w.Code, status, w.Body.String())
		}
		var response record
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		return response["data"]
	}
	doc := call("POST", "/docs", `{"scope":"default","title":"First","content":"# Runbook\n\nA procedural guide."}`, 201).(map[string]any)
	id := str(doc["id"])
	body := `{"requestId":"` + newID() + `","expectedRevision":"0","acknowledgeFullRebuild":true,"config":{"version":1,"key":"fixture","options":{}}}`
	put := call("PUT", "/indexingSettings", body, 200).(map[string]any)
	replay := call("PUT", "/indexingSettings", body, 200).(map[string]any)
	if put["revision"] != "1" || replay["generationId"] != put["generationId"] {
		t.Fatalf("bad indexing receipt: %+v vs %+v", put, replay)
	}
	if found := call("GET", "/search?q=unmatched", "", 200).([]any); len(found) != 0 {
		t.Fatalf("served unpublished generation: %+v", found)
	}
	if count, err := ProcessIndex(t.Context(), h, provider, 20); err != nil || count < 4 {
		t.Fatalf("initial rebuild: processed %d, error %v", count, err)
	}
	if status := call("GET", "/indexingSettings/status", "", 200).(map[string]any); status["availability"] != "ready" {
		t.Fatalf("generation did not publish: %+v", status)
	}
	if found := call("GET", "/search?q=unmatched&explain=true", "", 200).([]any); len(found) != 1 || found[0].(map[string]any)["docId"] != id {
		t.Fatalf("semantic search: %+v", found)
	}
	if database.IsPostgres(db) {
		binding := &Binding{service: newService(h, Options{Access: fixtureSpaceAccess{}, Index: provider})}
		checkState := func(want string) {
			t.Helper()
			req := httptest.NewRequest("GET", "/api/knowledge/indexing?scope=default", nil)
			req.Header.Set("X-Actor", "kb-owner")
			v, _, err := binding.Open(req, "/knowledge/indexing")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := v.Call(t.Context(), "tree", json.RawMessage(`{"scope":"default","scopeId":""}`)); err != nil {
				t.Fatal(err)
			}
			state, err := v.scriptWork(t.Context(), id)
			if err != nil || state == nil || state.(record)["state"] != want {
				t.Fatalf("expected section state %s, error %v", want, err)
			}
			payload, _ := json.Marshal(record{"spaceId": doc["spaceId"], "limit": 2000})
			open, err := v.Call(t.Context(), "unfinished", payload)
			if err != nil || open == nil {
				t.Fatalf("cannot load pending sections: %v", err)
			}
			items := open.([]record)
			if want == "done" {
				if len(items) != 0 {
					t.Fatal("completed section listed")
				}
			} else if len(items) != 1 || items[0]["docId"] != id || items[0]["state"] != want {
				t.Fatalf("wrong unfinished sections for %s", want)
			}
		}
		checkState("done")

		for _, change := range []struct{ sql, want string }{
			{"applied_revision=0", "pending"},
			{"state='failed'", "failed"},
			{"wanted_revision=0", "pending"},
		} {
			if _, err := db.ExecContext(t.Context(), "UPDATE kb_index_work SET "+change.sql+" WHERE doc_id=?", id); err != nil {
				t.Fatal(err)
			}
			checkState(change.want)
		}
		call("POST", "/docs/"+id+"/reindex", "", 200)
		checkState("pending")
		if count, err := ProcessIndex(t.Context(), h, provider, 20); err != nil || count != 1 {
			t.Fatalf("forced rebuild: processed %d, error %v", count, err)
		}
		checkState("done")
	}
	call("POST", "/docs/"+id+"/archive", "", 200)
	if found := call("GET", "/search?q=unmatched", "", 200).([]any); len(found) != 0 {
		t.Fatalf("served archived semantic hit: %+v", found)
	}
	if count, err := ProcessIndex(t.Context(), h, provider, 20); err != nil || count != 1 {
		t.Fatalf("index deletion: processed %d, error %v", count, err)
	}
	var chunk string
	if err := db.QueryRowContext(t.Context(), `SELECT chunk_id FROM test_projection WHERE doc_id=?`, id).Scan(&chunk); err != nil || chunk != "" {
		t.Fatalf("provider did not receive deletion: %q, %v", chunk, err)
	}
}
