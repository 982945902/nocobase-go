package tsdatabase

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"nocobase.local/server/internal/migration"
)

// The captured builder operations are atomic individually, never as a group with
// their backfills. Determine progress from the schema, not an extra ledger.
func autocommitMigration(owner string, item task) (migration.Migration, error) {
	if !item.NonTransactional || item.Irreversible || item.Up != nil || item.Down != nil || item.Callback != "" || item.Conditional != "" {
		return migration.Migration{}, fmt.Errorf("invalid stock autocommit migration %q", item.Name)
	}
	var invalid error
	operation := func(plan map[string][]step, key string) []step {
		steps := plan[key]
		if len(steps) != 1 || len(steps[0].Exec) == 0 {
			invalid = fmt.Errorf("missing schema step %s in %s", key, item.Name)
		}
		return steps
	}
	up, down := item.WorkflowUp, item.WorkflowDown
	field := func(collection, add, drop string, adding bool) migration.Action {
		forward, reverse := up, down
		if collection == "scheduleOccurrences" && item.Name == "202612190002_scheduler_run_limits" {
			forward, reverse = down, up
		}
		create, remove := operation(forward, add), operation(reverse, drop)
		if invalid != nil {
			return nil
		}
		exec := create[0].Exec
		patch := exec[len(exec)-1]
		var fields map[string]struct {
			Type string `json:"type"`
		}
		if len(patch.Args) < 3 || patch.Args[0] != collection || json.Unmarshal([]byte(fmt.Sprint(patch.Args[2])), &fields) != nil || len(fields) == 0 {
			invalid = fmt.Errorf("missing field definitions for %s in %s", collection, item.Name)
			return nil
		}
		steps := remove
		if adding {
			steps = create
		}
		table := physicalName(collection)
		return func(ctx context.Context, conn migration.Conn) error {
			return migration.AtomicStep(ctx, conn, func(ctx context.Context, tx migration.Conn) error {
				var present int
				for name, field := range fields {
					var actual, logical sql.NullString
					err := tx.QueryRowContext(ctx, `SELECT (SELECT format_type(a.atttypid,a.atttypmod) FROM pg_attribute a JOIN pg_class c ON a.attrelid=c.oid WHERE c.relnamespace=current_schema()::regnamespace AND c.relname=$1 AND a.attname=$2 AND NOT a.attisdropped), document::jsonb->'fields'->$3::text->>'type' FROM __nocobase_collection_metadata WHERE name=$4`, table, physicalName(name), name, collection).Scan(&actual, &logical)
					if err != nil {
						return err
					}
					if !actual.Valid && !logical.Valid {
						continue
					}
					typ := pgBackfillTypes[field.Type]
					if name == "day" {
						typ = "character varying(10)"
					}
					if typ == "" || typ != actual.String || logical.String != field.Type {
						return fmt.Errorf("incompatible field %s.%s", collection, name)
					}
					present++
				}
				if present != 0 && present != len(fields) {
					return fmt.Errorf("incomplete field group in %s", collection)
				}
				if (present != 0) == adding {
					return nil
				}
				if !adding && collection == "scheduleOccurrences" && item.Name == "202612190002_scheduler_run_limits" {
					if ok, err := ownedIndex(ctx, tx, table, "schedule_occurrences_target_reference_idx"); err != nil || !ok {
						if err != nil {
							return err
						}
						return fmt.Errorf("missing target reference index")
					}
				}
				return action(steps)(ctx, tx)
			})
		}
	}
	indexGroup := func(table, marker string, adding bool, plan map[string][]step, keys ...string) migration.Action {
		var steps []step
		for _, key := range keys {
			steps = append(steps, operation(plan, key)...)
		}
		return func(ctx context.Context, conn migration.Conn) error {
			return migration.AtomicStep(ctx, conn, func(ctx context.Context, tx migration.Conn) error {
				present, err := ownedIndex(ctx, tx, table, marker)
				if err != nil || present == adding {
					return err
				}
				for _, part := range steps {
					for i, statement := range part.Exec {
						if idx, drop := strings.CutPrefix(statement.SQL, `drop index "`); drop {
							exists, err := ownedIndex(ctx, tx, table, strings.TrimSuffix(idx, `"`))
							if err != nil {
								return err
							}
							if !exists {
								continue
							}
						}
						if err := action([]step{{Exec: part.Exec[i : i+1]}})(ctx, tx); err != nil {
							return err
						}
					}
				}
				return nil
			})
		}
	}
	sequence := func(steps ...migration.Action) migration.Action {
		return func(ctx context.Context, conn migration.Conn) error {
			for _, run := range steps {
				if err := run(ctx, conn); err != nil {
					return err
				}
			}
			return nil
		}
	}
	m := migration.Migration{Source: item.source(owner), NonTransactional: true}
	const definitions = "alterCollection:scheduleDefinitions"
	const occurrences = "alterCollection:scheduleOccurrences"
	const runs = "alterCollection:agRuns"
	switch item.Name {
	case "202611290001_ag_usage_report_fields":
		day := func(add bool) migration.Action {
			return field("agRunUsage", "alterCollection:agRunUsage", "dropField:agRunUsage:day", add)
		}
		duration := func(add bool) migration.Action { return field("agRuns", runs, "dropField:agRuns:durationMs", add) }
		m.Up = sequence(day(true), duration(true), usagePages("ag_run_usage", "day", utcUsageDay), usagePages("ag_runs", "duration_ms", runDuration))
		m.Down = sequence(duration(false), day(false))
	case "202612110001_ag_model_usage_day":
		day := func(add bool) migration.Action {
			return field("agModelUsage", "alterCollection:agModelUsage", "dropField:agModelUsage:day", add)
		}
		m.Up = sequence(day(true), usagePages("ag_model_usage", "day", utcUsageDay))
		m.Down = day(false)
	case "202611300002_ag_run_context_snapshot":
		m.Up = sequence(field("agRuns", runs, runs, true), backfillContext)
		m.Down = field("agRuns", runs, runs, false)
	case "202612190001_scheduler_governor":
		const defIndex = "schedule_definitions_scope_job_unique"
		const occIndex = "schedule_occurrences_schedule_status_idx"
		defs := func(add bool) migration.Action {
			return field("scheduleDefinitions", definitions, definitions+":2", add)
		}
		occ := func(add bool) migration.Action {
			return field("scheduleOccurrences", occurrences, occurrences+":2", add)
		}
		m.Up = sequence(defs(true), scheduleRows(false), indexGroup("schedule_definitions", defIndex, true, up, definitions+":2"), occ(true), indexGroup("schedule_occurrences", occIndex, true, up, occurrences+":2"))
		m.Down = sequence(indexGroup("schedule_occurrences", occIndex, false, down, occurrences), occ(false), indexGroup("schedule_definitions", defIndex, false, down, definitions), defs(false))
	case "202612190002_scheduler_run_limits":
		defs := func(add bool) migration.Action { return field("scheduleDefinitions", definitions, definitions, add) }
		occ := func(add bool) migration.Action { return field("scheduleOccurrences", occurrences, occurrences, add) }
		m.Up = sequence(defs(true), scheduleRows(true), occ(false))
		m.Down = sequence(occ(true), indexGroup("schedule_occurrences", "schedule_occurrences_target_reference_idx", true, down, occurrences+":2", occurrences+":3", occurrences+":4", occurrences+":5"), defs(false))
	default:
		return migration.Migration{}, fmt.Errorf("unknown PostgreSQL autocommit migration %q", item.Name)
	}
	return m, invalid
}

var pgBackfillTypes = map[string]string{"string": "character varying(255)", "integer": "integer", "bigInt": "bigint", "text": "text", "boolean": "boolean", "datetimeTz": "timestamp(3) with time zone", "double": "double precision"}

func ownedIndex(ctx context.Context, conn migration.Conn, table, name string) (bool, error) {
	var owner string
	err := conn.QueryRowContext(ctx, `SELECT tablename FROM pg_indexes WHERE schemaname=current_schema() AND indexname=$1`, name).Scan(&owner)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if owner != table {
		return false, fmt.Errorf("index %q is not owned by %q", name, table)
	}
	return true, nil
}

const utcUsageDay = `to_char(t.created_at AT TIME ZONE 'UTC','YYYY-MM-DD')`
const runDuration = `CASE WHEN t.started_at IS NOT NULL AND t.finished_at IS NOT NULL THEN greatest(0,extract(epoch FROM t.finished_at-t.started_at)*1000)::bigint END`

func usagePages(table, field, expression string) migration.Action {
	stmt := `WITH page AS MATERIALIZED (SELECT id FROM ` + table + ` WHERE ($1::text IS NULL OR id>$1) ORDER BY id LIMIT 333),
	changed AS (UPDATE ` + table + ` t SET ` + field + `=` + expression + ` FROM page WHERE t.id=page.id AND t.` + field + ` IS NULL AND ` + expression + ` IS NOT NULL)
	SELECT max(id),count(*) FROM page`
	return func(ctx context.Context, conn migration.Conn) error {
		var cursor sql.NullString
		for {
			var count int
			if err := conn.QueryRowContext(ctx, stmt, cursor).Scan(&cursor, &count); err != nil {
				return err
			}
			if count < 333 {
				return nil
			}
		}
	}
}

func scheduleRows(limits bool) migration.Action {
	filter := `scope IS NULL`
	update := `UPDATE schedule_definitions SET scope='@nocobase/app-plugin-scheduler', job_name=replace(replace(key,'%','%25'),':','%3A'),visibility='business',pausable=true,manual_trigger=false WHERE id=$1`
	if limits {
		filter = `scheduled_count=0 AND run_count>0`
		update = `UPDATE schedule_definitions SET scheduled_count=run_count WHERE id=$1 AND scheduled_count=0`
	}
	return func(ctx context.Context, conn migration.Conn) error {
		for {
			rows, err := conn.QueryContext(ctx, `SELECT id FROM schedule_definitions WHERE `+filter+` ORDER BY id LIMIT 500`)
			if err != nil {
				return err
			}
			var ids []string
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					rows.Close()
					return err
				}
				ids = append(ids, id)
			}
			if err := rows.Err(); err != nil {
				return err
			}
			if len(ids) == 0 {
				return nil
			}
			for _, id := range ids {
				if _, err := conn.ExecContext(ctx, update, id); err != nil {
					return err
				}
			}
		}
	}
}
