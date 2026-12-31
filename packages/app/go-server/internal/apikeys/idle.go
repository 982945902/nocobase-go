package apikeys

import (
	"context"
	"database/sql"
	"time"

	"nocobase.local/server/internal/database"
)

func idleState(created string, last *string, raw sql.NullString, now time.Time) (int, bool, error) {
	if !raw.Valid {
		return 0, false, nil
	}
	var metadata struct {
		IdleDays int `json:"idleDisableDays"`
	}
	if err := readJSON(raw.String, &metadata); err != nil {
		return 0, false, err
	}
	days := metadata.IdleDays
	if days < 0 || days > 365 {
		return 0, false, unsupportedScope()
	}
	if days == 0 {
		return 0, false, nil
	}
	used, err := parseTime(created)
	if err != nil {
		return 0, false, err
	}
	if last != nil {
		latest, err := parseTime(*last)
		if err != nil {
			return 0, false, err
		}
		if latest.After(used) {
			used = latest
		}
	}
	return days, !used.Add(time.Duration(days) * day).After(now), nil
}

// SweepIdle disables credentials whose issued idle term elapsed. The key state,
// system activity and managed-key notice are committed together.
func (s *Service) SweepIdle(ctx context.Context) (map[string]any, error) {
	now := time.Now()
	disabled := 0
	err := s.transact(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT k."id",k."key",k."created_at",k."last_request",k."metadata",s."identity_id",s."managed_by"
   FROM "apikey" k LEFT JOIN "api_key_system_keys" s ON s."key_id"=k."id" AND s."identity_id"=k."reference_id"
   WHERE k."config_id"='default' AND k."enabled"=? AND k."metadata" IS NOT NULL`, s.boolValue(true))
		if err != nil {
			return err
		}
		defer rows.Close()
		type idleKey struct {
			id, hash, created           string
			last                        *string
			metadata, identity, manager sql.NullString
			days                        int
		}
		var idle []idleKey
		for rows.Next() {
			var key idleKey
			if err := rows.Scan(&key.id, &key.hash, &key.created, &key.last, &key.metadata, &key.identity, &key.manager); err != nil {
				return err
			}
			days, expired, err := idleState(key.created, key.last, key.metadata, now)
			if err == nil && expired {
				key.days = days
				idle = append(idle, key)
			}
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}
		unchanged := `"last_request" IS NOT DISTINCT FROM ? AND "metadata" IS NOT DISTINCT FROM ?`
		mySQL, oracle := database.IsMySQL(s.db), database.IsOracle(s.db)
		if mySQL {
			unchanged = `"last_request" <=> ? AND CAST("metadata" AS BINARY) <=> ?`
		} else if oracle {
			unchanged = `DECODE("last_request", CAST(? AS TIMESTAMP), 1, 0)=1 AND DBMS_LOB.COMPARE("metadata", TO_CLOB(?))=0`
		}
		for _, key := range idle {
			var last any = key.last
			if (mySQL || oracle) && key.last != nil {
				used, err := parseTime(*key.last)
				if err != nil {
					return err
				}
				last = s.dateValue(used)
			}
			change, err := tx.ExecContext(ctx, `UPDATE "apikey" SET "enabled"=?,"updated_at"=? WHERE "id"=? AND "enabled"=? AND `+s.digestMatch(`"key"`)+`
				AND `+unchanged, s.boolValue(false), s.dateValue(now), key.id, s.boolValue(true), key.hash, last, key.metadata.String)
			if err != nil {
				return err
			}
			count, err := change.RowsAffected()
			if err != nil {
				return err
			}
			if count == 0 {
				continue
			}
			if key.identity.Valid {
				if err := s.recordEvent(ctx, tx, key.identity.String, "disable", "", map[string]any{"reason": "idle", "idleDays": key.days}, now); err != nil {
					return err
				}
				if key.manager.Valid {
					if err := s.storeNotice(ctx, tx, key.identity.String, key.manager.String, "", "disabled", now); err != nil {
						return err
					}
				}
			}
			disabled++
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"disabled": disabled}, nil
}
