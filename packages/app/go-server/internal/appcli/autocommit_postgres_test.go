package appcli

import "testing"

func TestPostgresAutocommitUsageInterop(t *testing.T) {
	for _, original := range []bool{false, true} {
		name := "Go"
		if original {
			name = "Original"
		}
		t.Run(name, func(t *testing.T) {
			query, exec, run := stockMigrationFixture(t)
			assert := func(want, sql string) {
				t.Helper()
				if got := query(sql); got != want {
					t.Fatalf("%s = %q want %q", sql, got, want)
				}
			}
			const tasks = `'202611290001_ag_usage_report_fields','202611300002_ag_run_context_snapshot','202612110001_ag_model_usage_day'`
			const ledger = `SELECT count(*) FROM __nocobase_migrations WHERE name IN (` + tasks + `)`
			exec(`UPDATE __nocobase_migrations SET batch=2 WHERE name IN (` + tasks + `)`)
			run(!original, "rollback", "")
			assert("0", ledger)
			exec(`INSERT INTO ag_agents(id,name,owner_user_id,created_at,updated_at) VALUES ('runner','Runner','owner',now(),now())`)
			exec(`INSERT INTO ag_runs(id,agent_id,subject_kind,subject_id,thread_scope,actor_user_id,created_at,updated_at,started_at,finished_at)
				SELECT 'r'||n,'runner',CASE WHEN n=104 THEN 'issue' ELSE 'conversation' END,n,'test','owner',now(),now(),now(),CASE WHEN n=1 THEN NULL WHEN n=2 THEN now()-interval '1 second' ELSE now()+interval '1.234 seconds' END FROM generate_series(1,104) n`)
			exec(`INSERT INTO ag_run_events(id,run_id,seq,at,type,content,created_at,meta) SELECT 'e'||n,'r'||n,1,now(),'status','context','2026-01-01 00:00:00+00','{"context":{"used":"12","size":30}}' FROM generate_series(1,104) n`)
			exec(`INSERT INTO ag_run_events(id,run_id,seq,at,type,content,created_at,meta) VALUES
				('tie','r1',2,now(),'status','context','2026-01-01 00:00:00+00','{"context":"{\"used\":18,\"size\":60}"}'),
				('earlier','r1',3,now(),'status','context','2025-01-01','{}'),
				('ignore','r1',4,now(),'status','other','2026-02-01','{}'),
				('invalid','r2',2,now(),'status','context','2026-02-01','{"context":{"used":"nan","size":1}}')`)
			exec(`INSERT INTO ag_run_usage(id,run_id,tool,created_at) VALUES('usage','r1','test','2026-01-02 00:59:59+08')`)
			exec(`INSERT INTO ag_model_usage(id,purpose,source,model_service,model,created_at) SELECT 'u'||lpad(n::text,4,'0'),'test','test','offline','test','2026-11-01 23:15:00-05' FROM generate_series(1,335)n`)
			exec(`CREATE FUNCTION stop_usage() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.id='u0335' THEN RAISE EXCEPTION 'fixture usage interrupted'; END IF; RETURN NEW; END; $$`)
			exec(`CREATE TRIGGER stop_usage BEFORE UPDATE ON ag_model_usage FOR EACH ROW EXECUTE FUNCTION stop_usage()`)
			run(original, "apply", "fixture usage interrupted")
			assert("2", ledger)
			assert("333", `SELECT count(*) FROM ag_model_usage WHERE day='2026-11-02'`)
			assert("2", `SELECT count(*) FROM ag_model_usage WHERE day IS NULL`)
			assert("2026-01-01", `SELECT day FROM ag_run_usage WHERE id='usage'`)
			assert("102", `SELECT count(*) FROM ag_runs WHERE duration_ms=1234`)
			assert("0", `SELECT duration_ms FROM ag_runs WHERE id='r2'`)
			assert("true", `SELECT duration_ms IS NULL AND context_seq=2 AND context_used=18 AND context_size=60 AND context_updated_at=timestamptz '2026-01-01 00:00:00+00' FROM ag_runs WHERE id='r1'`)
			assert("true", `SELECT context_seq=2 AND context_used IS NULL AND context_size IS NULL FROM ag_runs WHERE id='r2'`)
			assert("101", `SELECT count(*) FROM ag_runs WHERE context_seq=1 AND context_used=12 AND context_size=30`)
			assert("true", `SELECT context_seq IS NULL FROM ag_runs WHERE id='r104'`)
			exec(`DROP TRIGGER stop_usage ON ag_model_usage`)
			exec(`UPDATE ag_model_usage SET day='2020-01-01' WHERE id='u0334'`)
			run(!original, "apply", "")
			assert("3", ledger)
			assert("334", `SELECT count(*) FROM ag_model_usage WHERE day='2026-11-02'`)
			assert("2020-01-01", `SELECT day FROM ag_model_usage WHERE id='u0334'`)
			run(original, "rollback", "")
			assert("2", ledger)
			run(original, "rollback", "")
			assert("0", ledger)
			assert("108", `SELECT count(*) FROM ag_run_events`)
			assert("0", `SELECT count(*) FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='ag_runs' AND column_name IN ('duration_ms','context_used','context_seq','context_updated_at','context_size')`)
			run(!original, "apply", "")
			assert("3", ledger)
			assert("335", `SELECT count(*) FROM ag_model_usage WHERE day='2026-11-02'`)
		})
	}
}

func TestPostgresAutocommitSchedulerInterop(t *testing.T) {
	query, exec, run := stockMigrationFixture(t)
	assert := func(want, sql string) {
		t.Helper()
		if got := query(sql); got != want {
			t.Fatalf("%s = %q want %q", sql, got, want)
		}
	}
	const tasks = `'202612190001_scheduler_governor','202612190002_scheduler_run_limits'`
	const ledger = `SELECT count(*) FROM __nocobase_migrations WHERE name IN (` + tasks + `)`
	exec(`UPDATE __nocobase_migrations SET batch=2 WHERE name IN (` + tasks + `)`)
	run(true, "rollback", "cannot drop index")
	assert("1", ledger)
	assert("false", `SELECT to_regclass('schedule_occurrences_schedule_status_idx') IS NOT NULL`)
	run(false, "rollback", "")
	assert("0", ledger)
	exec(`INSERT INTO schedule_definitions(id,app_name,key,source_type,title,definition_hash,cron,timezone,target_type,target_config,created_at,updated_at,run_count)
		SELECT 'd'||lpad(n::text,4,'0'),'test','a%:'||n,'code','test','hash','0 * * * *','UTC','inert','{}',now(),now(),n FROM generate_series(1,502)n`)
	exec(`CREATE FUNCTION stop_governor() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.id='d0502' THEN RAISE EXCEPTION 'fixture scheduler stopped'; END IF; RETURN NEW; END; $$`)
	exec(`CREATE TRIGGER stop_governor BEFORE UPDATE ON schedule_definitions FOR EACH ROW EXECUTE FUNCTION stop_governor()`)
	run(false, "apply", "fixture scheduler stopped")
	assert("0", ledger)
	assert("501", `SELECT count(*) FROM schedule_definitions WHERE scope='@nocobase/app-plugin-scheduler'`)
	exec(`DROP TRIGGER stop_governor ON schedule_definitions`)
	exec(`UPDATE schedule_definitions SET job_name='custom' WHERE id='d0001'`)
	run(true, "apply", "")
	assert("custom", `SELECT job_name FROM schedule_definitions WHERE id='d0001'`)
	assert("2", ledger)
	assert("501", `SELECT count(*) FROM schedule_definitions WHERE job_name LIKE 'a%25%3A%' AND pausable AND NOT manual_trigger AND scheduled_count=run_count`)
	run(false, "rollback", "")
	assert("0", ledger)
	assert("true", `SELECT to_regclass('schedule_occurrences_target_reference_idx') IS NOT NULL`)
	exec(`CREATE TRIGGER stop_limits BEFORE UPDATE ON schedule_definitions FOR EACH ROW WHEN (to_jsonb(NEW)->>'scheduled_count' IS NOT NULL) EXECUTE FUNCTION stop_governor()`)
	run(false, "apply", "fixture scheduler stopped")
	assert("1", ledger)
	assert("501", `SELECT count(*) FROM schedule_definitions WHERE scheduled_count=run_count`)
	assert("a%25%3A1", `SELECT job_name FROM schedule_definitions WHERE id='d0001'`)
	exec(`DROP TRIGGER stop_limits ON schedule_definitions`)
	exec(`UPDATE schedule_definitions SET scheduled_count=1234 WHERE id='d0001'`)
	run(false, "apply", "")
	assert("2", ledger)
	assert("1234", `SELECT scheduled_count FROM schedule_definitions WHERE id='d0001'`)
	assert("502", `SELECT scheduled_count FROM schedule_definitions WHERE id='d0502'`)
	assert("true", `SELECT to_regclass('schedule_occurrences_target_reference_idx') IS NULL`)
}
