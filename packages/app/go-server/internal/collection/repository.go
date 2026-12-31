package collection

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	mssql "github.com/microsoft/go-mssqldb"
	goora "github.com/sijms/go-ora/v2"
	"nocobase.local/server/internal/repoinput"
	"nocobase.local/server/internal/sqlsyntax"
)

// Do normalizes repository options before executing them.
func (c *Collection) Do(ctx context.Context, action repoinput.Action, options repoinput.Object) (any, error) {
	req, err := repoinput.Normalize(action, options, c.Input(), nil)
	if err != nil {
		return nil, err
	}
	return c.Execute(ctx, req)
}

// Execute runs a normalized request in a single transaction. Database errors
// retain their cause for diagnostics and provide a safe public message.
func (c *Collection) Execute(ctx context.Context, req repoinput.Request) (any, error) {
	result, err := c.ExecuteScoped(ctx, req, MutationScope{})
	return result.Data, err
}

// ExecuteScoped executes the operation and reports mutation metadata separately from its projection.
func (c *Collection) ExecuteScoped(ctx context.Context, req repoinput.Request, scope MutationScope) (Result, error) {
	write := req.Action == repoinput.CreateOne || req.Action == repoinput.UpdateOne || req.Action == repoinput.DeleteOne
	tx, err := c.db.BeginTx(ctx, txOptions(c.dialect, write))
	if err != nil {
		return Result{}, c.storageError(err)
	}
	defer tx.Rollback()
	result, err := c.ExecuteTx(ctx, tx, req, scope)
	if err != nil {
		return Result{}, err
	}
	if err := tx.Commit(); err != nil {
		return Result{}, c.storageError(err)
	}
	return result, nil
}

// ExecuteTx reuses a transaction opened on the Collection's database.
// The caller commits only if the operation and any associated receipt succeed.
func (c *Collection) ExecuteTx(ctx context.Context, tx *sql.Tx, req repoinput.Request, scope MutationScope) (Result, error) {
	write := req.Action == repoinput.CreateOne || req.Action == repoinput.UpdateOne || req.Action == repoinput.DeleteOne
	if write && c.ReadOnly {
		return Result{}, c.problem("READ_ONLY_COLLECTION", "Collection is read-only.")
	}
	runner := execution{ctx: ctx, tx: tx, scope: scope, dialect: c.dialect}
	data, err := runner.execute(c, req)
	if err != nil {
		return Result{}, c.storageError(err)
	}
	runner.result.Data = data
	return runner.result, nil
}

func (c *Collection) storageError(err error) error {
	if _, ok := err.(*repoinput.RepositoryError); ok {
		return err
	}
	return &repoinput.RepositoryError{Code: "DATABASE_ERROR", Message: "Collection operation failed.", Collection: c.Name, Cause: err}
}

type execution struct {
	ctx     context.Context
	tx      *sql.Tx
	scope   MutationScope
	result  Result
	dialect sqlsyntax.Dialect
	compiler
}

func (e *execution) queryRow(query clause) *sql.Row {
	text, args := e.dialect.Compile(query)
	return e.tx.QueryRowContext(e.ctx, text, args...)
}

func (e *execution) exec(query clause) (sql.Result, error) {
	text, args := e.dialect.Compile(query)
	return e.tx.ExecContext(e.ctx, text, args...)
}

func (e *execution) exists(from, where clause) (bool, error) {
	inner := join("", raw("SELECT 1 FROM "), from, raw(" WHERE "), where)
	q := join("", raw("SELECT CASE WHEN EXISTS "), wrap(inner), raw(" THEN 1 ELSE 0 END"))
	if e.dialect == sqlsyntax.Oracle {
		q = join("", q, raw(" FROM dual"))
	}
	var present int
	err := e.queryRow(q).Scan(&present)
	return present != 0, err
}

func (e *execution) execute(c *Collection, req repoinput.Request) (any, error) {
	s := e.source(c)
	where, err := e.filter(s, req.Filter)
	if err != nil {
		return nil, err
	}
	selection := asObject(req.Select["root"])
	switch req.Action {
	case repoinput.FindMany, repoinput.FindOne:
		if req.Action == repoinput.FindOne {
			req.Limit = new(int64(1))
		}
		rows, err := e.selectRows(s, s.from(), where, selection, req)
		if err != nil {
			return nil, err
		}
		if req.Action == repoinput.FindOne {
			if len(rows) == 0 {
				return nil, nil
			}
			return rows[0], nil
		}
		return rows, nil
	case repoinput.Exists:
		return e.exists(s.from(), where)
	case repoinput.Count:
		query := join("", raw("SELECT count(*) FROM "), s.from(), raw(" WHERE "), where)
		var count int64
		err := e.queryRow(query).Scan(&count)
		return count, err
	case repoinput.Aggregate, repoinput.GroupBy:
		return e.aggregateRows(s, where, req)
	case repoinput.CreateOne, repoinput.UpdateOne, repoinput.DeleteOne:
		return e.mutate(s, where, selection, req)
	default:
		return nil, c.invalid()
	}
}

func (e *execution) readRows(query clause, fields []Field) ([]object, error) {
	result := make([]object, 0)
	err := e.scanRows(query, fields, func(record object) error {
		result = append(result, record)
		return nil
	})
	return result, err
}

func (e *execution) scanRows(query clause, fields []Field, visit func(object) error) error {
	values := make([]any, len(fields))
	pointers := make([]any, len(fields))
	for i := range values {
		pointers[i] = &values[i]
	}
	text, args := e.dialect.Compile(query)
	return each(e.ctx, e.tx, text, args, func(rows *sql.Rows) error {
		if err := rows.Scan(pointers...); err != nil {
			return err
		}
		record := make(object, len(fields))
		for i, f := range fields {
			value, err := decodeValue(f, values[i])
			if err != nil {
				return err
			}
			record[f.Name] = value
		}
		return visit(record)
	})
}

func decodeValue(f Field, value any) (any, error) {
	if value == nil {
		return nil, nil
	}
	switch f.Type {
	case "json":
		var result any
		var bytes []byte
		switch v := value.(type) {
		case string:
			bytes = []byte(v)
		case []byte:
			bytes = v
		default:
			return v, nil
		}
		if err := json.Unmarshal(bytes, &result); err != nil {
			return nil, err
		}
		return result, nil
	case "boolean":
		switch n := value.(type) {
		case int64:
			return n != 0, nil
		case uint64:
			return n != 0, nil
		case []byte:
			if len(n) == 1 && n[0] <= 1 {
				return n[0] != 0, nil
			}
			return strconv.ParseBool(string(n))
		case string:
			return strconv.ParseBool(n)
		}
	case "integer", "increments":
		switch n := value.(type) {
		case string:
			return strconv.ParseInt(n, 10, 64)
		case []byte:
			return strconv.ParseInt(string(n), 10, 64)
		}
	case "bigInt", "decimal":
		switch n := value.(type) {
		case int64:
			return strconv.FormatInt(n, 10), nil
		case uint64:
			return strconv.FormatUint(n, 10), nil
		case float64:
			return strconv.FormatFloat(n, 'f', -1, 64), nil
		case []byte:
			return string(n), nil
		}
	case "float", "double":
		switch n := value.(type) {
		case string:
			return strconv.ParseFloat(n, 64)
		case []byte:
			return strconv.ParseFloat(string(n), 64)
		}
	case "uuid":
		if bytes, ok := value.([]byte); ok && strings.EqualFold(f.DeclaredType, "uniqueidentifier") {
			var uuid mssql.UniqueIdentifier
			if err := uuid.Scan(bytes); err != nil {
				return nil, err
			}
			return strings.ToLower(uuid.String()), nil
		}
	case "date", "datetime", "datetimeTz", "time":
		if date, ok := value.(time.Time); ok {
			switch f.Type {
			case "date":
				return date.Format(time.DateOnly), nil
			case "time":
				return date.Format("15:04:05.000"), nil
			case "datetime":
				return date.Format("2006-01-02T15:04:05.000"), nil
			case "datetimeTz":
				return date.UTC().Format("2006-01-02T15:04:05.000Z"), nil
			}
		}
	}
	if bytes, ok := value.([]byte); ok && f.Type != "blob" {
		return string(bytes), nil
	}
	return value, nil
}

func (c *Collection) encodeValue(f Field, value any) (any, error) {
	if c.dialect == sqlsyntax.MySQL && f.Type == "datetimeTz" {
		if text, ok := value.(string); ok {
			return strings.Replace(strings.TrimSuffix(text, "Z"), "T", " ", 1), nil
		}
	}
	if c.dialect == sqlsyntax.Oracle {
		if text, ok := value.(string); ok {
			switch f.Type {
			case "date":
				return time.Parse(time.DateOnly, text)
			case "datetime":
				date, err := time.Parse("2006-01-02T15:04:05.000", text)
				return goora.TimeStamp(date), err
			case "datetimeTz":
				date, err := time.Parse(time.RFC3339Nano, text)
				return goora.TimeStampTZ(date), err
			}
		}
	}
	if f.Type == "boolean" {
		if v, ok := value.(bool); ok {
			return c.boolean(f, v), nil
		}
	}
	if f.Type == "json" && value != nil {
		data, err := json.Marshal(value)
		return string(data), err
	}
	if f.Type == "blob" {
		if s, ok := value.(string); ok {
			return []byte(s), nil
		}
	}
	if f.exactAggregate && value != nil {
		return fmt.Sprint(value), nil
	}
	if n, ok := value.(json.Number); ok {
		if i, err := n.Int64(); err == nil {
			return i, nil
		}
		if f.Type == "bigInt" || f.Type == "decimal" {
			return n.String(), nil
		}
		return n.Float64()
	}
	return value, nil
}

func planProjection(s source, selection object) ([]Field, []clause, error) {
	wanted, explicit := selection["fields"]
	visible := map[string]bool{}
	if explicit {
		for _, raw := range asList(wanted) {
			name := asString(raw)
			if _, ok := s.collection.Fields[name]; !ok {
				return nil, nil, s.collection.invalid()
			}
			visible[name] = true
		}
	}
	for _, raw := range asList(selection["includes"]) {
		r, ok := s.collection.Relations[asString(asObject(raw)["relation"])]
		if !ok {
			return nil, nil, s.collection.invalid()
		}
		key := r.SourceKey
		if r.Type == "belongsTo" {
			key = r.ForeignKey
		}
		visible[key] = true
	}
	var fields []Field
	var columns []clause
	for _, name := range orderedFields(s.collection) {
		if !explicit || visible[name] {
			fields = append(fields, s.collection.Fields[name])
			columns = append(columns, s.col(name))
		}
	}
	if len(fields) == 0 {
		fields = []Field{{Name: ""}}
		columns = []clause{raw("1")}
	}
	return fields, columns, nil
}

func orderedFields(c *Collection) []string {
	names := make([]string, 0, len(c.Fields))
	for name := range c.Fields {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func (e *execution) selectionQuery(s source, from, where clause, selection object, req repoinput.Request) (clause, []Field, error) {
	fields, columns, err := planProjection(s, selection)
	if err != nil {
		return clause{}, nil, err
	}
	terms, err := e.sort(s, req.Sort)
	if err != nil {
		return clause{}, nil, err
	}
	backwards := req.Direction == "backward"
	if len(req.Distinct) > 0 {
		var parts []clause
		for _, name := range req.Distinct {
			col, err := s.scalar(name)
			if err != nil {
				return clause{}, nil, err
			}
			parts = append(parts, col)
		}
		innerCols := make([]clause, 0, len(fields)+len(terms)+1)
		used := make(map[string]bool, len(fields)+len(terms))
		for i, field := range fields {
			if field.Column != "" {
				innerCols = append(innerCols, columns[i])
				used[strings.ToLower(field.Column)] = true
			}
		}
		for _, term := range terms {
			field, ok := s.collection.Fields[term.field]
			if !ok {
				return clause{}, nil, s.collection.invalid()
			}
			key := strings.ToLower(field.Column)
			if !used[key] {
				innerCols = append(innerCols, s.col(term.field))
				used[key] = true
			}
		}
		rank := "_nocobase_rank"
		for used[rank] {
			rank += "_"
		}
		rankColumn := s.collection.column(rank)
		ranking := join("", raw("row_number() OVER (PARTITION BY "), join(",", parts...), order(e.dialect, terms, false), raw(") AS "), rankColumn)
		inner := join("", raw("SELECT "), join(",", append(innerCols, ranking)...), raw(" FROM "), from, raw(" WHERE "), where)
		from = s.as(wrap(inner))
		where = join("", raw(s.alias+"."), rankColumn, raw("=1"))
	}
	if req.Cursor != nil {
		comparison, err := cursorPredicate(s.collection, terms, req.Cursor, backwards)
		if err != nil {
			return clause{}, nil, err
		}
		where = join(" AND ", where, comparison)
	}
	ordering := order(e.dialect, terms, backwards)
	if e.dialect == sqlsyntax.SQLServer && req.Offset != nil && ordering.Empty() {
		ordering = raw(" ORDER BY (SELECT NULL)")
	}
	page, err := e.dialect.Pagination(req.Limit, req.Offset, !ordering.Empty())
	if err != nil {
		return clause{}, nil, err
	}
	query := join("", raw("SELECT "), page.Prefix, join(",", columns...), raw(" FROM "), from, raw(" WHERE "), where, ordering, page.Suffix)
	return query, fields, nil
}

func (e *execution) selectRows(s source, from, where clause, selection object, req repoinput.Request) ([]object, error) {
	query, fields, err := e.selectionQuery(s, from, where, selection, req)
	if err != nil {
		return nil, err
	}
	rows, err := e.readRows(query, fields)
	if err != nil {
		return nil, err
	}
	if req.Direction == "backward" {
		slices.Reverse(rows)
	}
	for _, row := range rows {
		if err := e.project(s.collection, row, selection); err != nil {
			return nil, err
		}
	}
	return rows, nil
}

func aggregateProjection(s source, ast object) ([]Field, []clause, error) {
	var fields []Field
	var projections []clause
	for _, rawItem := range asList(ast["items"]) {
		item := asObject(rawItem)
		op, name := asString(item["kind"]), asString(item["field"])
		expr, err := aggregateExpression(s, op, name)
		if err != nil {
			return nil, nil, err
		}
		field := aggregateField(s.collection.Fields[name], op, asString(item["alias"]))
		fields = append(fields, field)
		projections = append(projections, expr)
	}
	return fields, projections, nil
}

func aggregateField(source Field, op, name string) Field {
	kind := source.Type
	switch op {
	case "count":
		kind = "integer"
	case "sum", "avg":
		if kind != "float" && kind != "double" {
			kind = "decimal"
		}
	}
	return Field{Name: name, Type: kind, exactAggregate: kind == "decimal" && (op == "sum" || op == "avg")}
}

func (e *execution) aggregateRows(s source, where clause, req repoinput.Request) (any, error) {
	fields, expressions, err := aggregateProjection(s, req.Aggregate)
	if err != nil {
		return nil, err
	}
	if len(expressions) == 0 {
		return nil, s.collection.invalid()
	}
	from := s.from()
	tail := clause{}
	if req.Action == repoinput.GroupBy {
		groupCols := make([]clause, 0, len(req.By))
		groupValues := make([]clause, 0, len(req.By)+len(expressions))
		groupFields := make([]Field, 0, len(req.By))
		for _, name := range req.By {
			col, err := s.scalar(name)
			if err != nil {
				return nil, err
			}
			field := s.collection.Fields[name]
			value := col
			if e.dialect == sqlsyntax.Oracle && field.Type == "enum" {
				col = call("utl_raw.cast_to_raw", col)
				value = call("utl_raw.cast_to_varchar2", col)
			}
			groupCols = append(groupCols, col)
			groupValues = append(groupValues, value)
			groupFields = append(groupFields, field)
		}
		if len(groupCols) == 0 {
			return nil, s.collection.invalid()
		}
		fields = append(groupFields, fields...)
		expressions = append(groupValues, expressions...)
		group := &Collection{Name: s.collection.Name, Fields: make(map[string]Field, len(fields)), dialect: e.dialect}
		for i, field := range fields {
			if _, exists := group.Fields[field.Name]; exists {
				return nil, s.collection.invalid()
			}
			field.Column = fmt.Sprintf("v%d", i)
			group.Fields[field.Name] = field
			expressions[i] = join(" AS ", expressions[i], group.column(field.Column))
		}
		inner := join("", raw("SELECT "), join(",", expressions...), raw(" FROM "), from, raw(" WHERE "), where, raw(" GROUP BY "), join(",", groupCols...))
		sorted := e.source(group)
		from = sorted.as(wrap(inner))
		where, err = e.filter(sorted, req.Having)
		if err != nil {
			return nil, err
		}
		terms, err := e.sort(sorted, req.Sort)
		if err != nil {
			return nil, err
		}
		tail = order(e.dialect, terms, false)
		expressions = []clause{raw("*")}
	}
	query := join("", raw("SELECT "), join(",", expressions...), raw(" FROM "), from, raw(" WHERE "), where, tail)
	rows, err := e.readRows(query, fields)
	if err != nil {
		return nil, err
	}
	if req.Action == repoinput.Aggregate {
		return rows[0], nil
	}
	return rows, nil
}
