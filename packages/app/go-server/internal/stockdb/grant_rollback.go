package stockdb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"nocobase.local/server/internal/migration"
)

type GrantActions struct {
	Table, Collection string
	Up, Down          migration.Action
}

func PostgresGrantActions(name string) (GrantActions, bool) {
	if name == "202612150001_config_access_grants" {
		return GrantActions{
			Up: func(ctx context.Context, conn migration.Conn) error {
				var exists bool
				if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM __nocobase_collection_metadata WHERE name='authorizationPermissionSets')`).Scan(&exists); err != nil || !exists {
					return err
				}
				return dropHistoricalConfigGrants(ctx, grantStore{grantDatabase: conn}, time.Now().UTC())
			},
			// Removed grants are not journalled. Upstream never recreates them on rollback.
			Down: func(context.Context, migration.Conn) error { return nil },
		}, true
	}
	for _, step := range historicalMigrationSteps {
		if step.name != name || step.journal == nil {
			continue
		}
		upgrade := step.journal
		actions := GrantActions{Table: upgrade.journal, Down: upgrade.restore, Up: func(ctx context.Context, conn migration.Conn) error {
			return upgrade.run(ctx, grantStore{grantDatabase: conn}, time.Now().UTC())
		}}
		if len(step.created) != 0 {
			actions.Collection = step.created[0]
		}
		return actions, true
	}
	return GrantActions{}, false
}

var invalidGrantJournal = errors.New("Invalid authorization journal entry")

func (upgrade authorizationUpgrade) restore(ctx context.Context, conn migration.Conn) error {
	prefix := "authz-" + digestHex(upgrade.name)[:32] + "-"
	store := grantStore{grantDatabase: conn}
	journal := authorizationTable{primary: "key", fields: []authorizationField{{"value", "value"}}}
	for {
		entries, err := readAuthorizationRows(ctx, store, journal, `SELECT key, value FROM `+upgrade.journal+` WHERE key LIKE $1 ORDER BY key LIMIT 100 FOR UPDATE`, []any{prefix + "%"})
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := restoreAuthorizationEntry(ctx, store, prefix, entry); err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx, `DELETE FROM `+upgrade.journal+` WHERE key=$1`, entry.id); err != nil {
				return err
			}
		}
		if len(entries) < 100 {
			return nil
		}
	}
}

func restoreAuthorizationEntry(ctx context.Context, store grantStore, prefix string, entry authorizationRow) error {
	var change struct {
		Table, ID     string
		Before, After map[string]json.RawMessage
	}
	if json.Unmarshal([]byte(unwrapGrantJSON(entry.text("value"))), &change) != nil || len(change.Before) == 0 || len(change.Before) != len(change.After) {
		return invalidGrantJournal
	}
	encoded, err := encodeGrantJSON([]string{change.Table, change.ID})
	idx := slices.IndexFunc(authorizationTables, func(table authorizationTable) bool { return table.logical == change.Table })
	if err != nil || idx < 0 || entry.id != prefix+digestHex(encoded) {
		return invalidGrantJournal
	}
	table := authorizationTables[idx]
	fields := []string{table.primary}
	for _, field := range table.fields {
		fields = append(fields, field.physical)
	}
	rows, err := readAuthorizationRows(ctx, store, table, `SELECT `+strings.Join(fields, ",")+` FROM `+table.physical+` WHERE `+table.primary+`=$1 FOR UPDATE`, []any{change.ID})
	if err != nil {
		return err
	}
	changed := func() error {
		return fmt.Errorf("Authorization data changed after migration: %s/%s", table.logical, change.ID)
	}
	if len(rows) != 1 {
		return changed()
	}
	patch := make(map[string]any, len(change.Before))
	for field, before := range change.Before {
		after, ok := change.After[field]
		current, known := rows[0].values[field]
		if !known || !ok || field == "key" || field == "revision" {
			return invalidGrantJournal
		}
		if field == "grants" || field == "actions" {
			if !current.Valid || !grantJSONEqual([]byte(unwrapGrantJSON(current.String)), after) {
				return changed()
			}
			patch[field] = before
		} else {
			var from, to *string
			if json.Unmarshal(before, &from) != nil || json.Unmarshal(after, &to) != nil {
				return invalidGrantJournal
			}
			if current.Valid != (to != nil) || to != nil && current.String != *to {
				return changed()
			}
			patch[field] = from
		}
	}
	return updateAuthorizationRow(ctx, store, table, change.ID, patch, sqliteTimestamp(time.Now()))
}
