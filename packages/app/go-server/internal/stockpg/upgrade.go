package stockpg

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"nocobase.local/server/internal/migration"
	"nocobase.local/server/internal/stockdb"
	"nocobase.local/server/internal/stockdb/snapshot"
)

func upgrade(ctx context.Context, conn *sql.Conn, tx *sql.Tx, schema string, data snapshot.Snapshot, objects map[schemaObject]bool) (bool, error) {
	if !objects[schemaObject{"table", "__nocobase_migrations", ""}] {
		return false, fmt.Errorf("missing table __nocobase_migrations")
	}
	prior, err := readMigrations(ctx, tx, len(data.Migrations))
	if err != nil {
		return false, err
	}
	var pending []snapshot.Migration
	for _, m := range data.Migrations {
		if old, found := prior[m.Name]; !found {
			pending = append(pending, m)
		} else if old.Checksum != m.Checksum || old.Package != m.Package {
			return false, fmt.Errorf("migration %q has a different package or checksum", m.Name)
		}
	}
	if len(pending) == 0 {
		return false, validateExisting(ctx, tx, data, objects)
	}
	captured, err := stockTasks()
	if err != nil {
		return false, err
	}
	release, err := stockdb.PostgresReleasePending(data.Migrations, pending, func(name string) bool {
		return captured[name].Up != nil
	})
	if err != nil {
		return false, err
	}
	plan, err := stockdb.PostgresUpgradePlan(data.Migrations, release)
	if err != nil {
		return false, err
	}
	var batch int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(batch),0)+1 FROM __nocobase_migrations`).Scan(&batch); err != nil {
		return false, err
	}
	apply := func(tx *sql.Tx, m snapshot.Migration, started time.Time) error {
		task := captured[m.Name]
		var err error
		if len(plan) > 0 && plan[0].Source.Name == m.Name {
			if !task.NonTransactional {
				switch m.Name {
				case peopleIndexes, twoFactorMigration, rulesToStore, "202612150001_config_access_grants":
					err = task.Up(ctx, tx)
				default:
					err = applyStep(ctx, tx, data, plan[0], started)
				}
			}
			plan = plan[1:]
		} else if !task.NonTransactional {
			err = task.Up(ctx, tx)
		}
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO __nocobase_migrations(package_name,name,batch,checksum,executed_at,duration_ms) VALUES ($1,$2,$3,$4,$5,$6)`, m.Package, m.Name, batch, m.Checksum, started, time.Since(started).Milliseconds())
		return err
	}
	validate := func(tx *sql.Tx) error {
		objects, err := readObjects(ctx, tx, schema)
		if err != nil {
			return err
		}
		return validateExisting(ctx, tx, data, objects)
	}
	if !slices.ContainsFunc(pending, func(m snapshot.Migration) bool { return captured[m.Name].NonTransactional }) {
		for _, m := range pending {
			if err := apply(tx, m, time.Now().UTC()); err != nil {
				return false, fmt.Errorf("PostgreSQL migration %q: %w", m.Name, err)
			}
		}
		if err := validate(tx); err != nil {
			return false, err
		}
		return true, tx.Commit()
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	err = withSchema(ctx, conn, schema, func() error {
		for _, m := range pending {
			started := time.Now().UTC()
			if task := captured[m.Name]; task.NonTransactional {
				if err := task.Up(ctx, conn); err != nil {
					return fmt.Errorf("PostgreSQL migration %q: %w", m.Name, err)
				}
			}
			if err := upgradeTransaction(ctx, conn, func(tx *sql.Tx) error { return apply(tx, m, started) }); err != nil {
				return fmt.Errorf("PostgreSQL migration %q: %w", m.Name, err)
			}
		}
		return upgradeTransaction(ctx, conn, validate)
	})
	return err == nil, err
}

func upgradeTransaction(ctx context.Context, conn *sql.Conn, run func(*sql.Tx) error) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := run(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func applyStep(ctx context.Context, tx *sql.Tx, data snapshot.Snapshot, step stockdb.PostgresUpgradeStep, now time.Time) error {
	spec, ok := postgresSteps[step.Source.Name]
	if !ok {
		return fmt.Errorf("missing PostgreSQL migration implementation")
	}
	for _, q := range spec.statements {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	for _, obj := range data.Schema {
		table := obj.Table
		if obj.Type == "table" {
			table = obj.Name
		}
		if slices.Contains(spec.tables, table) || ((obj.Type == "index" || obj.Type == "constraint") && slices.Contains(spec.indexes, obj.Name)) {
			if _, err := tx.ExecContext(ctx, obj.SQL); err != nil {
				return fmt.Errorf("create %s %q: %w", obj.Type, obj.Name, err)
			}
		}
	}
	for _, name := range step.Created {
		idx := slices.IndexFunc(data.Collections, func(c snapshot.Collection) bool { return c.Name == name })
		if idx < 0 {
			return fmt.Errorf("missing collection %q", name)
		}
		if err := insertCollections(ctx, tx, data.Collections[idx:idx+1], now); err != nil {
			return err
		}
	}
	for name, fields := range step.Altered {
		idx := slices.IndexFunc(data.Collections, func(c snapshot.Collection) bool { return c.Name == name })
		if idx < 0 {
			return fmt.Errorf("missing collection %q", name)
		}
		if err := updateFields(ctx, tx, data.Collections[idx], fields, now); err != nil {
			return err
		}
	}
	if step.Grants != nil {
		return step.Grants(ctx, tx, now)
	}
	return nil
}

// Keep existing custom metadata and field order. New fields follow the upstream declaration order.
func updateFields(ctx context.Context, tx migration.Conn, collection snapshot.Collection, fields map[string]string, now time.Time) error {
	patch, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `WITH source AS (
 SELECT document::json AS doc FROM __nocobase_collection_metadata WHERE name=$1 FOR UPDATE
 ), changes AS (SELECT * FROM json_each_text($2::json)), merged AS (
 SELECT f.key,f.value,0 AS src,f.ord FROM source,json_each(doc->'fields') WITH ORDINALITY AS f(key,value,ord)
 WHERE NOT EXISTS (SELECT 1 FROM changes c WHERE c.key=f.key AND c.value='')
 UNION ALL
 SELECT f.key,f.value,1,f.ord FROM json_each($3::json->'fields') WITH ORDINALITY AS f(key,value,ord)
 JOIN changes c ON c.key=f.key AND c.value<>''
 ), updated AS (
 SELECT json_object_agg(k,CASE WHEN k='fields' THEN (SELECT json_object_agg(key,value ORDER BY src,ord) FROM merged) ELSE v END ORDER BY pos) AS doc
 FROM source,json_each(doc) WITH ORDINALITY AS original(k,v,pos)
 ) UPDATE __nocobase_collection_metadata SET document=updated.doc::text,revision=revision+1,updated_at=$4
 FROM source,updated WHERE name=$1 AND json_typeof(source.doc->'fields')='object'
 AND NOT EXISTS (SELECT 1 FROM changes c WHERE (source.doc->'fields'->c.key IS NULL) <> (c.value<>''))`, collection.Name, string(patch), collection.Document, now)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("unexpected field metadata in %q", collection.Name)
	}
	return nil
}
