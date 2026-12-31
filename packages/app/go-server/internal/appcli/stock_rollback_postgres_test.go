package appcli

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

func cloneStockPostgres(t *testing.T) (*sql.DB, *pgx.ConnConfig) {
	t.Helper()
	dsn, template := os.Getenv("STOCKPG_TEST_ADMIN_DSN"), os.Getenv("STOCKPG_ROLLBACK_TEST_TEMPLATE")
	if dsn == "" || template == "" {
		t.Skip("set STOCKPG_TEST_ADMIN_DSN and STOCKPG_ROLLBACK_TEST_TEMPLATE for the PostgreSQL release clone")
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal("invalid PostgreSQL integration settings")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	admin := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { admin.Close() })
	name := "nb_stock_rollback_" + strings.ToLower(rand.Text())
	if _, err := admin.ExecContext(ctx, "CREATE DATABASE "+name+" TEMPLATE "+pgx.Identifier{template}.Sanitize()); err != nil {
		t.Fatal("clone PostgreSQL stock release")
	}
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if _, err := admin.ExecContext(cleanup, "DROP DATABASE "+name); err != nil {
			t.Error("drop PostgreSQL stock release clone")
		}
	})
	cfg.Database = name
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { db.Close() })
	return db, cfg
}

func TestStockMigrationRollbackPostgres(t *testing.T) {
	const receipt = "202611020002_create_mutation_receipts"
	const device = "202610060001_create_device_code"
	db, cfg := cloneStockPostgres(t)
	name := cfg.Database
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	root := t.TempDir()
	configPath := filepath.Join(root, "app.config.json")
	if err := os.WriteFile(configPath, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for key, value := range map[string]string{
		"APP_CONFIG_FILE": configPath, "DB_HOST": cfg.Host, "DB_PORT": strconv.Itoa(int(cfg.Port)), "DB_USERNAME": cfg.User,
		"DB_PASSWORD": cfg.Password, "DB_DATABASE": name, "DB_DIALECT": "postgres", "DB_SSL": "false",
		"NODE_ENV": "test", "INITIAL_ADMIN_PASSWORD": name, "AUTH_SECRET": name + name,
	} {
		t.Setenv(key, value)
	}
	run := func(want int, args ...string) envelope {
		t.Helper()
		var out bytes.Buffer
		code, err := Run(ctx, root, append(append([]string{"db"}, args...), "--json"), &out, io.Discard)
		var reply envelope
		if err != nil || code != want || json.Unmarshal(out.Bytes(), &reply) != nil || reply.OK != (want == 0) {
			t.Fatalf("%v returned %d, %v: %s", args, code, err, out.String())
		}
		return reply
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	scalar := func(query string, args ...any) string {
		t.Helper()
		var result string
		if err := db.QueryRowContext(ctx, query, args...).Scan(&result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	assert := func(want, query string, args ...any) {
		t.Helper()
		if got := scalar(query, args...); got != want {
			t.Fatalf("%s returned %q, want %q", query, got, want)
		}
	}
	const receiptsExist = `SELECT to_regclass('mutation_receipts') IS NOT NULL`
	const receiptRows = `SELECT count(*) FROM mutation_receipts WHERE id='rollback-fixture'`
	const history = `SELECT coalesce(jsonb_agg(to_jsonb(m) ORDER BY id)::text,'[]') FROM __nocobase_migrations AS m WHERE batch=$1`
	const collection = `SELECT document::jsonb::text FROM __nocobase_collection_metadata WHERE name='mutationReceipts'`
	const receiptIdentity = `SELECT package_name || ':' || checksum FROM __nocobase_migrations WHERE name=$1`
	const receiptLedger = `SELECT count(*) FROM __nocobase_migrations WHERE name=$1 AND batch=2`
	const receiptMetadata = `SELECT count(*) FROM __nocobase_collection_metadata WHERE name='mutationReceipts'`
	exec(`UPDATE __nocobase_migrations SET batch=2 WHERE name=$1`, receipt)
	exec(`INSERT INTO mutation_receipts(id,digest,expires_at) VALUES ('rollback-fixture','fixture',now())`)
	initialHistory, identity, metadata := scalar(history, 2), scalar(receiptIdentity, receipt), scalar(collection)
	assert("1", receiptLedger, receipt)
	const lockExists = `SELECT to_regclass('__nocobase_migration_lock') IS NOT NULL`
	initialLock := scalar(lockExists)
	preview := run(0, "rollback", "--dry-run").Result
	if preview == nil || preview.Plan == nil || !slices.Equal((*preview.Plan)[0].Tasks, []string{receipt}) {
		t.Fatalf("unexpected rollback preview: %+v", preview)
	}
	redo := run(0, "redo", "--dry-run").Result
	if redo == nil || redo.Plan == nil || len(*redo.Plan) != 3 || !slices.Equal((*redo.Plan)[1].Tasks, []string{receipt}) {
		t.Fatalf("unexpected redo preview: %+v", redo)
	}
	if denied := run(2, "rollback"); denied.Error.Code != "FORCE_REQUIRED" {
		t.Fatalf("expected confirmation refusal: %+v", denied)
	}
	assert(initialHistory, history, 2)
	assert("1", receiptRows)
	assert(initialLock, lockExists)

	exec(`UPDATE __nocobase_migrations SET checksum='changed' WHERE name=$1`, receipt)
	if failure := run(1, "rollback", "--force"); !strings.Contains(failure.Error.Message, "checksum changed") {
		t.Fatalf("expected checksum refusal: %+v", failure)
	}
	exec(`UPDATE __nocobase_migrations SET checksum=split_part($2, ':', 2) WHERE name=$1`, receipt, identity)
	exec(`UPDATE __nocobase_migrations SET name='missing-stock-source' WHERE name=$1`, receipt)
	if failure := run(1, "rollback", "--force"); !strings.Contains(failure.Error.Message, "missing from migration sources") {
		t.Fatalf("expected missing source refusal: %+v", failure)
	}
	exec(`UPDATE __nocobase_migrations SET name=$1 WHERE name='missing-stock-source'`, receipt)
	exec(`UPDATE __nocobase_migrations SET package_name='different-package' WHERE name=$1`, receipt)
	if failure := run(1, "rollback", "--force"); !strings.Contains(failure.Error.Message, "different-package") {
		t.Fatalf("expected package identity refusal: %s", failure.Error.Message)
	}
	exec(`UPDATE __nocobase_migrations SET package_name=split_part($2, ':', 1) WHERE name=$1`, receipt, identity)
	exec(`UPDATE __nocobase_migrations SET batch=2,name='unknown-device-task' WHERE name=$1`, device)
	if failure := run(1, "redo", "--force"); !strings.Contains(failure.Error.Message, "missing from migration sources") {
		t.Fatalf("expected unknown second task to block redo: %+v", failure)
	}
	exec(`UPDATE __nocobase_migrations SET batch=1,name=$1 WHERE name='unknown-device-task'`, device)
	assert(initialHistory, history, 2)
	assert("1", receiptRows)

	exec(`CREATE FUNCTION deny_migration_delete() RETURNS trigger LANGUAGE plpgsql AS $$
	BEGIN RAISE EXCEPTION 'fixture denied history deletion'; END; $$`)
	exec(`CREATE TRIGGER deny_migration_delete BEFORE DELETE ON __nocobase_migrations FOR EACH ROW EXECUTE FUNCTION deny_migration_delete()`)
	if failure := run(1, "rollback", "--force"); !strings.Contains(failure.Error.Message, "fixture denied history deletion") {
		t.Fatalf("expected ledger delete to fail after the down: %s", failure.Error.Message)
	}
	assert(initialHistory, history, 2)
	assert("1", receiptRows)
	assert(metadata, collection)
	exec(`DROP TRIGGER deny_migration_delete ON __nocobase_migrations`)
	exec(`DROP FUNCTION deny_migration_delete()`)

	exec(`UPDATE __nocobase_migrations SET batch=2 WHERE name=$1`, device)
	ordered := run(0, "rollback", "--dry-run").Result
	if ordered == nil || ordered.Plan == nil || !slices.Equal((*ordered.Plan)[0].Tasks, []string{receipt, device}) {
		t.Fatalf("expected reverse ledger order: %+v", ordered)
	}
	exec(`CREATE VIEW device_rollback_dependency AS SELECT id FROM device_code`)
	if failure := run(1, "rollback", "--force"); !strings.Contains(failure.Error.Message, device) || !strings.Contains(failure.Error.Message, "depend on it") {
		t.Fatalf("expected database dependency to block the second down: %s", failure.Error.Message)
	}
	assert("false", receiptsExist)
	assert("0", receiptMetadata)
	assert(device, `SELECT string_agg(name, ',') FROM __nocobase_migrations WHERE batch=2`)
	assert("true", `SELECT to_regclass('device_code') IS NOT NULL`)
	exec(`DROP VIEW device_rollback_dependency`)

	rolled := run(0, "rollback", "--force", "--no-collections").Result
	if rolled == nil || !slices.Equal(taskNames(rolled.Results[0].RolledBack), []string{device}) {
		t.Fatalf("unexpected rollback result: %+v", rolled)
	}
	assert("false", receiptsExist)
	assert("0", receiptLedger, receipt)
	assert("0", receiptMetadata)
	run(0, "apply", "--no-collections")
	assert("true", receiptsExist)
	assert("1", receiptLedger, receipt)
	assert(identity, receiptIdentity, receipt)
	assert(metadata, collection)
	assert("0", receiptRows)
	assert("true", `SELECT to_regclass('ix_mutation_receipts_expiry') IS NOT NULL`)
	assert("true", `SELECT to_regclass('device_code') IS NOT NULL`)
	exec(`UPDATE __nocobase_migrations SET batch=1 WHERE name=$1`, device)

	exec(`INSERT INTO mutation_receipts(id,digest,expires_at) VALUES ('rollback-fixture','fixture',now())`)
	redone := run(0, "redo", "--force", "--no-collections").Result
	if redone == nil || !slices.Equal(taskNames(redone.Results[0].RolledBack), []string{receipt}) ||
		!slices.Equal(taskNames(redone.Results[1].Executed), []string{receipt}) {
		t.Fatalf("unexpected redo result: %+v", redone)
	}
	assert("1", receiptLedger, receipt)
	assert(identity, receiptIdentity, receipt)
	assert(metadata, collection)
	assert("0", receiptRows)

	const labels = "202612210001_notification_source_labels"
	const labelColumns = `SELECT count(*) FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='notification_dispatches' AND column_name IN ('source_label','source_path')`
	const labelIndex = `SELECT to_regclass('notification_dispatches_source_label_idx') IS NOT NULL`
	const dispatchMetadata = `SELECT document::jsonb::text FROM __nocobase_collection_metadata WHERE name='notificationDispatches'`
	exec(`UPDATE __nocobase_migrations SET batch=3 WHERE name=$1`, labels)
	exec(`UPDATE __nocobase_collection_metadata SET document=jsonb_set(document::jsonb,'{fields,id,title}','"Dispatch reference"')::text WHERE name='notificationDispatches'`)
	initial := scalar(dispatchMetadata)
	exec(`UPDATE __nocobase_collection_metadata SET document=(document::jsonb #- '{fields,sourcePath}')::text WHERE name='notificationDispatches'`)
	run(1, "rollback", "--force")
	assert("2", labelColumns)
	assert("true", labelIndex)
	assert("1", `SELECT count(*) FROM __nocobase_migrations WHERE name=$1`, labels)
	exec(`UPDATE __nocobase_collection_metadata SET document=$1 WHERE name='notificationDispatches'`, initial)
	run(0, "rollback", "--force")
	assert("0", labelColumns)
	assert("false", labelIndex)
	assert("Dispatch reference", `SELECT document::jsonb #>> '{fields,id,title}' FROM __nocobase_collection_metadata WHERE name='notificationDispatches'`)
	run(0, "apply", "--no-collections")
	assert("2", labelColumns)
	assert("true", labelIndex)
	assert(initial, dispatchMetadata)
	run(0, "redo", "--force", "--no-collections")
	assert(initial, dispatchMetadata)

	const runMetadata = `SELECT document::jsonb::text FROM __nocobase_collection_metadata WHERE name='agRuns'`
	const runnerMetadata = `SELECT document::jsonb::text FROM __nocobase_collection_metadata WHERE name='agRunners'`
	const runnerColumns = `SELECT count(*) FROM information_schema.columns WHERE table_schema=current_schema() AND (table_name,column_name) IN (('ag_runs','revision'),('ag_runners','product'))`
	exec(`UPDATE __nocobase_migrations SET batch=4 WHERE name IN ('202610260001_ag_run_revision','202610060001_ag_add_runner_product')`)
	exec(`UPDATE __nocobase_collection_metadata SET document=jsonb_set(document::jsonb,'{relations,customOwner}','{"type":"belongsTo","target":"user","foreignKey":"ownerUserId","targetKey":"id"}')::text WHERE name='agRunners'`)
	originalRun, originalRunner := scalar(runMetadata), scalar(runnerMetadata)
	exec(`UPDATE __nocobase_collection_metadata SET document=jsonb_set(document::jsonb,'{optimisticLock,field}','"customRevision"')::text WHERE name='agRuns'`)
	run(1, "rollback", "--force")
	assert("2", runnerColumns)
	assert("customRevision", `SELECT document::jsonb #>> '{optimisticLock,field}' FROM __nocobase_collection_metadata WHERE name='agRuns'`)
	exec(`UPDATE __nocobase_collection_metadata SET document=$1 WHERE name='agRuns'`, originalRun)
	run(0, "rollback", "--force")
	assert("0", runnerColumns)
	assert("true", `SELECT document::jsonb->'optimisticLock' IS NULL FROM __nocobase_collection_metadata WHERE name='agRuns'`)
	assert("user", `SELECT document::jsonb #>> '{relations,customOwner,target}' FROM __nocobase_collection_metadata WHERE name='agRunners'`)
	run(0, "apply", "--no-collections")
	assert("2", runnerColumns)
	assert(originalRun, runMetadata)
	assert(originalRunner, runnerMetadata)

	exec(`UPDATE __nocobase_migrations SET batch=5 WHERE name IN ('202610120002_ag_add_queue_entered_at','202612180003_add_user_last_disabled_at','202611210001_scheduler_index_occurrences','202610280001_ag_explicit_runner_tools','202610290001_ag_repair_runner_agents')`)
	exec(`INSERT INTO ag_runs(id,agent_id,subject_kind,subject_id,thread_scope,actor_user_id,created_at,updated_at,available_at,status)
		SELECT 'backfill-'||n,'fixture','issue',n,'main','worker','2026-11-01 01:30:00-04',now(),
		CASE WHEN n%2=0 THEN '2026-11-01 01:30:00-05'::timestamptz END, CASE WHEN n=502 THEN 'completed' ELSE 'queued' END FROM generate_series(1,502) n`)
	exec(`INSERT INTO "user"(id,name,email,created_at,updated_at,disabled_at)
		SELECT 'backfill-'||n,'test',n||'@example.test',now(),now(),CASE WHEN n<502 THEN timestamp '2026-12-01 23:10:00.789' END FROM generate_series(1,502) n`)
	exec(`INSERT INTO schedule_definitions(id,app_name,key,source_type,title,definition_hash,cron,timezone,target_type,target_config,created_at,updated_at)
		VALUES ('schedule','fixture','backfill','code','Backfill','hash','0 * * * *','UTC','worker','{}',now(),now())`)
	exec(`INSERT INTO schedule_occurrences(id,schedule_id,definition_hash,status,target_type,started_at,last_started_at,created_at,updated_at,scheduled_at)
		SELECT 'backfill-'||n,'schedule','hash','done','worker',now(),now(),now(),now(),CASE WHEN n=502 THEN now()-interval '1 day' END FROM generate_series(1,502) n`)
	exec(`INSERT INTO ag_registration_tokens(id,token_hash,expires_at,created_at,enabled_tools) VALUES ('legacy','legacy',now(),now(),null), ('current','current',now(),now(),'["custom"]')`)
	exec(`INSERT INTO ag_runners(id,name,hostname,os,arch,version,protocol_version,created_at,updated_at) VALUES ('legacy','test','local','linux','arm64','1',18,now(),now())`)
	exec(`INSERT INTO ag_agents(id,name,owner_user_id,created_at,updated_at,source,tool,model,archived_at,deleted_at) VALUES ('legacy','A','worker',now(),now(),'runner','codex','example',now(),null),('keep','B','worker',now(),now(),'runner','pi','existing',null,now()),('custom','C','worker',now(),now(),null,'pi','other',now(),null)`)
	exec(`UPDATE ag_agents SET model_entries='[{"tool":"custom"}]' WHERE id='keep'`)
	run(0, "rollback", "--force")
	const queueColumn = `SELECT count(*) FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='ag_runs' AND column_name='queue_entered_at'`
	assert("0", queueColumn)
	exec(`CREATE FUNCTION block_backfill() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.id='backfill-99' THEN RAISE EXCEPTION 'fixture backfill stopped'; END IF; RETURN NEW; END; $$`)
	exec(`CREATE TRIGGER stop_backfill BEFORE UPDATE ON "user" FOR EACH ROW EXECUTE FUNCTION block_backfill()`)
	if failure := run(1, "apply", "--no-collections"); !strings.Contains(failure.Error.Message, "fixture backfill stopped") {
		t.Fatalf("unexpected backfill error: %s", failure.Error.Message)
	}
	assert("0", queueColumn)
	assert("0", `SELECT count(*) FROM __nocobase_migrations WHERE batch=5`)
	assert("1", `SELECT count(*) FROM ag_agents WHERE id='legacy' AND archived_at IS NOT NULL`)
	exec(`DROP TRIGGER stop_backfill ON "user"`)
	run(0, "apply", "--no-collections")
	assert("5", `SELECT count(*) FROM __nocobase_migrations WHERE batch=5`)
	assert("501", `SELECT count(*) FROM ag_runs WHERE id LIKE 'backfill-%' AND queue_entered_at=greatest(available_at,created_at)`)
	assert("1", `SELECT count(*) FROM ag_runs WHERE id='backfill-502' AND queue_entered_at IS NULL`)
	assert("501", `SELECT count(*) FROM "user" WHERE id LIKE 'backfill-%' AND disabled_at=last_disabled_at`)
	assert("1", `SELECT count(*) FROM "user" WHERE id='backfill-502' AND last_disabled_at IS NULL`)
	assert("501", `SELECT count(*) FROM schedule_occurrences WHERE id LIKE 'backfill-%' AND started_at=scheduled_at`)
	assert("1", `SELECT count(*) FROM schedule_occurrences WHERE id='backfill-502' AND scheduled_at=started_at-interval '1 day'`)
	assert("4", `SELECT json_array_length(enabled_tools) FROM ag_registration_tokens WHERE id='legacy'`)
	assert("4", `SELECT json_array_length(enabled_tools) FROM ag_runners WHERE id='legacy'`)
	assert("custom", `SELECT enabled_tools->>0 FROM ag_registration_tokens WHERE id='current'`)
	assert("medium", `SELECT model_entries#>>'{0,effort}' FROM ag_agents WHERE id='legacy' AND archived_at IS NULL`)
	assert("custom", `SELECT model_entries#>>'{0,tool}' FROM ag_agents WHERE id='keep' AND deleted_at IS NULL`)
	assert("1", `SELECT count(*) FROM ag_agents WHERE id='custom' AND archived_at IS NOT NULL`)
	run(0, "redo", "--force", "--no-collections")
	assert("501", `SELECT count(*) FROM "user" WHERE id LIKE 'backfill-%' AND disabled_at=last_disabled_at`)

	exec(`UPDATE __nocobase_migrations SET batch=6 WHERE name IN ('202609130001_notification_instant_columns',
		'202609180001_notification_in_app_instant_columns','202609200001_notification_channel_names','202609200003_notification_single_provider',
		'202612120001_notification_query_indexes')`)
	exec(`ALTER DATABASE ` + pgx.Identifier{name}.Sanitize() + ` SET timezone TO 'America/New_York'`)
	exec(`INSERT INTO notification_dispatches(id,source_type,created_at,updated_at) VALUES ('dispatch','fixture',timestamptz '2026-11-01 05:15:00.789+00',now())`)
	exec(`INSERT INTO notification_deliveries(id,notification_id,recipient_snapshot,message_snapshot,provider_type,status,created_at,updated_at,channel_name,channel_type,next_run_at)
		VALUES ('delivery','dispatch','{}','{}','in-app','accepted',now(),now(),'team-inbox','in-app',NULL)`)
	exec(`INSERT INTO notification_delivery_attempts(id,delivery_id,sequence,provider_type,status,started_at) VALUES ('attempt','delivery',1,'transport','accepted',timestamptz '2026-11-01 06:15:00.789+00')`)
	exec(`INSERT INTO notification_in_app_items(id,delivery_id,notification_id,user_id,body,created_at,updated_at) VALUES ('notice','delivery','dispatch','worker','test',timestamptz '2026-12-31 23:59:59.001+00',now())`)
	const inboxDefinition = `SELECT document::jsonb::text FROM __nocobase_collection_metadata WHERE name='notificationInAppItems'`
	inbox := scalar(inboxDefinition)
	exec(`UPDATE __nocobase_collection_metadata SET document=jsonb_set(document::jsonb,'{fields,createdAt,type}','"string"')::text WHERE name='notificationInAppItems'`)
	run(1, "rollback", "--force")
	assert("2", `SELECT count(*) FROM __nocobase_migrations WHERE batch=6`)
	assert("in-app", `SELECT channel FROM notification_deliveries WHERE id='delivery'`)
	assert("timestamp with time zone", `SELECT pg_typeof(created_at)::text FROM notification_in_app_items WHERE id='notice'`)
	exec(`UPDATE __nocobase_collection_metadata SET document=$1 WHERE name='notificationInAppItems'`, inbox)
	run(0, "rollback", "--force")
	assert("in-app", `SELECT channel FROM notification_deliveries WHERE id='delivery' AND provider_name='in-app' AND next_run_at IS NULL`)
	assert("transport", `SELECT provider_name FROM notification_delivery_attempts WHERE id='attempt' AND started_at=timestamp '2026-11-01 06:15:00.789'`)
	assert("timestamp without time zone", `SELECT pg_typeof(created_at)::text FROM notification_dispatches WHERE id='dispatch' AND created_at=timestamp '2026-11-01 05:15:00.789'`)
	assert("datetime", `SELECT document::jsonb#>>'{fields,createdAt,type}' FROM __nocobase_collection_metadata WHERE name='notificationInAppItems'`)
	run(0, "apply", "--no-collections")
	assert("5", `SELECT count(*) FROM __nocobase_migrations WHERE batch=6`)
	assert("in-app", `SELECT channel_name FROM notification_deliveries WHERE id='delivery' AND channel_type='in-app'`)
	assert(inbox, inboxDefinition)
	assert("true", `SELECT to_regclass('notification_deliveries_channel_created_idx') IS NOT NULL`)
	run(0, "redo", "--force", "--no-collections")
	assert("timestamp with time zone", `SELECT pg_typeof(created_at)::text FROM notification_dispatches WHERE id='dispatch' AND created_at=timestamptz '2026-11-01 05:15:00.789+00'`)
	assert("1", `SELECT count(*) FROM notification_in_app_items WHERE id='notice' AND created_at=timestamptz '2026-12-31 23:59:59.001+00' AND read_at IS NULL`)
	assert("1", `SELECT count(*) FROM notification_delivery_attempts WHERE id='attempt' AND started_at=timestamptz '2026-11-01 06:15:00.789+00'`)

	exec(`UPDATE __nocobase_migrations SET batch=7 WHERE name='202610270001_ag_online_agent'`)
	exec(`INSERT INTO ag_conversations(id,user_id,title_source,category,source,last_message_at,created_at,updated_at,metadata) VALUES ('online','worker','manual','chat','web',now(),now(),now(),'{}')`)
	if failure := run(1, "rollback", "--force"); !strings.Contains(failure.Error.Message, "Online conversations must be removed") {
		t.Fatalf("expected upstream conversation guard, got %s", failure.Error.Message)
	}
	assert("1", `SELECT count(*) FROM __nocobase_migrations WHERE batch=7`)
	assert("{}", `SELECT metadata::text FROM ag_conversations WHERE id='online'`)
	exec(`UPDATE ag_conversations SET metadata=NULL WHERE id='online'`)
	run(0, "rollback", "--force")
	assert("0", `SELECT count(*) FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='ag_conversations' AND column_name='metadata'`)
	run(0, "apply", "--no-collections")
	assert("0", `SELECT agent_id FROM ag_conversations WHERE id='online' AND metadata IS NULL`)
}
