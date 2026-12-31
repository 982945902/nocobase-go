package tsquery

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"nocobase.local/server/internal/collection"
	"nocobase.local/server/internal/repoinput"
	"nocobase.local/server/internal/sqlsyntax"
)

var (
	raw  = sqlsyntax.Raw
	bind = sqlsyntax.Bind
	join = sqlsyntax.Join
	wrap = sqlsyntax.Wrap
)

type compiler struct {
	dialect   sqlsyntax.Dialect
	columns   []string
	fields    map[string]collection.Field
	workflow  bool
	scheduler bool
	scope     sqlsyntax.Fragment
}

func (a *Adapter) statement(req request) (sqlsyntax.Fragment, error) {
	if req.Join != nil || req.Having != nil || req.AllFrom != nil {
		return sqlsyntax.Fragment{}, errors.New("unsupported structured query options")
	}
	grant := a.grants[req.Table]
	var columns []string
	switch req.Operation {
	case "select":
		columns = grant.Select
	case "insert":
		columns = grant.Insert
	case "update":
		columns = grant.Update
	case "delete":
		columns = grant.Delete
	default:
		return sqlsyntax.Fragment{}, errors.New("unsupported structured query operation")
	}
	if len(columns) == 0 {
		return sqlsyntax.Fragment{}, fmt.Errorf("structured %s is not granted on table %q", req.Operation, req.Table)
	}
	managed, ok := a.catalog.Lookup(req.Table)
	if !ok || (managed.ReadOnly && req.Operation != "select") {
		return sqlsyntax.Fragment{}, fmt.Errorf("collection %q is unavailable for %s", req.Table, req.Operation)
	}
	table := managed.TableIdentifier()
	c := compiler{dialect: a.dialect, columns: columns, fields: managed.Fields}
	if req.Operation == "select" {
		return c.selectStatement(table, req)
	}
	if req.Columns != nil || req.All || req.Group != nil || req.Count != "" || req.Order != nil || req.Limit != nil || req.Offset != nil {
		return sqlsyntax.Fragment{}, errors.New("unsupported structured mutation options")
	}
	if req.Operation == "insert" {
		if req.Where != nil {
			return sqlsyntax.Fragment{}, errors.New("structured insert does not support predicates")
		}
		return c.writeStatement(table, req, sqlsyntax.Fragment{})
	}
	if req.AllowAllRows {
		return join("", raw("DELETE FROM "), table), nil
	}
	if len(req.Where) == 0 {
		return sqlsyntax.Fragment{}, errors.New("structured update and delete require a predicate")
	}
	where, err := c.where(req.Where, false)
	if err != nil {
		return sqlsyntax.Fragment{}, err
	}
	if req.Operation == "delete" {
		if req.Values != nil {
			return sqlsyntax.Fragment{}, errors.New("structured delete does not support values")
		}
		return join("", raw("DELETE FROM "), table, where), nil
	}
	return c.writeStatement(table, req, where)
}

func (c compiler) column(name string) (sqlsyntax.Fragment, error) {
	if !c.scheduler && !slices.Contains(c.columns, name) {
		return sqlsyntax.Fragment{}, fmt.Errorf("structured operation is not granted on column %q", name)
	}
	field, ok := c.fields[name]
	if !ok {
		return sqlsyntax.Fragment{}, fmt.Errorf("unknown structured field %q", name)
	}
	if c.scheduler {
		if qualifier, _, ok := strings.Cut(name, "."); ok {
			return c.dialect.Identifier(qualifier, field.Column)
		}
	}
	return c.dialect.Identifier(field.Column)
}

func (c compiler) project(name string) (sqlsyntax.Fragment, error) {
	output := name
	if c.scheduler {
		name, output = schedulerSelection(name)
	}
	column, err := c.column(name)
	if err != nil {
		return sqlsyntax.Fragment{}, err
	}
	alias, err := c.dialect.Identifier(output)
	if err != nil {
		return sqlsyntax.Fragment{}, err
	}
	if c.dialect == sqlsyntax.PostgreSQL {
		switch c.fields[name].Type {
		case "datetime":
			column = join("", raw("to_char("), column, raw(`, 'YYYY-MM-DD"T"HH24:MI:SS.MS')`))
		case "datetimeTz":
			column = join("", raw("to_char("), column, raw(` AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"')`))
		case "time":
			column = join("", raw("to_char("), column, raw(`, 'HH24:MI:SS.MS')`))
		case "date":
			column = join("", raw("to_char("), column, raw(`, 'YYYY-MM-DD')`))
		}
	}
	return join(" AS ", column, alias), nil
}

func (c compiler) fieldValue(name string, input json.RawMessage) (any, error) {
	if c.fields[name].Type == "json" && string(input) != "null" {
		if !json.Valid(input) {
			return nil, fmt.Errorf("invalid JSON value for field %q", name)
		}
		return string(input), nil
	}
	value, err := repositoryScalar(input)
	if err != nil || value == nil {
		return value, err
	}
	switch kind := c.fields[name].Type; kind {
	case "blob":
		text, ok := value.(string)
		if !ok {
			return nil, fmt.Errorf("invalid binary field %q", name)
		}
		return base64.StdEncoding.DecodeString(text)
	case "bigInt":
		if c.workflow {
			if text, ok := value.(string); ok {
				return strconv.ParseInt(text, 10, 64)
			}
		}
	case "date", "time", "datetime", "datetimeTz":
		text, _ := value.(string)
		normalized, ok := repoinput.NormalizeTemporal(kind, text)
		if !ok {
			return nil, fmt.Errorf("invalid %s for field %q", kind, name)
		}
		return normalized, nil
	}
	return value, nil
}

func (c compiler) selectStatement(table sqlsyntax.Fragment, req request) (sqlsyntax.Fragment, error) {
	if req.Group != nil && req.Count == "" || req.Values != nil || (req.All && req.Columns != nil) {
		return sqlsyntax.Fragment{}, errors.New("unsupported structured select options")
	}
	columns := req.Columns
	if req.All {
		// Expand selectAll to the grant, including when the table grows new columns.
		columns = c.columns
	}
	projection := make([]sqlsyntax.Fragment, 0, len(columns))
	var grouping sqlsyntax.Fragment
	if req.Count != "" {
		matchingGroup := slices.Equal(req.Group, columns)
		if c.scheduler {
			matchingGroup = slices.EqualFunc(req.Group, columns, func(group, selected string) bool {
				name, _ := schedulerSelection(selected)
				return group == name
			})
		}
		if req.All || req.Order != nil || !matchingGroup || slices.Contains(columns, req.Count) {
			return sqlsyntax.Fragment{}, errors.New("count requires matching grouped columns and a distinct alias")
		}
		if len(req.Group) > 0 {
			groups := make([]sqlsyntax.Fragment, len(req.Group))
			for i, name := range req.Group {
				column, err := c.column(name)
				if err != nil {
					return sqlsyntax.Fragment{}, err
				}
				groups[i] = column
			}
			grouping = join("", raw(" GROUP BY "), join(", ", groups...))
		}
		alias, err := c.dialect.Identifier(req.Count)
		if err != nil {
			return sqlsyntax.Fragment{}, err
		}
		projection = append(projection, join("", raw("COUNT(*) AS "), alias))
	} else if len(columns) == 0 {
		return sqlsyntax.Fragment{}, errors.New("structured select requires columns")
	}
	for _, name := range columns {
		column, err := c.project(name)
		if err != nil {
			return sqlsyntax.Fragment{}, err
		}
		projection = append(projection, column)
	}
	where, err := c.where(req.Where, true)
	if err != nil {
		return sqlsyntax.Fragment{}, err
	}
	var having sqlsyntax.Fragment
	if req.Having != nil {
		clause, err := c.schedulerHaving(req)
		if err != nil {
			return sqlsyntax.Fragment{}, err
		}
		having = join("", raw(" HAVING "), clause)
	}
	var ordering sqlsyntax.Fragment
	if len(req.Order) > 0 {
		parts := make([]sqlsyntax.Fragment, 0, len(req.Order))
		for _, item := range req.Order {
			column, err := c.column(item.Column)
			if err != nil {
				return sqlsyntax.Fragment{}, err
			}
			var direction string
			switch item.Direction {
			case "asc":
				direction = " ASC"
			case "desc":
				direction = " DESC"
			default:
				return sqlsyntax.Fragment{}, errors.New("unsupported structured order direction")
			}
			parts = append(parts, join("", column, raw(direction)))
		}
		ordering = join("", raw(" ORDER BY "), join(", ", parts...))
	}
	page, err := c.dialect.Pagination(req.Limit, req.Offset, len(req.Order) > 0)
	if err != nil {
		return sqlsyntax.Fragment{}, err
	}
	return join("", raw("SELECT "), page.Prefix, join(", ", projection...), raw(" FROM "), table, where, grouping, having, ordering, page.Suffix), nil
}

func (c compiler) writeStatement(table sqlsyntax.Fragment, req request, where sqlsyntax.Fragment) (sqlsyntax.Fragment, error) {
	if len(req.Values) == 0 {
		return sqlsyntax.Fragment{}, errors.New("structured insert and update require values")
	}
	keys := slices.Sorted(maps.Keys(req.Values))
	fieldValue := c.fieldValue
	if c.scheduler {
		fieldValue = c.schedulerValue
	}
	columns := make([]sqlsyntax.Fragment, 0, len(keys))
	values := make([]sqlsyntax.Fragment, 0, len(keys))
	for _, name := range keys {
		column, err := c.column(name)
		if err != nil {
			return sqlsyntax.Fragment{}, err
		}
		value, err := fieldValue(name, req.Values[name])
		if err != nil {
			return sqlsyntax.Fragment{}, err
		}
		if req.Operation == "update" {
			columns = append(columns, join("", column, raw(" = "), bind(value)))
		} else {
			columns = append(columns, column)
			values = append(values, bind(value))
		}
	}
	if req.Operation == "update" {
		return join("", raw("UPDATE "), table, raw(" SET "), join(", ", columns...), where), nil
	}
	prefix := join("", raw("INSERT INTO "), table, raw(" "), wrap(join(", ", columns...)))
	if c.scheduler && req.Table == scheduleOccurrences {
		return join("", prefix, raw(" SELECT "), join(", ", values...), where), nil
	}
	return join("", prefix, raw(" VALUES "), wrap(join(", ", values...))), nil
}

func (c compiler) where(conditions []condition, allowGroups bool) (sqlsyntax.Fragment, error) {
	if len(conditions) == 0 {
		if c.scheduler {
			return join("", raw(" WHERE "), c.scope), nil
		}
		return sqlsyntax.Fragment{}, nil
	}
	depth := 0
	if allowGroups {
		depth = 16
	}
	clause, err := c.predicates(conditions, " AND ", depth)
	if err != nil {
		return sqlsyntax.Fragment{}, err
	}
	if c.scheduler {
		clause = join(" AND ", c.scope, clause)
	}
	return join("", raw(" WHERE "), clause), nil
}

func (c compiler) predicates(conditions []condition, separator string, depth int) (sqlsyntax.Fragment, error) {
	parts := make([]sqlsyntax.Fragment, 0, len(conditions))
	for _, term := range conditions {
		if term.Not != nil {
			if !c.scheduler || depth == 0 || term.Or != nil || term.And != nil || term.Column != "" || term.Operator != "" || term.Value != nil || term.Ref != "" || term.Count {
				return sqlsyntax.Fragment{}, errors.New("invalid structured NOT predicate")
			}
			part, err := c.predicates([]condition{*term.Not}, " AND ", depth-1)
			if err != nil {
				return sqlsyntax.Fragment{}, err
			}
			parts = append(parts, join("", raw("NOT "), wrap(part)))
			continue
		}
		if term.Or == nil && term.And == nil {
			part, err := c.comparison(term)
			if err != nil {
				return sqlsyntax.Fragment{}, err
			}
			parts = append(parts, part)
			continue
		}
		nested, op := term.Or, " OR "
		if term.And != nil {
			nested, op = term.And, " AND "
		}
		if depth == 0 || len(nested) == 0 || term.Or != nil && term.And != nil || term.Column != "" || term.Operator != "" || term.Value != nil || term.Ref != "" || term.Count {
			return sqlsyntax.Fragment{}, errors.New("invalid structured predicate group")
		}
		part, err := c.predicates(nested, op, depth-1)
		if err != nil {
			return sqlsyntax.Fragment{}, err
		}
		parts = append(parts, wrap(part))
	}
	return join(separator, parts...), nil
}

func (c compiler) comparison(term condition) (sqlsyntax.Fragment, error) {
	if term.Count || term.Ref != "" && !c.scheduler {
		return sqlsyntax.Fragment{}, errors.New("unsupported structured comparison operand")
	}
	column, err := c.column(term.Column)
	if err != nil {
		return sqlsyntax.Fragment{}, err
	}
	if c.scheduler && (term.Ref != "" || term.Operator == "<>" || term.Operator == "in" || term.Operator == "not in") {
		return c.schedulerComparison(column, term)
	}
	switch term.Operator {
	case "is", "is not":
		if string(term.Value) != "null" {
			return sqlsyntax.Fragment{}, errors.New("structured IS requires null")
		}
		if term.Operator == "is not" {
			return join("", column, raw(" IS NOT NULL")), nil
		}
		return join("", column, raw(" IS NULL")), nil
	case "=", "<", "<=", ">", ">=":
		value, err := c.fieldValue(term.Column, term.Value)
		if err != nil {
			return sqlsyntax.Fragment{}, err
		}
		return join("", column, raw(" "+term.Operator+" "), bind(value)), nil
	case "in":
		var list []json.RawMessage
		if err := json.Unmarshal(term.Value, &list); err != nil || len(list) == 0 || len(list) > 999 {
			return sqlsyntax.Fragment{}, errors.New("structured IN requires a nonempty array of up to 999 values")
		}
		values := make([]sqlsyntax.Fragment, 0, len(list))
		for _, item := range list {
			value, err := c.fieldValue(term.Column, item)
			if err != nil {
				return sqlsyntax.Fragment{}, err
			}
			values = append(values, bind(value))
		}
		return join("", column, raw(" IN "), wrap(join(", ", values...))), nil
	default:
		return sqlsyntax.Fragment{}, errors.New("unsupported structured comparison operator")
	}
}

func scalar(input json.RawMessage) (any, error) {
	var value any
	if err := json.Unmarshal(input, &value); err != nil {
		return nil, errors.New("structured query requires a JSON scalar")
	}
	switch value := value.(type) {
	case nil, bool, string:
		return value, nil
	case float64:
		if integer := int64(value); float64(integer) == value {
			return integer, nil
		}
		return value, nil
	default:
		return nil, errors.New("structured query requires a JSON scalar")
	}
}
