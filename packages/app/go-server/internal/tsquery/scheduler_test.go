package tsquery

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"

	"nocobase.local/server/internal/moe"
	"nocobase.local/server/internal/script"
)

func schedulerFixture(t *testing.T) (*Adapter, *Adapter, *sql.DB) {
	t.Helper()
	ordinary, db := repositoryFixture(t)
	_, err := db.ExecContext(t.Context(), `
		CREATE TABLE schedule_definitions (
			id varchar(255) PRIMARY KEY, app_name varchar(255) NOT NULL, key varchar(255), source_type varchar(255),
			title varchar(255), description text, definition_hash varchar(255), cron varchar(255), timezone varchar(255),
			from_date timestamptz(3), to_date timestamptz(3), run_limit integer, enabled boolean DEFAULT true,
			target_type varchar(255), target_config json NOT NULL, lifecycle_state varchar(255) DEFAULT 'active',
			inactive_reason varchar(255), deactivated_at timestamptz(3), sync_status varchar(255), sync_error text,
			last_seen_manifest text, created_at timestamptz(3), updated_at timestamptz(3), next_run_at timestamptz(3),
			last_run_at timestamptz(3), run_count integer, applied_limit integer, last_occurrence_id varchar(255),
			scope varchar(255), job_name varchar(255), backend_name varchar(255), visibility varchar(255) NOT NULL DEFAULT 'business',
			title_i18n text, description_i18n text, every_ms integer, overlap varchar(255), pausable boolean,
			manual_trigger boolean, active_lease_token varchar(255), active_occurrence_id varchar(255),
			lease_expires_at timestamptz(3), scheduled_count integer
		);
		CREATE TABLE schedule_occurrences (
			id varchar(255) PRIMARY KEY, schedule_id varchar(255) NOT NULL, definition_hash varchar(255),
			status varchar(255), reason varchar(255), target_type varchar(255), target_receipt json,
			target_reference_type varchar(255), target_reference_id varchar(255), result_summary json,
			execution_count integer, started_at timestamptz(3), last_started_at timestamptz(3),
			accepted_at timestamptz(3), last_observed_at timestamptz(3), finished_at timestamptz(3),
			created_at timestamptz(3), updated_at timestamptz(3), scheduled_at timestamptz(3),
			trigger_type varchar(255), duration_ms integer, triggered_by_user_id varchar(255),
			lease_token varchar(255), lease_expires_at timestamptz(3), attempt integer
		);
		INSERT INTO schedule_definitions
			(id, app_name, title, target_config, last_occurrence_id, overlap, active_lease_token, active_occurrence_id, lease_expires_at, visibility) VALUES
			('owned', 'app-a', 'Owned', '{"secret":"config-a"}', 'running-other', 'skip', 'old-token', 'earlier', '2026-12-01 00:00:00+00', 'business'),
			('other', 'app-b', 'Other', '{"secret":"config-b"}', 'running-other', 'skip', NULL, NULL, NULL, 'system'),
			('hidden', 'app-a', 'Hidden', '{}', 'hidden-run', 'skip', NULL, NULL, NULL, 'internal');
		INSERT INTO schedule_occurrences
			(id, schedule_id, status, lease_token, target_receipt, result_summary, scheduled_at) VALUES
			('running-owned', 'owned', 'running', 'old-token', '{"secret":"receipt-a"}', '{"public":true}', '2026-12-01 00:00:00+00'),
			('done-owned', 'owned', 'succeeded', NULL, NULL, NULL, '2026-12-02 00:00:00+00'),
			('running-other', 'other', 'failed', NULL, '{"secret":"receipt-b"}', NULL, '2026-12-01 00:00:00+00'),
			('hidden-run', 'hidden', 'failed', NULL, NULL, NULL, '2026-12-01 00:00:00+00'),
			('orphan-run', 'missing', 'pending', NULL, NULL, NULL, '2026-12-01 00:00:00+00');
	`)
	if err != nil {
		t.Fatal(err)
	}
	return NewScheduler(db, "app-a"), ordinary, db
}

func TestSchedulerIsolationPostgres(t *testing.T) {
	adapter, ordinary, db := schedulerFixture(t)
	ctx := t.Context()
	want := func(input, expected string) {
		t.Helper()
		out, err := adapter.Execute(ctx, json.RawMessage(input))
		if err != nil {
			t.Fatal(err)
		}
		got, err := json.Marshal(out)
		if err != nil || string(got) != expected {
			t.Fatalf("%s returned %s, %v; want %s", input, got, err, expected)
		}
	}
	want(`{"operation":"select","table":"schedule_definitions","columns":["id"]}`, `[{"id":"owned"}]`)
	want(`{"operation":"select","table":"schedule_occurrences","columns":["id"],"order":[{"column":"id","direction":"asc"}]}`, `[{"id":"done-owned"},{"id":"running-owned"}]`)
	want(`{"operation":"update","table":"schedule_definitions","values":{"lifecycleState":"inactive"},"where":[{"column":"id","operator":"in","value":["other","hidden"]}]}`, `{"updatedCount":0}`)
	want(`{"operation":"update","table":"schedule_occurrences","values":{"status":"interrupted"},"where":[{"column":"id","operator":"in","value":["orphan-run","running-other","hidden-run","done-owned"]}]}`, `{"updatedCount":1}`)
	want(`{"operation":"delete","table":"schedule_occurrences","where":[{"column":"id","operator":"in","value":["running-other","orphan-run","hidden-run","done-owned"]}]}`, `{"deletedCount":1}`)
	want(`{"operation":"insert","table":"schedule_occurrences","values":{"id":"manual-owned","scheduleId":"owned","status":"pending","scheduledAt":"2026-12-03T00:00:00Z"}}`, `{"insertedCount":1,"rows":[]}`)
	for _, input := range []string{
		`{"operation":"select","table":"broker_orders","columns":["id"]}`,
		`{"operation":"select","table":"schedule_definitions","columns":["targetConfig"]}`,
		`{"operation":"select","table":"schedule_occurrences","columns":["id"],"where":[{"column":"targetReceipt","operator":"is not","value":null}]}`,
		`{"operation":"select","table":"schedule_occurrences as o","columns":["d.targetConfig as harmless"],"join":{"table":"schedule_definitions as d","left":"d.id","right":"o.scheduleId"}}`,
		`{"operation":"select","table":"schedule_occurrences as o","columns":["o.id"],"join":{"table":"schedule_definitions as d","left":"o.id","right":"d.lastOccurrenceId"}}`,
		`{"operation":"insert","table":"schedule_definitions","values":{"id":"wrong-app","appName":"app-b","targetConfig":"{}"}}`,
		`{"operation":"insert","table":"schedule_occurrences","values":{"id":"manual-other","scheduleId":"other","status":"pending"}}`,
		`{"operation":"insert","table":"schedule_occurrences","values":{"id":"manual-orphan","scheduleId":"missing","status":"pending"}}`,
		`{"operation":"insert","table":"schedule_occurrences","values":{"id":"manual-hidden","scheduleId":"hidden","status":"pending"}}`,
		`{"operation":"insert","table":"schedule_definitions","values":{"id":"internal-def","appName":"app-a","visibility":"internal","targetConfig":"{}"}}`,
		`{"operation":"update","table":"schedule_definitions","values":{"visibility":"internal"},"where":[{"column":"id","operator":"=","value":"owned"}]}`,
		`{"operation":"update","table":"schedule_definitions","values":{"appName":"app-b"},"where":[{"column":"id","operator":"=","value":"owned"}]}`,
		`{"operation":"update","table":"schedule_occurrences","values":{"scheduleId":"other"},"where":[{"column":"id","operator":"=","value":"running-owned"}]}`,
		`{"operation":"update","table":"schedule_occurrences","values":{"targetReceipt":{"secret":true}},"where":[{"column":"id","operator":"=","value":"running-owned"}]}`,
		`{"operation":"update","table":"schedule_occurrences","values":{"targetReceipt":null},"where":[{"column":"targetReceipt","operator":"is not","value":null}]}`,
		`{"operation":"select","table":"schedule_definitions","columns":["id"],"sql":"SELECT 1"}`,
	} {
		if _, err := adapter.Execute(ctx, json.RawMessage(input)); err == nil {
			t.Fatalf("scheduler accepted %s", input)
		}
	}
	for _, input := range []string{
		`{"operation":"select","table":"schedule_definitions","columns":["id"]}`,
		`{"operation":"select","table":"brokerOrders","columns":["orderId"],"where":[{"not":{"column":"status","operator":"=","value":"paid"}}]}`,
		`{"operation":"select","table":"brokerOrders","columns":["orderId"],"where":[{"column":"status","operator":"not in","value":["paid"]}]}`,
	} {
		if _, err := ordinary.Execute(ctx, json.RawMessage(input)); err == nil {
			t.Fatalf("ordinary adapter accepted %s", input)
		}
	}
	var ownedReceipt, otherReceipt, orphanStatus, hiddenState, hiddenStatus string
	if err := db.QueryRowContext(ctx, `SELECT
		(SELECT target_receipt->>'secret' FROM schedule_occurrences WHERE id = 'running-owned'),
		(SELECT target_receipt->>'secret' FROM schedule_occurrences WHERE id = 'running-other'),
		(SELECT status FROM schedule_occurrences WHERE id = 'orphan-run'),
		(SELECT lifecycle_state FROM schedule_definitions WHERE id = 'hidden'),
		(SELECT status FROM schedule_occurrences WHERE id = 'hidden-run')`).Scan(&ownedReceipt, &otherReceipt, &orphanStatus, &hiddenState, &hiddenStatus);
		err != nil || ownedReceipt != "receipt-a" || otherReceipt != "receipt-b" || orphanStatus != "pending" || hiddenState != "active" || hiddenStatus != "failed" {
		t.Fatalf("isolated data changed: owned=%q other=%q orphan=%q hidden definition=%q hidden run=%q err=%v", ownedReceipt, otherReceipt, orphanStatus, hiddenState, hiddenStatus, err)
	}
	want(`{"operation":"insert","table":"schedule_definitions","values":{"id":"visible-system","appName":"app-a","visibility":"system","targetConfig":"{}"}}`, `{"insertedCount":1,"rows":[]}`)
	want(`{"operation":"select","table":"schedule_definitions","columns":["id"],"where":[{"column":"visibility","operator":"=","value":"system"}]}`, `[{"id":"visible-system"}]`)
}

func TestSchedulerQueriesAndRollbackPostgres(t *testing.T) {
	adapter, _, db := schedulerFixture(t)
	source := strings.Replace(Module, "import { createServiceToken } from '@nocobase/service-provider';", "const createServiceToken = (name) => Symbol(name);", 1)
	source += `
		async function exercise() {
			installSchedulerDatabase();
			const def = 'schedule_definitions', occ = 'schedule_occurrences';
			const query = databaseManager.query();
			const definitions = await query.selectFrom(def).selectAll().execute();
			if (definitions.length !== 1 || definitions[0].id !== 'owned' || 'targetConfig' in definitions[0]) throw new Error('definition projection');
			const next = new Date('2026-12-03T00:00:00Z');
			const runs = () => query.selectFrom(occ + ' as o').innerJoin(def + ' as d', 'd.id', 'o.scheduleId');
			const list = await runs().selectAll('o').select(['d.title as scheduleTitle', 'd.leaseExpiresAt as definitionLeaseExpiresAt'])
				.where(eb => eb.and([
					eb('o.status', '=', 'running'),
					eb.or([eb('d.activeOccurrenceId', '<>', eb.ref('o.id')), eb('o.leaseExpiresAt', '<=', next)]),
					eb.not(eb('d.appName', '=', 'app-b')),
				])).orderBy('o.id').limit(5).execute();
			if (list.length !== 1 || list[0].id !== 'running-owned' || list[0].scheduleTitle !== 'Owned' || list[0].definitionLeaseExpiresAt !== '2026-12-01T00:00:00.000Z' || list[0].resultSummary.public !== true || 'targetReceipt' in list[0]) throw new Error('joined projection');
			const attention = await query.selectFrom(def + ' as d').innerJoin(occ + ' as o', 'o.id', 'd.lastOccurrenceId')
				.select(eb => [eb.fn.countAll().as('total')]).executeTakeFirst();
			if (Number(attention.total) !== 0) throw new Error('foreign last occurrence leaked through join');
			const crowded = await runs().select(eb => ['o.scheduleId as scheduleId', eb.fn.countAll().as('total')])
				.where('o.status', 'not in', ['pending']).groupBy('o.scheduleId').having(eb => eb(eb.fn.countAll(), '>', 1)).execute();
			if (crowded.length !== 1 || crowded[0].scheduleId !== 'owned' || Number(crowded[0].total) !== 2) throw new Error('grouped history');
			const ids = await runs().where('o.scheduledAt', '<', next).orderBy('o.id').limit(1).pluck('o.id');
			if (ids.join(',') !== 'done-owned') throw new Error('qualified pluck');
			const read = (q) => q.selectFrom(occ).select('status').where('id', '=', 'running-owned').executeTakeFirst();
			try {
				await databaseManager.transaction(async connection => {
					const unlocked = await connection.query.updateTable(def).set({activeLeaseToken: null, activeOccurrenceId: null, leaseExpiresAt: null})
						.where('id', '=', 'owned').where('activeLeaseToken', '=', 'old-token').where('leaseExpiresAt', '<=', next).execute();
					const closed = await connection.query.updateTable(occ).set({status: 'interrupted', finishedAt: next, targetReceipt: null})
						.where('id', '=', 'running-owned').where('status', '=', 'running').execute();
					const raced = await connection.query.updateTable(occ).set({status: 'succeeded'})
						.where('id', '=', 'running-owned').where('status', '=', 'running').execute();
					if (unlocked.updatedCount !== 1 || closed.updatedCount !== 1 || raced.updatedCount !== 0 || (await read(connection.query)).status !== 'interrupted') throw new Error('conditional writes');
					if ((await read(query)).status !== 'running') throw new Error('uncommitted status escaped');
					throw new Error('rollback marker');
				});
				throw new Error('rollback marker was swallowed');
			} catch (error) {
				if (error.message !== 'rollback marker') throw error;
			}
			const definition = await query.selectFrom(def).select('activeLeaseToken').where('id', '=', 'owned').executeTakeFirst();
			if ((await read(query)).status !== 'running' || definition.activeLeaseToken !== 'old-token') throw new Error('rollback lost data');
			return true;
		}
		export function run() {
			const output = {};
			exercise().then(value => { output.value = value; }, error => { output.error = error.message; });
			return output;
		}
	`
	program, err := (moe.Compiler{}).Compile("scheduler-query.js", source, "run")
	if err != nil {
		t.Fatal(err)
	}
	var transactions Transactions
	defer transactions.Close()
	host := func(ctx context.Context, method string, payload json.RawMessage) (json.RawMessage, error) {
		if method == "tsquery.execute" {
			value, err := adapter.Execute(ctx, payload)
			if err != nil {
				return nil, err
			}
			return json.Marshal(value)
		}
		return transactions.Call(ctx, adapter, method, payload)
	}
	instance, err := program.(script.HostInstantiator).InstantiateWithHost(t.Context(), host)
	if err != nil {
		t.Fatal(err)
	}
	defer instance.Close()
	out, err := instance.Invoke(t.Context(), json.RawMessage(`null`))
	if err != nil || string(out) != `{"value":true}` {
		t.Fatalf("scheduler query returned %s, %v", out, err)
	}
	var receipt string
	if err := db.QueryRowContext(t.Context(), `SELECT target_receipt->>'secret' FROM schedule_occurrences WHERE id = 'running-owned'`).Scan(&receipt); err != nil || receipt != "receipt-a" {
		t.Fatalf("scheduler rollback failed to restore receipt: %q, %v", receipt, err)
	}
}
