package tsdatabase

import (
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"time"

	"nocobase.local/server/internal/migration"
)

// The original usage endpoint picked the newest receipt, even when its
// context was malformed. Do not fall back to an older, valid status.
func backfillContext(ctx context.Context, conn migration.Conn) error {
	type snapshot struct {
		id         string
		seq        int
		created    time.Time
		used, size *float64
	}
	var cursor sql.NullString
	for {
		rows, err := conn.QueryContext(ctx, `SELECT r.id,e.seq,e.created_at,e.meta::text
			FROM ag_runs r JOIN LATERAL (
				SELECT seq,created_at,meta FROM ag_run_events WHERE run_id=r.id AND type='status' AND content='context'
				ORDER BY created_at DESC, seq DESC LIMIT 1
			) e ON true WHERE r.subject_kind='conversation' AND ($1::text IS NULL OR r.id>$1) ORDER BY r.id LIMIT 100`, cursor)
		if err != nil {
			return err
		}
		var page []snapshot
		for rows.Next() {
			var row snapshot
			var raw sql.NullString
			if err := rows.Scan(&row.id, &row.seq, &row.created, &raw); err != nil {
				rows.Close()
				return err
			}
			context := reportObject(reportObject(raw.String)["context"])
			used, validUsed := reportNumber(context["used"])
			size, validSize := reportNumber(context["size"])
			if _, exists := context["used"]; exists && validUsed && validSize && size > 0 {
				row.used, row.size = &used, &size
			}
			page = append(page, row)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, row := range page {
			if _, err := conn.ExecContext(ctx, `UPDATE ag_runs SET context_used=$1,context_size=$2,context_updated_at=$3,context_seq=$4 WHERE id=$5`, row.used, row.size, row.created, row.seq, row.id); err != nil {
				return err
			}
		}
		if len(page) < 100 {
			return nil
		}
		cursor = sql.NullString{Valid: true, String: page[len(page)-1].id}
	}
}

func reportObject(value any) map[string]any {
	for {
		text, ok := value.(string)
		if !ok {
			object, _ := value.(map[string]any)
			return object
		}
		if json.Unmarshal([]byte(text), &value) != nil {
			return nil
		}
	}
}

func reportNumber(value any) (float64, bool) {
	switch v := value.(type) {
	case nil:
		return 0, true
	case bool:
		if v {
			return 1, true
		}
		return 0, true
	case float64:
		return v, true
	case []any:
		if len(v) == 0 {
			return 0, true
		}
		if len(v) == 1 {
			if _, boolean := v[0].(bool); !boolean {
				return reportNumber(v[0])
			}
		}
	case string:
		v = strings.TrimSpace(v)
		if v == "" {
			return 0, true
		}
		if len(v) > 2 && v[0] == '0' && strings.ContainsAny(v[1:2], "xXoObB") && !strings.Contains(v, "_") {
			n, err := strconv.ParseUint(v, 0, 64)
			return float64(n), err == nil
		}
		if strings.ContainsAny(v, "_xX") {
			return 0, false
		}
		n, err := strconv.ParseFloat(v, 64)
		return n, err == nil && !math.IsInf(n, 0) && !math.IsNaN(n)
	}
	return 0, false
}
