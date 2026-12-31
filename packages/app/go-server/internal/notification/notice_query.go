package notification

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"nocobase.local/server/internal/database"
)

// ScriptQueryScope attributes new delivery envelopes to the host-approved caller.
// The host checks receipt visibility before allowing an external caller to use the store.
type ScriptQueryScope struct {
	Owner  string
	Direct bool
	Actor  string
}

type scriptQueryScopeKey struct{}

func WithScriptQueryScope(ctx context.Context, scope ScriptQueryScope) context.Context {
	return context.WithValue(ctx, scriptQueryScopeKey{}, scope)
}

type scriptAttemptKey struct{}

type scriptAttemptSubmission struct {
	deliveryID string
	submitted  func(string)
	mu         sync.Mutex
	tx         *sql.Tx
	sequence   int64
}

// WithScriptAttempt reports the attempt inserted for a successful submitting transition
// on this delivery. The callback is provisional until the host commits the transaction.
func WithScriptAttempt(ctx context.Context, deliveryID string, submitted func(attemptID string)) context.Context {
	return context.WithValue(ctx, scriptAttemptKey{}, &scriptAttemptSubmission{deliveryID: deliveryID, submitted: submitted})
}

type scriptColumnKind uint8

const (
	scriptText scriptColumnKind = iota
	scriptDate
	scriptInteger
	scriptBoolean
	scriptJSON
	scriptMessage
)

type scriptColumn struct {
	logical, physical string
	kind              scriptColumnKind
	mutable           bool
}

type scriptTable struct {
	physical string
	columns  []scriptColumn
}

var scriptTables = map[string]scriptTable{
	"notificationDispatches": {"notification_dispatches", []scriptColumn{
		{"id", "id", scriptText, false},
		{"idempotencyKey", "idempotency_key", scriptText, false},
		{"requestFingerprint", "request_fingerprint", scriptText, false},
		{"skipped", "skipped", scriptJSON, false},
		{"sourceType", "source_type", scriptText, false},
		{"sourceReferenceId", "source_reference_id", scriptText, false},
		{"sourceLabel", "source_label", scriptText, false},
		{"sourcePath", "source_path", scriptText, false},
		{"kind", "kind", scriptText, false},
		{"createdAt", "created_at", scriptDate, false},
		{"updatedAt", "updated_at", scriptDate, false},
	}},
	"notificationDeliveries": {"notification_deliveries", []scriptColumn{
		{"id", "id", scriptText, false},
		{"notificationId", "notification_id", scriptText, false},
		{"channelName", "channel_name", scriptText, false},
		{"channelType", "channel_type", scriptText, false},
		{"recipientSnapshot", "recipient_snapshot", scriptJSON, false},
		{"messageSnapshot", "message_snapshot", scriptMessage, false},
		{"recipientKey", "recipient_key", scriptText, false},
		{"providerType", "provider_type", scriptText, false},
		{"attemptCount", "attempt_count", scriptInteger, true},
		{"status", "status", scriptText, true},
		{"nextRunAt", "next_run_at", scriptDate, true},
		{"leaseToken", "lease_token", scriptText, true},
		{"leaseExpiresAt", "lease_expires_at", scriptDate, true},
		{"lastError", "last_error", scriptJSON, true},
		{"retryResolution", "retry_resolution", scriptJSON, true},
		{"providerIdempotency", "provider_idempotency", scriptJSON, true},
		{"createdAt", "created_at", scriptDate, false},
		{"updatedAt", "updated_at", scriptDate, true},
	}},
	"notificationDeliveryAttempts": {"notification_delivery_attempts", []scriptColumn{
		{"id", "id", scriptText, false},
		{"deliveryId", "delivery_id", scriptText, false},
		{"sequence", "sequence", scriptInteger, false},
		{"providerType", "provider_type", scriptText, false},
		{"status", "status", scriptText, true},
		{"startedAt", "started_at", scriptDate, false},
		{"finishedAt", "finished_at", scriptDate, true},
		{"providerMessageId", "provider_message_id", scriptText, true},
		{"errorCategory", "error_category", scriptText, true},
		{"errorCode", "error_code", scriptText, true},
		{"errorMessage", "error_message", scriptText, true},
		{"retryResolution", "retry_resolution", scriptJSON, false},
	}},
	"notificationDeliveryRetryAudits": {"notification_delivery_retry_audits", []scriptColumn{
		{"id", "id", scriptText, false},
		{"deliveryId", "delivery_id", scriptText, false},
		{"resolution", "resolution", scriptJSON, false},
		{"providerIdempotency", "provider_idempotency", scriptJSON, false},
		{"createdAt", "created_at", scriptDate, false},
	}},
	"notificationPreferences": {"notification_preferences", []scriptColumn{
		{"id", "id", scriptText, false},
		{"userId", "user_id", scriptText, false},
		{"kind", "kind", scriptText, false},
		{"channelType", "channel_type", scriptText, false},
		{"enabled", "enabled", scriptBoolean, true},
		{"createdAt", "created_at", scriptDate, false},
		{"updatedAt", "updated_at", scriptDate, true},
	}},
}

type scriptQueryAST struct {
	Operation  string                       `json:"operation"`
	Table      string                       `json:"table"`
	Selections []scriptSelectionNode        `json:"selections"`
	Joins      []scriptJoinNode             `json:"joins"`
	Where      []scriptCondition            `json:"where"`
	GroupBy    []string                     `json:"groupBy"`
	OrderBy    []scriptOrderNode            `json:"orderBy"`
	Limit      *int64                       `json:"limit"`
	Offset     *int64                       `json:"offset"`
	Values     []map[string]json.RawMessage `json:"values"`
	Set        map[string]json.RawMessage   `json:"set"`
}

type scriptSelectionNode struct {
	Type      string          `json:"type"`
	Selection json.RawMessage `json:"selection"`
}

type scriptCountSelection struct {
	Type       string `json:"type"`
	Alias      string `json:"alias"`
	Expression struct {
		Type     string `json:"type"`
		Function string `json:"fn"`
		Distinct bool   `json:"distinct"`
	} `json:"expression"`
}

type scriptJoinNode struct {
	Type       string            `json:"type"`
	Table      string            `json:"table"`
	Conditions []scriptCondition `json:"conditions"`
}

type scriptOrderNode struct {
	Column    string `json:"column"`
	Direction string `json:"direction"`
}

type scriptCondition struct {
	Type        string            `json:"type"`
	LHS         scriptOperand     `json:"lhs"`
	Op          string            `json:"op"`
	RHS         scriptOperand     `json:"rhs"`
	Expressions []scriptCondition `json:"expressions"`
}

type scriptOperand struct {
	Type      string          `json:"type"`
	Reference string          `json:"reference"`
	Value     json.RawMessage `json:"value"`
}

type scriptQueryDB interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// PostgreSQL's bind count is encoded as an unsigned 16-bit integer.
const scriptMaxParameters = 65535

var errInvalidScriptQuery = errors.New("invalid notification query")

// ScriptQuery executes a guarded subset of the upstream notification store's query AST.
// The caller owns all transactions, including savepoints and error translation.
func (s *Service) ScriptQuery(ctx context.Context, tx *sql.Tx, raw json.RawMessage) (any, error) {
	if s.db == nil || !database.IsPostgres(s.db) {
		return nil, errors.New("notification script queries require PostgreSQL")
	}
	var ast scriptQueryAST
	if err := decodeScriptQuery(raw, &ast); err != nil {
		return nil, err
	}
	base, err := parseScriptSource(ast.Table)
	if err != nil {
		return nil, err
	}
	if scope, _ := ctx.Value(scriptQueryScopeKey{}).(ScriptQueryScope); scope.Actor != "" {
		if base.logical != "notificationPreferences" || len(ast.Joins) != 0 {
			return nil, errInvalidScriptQuery
		}
		if ast.Operation == "insert" {
			for _, row := range ast.Values {
				var id string
				if json.Unmarshal(row["userId"], &id) != nil || id != scope.Actor {
					return nil, errInvalidScriptQuery
				}
			}
		} else if !hasScriptTextEquality(base, ast.Where, "userId", scope.Actor) || ast.Set["userId"] != nil {
			return nil, errInvalidScriptQuery
		}
	}
	var db scriptQueryDB = s.db
	if tx != nil {
		db = tx
	}
	query := scriptQueryCompiler{base: base}
	switch ast.Operation {
	case "select":
		if ast.Set != nil || ast.Values != nil {
			return nil, errInvalidScriptQuery
		}
		return s.selectScriptRows(ctx, db, &query, ast)
	case "insert", "update":
		if base.alias != base.logical || len(ast.Selections)+len(ast.Joins)+len(ast.OrderBy)+len(ast.GroupBy) != 0 || ast.Limit != nil || ast.Offset != nil {
			return nil, errInvalidScriptQuery
		}
		if ast.Operation == "insert" {
			if ast.Set != nil || len(ast.Where) != 0 {
				return nil, errInvalidScriptQuery
			}
			result, err := s.insertScriptRows(ctx, db, tx != nil, base, ast.Values)
			if err == nil && result["insertedCount"] == 1 && base.logical == "notificationDeliveryAttempts" && len(ast.Values) == 1 && tx != nil {
				if attempt, ok := ctx.Value(scriptAttemptKey{}).(*scriptAttemptSubmission); ok {
					attempt.recordInsert(tx, ast.Values[0])
				}
			}
			return result, err
		}
		if ast.Values != nil {
			return nil, errInvalidScriptQuery
		}
		result, err := updateScriptRows(ctx, db, &query, ast)
		if err == nil && result["updatedCount"] == 1 && base.logical == "notificationDeliveries" && tx != nil {
			if attempt, ok := ctx.Value(scriptAttemptKey{}).(*scriptAttemptSubmission); ok {
				attempt.recordTransition(tx, base, ast)
			}
		}
		return result, err
	default:
		return nil, errInvalidScriptQuery
	}
}

func decodeScriptQuery(raw json.RawMessage, dest any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dest); err != nil {
		return fmt.Errorf("%w: %v", errInvalidScriptQuery, err)
	}
	if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
		return errInvalidScriptQuery
	}
	return nil
}

func splitScriptAlias(value string) (string, string) {
	name, alias, _ := strings.Cut(value, " as ")
	return name, alias
}

func validScriptAlias(value string) bool {
	if len(value) == 0 || len(value) > 63 {
		return false
	}
	for i, c := range value {
		if c != '_' && (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && (i == 0 || c < '0' || c > '9') {
			return false
		}
	}
	return true
}

// Identifiers passed here come from the static schema or validScriptAlias.
func scriptQuote(ident string) string { return `"` + ident + `"` }

type scriptSource struct {
	scriptTable
	logical, alias string
}

func parseScriptSource(value string) (scriptSource, error) {
	name, alias := splitScriptAlias(value)
	table, ok := scriptTables[name]
	if !ok {
		return scriptSource{}, errInvalidScriptQuery
	}
	if alias == "" && name == value {
		alias = name
	}
	if !validScriptAlias(alias) {
		return scriptSource{}, errInvalidScriptQuery
	}
	return scriptSource{table, name, alias}, nil
}

func (s scriptSource) sql() string {
	return scriptQuote(s.physical) + " AS " + scriptQuote(s.alias)
}

func (s scriptSource) column(name string) (scriptColumn, bool) {
	for _, col := range s.columns {
		if col.logical == name {
			return col, true
		}
	}
	return scriptColumn{}, false
}

func (s scriptSource) qualified(physical string) string {
	return scriptQuote(s.alias) + "." + scriptQuote(physical)
}

type scriptQueryCompiler struct {
	base, joined scriptSource
	args         []any
}

func (q *scriptQueryCompiler) bind(value any) string {
	q.args = append(q.args, value)
	return "?"
}

func (q *scriptQueryCompiler) resolve(ref string) (scriptSource, scriptColumn, error) {
	source := q.base
	name := ref
	if qualifier, column, ok := strings.Cut(ref, "."); ok {
		name = column
		switch {
		case qualifier == q.base.alias:
		case q.joined.alias != "" && qualifier == q.joined.alias:
			source = q.joined
		default:
			return scriptSource{}, scriptColumn{}, errInvalidScriptQuery
		}
	} else if q.joined.alias != "" {
		return scriptSource{}, scriptColumn{}, errInvalidScriptQuery
	}
	col, ok := source.column(name)
	if !ok {
		return scriptSource{}, scriptColumn{}, errInvalidScriptQuery
	}
	return source, col, nil
}

func (q *scriptQueryCompiler) scalarRef(ref string) (string, scriptColumn, error) {
	source, col, err := q.resolve(ref)
	if err != nil || col.kind == scriptJSON || col.kind == scriptMessage {
		return "", scriptColumn{}, errInvalidScriptQuery
	}
	return source.qualified(col.physical), col, nil
}

func (q *scriptQueryCompiler) compileJoin(joins []scriptJoinNode) (string, error) {
	if len(joins) == 0 {
		return "", nil
	}
	if len(joins) != 1 || q.base.logical != "notificationDeliveries" {
		return "", errInvalidScriptQuery
	}
	join := joins[0]
	joined, err := parseScriptSource(join.Table)
	if err != nil || joined.logical != "notificationDispatches" || joined.alias == q.base.alias || join.Type != "inner" || len(join.Conditions) != 1 {
		return "", errInvalidScriptQuery
	}
	cond := join.Conditions[0]
	left, right := cond.LHS.Reference, cond.RHS.Reference
	if cond.Type != "binary" || cond.Op != "=" || cond.LHS.Type != "ref" || cond.RHS.Type != "ref" || cond.LHS.Value != nil || cond.RHS.Value != nil || len(cond.Expressions) != 0 {
		return "", errInvalidScriptQuery
	}
	deliveryRef := q.base.alias + ".notificationId"
	dispatchRef := joined.alias + ".id"
	if !(left == deliveryRef && right == dispatchRef || left == dispatchRef && right == deliveryRef) {
		return "", errInvalidScriptQuery
	}
	q.joined = joined
	return " INNER JOIN " + joined.sql() + " ON " + q.base.qualified("notification_id") + " = " + joined.qualified("id"), nil
}

func (q *scriptQueryCompiler) whereSQL(conditions []scriptCondition) (string, error) {
	if len(conditions) == 0 {
		return "", nil
	}
	body, err := q.compileConditions(conditions, " AND ", 0)
	if err != nil {
		return "", err
	}
	return " WHERE " + body, nil
}

func (q *scriptQueryCompiler) compileConditions(conditions []scriptCondition, separator string, depth int) (string, error) {
	if depth > 32 || len(conditions) == 0 {
		return "", errInvalidScriptQuery
	}
	parts := make([]string, 0, len(conditions))
	for _, cond := range conditions {
		var part string
		var err error
		switch cond.Type {
		case "binary":
			part, err = q.compileComparison(cond)
		case "and", "or":
			if cond.LHS.Type != "" || cond.RHS.Type != "" || cond.Op != "" {
				return "", errInvalidScriptQuery
			}
			join := " AND "
			if cond.Type == "or" {
				join = " OR "
			}
			part, err = q.compileConditions(cond.Expressions, join, depth+1)
			part = "(" + part + ")"
		default:
			return "", errInvalidScriptQuery
		}
		if err != nil {
			return "", err
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, separator), nil
}

func (q *scriptQueryCompiler) compileComparison(cond scriptCondition) (string, error) {
	if cond.LHS.Type != "ref" || cond.LHS.Value != nil || cond.RHS.Type != "value" || cond.RHS.Reference != "" || cond.RHS.Value == nil || len(cond.Expressions) != 0 {
		return "", errInvalidScriptQuery
	}
	left, col, err := q.scalarRef(cond.LHS.Reference)
	if err != nil {
		return "", err
	}
	raw := cond.RHS.Value
	switch cond.Op {
	case "is", "is not":
		if !scriptNull(raw) {
			return "", errInvalidScriptQuery
		}
		return left + " " + strings.ToUpper(cond.Op) + " NULL", nil
	case "in":
		var values []json.RawMessage
		if err := json.Unmarshal(raw, &values); err != nil || values == nil || len(values) > scriptMaxParameters-len(q.args) {
			return "", errInvalidScriptQuery
		}
		if len(values) == 0 {
			return "FALSE", nil
		}
		for _, item := range values {
			value, err := scriptColumnValue(col, item)
			if err != nil {
				return "", err
			}
			q.bind(value)
		}
		return left + " IN (" + strings.Repeat("?,", len(values)-1) + "?)", nil
	case "=", "<", "<=", ">=":
		value, err := scriptColumnValue(col, raw)
		if err != nil {
			return "", err
		}
		return left + " " + cond.Op + " " + q.bind(value), nil
	default:
		return "", errInvalidScriptQuery
	}
}

func scriptNull(raw json.RawMessage) bool { return bytes.Equal(raw, []byte("null")) }

func scriptColumnValue(col scriptColumn, raw json.RawMessage) (any, error) {
	if scriptNull(raw) {
		return nil, nil
	}
	switch col.kind {
	case scriptText, scriptDate, scriptJSON:
		var value string
		if json.Unmarshal(raw, &value) == nil {
			switch col.kind {
			case scriptText:
				return value, nil
			case scriptDate:
				if instant, err := time.Parse(time.RFC3339Nano, value); err == nil {
					return instant, nil
				}
			case scriptJSON:
				if json.Valid([]byte(value)) {
					return value, nil
				}
			}
		}
	case scriptInteger:
		var value int32
		if json.Unmarshal(raw, &value) == nil {
			return value, nil
		}
	case scriptBoolean:
		var value bool
		if json.Unmarshal(raw, &value) == nil {
			return value, nil
		}
	}
	return nil, fmt.Errorf("%w: invalid %s value", errInvalidScriptQuery, col.logical)
}

type scriptProjection struct {
	name, sql string
	kind      scriptColumnKind
}

func (q *scriptQueryCompiler) projections(items []scriptSelectionNode) ([]scriptProjection, error) {
	if len(items) == 0 {
		return nil, errInvalidScriptQuery
	}
	var projections []scriptProjection
	seen := make(map[string]bool)
	for _, item := range items {
		switch item.Type {
		case "all":
			if item.Selection != nil {
				return nil, errInvalidScriptQuery
			}
			for _, col := range q.base.columns {
				if seen[col.logical] {
					return nil, errInvalidScriptQuery
				}
				seen[col.logical] = true
				projections = append(projections, scriptProjection{col.logical, q.base.qualified(col.physical), col.kind})
			}
		case "selection":
			projection, err := q.projection(item.Selection)
			if err != nil || seen[projection.name] {
				return nil, errInvalidScriptQuery
			}
			seen[projection.name] = true
			projections = append(projections, projection)
		default:
			return nil, errInvalidScriptQuery
		}
	}
	return projections, nil
}

func (q *scriptQueryCompiler) projection(raw json.RawMessage) (scriptProjection, error) {
	var selection string
	if json.Unmarshal(raw, &selection) == nil {
		ref, alias := splitScriptAlias(selection)
		source, col, err := q.resolve(ref)
		if err != nil {
			return scriptProjection{}, err
		}
		if alias == "" && ref == selection {
			alias = col.logical
		}
		if !validScriptAlias(alias) {
			return scriptProjection{}, errInvalidScriptQuery
		}
		return scriptProjection{alias, source.qualified(col.physical), col.kind}, nil
	}
	var count scriptCountSelection
	if err := decodeScriptQuery(raw, &count); err != nil || count.Type != "aliasedExpression" || count.Expression.Type != "aggregate" || count.Expression.Function != "countAll" || count.Expression.Distinct || !validScriptAlias(count.Alias) {
		return scriptProjection{}, errInvalidScriptQuery
	}
	return scriptProjection{count.Alias, "COUNT(*)", scriptInteger}, nil
}

func (s *Service) selectScriptRows(ctx context.Context, db scriptQueryDB, q *scriptQueryCompiler, ast scriptQueryAST) ([]map[string]any, error) {
	join, err := q.compileJoin(ast.Joins)
	if err != nil {
		return nil, err
	}
	projections, err := q.projections(ast.Selections)
	if err != nil {
		return nil, err
	}
	columns := make([]string, 0, len(projections))
	deliveryID := q.base.qualified("id")
	idIndex, needsID := -1, false
	for i, projection := range projections {
		columns = append(columns, projection.sql)
		if projection.sql == deliveryID {
			idIndex = i
		}
		needsID = needsID || projection.kind == scriptMessage
	}
	if needsID && idIndex < 0 {
		idIndex = len(columns)
		columns = append(columns, deliveryID)
	}
	where, err := q.whereSQL(ast.Where)
	if err != nil {
		return nil, err
	}
	statement := "SELECT " + strings.Join(columns, ", ") + " FROM " + q.base.sql() + join + where
	if len(ast.GroupBy) > 0 {
		group := make([]string, 0, len(ast.GroupBy))
		for _, name := range ast.GroupBy {
			ref, _, err := q.scalarRef(name)
			if err != nil {
				return nil, err
			}
			group = append(group, ref)
		}
		statement += " GROUP BY " + strings.Join(group, ", ")
	}
	if len(ast.OrderBy) > 0 {
		order := make([]string, 0, len(ast.OrderBy))
		for _, by := range ast.OrderBy {
			ref, _, err := q.scalarRef(by.Column)
			if err != nil || (by.Direction != "asc" && by.Direction != "desc") {
				return nil, errInvalidScriptQuery
			}
			order = append(order, ref+" "+strings.ToUpper(by.Direction))
		}
		statement += " ORDER BY " + strings.Join(order, ", ")
	}
	if ast.Limit != nil {
		if *ast.Limit < 0 {
			return nil, errInvalidScriptQuery
		}
		statement += " LIMIT " + q.bind(*ast.Limit)
	}
	if ast.Offset != nil {
		if *ast.Offset < 0 {
			return nil, errInvalidScriptQuery
		}
		statement += " OFFSET " + q.bind(*ast.Offset)
	}
	if len(q.args) > scriptMaxParameters {
		return nil, errInvalidScriptQuery
	}
	rows, err := db.QueryContext(ctx, statement, q.args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return s.scanScriptRows(rows, projections, len(columns), idIndex)
}

func (s *Service) scanScriptRows(rows *sql.Rows, projections []scriptProjection, count, idIndex int) ([]map[string]any, error) {
	values := make([]any, count)
	dest := make([]any, count)
	for i := range values {
		dest[i] = &values[i]
	}
	out := make([]map[string]any, 0)
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		row := make(map[string]any, len(projections))
		for i, projection := range projections {
			value := values[i]
			if value != nil {
				switch projection.kind {
				case scriptDate:
					instant, ok := value.(time.Time)
					if !ok {
						return nil, errors.New("invalid stored notification timestamp")
					}
					value = timestamp(instant)
				case scriptJSON, scriptMessage:
					var id string
					if projection.kind == scriptMessage {
						id, _ = values[idIndex].(string)
					}
					decoded, err := s.readScriptJSON(projection.kind, id, value)
					if err != nil {
						return nil, err
					}
					value = decoded
				}
			}
			row[projection.name] = value
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func (s *Service) readScriptJSON(kind scriptColumnKind, deliveryID string, value any) (json.RawMessage, error) {
	var raw []byte
	switch data := value.(type) {
	case []byte:
		raw = data
	case string:
		raw = []byte(data)
	}
	raw = bytes.TrimSpace(raw)
	if kind != scriptMessage {
		if json.Valid(raw) {
			return json.RawMessage(raw), nil
		}
		return nil, errors.New("invalid stored notification JSON")
	}
	if len(raw) == 0 || deliveryID == "" {
		return nil, errors.New("invalid stored notification message")
	}
	encrypted := raw[0] == '"'
	plain, err := s.openMessage(deliveryID, raw)
	if err != nil {
		return nil, errors.New("could not open stored notification message")
	}
	plain = bytes.TrimSpace(plain)
	if len(plain) == 0 || plain[0] != '{' {
		return nil, errors.New("invalid stored notification message")
	}
	// A provider message can also contain a message field. The Go envelope has
	// only these four keys, and only the nested payload can cross the bridge.
	var envelope struct {
		Message json.RawMessage `json:"message"`
		Context json.RawMessage `json:"context"`
		Owner   json.RawMessage `json:"owner"`
		Direct  json.RawMessage `json:"direct"`
	}
	if err := decodeScriptQuery(plain, &envelope); err == nil {
		if message := bytes.TrimSpace(envelope.Message); len(message) != 0 && message[0] == '{' {
			return message, nil
		}
		if envelope.Message != nil && (envelope.Context != nil || envelope.Owner != nil || envelope.Direct != nil) {
			return nil, errors.New("invalid stored notification message envelope")
		}
	}
	if encrypted || !json.Valid(plain) {
		return nil, errors.New("invalid stored notification message envelope")
	}
	return json.RawMessage(plain), nil
}

func (s *Service) sealScriptMessage(ctx context.Context, idRaw, raw json.RawMessage) (string, error) {
	var id, value string
	if json.Unmarshal(idRaw, &id) != nil || id == "" || json.Unmarshal(raw, &value) != nil {
		return "", errInvalidScriptQuery
	}
	message := strings.TrimSpace(value)
	if len(message) == 0 || message[0] != '{' || !json.Valid([]byte(message)) {
		return "", errInvalidScriptQuery
	}
	scope, _ := ctx.Value(scriptQueryScopeKey{}).(ScriptQueryScope)
	if scope.Direct && scope.Owner == "" {
		return "", errInvalidScriptQuery
	}
	payload, err := json.Marshal(struct {
		Message json.RawMessage `json:"message"`
		Owner   string          `json:"owner,omitempty"`
		Direct  bool            `json:"direct,omitempty"`
	}{json.RawMessage(message), scope.Owner, scope.Direct})
	if err != nil {
		return "", err
	}
	if s.keyError != nil {
		return "", errors.New("notification message encryption is unavailable")
	}
	if !s.keyring.Ready() {
		return string(payload), nil
	}
	sealed, err := s.keyring.Seal(string(payload), "delivery", id)
	if err != nil {
		return "", errors.New("could not seal notification message")
	}
	encoded, err := json.Marshal(sealed)
	return string(encoded), err
}

func (s *Service) insertScriptRows(ctx context.Context, db scriptQueryDB, inTransaction bool, base scriptSource, rows []map[string]json.RawMessage) (map[string]int64, error) {
	if len(rows) == 0 {
		return nil, errInvalidScriptQuery
	}
	included := make(map[string]bool)
	for _, row := range rows {
		if len(row) == 0 {
			return nil, errInvalidScriptQuery
		}
		for name := range row {
			if _, ok := base.column(name); !ok {
				return nil, errInvalidScriptQuery
			}
			included[name] = true
		}
	}
	columns := make([]scriptColumn, 0, len(included))
	names := make([]string, 0, len(included))
	for _, col := range base.columns {
		if included[col.logical] {
			columns = append(columns, col)
			names = append(names, scriptQuote(col.physical))
		}
	}
	batchSize := scriptMaxParameters / len(columns)
	if len(rows) > batchSize && !inTransaction {
		return nil, errors.New("large notification inserts require a transaction")
	}
	prefix := "INSERT INTO " + scriptQuote(base.physical) + " (" + strings.Join(names, ", ") + ") VALUES "
	var inserted int64
	for len(rows) > 0 {
		size := min(batchSize, len(rows))
		var statement strings.Builder
		statement.WriteString(prefix)
		args := make([]any, 0, size*len(columns))
		for i, row := range rows[:size] {
			if i > 0 {
				statement.WriteString(", ")
			}
			statement.WriteByte('(')
			for j, col := range columns {
				if j > 0 {
					statement.WriteString(", ")
				}
				raw, present := row[col.logical]
				if !present {
					statement.WriteString("DEFAULT")
					continue
				}
				var value any
				var err error
				if col.kind == scriptMessage {
					value, err = s.sealScriptMessage(ctx, row["id"], raw)
				} else {
					value, err = scriptColumnValue(col, raw)
				}
				if err != nil {
					return nil, err
				}
				args = append(args, value)
				statement.WriteByte('?')
			}
			statement.WriteByte(')')
		}
		result, err := db.ExecContext(ctx, statement.String(), args...)
		if err != nil {
			return nil, err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return nil, err
		}
		inserted += count
		rows = rows[size:]
	}
	return map[string]int64{"insertedCount": inserted}, nil
}

func updateScriptRows(ctx context.Context, db scriptQueryDB, q *scriptQueryCompiler, ast scriptQueryAST) (map[string]int64, error) {
	if len(ast.Set) == 0 || !hasScriptUpdateKey(q.base, ast.Where) {
		return nil, errInvalidScriptQuery
	}
	assignments := make([]string, 0, len(ast.Set))
	for _, col := range q.base.columns {
		raw, ok := ast.Set[col.logical]
		if !ok || !col.mutable {
			continue
		}
		value, err := scriptColumnValue(col, raw)
		if err != nil {
			return nil, err
		}
		assignments = append(assignments, scriptQuote(col.physical)+" = "+q.bind(value))
	}
	if len(assignments) != len(ast.Set) {
		return nil, errInvalidScriptQuery
	}
	where, err := q.whereSQL(ast.Where)
	if err != nil {
		return nil, err
	}
	if len(q.args) > scriptMaxParameters {
		return nil, errInvalidScriptQuery
	}
	result, err := db.ExecContext(ctx, "UPDATE "+q.base.sql()+" SET "+strings.Join(assignments, ", ")+where, q.args...)
	if err != nil {
		return nil, err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return nil, err
	}
	return map[string]int64{"updatedCount": count}, nil
}

func (a *scriptAttemptSubmission) recordTransition(tx *sql.Tx, base scriptSource, ast scriptQueryAST) {
	var status string
	var sequence int64
	if json.Unmarshal(ast.Set["status"], &status) != nil || status != "submitting" ||
		json.Unmarshal(ast.Set["attemptCount"], &sequence) != nil || sequence < 1 ||
		!hasScriptTextEquality(base, ast.Where, "id", a.deliveryID) ||
		!hasScriptTextEquality(base, ast.Where, "status", "preparing") {
		return
	}
	a.mu.Lock()
	a.tx, a.sequence = tx, sequence
	a.mu.Unlock()
}

func (a *scriptAttemptSubmission) recordInsert(tx *sql.Tx, row map[string]json.RawMessage) {
	var id, deliveryID, status string
	var sequence int64
	if a.submitted == nil || json.Unmarshal(row["id"], &id) != nil || id == "" ||
		json.Unmarshal(row["deliveryId"], &deliveryID) != nil || deliveryID != a.deliveryID ||
		json.Unmarshal(row["status"], &status) != nil || status != "submitting" ||
		json.Unmarshal(row["sequence"], &sequence) != nil {
		return
	}
	a.mu.Lock()
	match := a.tx == tx && a.sequence == sequence
	if match {
		a.tx, a.sequence = nil, 0
	}
	a.mu.Unlock()
	if match {
		a.submitted(id)
	}
}

func hasScriptTextEquality(base scriptSource, where []scriptCondition, column, expected string) bool {
	for _, cond := range where {
		if cond.Type == "binary" && cond.Op == "=" && cond.LHS.Type == "ref" && cond.RHS.Type == "value" &&
			strings.TrimPrefix(cond.LHS.Reference, base.alias+".") == column {
			var value string
			if !scriptNull(cond.RHS.Value) && json.Unmarshal(cond.RHS.Value, &value) == nil && value == expected {
				return true
			}
		}
	}
	return false
}

func hasScriptUpdateKey(base scriptSource, where []scriptCondition) bool {
	equals := make(map[string]bool)
	for _, cond := range where {
		if cond.Type == "binary" && cond.Op == "=" && cond.LHS.Type == "ref" && cond.RHS.Type == "value" && cond.RHS.Value != nil && !scriptNull(cond.RHS.Value) {
			name := strings.TrimPrefix(cond.LHS.Reference, base.alias+".")
			equals[name] = true
		}
	}
	switch base.logical {
	case "notificationDeliveries":
		return equals["id"]
	case "notificationDeliveryAttempts":
		return equals["id"] || equals["deliveryId"] && equals["sequence"]
	case "notificationPreferences":
		return equals["userId"] && equals["kind"] && equals["channelType"]
	default:
		return false
	}
}
