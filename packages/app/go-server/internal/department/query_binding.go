package department

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"nocobase.local/server/internal/migration"
)

type directoryQuery struct {
	Operation string                       `json:"operation"`
	Table     string                       `json:"table"`
	All       bool                         `json:"all"`
	Columns   []directorySelection         `json:"columns"`
	Joins     []directoryJoin              `json:"joins"`
	Where     []directoryPredicate         `json:"where"`
	Group     string                       `json:"group"`
	Distinct  bool                         `json:"distinct"`
	Order     []directoryOrder             `json:"order"`
	Limit     *int64                       `json:"limit"`
	Offset    *int64                       `json:"offset"`
	Rows      []map[string]json.RawMessage `json:"rows"`
}

type directorySelection struct {
	Column   string `json:"column"`
	Count    bool   `json:"count"`
	Distinct bool   `json:"distinct"`
	Alias    string `json:"alias"`
}

type directoryJoin struct {
	Kind  string `json:"kind"`
	Table string `json:"table"`
	Left  string `json:"left"`
	Right string `json:"right"`
}

type directoryOrder struct {
	Column    string `json:"column"`
	Direction string `json:"direction"`
}

type directoryPredicate struct {
	Column   string               `json:"column"`
	Operator string               `json:"operator"`
	Value    json.RawMessage      `json:"value"`
	Ref      string               `json:"ref"`
	Or       []directoryPredicate `json:"or"`
	Exists   *directoryQuery      `json:"exists"`
}

type queryTable struct {
	physical string
	columns  []string
	insert   []string
	update   []string
}

var directoryTables = map[string]queryTable{
	"departments": {
		physical: "departments",
		columns:  strings.Fields("id name parentId sort deletedAt deletedById recordsDisposition recordsTransferredToId createdAt updatedAt"),
		insert:   strings.Fields("id name parentId sort deletedAt recordsDisposition recordsTransferredToId createdAt updatedAt"),
		update:   strings.Fields("name parentId sort deletedAt deletedById recordsDisposition recordsTransferredToId updatedAt"),
	},
	"departmentAssignments": {
		physical: "department_assignments",
		columns:  strings.Fields("id userId departmentId jobTitleId isPrimary isLeader startedAt endedAt createdAt updatedAt"),
		insert:   strings.Fields("id userId departmentId jobTitleId isPrimary isLeader startedAt createdAt updatedAt"),
		update:   strings.Fields("departmentId jobTitleId isPrimary isLeader startedAt endedAt updatedAt"),
	},
	"departmentJobTitles": {
		physical: "department_job_titles",
		columns:  strings.Fields("id name enabled createdAt updatedAt"),
		insert:   strings.Fields("id name enabled createdAt updatedAt"),
		update:   strings.Fields("name enabled updatedAt"),
	},
	"departmentScopeEntries": {
		physical: "department_scope_entries",
		columns:  strings.Fields("id ancestorId departmentId mode"),
		insert:   strings.Fields("id ancestorId departmentId mode"),
	},
	"user": {
		physical: "user",
		columns:  strings.Fields("id name username disabledAt departmentId"),
	},
}

var directoryPhysicalColumns = map[string]string{
	"parentId": "parent_id", "deletedAt": "deleted_at", "deletedById": "deleted_by_id",
	"recordsDisposition": "records_disposition", "recordsTransferredToId": "records_transferred_to_id",
	"createdAt": "created_at", "updatedAt": "updated_at", "userId": "user_id", "departmentId": "department_id",
	"jobTitleId": "job_title_id", "isPrimary": "is_primary", "isLeader": "is_leader", "startedAt": "started_at",
	"endedAt": "ended_at", "ancestorId": "ancestor_id", "disabledAt": "disabled_at",
}

var memberJoins = []directoryJoin{
	{Kind: "inner", Table: "user as u", Left: "u.id", Right: "a.userId"},
	{Kind: "inner", Table: "departments as d", Left: "d.id", Right: "a.departmentId"},
}
var assignmentJobJoin = directoryJoin{Kind: "left", Table: "departmentJobTitles as p", Left: "p.id", Right: "a.jobTitleId"}
var scopeMemberJoin = directoryJoin{Kind: "inner", Table: "departmentAssignments as a", Left: "a.departmentId", Right: "e.ancestorId"}

var errDirectoryQuery = errors.New("unsupported department query")

type querySource struct {
	table string
	alias string
}

func directorySource(source string) (querySource, error) {
	table, alias, aliased := strings.Cut(source, " as ")
	if _, ok := directoryTables[table]; !ok {
		return querySource{}, errDirectoryQuery
	}
	if !aliased {
		return querySource{table: table, alias: table}, nil
	}
	switch source {
	case "departmentAssignments as a", "user as u", "departments as d", "departmentJobTitles as p", "departmentScopeEntries as e":
		return querySource{table: table, alias: alias}, nil
	default:
		return querySource{}, errDirectoryQuery
	}
}

func (source querySource) sql() string {
	return quotedDirectoryName(directoryTables[source.table].physical) + " AS " + quotedDirectoryName(source.alias)
}

func quotedDirectoryName(name string) string { return `"` + name + `"` }

func directoryColumn(column string) string {
	if physical, ok := directoryPhysicalColumns[column]; ok {
		return quotedDirectoryName(physical)
	}
	return quotedDirectoryName(column)
}

func directoryRef(sources []querySource, ref string, predicate bool) (querySource, string, error) {
	alias, column, qualified := strings.Cut(ref, ".")
	if !qualified {
		column = alias
	}
	var match querySource
	for _, source := range sources {
		if qualified && source.alias != alias {
			continue
		}
		if slices.Contains(directoryTables[source.table].columns, column) ||
			(predicate && source.table == "user" && (column == "kind" || column == "deletedAt")) {
			if match.alias != "" {
				return querySource{}, "", errDirectoryQuery
			}
			match = source
		}
	}
	if match.alias == "" {
		return querySource{}, "", errDirectoryQuery
	}
	return match, column, nil
}

func qualifiedDirectoryColumn(source querySource, column string) string {
	return quotedDirectoryName(source.alias) + "." + directoryColumn(column)
}

type directorySQL struct{ args []any }

func (b *directorySQL) bind(value any) string {
	b.args = append(b.args, value)
	return "$" + strconv.Itoa(len(b.args))
}

// Query runs the department plugin's structured PostgreSQL operations on the supplied connection.
// The caller owns the connection, transaction, and write lock.
func Query(ctx context.Context, conn migration.Conn, write bool, raw json.RawMessage) (any, error) {
	var req directoryQuery
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		return nil, fmt.Errorf("invalid department query: %w", err)
	}
	if decoder.Decode(new(json.RawMessage)) != io.EOF {
		return nil, errDirectoryQuery
	}

	var b directorySQL
	if req.Operation == "select" {
		text, err := b.selectSQL(req, "")
		if err != nil {
			return nil, err
		}
		return directoryQueryRows(ctx, conn, text, b.args)
	}
	if !write {
		return nil, errors.New("department mutations require a write connection")
	}
	text, err := b.mutationSQL(req)
	if err != nil {
		return nil, err
	}
	result, err := conn.ExecContext(ctx, text, b.args...)
	if err != nil {
		return nil, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return nil, err
	}
	switch req.Operation {
	case "insert":
		return map[string]any{"insertedCount": affected, "rows": []any{}}, nil
	case "update":
		return map[string]any{"updatedCount": affected}, nil
	default:
		return map[string]any{"deletedCount": affected}, nil
	}
}

func (b *directorySQL) selectSQL(req directoryQuery, parent string) (string, error) {
	if req.Operation != "select" || len(req.Rows) != 0 {
		return "", errDirectoryQuery
	}
	base, err := directorySource(req.Table)
	if err != nil {
		return "", err
	}
	switch req.Table {
	case "departmentAssignments as a":
		if len(req.Joins) < 2 || !slices.Equal(req.Joins[:2], memberJoins) ||
			(len(req.Joins) != 2 && (len(req.Joins) != 3 || req.Joins[2] != assignmentJobJoin)) {
			return "", errDirectoryQuery
		}
	case "departmentScopeEntries as e":
		if len(req.Joins) != 1 || req.Joins[0] != scopeMemberJoin {
			return "", errDirectoryQuery
		}
	default:
		if len(req.Joins) != 0 || base.alias != base.table {
			return "", errDirectoryQuery
		}
	}
	if parent != "" && (req.All || req.Distinct || req.Group != "" || len(req.Order) != 0 || req.Limit != nil || req.Offset != nil ||
		len(req.Columns) != 1 || req.Columns[0] != (directorySelection{Column: "id"})) {
		return "", errDirectoryQuery
	}

	var from strings.Builder
	from.WriteString(base.sql())
	sources := []querySource{base}
	for _, join := range req.Joins {
		// The join tuple was matched above, including both references and the join kind.
		source, _ := directorySource(join.Table)
		sources = append(sources, source)
		left, lhs, _ := directoryRef(sources, join.Left, false)
		right, rhs, _ := directoryRef(sources, join.Right, false)
		from.WriteString(" " + join.Kind + " JOIN " + source.sql() + " ON " +
			qualifiedDirectoryColumn(left, lhs) + " = " + qualifiedDirectoryColumn(right, rhs))
	}
	columns, err := directorySelectColumns(req, sources)
	if err != nil {
		return "", err
	}
	var text strings.Builder
	text.WriteString("SELECT ")
	if req.Distinct {
		affectedUsers := req.Table == "departmentAssignments" && len(req.Columns) == 1 && req.Columns[0] == (directorySelection{Column: "userId"})
		if base.table != "departmentScopeEntries" && !affectedUsers {
			return "", errDirectoryQuery
		}
		text.WriteString("DISTINCT ")
	}
	text.WriteString(strings.Join(columns, ", "))
	text.WriteString(" FROM ")
	text.WriteString(from.String())

	filters := make([]string, 0, len(req.Where)+2)
	for _, filter := range req.Where {
		clause, err := b.predicate(filter, sources, parent)
		if err != nil {
			return "", err
		}
		filters = append(filters, clause)
	}
	for _, source := range sources {
		if source.table == "user" {
			filters = append(filters, qualifiedDirectoryColumn(source, "kind")+" = 'person'", qualifiedDirectoryColumn(source, "deletedAt")+" IS NULL")
		}
	}
	if len(filters) != 0 {
		text.WriteString(" WHERE " + strings.Join(filters, " AND "))
	}
	if req.Group != "" {
		if !(req.Table == "user" && req.Group == "departmentId" || req.Table == "departmentAssignments" && req.Group == "jobTitleId") {
			return "", errDirectoryQuery
		}
		text.WriteString(" GROUP BY " + qualifiedDirectoryColumn(base, req.Group))
	}
	for i, order := range req.Order {
		switch req.Table + ":" + order.Column + ":" + order.Direction {
		case "user:name:asc", "user:id:asc", "departments:sort:asc", "departments:id:asc", "departmentJobTitles:id:asc",
			"departmentAssignments as a:a.id:asc", "departmentAssignments as a:a.isPrimary:desc":
		default:
			return "", errDirectoryQuery
		}
		source, column, err := directoryRef(sources, order.Column, false)
		if err != nil {
			return "", err
		}
		if i == 0 {
			text.WriteString(" ORDER BY ")
		} else {
			text.WriteString(", ")
		}
		text.WriteString(qualifiedDirectoryColumn(source, column) + " " + order.Direction)
	}
	if req.Limit != nil {
		if *req.Limit < 0 {
			return "", errDirectoryQuery
		}
		text.WriteString(" LIMIT " + b.bind(*req.Limit))
	}
	if req.Offset != nil {
		if *req.Offset < 0 {
			return "", errDirectoryQuery
		}
		text.WriteString(" OFFSET " + b.bind(*req.Offset))
	}
	return text.String(), nil
}

func directorySelectColumns(req directoryQuery, sources []querySource) ([]string, error) {
	items := req.Columns
	if req.All {
		if len(items) != 0 || len(sources) != 1 || req.Table == "user" {
			return nil, errDirectoryQuery
		}
		for _, column := range directoryTables[req.Table].columns {
			items = append(items, directorySelection{Column: column})
		}
	}
	if len(items) == 0 {
		return nil, errDirectoryQuery
	}
	columns := make([]string, 0, len(items))
	for _, item := range items {
		alias := item.Alias
		var text string
		if item.Count {
			switch {
			case req.Table == "user" && item.Column == "*" && !item.Distinct &&
				(req.Group == "" && alias == "total" || req.Group == "departmentId" && alias == "n"):
				text = "COUNT(*)"
			case req.Table == "departmentAssignments" && req.Group == "jobTitleId" && item.Distinct &&
				(item.Column == "userId" && alias == "people" || item.Column == "departmentId" && alias == "departments"):
				text = "COUNT(DISTINCT " + qualifiedDirectoryColumn(sources[0], item.Column) + ")"
			default:
				return nil, errDirectoryQuery
			}
		} else {
			source, column, err := directoryRef(sources, item.Column, false)
			if err != nil || item.Distinct {
				return nil, errDirectoryQuery
			}
			switch {
			case alias == "":
				alias = column
			case item.Column == "a.id" && alias == "assignmentId":
			case item.Column == "p.name" && alias == "jobTitleName":
			default:
				return nil, errDirectoryQuery
			}
			text = qualifiedDirectoryColumn(source, column)
		}
		columns = append(columns, text+" AS "+quotedDirectoryName(alias))
	}
	return columns, nil
}

func (b *directorySQL) predicate(p directoryPredicate, sources []querySource, parent string) (string, error) {
	if p.Exists != nil {
		base := sources[0].alias
		if !(base == "user" && parent == "" && p.Exists.Table == "departmentAssignments" ||
			base == "departmentAssignments" && parent == "user" && p.Exists.Table == "departmentScopeEntries") {
			return "", errDirectoryQuery
		}
		text, err := b.selectSQL(*p.Exists, base)
		return "EXISTS (" + text + ")", err
	}
	if p.Or != nil {
		if sources[0].alias != "user" || len(p.Or) != 2 ||
			p.Or[0].Column != "name" || p.Or[1].Column != "username" {
			return "", errDirectoryQuery
		}
		parts := make([]string, 0, 2)
		for _, term := range p.Or {
			if term.Or != nil || term.Exists != nil || term.Operator != "like" || term.Ref != "" {
				return "", errDirectoryQuery
			}
			part, err := b.predicate(term, sources, parent)
			if err != nil {
				return "", err
			}
			parts = append(parts, part)
		}
		return "(" + strings.Join(parts, " OR ") + ")", nil
	}
	source, column, err := directoryRef(sources, p.Column, true)
	if err != nil {
		return "", err
	}
	left := qualifiedDirectoryColumn(source, column)
	if p.Ref != "" {
		if p.Operator != "=" || len(p.Value) != 0 {
			return "", errDirectoryQuery
		}
		switch {
		case parent == "user" && p.Column == "departmentAssignments.userId" && p.Ref == "user.id":
			return left + ` = "user"."id"`, nil
		case parent == "departmentAssignments" && p.Column == "departmentScopeEntries.departmentId" && p.Ref == "departmentAssignments.departmentId":
			return left + ` = "departmentAssignments"."department_id"`, nil
		default:
			return "", errDirectoryQuery
		}
	}
	switch source.table + ":" + column + ":" + p.Operator {
	case "user:deletedAt:is", "user:departmentId:is", "user:departmentId:is not", "departments:deletedAt:is",
		"departmentAssignments:endedAt:is", "departmentAssignments:jobTitleId:is not":
		if string(p.Value) != "null" {
			return "", errDirectoryQuery
		}
		return left + " " + p.Operator + " NULL", nil
	case "user:id:in", "departments:id:in", "departmentAssignments:id:in", "departmentAssignments:userId:in",
		"departmentAssignments:departmentId:in", "departmentScopeEntries:id:in", "departmentScopeEntries:departmentId:in",
		"departmentScopeEntries:ancestorId:in":
		var ids []string
		if len(p.Value) == 0 || p.Value[0] != '[' || json.Unmarshal(p.Value, &ids) != nil || len(ids) > 900 {
			return "", errDirectoryQuery
		}
		return left + " IN (SELECT value FROM jsonb_array_elements_text(CAST(" + b.bind(encodeIDs(ids)) + " AS jsonb)))", nil
	case "user:kind:=", "user:id:=", "user:departmentId:=", "user:name:like", "user:username:like",
		"departments:id:=", "departmentAssignments:departmentId:=", "departmentAssignments:userId:=",
		"departmentAssignments:jobTitleId:=", "departmentAssignments:isLeader:=", "departmentJobTitles:id:=",
		"departmentScopeEntries:ancestorId:=", "departmentScopeEntries:mode:=":
		value, err := directoryValue(column, p.Value, false)
		if err != nil || column == "kind" && value != "person" {
			return "", errDirectoryQuery
		}
		return left + " " + p.Operator + " " + b.bind(value), nil
	default:
		return "", errDirectoryQuery
	}
}

func directoryValue(column string, raw json.RawMessage, nullable bool) (any, error) {
	if string(raw) == "null" {
		if nullable {
			return nil, nil
		}
		return nil, errDirectoryQuery
	}
	switch column {
	case "isPrimary", "isLeader", "enabled":
		var v bool
		err := json.Unmarshal(raw, &v)
		return v, err
	case "sort":
		var v int32
		err := json.Unmarshal(raw, &v)
		return v, err
	case "createdAt", "updatedAt", "deletedAt", "startedAt", "endedAt":
		var v time.Time
		err := json.Unmarshal(raw, &v)
		return v, err
	default:
		var v string
		err := json.Unmarshal(raw, &v)
		return v, err
	}
}

func (b *directorySQL) mutationSQL(req directoryQuery) (string, error) {
	table, ok := directoryTables[req.Table]
	if !ok || req.All || req.Distinct || req.Group != "" || req.Limit != nil || req.Offset != nil ||
		len(req.Columns) != 0 || len(req.Joins) != 0 || len(req.Order) != 0 {
		return "", errDirectoryQuery
	}
	if req.Table == "user" {
		return b.updateUserProjection(req)
	}
	physical := quotedDirectoryName(table.physical)
	if req.Operation == "insert" {
		if len(req.Where) != 0 || len(req.Rows) == 0 || len(req.Rows) > 200 {
			return "", errDirectoryQuery
		}
		keys := slices.Sorted(maps.Keys(req.Rows[0]))
		columns, err := mutationColumns(keys, table.insert)
		if err != nil {
			return "", err
		}
		groups := make([]string, 0, len(req.Rows))
		for _, row := range req.Rows {
			if len(row) != len(keys) {
				return "", errDirectoryQuery
			}
			params, err := b.mutationValues(keys, row)
			if err != nil {
				return "", err
			}
			groups = append(groups, "("+strings.Join(params, ", ")+")")
		}
		return "INSERT INTO " + physical + " (" + strings.Join(columns, ", ") + ") VALUES " + strings.Join(groups, ", "), nil
	}

	var operator string
	switch req.Operation + ":" + req.Table {
	case "update:departments", "update:departmentJobTitles", "delete:departmentJobTitles":
		operator = "="
	case "update:departmentAssignments", "delete:departmentScopeEntries":
		operator = "in"
	default:
		return "", errDirectoryQuery
	}
	if len(req.Where) != 1 {
		return "", errDirectoryQuery
	}
	p := req.Where[0]
	if p.Column != "id" || p.Operator != operator || p.Ref != "" || p.Or != nil || p.Exists != nil {
		return "", errDirectoryQuery
	}
	// Use the physical table as the qualifier in mutations, which do not declare aliases.
	where, err := b.predicate(p, []querySource{{table: req.Table, alias: table.physical}}, "")
	if err != nil {
		return "", err
	}
	if req.Operation == "delete" {
		if len(req.Rows) != 0 {
			return "", errDirectoryQuery
		}
		return "DELETE FROM " + physical + " WHERE " + where, nil
	}
	if len(req.Rows) != 1 {
		return "", errDirectoryQuery
	}
	keys := slices.Sorted(maps.Keys(req.Rows[0]))
	columns, err := mutationColumns(keys, table.update)
	if err != nil {
		return "", err
	}
	params, err := b.mutationValues(keys, req.Rows[0])
	if err != nil {
		return "", err
	}
	for i := range columns {
		columns[i] += " = " + params[i]
	}
	return "UPDATE " + physical + " SET " + strings.Join(columns, ", ") + " WHERE " + where, nil
}

func (b *directorySQL) updateUserProjection(req directoryQuery) (string, error) {
	if req.Operation != "update" || len(req.Rows) != 1 || len(req.Rows[0]) != 1 || len(req.Where) != 3 {
		return "", errDirectoryQuery
	}
	department, err := directoryValue("departmentId", req.Rows[0]["departmentId"], true)
	if err != nil {
		return "", err
	}
	set := b.bind(department)
	sources := []querySource{{table: "user", alias: "user"}}
	fields := [...]string{"kind", "deletedAt", "id"}
	operators := [...]string{"=", "is", "in"}
	clauses := make([]string, 0, len(fields))
	for i, p := range req.Where {
		if p.Column != fields[i] || p.Operator != operators[i] || p.Ref != "" || p.Or != nil || p.Exists != nil {
			return "", errDirectoryQuery
		}
		clause, err := b.predicate(p, sources, "")
		if err != nil {
			return "", err
		}
		clauses = append(clauses, clause)
	}
	return `UPDATE "user" SET "department_id" = ` + set + " WHERE " + strings.Join(clauses, " AND "), nil
}

func mutationColumns(keys, allowed []string) ([]string, error) {
	if len(keys) == 0 {
		return nil, errDirectoryQuery
	}
	columns := make([]string, 0, len(keys))
	for _, key := range keys {
		if !slices.Contains(allowed, key) {
			return nil, errDirectoryQuery
		}
		columns = append(columns, directoryColumn(key))
	}
	return columns, nil
}

func (b *directorySQL) mutationValues(keys []string, row map[string]json.RawMessage) ([]string, error) {
	params := make([]string, 0, len(keys))
	for _, key := range keys {
		nullable := false
		switch key {
		case "deletedAt", "deletedById", "parentId", "recordsDisposition", "recordsTransferredToId", "endedAt", "jobTitleId":
			nullable = true
		}
		v, err := directoryValue(key, row[key], nullable)
		if err != nil {
			return nil, err
		}
		params = append(params, b.bind(v))
	}
	return params, nil
}

func directoryQueryRows(ctx context.Context, conn migration.Conn, text string, args []any) ([]map[string]any, error) {
	result := make([]map[string]any, 0)
	var columns []string
	var values, dest []any
	err := selectRows(ctx, conn, text, args, func(rows *sql.Rows) error {
		if columns == nil {
			var err error
			columns, err = rows.Columns()
			if err != nil {
				return err
			}
			values, dest = make([]any, len(columns)), make([]any, len(columns))
			for i := range dest {
				dest[i] = &values[i]
			}
		}
		if err := rows.Scan(dest...); err != nil {
			return err
		}
		row := make(map[string]any, len(columns))
		for i, key := range columns {
			switch v := values[i].(type) {
			case time.Time:
				row[key] = timestamp(v)
			case []byte:
				row[key] = string(v)
			default:
				row[key] = v
			}
		}
		result = append(result, row)
		return nil
	})
	return result, err
}
