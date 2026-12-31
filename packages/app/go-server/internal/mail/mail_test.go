package mail

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/jobs"
	"nocobase.local/server/internal/mailtransport"
	"nocobase.local/server/internal/migration"
	"nocobase.local/server/internal/stockdb"
	"nocobase.local/server/internal/stockmysql"
	"nocobase.local/server/internal/stockpg"
	"nocobase.local/server/internal/stockseeds"
)

func mailTestDB(t *testing.T, backend string) *sql.DB {
	t.Helper()
	ctx := t.Context()
	storage := t.TempDir()
	cfg := config.Database{Dialect: "sqlite", Filename: filepath.Join(storage, "mail.sqlite")}
	if backend == "oracle" {
		root := os.Getenv("NOCOBASE_ORACLE_MAIL_TEST_ROOT")
		if root == "" {
			t.Skip("requires a dedicated Oracle mail schema")
		}
		app, err := config.Load(config.Options{Root: root})
		if err != nil {
			t.Fatal(err)
		}
		cfg = app.Database
	}
	if backend == "mysql" {
		path := os.Getenv("NOCOBASE_MYSQL_MAIL_DSN_FILE")
		if path == "" {
			t.Skip("requires a dedicated MySQL or MariaDB nb_mail schema")
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal("read private mail fixture connection")
		}
		dsn, err := mysql.ParseDSN(strings.TrimSpace(string(data)))
		if err != nil || dsn.Net != "unix" || dsn.DBName != "nb_mail" {
			t.Fatal("expected a local Unix socket and the dedicated nb_mail schema")
		}
		cfg = config.Database{Name: "mail", Connections: map[string]map[string]any{
			"mail": {"dialect": "mysql", "socketPath": dsn.Addr, "username": dsn.User, "password": dsn.Passwd, "database": dsn.DBName},
		}}
	}
	if backend == "postgres" {
		pgHost := os.Getenv("NB_DATABASE_TEST_PG_HOST")
		if pgHost == "" {
			t.Skip("requires isolated PostgreSQL")
		}
		cfg = config.Database{Dialect: "postgres", Host: pgHost, Username: os.Getenv("NB_DATABASE_TEST_PG_USERNAME"), Database: "postgres"}
		ctl, err := database.NewManager(cfg, storage)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ctl.Close() })
		sqlctl, err := ctl.Open(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		cfg.Database = "nb_mail_test_" + strings.ReplaceAll(newID(), "-", "")
		template := os.Getenv("NB_DATABASE_TEST_PG_TEMPLATE")
		if template == "" {
			template = "nocobase_reference"
		}
		quotedTemplate := `"` + strings.ReplaceAll(template, `"`, `""`) + `"`
		if _, err := sqlctl.ExecContext(ctx, "CREATE DATABASE "+cfg.Database+" TEMPLATE "+quotedTemplate); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			dropCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if _, err := sqlctl.ExecContext(dropCtx, "DROP DATABASE "+cfg.Database); err != nil {
				t.Error(err)
			}
		})
	}
	manager, err := database.NewManager(cfg, storage)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	db, err := manager.Open(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	switch backend {
	case "mysql":
		_, err = stockmysql.Install(ctx, db)
	case "postgres":
		_, err = stockpg.Install(ctx, db)
	case "oracle":
		// The dedicated fixture is installed and seeded before testing.
		var schema string
		if err := db.QueryRowContext(ctx, `SELECT SYS_CONTEXT('USERENV','CURRENT_SCHEMA') FROM dual`).Scan(&schema); err != nil || schema != "NB_MAIL" {
			t.Fatal("expected the dedicated Oracle NB_MAIL schema")
		}
	default:
		_, err = stockdb.Install(ctx, db)
	}
	if err != nil {
		t.Fatal(err)
	}
	if backend == "mysql" {
		app, err := config.Load(config.Options{Root: storage, BaseEnv: map[string]string{}})
		if err != nil {
			t.Fatal(err)
		}
		app.InitialAdmin = config.InitialAdmin{Username: "mail_fixture_admin", Password: "mail-fixture-password"}
		seeds, err := migration.New(db, migration.Options{Seeds: stockseeds.Seeds(app)})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := seeds.Seed(ctx, migration.SeedOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	return db
}
func execMail(t *testing.T, c sqlWriter, q string, args ...any) {
	t.Helper()
	if _, err := c.ExecContext(t.Context(), q, args...); err != nil {
		t.Fatal(err)
	}
}
func migrateMail(t *testing.T, db *sql.DB) *migration.Runner {
	t.Helper()
	runner, err := migration.New(db, migration.Options{Migrations: Migrations()})
	if err != nil {
		t.Fatal(err)
	}
	return runner
}
func TestMailMigrations(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres", "mysql", "oracle"} {
		t.Run(backend, func(t *testing.T) {
			db := mailTestDB(t, backend)
			ctx := t.Context()
			runner := migrateMail(t, db)
			conn := wrapMailConn(db, backend == "oracle")
			migrations := Migrations()
			if backend == "oracle" {
				for {
					result, err := runner.Rollback(ctx, true)
					if len(result.Records) == 0 || !slices.ContainsFunc(migrations, func(task migration.Migration) bool { return task.Name == result.Records[0].Name }) {
						break
					}
					if err != nil {
						t.Fatal(err)
					}
					if _, err := runner.Rollback(ctx, false); err != nil {
						t.Fatal(err)
					}
				}
			}
			first, err := runner.UpTo(ctx, migrations[0].Name)
			if err != nil || len(first.Executed) != 1 {
				t.Fatalf("first mail migration: %+v %v", first, err)
			}
			id, account, created := newID(), newID(), now()
			grantID := newID()
			legacyGrant := `[{"resource":{"type":"mail","id":"mail.management"},"actions":[{"action":"view"}]}]`
			execMail(t, conn, `INSERT INTO authorization_permission_sets ("id","key","title","grants","created_at","updated_at") VALUES (?,?,'Legacy mail grant',?,?,?)`, grantID, "mail-legacy-fixture", legacyGrant, created, created)
			t.Cleanup(func() {
				if _, err := conn.ExecContext(context.Background(), `DELETE FROM authorization_permission_sets WHERE id=?`, grantID); err != nil {
					t.Error(err)
				}
			})
			loc := encodeLocation(obj{"provider_folder_id": "INBOX", "uid_validity": "1", "uid": 8})
			execMail(t, conn, `INSERT INTO mail_accounts (id,user_id,provider_type,provider_name,address,credential_reference,status,scopes,created_at,updated_at) VALUES (?,?,?,?,?,?,'active','[]',?,?)`, account, "owner", "imap-smtp", "sandbox", "reader@example.test", "fixture", created, created)
			execMail(t, conn, `INSERT INTO mail_folders (id,account_id,provider_folder_id,type,name,kind) VALUES (?,?,?,'custom','Inbox','folder')`, newID(), account, "INBOX")
			execMail(t, conn, `INSERT INTO mail_messages (id,account_id,provider_message_id,internet_message_id,sender,recipients,reply_to,"references",subject,attachments,sort_at,created_at,updated_at) VALUES (?,?,?,?,?,?, '[]','[]',?,'[]',?,?,?)`, id, account, loc, "<legacy@example.test>", `{"address":"Sender@Example.test"}`, `{"to":[{"address":"Reader@example.test"}],"bcc":[{"address":"hidden@example.test"}]}`, "legacy", created, created, created)
			execMail(t, conn, `INSERT INTO mail_message_folders (account_id,message_id,provider_folder_id) VALUES (?,?,?)`, account, id, "INBOX")
			run, err := runner.Latest(ctx)
			if err != nil || len(run.Executed) != 11 {
				t.Fatalf("mail migrations: %+v %v", run, err)
			}
			row, err := readOne(ctx, conn, `SELECT m.provider_conversation_id,m.imap_id_source,l.uid,f.type FROM mail_messages m JOIN mail_message_imap_locations l ON l.message_id=m.id JOIN mail_folders f ON f.account_id=m.account_id WHERE m.id=?`, id)
			if err != nil || row == nil || row["provider_conversation_id"] != conversationID("<legacy@example.test>") || row["imap_id_source"] != "locator" || row["type"] != "inbox" || number(row["uid"]) != 8 {
				t.Fatalf("mail backfill: %#v %v", row, err)
			}
			participants, err := readRows(ctx, conn, `SELECT address,role FROM mail_message_participants WHERE message_id=? ORDER BY role`, id)
			if err != nil || len(participants) != 2 || participants[0]["address"] != "sender@example.test" || participants[1]["role"] != "to" {
				t.Fatalf("mail participants: %#v %v", participants, err)
			}
			// Replaying a provider location must leave it valid and bound to its original message.
			location := locator{Folder: "INBOX", UIDValidity: "1", UID: 8}
			for range 2 {
				if err := insertLocation(ctx, conn, database.IsMySQL(db), account, id, location, true, false, nil, created, created, true); err != nil {
					t.Fatal(err)
				}
			}
			otherID := newID()
			execMail(t, conn, `INSERT INTO mail_messages (id,account_id,provider_message_id,recipients,reply_to,"references",subject,attachments,sort_at,created_at,updated_at) VALUES (?,?,?,'{}','[]','[]','other','[]',?,?,?)`, otherID, account, "other", created, created, created)
			if err := insertLocation(ctx, conn, database.IsMySQL(db), account, otherID, location, false, true, nil, created, created, true); err == nil || !strings.Contains(err.Error(), "different message") {
				t.Fatalf("IMAP location changed owners: %v", err)
			}
			stored, err := readOne(ctx, conn, `SELECT message_id,"read",starred FROM mail_message_imap_locations WHERE account_id=? AND uid=?`, account, location.UID)
			if err != nil || stored["message_id"] != id || !boolean(stored["read"]) || boolean(stored["starred"]) {
				t.Fatalf("IMAP replay did not preserve the location: %#v %v", stored, err)
			}
			grant, err := readOne(ctx, conn, `SELECT grants FROM authorization_permission_sets WHERE id=?`, grantID)
			if err != nil || !strings.Contains(text(grant["grants"]), "mail.team") {
				t.Fatalf("mail grant migration: %#v %v", grant, err)
			}
			if _, err := runner.Rollback(ctx, false); err == nil || !strings.Contains(err.Error(), "contains data") {
				t.Fatalf("unsafe rollback was accepted: %v", err)
			}
			execMail(t, conn, `UPDATE mail_accounts SET status='removing' WHERE id=?`, account)
			execMail(t, conn, `INSERT INTO mail_account_removals (account_id,available_at) VALUES (?,?)`, account, now())
			s := &service{Host: &host.Host{DB: db}, mysql: database.IsMySQL(db), oracle: database.IsOracle(db), sql: wrapMailConn(db, database.IsOracle(db))}
			if _, err := s.removeAccounts(ctx); err != nil {
				t.Fatal(err)
			}
			// A failed rollback can revert later tasks before it encounters the data guard.
			for range 2 {
				if _, err := runner.Rollback(ctx, false); err != nil {
					t.Fatal(err)
				}
			}
			grant, err = readOne(ctx, conn, `SELECT grants FROM authorization_permission_sets WHERE id=?`, grantID)
			if err != nil || encode(jsonValue(grant["grants"], nil)) != encode(jsonValue(legacyGrant, nil)) {
				t.Fatalf("mail grant rollback: %#v %v", grant, err)
			}
			var count int
			if err := conn.QueryRowContext(ctx, `SELECT count(*) FROM __nocobase_collection_metadata WHERE name LIKE 'mail%'`).Scan(&count); err != nil || count != 0 {
				t.Fatalf("stale mail metadata: %d %v", count, err)
			}
		})
	}
}

func cleanMailRouteFixture(ctx context.Context, db *sql.DB) error {
	for _, statement := range []string{
		`UPDATE mail_accounts SET status='removing' WHERE user_id='mail-owner' AND provider_name='sandbox'`,
		`INSERT INTO mail_account_removals (account_id,available_at) SELECT id,UTC_TIMESTAMP(3) FROM mail_accounts WHERE user_id='mail-owner' AND provider_name='sandbox' ON DUPLICATE KEY UPDATE available_at=VALUES(available_at)`,
		`DELETE FROM mail_authorization_states WHERE user_id='mail-owner' AND provider_name='fixture-gmail'`,
		`DELETE FROM mail_outbound_attachments WHERE user_id='mail-owner'`,
		`DELETE FROM mail_labels WHERE owner_id='mail-owner'`,
		`DELETE FROM mail_templates WHERE owner_id='mail-owner'`,
		`DELETE FROM config_entries WHERE path IN ('mail.syncBatchSize','mail.providers.fixture-gmail') OR path LIKE 'mail.providers.fixture-gmail.%'`,
		`DELETE FROM authorization_permission_set_assignments WHERE subject_type='user' AND subject_id IN ('mail-owner','mail-other')`,
		`DELETE FROM "user" WHERE id IN ('mail-owner','mail-other')`,
	} {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	s := &service{Host: &host.Host{DB: db}, mysql: true, sql: db}
	_, err := s.removeAccounts(ctx)
	return err
}
func cleanOracleMailRoutes(t *testing.T, conn sqlWriter) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, statement := range []string{
		`DELETE FROM mail_outbox WHERE aggregate_id IN (SELECT id FROM mail_submissions WHERE requested_by='mail-owner') OR aggregate_id IN (SELECT id FROM mail_sync_runs WHERE account_id IN (SELECT id FROM mail_accounts WHERE user_id='mail-owner')) OR aggregate_id IN (SELECT id FROM mail_accounts WHERE user_id='mail-owner')`,
		`DELETE FROM mail_account_removals WHERE account_id IN (SELECT id FROM mail_accounts WHERE user_id='mail-owner')`,
		`DELETE FROM mail_signatures WHERE account_id IN (SELECT id FROM mail_accounts WHERE user_id='mail-owner')`,
		`DELETE FROM mail_message_folders WHERE account_id IN (SELECT id FROM mail_accounts WHERE user_id='mail-owner')`,
		`DELETE FROM mail_credentials WHERE reference IN (SELECT credential_reference FROM mail_accounts WHERE user_id='mail-owner' UNION ALL SELECT verifier_credential_reference FROM mail_authorization_states WHERE user_id='mail-owner')`,
		`DELETE FROM mail_accounts WHERE user_id='mail-owner'`,
		`DELETE FROM mail_authorization_states WHERE user_id='mail-owner'`,
		`DELETE FROM mail_outbound_attachments WHERE user_id='mail-owner'`,
		`DELETE FROM mail_labels WHERE owner_id='mail-owner'`,
		`DELETE FROM mail_templates WHERE owner_id='mail-owner'`,
		`DELETE FROM "config_entries" WHERE "path" IN ('mail.syncBatchSize','mail.providers.fixture-gmail') OR "path" LIKE 'mail.providers.fixture-gmail.%'`,
		`DELETE FROM "authorization_permission_set_assignments" WHERE "subject_type"='user' AND "subject_id" IN ('mail-owner','mail-other')`,
		`DELETE FROM "authorization_permission_sets" WHERE "key"='mail-fixture-reader'`,
		`DELETE FROM "user" WHERE "id" IN ('mail-owner','mail-other')`,
	} {
		if _, err := conn.ExecContext(ctx, statement); err != nil {
			t.Error(err)
		}
	}
}

func verifyOracleMailStartup(t *testing.T, s *service) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	queue, err := jobs.NewService(s.Config)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		s.Jobs = nil
		if err := queue.Shutdown(); err != nil {
			t.Error(err)
		}
	}()
	s.Jobs = queue
	// This dead outbox record can be processed locally by the production workers.
	id, stamp := newID(), now()
	execMail(t, s.sql, `INSERT INTO mail_outbox (id,type,aggregate_id,deduplication_key,payload,status,attempts,available_at,created_at) VALUES (?,'sendScheduledMail',?,?,'{}','pending',10,?,?)`, id, id, id, stamp, stamp)
	defer s.sql.ExecContext(context.Background(), `DELETE FROM mail_outbox WHERE id=?`, id)
	execMail(t, s.sql, `INSERT INTO mail_credentials (reference,value,purpose,expires_at,created_at,updated_at) VALUES (?,?,'authorization',?,?,?)`, id, "expired fixture", future(-time.Hour), stamp, stamp)
	defer s.sql.ExecContext(context.Background(), `DELETE FROM mail_credentials WHERE reference=?`, id)
	start, err := PrepareIMAPIdle(ctx, s.Host)
	if err != nil {
		t.Fatal(err)
	}
	stop, err := start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		row, err := readOne(ctx, s.sql, `SELECT status FROM mail_outbox WHERE id=? AND NOT EXISTS (SELECT 1 FROM mail_credentials WHERE reference=?)`, id, id)
		if err != nil {
			t.Fatal(err)
		}
		if row["status"] == "dead" {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal("mail startup did not process the exhausted outbox retry and expired credential")
		case <-ticker.C:
		}
	}
}

func TestMailRoutesQueueWithoutDelivery(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres", "mysql", "oracle"} {
		t.Run(backend, func(t *testing.T) {
			db := mailTestDB(t, backend)
			ctx := t.Context()
			conn := wrapMailConn(db, backend == "oracle")
			runner := migrateMail(t, db)
			if _, err := runner.Latest(ctx); err != nil {
				t.Fatal(err)
			}
			if backend == "mysql" {
				if err := cleanMailRouteFixture(ctx, db); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
					defer cancel()
					if err := cleanMailRouteFixture(cleanup, db); err != nil {
						t.Error(err)
						return
					}
					if _, err := runner.Rollback(cleanup, false); err != nil {
						t.Error(err)
					}
				})
			}
			stamp := now()
			if backend != "mysql" && backend != "oracle" {
				execMail(t, conn, `INSERT INTO authorization_permission_sets ("id","key","title","grants","created_at","updated_at") VALUES ('mail-test-root','root','Root','[]',?,?) ON CONFLICT DO NOTHING`, stamp, stamp)
			}
			if backend == "oracle" {
				cleanOracleMailRoutes(t, conn)
				t.Cleanup(func() { cleanOracleMailRoutes(t, conn) })
			}
			for _, actor := range []string{"mail-owner", "mail-other"} {
				execMail(t, conn, `INSERT INTO "user" ("id","name","email","created_at","updated_at") VALUES (?,?,?,?,?)`, actor, actor, actor+"@example.test", stamp, stamp)
				role := "root"
				if backend == "oracle" && actor == "mail-other" {
					role = "mail-fixture-reader"
					grants := `[{"resource":{"type":"resource","id":"mail.workspace"},"actions":[{"action":"use"}]},{"resource":{"type":"resource","id":"mail.team"},"actions":[{"action":"view"}]}]`
					execMail(t, conn, `INSERT INTO authorization_permission_sets ("id","key","title","grants","created_at","updated_at") VALUES (?,?,'Mail fixture reader',?,?,?)`, newID(), role, grants, stamp, stamp)
				}
				execMail(t, conn, `INSERT INTO "authorization_permission_set_assignments" ("id","subject_type","subject_id","permission_set_key","created_at","updated_at") VALUES (?,'user',?,?,?,?)`, newID(), actor, role, stamp, stamp)
			}
			authorizer := authorization.New(db)
			cfg, err := config.Load(config.Options{Root: t.TempDir(), BaseEnv: map[string]string{}})
			if err != nil {
				t.Fatal(err)
			}
			cfg.SecretKeys = []config.SecretKey{{Version: 1, Key: strings.Repeat("fixture-key-", 4)}}
			h := &host.Host{DB: db, Config: cfg, Authz: authorizer, Principal: func(r *http.Request) (authorization.Principal, error) {
				return authorization.Principal{Type: authorization.UserPrincipal, ID: r.Header.Get("X-Test-Actor")}, nil
			}}
			mux := http.NewServeMux()
			if err := Register(mux, h); err != nil {
				t.Fatal(err)
			}
			dbMail, err := newService(h)
			if err != nil {
				t.Fatal(err)
			}
			if backend == "oracle" {
				verifyOracleMailStartup(t, dbMail)
			}
			created, err := dbMail.createAccount(ctx, "mail-owner", "imap-smtp", "sandbox", "reader@example.test", "", "", mailtransport.Credential{Username: "reader@example.test", Password: "fixture"}, string(stamp), nil)
			if err != nil {
				t.Fatal(err)
			}
			account := text(created["id"])
			identity, err := readOne(ctx, conn, `SELECT id FROM mail_identities WHERE account_id=?`, account)
			if err != nil {
				t.Fatal(err)
			}
			incoming := mailtransport.Message{ProviderMessageID: "fixture-incoming", Subject: "A visible message", From: &mailtransport.Address{Address: "sender@example.test"}, To: []mailtransport.Address{{Address: "reader@example.test"}}, Text: "local content", ReceivedAt: string(stamp)}
			if err := dbMail.atomic(ctx, func(tx sqlWriter) error { return dbMail.upsertMessage(ctx, tx, created, incoming, "") }); err != nil {
				t.Fatal(err)
			}
			call := func(actor, method, path, body string, code int) obj {
				t.Helper()
				r := httptest.NewRequest(method, path, strings.NewReader(body))
				r.Header.Set("X-Test-Actor", actor)
				recorder := httptest.NewRecorder()
				mux.ServeHTTP(recorder, r)
				if recorder.Code != code {
					t.Fatalf("%s %s: status=%d want=%d %s", method, path, recorder.Code, code, recorder.Body.String())
				}
				if code == 204 {
					return nil
				}
				var decoded obj
				if err := json.Unmarshal(recorder.Body.Bytes(), &decoded); err != nil {
					t.Fatal(err)
				}
				return decoded
			}
			data := call("mail-owner", "GET", "/api/me/mail/accounts", "", 200)["data"].([]any)
			if len(data) != 1 || object(data[0])["credentialReference"] != nil {
				t.Fatalf("account projection=%#v", data)
			}
			if records := call("mail-other", "GET", "/api/mail/messages", "", 200)["data"].([]any); len(records) != 0 {
				t.Fatalf("mail ownership leak: %#v", records)
			}
			if records := call("mail-owner", "GET", "/api/mail/messages?participant=sender%40example.test", "", 200)["data"].([]any); len(records) != 1 || object(records[0])["text"] != nil {
				t.Fatalf("mail summary projection=%#v", records)
			}
			conversations := call("mail-owner", "GET", "/api/mail/conversations?unread=true", "", 200)["data"].([]any)
			if len(conversations) != 1 {
				t.Fatalf("unread conversations=%#v", conversations)
			}
			label := object(call("mail-owner", "POST", "/api/me/mail/labels", `{"name":"Follow up","color":"amber"}`, 201)["data"])
			call("mail-owner", "POST", "/api/me/mail/labels", `{"name":"Follow up"}`, 409)
			call("mail-other", "DELETE", "/api/me/mail/labels/"+text(label["id"]), "", 404)
			messages := call("mail-owner", "GET", "/api/mail/messages", "", 200)["data"].([]any)
			messagePath := "/api/mail/accounts/" + account + "/messages/" + text(object(messages[0])["id"])
			if backend == "oracle" {
				note := strings.Repeat("n", 4500)
				call("mail-other", "PATCH", messagePath, encode(obj{"note": note}), 404)
				if patched := object(call("mail-owner", "PATCH", messagePath, encode(obj{"note": note}), 200)["data"]); patched["note"] != note {
					t.Fatal("authorized note did not round trip through Oracle CLOB storage")
				}
				if teamMessages := call("mail-other", "GET", "/api/mail/management/messages", "", 200)["data"].([]any); len(teamMessages) != 1 {
					t.Fatalf("team reader could not see the managed message: %#v", teamMessages)
				}
				batch := encode(obj{"action": "markRead", "items": []obj{{"accountId": account, "messageId": object(messages[0])["id"]}}})
				call("mail-other", "POST", "/api/mail/management/messages/batchApply", batch, 403)
				call("mail-other", "GET", "/api/mail/settings/accounts", "", 403)
				call("mail-other", "PATCH", "/api/mail/settings/runtime", `{}`, 403)
				call("mail-owner", "GET", "/api/mail/settings/accounts", "", 200)
				call("mail-owner", "GET", "/api/mail/settings/syncRuns", "", 200)
			}
			labelAction := encode(obj{"addLabelIds": []any{label["id"], label["id"]}})
			call("mail-owner", "POST", messagePath+"/modifyLabels", labelAction, 200)
			signatures := "/api/me/mail/accounts/" + account + "/signatures"
			signature := object(call("mail-owner", "POST", signatures, `{"name":"Work","text":"Regards","isDefault":true}`, 201)["data"])
			call("mail-owner", "PATCH", signatures+"/"+text(signature["id"]), `{"text":"Thanks"}`, 200)
			call("mail-owner", "POST", "/api/me/mail/templates", `{"name":"Welcome","subject":"Hello","text":"Welcome"}`, 201)
			var uploadBody bytes.Buffer
			upload := multipart.NewWriter(&uploadBody)
			part, err := upload.CreateFormFile("file", "fixture.txt")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := part.Write([]byte("attachment fixture")); err != nil {
				t.Fatal(err)
			}
			if err := upload.Close(); err != nil {
				t.Fatal(err)
			}
			uploadRequest := httptest.NewRequest(http.MethodPost, "/api/mail/attachments", &uploadBody)
			uploadRequest.Header.Set("Content-Type", upload.FormDataContentType())
			uploadRequest.Header.Set("X-Test-Actor", "mail-owner")
			uploadResponse := httptest.NewRecorder()
			mux.ServeHTTP(uploadResponse, uploadRequest)
			var uploaded obj
			if uploadResponse.Code != 201 || json.Unmarshal(uploadResponse.Body.Bytes(), &uploaded) != nil {
				t.Fatalf("attachment upload: %d %s", uploadResponse.Code, uploadResponse.Body.String())
			}
			attachment := text(object(uploaded["data"])["id"])
			draftBody := obj{"accountId": account, "identityId": identity["id"], "subject": "A draft", "text": "draft body", "idempotencyKey": "draft-one", "draftRevision": 1, "attachmentIds": []string{attachment}}
			draft := object(call("mail-owner", "POST", "/api/mail/messages/saveDraft", encode(draftBody), 200)["data"])
			if backend == "oracle" {
				call("mail-other", "GET", "/api/mail/management/accounts/"+account+"/messages/"+text(draft["id"]), "", 404)
			}
			if draft["subject"] != "A draft" || draft["draft"] != true {
				t.Fatalf("draft=%#v", draft)
			}
			execMail(t, conn, `UPDATE mail_outbound_attachments SET expires_at=? WHERE id=?`, future(-time.Hour), attachment)
			downloadPath := "/api/mail/attachments/" + attachment
			downloadReq := httptest.NewRequest(http.MethodGet, downloadPath, nil)
			downloadReq.Header.Set("X-Test-Actor", "mail-owner")
			downloadResponse := httptest.NewRecorder()
			mux.ServeHTTP(downloadResponse, downloadReq)
			if downloadResponse.Code != 200 || downloadResponse.Body.String() != "attachment fixture" || downloadResponse.Header().Get("X-Content-Type-Options") != "nosniff" {
				t.Fatalf("retained draft attachment: %d %s", downloadResponse.Code, downloadResponse.Body.String())
			}
			call("mail-other", "GET", downloadPath, "", 404)
			submission := obj{"accountId": account, "identityId": identity["id"], "idempotencyKey": "test-receipt", "subject": "secret subject", "text": "queued only", "to": []obj{{"address": "recipient@example.test"}}}
			first := object(call("mail-owner", "POST", "/api/mail/messages/send", encode(submission), 200)["data"])
			again := object(call("mail-owner", "POST", "/api/mail/messages/send", encode(submission), 200)["data"])
			if first["id"] != again["id"] || first["status"] != "pending" {
				t.Fatalf("submission replay: %#v %#v", first, again)
			}
			submission["text"] = "different"
			call("mail-owner", "POST", "/api/mail/messages/send", encode(submission), 409)
			view := object(call("mail-owner", "GET", "/api/mail/settings/submissions", "", 200)["data"].([]any)[0])
			if view["subject"] != nil || view["recipients"] != nil || view["recipientCount"] != float64(1) {
				t.Fatalf("settings leaked a submission: %#v", view)
			}
			call("mail-owner", "POST", "/api/mail/submissions/"+text(first["id"])+"/cancel", "", 200)
			submission["idempotencyKey"], submission["scheduledAt"], submission["subject"] = "schedule-one", future(time.Hour), "Scheduled fixture"
			scheduled := object(call("mail-owner", "POST", "/api/mail/messages/send", encode(submission), 200)["data"])
			feed := call("mail-owner", "GET", "/api/mail/messages?folderId="+localDraftFolder, "", 200)["data"].([]any)
			matched := false
			for _, draft := range feed {
				matched = matched || object(object(draft)["scheduledSend"])["id"] == scheduled["id"]
			}
			if len(feed) != 2 || !matched {
				t.Fatalf("scheduled mail missing from drafts: %#v", feed)
			}
			call("mail-owner", "POST", "/api/mail/submissions/"+text(scheduled["id"])+"/cancel", "", 200)
			bulkInput := obj{"accountId": account, "identityId": identity["id"], "idempotencyKey": "bulk-mail", "subject": "Bulk fixture", "text": "Queued", "attachmentIds": []string{attachment}, "recipients": []obj{{"address": "one@example.test"}, {"address": "two@example.test"}}}
			call("mail-owner", "POST", "/api/mail/messages/sendBulk", encode(bulkInput), 200)
			if bulk := call("mail-owner", "GET", "/api/mail/submissions?bulkOnly=true&groupByBatch=true", "", 200)["data"].([]any); len(bulk) != 2 {
				t.Fatalf("bulk submission batch=%#v", bulk)
			}
			execMail(t, conn, `DELETE FROM mail_messages WHERE id=?`, draft["id"])
			retained, err := dbMail.attachmentRetained(ctx, conn, "mail-owner", attachment)
			if err != nil || !retained {
				t.Fatalf("pending delivery lost its attachment: retained=%v err=%v", retained, err)
			}
			accountPath := "/api/me/mail/accounts/" + account
			execMail(t, conn, `INSERT INTO mail_folders (id,account_id,provider_folder_id,type,name,kind) VALUES (?,?,'INBOX','inbox','Inbox','folder')`, newID(), account)
			selection := `{"syncFolderIds":["INBOX"]}`
			call("mail-owner", "POST", accountPath+"/previewSyncFolders", selection, 200)
			call("mail-owner", "PATCH", accountPath, selection, 200)
			run := object(call("mail-owner", "POST", accountPath+"/sync", `{"mode":"initial"}`, 202)["data"])
			syncPath := "/api/mail/syncRuns/" + text(run["id"])
			if backend == "oracle" {
				adminRun := "/api/mail/settings/syncRuns/" + text(run["id"])
				call("mail-other", "POST", adminRun+"/cancel", "", 403)
				call("mail-owner", "POST", adminRun+"/cancel", "", 200)
			} else {
				call("mail-owner", "POST", syncPath+"/cancel", "", 200)
			}
			call("mail-owner", "POST", syncPath+"/retry", "", 200)
			overview := object(call("mail-owner", "GET", "/api/mail/settings/overview", "", 200)["data"])
			if got := encode(overview["providerTypes"]); got != `[{"label":"IMAP / SMTP","type":"imap-smtp"},{"label":"Gmail","type":"gmail"},{"label":"Microsoft 365","type":"microsoft"}]` {
				t.Fatalf("settings provider options = %s", got)
			}
			revision := text(object(overview["configuration"])["revision"])
			updated := object(call("mail-owner", "PATCH", "/api/mail/settings/runtime", encode(obj{"revision": revision, "syncBatchSize": 25}), 200)["data"])
			if object(updated["syncBatchSize"])["value"] != float64(25) || object(updated["syncBatchSize"])["source"] != "store" {
				t.Fatalf("runtime settings did not take effect: %#v", updated)
			}
			call("mail-owner", "PATCH", "/api/mail/settings/runtime", encode(obj{"revision": revision, "syncBatchSize": 40}), 409)
			overview = object(call("mail-owner", "GET", "/api/mail/settings/overview", "", 200)["data"])
			revision = text(object(overview["configuration"])["revision"])
			provider := obj{"revision": revision, "type": "gmail", "name": "fixture-gmail", "clientId": "fixture-client", "clientSecret": "fixture-oauth-secret"}
			providerData := object(call("mail-owner", "POST", "/api/mail/settings/providers", encode(provider), 201)["data"])
			if object(object(providerData["settings"])["secrets"])["clientSecret"] != true || strings.Contains(encode(providerData), "fixture-oauth-secret") {
				t.Fatalf("provider secret projection: %#v", providerData)
			}
			oauthReq := httptest.NewRequest(http.MethodPost, "/api/me/mail/authorizations", strings.NewReader(encode(obj{"type": "gmail", "name": "fixture-gmail", "initialSyncReceivedAfter": stamp})))
			oauthReq.Header.Set("X-Test-Actor", "mail-owner")
			oauthResponse := httptest.NewRecorder()
			mux.ServeHTTP(oauthResponse, oauthReq)
			var started obj
			if oauthResponse.Code != 201 || json.Unmarshal(oauthResponse.Body.Bytes(), &started) != nil {
				t.Fatalf("OAuth start: %d %s", oauthResponse.Code, oauthResponse.Body.String())
			}
			state := text(object(started["data"])["state"])
			cookies := oauthResponse.Result().Cookies()
			if len(cookies) != 1 || !cookies[0].HttpOnly || cookies[0].Name != bindingCookie(state) {
				t.Fatalf("OAuth browser binding missing: %#v", cookies)
			}
			callback := CallbackPath(cfg) + "?state=" + url.QueryEscape(state) + "&error=access_denied"
			for _, browser := range []struct {
				actor    string
				cookie   *http.Cookie
				consumed bool
			}{{"mail-owner", nil, false}, {"mail-other", cookies[0], false}, {"mail-owner", cookies[0], true}} {
				req := httptest.NewRequest(http.MethodGet, callback, nil)
				req.Header.Set("X-Test-Actor", browser.actor)
				if browser.cookie != nil {
					req.AddCookie(browser.cookie)
				}
				res := httptest.NewRecorder()
				mux.ServeHTTP(res, req)
				row, err := readOne(ctx, conn, `SELECT consumed_at FROM mail_authorization_states WHERE state_hash=?`, hash(state))
				if res.Code != 302 || !strings.Contains(res.Header().Get("Location"), "mailAuthorization=failure") || err != nil || (row["consumed_at"] != nil) != browser.consumed {
					t.Fatalf("OAuth state was consumed by the wrong browser or user: %#v status=%d err=%v", row, res.Code, err)
				}
			}
			overview = object(call("mail-owner", "GET", "/api/mail/settings/overview", "", 200)["data"])
			revision = text(object(overview["configuration"])["revision"])
			providerPath := "/api/mail/settings/providers/fixture-gmail"
			call("mail-owner", "PATCH", providerPath, encode(obj{"revision": revision, "title": "Fixture OAuth", "enabled": false}), 200)
			overview = object(call("mail-owner", "GET", "/api/mail/settings/overview", "", 200)["data"])
			revision = text(object(overview["configuration"])["revision"])
			call("mail-owner", "DELETE", providerPath+"?revision="+url.QueryEscape(revision), "", 204)
			if backend == "oracle" {
				second, err := dbMail.createAccount(ctx, "mail-owner", "imap-smtp", "sandbox", "second@example.test", "", "", mailtransport.Credential{Username: "second@example.test", Password: "fixture"}, string(stamp), nil)
				if err != nil {
					t.Fatal(err)
				}
				for _, row := range []obj{created, second} {
					mailbox := transportAccount(row)
					_, lease, err := dbMail.claimPushLease(ctx, mailbox, "active")
					if err != nil || lease == "" {
						t.Fatalf("could not lease an unregistered push subscription: %v", err)
					}
					dbMail.releasePushLease(ctx, mailbox.ID, lease)
				}
			}
		})
	}
}
