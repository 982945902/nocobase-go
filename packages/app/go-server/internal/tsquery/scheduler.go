package tsquery

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"nocobase.local/server/internal/collection"
	"nocobase.local/server/internal/sqlsyntax"
)

const (
	scheduleDefinitions = "schedule_definitions"
	scheduleOccurrences = "schedule_occurrences"
)

// NewScheduler borrows the application's PostgreSQL connection for the
// scheduler plugin. All its operations are scoped to appName.
func NewScheduler(db *sql.DB, appName string) *Adapter {
	return &Adapter{db: db, dialect: sqlsyntax.PostgreSQL, scheduler: &schedulerAccess{appName: appName}}
}

type schedulerAccess struct {
	appName string
}

// Sensitive columns are intentionally absent from these projections and predicates.
var schedulerDefinitions = schedulerFields(
	"id appName key sourceType title description definitionHash cron timezone runLimit enabled targetType lifecycleState inactiveReason syncStatus syncError lastSeenManifest runCount appliedLimit lastOccurrenceId scope jobName backendName visibility titleI18n descriptionI18n everyMs overlap pausable manualTrigger activeLeaseToken activeOccurrenceId scheduledCount",
	"fromDate toDate deactivatedAt createdAt updatedAt nextRunAt lastRunAt leaseExpiresAt", "",
)

var schedulerOccurrences = schedulerFields(
	"id scheduleId definitionHash status reason targetType targetReferenceType targetReferenceId executionCount triggerType durationMs triggeredByUserId leaseToken attempt",
	"scheduledAt startedAt lastStartedAt acceptedAt lastObservedAt finishedAt createdAt updatedAt leaseExpiresAt", "resultSummary",
)

var schedulerJoinedFields = func() map[string]collection.Field {
	fields := make(map[string]collection.Field, len(schedulerDefinitions)+len(schedulerOccurrences))
	for name, field := range schedulerDefinitions {
		fields["d."+name] = field
	}
	for name, field := range schedulerOccurrences {
		fields["o."+name] = field
	}
	return fields
}()

func schedulerFields(scalars, dates, jsonColumns string) map[string]collection.Field {
	fields := make(map[string]collection.Field)
	for _, group := range []struct{ names, kind string }{{scalars, ""}, {dates, "datetimeTz"}, {jsonColumns, "json"}} {
		for _, name := range strings.Fields(group.names) {
			var column strings.Builder
			for _, ch := range name {
				if ch >= 'A' && ch <= 'Z' {
					column.WriteByte('_')
					ch += 'a' - 'A'
				}
				column.WriteRune(ch)
			}
			fields[name] = collection.Field{Column: column.String(), Type: group.kind}
		}
	}
	return fields
}

func (a *Adapter) executeScheduler(ctx context.Context, db executor, req request) (any, error) {
	if a.scheduler.appName == "" {
		return nil, errors.New("scheduler queries require an application name")
	}
	statement, fields, err := a.scheduler.statement(req)
	if err != nil {
		return nil, err
	}
	text, args := a.dialect.Compile(statement)
	if len(args) > 999 {
		return nil, errors.New("too many structured query parameters")
	}
	if req.Operation == "select" {
		rows, err := readRows(ctx, db, text, args, fields)
		return rows, schedulerDatabaseError(err)
	}
	result, err := db.ExecContext(ctx, text, args...)
	if err != nil {
		return nil, schedulerDatabaseError(err)
	}
	if req.Operation == "insert" && req.Table == scheduleOccurrences {
		count, err := result.RowsAffected()
		if err != nil {
			return nil, schedulerDatabaseError(err)
		}
		if count == 0 {
			return nil, errors.New("schedule is unavailable for this application")
		}
	}
	return mutationResult(req.Operation, result)
}

func schedulerDatabaseError(err error) error {
	if err == nil {
		return nil
	}
	// PostgreSQL can include failing row contents in its error detail.
	var pg interface{ SQLState() string }
	if errors.As(err, &pg) {
		return fmt.Errorf("scheduler query failed (SQLSTATE %s)", pg.SQLState())
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	return errors.New("scheduler query failed")
}

func (s schedulerAccess) statement(req request) (sqlsyntax.Fragment, map[string]collection.Field, error) {
	c := compiler{dialect: sqlsyntax.PostgreSQL, scheduler: true}
	var table sqlsyntax.Fragment
	switch req.Table {
	case scheduleDefinitions:
		c.fields = schedulerDefinitions
		table = raw(`"schedule_definitions"`)
		c.scope = s.ownsDefinition("")
	case scheduleOccurrences:
		c.fields = schedulerOccurrences
		table = raw(`"schedule_occurrences"`)
		c.scope = s.ownedOccurrence(raw(`"schedule_occurrences"."schedule_id"`))
	case scheduleDefinitions + " as d":
		if req.Operation != "select" || req.Join == nil || *req.Join != (queryJoin{scheduleOccurrences + " as o", "o.id", "d.lastOccurrenceId"}) {
			return sqlsyntax.Fragment{}, nil, errors.New("unsupported scheduler join")
		}
		c.fields = schedulerJoinedFields
		// A stale or corrupt lastOccurrenceId must never expose another schedule's run.
		table = raw(`"schedule_definitions" AS "d" INNER JOIN "schedule_occurrences" AS "o" ON "o"."id" = "d"."last_occurrence_id" AND "o"."schedule_id" = "d"."id"`)
		c.scope = s.ownsDefinition(`"d".`)
	case scheduleOccurrences + " as o":
		if req.Operation != "select" || req.Join == nil || *req.Join != (queryJoin{scheduleDefinitions + " as d", "d.id", "o.scheduleId"}) {
			return sqlsyntax.Fragment{}, nil, errors.New("unsupported scheduler join")
		}
		c.fields = schedulerJoinedFields
		table = raw(`"schedule_occurrences" AS "o" INNER JOIN "schedule_definitions" AS "d" ON "d"."id" = "o"."schedule_id"`)
		c.scope = s.ownsDefinition(`"d".`)
	default:
		return sqlsyntax.Fragment{}, nil, errors.New("unsupported scheduler table")
	}
	if req.Join != nil && (req.Table == scheduleDefinitions || req.Table == scheduleOccurrences) {
		return sqlsyntax.Fragment{}, nil, errors.New("unsupported scheduler join")
	}
	if req.Operation == "select" {
		return c.schedulerSelect(table, req)
	}
	statement, err := s.mutation(c, table, req)
	return statement, nil, err
}

func schedulerSelection(spec string) (string, string) {
	if name, alias, ok := strings.Cut(spec, " as "); ok {
		return name, alias
	}
	if _, name, ok := strings.Cut(spec, "."); ok {
		return spec, name
	}
	return spec, spec
}

func (c compiler) schedulerSelect(table sqlsyntax.Fragment, req request) (sqlsyntax.Fragment, map[string]collection.Field, error) {
	if req.All || req.AllFrom != nil {
		var qualifier string
		if req.Join != nil && !req.All && req.AllFrom != nil && (*req.AllFrom == "o" || *req.AllFrom == "d") {
			qualifier = *req.AllFrom + "."
		} else if req.Join != nil || !req.All || req.AllFrom != nil {
			return sqlsyntax.Fragment{}, nil, errors.New("unsupported scheduler selectAll scope")
		}
		if req.Count != "" {
			return sqlsyntax.Fragment{}, nil, errors.New("scheduler selectAll does not support count")
		}
		columns := make([]string, 0, len(c.fields)+len(req.Columns))
		for _, name := range slices.Sorted(maps.Keys(c.fields)) {
			if strings.HasPrefix(name, qualifier) {
				columns = append(columns, name)
			}
		}
		req.Columns = append(columns, req.Columns...)
		req.All = false
	}
	fields := make(map[string]collection.Field, len(req.Columns)+1)
	if req.Count != "" {
		if len(req.Count) > 63 {
			return sqlsyntax.Fragment{}, nil, errors.New("scheduler count alias is too long")
		}
		fields[req.Count] = collection.Field{}
	}
	for _, spec := range req.Columns {
		name, output := schedulerSelection(spec)
		if _, exists := fields[output]; exists || len(output) > 63 {
			return sqlsyntax.Fragment{}, nil, errors.New("invalid scheduler output column")
		}
		fields[output] = c.fields[name]
	}
	statement, err := c.selectStatement(table, req)
	return statement, fields, err
}

func (s schedulerAccess) ownsDefinition(qualifier string) sqlsyntax.Fragment {
	return join("", raw(qualifier+`"app_name" = `), bind(s.appName),
		raw(` AND `+qualifier+`"visibility" IN ('business', 'system')`))
}

func (s schedulerAccess) ownedOccurrence(scheduleID sqlsyntax.Fragment) sqlsyntax.Fragment {
	return join("", raw(`EXISTS (SELECT 1 FROM "schedule_definitions" AS "owner" WHERE "owner"."id" = `), scheduleID,
		raw(" AND "), s.ownsDefinition(`"owner".`), raw(")"))
}

func (s schedulerAccess) mutation(c compiler, table sqlsyntax.Fragment, req request) (sqlsyntax.Fragment, error) {
	if req.Join != nil || req.All || req.AllFrom != nil || req.Columns != nil || req.Count != "" || req.Group != nil || req.Having != nil || req.Order != nil || req.Limit != nil || req.Offset != nil {
		return sqlsyntax.Fragment{}, errors.New("unsupported scheduler mutation options")
	}
	switch req.Operation {
	case "insert":
		if req.Where != nil || len(req.Values) == 0 {
			return sqlsyntax.Fragment{}, errors.New("scheduler insert requires values and does not support predicates")
		}
		if req.Table == scheduleDefinitions {
			var appName string
			if json.Unmarshal(req.Values["appName"], &appName) != nil || s.appName != appName {
				return sqlsyntax.Fragment{}, errors.New("scheduler definition must belong to this application")
			}
			c.fields = maps.Clone(c.fields)
			c.fields["targetConfig"] = collection.Field{Column: "target_config", Type: "json"}
			return c.writeStatement(table, req, sqlsyntax.Fragment{})
		}
		var scheduleID string
		if json.Unmarshal(req.Values["scheduleId"], &scheduleID) != nil || scheduleID == "" {
			return sqlsyntax.Fragment{}, errors.New("scheduler occurrence requires a scheduleId")
		}
		where := join("", raw(" WHERE "), s.ownedOccurrence(bind(scheduleID)))
		return c.writeStatement(table, req, where)
	case "update", "delete":
		if len(req.Where) == 0 {
			return sqlsyntax.Fragment{}, errors.New("scheduler update and delete require a predicate")
		}
		where, err := c.where(req.Where, true)
		if err != nil {
			return sqlsyntax.Fragment{}, err
		}
		if req.Operation == "delete" {
			if req.Table != scheduleOccurrences || req.Values != nil {
				return sqlsyntax.Fragment{}, errors.New("unsupported scheduler delete")
			}
			return join("", raw("DELETE FROM "), table, where), nil
		}
		c.fields = maps.Clone(c.fields)
		delete(c.fields, "id")
		delete(c.fields, "appName")
		delete(c.fields, "scheduleId")
		if req.Table == scheduleOccurrences {
			c.fields["targetReceipt"] = collection.Field{Column: "target_receipt", Type: "json"}
		}
		return c.writeStatement(table, req, where)
	default:
		return sqlsyntax.Fragment{}, errors.New("unsupported scheduler query operation")
	}
}

func (c compiler) schedulerValue(name string, input json.RawMessage) (any, error) {
	if name == "visibility" {
		var visibility string
		if json.Unmarshal(input, &visibility) != nil || (visibility != "business" && visibility != "system") {
			return nil, errors.New("scheduler definition requires business or system visibility")
		}
		return visibility, nil
	}
	if c.fields[name].Type != "json" || (name != "targetConfig" && string(input) == "null") {
		return c.fieldValue(name, input)
	}
	if name == "targetReceipt" {
		return nil, errors.New("scheduler may only clear a target receipt")
	}
	// Upstream supplies JSON strings for values destined for PostgreSQL JSON columns.
	if len(input) > 0 && input[0] == '"' {
		var text string
		if err := json.Unmarshal(input, &text); err != nil {
			return nil, errors.New("invalid scheduler JSON value")
		}
		input = json.RawMessage(text)
	}
	if name == "targetConfig" {
		var config map[string]json.RawMessage
		if json.Unmarshal(input, &config) != nil || config == nil || len(config) != 0 {
			return nil, errors.New("scheduler definition requires an empty target configuration")
		}
	}
	return c.fieldValue(name, input)
}

func (c compiler) schedulerHaving(req request) (sqlsyntax.Fragment, error) {
	term := req.Having
	if !c.scheduler || req.Count == "" || !term.Count || term.Operator != ">" || term.Column != "" || term.Ref != "" || term.Not != nil || term.Or != nil || term.And != nil {
		return sqlsyntax.Fragment{}, errors.New("unsupported scheduler having predicate")
	}
	var threshold *int64
	if json.Unmarshal(term.Value, &threshold) != nil || threshold == nil || *threshold < 0 {
		return sqlsyntax.Fragment{}, errors.New("scheduler count threshold must be a nonnegative integer")
	}
	return join("", raw("COUNT(*) > "), bind(*threshold)), nil
}

func (c compiler) schedulerComparison(column sqlsyntax.Fragment, term condition) (sqlsyntax.Fragment, error) {
	if term.Ref != "" {
		if term.Value != nil || term.Column != "d.activeOccurrenceId" || term.Operator != "<>" || term.Ref != "o.id" {
			return sqlsyntax.Fragment{}, errors.New("unsupported scheduler column comparison")
		}
		ref, err := c.column(term.Ref)
		return join("", column, raw(" <> "), ref), err
	}
	if term.Operator == "<>" {
		value, err := c.fieldValue(term.Column, term.Value)
		return join("", column, raw(" <> "), bind(value)), err
	}
	var values []*string
	if json.Unmarshal(term.Value, &values) != nil || len(values) == 0 {
		return sqlsyntax.Fragment{}, errors.New("scheduler IN requires a nonempty string array")
	}
	operator := " = ANY("
	if term.Operator == "not in" {
		operator = " <> ALL("
	}
	return join("", column, raw(operator), bind(values), raw("::text[])")), nil
}
