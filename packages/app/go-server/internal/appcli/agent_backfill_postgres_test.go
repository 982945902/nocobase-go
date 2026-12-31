package appcli

import "testing"

func TestPostgresAgentBackfillInterop(t *testing.T) {
	query, exec, run := stockMigrationFixture(t)
	assert := func(want, sql string) {
		t.Helper()
		if got := query(sql); got != want {
			t.Fatalf("%s returned %q, want %q", sql, got, want)
		}
	}
	exec(`UPDATE __nocobase_migrations SET batch=2 WHERE name IN ('202611210001_ag_settings_grants','202611220004_api_keys_prefix_exemptions','202612020001_ag_chat_agents')`)
	run(false, "rollback", "")
	exec(`INSERT INTO authorization_permission_sets(id,key,grants,created_at,updated_at) SELECT 'app-'||n,'system-key-app-'||n,'[]',now(),now() FROM generate_series(1,201) n`)
	exec(`INSERT INTO authorization_permission_sets(id,key,grants,created_at,updated_at) VALUES
	('excluded','system-key-service','[]',now(),now()),('registered','system-key-registered','[]',now(),now()),
	('fixture-member','fixture-member',to_json($1::text),now(),now()),('keeper','keeper',to_json($2::text),now(),now())`,
		`[{"resource":{"type":"settings","id":"agents.agents"},"actions":[{"action":"manage"}]},{"resource":{"type":"page","id":"usage"},"actions":[{"action":"access"}]}]`,
		`[{"resource":{"type":"settings","id":"agents.prices"},"actions":[{"action":"read"}]}]`)
	exec(`INSERT INTO "user"(id,name,email,kind,created_at,updated_at) VALUES ('service','S','service@example.test','service',now(),now())`)
	exec(`INSERT INTO api_key_system_keys(identity_id,key_id,created_at,updated_at) VALUES ('registered','fixture',now(),now())`)
	exec(`INSERT INTO ag_model_services(name,title,provider,models,enabled,created_at,updated_at) VALUES
	('offline','Local','inert','[{"value":"a","label":"First"},{"kind":"chat","value":"b"},{"value":"vec","kind":"embedding"}]',true,now(),now()),
	('off','Disabled','inert','[{"value":"a"}]',false,now(),now())`)
	const chat = `SELECT string_agg(id||'/'||model,',' ORDER BY model) FROM ag_agents WHERE source='service'`
	const skills = `SELECT jsonb_array_length((grants::jsonb#>>'{}')::jsonb) FROM authorization_permission_sets WHERE key='fixture-member'`
	var first string
	for _, upstream := range []bool{false, true} {
		run(upstream, "apply", "")
		assert("201", `SELECT count(*) FROM api_key_prefix_exemptions`)
		assert("201", `SELECT count(*) FROM api_key_prefix_exemptions WHERE permission_set_key LIKE 'system-key-app-%'`)
		assert("4", skills)
		assert("1", `SELECT count(*) FROM ag_settings WHERE key='202611210001_ag_settings_grants' AND value::text LIKE '%fixture-member%'`)
		assert("2", `SELECT count(*) FROM ag_agents WHERE source='service' AND model IN ('a','b') AND owner_user_id='system'`)
		if upstream {
			assert(first, chat)
			assert("Retitled", `SELECT name FROM ag_agents WHERE source='service' AND model='a'`)
		} else {
			first = query(chat)
			exec(`UPDATE ag_agents SET name='Retitled',revision=revision+1 WHERE source='service' AND model='a'`)
		}
		exec(`UPDATE authorization_permission_sets SET key='renamed' WHERE id='app-201'`)
		run(!upstream, "rollback", "would forget 1 name")
		assert("201", `SELECT count(*) FROM api_key_prefix_exemptions`)
		assert("2", `SELECT count(*) FROM __nocobase_migrations WHERE batch=2`)
		assert("0", `SELECT count(*) FROM __nocobase_migrations WHERE name='202612020001_ag_chat_agents'`)
		assert("0", `SELECT count(*) FROM ag_agents WHERE source='service' AND model='b'`)
		assert("4", skills)
		exec(`UPDATE authorization_permission_sets SET key='system-key-app-201' WHERE id='app-201'`)
		run(!upstream, "rollback", "")
		assert("2", skills)
		assert("0", `SELECT count(*) FROM ag_settings WHERE key='202611210001_ag_settings_grants'`)
		assert("1", `SELECT count(*) FROM authorization_permission_sets WHERE key='keeper' AND grants::text LIKE '%agents.prices%'`)
		assert("1", `SELECT count(*) FROM ag_agents WHERE source='service' AND model='a' AND revision=2`)
		assert("0", `SELECT count(*) FROM ag_agents WHERE source='service' AND model='b'`)
		assert("1", `SELECT count(*) FROM ag_agent_changes WHERE id LIKE 'chat-%-added'`)
	}
}

func TestPostgresPendingRunnerRetirementInterop(t *testing.T) {
	for _, original := range []bool{false, true} {
		name := "Go"
		if original {
			name = "Original"
		}
		t.Run(name, func(t *testing.T) {
			query, exec, run := stockMigrationFixture(t)
			const ledger = `SELECT count(*) FROM __nocobase_migrations WHERE name='202610310001_ag_retire_pending_runner_agents'`
			exec(`UPDATE __nocobase_migrations SET batch=2 WHERE name='202610310001_ag_retire_pending_runner_agents'`)
			run(!original, "rollback", "")
			exec(`INSERT INTO ag_agents(id,name,owner_user_id,source,status,created_at,updated_at)
				SELECT 'pending-'||n,'Runner '||n,'owner','runner','pending',now(),now() FROM generate_series(1,411) n`)
			exec(`INSERT INTO ag_agents(id,name,owner_user_id,source,status,created_at,updated_at) VALUES
				('system-kept','System','owner','system','pending',now(),now()),('live-kept','Live','owner','runner','enabled',now(),now())`)
			exec(`INSERT INTO ag_chat_preferences(user_id,default_agent_id,updated_at) SELECT 'user-'||n,'pending-'||n,now() FROM generate_series(1,201) n`)
			exec(`INSERT INTO ag_agent_changes(id,agent_id,revision,action,actor_user_id,created_at,changes) VALUES
				('auto','pending-202',7,'created',NULL,now(),'[{"field":"name"}]'),('manual','pending-203',1,'created','owner',now(),'[]'),('edit','pending-204',2,'updated',NULL,now(),'[]')`)
			exec(`INSERT INTO ag_secret_audits(id,scope,scope_id,action,at) VALUES ('audit','agent','pending-205','removed',now()),('other','workdir','pending-206','created',now())`)
			exec(`INSERT INTO ag_conversations(id,user_id,title_source,category,source,last_message_at,created_at,updated_at,archived_at,fallback_from_agent_id) VALUES ('old','owner','manual','chat','web',now(),now(),now(),now(),'pending-207')`)
			exec(`INSERT INTO ag_runs(id,agent_id,subject_kind,subject_id,thread_scope,actor_user_id,status,created_at,updated_at) VALUES('old','pending-208','fixture','1','thread','owner','cancelled',now(),now())`)
			exec(`INSERT INTO ag_settings(key,value,updated_at) SELECT 'page-'||n,'{}',now() FROM generate_series(1,201) n`)
			exec(`INSERT INTO ag_settings(key,value,updated_at) VALUES ('z-keys','{"nested":[{"pending-209":["pending-210","contains pending-211"]}]}',now()),('z-encoded',to_json('{"value":"pending-212"}'::text),now()),('z-malformed',to_json('{bad'::text),now())`)
			run(original, "apply", "invalid JSON in agSettings.value")
			if query(ledger) != "0" || query(`SELECT count(*) FROM ag_agents WHERE source='runner' AND status='pending'`) != "411" || query(`SELECT count(*) FROM ag_agent_changes WHERE id='auto'`) != "1" {
				t.Fatal("invalid reference caused partial retirement")
			}
			exec(`DELETE FROM ag_settings WHERE key='z-malformed'`)
			run(original, "apply", "")
			assertRetired := func() {
				t.Helper()
				if query(`SELECT count(*) FROM ag_agents WHERE id LIKE 'pending-%'`) != "209" || query(`SELECT count(*) FROM ag_agents WHERE id LIKE 'pending-%' AND status='disabled' AND substr(id,9)::int NOT IN (202,206,211) AND substr(id,9)::int<=212`) != "209" || query(`SELECT count(*) FROM ag_agent_changes WHERE id='auto'`) != "0" || query(`SELECT count(*) FROM ag_agent_changes WHERE id IN ('manual','edit')`) != "2" || query(`SELECT count(*) FROM ag_agents WHERE (id='live-kept' AND status='enabled') OR (id='system-kept' AND status='pending')`) != "2" {
					t.Fatal("incorrect pending runner or audit classification")
				}
			}
			assertRetired()
			run(!original, "rollback", "")
			assertRetired()
			if query(ledger) != "0" {
				t.Fatal("retirement ledger survived rollback")
			}
			run(!original, "apply", "")
			assertRetired()
		})
	}
}

func TestPostgresRunnerDiscoveryInterop(t *testing.T) {
	query, exec, run := stockMigrationFixture(t)
	exec(`UPDATE __nocobase_migrations SET batch=2 WHERE name='202610240020_ag_runner_agents'`)
	run(false, "rollback", "")
	exec(`INSERT INTO ag_agents(id,name,owner_user_id,created_at,updated_at) VALUES('former','Former','owner',now(),now())`)
	exec(`INSERT INTO ag_runs(id,agent_id,subject_kind,subject_id,thread_scope,actor_user_id,status,created_at,updated_at) VALUES('old','former','fixture','1','thread','owner','queued',now(),now())`)
	exec(`INSERT INTO ag_run_requests(id,agent_id,subject_kind,subject_id,thread_scope,responsible_user_id,requested_by_user_id,input_type,input_actor_kind,input_actor_id,input_actor_name,input_text,expires_at,created_at,updated_at) VALUES ('request','former','fixture','1','thread','owner','caller','text','user','caller','Test','test',now(),now(),now())`)
	exec(`INSERT INTO ag_chat_preferences(user_id,default_agent_id,updated_at) VALUES ('owner','former',now())`)
	exec(`INSERT INTO ag_settings(key,value,updated_at) VALUES ('chat','{"defaultAgentId":"former"}',now())`)
	for _, upstream := range []bool{false, true} {
		run(upstream, "apply", "")
		if query(`SELECT count(*) FROM ag_agents WHERE id='former' AND status='disabled' AND deleted_at IS NOT NULL AND archived_at IS NOT NULL`) != "1" || query(`SELECT status FROM ag_runs WHERE id='old'`) != "cancelled" || query(`SELECT status FROM ag_run_requests WHERE id='request'`) != "withdrawn" || query(`SELECT default_agent_id IS NULL FROM ag_chat_preferences WHERE user_id='owner'`) != "true" || query(`SELECT (value::jsonb#>>'{}')::jsonb->'defaultAgentId' = 'null'::jsonb FROM ag_settings WHERE key='chat'`) != "true" {
			t.Fatal("legacy work remained eligible after switching to runner discovery")
		}
		run(!upstream, "rollback", "")
		if query(`SELECT archived_at IS NOT NULL FROM ag_agents WHERE id='former'`) != "true" || query(`SELECT status FROM ag_runs WHERE id='old'`) != "cancelled" {
			t.Fatal("rollback reactivated retired work")
		}
	}
}
