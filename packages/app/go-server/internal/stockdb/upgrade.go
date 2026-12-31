package stockdb

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"time"

	"nocobase.local/server/internal/stockdb/snapshot"
)

type collectionFields struct {
	collection string
	fields     map[string]string
}

type historicalMigration struct {
	name       string
	statements []string
	added      []schemaObject
	altered    []collectionFields
	created    []string
	backfill   func(context.Context, *sql.Conn, time.Time) error
	grants     func(context.Context, grantStore, time.Time) error
	journal    *authorizationUpgrade
}

// Absent stock migration ID ranges observed in pristine SQLite databases
// produced by the published Default templates. IDs refer to MigrationCatalog,
// since releases apply their own registered stock and optional plugin order.
var historicalSources = [][][2]int64{
	{{50, 50}, {91, 112}},    // 3.0.0-beta.1
	{{99, 112}},              // 3.0.0-beta.2 through .4
	{{99, 99}, {101, 112}},   // 3.0.0-beta.5
	{{101, 112}},             // 3.0.0-beta.6 through .9
	{{102, 102}, {106, 112}}, // 3.0.0-beta.10
	{{110, 112}},             // 3.0.0-beta.11
	{{111, 112}},             // 3.0.0-beta.12
	{{112, 112}},             // 3.0.0-beta.13 through .15
}

// Translations of the TypeScript up() functions in stock migration order.
var historicalMigrations = []historicalMigration{
	{
		name: "202612210001_notification_source_labels",
		statements: []string{
			`ALTER TABLE main.notification_dispatches ADD COLUMN source_label varchar(191) NULL`,
			`ALTER TABLE main.notification_dispatches ADD COLUMN source_path text NULL`,
			`CREATE INDEX main.notification_dispatches_source_label_idx ON notification_dispatches (source_label)`,
		},
		added:   []schemaObject{{"index", "notification_dispatches_source_label_idx"}},
		altered: []collectionFields{{"notificationDispatches", map[string]string{"sourceLabel": "string", "sourcePath": "text"}}},
	},
	{
		name: "202612230002_ag_shipped_skills",
		statements: []string{
			`ALTER TABLE main.ag_skill_versions ADD COLUMN app_name varchar(200) NULL`,
			`ALTER TABLE main.ag_skill_versions ADD COLUMN app_version varchar(64) NULL`,
			`CREATE TABLE main.ag_shipped_skills (
				id varchar(64) NOT NULL, app_id varchar(64) NOT NULL, app_name varchar(200) NOT NULL,
				name varchar(64) NOT NULL, skill_id varchar(64) NULL, applied_hash varchar(64) NULL,
				applied_version varchar(64) NULL, latest_version varchar(64) NOT NULL, latest_hash varchar(64) NULL,
				latest_content text NULL, latest_manifest json NULL, dismissed_hash varchar(64) NULL,
				created_at text NOT NULL, updated_at text NOT NULL,
				CONSTRAINT idx_ag_shipped_skills_id PRIMARY KEY (id)
			)`,
			`CREATE UNIQUE INDEX main.idx_ag_shipped_skills_app_id_name ON ag_shipped_skills (app_id, name)`,
			`CREATE UNIQUE INDEX main.idx_ag_shipped_skills_skill_id ON ag_shipped_skills (skill_id)`,
		},
		added: []schemaObject{
			{"table", "ag_shipped_skills"}, {"index", "idx_ag_shipped_skills_app_id_name"}, {"index", "idx_ag_shipped_skills_skill_id"},
		},
		altered: []collectionFields{{"agSkillVersions", map[string]string{"appName": "string", "appVersion": "string"}}},
		created: []string{"agShippedSkills"},
	},
	{
		name: "202612250001_create_two_factor",
		statements: []string{
			`ALTER TABLE main.user ADD COLUMN two_factor_enabled boolean NULL DEFAULT '0'`,
			`CREATE TABLE main.two_factor (
				id varchar(64) NOT NULL, secret varchar(255) NOT NULL, backup_codes text NOT NULL,
				user_id varchar(64) NOT NULL, verified boolean NULL DEFAULT '1',
				failed_verification_count integer NULL DEFAULT '0', locked_until text NULL,
				CONSTRAINT fk_authentication_two_factor_user FOREIGN KEY (user_id) REFERENCES user (id) ON DELETE CASCADE,
				CONSTRAINT pk_authentication_two_factor PRIMARY KEY (id)
			)`,
			`CREATE INDEX main.idx_authentication_two_factor_secret ON two_factor (secret)`,
			`CREATE INDEX main.idx_authentication_two_factor_user ON two_factor (user_id)`,
		},
		added: []schemaObject{
			{"table", "two_factor"}, {"index", "idx_authentication_two_factor_secret"}, {"index", "idx_authentication_two_factor_user"},
		},
		altered: []collectionFields{{"user", map[string]string{"twoFactorEnabled": "boolean"}}},
		created: []string{"twoFactor"},
	},
}

var historicalMigrationSteps = slices.Concat(earlyHistoricalMigrations, beta10Migrations, historicalMigrations)

func readMigrations(ctx context.Context, conn *sql.Conn) (map[string]snapshot.Migration, error) {
	rows, err := conn.QueryContext(ctx, `SELECT name, package_name, checksum FROM main.__nocobase_migrations`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	migrations := make(map[string]snapshot.Migration)
	for rows.Next() {
		var migration snapshot.Migration
		if err := rows.Scan(&migration.Name, &migration.Package, &migration.Checksum); err != nil {
			return nil, err
		}
		if _, exists := migrations[migration.Name]; exists {
			return nil, fmt.Errorf("duplicate migration %q", migration.Name)
		}
		migrations[migration.Name] = migration
	}
	return migrations, rows.Err()
}

func upgrade(ctx context.Context, conn *sql.Conn, data snapshot.Snapshot, objects map[schemaObject]string) (bool, error) {
	if objects[schemaObject{"table", "__nocobase_migrations"}] == "" {
		return false, fmt.Errorf("missing table %q", "__nocobase_migrations")
	}
	migrations, err := readMigrations(ctx, conn)
	if err != nil {
		return false, err
	}
	for _, expected := range data.Migrations {
		if actual, found := migrations[expected.Name]; found && (actual.Package != expected.Package || actual.Checksum != expected.Checksum) {
			return false, fmt.Errorf("migration %q has a different package or checksum", expected.Name)
		}
	}
	var pending []snapshot.Migration
	for _, expected := range data.Migrations {
		if _, found := migrations[expected.Name]; !found {
			pending = append(pending, expected)
		}
	}
	if len(pending) == 0 {
		return false, validateSchema(ctx, conn, data, objects)
	}
	steps := upgradeSteps(data.Migrations, pending)
	if steps == nil {
		return false, fmt.Errorf("missing migration %q: unsupported SQLite upgrade source", pending[0].Name)
	}
	return true, applyHistoricalMigrations(ctx, conn, data, objects, pending, steps)
}

func upgradeSteps(catalog, pending []snapshot.Migration) []historicalMigration {
	if !slices.ContainsFunc(historicalSources, func(ranges [][2]int64) bool {
		var expected []int64
		for _, migration := range catalog {
			if slices.ContainsFunc(ranges, func(r [2]int64) bool { return r[0] <= migration.ID && migration.ID <= r[1] }) {
				expected = append(expected, migration.ID)
			}
		}
		return slices.EqualFunc(pending, expected, func(m snapshot.Migration, id int64) bool { return m.ID == id })
	}) {
		return nil
	}
	selected := make([]historicalMigration, 0, len(pending))
	for _, migration := range pending {
		index := slices.IndexFunc(historicalMigrationSteps, func(step historicalMigration) bool { return step.name == migration.Name })
		if index < 0 {
			return nil
		}
		selected = append(selected, historicalMigrationSteps[index])
	}
	return selected
}

// PostgresUpgradeStep shares the published release boundaries, metadata changes
// and grant transformations. PostgreSQL owns its DDL, backfills and ledger.
type PostgresUpgradeStep struct {
	Source  snapshot.Migration
	Created []string
	Altered map[string]map[string]string
	Grants  func(context.Context, *sql.Tx, time.Time) error
}

// PostgresReleasePending returns the pending subset from a recognized release.
// Every additional pending migration must have its own captured forward action.
func PostgresReleasePending(catalog, pending []snapshot.Migration, replayable func(string) bool) ([]snapshot.Migration, error) {
	present := make(map[int64]bool, len(pending))
	for _, entry := range pending {
		present[entry.ID] = true
	}
	for _, ranges := range historicalSources {
		belongs := func(id int64) bool {
			return slices.ContainsFunc(ranges, func(r [2]int64) bool { return r[0] <= id && id <= r[1] })
		}
		if slices.ContainsFunc(catalog, func(entry snapshot.Migration) bool { return belongs(entry.ID) && !present[entry.ID] }) ||
			slices.ContainsFunc(pending, func(entry snapshot.Migration) bool { return !belongs(entry.ID) && !replayable(entry.Name) }) {
			continue
		}
		release := make([]snapshot.Migration, 0, len(pending))
		for _, entry := range pending {
			if belongs(entry.ID) {
				release = append(release, entry)
			}
		}
		return release, nil
	}
	for _, entry := range pending {
		if !replayable(entry.Name) {
			return nil, fmt.Errorf("missing migration %q: unsupported PostgreSQL upgrade source", entry.Name)
		}
	}
	return nil, nil
}

func PostgresUpgradePlan(catalog, pending []snapshot.Migration) ([]PostgresUpgradeStep, error) {
	steps := upgradeSteps(catalog, pending)
	if len(steps) != len(pending) {
		return nil, fmt.Errorf("missing migration %q: unsupported PostgreSQL upgrade source", pending[0].Name)
	}
	result := make([]PostgresUpgradeStep, len(steps))
	for i, step := range steps {
		plan := PostgresUpgradeStep{Source: pending[i], Created: step.created}
		if len(step.altered) != 0 {
			plan.Altered = make(map[string]map[string]string, len(step.altered))
			for _, change := range step.altered {
				plan.Altered[change.collection] = change.fields
			}
		}
		if step.grants != nil {
			plan.Grants = func(ctx context.Context, tx *sql.Tx, now time.Time) error {
				return step.grants(ctx, grantStore{grantDatabase: tx}, now)
			}
		}
		result[i] = plan
	}
	return result, nil
}

func applyHistoricalMigrations(ctx context.Context, conn *sql.Conn, data snapshot.Snapshot, objects map[schemaObject]string, pending []snapshot.Migration, steps []historicalMigration) error {
	for _, step := range steps {
		for _, object := range step.added {
			if _, exists := objects[object]; exists {
				return fmt.Errorf("SQLite %s %q exists before migration %q", object.kind, object.name, step.name)
			}
		}
	}
	var batch int64
	if err := conn.QueryRowContext(ctx, `SELECT COALESCE(MAX(batch), 0) + 1 FROM main.__nocobase_migrations`).Scan(&batch); err != nil {
		return err
	}
	for i, step := range steps {
		started := time.Now()
		if err := applyHistoricalMigration(ctx, conn, step, data.Collections, started); err != nil {
			return fmt.Errorf("SQLite migration %q: %w", step.name, err)
		}
		migration := pending[i]
		if _, err := conn.ExecContext(ctx, `INSERT INTO main.__nocobase_migrations
			(package_name, name, batch, checksum, executed_at, duration_ms) VALUES (?, ?, ?, ?, ?, ?)`,
			migration.Package, migration.Name, batch, migration.Checksum, time.Now().UnixMilli(), time.Since(started).Milliseconds()); err != nil {
			return fmt.Errorf("record SQLite migration %q: %w", step.name, err)
		}
	}
	objects, err := schemaObjects(ctx, conn)
	if err != nil {
		return err
	}
	return validateSchema(ctx, conn, data, objects)
}

func applyHistoricalMigration(ctx context.Context, conn *sql.Conn, step historicalMigration, collections []snapshot.Collection, started time.Time) error {
	for _, statement := range step.statements {
		if _, err := conn.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	for _, alteration := range step.altered {
		if err := alterHistoricalMetadata(ctx, conn, alteration, started.UnixMilli()); err != nil {
			return err
		}
	}
	for _, name := range step.created {
		i := slices.IndexFunc(collections, func(c snapshot.Collection) bool { return c.Name == name })
		if i < 0 {
			return fmt.Errorf("missing metadata definition for %q", name)
		}
		if err := insertCollections(ctx, conn, collections[i:i+1], started.UnixMilli()); err != nil {
			return err
		}
	}
	if step.grants != nil {
		return step.grants(ctx, grantStore{conn, "main."}, started)
	}
	if step.backfill != nil {
		return step.backfill(ctx, conn, started)
	}
	return nil
}

func alterHistoricalMetadata(ctx context.Context, conn *sql.Conn, alteration collectionFields, timestamp int64) error {
	for field, kind := range alteration.fields {
		path := "$.fields." + field
		statement := `UPDATE main.__nocobase_collection_metadata
			SET document = json_set(document, ?, json_object('type', ?))
			WHERE name = ? AND json_type(document, '$.fields') = 'object' AND json_type(document, ?) IS NULL`
		args := []any{path, kind, alteration.collection, path}
		if kind == "" {
			statement = `UPDATE main.__nocobase_collection_metadata SET document = json_remove(document, ?)
				WHERE name = ? AND json_type(document, ?) = 'object'`
			args = []any{path, alteration.collection, path}
		}
		result, err := conn.ExecContext(ctx, statement, args...)
		if err != nil {
			return err
		}
		if changed, err := result.RowsAffected(); err != nil || changed != 1 {
			return fmt.Errorf("unexpected metadata field %s.%s", alteration.collection, field)
		}
	}
	_, err := conn.ExecContext(ctx, `UPDATE main.__nocobase_collection_metadata
		SET revision = revision + 1, updated_at = ? WHERE name = ?`, timestamp, alteration.collection)
	return err
}
