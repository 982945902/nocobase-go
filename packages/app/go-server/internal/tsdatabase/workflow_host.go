package tsdatabase

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"nocobase.local/server/internal/migration"
	"nocobase.local/server/internal/script"
)

const (
	workflowMaxRows      = 10_000
	workflowMaxHostCalls = 1_000_000
	workflowMaxPayload   = 8 << 20
)

var workflowName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]*$`)

func workflowAction(factory script.HostInstantiator, prefix, name, mode string, operations map[string][]step) migration.Action {
	return func(ctx context.Context, conn migration.Conn) error {
		return runWorkflow(ctx, conn, factory, prefix, name, mode, operations, nil)
	}
}

func runWorkflow(ctx context.Context, conn migration.Conn, factory script.HostInstantiator, prefix, name, mode string, operations map[string][]step, scope stockScope) error {
	host := workflowHost{conn: conn, prefix: prefix, operations: maps.Clone(operations), columns: map[string]map[string]workflowColumn{}, scope: scope}
	if err := conn.QueryRowContext(ctx, `SELECT pg_catalog.current_schema()`).Scan(&host.schema); err != nil {
		return fmt.Errorf("resolve workflow task schema: %w", err)
	}
	instance, err := factory.InstantiateWithHost(ctx, host.call)
	if err != nil {
		return err
	}
	defer instance.Close()
	input, err := json.Marshal(map[string]string{"name": name, "mode": mode})
	if err != nil {
		return err
	}
	if _, err := instance.Invoke(script.Maintenance(ctx), input); err != nil {
		return err
	}
	if !host.finished {
		return errors.New("incomplete workflow database task")
	}
	if scope != nil && host.scriptErr == nil && len(host.operations) > 0 {
		return errors.New("stock migration skipped a required schema operation")
	}
	return host.scriptErr
}

type workflowHost struct {
	scope          stockScope
	conn           migration.Conn
	schema, prefix string
	operations     map[string][]step
	repeated       map[string]int
	columns        map[string]map[string]workflowColumn
	calls          int
	finished       bool
	scriptErr      error
}

type workflowColumn struct {
	physical, kind string
}

type workflowRequest struct {
	Distinct bool                         `json:"distinct"`
	Table    string                       `json:"table"`
	Name     string                       `json:"name"`
	Text     string                       `json:"text"`
	Error    *string                      `json:"error"`
	Columns  []string                     `json:"columns"`
	Where    []workflowCondition          `json:"where"`
	Order    []workflowOrder              `json:"order"`
	Limit    *int                         `json:"limit"`
	Rows     []map[string]json.RawMessage `json:"rows"`
}

type workflowCondition struct {
	Or       []workflowCondition `json:"or"`
	Field    string              `json:"field"`
	Operator string              `json:"operator"`
	Value    json.RawMessage     `json:"value"`
}

type workflowOrder struct {
	Field     string `json:"field"`
	Direction string `json:"direction"`
}

func (h *workflowHost) call(ctx context.Context, method string, payload json.RawMessage) (json.RawMessage, error) {
	h.calls++
	if h.finished || len(payload) > workflowMaxPayload || h.calls > workflowMaxHostCalls {
		return nil, errors.New("workflow task exceeded its host bounds")
	}
	var req workflowRequest
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		return nil, fmt.Errorf("invalid workflow task arguments: %w", err)
	}
	value, err := h.execute(ctx, method, req)
	if err != nil {
		return nil, err
	}
	return json.Marshal(value)
}

func (h *workflowHost) execute(ctx context.Context, method string, req workflowRequest) (any, error) {
	switch method {
	case "finish":
		h.finished = true
		if req.Error != nil {
			h.scriptErr = errors.New(*req.Error)
		}
		return nil, nil
	case "sha256":
		sum := sha256.Sum256([]byte(req.Text))
		return hex.EncodeToString(sum[:]), nil
	case "info":
		slog.InfoContext(ctx, req.Text)
		return nil, nil
	}
	if h.scope != nil {
		switch method {
		case "uuid":
			return uuid.NewRandom()
		case "select", "insert", "update", "delete", "count", "hasCollection":
			if !h.scope.allows(method, req) {
				return nil, errors.New("stock migration query outside granted scope")
			}
		case "createCollection", "alterCollection", "dropCollection", "dropIndex", "alterField":
		default:
			return nil, errors.New("unsupported stock migration operation")
		}
	} else if !strings.HasPrefix(req.Table, h.prefix) || len(physicalName(req.Table)) > 63 || !workflowName.MatchString(req.Table) {
		return nil, fmt.Errorf("workflow operation %q denied for %q", method, req.Table)
	}
	switch method {
	case "createCollection", "alterCollection", "dropCollection", "dropConstraint", "dropIndex", "alterField":
		key := method + ":" + req.Table
		if method == "dropIndex" || method == "alterField" {
			key += ":" + req.Name
		}
		if h.scope != nil {
			if h.repeated == nil {
				h.repeated = make(map[string]int)
			}
			h.repeated[key]++
			if n := h.repeated[key]; n > 1 {
				key += ":" + strconv.Itoa(n)
			}
		}
		steps, ok := h.operations[key]
		if !ok {
			return nil, fmt.Errorf("workflow schema operation %q was not packaged", key)
		}
		delete(h.operations, key)
		if method != "createCollection" {
			columns, err := h.tableColumns(ctx, req.Table)
			if err != nil {
				return nil, err
			}
			if len(columns) == 0 {
				return nil, fmt.Errorf("workflow collection %q is missing", req.Table)
			}
		}
		delete(h.columns, req.Table)
		if method == "dropConstraint" {
			return nil, h.dropVersionConstraint(ctx, req.Table, req.Name)
		}
		return nil, action(steps)(ctx, h.conn)
	case "hasCollection":
		if h.scope != nil {
			var exists bool
			err := h.conn.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM __nocobase_collection_metadata WHERE name=$1)`, req.Table).Scan(&exists)
			return exists, err
		}
		columns, err := h.tableColumns(ctx, req.Table)
		return len(columns) != 0, err
	case "getCollection":
		return h.collectionConstraints(ctx, req.Table)
	case "count":
		if h.scope == nil {
			return nil, errors.New("unsupported workflow count")
		}
		var count int64
		err := h.conn.QueryRowContext(ctx, `SELECT count(*) FROM `+h.table(req.Table)).Scan(&count)
		return count, err
	case "select", "insert", "update", "delete":
		if method == "delete" && h.scope == nil {
			return nil, errors.New("unsupported workflow delete")
		}
		columns, err := h.tableColumns(ctx, req.Table)
		if err != nil {
			return nil, err
		}
		if len(columns) == 0 {
			return nil, fmt.Errorf("workflow collection %q is missing", req.Table)
		}
		return h.query(ctx, method, req, columns)
	default:
		return nil, fmt.Errorf("unsupported workflow operation %q", method)
	}
}

func (h *workflowHost) table(name string) string {
	return pgx.Identifier{h.schema, physicalName(name)}.Sanitize()
}

func workflowLogicalName(name string) string {
	parts := strings.Split(name, "_")
	for i := 1; i < len(parts); i++ {
		if parts[i] != "" {
			parts[i] = strings.ToUpper(parts[i][:1]) + parts[i][1:]
		}
	}
	return strings.Join(parts, "")
}

func (h *workflowHost) tableColumns(ctx context.Context, name string) (map[string]workflowColumn, error) {
	if columns, ok := h.columns[name]; ok {
		return columns, nil
	}
	rows, err := h.conn.QueryContext(ctx, `SELECT a.attname, t.typname
FROM pg_catalog.pg_attribute a
JOIN pg_catalog.pg_type t ON t.oid = a.atttypid
JOIN pg_catalog.pg_class c ON c.oid = a.attrelid AND c.relkind IN ('r', 'p')
JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = $1 AND c.relname = $2 AND a.attnum > 0 AND NOT a.attisdropped`, h.schema, physicalName(name))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	columns := map[string]workflowColumn{}
	for rows.Next() {
		var column workflowColumn
		if err := rows.Scan(&column.physical, &column.kind); err != nil {
			return nil, err
		}
		columns[workflowLogicalName(column.physical)] = column
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	h.columns[name] = columns
	return columns, nil
}

type workflowConstraint struct {
	Name   string   `json:"name"`
	Type   string   `json:"type"`
	Fields []string `json:"fields"`
	Index  bool     `json:"-"`
}

func (h *workflowHost) collectionConstraints(ctx context.Context, table string) (any, error) {
	constraints, err := h.uniqueConstraints(ctx, table)
	if err != nil {
		return nil, err
	}
	var keys []workflowConstraint
	var indexes []map[string]any
	for _, constraint := range constraints {
		if constraint.Index {
			indexes = append(indexes, map[string]any{
				"name": constraint.Name, "fields": constraint.Fields, "db": map[string]bool{"unique": true},
			})
		} else {
			keys = append(keys, constraint)
		}
	}
	return map[string]any{"constraints": keys, "indexes": indexes}, nil
}

func (h *workflowHost) uniqueConstraints(ctx context.Context, table string) ([]workflowConstraint, error) {
	rows, err := h.conn.QueryContext(ctx, `SELECT COALESCE(con.conname, idx.relname), con.oid IS NULL,
       json_agg(a.attname ORDER BY key.ordinality)::text
FROM pg_catalog.pg_class c
JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
JOIN pg_catalog.pg_index i ON i.indrelid = c.oid
JOIN pg_catalog.pg_class idx ON idx.oid = i.indexrelid
LEFT JOIN pg_catalog.pg_constraint con ON con.conindid = i.indexrelid AND con.contype = 'u'
CROSS JOIN LATERAL unnest(i.indkey) WITH ORDINALITY AS key(attnum, ordinality)
JOIN pg_catalog.pg_attribute a ON a.attrelid = c.oid AND a.attnum = key.attnum
WHERE n.nspname = $1 AND c.relname = $2 AND i.indisunique AND NOT i.indisprimary
  AND i.indpred IS NULL AND i.indexprs IS NULL AND key.ordinality <= i.indnkeyatts
GROUP BY idx.relname, con.oid, con.conname
ORDER BY COALESCE(con.conname, idx.relname)`, h.schema, physicalName(table))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var constraints []workflowConstraint
	for rows.Next() {
		var constraint workflowConstraint
		var raw []byte
		if err := rows.Scan(&constraint.Name, &constraint.Index, &raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &constraint.Fields); err != nil {
			return nil, err
		}
		constraint.Type = "unique"
		for i, field := range constraint.Fields {
			constraint.Fields[i] = workflowLogicalName(field)
		}
		constraints = append(constraints, constraint)
	}
	return constraints, rows.Err()
}

func (h *workflowHost) dropVersionConstraint(ctx context.Context, table, name string) error {
	constraints, err := h.uniqueConstraints(ctx, table)
	if err != nil {
		return err
	}
	for _, constraint := range constraints {
		if constraint.Name == name && slices.Equal(constraint.Fields, []string{"lifecycle", "recordId", "version"}) {
			statement := "ALTER TABLE " + h.table(table) + " DROP CONSTRAINT " + pgx.Identifier{name}.Sanitize()
			if constraint.Index {
				statement = "DROP INDEX " + pgx.Identifier{h.schema, name}.Sanitize()
			}
			_, err := h.conn.ExecContext(ctx, statement)
			return err
		}
	}
	return fmt.Errorf("workflow version constraint %q is missing", name)
}

func (h *workflowHost) query(ctx context.Context, method string, req workflowRequest, columns map[string]workflowColumn) (any, error) {
	var args []any
	field := func(name string) (string, error) {
		column, ok := columns[name]
		if !ok {
			return "", fmt.Errorf("unknown workflow field %q on %q", name, req.Table)
		}
		return pgx.Identifier{column.physical}.Sanitize(), nil
	}
	bind := func(name string, raw json.RawMessage) (string, error) {
		value, err := workflowValue(columns[name].kind, raw)
		if err != nil {
			return "", fmt.Errorf("workflow field %q on %q: %w", name, req.Table, err)
		}
		args = append(args, value)
		return "$" + strconv.Itoa(len(args)), nil
	}
	predicate := func(condition workflowCondition) (string, error) {
		column, err := field(condition.Field)
		if err != nil {
			return "", err
		}
		switch condition.Operator {
		case "=", ">", "like", "!=":
			parameter, err := bind(condition.Field, condition.Value)
			return column + " " + condition.Operator + " " + parameter, err
		case "is", "is not":
			if string(condition.Value) != "null" {
				return "", errors.New("workflow IS supports only null")
			}
			return column + " " + condition.Operator + " NULL", nil
		case "in":
			var values []json.RawMessage
			if err := json.Unmarshal(condition.Value, &values); err != nil || len(values) > workflowMaxRows || len(values) == 0 {
				return "", errors.New("invalid workflow IN list")
			}
			params := make([]string, len(values))
			for i, v := range values {
				params[i], err = bind(condition.Field, v)
				if err != nil {
					return "", err
				}
			}
			return column + " IN (" + strings.Join(params, ",") + ")", nil
		default:
			return "", fmt.Errorf("unsupported workflow predicate %q", condition.Operator)
		}
	}
	var predicates []string
	for _, condition := range req.Where {
		if len(condition.Or) > 0 {
			parts := make([]string, 0, len(condition.Or))
			for _, part := range condition.Or {
				expr, err := predicate(part)
				if err != nil {
					return nil, err
				}
				parts = append(parts, expr)
			}
			predicates = append(predicates, "("+strings.Join(parts, " OR ")+")")
		} else {
			expr, err := predicate(condition)
			if err != nil {
				return nil, err
			}
			predicates = append(predicates, expr)
		}
	}
	where := ""
	if len(predicates) > 0 {
		where = " WHERE " + strings.Join(predicates, " AND ")
	}
	table := h.table(req.Table)
	if method == "select" {
		names := req.Columns
		if names == nil {
			names = slices.Sorted(maps.Keys(columns))
		}
		projection := make([]string, 0, len(names))
		for _, name := range names {
			column, err := field(name)
			if err != nil {
				return nil, err
			}
			projection = append(projection, column+" AS "+pgx.Identifier{name}.Sanitize())
		}
		if len(projection) == 0 {
			projection = append(projection, "1 AS present")
		}
		order := make([]string, 0, len(req.Order))
		for _, item := range req.Order {
			column, err := field(item.Field)
			if err != nil {
				return nil, err
			}
			if item.Direction != "asc" && item.Direction != "desc" {
				return nil, fmt.Errorf("unsupported workflow sort %q", item.Direction)
			}
			order = append(order, column+" "+item.Direction)
		}
		statement := "SELECT "
		if req.Distinct {
			statement += "DISTINCT "
		}
		statement += strings.Join(projection, ", ") + " FROM " + table + where
		if len(order) > 0 {
			statement += " ORDER BY " + strings.Join(order, ", ")
		}
		limit := workflowMaxRows + 1
		if req.Limit != nil {
			limit = *req.Limit
			if limit < 0 || limit > workflowMaxRows {
				return nil, errors.New("invalid workflow query limit")
			}
		}
		statement += " LIMIT " + strconv.Itoa(limit)
		return workflowRead(ctx, h.conn, "SELECT pg_catalog.row_to_json(result) FROM ("+statement+") AS result", args)
	}
	if method == "delete" {
		if where == "" {
			return nil, errors.New("missing workflow delete condition")
		}
		_, err := h.conn.ExecContext(ctx, "DELETE FROM "+table+where, args...)
		return []any{}, err
	}
	if len(req.Rows) > workflowMaxRows || (method == "update" && (len(req.Rows) != 1 || where == "")) {
		return nil, errors.New("invalid workflow mutation")
	}
	for _, row := range req.Rows {
		names := slices.Sorted(maps.Keys(row))
		if len(names) == 0 {
			return nil, errors.New("empty workflow mutation")
		}
		fields, values := make([]string, 0, len(names)), make([]string, 0, len(names))
		for _, name := range names {
			column, err := field(name)
			if err != nil {
				return nil, err
			}
			parameter, err := bind(name, row[name])
			if err != nil {
				return nil, err
			}
			fields = append(fields, column)
			if method == "update" {
				values = append(values, column+" = "+parameter)
			} else {
				values = append(values, parameter)
			}
		}
		statement := "INSERT INTO " + table + " (" + strings.Join(fields, ", ") + ") VALUES (" + strings.Join(values, ", ") + ")"
		if method == "update" {
			statement = "UPDATE " + table + " SET " + strings.Join(values, ", ") + where
		}
		if _, err := h.conn.ExecContext(ctx, statement, args...); err != nil {
			return nil, err
		}
		args = args[:0]
	}
	return []any{}, nil
}

func workflowRead(ctx context.Context, conn migration.Conn, statement string, args []any) ([]json.RawMessage, error) {
	rows, err := conn.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]json.RawMessage, 0)
	size := 0
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		size += len(raw)
		if len(result) >= workflowMaxRows || size > workflowMaxPayload {
			return nil, errors.New("workflow query exceeded its result bounds")
		}
		result = append(result, raw)
	}
	return result, rows.Err()
}

func workflowValue(kind string, raw json.RawMessage) (any, error) {
	if string(raw) == "null" {
		return nil, nil
	}
	switch kind {
	case "json", "jsonb":
		return string(raw), nil
	case "timestamptz", "timestamp":
		var value time.Time
		err := json.Unmarshal(raw, &value)
		if err != nil && kind == "timestamp" {
			var local string
			if json.Unmarshal(raw, &local) == nil {
				value, err = time.Parse("2006-01-02T15:04:05", local)
				return pgtype.Timestamp{Time: value, Valid: true}, err
			}
		}
		return &value, err
	default:
		return seedValue("", raw)
	}
}
