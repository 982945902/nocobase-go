package collection

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"nocobase.local/server/internal/repoinput"
	"nocobase.local/server/internal/sqlsyntax"
)

type object = repoinput.Object

type clause = sqlsyntax.Fragment

func raw(sql string) clause                   { return sqlsyntax.Raw(sql) }
func bound(value any) clause                  { return sqlsyntax.Bind(value) }
func join(sep string, parts ...clause) clause { return sqlsyntax.Join(sep, parts...) }
func wrap(c clause) clause                    { return sqlsyntax.Wrap(c) }
func asObject(v any) object                   { o, _ := v.(object); return o }
func asString(v any) string                   { s, _ := v.(string); return s }
func asList(v any) []any                      { a, _ := v.([]any); return a }
func names(v any) []string                    { a, _ := v.([]string); return a }

func (c *Collection) problem(code, message string) error {
	return &repoinput.RepositoryError{Code: code, Message: message, Collection: c.Name}
}
func (c *Collection) invalid() error {
	return c.problem("INVALID_AST", "Invalid normalized repository request.")
}

type source struct {
	collection *Collection
	alias      string
}

func (s source) col(name string) clause {
	column := s.collection.column(s.collection.Fields[name].Column)
	if s.alias == "" {
		return column
	}
	return join("", raw(s.alias+"."), column)
}
func (s source) scalar(name string) (clause, error) {
	field, ok := s.collection.Fields[name]
	if !ok {
		return clause{}, s.collection.problem("FIELD_NOT_FOUND", fmt.Sprintf("Field %q was not found.", name))
	}
	col := s.col(name)
	if field.exactAggregate && s.collection.dialect == sqlsyntax.SQLite {
		col = decimalOrder(col)
	}
	return col, nil
}
func decimalOrder(expr clause) clause {
	return wrap(join("", expr, raw(" COLLATE nb_decimal_order")))
}
func (s source) from() clause { return s.as(s.collection.table) }

func (s source) as(expr clause) clause {
	keyword := " AS "
	if s.collection.dialect == sqlsyntax.Oracle {
		keyword = " "
	}
	return join(keyword, expr, raw(s.alias))
}

type compiler struct{ count int }

func (b *compiler) source(c *Collection) source {
	b.count++
	return source{c, "t" + strconv.Itoa(b.count)}
}

type edge struct {
	target      source
	from, match clause
}

func (b *compiler) edge(parent source, r Relation) edge {
	child := b.source(r.Target)
	e := edge{target: child, from: child.from()}
	switch r.Type {
	case "belongsTo":
		e.match = join(" = ", child.col(r.TargetKey), parent.col(r.ForeignKey))
	case "hasOne", "hasMany":
		e.match = join(" = ", child.col(r.ForeignKey), parent.col(r.SourceKey))
	case "belongsToMany":
		through := b.source(r.Through)
		e.from = join(" ", e.from, raw("JOIN"), through.from(), raw("ON"), join(" = ", through.col(r.OtherKey), child.col(r.TargetKey)))
		e.match = join(" = ", through.col(r.ForeignKey), parent.col(r.SourceKey))
	}
	return e
}

func (b *compiler) filter(s source, ast object) (clause, error) {
	if ast == nil {
		return raw("1 = 1"), nil
	}
	return b.node(s, asObject(ast["root"]))
}
func (b *compiler) node(s source, n object) (clause, error) {
	if n["kind"] == "group" {
		items := asList(n["items"])
		logic := " AND "
		if n["logic"] == "or" {
			logic = " OR "
		}
		if len(items) == 0 {
			return raw("1 = 1"), nil
		}
		out := make([]clause, 0, len(items))
		for _, item := range items {
			part, err := b.node(s, asObject(item))
			if err != nil {
				return clause{}, err
			}
			out = append(out, part)
		}
		return wrap(join(logic, out...)), nil
	}
	path := names(n["path"])
	if len(path) != 1 {
		return clause{}, s.collection.invalid()
	}
	name := path[0]
	if n["kind"] == "relation" {
		r, ok := s.collection.Relations[name]
		if !ok {
			return clause{}, s.collection.problem("RELATION_NOT_FOUND", fmt.Sprintf("Relation %q was not found.", name))
		}
		e := b.edge(s, r)
		where := e.match
		if filter := asObject(n["filter"]); filter != nil {
			condition, err := b.node(e.target, filter)
			if err != nil {
				return clause{}, err
			}
			where = join(" AND ", where, condition)
		}
		prefix := "EXISTS"
		switch n["quantifier"] {
		case "none", "notExists", "empty":
			prefix = "NOT EXISTS"
		}
		return join(" ", raw(prefix), wrap(join(" ", raw("SELECT 1 FROM"), e.from, raw("WHERE"), where))), nil
	}
	if n["kind"] != "condition" {
		return clause{}, s.collection.invalid()
	}
	col, err := s.scalar(name)
	if err != nil {
		return clause{}, err
	}
	f := s.collection.Fields[name]
	op, v := asString(n["operator"]), n["value"]
	oracle := s.collection.dialect == sqlsyntax.Oracle
	lob := oracle && (strings.EqualFold(f.DeclaredType, "CLOB") || strings.EqualFold(f.DeclaredType, "NCLOB"))
	if strings.HasPrefix(op, "$json") {
		predicate, err := s.collection.dialect.JSONFilter(col, op, asList(n["jsonPath"]), v)
		if errors.Is(err, sqlsyntax.ErrJSONFilteringUnsupported) {
			return clause{}, s.collection.problem("FIELD_CAPABILITY_NOT_SUPPORTED", err.Error())
		}
		return predicate, err
	}
	switch op {
	case "$eq", "$ne":
		if v == nil || oracle && v == "" {
			if op == "$eq" {
				return join(" ", col, raw("IS NULL")), nil
			}
			return join(" ", col, raw("IS NOT NULL")), nil
		}
	case "$empty", "$notEmpty":
		empty := op == "$empty"
		pred, logic, cmp := "IS NOT NULL", " AND ", " <> "
		if empty {
			pred, logic, cmp = "IS NULL", " OR ", " = "
		}
		test := join(" ", col, raw(pred))
		switch f.Type {
		case "char", "string", "text", "uuid":
			if lob {
				return wrap(join(logic, test, join(cmp, call("dbms_lob.getlength", col), raw("0")))), nil
			}
			if oracle {
				return test, nil
			}
			return wrap(join(logic, test, join(cmp, col, raw("''")))), nil
		}
		return test, nil
	case "$isTruly", "$isFalsy":
		return join(" = ", col, bound(s.collection.boolean(f, op == "$isTruly"))), nil
	case "$in":
		values := asList(v)
		if len(values) == 0 {
			return raw("1 = 0"), nil
		}
		params := make([]clause, 0, len(values))
		for _, value := range values {
			encoded, err := s.collection.encodeValue(f, value)
			if err != nil {
				return clause{}, err
			}
			param := bound(encoded)
			if oracle {
				param = oracleComparisonOperand(f, param)
			}
			params = append(params, param)
		}
		if oracle {
			col = oracleComparisonOperand(f, col)
			const limit = 1000
			if len(params) > limit {
				var chunks []clause
				for start := 0; start < len(params); start += limit {
					chunks = append(chunks, join(" ", col, raw("IN"), wrap(join(",", params[start:min(start+limit, len(params))]...))))
				}
				return wrap(join(" OR ", chunks...)), nil
			}
		}
		return join(" ", col, raw("IN"), wrap(join(",", params...))), nil
	case "$dateBetween":
		values := asList(v)
		if len(values) != 2 {
			return clause{}, s.collection.invalid()
		}
		start, err := s.collection.encodeValue(f, values[0])
		if err != nil {
			return clause{}, err
		}
		end, err := s.collection.encodeValue(f, values[1])
		if err != nil {
			return clause{}, err
		}
		return wrap(join(" AND ", join(" >= ", col, bound(start)), join(" < ", col, bound(end)))), nil
	case "$includes", "$notIncludes", "$startsWith", "$endsWith":
		escape := escapeLike
		if s.collection.dialect == sqlsyntax.SQLServer {
			escape = escapeSQLServerLike
		}
		value := escape.Replace(asString(v))
		if op != "$startsWith" {
			value = "%" + value
		}
		if op != "$endsWith" {
			value += "%"
		}
		cmp := " LIKE "
		if op == "$notIncludes" {
			cmp = " NOT LIKE "
		}
		operand := bound(value)
		if n["mode"] == "insensitive" {
			col, operand = call("lower", col), call("lower", operand)
		}
		return join("", join(cmp, col, operand), raw(" ESCAPE '!'")), nil
	}
	cmp := map[string]string{"$eq": "=", "$dateOn": "=", "$ne": "<>", "$dateNotOn": "<>", "$gt": ">", "$dateAfter": ">", "$gte": ">=", "$dateNotBefore": ">=", "$lt": "<", "$dateBefore": "<", "$lte": "<=", "$dateNotAfter": "<="}[op]
	if cmp == "" {
		return clause{}, s.collection.invalid()
	}
	encoded, err := s.collection.encodeValue(f, v)
	if err != nil {
		return clause{}, err
	}
	operand := bound(encoded)
	if oracle && (op == "$eq" || op == "$ne") {
		col, operand = oracleComparisonOperand(f, col), oracleComparisonOperand(f, operand)
		if lob {
			converter := "to_clob"
			if strings.EqualFold(f.DeclaredType, "NCLOB") {
				converter = "to_nclob"
			}
			operand = call(converter, operand)
		}
	}
	if n["mode"] == "insensitive" {
		col, operand = call("lower", col), call("lower", operand)
	}
	if lob && (op == "$eq" || op == "$ne") {
		return join(" "+cmp+" ", call("dbms_lob.compare", col, operand), raw("0")), nil
	}
	return join(" "+cmp+" ", col, operand), nil
}

func oracleComparisonOperand(f Field, operand clause) clause {
	switch f.Type {
	case "char":
		return call("rtrim", operand)
	case "enum":
		return call("utl_raw.cast_to_raw", operand)
	default:
		return operand
	}
}

var (
	escapeLike          = strings.NewReplacer("!", "!!", "%", "!%", "_", "!_")
	escapeSQLServerLike = strings.NewReplacer("!", "!!", "%", "!%", "_", "!_", "[", "![")
)

func call(name string, args ...clause) clause { return join("", raw(name), wrap(join(",", args...))) }

type sortTerm struct {
	field            string
	col              clause
	desc, nullsFirst bool
}

func (b *compiler) sort(s source, ast object) ([]sortTerm, error) {
	items := asList(ast["items"])
	terms := make([]sortTerm, 0, len(items))
	for _, item := range items {
		n := asObject(item)
		path := names(n["path"])
		op := ""
		if n["kind"] == "aggregate" {
			path = names(n["relation"])
			op = asString(n["aggregate"])
		}
		scopes, _ := n["policyScopes"].([]repoinput.Object)
		col, err := b.sortExpression(s, path, op, asString(n["field"]), scopes)
		if err != nil {
			return nil, err
		}
		desc := n["direction"] == "desc"
		term := sortTerm{col: col, desc: desc, nullsFirst: n["nulls"] == "first" || n["nulls"] == nil && !desc}
		if op == "" && len(path) == 1 {
			term.field = path[0]
		}
		terms = append(terms, term)
	}
	return terms, nil
}
func (b *compiler) sortExpression(s source, path []string, op, field string, scopes []repoinput.Object) (clause, error) {
	if len(path) == 0 {
		return clause{}, s.collection.invalid()
	}
	if len(path) == 1 && op == "" {
		return s.scalar(path[0])
	}
	r, ok := s.collection.Relations[path[0]]
	if !ok {
		return clause{}, s.collection.invalid()
	}
	e := b.edge(s, r)
	if len(scopes) != 0 {
		match, err := b.filter(e.target, scopes[0])
		if err != nil {
			return clause{}, err
		}
		e.match = and(e.match, match)
		scopes = scopes[1:]
	}
	var expr clause
	var err error
	if len(path) == 1 {
		expr, err = aggregateExpression(e.target, op, field)
	} else {
		expr, err = b.sortExpression(e.target, path[1:], op, field, scopes)
	}
	if err != nil {
		return clause{}, err
	}
	page, err := s.collection.dialect.Pagination(new(int64(1)), nil, false)
	if err != nil {
		return clause{}, err
	}
	result := wrap(join("", raw("SELECT "), page.Prefix, expr, raw(" FROM "), e.from, raw(" WHERE "), e.match, page.Suffix))
	if op == "count" {
		result = call("coalesce", result, raw("0"))
	}
	if s.collection.dialect == sqlsyntax.SQLite && len(path) == 1 && aggregateField(r.Target.Fields[field], op, field).exactAggregate {
		result = decimalOrder(result)
	}
	return result, nil
}
func aggregateExpression(s source, op, field string) (clause, error) {
	switch op {
	case "count", "sum", "avg", "min", "max":
	default:
		return clause{}, s.collection.invalid()
	}
	arg := raw("*")
	if op != "count" || field != "" {
		var err error
		arg, err = s.scalar(field)
		if err != nil {
			return clause{}, err
		}
	}
	if aggregateField(s.collection.Fields[field], op, field).exactAggregate {
		if s.collection.dialect == sqlsyntax.SQLite {
			op = "nb_decimal_" + op
		} else if op == "avg" && s.collection.Fields[field].Type != "decimal" {
			typ := "DECIMAL(38,10)"
			if s.collection.dialect == sqlsyntax.Oracle {
				typ = "NUMBER(38,10)"
			}
			arg = join("", raw("CAST("), arg, raw(" AS "+typ+")"))
		}
	}
	return call(op, arg), nil
}
func order(d sqlsyntax.Dialect, terms []sortTerm, backwards bool) clause {
	out := make([]clause, 0, len(terms))
	for _, term := range terms {
		direction, nulls := "ASC", "NULLS LAST"
		if term.desc != backwards {
			direction = "DESC"
		}
		if term.nullsFirst != backwards {
			nulls = "NULLS FIRST"
		}
		if d == sqlsyntax.MySQL || d == sqlsyntax.SQLServer {
			first, last := "0", "1"
			if nulls == "NULLS LAST" {
				first, last = last, first
			}
			out = append(out, join("", raw("CASE WHEN "), term.col, raw(" IS NULL THEN "+first+" ELSE "+last+" END")), join(" ", term.col, raw(direction)))
		} else {
			out = append(out, join(" ", term.col, raw(direction), raw(nulls)))
		}
	}
	if len(out) == 0 {
		return clause{}
	}
	return join("", raw(" ORDER BY "), join(",", out...))
}
func cursorPredicate(c *Collection, terms []sortTerm, cursor object, backwards bool) (clause, error) {
	var branches, prefix []clause
	for _, term := range terms {
		value, err := c.encodeValue(c.Fields[term.field], cursor[term.field])
		if err != nil {
			return clause{}, err
		}
		var compare clause
		if value == nil {
			if term.nullsFirst != backwards {
				compare = join(" ", term.col, raw("IS NOT NULL"))
			}
		} else {
			cmp := " > "
			if term.desc != backwards {
				cmp = " < "
			}
			compare = join(cmp, term.col, bound(value))
			if term.nullsFirst == backwards {
				compare = wrap(join(" OR ", compare, join(" ", term.col, raw("IS NULL"))))
			}
		}
		if !compare.Empty() {
			branches = append(branches, wrap(join(" AND ", append(prefix, compare)...)))
		}
		prefix = append(prefix, equalsValue(term.col, value))
	}
	if len(branches) == 0 {
		return raw("1 = 0"), nil
	}
	return wrap(join(" OR ", branches...)), nil
}

func equalsValue(column clause, value any) clause {
	if value == nil {
		return join("", column, raw(" IS NULL"))
	}
	return join(" = ", column, bound(value))
}
