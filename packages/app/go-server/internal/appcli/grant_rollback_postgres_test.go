package appcli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func stockMigrationFixture(t *testing.T) (func(string, ...any) string, func(string, ...any), func(bool, string, string)) {
	t.Helper()
	original := os.Getenv("NB_EXTENSION_PG_REFERENCE_DIST")
	if original == "" {
		t.Skip("requires original PostgreSQL CLI")
	}
	db, cfg := cloneStockPostgres(t)
	if !filepath.IsAbs(cfg.Host) {
		t.Fatal("private PostgreSQL socket required")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	t.Cleanup(cancel)
	root := t.TempDir()
	file := filepath.Join(root, "app.config.json")
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	raw, err := json.Marshal(map[string]any{"database": map[string]any{"default": "main", "connections": map[string]any{"main": map[string]any{"dialect": "postgres", "database": cfg.Database, "host": cfg.Host, "port": cfg.Port, "username": cfg.User, "ssl": false}}}})
	check(err)
	check(os.WriteFile(file, raw, 0600))
	t.Setenv("APP_CONFIG_FILE", file)
	t.Setenv("NODE_ENV", "test")
	query := func(sql string, args ...any) string {
		t.Helper()
		var value string
		check(db.QueryRowContext(ctx, sql, args...).Scan(&value))
		return value
	}
	execute := func(sql string, args ...any) { t.Helper(); _, err := db.ExecContext(ctx, sql, args...); check(err) }
	run := func(upstream bool, command, failure string) {
		t.Helper()
		args := []string{"db", command, "--json"}
		if command == "rollback" {
			args = append(args, "--force")
		}
		var data []byte
		var code int
		if upstream {
			cmd := exec.CommandContext(ctx, "node", append([]string{"cli/index.js"}, args...)...)
			cmd.Dir = original
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + root, "TMPDIR=" + root, "APP_CONFIG_FILE=" + file, "APP_STORAGE_DIR=" + filepath.Join(root, "storage"), "NOCOBASE_DEV_ISOLATED=true", "CI=true"}
			var err error
			data, err = cmd.Output()
			if err != nil {
				code = 1
			}
		} else {
			var out bytes.Buffer
			var err error
			code, err = Run(ctx, root, args, &out, io.Discard)
			check(err)
			data = out.Bytes()
		}
		var reply envelope
		check(json.Unmarshal(data, &reply))
		if failure == "" && (!reply.OK || code != 0) || failure != "" && (reply.OK || code == 0 || !strings.Contains(reply.Error.Message, failure)) {
			t.Fatalf("original=%t %s exit=%d error=%s", upstream, command, code, reply.Error.Message)
		}
	}
	return query, execute, run
}

func TestPostgresGrantJournalInterop(t *testing.T) {
	query, execute, run := stockMigrationFixture(t)
	const ledger = `SELECT count(*) FROM __nocobase_migrations WHERE batch=2`
	execute(`UPDATE __nocobase_migrations SET batch=2 WHERE name IN ('202612130001_user_management_grants','202612130002_authorization_data_rules','202612130002_authorization_plugin_grants','202612130003_agent_access','202612140001_authorization_role_grants','202612170001_ag_mcp_client_access')`)
	if query(ledger) != "6" {
		t.Fatal("incomplete journal migration batch")
	}
	run(false, "rollback", "")
	const legacy = `[{"resource":{"type":"user","id":"*"},"actions":[{"action":"read"}]},{"resource":{"type":"settings","id":"authorization.default-access"},"actions":[{"action":"read"}]},{"resource":{"type":"settings","id":"notification"},"actions":[{"action":"manage"}]},{"resource":{"type":"settings","id":"agents.runners"},"actions":[{"action":"read"}]},{"resource":{"type":"settings","id":"authorization.permission-sets"},"actions":[{"action":"read"}]},{"resource":{"type":"settings","id":"agents.mcp"},"actions":[{"action":"use"}]}]`
	execute(`INSERT INTO authorization_permission_sets(id,key,grants,created_at,updated_at) SELECT 'previous-'||n,'previous-'||n,to_json($1::text),now(),now() FROM generate_series(1,101) n`, legacy)
	execute(`INSERT INTO authorization_default_access_rules(id,key,resource_type,resource_id,actions,created_at,updated_at) VALUES ('grant-rule','grant-rule','user','*','[{"action":"read"}]',now(),now())`)
	execute(`INSERT INTO ag_agents(id,name,owner_user_id,actions,created_at,updated_at) VALUES ('grant-actor','Agent','tester','["agents.mcp/use"]',now(),now())`)
	execute(`INSERT INTO apikey(id,key,reference_id,permissions,created_at,updated_at) VALUES ('grant-fixture','inert','tester','{"$v":"2","grants":[{"resource":{"type":"settings","id":"agents.mcp"},"actions":[{"action":"use"}]}]}',now(),now())`)
	const state = `SELECT jsonb_build_array((SELECT jsonb_agg((grants::jsonb#>>'{}')::jsonb ORDER BY id) FROM authorization_permission_sets WHERE id LIKE 'previous-%'), (SELECT jsonb_build_array(resource_type,resource_id,(actions::jsonb#>>'{}')::jsonb) FROM authorization_default_access_rules WHERE id='grant-rule'), (SELECT (actions::jsonb#>>'{}')::jsonb FROM ag_agents WHERE id='grant-actor'), (SELECT permissions::jsonb FROM apikey WHERE id='grant-fixture'))::text`
	before := query(state)
	run(false, "apply", "")
	after := query(state)
	if query(ledger) != "6" || !strings.Contains(after, "agents.mcpClient/use") || !strings.Contains(after, "authorization.roles") || query(`SELECT count(*) >= 202 FROM ag_authorization_journal`) != "true" {
		t.Fatal("missing grant transformations")
	}
	run(true, "rollback", "")
	if query(state) != before || query(ledger) != "0" {
		t.Fatal("original could not reverse native changes")
	}
	run(true, "apply", "")
	if query(state) != after || query(ledger) != "6" {
		t.Fatal("original and native permission changes differ")
	}
	const role = `SELECT grants::text FROM authorization_permission_sets WHERE id='previous-100'`
	value := query(role)
	execute(`UPDATE authorization_permission_sets SET grants='[]' WHERE id='previous-100'`)
	run(false, "rollback", "Authorization data changed after migration")
	if query(ledger) != "6" || query(role) != "[]" {
		t.Fatal("rollback overwrote a later edit")
	}
	execute(`UPDATE authorization_permission_sets SET grants=$1 WHERE id='previous-100'`, value)
	const journalRows = `SELECT count(*) FROM user_authorization_journal`
	userChanges := query(journalRows)
	journalKey := query(`SELECT min(key) FROM user_authorization_journal`)
	execute(`UPDATE user_authorization_journal SET key=left(key,39)||repeat('x',64) WHERE key=$1`, journalKey)
	run(false, "rollback", "Invalid authorization journal entry")
	if query(ledger) != "1" || query(journalRows) != userChanges ||
		query(`SELECT count(*) FROM authorization_permission_sets WHERE id LIKE 'previous-%' AND grants::text LIKE '%settings.users%'`) != "101" ||
		query(`SELECT to_regclass('ag_authorization_journal') IS NULL`) != "true" {
		t.Fatal("rollback did not stop at the damaged user journal")
	}
	execute(`UPDATE user_authorization_journal SET key=$1 WHERE right(key,64)=repeat('x',64)`, journalKey)
	run(false, "rollback", "")
	if query(state) != before || query(ledger) != "0" || query(`SELECT to_regclass('ag_authorization_journal') IS NULL`) != "true" {
		t.Fatal("native could not reverse original changes")
	}
}

func TestPostgresAuthenticationSchemaInterop(t *testing.T) {
	query, execute, run := stockMigrationFixture(t)
	const factor = `SELECT document FROM __nocobase_collection_metadata WHERE name='twoFactor'`
	const present = `SELECT to_regclass('two_factor') IS NOT NULL`
	const enabled = `SELECT count(*) FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='user' AND column_name='two_factor_enabled'`
	const indexes = `SELECT count(*) FROM pg_indexes WHERE schemaname=current_schema() AND indexname IN ('usr_live_created','usr_live_name')`
	original := query(factor)
	execute(`UPDATE __nocobase_migrations SET batch=2 WHERE name IN ('202612180004_index_authentication_people','202612250001_create_two_factor')`)
	for _, nativeFirst := range []bool{true, false} {
		run(!nativeFirst, "rollback", "")
		if query(present) != "false" || query(enabled) != "0" || query(indexes) != "0" {
			t.Fatal("owned two-factor schema or directory indexes survived rollback")
		}
		run(nativeFirst, "apply", "")
		if query(present) != "true" || query(enabled) != "1" || query(indexes) != "2" {
			t.Fatal("missing two-factor schema or directory indexes")
		}
	}
	execute(`UPDATE __nocobase_migrations SET batch=3 WHERE name='202612250001_create_two_factor'`)
	run(false, "rollback", "")
	execute(`CREATE TABLE two_factor(unrelated integer)`)
	run(false, "apply", "202612250001_create_two_factor")
	if query(enabled) != "0" || query(`SELECT count(*) FROM __nocobase_migrations WHERE name='202612250001_create_two_factor'`) != "0" {
		t.Fatal("unmanaged table collision partially applied")
	}
	execute(`DROP TABLE two_factor`)
	execute(`ALTER TABLE "user" ADD COLUMN two_factor_enabled boolean DEFAULT false`)
	execute(`UPDATE __nocobase_collection_metadata SET document=jsonb_set(document::jsonb,'{fields,twoFactorEnabled}','{"type":"boolean"}')::text WHERE name='user'`)
	for _, upstream := range []bool{false, true} {
		run(upstream, "apply", "")
		if query(`SELECT to_regclass('idx_authentication_two_factor_user_only') IS NOT NULL`) != "true" {
			t.Fatal("pre-existing user field ownership lost")
		}
		run(!upstream, "rollback", "")
		if query(present) != "false" || query(enabled) != "1" {
			t.Fatal("rollback removed application-owned user field")
		}
	}
	execute(`CREATE TABLE two_factor(id varchar(64) PRIMARY KEY,secret varchar(255) NOT NULL,backup_codes text NOT NULL,user_id varchar(64) NOT NULL)`)
	execute(`INSERT INTO two_factor VALUES ('existing','inert','[]','fixture-user')`)
	execute(`INSERT INTO __nocobase_collection_metadata(name,document,revision,created_at,updated_at) VALUES ('twoFactor',($1::jsonb #- '{fields,verified}' #- '{fields,failedVerificationCount}' #- '{fields,lockedUntil}')::text,1,now(),now())`, original)
	for _, upstream := range []bool{false, true} {
		run(upstream, "apply", "")
		run(!upstream, "rollback", "")
		if query(`SELECT count(*) FROM two_factor WHERE id='existing' AND verified AND failed_verification_count=0 AND locked_until IS NULL`) != "1" || query(enabled) != "1" {
			t.Fatal("existing enrollment lost during migration")
		}
	}
}

func TestPostgresConfigMigrationInterop(t *testing.T) {
	query, execute, run := stockMigrationFixture(t)
	execute(`UPDATE __nocobase_migrations SET batch=2 WHERE name IN ('202612150001_config_access_grants','202612190001_api_keys_rules_config_store')`)
	run(false, "rollback", "")
	const initial = `[{"resource":{"type":"page","id":"settings.config"}},{"resource":{"type":"settings","id":"config.application"}},{"resource":{"type":"resource","id":"config.application"}},{"resource":{"type":"settings","id":"other"}}]`
	execute(`INSERT INTO authorization_permission_sets(id,key,grants,created_at,updated_at) SELECT key,key,to_json($1::text),now(),now() FROM unnest(ARRAY['prior-role','system-key-fixture']) key`, initial)
	execute(`INSERT INTO api_key_rules(id,allow_same_as_me,personal_max_days,personal_default_days,idle_disable_days,updated_by_id,updated_at) VALUES ('default',true,NULL,17,30,'operator',now())`)
	execute(`INSERT INTO config_entries(path,value,updated_at,updated_by) VALUES ('apiKeys.personalDefaultDays','7',now(),'admin')`)
	const rev = `SELECT revision::text FROM config_meta WHERE id='store'`
	execute(`UPDATE config_meta SET id='unavailable' WHERE id='store'`)
	run(false, "apply", "The configuration store migration has not been applied.")
	if query(`SELECT count(*) FROM config_entries WHERE path LIKE 'apiKeys.%'`) != "1" || query(`SELECT count(*) FROM __nocobase_migrations WHERE batch=2`) != "0" {
		t.Fatal("missing store revision allowed a partial upgrade")
	}
	execute(`UPDATE config_meta SET id='store' WHERE id='unavailable'`)
	const entries = `SELECT jsonb_object_agg(path,jsonb_build_array(value,updated_by))::text FROM config_entries WHERE path LIKE 'apiKeys.%'`
	const grants = `SELECT jsonb_array_length((grants::jsonb#>>'{}')::jsonb) FROM authorization_permission_sets WHERE key=$1`
	var saved string
	for _, upstream := range []bool{false, true} {
		if upstream {
			execute(`UPDATE authorization_permission_sets SET grants=to_json($1::text) WHERE key='prior-role'`, initial)
			execute(`DELETE FROM config_entries WHERE path LIKE 'apiKeys.%' AND updated_by='operator'`)
		}
		next := query(`SELECT (revision+1)::text FROM config_meta WHERE id='store'`)
		run(upstream, "apply", "")
		if query(grants, "prior-role") != "1" || query(grants, "system-key-fixture") != "4" || query(rev) != next {
			t.Fatal("config grants or store revision differed")
		}
		result := query(entries)
		if !strings.Contains(result, `"apiKeys.personalDefaultDays": [7, "admin"]`) || !strings.Contains(result, `"apiKeys.personalMaxDays": [0, "operator"]`) || !strings.Contains(result, `"apiKeys.allowSameAsMe": [true, "operator"]`) || !strings.Contains(result, `"apiKeys.idleDisableDays": [30, "operator"]`) {
			t.Fatal("incorrect API rule precedence")
		}
		if saved != "" && saved != result {
			t.Fatal("config store changed on replay")
		}
		saved = result
		run(!upstream, "rollback", "")
		if query(entries) != saved || query(grants, "prior-role") != "1" {
			t.Fatal("rollback reverted retained config or restored removed permissions")
		}
		run(!upstream, "apply", "")
		if query(rev) != next || query(entries) != saved {
			t.Fatal("replaying an already populated store touched its revision or values")
		}
		run(upstream, "rollback", "")
	}
}
