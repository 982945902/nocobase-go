package tableviews

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	goora "github.com/sijms/go-ora/v2"
	"github.com/sijms/go-ora/v2/network"

	"nocobase.local/server/internal/migration"
)

const (
	Everyone      = "*"
	personalScope = "personal"
	defaultScope  = "default"
	instantLayout = "2006-01-02T15:04:05.000Z"
	viewColumns   = `"id", "table_key", "scope", "owner_id", "config", "updated_at"`
)

type TableView struct {
	ID        string          `json:"id"`
	TableKey  string          `json:"tableKey"`
	Scope     string          `json:"scope"`
	OwnerID   string          `json:"ownerId"`
	Config    TableViewConfig `json:"config"`
	UpdatedAt string          `json:"updatedAt"`
}

type Settings struct {
	Personal     *TableView `json:"personal"`
	TableDefault *TableView `json:"tableDefault"`
	CanCustomize bool       `json:"canCustomize"`
	CanPublish   bool       `json:"canPublish"`
}

type store struct{ postgres, mysql, oracle bool }

type scanner interface{ Scan(...any) error }

func readView(row scanner) (*TableView, error) {
	view := new(TableView)
	var config []byte
	var changed any
	if err := row.Scan(&view.ID, &view.TableKey, &view.Scope, &view.OwnerID, &config, &changed); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(config, &view.Config); err != nil {
		return nil, fmt.Errorf("read table view %q configuration: %w", view.ID, err)
	}
	stamp, err := readInstant(changed)
	if err != nil {
		return nil, err
	}
	view.UpdatedAt = stamp.UTC().Format(instantLayout)
	return view, nil
}

func readInstant(raw any) (time.Time, error) {
	switch val := raw.(type) {
	case time.Time:
		return val, nil
	case int64:
		return time.UnixMilli(val), nil
	case []byte:
		return readInstant(string(val))
	case string:
		if millis, err := strconv.ParseInt(val, 10, 64); err == nil {
			return time.UnixMilli(millis), nil
		}
		for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02 15:04:05Z07:00", "2006-01-02 15:04:05"} {
			if at, err := time.Parse(layout, val); err == nil {
				return at, nil
			}
		}
	}
	return time.Time{}, fmt.Errorf("invalid table view timestamp (%T)", raw)
}

func (store) settings(ctx context.Context, db migration.Conn, source TableSource, user string) (Settings, error) {
	const byOwner = ` FROM "table_views" WHERE "table_key" = ? AND "scope" = ? AND "owner_id" = ?`
	rows, err := db.QueryContext(ctx, `SELECT `+viewColumns+byOwner+` UNION ALL SELECT `+viewColumns+byOwner,
		source.Key, personalScope, user, source.Key, defaultScope, Everyone)
	if err != nil {
		return Settings{}, err
	}
	defer rows.Close()
	var result Settings
	for rows.Next() {
		view, err := readView(rows)
		if err != nil {
			return Settings{}, err
		}
		view.Config = AllowedViewConfig(source, view.Config)
		if view.Scope == personalScope {
			result.Personal = view
		} else {
			result.TableDefault = view
		}
	}
	return result, rows.Err()
}

func (s store) save(ctx context.Context, tx *sql.Tx, key, scope, owner string, config TableViewConfig) (*TableView, error) {
	payload, err := json.Marshal(config)
	if err != nil {
		return nil, err
	}
	name := "Table settings"
	if scope == defaultScope {
		name = "Default for everyone"
	}
	at := time.Now().UTC().Truncate(time.Millisecond)
	var stamp any = at.Format(instantLayout)
	if s.postgres || s.mysql {
		stamp = at
	}
	if s.oracle {
		stamp = goora.TimeStampTZ(at)
	}
	const insert = `INSERT INTO "table_views"
		("id", "table_key", "name", "scope", "owner_id", "audience", "config", "sort", "is_default", "created_at", "updated_at")
		VALUES (?, ?, ?, ?, ?, NULL, ?, 0, TRUE, ?, ?)`
	args := []any{uuid.NewString(), key, name, scope, owner, string(payload), stamp, stamp}
	if s.oracle {
		const update = `UPDATE "table_views" SET "config" = ?, "updated_at" = ? WHERE "table_key" = ? AND "scope" = ? AND "owner_id" = ?`
		updated, err := tx.ExecContext(ctx, update, string(payload), stamp, key, scope, owner)
		if err != nil {
			return nil, err
		}
		if count, err := updated.RowsAffected(); err != nil {
			return nil, err
		} else if count == 0 {
			_, err = tx.ExecContext(ctx, `INSERT INTO "table_views" ("id", "table_key", "name", "scope", "owner_id", "audience", "config", "sort", "is_default", "created_at", "updated_at") VALUES (?, ?, ?, ?, ?, NULL, ?, 0, 1, ?, ?)`, args...)
			var conflict *network.OracleError
			if errors.As(err, &conflict) && conflict.ErrCode == 1 {
				_, err = tx.ExecContext(ctx, update, string(payload), stamp, key, scope, owner)
			}
			if err != nil {
				return nil, err
			}
		}
		return readView(tx.QueryRowContext(ctx, `SELECT `+viewColumns+` FROM "table_views" WHERE "table_key" = ? AND "scope" = ? AND "owner_id" = ?`, key, scope, owner))
	}
	if s.mysql {
		if _, err := tx.ExecContext(ctx, insert+` ON DUPLICATE KEY UPDATE "config" = ?, "updated_at" = ?`, append(args, string(payload), stamp)...); err != nil {
			return nil, err
		}
		return readView(tx.QueryRowContext(ctx, `SELECT `+viewColumns+` FROM "table_views" WHERE "table_key" = ? AND "scope" = ? AND "owner_id" = ?`, key, scope, owner))
	}
	return readView(tx.QueryRowContext(ctx, insert+`
		ON CONFLICT("table_key", "scope", "owner_id") DO UPDATE SET "config" = excluded."config", "updated_at" = excluded."updated_at"
		RETURNING `+viewColumns, args...))
}

func (s store) reset(ctx context.Context, tx *sql.Tx, key, scope, owner string) (*TableView, error) {
	const where = ` FROM "table_views" WHERE "table_key" = ? AND "scope" = ? AND "owner_id" = ?`
	var view *TableView
	var err error
	if s.mysql || s.oracle {
		view, err = readView(tx.QueryRowContext(ctx, `SELECT `+viewColumns+where+` FOR UPDATE`, key, scope, owner))
		if err == nil {
			_, err = tx.ExecContext(ctx, `DELETE FROM "table_views" WHERE "id" = ?`, view.ID)
		}
	} else {
		view, err = readView(tx.QueryRowContext(ctx, `DELETE`+where+` RETURNING `+viewColumns, key, scope, owner))
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return view, err
}
