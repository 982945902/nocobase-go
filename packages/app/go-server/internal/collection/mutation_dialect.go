package collection

import (
	"maps"
	"slices"

	goora "github.com/sijms/go-ora/v2"
	"nocobase.local/server/internal/sqlsyntax"
)

func (e *execution) executeWrite(c *Collection, op sqlsyntax.DML, before, after, where clause, old, values object, computed map[string]clause) (object, error) {
	statement := join("", before, after)
	switch e.dialect.ReturningMode() {
	case sqlsyntax.ReturnReload:
		return e.writeAndReload(c, statement, where, old, values, computed)
	case sqlsyntax.ReturnInto:
		// Use Oracle's row locator to reload generated and typed values on the
		// same transaction without binding a destination for every stored type.
		var rowID string
		result, err := e.exec(join("", statement, raw(" RETURNING ROWID INTO "), bound(goora.Out{Dest: &rowID, Size: 128})))
		if err != nil {
			return nil, err
		}
		if n, err := result.RowsAffected(); err != nil {
			return nil, err
		} else if n != 1 {
			return nil, ambiguousWrite(c)
		}
		s := e.source(c)
		rowMatch := join("", raw(s.alias+".ROWID = CHARTOROWID("), bound(rowID), raw(")"))
		return e.one(s, s.from(), rowMatch, false, false)
	}
	fields, _ := allColumns(source{collection: c})
	columns := make([]string, len(fields))
	for i, field := range fields {
		columns[i] = field.Column
	}
	ret, err := e.dialect.Returning(op, columns)
	if err != nil {
		return nil, err
	}
	rows, err := e.readRows(join("", before, ret.Output, after, ret.Suffix), fields)
	if err != nil {
		return nil, err
	}
	if len(rows) != 1 {
		return nil, ambiguousWrite(c)
	}
	return rows[0], nil
}

func (e *execution) writeAndReload(c *Collection, statement, where clause, old, values object, computed map[string]clause) (object, error) {
	var key object
	if old != nil {
		var err error
		key, err = e.updateReloadKey(c, where, old, values, computed)
		if err != nil {
			return nil, err
		}
	}
	result, err := e.exec(statement)
	if err != nil {
		return nil, err
	}
	if n, err := result.RowsAffected(); err != nil {
		return nil, err
	} else if n > 1 || old == nil && n != 1 {
		return nil, ambiguousWrite(c)
	}
	if old == nil {
		key = identity(c, values)
		if key == nil {
			for name, field := range c.Fields {
				if field.autoIncrement && values[name] == nil {
					id, err := result.LastInsertId()
					if err != nil {
						return nil, err
					}
					values[name] = id
					break
				}
			}
			key = identity(c, values)
		}
		if key == nil {
			return nil, c.problem("INVALID_MUTATION", "The created record has no recoverable unique identity.")
		}
	}
	s := e.source(c)
	match, err := valuePredicate(s, key)
	if err != nil {
		return nil, err
	}
	return e.one(s, s.from(), match, false, false)
}

func (e *execution) updateReloadKey(c *Collection, where clause, old, values object, computed map[string]clause) (object, error) {
	key := maps.Clone(old)
	maps.Copy(key, values)
	for _, names := range c.Unique {
		stable := make(object, len(names))
		for _, name := range names {
			if key[name] == nil || !computed[name].Empty() {
				break
			}
			stable[name] = key[name]
		}
		if len(stable) == len(names) {
			return stable, nil
		}
	}
	// If all candidate keys changed through atomic assignments, evaluate the
	// database's own expression against the original row before updating it.
	if len(computed) != 0 {
		fields, expressions := make([]Field, 0, len(computed)), make([]clause, 0, len(computed))
		for _, name := range slices.Sorted(maps.Keys(computed)) {
			fields = append(fields, c.Fields[name])
			expressions = append(expressions, computed[name])
		}
		query := join("", raw("SELECT "), join(",", expressions...), raw(" FROM "), c.table, raw(" WHERE "), where, raw(" LIMIT 2 FOR UPDATE"))
		rows, err := e.readRows(query, fields)
		if err != nil {
			return nil, err
		}
		if len(rows) != 1 {
			return nil, ambiguousWrite(c)
		}
		maps.Copy(key, rows[0])
	}
	if selector := identity(c, key); selector != nil {
		return selector, nil
	}
	return key, nil
}

func ambiguousWrite(c *Collection) error {
	return c.problem("MULTIPLE_RECORDS_MATCHED", "The repository record could not be identified uniquely.")
}
