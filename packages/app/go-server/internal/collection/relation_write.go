package collection

import (
	"reflect"

	"nocobase.local/server/internal/repoinput"
)

func (e *execution) relationTarget(c *Collection, r Relation, parent object, t repoinput.RelationTarget, linked bool, scope object) (object, error) {
	s := e.source(r.Target)
	from := s.from()
	var where clause
	if linked {
		var err error
		s, from, where, err = e.related(c, r, parent)
		if err != nil {
			return nil, err
		}
	}
	if t.Filter != nil {
		filter, err := e.filter(s, t.Filter)
		if err != nil {
			return nil, err
		}
		where = and(where, filter)
	}
	if len(t.By) > 0 {
		selector, err := valuePredicate(s, t.By)
		if err != nil {
			return nil, err
		}
		where = and(where, selector)
	}
	if !linked && t.Filter == nil && len(t.By) == 0 {
		return nil, r.Target.invalid()
	}
	filter, err := e.filter(s, scope)
	if err != nil {
		return nil, err
	}
	return e.one(s, from, and(where, filter), true, true)
}

func (e *execution) writeBelongsTo(c *Collection, r Relation, old, values object, m repoinput.RelationMutation, scope MutationScope) (object, error) {
	if m.Action == "clear" {
		if scope.Filter != nil && old[r.ForeignKey] != nil {
			row, err := e.relationTarget(c, r, old, repoinput.RelationTarget{}, true, scope.Filter)
			if err != nil {
				return nil, err
			}
			if row == nil {
				return nil, relationMissing(c)
			}
		}
		if !c.Fields[r.ForeignKey].Nullable {
			return nil, c.problem("RELATION_ACTION_NOT_ALLOWED", "A required relation cannot be disconnected.")
		}
		values[r.ForeignKey] = nil
		return nil, nil
	}
	for _, op := range []string{"connect", "create", "update", "upsert", "delete"} {
		for _, t := range m.Operations[op] {
			var row object
			var err error
			if op != "create" {
				row, err = e.relationTarget(c, r, old, t, op != "connect", scope.Filter)
				if err != nil {
					return nil, err
				}
			}
			switch {
			case op == "create" || op == "upsert" && row == nil:
				if op == "upsert" && len(t.By) > 0 {
					if err = e.unlinkedUpsert(c, r, old, t); err != nil {
						return nil, err
					}
				}
				row, err = e.saveScoped(r.Target, nil, t.Create, nil, scope, t.ClientKey)
			case row == nil:
				return nil, relationMissing(c)
			case op == "update" || op == "upsert":
				row, err = e.saveScoped(r.Target, row, t.Update, nil, scope, "")
			case op == "delete":
				if !c.Fields[r.ForeignKey].Nullable {
					return nil, c.problem("RELATION_ACTION_NOT_ALLOWED", "A required relation cannot be deleted.")
				}
				values[r.ForeignKey] = nil
				return row, nil
			}
			if err != nil {
				return nil, err
			}
			values[r.ForeignKey] = row[r.TargetKey]
		}
	}
	return nil, nil
}

func relationMissing(c *Collection) error {
	return c.problem("RELATION_TARGET_NOT_FOUND", "The relation target was not found.")
}

func (e *execution) unlinkedUpsert(c *Collection, r Relation, parent object, t repoinput.RelationTarget) error {
	outside, err := e.relationTarget(c, r, parent, repoinput.RelationTarget{By: t.By}, false, nil)
	if err != nil {
		return err
	}
	if outside != nil {
		return c.problem("RELATION_UPSERT_TARGET_OUTSIDE_SCOPE", "The relation upsert target is outside the current relation.")
	}
	return nil
}

func (e *execution) writeChildren(c *Collection, r Relation, parent object, m repoinput.RelationMutation, scope MutationScope) error {
	if parent[r.SourceKey] == nil {
		return c.problem("INVALID_MUTATION", "A relation requires a non-null source key.")
	}
	if m.Action == "clear" || m.Action == "set" || m.Action == "replace" {
		var keep []object
		for _, op := range []string{"connect", "set"} {
			for _, t := range m.Operations[op] {
				row, err := e.relationTarget(c, r, parent, t, false, scope.Filter)
				if err != nil {
					return err
				}
				if row == nil {
					return relationMissing(c)
				}
				keep = append(keep, row)
			}
		}
		if err := e.unlinkExcept(c, r, parent, keep, scope.Filter); err != nil {
			return err
		}
	}
	for _, op := range []string{"disconnect", "delete", "connect", "set", "create", "update", "upsert"} {
		for _, t := range m.Operations[op] {
			var row object
			var err error
			if op != "create" {
				row, err = e.relationTarget(c, r, parent, t, op != "connect" && op != "set", scope.Filter)
				if err != nil {
					return err
				}
			}
			switch {
			case op == "create" || op == "upsert" && row == nil:
				if op == "upsert" && len(t.By) > 0 {
					if err = e.unlinkedUpsert(c, r, parent, t); err != nil {
						return err
					}
				}
				var injected object
				if r.Through == nil {
					injected = object{r.ForeignKey: parent[r.SourceKey]}
				}
				row, err = e.saveScoped(r.Target, nil, t.Create, injected, scope, t.ClientKey)
				if err == nil && r.Through != nil {
					err = e.attach(c, r, parent, row, t.Through)
				}
			case row == nil:
				return relationMissing(c)
			case op == "connect" || op == "set":
				err = e.attach(c, r, parent, row, t.Through)
			case op == "disconnect":
				err = e.detach(c, r, parent, row)
			case op == "delete":
				if r.Through != nil {
					err = e.detach(c, r, parent, row)
				}
				if err == nil {
					err = e.remove(r.Target, row)
				}
			default:
				var injected object
				if r.Through == nil {
					injected = object{r.ForeignKey: parent[r.SourceKey]}
				}
				_, err = e.saveScoped(r.Target, row, t.Update, injected, scope, "")
			}
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func (e *execution) unlinkExcept(c *Collection, r Relation, parent object, keep []object, scope object) error {
	s, from, where, err := e.related(c, r, parent)
	if err != nil {
		return err
	}
	fields, columns := allColumns(s)
	filter, err := e.filter(s, scope)
	if err != nil {
		return err
	}
	rows, err := e.readRows(join("", raw("SELECT "), join(",", columns...), raw(" FROM "), from, raw(" WHERE "), and(where, filter)), fields)
	if err != nil {
		return err
	}
	for _, row := range rows {
		retained := false
		for _, previous := range keep {
			if reflect.DeepEqual(row, previous) {
				retained = true
				break
			}
		}
		if !retained {
			if err := e.detach(c, r, parent, row); err != nil {
				return err
			}
		}
	}
	return nil
}

func (e *execution) through(c *Collection, r Relation, parent, child object) (object, object, error) {
	edge := object{r.ForeignKey: parent[r.SourceKey], r.OtherKey: child[r.TargetKey]}
	s := e.source(r.Through)
	where, err := valuePredicate(s, edge)
	if err != nil {
		return nil, nil, err
	}
	row, err := e.one(s, s.from(), where, true, true)
	return edge, row, err
}

func (e *execution) attach(c *Collection, r Relation, parent, child, payload object) error {
	if r.Through != nil {
		edge, row, err := e.through(c, r, parent, child)
		if err != nil {
			return err
		}
		if row != nil && len(payload) == 0 {
			return nil
		}
		_, err = e.save(r.Through, row, &repoinput.Mutation{Values: payload}, edge)
		return err
	}
	key := parent[r.SourceKey]
	if child[r.ForeignKey] != nil {
		// Compare the two keys in the foreign field's representation. For
		// example, an auto-incrementing BIGINT reads as a number on the parent
		// and as a decimal string on the child.
		foreignKey, err := decodeValue(r.Target.Fields[r.ForeignKey], key)
		if err != nil {
			return err
		}
		if reflect.DeepEqual(child[r.ForeignKey], foreignKey) {
			return nil
		}
		return c.problem("RELATION_REASSIGNMENT_REQUIRED", "The relation target is already attached to another record.")
	}
	_, err := e.save(r.Target, child, nil, object{r.ForeignKey: key})
	return err
}

func (e *execution) detach(c *Collection, r Relation, parent, child object) error {
	if r.Through != nil {
		_, row, err := e.through(c, r, parent, child)
		if err != nil {
			return err
		}
		if row == nil {
			return relationMissing(c)
		}
		return e.remove(r.Through, row)
	}
	if !r.Target.Fields[r.ForeignKey].Nullable {
		return c.problem("RELATION_ACTION_NOT_ALLOWED", "A required relation cannot be disconnected.")
	}
	_, err := e.save(r.Target, child, nil, object{r.ForeignKey: nil})
	return err
}
