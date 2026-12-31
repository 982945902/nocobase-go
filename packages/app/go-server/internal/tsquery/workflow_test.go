package tsquery

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"

	"nocobase.local/server/internal/moe"
	"nocobase.local/server/internal/script"
	"nocobase.local/server/internal/sqlsyntax"
)

func TestWorkflowRepositoryPostgres(t *testing.T) {
	legacy, db := repositoryFixture(t)
	adapter := NewWorkflow(db, sqlsyntax.PostgreSQL, legacy.catalog, []string{"workflowRows"})
	ctx := t.Context()
	call := func(tx *sql.Tx, expected, input string) {
		t.Helper()
		value, err := adapter.Workflow(ctx, tx, json.RawMessage(input))
		if err != nil || string(value) != expected {
			t.Fatalf("%s: got %s, %v; want %s", input, value, err, expected)
		}
	}
	const create = `{"table":"workflowRows","operation":"createOne","inTransaction":true,"values":{"key":"sample","payload":{"members":["one",null]},"dueAt":"2026-12-28T08:00:00+08:00"}}`
	const record = `{"active":true,"attempts":0,"dueAt":"2026-12-28T00:00:00.000Z","id":"1","key":"sample","payload":{"members":["one",null]}}`
	const count = `{"table":"workflowRows","operation":"count","inTransaction":false}`
	for _, request := range []string{
		`{"table":"brokerOrders","operation":"count","inTransaction":false}`,
		`{"table":"workflowRows","operation":"count"}`,
		`{"table":"workflowRows","operation":"count","inTransaction":false,"query":"SELECT 1"}`,
		`{"table":"workflowRows","operation":"findOne","inTransaction":false,"filter":{"kind":"filter","version":1,"root":{"kind":"group","logic":"and","items":[{"kind":"condition","path":["orders","id"],"operator":"$eq","value":1}]}}}`,
		create,
	} {
		if _, err := adapter.Workflow(ctx, nil, json.RawMessage(request)); err == nil {
			t.Fatalf("accepted forbidden request %s", request)
		}
	}
	if _, err := adapter.Execute(ctx, json.RawMessage(`{"table":"workflowRows","operation":"select","all":true}`)); err == nil {
		t.Fatal("workflow grant leaked into the structured query adapter")
	}

	tx, err := adapter.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	call(tx, `{"createdTargets":[],"record":`+record+`}`, create)
	call(tx, `0`, count)
	if _, err := adapter.Workflow(ctx, tx, json.RawMessage(create)); err == nil || !strings.HasSuffix(err.Error(), "(SQLSTATE 23505)") || strings.Contains(err.Error(), "sample") {
		t.Fatalf("expected sanitized unique violation, got %v", err)
	}
	call(tx, record, `{"table":"workflowRows","operation":"findOne","inTransaction":true,"filter":{"id":1}}`)
	call(tx, `{"updatedCount":1}`, `{"table":"workflowRows","operation":"updateMany","inTransaction":true,"filter":{"kind":"filter","version":1,"root":{"kind":"group","logic":"and","items":[{"kind":"condition","path":["active"],"operator":"$isTruly"},{"kind":"group","logic":"or","items":[{"kind":"condition","path":["dueAt"],"operator":"$dateBefore","value":"2026-12-29T00:00:00Z"},{"kind":"condition","path":["dueAt"],"operator":"$empty"}]}]}},"values":{"dueAt":null},"increments":{"attempts":1}}`)
	call(tx, `{"updatedCount":0}`, `{"table":"workflowRows","operation":"updateMany","inTransaction":true,"filter":{"id":"1","attempts":0},"values":{"active":false}}`)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	call(nil, `[{"active":true,"attempts":1,"dueAt":null,"id":"1","key":"sample","payload":{"members":["one",null]}}]`, `{"table":"workflowRows","operation":"findMany","inTransaction":false,"limit":1,"offset":0}`)
	call(nil, `{"deletedCount":1}`, `{"table":"workflowRows","operation":"deleteMany","inTransaction":false,"filter":{"attempts":1}}`)
	call(nil, `0`, count)
}

func TestWorkflowJavaScriptSavepointsPostgres(t *testing.T) {
	legacy, db := repositoryFixture(t)
	adapter := NewWorkflow(db, sqlsyntax.PostgreSQL, legacy.catalog, []string{"workflowRows"})
	source := strings.Replace(Module, "import { createServiceToken } from '@nocobase/service-provider';", "const createServiceToken = (name) => Symbol(name);", 1)
	source += `
		async function exercise() {
			installWorkflowDatabase();
			const root = databaseManager.connection(undefined);
			const callbacks = [];
			let escaped;
			const rollbacks = [];
			await root.transaction(async (outer) => {
				const client = await outer.client();
				if (outer.name !== root.name || !client.isTransaction || client.isCompleted()) throw new Error('invalid transaction identity');
				outer.afterCommit(() => { callbacks.push('outer'); });
				await outer.transaction(async (inner) => {
					escaped = inner.repository('workflowRows');
					await escaped.createOne({values: {key: 'kept'}});
					inner.afterCommit(async () => {
						if (!(await root.repository('workflowRows').exists({filter: {key: 'kept'}}))) throw new Error('afterCommit ran before commit');
						callbacks.push('inner');
					});
				});
				try {
					await outer.transaction(async (inner) => {
						await inner.repository('workflowRows').createOne({values: {key: 'discarded'}});
						inner.afterCommit(() => { callbacks.push('discarded'); });
						inner.afterRollback(error => { rollbacks.push(error.code); });
						await inner.repository('workflowRows').createOne({values: {key: 'kept'}});
					});
					throw new Error('nested failure was missed');
				} catch (error) {
					if (error.code !== '23505') throw error;
				}
				if (await outer.repository('workflowRows').count() !== 1 || callbacks.length !== 0) throw new Error('savepoint or deferred callback failed');
			});
			try {
				await escaped.findOne({filter: {key:'kept'}});
				throw new Error('escaped transaction accepted');
			} catch (error) {
				if (error.message !== 'The database transaction is no longer active') throw error;
			}
			if (callbacks.join(',') !== 'outer,inner') throw new Error('unexpected callbacks: ' + callbacks.join(','));
			await Promise.all([
				root.transaction(async outer => {
					await outer.repository('workflowRows').createOne({values: {key: 'pending'}});
					await outer.transaction(async inner => {
						inner.afterRollback(error => rollbacks.push(error.message));
					});
					await Promise.resolve();
					throw new Error('abort first');
				}).catch(error => { if (error.message !== 'abort first') throw error; }),
				root.transaction(async other => {
					if (await other.repository('workflowRows').exists({filter: {key:'pending'}})) throw new Error('dirty read');
					await other.repository('workflowRows').createOne({values: {key:'parallel'}});
				}),
			]);
			if (await root.repository('workflowRows').exists({filter: {key:'pending'}}) || !(await root.repository('workflowRows').exists({filter: {key:'parallel'}}))) throw new Error('transaction outcome crossed roots');
			if (rollbacks.join(',') !== '23505,abort first') throw new Error('wrong rollback scope: ' + rollbacks.join(','));
			const rows = databaseManager.repository('workflowRows');
			const result = await rows.upsertOne({filter: {key:'kept'}, create: {key:'kept'}, update: {attempts: number => number.increment(1)}});
			return result.record.attempts;
		}
		export function run() {
			const output = {};
			exercise().then((value) => { output.value = value; }, (error) => { output.error = error.message; });
			return output;
		}
	`
	program, err := (moe.Compiler{}).Compile("workflow.js", source, "run")
	if err != nil {
		t.Fatal(err)
	}
	var transactions Transactions
	defer transactions.Close()
	host := func(ctx context.Context, method string, payload json.RawMessage) (json.RawMessage, error) {
		return transactions.Call(ctx, adapter, method, payload)
	}
	instance, err := program.(script.HostInstantiator).InstantiateWithHost(t.Context(), host)
	if err != nil {
		t.Fatal(err)
	}
	defer instance.Close()
	out, err := instance.Invoke(t.Context(), json.RawMessage(`null`))
	if err != nil || string(out) != `{"value":1}` {
		t.Fatalf("workflow returned %s, %v", out, err)
	}
}
