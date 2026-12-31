package collection

import (
	"maps"
	"nocobase.local/server/internal/repoinput"
)

func (e *execution) project(c *Collection, row object, selection object) error {
	for _, raw := range asList(selection["includes"]) {
		include := asObject(raw)
		name := asString(include["relation"])
		r, ok := c.Relations[name]
		if !ok {
			return c.invalid()
		}
		value, err := e.include(c, r, row, include)
		if err != nil {
			return err
		}
		row[name] = value
	}
	if fields, explicit := selection["fields"]; explicit {
		visible := make(map[string]bool)
		for _, f := range asList(fields) {
			visible[asString(f)] = true
		}
		for _, include := range asList(selection["includes"]) {
			visible[asString(asObject(include)["relation"])] = true
		}
		maps.DeleteFunc(row, func(name string, _ any) bool { return !visible[name] })
	}
	delete(row, "")
	return nil
}

func (e *execution) related(c *Collection, r Relation, row object) (source, clause, clause, error) {
	s := e.source(r.Target)
	from := s.from()
	var col clause
	var field Field
	var value any
	switch r.Type {
	case "belongsTo":
		col, field, value = s.col(r.TargetKey), c.Fields[r.ForeignKey], row[r.ForeignKey]
	case "hasOne", "hasMany":
		col, field, value = s.col(r.ForeignKey), c.Fields[r.SourceKey], row[r.SourceKey]
	case "belongsToMany":
		through := e.source(r.Through)
		from = join(" ", from, raw("JOIN"), through.from(), raw("ON"), join(" = ", through.col(r.OtherKey), s.col(r.TargetKey)))
		col, field, value = through.col(r.ForeignKey), c.Fields[r.SourceKey], row[r.SourceKey]
	}
	if value == nil {
		return s, from, raw("1 = 0"), nil
	}
	val, err := c.encodeValue(field, value)
	return s, from, join(" = ", col, bound(val)), err
}

func (e *execution) include(c *Collection, r Relation, row, option object) (any, error) {
	result := asObject(option["result"])
	mode := asString(result["kind"])
	if mode == "combine" {
		branches := asObject(result["branches"])
		combined := make(object, len(branches))
		for name, raw := range branches {
			value, err := e.include(c, r, row, asObject(raw))
			if err != nil {
				return nil, err
			}
			combined[name] = value
		}
		return combined, nil
	}
	s, from, where, err := e.related(c, r, row)
	if err != nil {
		return nil, err
	}
	filter, err := e.filter(s, asObject(option["filter"]))
	if err != nil {
		return nil, err
	}
	where = and(where, filter)
	selection := asObject(option["select"])
	req := repoinput.Request{Sort: asObject(option["sort"]), Cursor: asObject(option["cursor"]), Direction: asString(option["direction"]), Distinct: names(option["distinct"])}
	if n, ok := option["limit"].(int64); ok {
		req.Limit = new(n)
	}
	if !r.many() {
		req.Limit = new(int64(1))
	}
	if mode != "" {
		name := asString(result["field"])
		inner := selection
		if name != "" {
			inner = object{"fields": []any{name}}
		} else {
			inner = object{"fields": []any{}}
		}
		query, _, err := e.selectionQuery(s, from, where, inner, req)
		if err != nil {
			return nil, err
		}
		outer := e.source(s.collection)
		aggregate, err := aggregateExpression(outer, mode, name)
		if err != nil {
			return nil, err
		}
		field := aggregateField(s.collection.Fields[name], mode, "value")
		values, err := e.readRows(join("", raw("SELECT "), aggregate, raw(" FROM "), outer.as(wrap(query))), []Field{field})
		if err != nil {
			return nil, err
		}
		return values[0]["value"], nil
	}
	rows, err := e.selectRows(s, from, where, selection, req)
	if err != nil {
		return nil, err
	}
	if r.many() {
		return rows, nil
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return rows[0], nil
}

func and(a, b clause) clause {
	if a.Empty() {
		return b
	}
	if b.Empty() {
		return a
	}
	return join(" AND ", wrap(a), wrap(b))
}
