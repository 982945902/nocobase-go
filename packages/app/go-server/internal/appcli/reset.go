package appcli

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/migration"
)

func (d taskDatabases) reset(ctx context.Context, result *commandResult, o options) error {
	preview := o.dryRun || !o.force
	samples := d.cfg.App.SampleData
	var resetConnections []string
	prepare := func(dryRun bool) error {
		for i := range result.Results {
			task := &result.Results[i]
			if task.Status == "skipped" || task.Kind != "migrations" {
				continue
			}
			db, err := d.open(ctx, task.Connection)
			if err == nil {
				err = resetPostgresSchema(ctx, db.pool, dryRun)
			}
			if err != nil {
				for j := range result.Results {
					if result.Results[j].Status == "not-run" {
						result.Results[j].Reason = "preparation-failed"
					}
				}
				task.Status, task.Reason, task.Error = "failed", "", err.Error()
				return err
			}
			if !dryRun {
				resetConnections = append(resetConnections, task.Connection)
			}
		}
		return nil
	}
	if err := prepare(true); err != nil {
		return err
	}
	if !preview {
		if err := prepare(false); err != nil {
			result.ResetConnections = resetConnections
			return err
		}
	}
	err := d.runPhase(ctx, result, "reset", preview, func(task *taskResult, db taskDatabase) error {
		task.Fresh = true
		if !preview {
			if task.Kind == "seeds" {
				return db.seed(ctx, task, migration.SeedOptions{SamplesEnabled: samples})
			}
			return db.apply(ctx, db.pool, task)
		}
		pending, skipped := db.pendingTasks(task.Kind, nil, samples)
		task.Pending = &pending
		if task.Kind == "seeds" {
			task.SkippedSamples = &skipped
		}
		return nil
	})
	if err != nil {
		result.ResetConnections = resetConnections
	}
	if preview && err == nil {
		result.buildPlan("reset")
		if !o.dryRun {
			return forceRequired("Reset")
		}
	}
	return err
}

// Reset supports ordinary and partitioned tables and sequences in the current
// managed schema. PostgreSQL removes their internal objects. Other standalone
// objects require their own dependency-aware drop plan and are refused.
func resetPostgresSchema(ctx context.Context, db *sql.DB, preview bool) error {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: preview})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	schema, err := database.OwnedPostgresSchema(ctx, tx)
	if err != nil {
		return err
	}
	if !preview {
		// Use the same PostgreSQL advisory lock as the stock installer while
		// replacing the schema contents.
		if _, err := tx.ExecContext(ctx, `SELECT pg_catalog.pg_advisory_xact_lock(1301294914, 1346850390)`); err != nil {
			return err
		}
	}
	tables, originalSequences, err := resetTargets(ctx, tx, schema)
	if err != nil {
		return err
	}
	if !preview {
		if len(tables) > 0 {
			if _, err := tx.ExecContext(ctx, `LOCK TABLE ONLY `+strings.Join(resetNames(tables), ", ONLY ")+` IN ACCESS EXCLUSIVE MODE`); err != nil {
				return err
			}
		}
		// LOCK TABLE cannot lock sequences. Resolve them through a SELECT to
		// hold an access-share lock without reading or advancing their values.
		for _, sequence := range originalSequences {
			if _, err := tx.ExecContext(ctx, `SELECT 1 FROM `+sequence.name+` LIMIT 0`); err != nil {
				return err
			}
		}
		locked, sequences, err := resetTargets(ctx, tx, schema)
		if err != nil {
			return err
		}
		if !slices.Equal(tables, locked) || !slices.Equal(originalSequences, sequences) {
			return errors.New("PostgreSQL reset targets changed while acquiring locks")
		}
	}
	if err := validateResetTargets(ctx, tx, schema); err != nil {
		return err
	}
	if preview {
		return tx.Commit()
	}
	if len(tables) > 0 {
		// A single statement handles dependencies between the target tables,
		// including cycles of foreign keys. RESTRICT rejects other dependents.
		if _, err := tx.ExecContext(ctx, `DROP TABLE `+strings.Join(resetNames(tables), ", ")+` RESTRICT`); err != nil {
			return fmt.Errorf("drop PostgreSQL reset tables: %w", err)
		}
	}
	remainingTables, sequences, err := resetTargets(ctx, tx, schema)
	if err != nil {
		return err
	}
	if len(remainingTables) > 0 {
		return errors.New("PostgreSQL reset targets changed during reset")
	}
	initial := make(map[resetTarget]bool, len(originalSequences))
	for _, sequence := range originalSequences {
		initial[sequence] = true
	}
	for _, sequence := range sequences {
		if !initial[sequence] {
			return errors.New("PostgreSQL reset targets changed during reset")
		}
	}
	if len(sequences) > 0 {
		if _, err := tx.ExecContext(ctx, `DROP SEQUENCE `+strings.Join(resetNames(sequences), ", ")+` RESTRICT`); err != nil {
			return fmt.Errorf("drop PostgreSQL reset sequences: %w", err)
		}
	}
	return tx.Commit()
}

func resetNames(targets []resetTarget) []string {
	names := make([]string, len(targets))
	for i, target := range targets {
		names[i] = target.name
	}
	return names
}

type resetTarget struct {
	oid  uint32
	name string
}

func resetTargets(ctx context.Context, tx *sql.Tx, schema string) (tables, sequences []resetTarget, err error) {
	rows, err := tx.QueryContext(ctx, `SELECT c.oid, c.relname, c.relkind
		FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1 AND c.relkind NOT IN ('i', 'I') ORDER BY c.oid`, schema)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var oid uint32
		var name, kind string
		if err := rows.Scan(&oid, &name, &kind); err != nil {
			return nil, nil, err
		}
		target := resetTarget{oid: oid, name: pgx.Identifier{schema, name}.Sanitize()}
		switch kind {
		case "r", "p":
			tables = append(tables, target)
		case "S":
			sequences = append(sequences, target)
		default:
			return nil, nil, fmt.Errorf("PostgreSQL reset cannot safely drop relation %s of kind %q", target.name, kind)
		}
	}
	return tables, sequences, rows.Err()
}

func validateResetTargets(ctx context.Context, tx *sql.Tx, schema string) error {
	var blocked bool
	// Inheritance and partition links can affect out-of-schema tables even
	// under RESTRICT. The table locks use ONLY, so no descendant was locked implicitly.
	if err := tx.QueryRowContext(ctx, `WITH scope AS (SELECT oid FROM pg_catalog.pg_namespace WHERE nspname = $1)
		SELECT EXISTS (
			SELECT 1 FROM pg_catalog.pg_inherits i
			JOIN pg_catalog.pg_class child ON child.oid = i.inhrelid
			JOIN pg_catalog.pg_class parent ON parent.oid = i.inhparent
			CROSS JOIN scope s WHERE (child.relnamespace = s.oid) <> (parent.relnamespace = s.oid)
			UNION ALL
			SELECT 1 FROM pg_catalog.pg_constraint f
			JOIN pg_catalog.pg_class child ON child.oid = f.conrelid
			JOIN pg_catalog.pg_class parent ON parent.oid = f.confrelid
			CROSS JOIN scope s WHERE f.contype = 'f' AND (child.relnamespace = s.oid) <> (parent.relnamespace = s.oid)
			UNION ALL
			SELECT 1 FROM pg_catalog.pg_depend d
			JOIN pg_catalog.pg_rewrite r ON r.oid = d.objid
			JOIN pg_catalog.pg_class dependent ON dependent.oid = r.ev_class
			JOIN pg_catalog.pg_class target ON target.oid = d.refobjid
			CROSS JOIN scope s WHERE d.classid = 'pg_catalog.pg_rewrite'::pg_catalog.regclass
			AND d.refclassid = 'pg_catalog.pg_class'::pg_catalog.regclass
			AND target.relnamespace = s.oid AND dependent.relnamespace <> s.oid
			UNION ALL
			SELECT 1 FROM pg_catalog.pg_event_trigger WHERE evtenabled <> 'D'
			UNION ALL
			SELECT 1 FROM pg_catalog.pg_publication_rel p
			JOIN pg_catalog.pg_class c ON c.oid = p.prrelid JOIN scope s ON s.oid = c.relnamespace
			UNION ALL
			SELECT 1 FROM pg_catalog.pg_depend d JOIN scope s ON s.oid = d.refobjid
			WHERE d.refclassid = 'pg_catalog.pg_namespace'::pg_catalog.regclass
			AND d.classid NOT IN ('pg_catalog.pg_class'::pg_catalog.regclass, 'pg_catalog.pg_type'::pg_catalog.regclass)
			UNION ALL
			SELECT 1 FROM pg_catalog.pg_type t JOIN scope s ON s.oid = t.typnamespace
			WHERE t.typrelid = 0 AND NOT EXISTS (
				SELECT 1 FROM pg_catalog.pg_depend d
				WHERE d.classid = 'pg_catalog.pg_type'::pg_catalog.regclass AND d.objid = t.oid AND d.deptype = 'i'
			)
		)`, schema).Scan(&blocked); err != nil {
		return err
	}
	if blocked {
		return errors.New("PostgreSQL reset refused: the managed schema has unsupported objects or dependencies outside the reset targets")
	}
	return nil
}
