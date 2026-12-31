package stockpg

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"nocobase.local/server/internal/migration"
	"nocobase.local/server/internal/stockdb/snapshot"
)

const (
	peopleIndexes      = "202612180004_index_authentication_people"
	twoFactorMigration = "202612250001_create_two_factor"
	secretIndex        = "idx_authentication_two_factor_secret"
	userIndex          = "idx_authentication_two_factor_user"
)

func authSuffix(ctx context.Context, conn migration.Conn) (string, error) {
	var prefix string
	err := conn.QueryRowContext(ctx, `SELECT coalesce(document::jsonb#>>'{naming,tablePrefix}','') FROM __nocobase_collection_metadata WHERE name='user'`).Scan(&prefix)
	if err != nil || prefix == "" {
		return "", err
	}
	digest := sha256.Sum256([]byte(prefix))
	return fmt.Sprintf("_%x", digest[:6]), nil
}

func changePeopleIndexes(up bool) migration.Action {
	return func(ctx context.Context, conn migration.Conn) error {
		suffix, err := authSuffix(ctx, conn)
		if err != nil {
			return err
		}
		if up {
			if _, err = conn.ExecContext(ctx, `CREATE INDEX usr_live_created`+suffix+` ON "user" (kind,deleted_at,created_at)`); err != nil {
				return err
			}
			_, err = conn.ExecContext(ctx, `CREATE INDEX usr_live_name`+suffix+` ON "user" (kind,deleted_at,name)`)
			return err
		}
		for _, name := range []string{"usr_live_name" + suffix, "usr_live_created" + suffix} {
			var owned bool
			if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_indexes WHERE schemaname=current_schema() AND tablename='user' AND indexname=$1)`, name).Scan(&owned); err != nil {
				return err
			}
			if !owned {
				return fmt.Errorf("missing user index %q", name)
			}
			if _, err := conn.ExecContext(ctx, "DROP INDEX "+name); err != nil {
				return err
			}
		}
		return nil
	}
}

func installTwoFactor(data snapshot.Snapshot) migration.Action {
	var user, factor snapshot.Collection
	for _, collection := range data.Collections {
		switch collection.Name {
		case "user":
			user = collection
		case "twoFactor":
			factor = collection
		}
	}
	return func(ctx context.Context, conn migration.Conn) error {
		suffix, err := authSuffix(ctx, conn)
		if err != nil {
			return err
		}
		var enabled bool
		if err = conn.QueryRowContext(ctx, `SELECT document::jsonb#>'{fields,twoFactorEnabled}' IS NOT NULL FROM __nocobase_collection_metadata WHERE name='user' FOR UPDATE`).Scan(&enabled); err != nil {
			return err
		}
		now := time.Now().UTC()
		if !enabled {
			if _, err = conn.ExecContext(ctx, `ALTER TABLE "user" ADD COLUMN two_factor_enabled boolean DEFAULT false`); err != nil {
				return err
			}
			if err = updateFields(ctx, conn, user, map[string]string{"twoFactorEnabled": "boolean"}, now); err != nil {
				return err
			}
		}
		var verified, failed, locked bool
		err = conn.QueryRowContext(ctx, `SELECT document::jsonb#>'{fields,verified}' IS NOT NULL,document::jsonb#>'{fields,failedVerificationCount}' IS NOT NULL,document::jsonb#>'{fields,lockedUntil}' IS NOT NULL FROM __nocobase_collection_metadata WHERE name='twoFactor' FOR UPDATE`).Scan(&verified, &failed, &locked)
		if err == nil {
			fields := map[string]string{}
			var changes []string
			if !verified {
				fields["verified"] = "boolean"
				changes = append(changes, "ADD COLUMN verified boolean DEFAULT true")
			}
			if !failed {
				fields["failedVerificationCount"] = "integer"
				changes = append(changes, "ADD COLUMN failed_verification_count integer DEFAULT 0")
			}
			if !locked {
				fields["lockedUntil"] = "datetime"
				changes = append(changes, "ADD COLUMN locked_until timestamp(3) without time zone")
			}
			if len(changes) == 0 {
				return nil
			}
			if _, err = conn.ExecContext(ctx, "ALTER TABLE two_factor "+strings.Join(changes, ", ")); err != nil {
				return err
			}
			return updateFields(ctx, conn, factor, fields, now)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		for _, obj := range data.Schema {
			if obj.Table != "two_factor" && !(obj.Type == "table" && obj.Name == "two_factor") {
				continue
			}
			statement := obj.SQL
			if obj.Table != "" {
				name := obj.Name
				if name == userIndex && enabled {
					name += "_only"
				}
				statement = strings.Replace(statement, obj.Name, name+suffix, 1)
			}
			if _, err = conn.ExecContext(ctx, statement); err != nil {
				return err
			}
		}
		_, err = conn.ExecContext(ctx, `INSERT INTO __nocobase_collection_metadata(name,document,revision,created_at,updated_at) VALUES($1,$2,$3,$4,$4)`, factor.Name, factor.Document, factor.Revision, now)
		return err
	}
}

func validateFactorColumns(ctx context.Context, conn migration.Conn) error {
	var valid bool
	err := conn.QueryRowContext(ctx, `SELECT count(*)=8 AND (SELECT count(*)=7 FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='two_factor' AND (
		(column_name IN ('id','secret','backup_codes','user_id') AND data_type IN ('text','character varying')) OR
		(column_name='verified' AND data_type='boolean') OR (column_name='failed_verification_count' AND data_type='integer') OR
		(column_name='locked_until' AND data_type='timestamp without time zone')))
		FROM __nocobase_collection_metadata AS m, jsonb_object_keys(m.document::jsonb->'fields') AS f(name)
		WHERE (m.name='twoFactor' AND f.name IN ('id','secret','backupCodes','userId','verified','failedVerificationCount','lockedUntil')) OR (m.name='user' AND f.name='twoFactorEnabled')`).Scan(&valid)
	if err != nil {
		return err
	}
	if !valid {
		return errors.New("incompatible twoFactor collection")
	}
	return nil
}

func removeTwoFactor(ctx context.Context, conn migration.Conn) error {
	suffix, err := authSuffix(ctx, conn)
	if err != nil {
		return err
	}
	var owned, fieldOwned bool
	err = conn.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE indexname=$1)>0,count(*) FILTER (WHERE indexname=$2)>0 FROM pg_indexes WHERE schemaname=current_schema() AND tablename='two_factor'`, secretIndex+suffix, userIndex+suffix).Scan(&owned, &fieldOwned)
	if err != nil || !owned {
		return err
	}
	if _, err = conn.ExecContext(ctx, `DROP TABLE two_factor`); err != nil {
		return err
	}
	if _, err = conn.ExecContext(ctx, `DELETE FROM __nocobase_collection_metadata WHERE name='twoFactor'`); err != nil || !fieldOwned {
		return err
	}
	if _, err = conn.ExecContext(ctx, `ALTER TABLE "user" DROP COLUMN two_factor_enabled`); err != nil {
		return err
	}
	return updateFields(ctx, conn, snapshot.Collection{Name: "user", Document: `{"fields":{}}`}, map[string]string{"twoFactorEnabled": ""}, time.Now().UTC())
}
