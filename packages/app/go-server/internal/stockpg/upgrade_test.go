package stockpg

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// STOCKPG_HISTORY_PREFIX names read-only databases populated by the published
// Default plugin tasks. Every mutation is confined to a new template clone.
func historyDB(t *testing.T, beta int) *sql.DB {
	t.Helper()
	prefix, dsn := os.Getenv("STOCKPG_HISTORY_PREFIX"), os.Getenv("STOCKPG_TEST_ADMIN_DSN")
	if prefix == "" || dsn == "" {
		t.Skip("requires PostgreSQL release fixtures and CREATE DATABASE")
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal("invalid PostgreSQL integration settings")
	}
	admin := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { admin.Close() })
	name := "nb_upgrade_" + strings.ToLower(rand.Text())
	source := pgx.Identifier{fmt.Sprintf("%s%d", prefix, beta)}.Sanitize()
	mustExec(t, t.Context(), admin, "CREATE DATABASE "+name+" TEMPLATE "+source)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(ctx, "DROP DATABASE "+name); err != nil {
			t.Error(err)
		}
	})
	cfg.Database = name
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { db.Close() })
	return db
}

func TestUpgradePostgresReleases(t *testing.T) {
	data, err := baseline()
	if err != nil {
		t.Fatal(err)
	}
	metadata, err := json.Marshal(data.Collections)
	if err != nil {
		t.Fatal(err)
	}
	for i, delta := range []int{23, 14, 14, 14, 13, 12, 12, 12, 12, 8, 3, 2, 1, 1, 1} {
		t.Run(fmt.Sprintf("beta.%d", i+1), func(t *testing.T) {
			db := historyDB(t, i+1)
			ctx := t.Context()
			var before string
			const history = `SELECT json_agg(m ORDER BY id)::text FROM __nocobase_migrations m WHERE batch=1`
			if err := db.QueryRowContext(ctx, history).Scan(&before); err != nil {
				t.Fatal(err)
			}
			mustExec(t, ctx, db, `INSERT INTO ag_skills(id,slug,name,description,created_at,updated_at) VALUES ('skill','skill','Skill','Fixture',now(),now())`)
			mustExec(t, ctx, db, `INSERT INTO ag_skill_versions(id,skill_id,version,name,description,content,content_hash,created_at) VALUES ('v1','skill',1,'Skill','Fixture','historical content','hash',now())`)
			mustExec(t, ctx, db, `UPDATE __nocobase_collection_metadata SET document=jsonb_set(document::jsonb,'{fields,localTag}','{"type":"string"}')::text WHERE name='user'`)
			if i == 9 {
				mustExec(t, ctx, db, `INSERT INTO api_key_rules(id,allow_same_as_me,personal_max_days,personal_default_days,idle_disable_days,updated_by_id,updated_at) VALUES('default',NULL,NULL,17,30,'owner',now())`)
				mustExec(t, ctx, db, `INSERT INTO config_entries(path,value,updated_at) VALUES('apiKeys.idleDisableDays','42',now())`)
				mustExec(t, ctx, db, `UPDATE config_meta SET revision=17 WHERE id='store'`)
				mustExec(t, ctx, db, `INSERT INTO schedule_definitions(id,app_name,key,source_type,title,definition_hash,cron,timezone,target_type,target_config,created_at,updated_at,run_count)
				VALUES('prior','app','a%:b','code','Prior','hash','0 * * * *','UTC','job','{}',now(),now(),9)`)
			}
			if i == 0 {
				mustExec(t, ctx, db, `INSERT INTO ag_model_usage(id,purpose,source,model_service,model,created_at) VALUES('legacy','chat','test','fixture','fixture','2026-12-10T01:00:00+05:00')`)
				mustExec(t, ctx, db, `UPDATE "user" SET disabled_at='2026-12-10 01:02:03'`)
				mustExec(t, ctx, db, `INSERT INTO authorization_permission_sets(id,key,grants,revision,created_at,updated_at) VALUES ('legacy-role','legacy-role','[{"resource":{"type":"user","id":"*"},"actions":[{"action":"read"}]}]','before',now(),now())`)
			}
			if changed, err := Install(ctx, db); !changed || err != nil {
				t.Fatalf("upgrade: changed=%v err=%v", changed, err)
			}
			if changed, err := Install(ctx, db); changed || err != nil {
				t.Fatalf("repeat: changed=%v err=%v", changed, err)
			}
			var after string
			if err := db.QueryRowContext(ctx, history).Scan(&after); err != nil || after != before {
				t.Fatalf("original ledger changed: %v", err)
			}
			assertCount(t, ctx, db, `SELECT count(*) FROM __nocobase_migrations WHERE batch=2`, delta)
			var mismatches string
			if err := db.QueryRowContext(ctx, `SELECT coalesce(string_agg(expected.name,','),'')
				FROM json_to_recordset($1::json) AS expected(name text,document text,revision bigint)
				LEFT JOIN __nocobase_collection_metadata actual USING(name)
				WHERE actual.revision IS DISTINCT FROM expected.revision OR
				actual.document::jsonb #- '{fields,localTag}' IS DISTINCT FROM expected.document::jsonb`, string(metadata)).Scan(&mismatches); err != nil || mismatches != "" {
				t.Fatalf("unexpected metadata or revision for %s: %v", mismatches, err)
			}
			if i == 9 {
				assertCount(t, ctx, db, `SELECT count(*) FROM config_meta WHERE id='store' AND revision=18`, 1)
				assertCount(t, ctx, db, `SELECT count(*) FROM config_entries WHERE (path,value::text,updated_by) IN (('apiKeys.allowSameAsMe','false','owner'),('apiKeys.personalMaxDays','0','owner'),('apiKeys.personalDefaultDays','17','owner'))`, 3)
				assertCount(t, ctx, db, `SELECT count(*) FROM config_entries WHERE path='apiKeys.idleDisableDays' AND value::text='42' AND updated_by IS NULL`, 1)
				assertCount(t, ctx, db, `SELECT count(*) FROM schedule_definitions WHERE id='prior' AND job_name='a%25%3Ab' AND scope='@nocobase/app-plugin-scheduler' AND pausable AND NOT manual_trigger AND scheduled_count=9`, 1)
			}
			assertCount(t, ctx, db, `SELECT count(*) FROM ag_skill_versions WHERE id='v1' AND content='historical content' AND app_name IS NULL AND app_version IS NULL`, 1)
			assertCount(t, ctx, db, `SELECT count(*) FROM "user" WHERE two_factor_enabled=false`, 1)
			assertCount(t, ctx, db, `SELECT count(*) FROM __nocobase_collection_metadata WHERE name='user' AND document::json #>> '{fields,localTag,type}'='string' AND document::json #>> '{fields,twoFactorEnabled,type}'='boolean'`, 1)
			if i == 0 {
				assertCount(t, ctx, db, `SELECT count(*) FROM ag_model_usage WHERE id='legacy' AND day='2026-12-09'`, 1)
				assertCount(t, ctx, db, `SELECT count(*) FROM "user" WHERE disabled_at=last_disabled_at`, 1)
				assertCount(t, ctx, db, `SELECT count(*) FROM authorization_permission_sets WHERE id='legacy-role' AND revision<>'before' AND grants::text LIKE '%settings.users%'`, 1)
				assertCount(t, ctx, db, `SELECT count(*) FROM user_authorization_journal WHERE value::text LIKE '%legacy-role%'`, 1)
			}
		})
	}
}

func TestUpgradePostgresRollback(t *testing.T) {
	db := historyDB(t, 11)
	ctx := t.Context()
	mustExec(t, ctx, db, `CREATE TABLE two_factor (unrelated integer)`)
	if changed, err := Install(ctx, db); err == nil || changed || !strings.Contains(err.Error(), "202612250001_create_two_factor") {
		t.Fatalf("overlapping table: %v %v", changed, err)
	}
	assertCount(t, ctx, db, `SELECT count(*) FROM __nocobase_migrations WHERE batch>1`, 0)
	assertCount(t, ctx, db, `SELECT count(*) FROM information_schema.columns WHERE table_name='notification_dispatches' AND column_name='source_label'`, 0)
	assertCount(t, ctx, db, `SELECT count(*) FROM __nocobase_collection_metadata WHERE name='agShippedSkills'`, 0)
	mustExec(t, ctx, db, `UPDATE __nocobase_migrations SET checksum='invalid' WHERE id=1`)
	if changed, err := Install(ctx, db); err == nil || changed || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("checksum mismatch: %v %v", changed, err)
	}
}
