package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/sijms/go-ora/v2/network"
)

type definition struct {
	id, hash, source, scope, name, backend, visibility, title, description string
	titleLabel, descriptionLabel, cron, timezone, overlap, lifecycle       string
	inactiveReason, from, to, nextRun, lastRun, lastOccurrence             string
	lease, activeOccurrence, leaseExpires                                  string
	every, runCount, scheduledCount                                        int64
	limit                                                                  sql.NullInt64
	pausable, manual, enabled                                              bool
}

var mysqlInsertedColumn = regexp.MustCompile(`excluded\.("[a-z_][a-z_0-9]*")`)

const definitionFields = `d."id",d."definition_hash",d."source_type",d."scope",coalesce(d."job_name",d."key"),
 coalesce(d."backend_name",'memory'),d."visibility",d."title",d."description",d."title_i18n",
 d."description_i18n",nullif(d."cron",' '),nullif(d."timezone",' '),d."overlap",d."lifecycle_state",d."inactive_reason",
 d."from_date",d."to_date",d."next_run_at",d."last_run_at",
 d."last_occurrence_id",d."active_lease_token",d."active_occurrence_id",
 d."lease_expires_at",coalesce(d."every_ms",0),d."run_count",d."scheduled_count",d."run_limit",
 d."pausable",d."manual_trigger",d."enabled"`

// Optional SQL text, including Oracle's NULL representation of an empty string.
type textValue string

func (v *textValue) Scan(src any) error {
	var text sql.NullString
	err := text.Scan(src)
	*v = textValue(text.String)
	return err
}

func oracleErrorIs(err error, code int) bool {
	var oracleError *network.OracleError
	return errors.As(err, &oracleError) && oracleError.ErrCode == code
}

func (s *Service) enabledPredicate() string {
	if s.oracle {
		return `d."enabled"=1`
	}
	return `d."enabled"`
}

func (s *Service) limit(literal string) string {
	if s.oracle {
		return ` FETCH FIRST ` + literal + ` ROWS ONLY`
	}
	return ` LIMIT ` + literal
}

func (s *Service) boolean(value bool) any {
	if s.oracle {
		return boolNumber(value)
	}
	return value
}

// stampValue reads native timestamps from server databases and stored timestamp text
// from SQLite into the scheduler's shared timestamp representation.
type stampValue string

func (v *stampValue) Scan(src any) error {
	switch value := src.(type) {
	case nil:
		*v = ""
	case time.Time:
		*v = stampValue(date(value))
	case string:
		*v = stampValue(value)
	case []byte:
		*v = stampValue(value)
	default:
		return fmt.Errorf("unexpected schedule timestamp type %T", src)
	}
	return nil
}

func (s *Service) stamp(t time.Time) any {
	if s.postgres || s.mysql || s.oracle {
		return t.UTC().Truncate(time.Millisecond)
	}
	return date(t)
}

func (s *Service) optionalStamp(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return s.stamp(t)
}

const internalVisibility = "internal"
const visibleDefinitions = `d."visibility"<>'` + internalVisibility + `'`

func (s *Service) jsonValues() string {
	if s.oracle {
		return `SELECT entry_value FROM JSON_TABLE(?, '$[*]' COLUMNS(entry_value VARCHAR2(255) PATH '$')) entries`
	}
	if s.mysql {
		return `SELECT entry_value FROM JSON_TABLE(?, '$[*]' COLUMNS(entry_value VARCHAR(255) PATH '$')) AS entries`
	}
	if s.postgres {
		return `SELECT value FROM jsonb_array_elements_text(CAST(? AS jsonb)) AS entries(value)`
	}
	return `SELECT value FROM json_each(?)`
}

func (d *definition) columns() []any {
	return []any{&d.id, &d.hash, &d.source, (*textValue)(&d.scope), &d.name, &d.backend, &d.visibility, &d.title, (*textValue)(&d.description),
		(*textValue)(&d.titleLabel), (*textValue)(&d.descriptionLabel), (*textValue)(&d.cron), (*textValue)(&d.timezone), &d.overlap, &d.lifecycle, (*textValue)(&d.inactiveReason),
		(*stampValue)(&d.from), (*stampValue)(&d.to), (*stampValue)(&d.nextRun), (*stampValue)(&d.lastRun),
		(*textValue)(&d.lastOccurrence), (*textValue)(&d.lease), (*textValue)(&d.activeOccurrence), (*stampValue)(&d.leaseExpires),
		&d.every, &d.runCount, &d.scheduledCount, &d.limit, &d.pausable, &d.manual, &d.enabled}
}

func (d definition) running(now time.Time) bool {
	return d.lease != "" && parseDate(d.leaseExpires).After(now)
}

func (s *Service) definition(ctx context.Context, q queryer, id string) (definition, error) {
	return s.readDefinition(ctx, q, id, false)
}

func (s *Service) readDefinition(ctx context.Context, q queryer, id string, lock bool) (d definition, err error) {
	query := `SELECT ` + definitionFields + ` FROM "schedule_definitions" d WHERE d."app_name"=? AND d."id"=?`
	if lock {
		query += ` FOR UPDATE`
	}
	err = q.QueryRowContext(ctx, query, s.app, id).Scan(d.columns()...)
	if errors.Is(err, sql.ErrNoRows) {
		err = scheduleNotFound(id)
	}
	return d, err
}

func (s *Service) visibleDefinition(ctx context.Context, q queryer, id string) (definition, error) {
	d, err := s.definition(ctx, q, id)
	if err == nil && d.visibility == internalVisibility {
		return definition{}, scheduleNotFound(id)
	}
	return d, err
}

type queryer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// Lock the application's sync row before reading scheduler state. SQLite
// reserves the writer and server databases lock the row until commit.
func (s *Service) writeTx(ctx context.Context, fn func(*sql.Tx) error) error {
	var options *sql.TxOptions
	if s.postgres || s.mysql {
		options = &sql.TxOptions{Isolation: sql.LevelReadCommitted}
	}
	tx, err := s.db.BeginTx(ctx, options)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.lockSyncRow(ctx, tx); err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Service) lockSyncRow(ctx context.Context, tx *sql.Tx) error {
	now := s.stamp(time.Now())
	const insert = `INSERT INTO "schedule_sync_locks" ("app_name","created_at","updated_at") VALUES (?,?,?)`
	if s.oracle {
		const update = `UPDATE "schedule_sync_locks" SET "updated_at"=? WHERE "app_name"=?`
		result, err := tx.ExecContext(ctx, update, now, s.app)
		if err != nil {
			return err
		}
		rows, err := result.RowsAffected()
		if err != nil || rows != 0 {
			return err
		}
		_, err = tx.ExecContext(ctx, insert, s.app, now, now)
		if oracleErrorIs(err, 1) {
			// Another transaction created the row while this transaction was waiting.
			_, err = tx.ExecContext(ctx, update, now, s.app)
		}
		return err
	}
	clause := ` ON CONFLICT("app_name") DO UPDATE SET "updated_at"=excluded."updated_at"`
	if s.mysql {
		clause = ` ON DUPLICATE KEY UPDATE "updated_at"=VALUES("updated_at")`
	}
	_, err := tx.ExecContext(ctx, insert+clause, s.app, now, now)
	return err
}

func (s *Service) clockCTE() string {
	if s.oracle {
		return `WITH scheduler_clock(at) AS (SELECT CAST(? AS TIMESTAMP WITH TIME ZONE) FROM dual) `
	}
	if s.mysql {
		return `WITH scheduler_clock(at) AS (SELECT CAST(? AS DATETIME(3))) `
	}
	if s.postgres {
		return `WITH scheduler_clock(at) AS (VALUES (CAST(? AS timestamptz))) `
	}
	return `WITH scheduler_clock(at) AS (VALUES (?)) `
}

const clockValue = `(SELECT at FROM scheduler_clock)`

func (s *Service) dateAtMost(left, right string) string {
	if s.postgres || s.mysql || s.oracle {
		return left + `<=` + right
	}
	return `julianday(` + left + `)<=julianday(` + right + `)`
}

func (s *Service) lostLease() string {
	return `(o."status"='running' AND ((o."lease_expires_at" IS NOT NULL AND ` + s.dateAtMost(`o."lease_expires_at"`, clockValue) + `)
 OR (o."lease_expires_at" IS NULL AND (d."overlap"='allow' OR nullif(o."lease_token",'') IS NULL
 OR d."active_occurrence_id" IS NULL OR d."active_occurrence_id"<>o."id" OR d."lease_expires_at" IS NULL OR ` + s.dateAtMost(`d."lease_expires_at"`, clockValue) + `))))`
}

func (s *Service) effectiveStatus() string {
	return `CASE WHEN ` + s.lostLease() + ` THEN 'interrupted' ELSE o."status" END`
}

func (s *Service) occurrenceFields() string {
	summaryType := "TEXT"
	if s.mysql {
		summaryType = "CHAR"
	}
	summary := `CAST(o."result_summary" AS ` + summaryType + `)`
	if s.oracle {
		summary = `o."result_summary"`
	}
	return `o."id",o."schedule_id",` + s.effectiveStatus() + `,o."trigger_type",o."triggered_by_user_id",
 CASE WHEN ` + s.lostLease() + ` THEN 'lease-expired' ELSE o."reason" END,o."execution_count",
 coalesce(o."scheduled_at",o."started_at"),o."started_at",o."finished_at",o."duration_ms",` + summary
}

func (s *Service) insertOccurrence(ctx context.Context, tx *sql.Tx, statement string, args ...any) (bool, error) {
	if !s.mysql && !s.oracle {
		statement += ` ON CONFLICT("id") DO NOTHING`
	}
	result, err := tx.ExecContext(ctx, statement, args...)
	if err != nil {
		var duplicate *mysql.MySQLError
		if (s.mysql && errors.As(err, &duplicate) && duplicate.Number == 1062) || (s.oracle && oracleErrorIs(err, 1)) {
			return false, nil
		}
		return false, err
	}
	count, err := result.RowsAffected()
	return count == 1, err
}

const joinedHistory = ` FROM "schedule_occurrences" o JOIN "schedule_definitions" d ON d."id"=o."schedule_id" `

func (s *Service) occurrenceOrder() string {
	if s.mysql {
		return `o."scheduled_at" DESC,o."id" DESC`
	}
	return `o."scheduled_at" DESC NULLS LAST,o."id" DESC`
}

type occurrence struct {
	id, scheduleID, status, trigger, user, reason, scheduled, started, finished, summary string
	executionCount                                                                       int64
	duration                                                                             sql.NullInt64
}

func (o *occurrence) columns() []any {
	return []any{&o.id, &o.scheduleID, &o.status, &o.trigger, (*textValue)(&o.user), (*textValue)(&o.reason), &o.executionCount,
		(*stampValue)(&o.scheduled), (*stampValue)(&o.started), (*stampValue)(&o.finished), &o.duration, (*textValue)(&o.summary)}
}

func (o occurrence) lastRunView() object {
	view := object{"id": o.id, "status": o.status, "triggerType": o.trigger}
	putString(view, "scheduledAt", normalizedDate(o.scheduled))
	putString(view, "finishedAt", normalizedDate(o.finished))
	putString(view, "reason", redactReason(o.reason))
	if o.duration.Valid {
		view["durationMs"] = o.duration.Int64
	}
	return view
}

func (o occurrence) view(now time.Time) object {
	view := o.lastRunView()
	view["scheduleId"] = o.scheduleID
	view["executionCount"] = o.executionCount
	scheduled := normalizedDate(o.scheduled)
	if scheduled == "" {
		scheduled = normalizedDate(o.started)
	}
	if scheduled == "" {
		scheduled = date(now)
	}
	started := normalizedDate(o.started)
	if started == "" {
		started = scheduled
	}
	view["scheduledAt"], view["startedAt"] = scheduled, started
	putString(view, "triggeredByUserId", o.user)
	var summary object
	if json.Unmarshal([]byte(o.summary), &summary) == nil && summary != nil {
		if safe := encodeSummary(summary); safe != nil {
			view["resultSummary"] = json.RawMessage(*safe)
		}
	}
	return view
}

func normalizedDate(value string) string {
	if t := parseDate(value); !t.IsZero() {
		return date(t)
	}
	return ""
}

func putString(view object, key, value string) {
	if value != "" {
		view[key] = value
	}
}

func definitionView(d definition, now time.Time, lang string, succeeded int64) object {
	status := d.lifecycle
	if status != "active" {
		d.lifecycle, status = "inactive", "inactive"
	} else if !d.enabled {
		status = "paused"
	}
	if d.visibility != "system" {
		d.visibility = "business"
	}
	if d.overlap != "allow" {
		d.overlap = "skip"
	}
	if d.source != "managed" {
		d.source = "code"
	}
	view := object{
		"id": d.id, "scope": d.scope, "jobName": d.name, "backendName": d.backend,
		"title": label(d.titleLabel, firstNonempty(d.title, d.name), lang), "visibility": d.visibility,
		"sourceType": d.source, "timezone": d.timezone, "overlap": d.overlap, "pausable": d.pausable,
		"manualTrigger": d.manual, "enabled": d.enabled, "lifecycleState": d.lifecycle,
		"scheduleStatus": status, "running": d.running(now), "runCount": d.runCount, "succeededCount": succeeded,
	}
	putString(view, "description", label(d.descriptionLabel, d.description, lang))
	putString(view, "cron", d.cron)
	if d.every > 0 {
		view["everyMs"] = d.every
	}
	putString(view, "inactiveReason", d.inactiveReason)
	putString(view, "lastRunAt", normalizedDate(d.lastRun))
	if status == "active" {
		if next := parseDate(d.nextRun); next.After(now) {
			view["nextRunAt"] = date(next)
		} else if runs := upcoming(d, 1, now); len(runs) != 0 {
			view["nextRunAt"] = runs[0]
		}
	}
	return view
}

func firstNonempty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func (s *Service) scheduleView(ctx context.Context, d definition, now time.Time, lang string) (object, error) {
	var succeeded int64
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM "schedule_occurrences" WHERE "schedule_id"=? AND "status"='succeeded'`, d.id).Scan(&succeeded); err != nil {
		return nil, err
	}
	view := definitionView(d, now, lang, succeeded)
	if d.lastOccurrence != "" {
		var last occurrence
		err := s.db.QueryRowContext(ctx, s.clockCTE()+`SELECT `+s.occurrenceFields()+joinedHistory+`WHERE o."id"=? AND d."app_name"=? AND d."id"=?`, s.stamp(now), d.lastOccurrence, s.app, d.id).Scan(last.columns()...)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if err == nil {
			view["lastRun"] = last.lastRunView()
		}
	}
	return view, nil
}

func (s *Service) counts(ctx context.Context, now time.Time) (map[string]int, error) {
	var all, system, enabled, paused, attention int
	err := s.db.QueryRowContext(ctx, s.clockCTE()+`SELECT count(*),count(CASE WHEN d."visibility"='system' THEN 1 END),
 count(CASE WHEN d."lifecycle_state"='active' AND `+s.enabledPredicate()+` THEN 1 END),
 count(CASE WHEN d."lifecycle_state"='active' AND NOT (`+s.enabledPredicate()+`) THEN 1 END),
 count(CASE WHEN d."lifecycle_state"='active' AND `+s.effectiveStatus()+` IN ('failed','interrupted') THEN 1 END)
 FROM "schedule_definitions" d LEFT JOIN "schedule_occurrences" o ON o."id"=d."last_occurrence_id" AND o."schedule_id"=d."id" WHERE d."app_name"=? AND `+visibleDefinitions,
		s.stamp(now), s.app).Scan(&all, &system, &enabled, &paused, &attention)
	return map[string]int{"all": all, "business": all - system, "system": system, "enabled": enabled, "paused": paused, "attention": attention}, err
}
