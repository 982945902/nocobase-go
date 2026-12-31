package collection

import (
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"

	"nocobase.local/server/internal/repoinput"
	"nocobase.local/server/internal/sqlsyntax"
)

func (e *execution) mutate(s source, where clause, selection object, req repoinput.Request) (any, error) {
	c := s.collection
	if req.Action == repoinput.CreateOne {
		row, err := e.saveScoped(c, nil, req.Mutation, nil, e.scope, "")
		if err != nil {
			return nil, err
		}
		e.capture(c, row)
		return row, e.project(c, row, selection)
	}
	if req.Filter == nil || len(asList(asObject(req.Filter["root"])["items"])) == 0 {
		return nil, c.problem("INVALID_FILTER", "A single-record mutation requires a non-empty filter.")
	}
	row, err := e.one(s, s.from(), where, false, true)
	if err != nil {
		return nil, err
	}
	if req.HasVersion {
		if c.OptimisticLock == "" {
			return nil, c.problem("INVALID_MUTATION", "ifVersion requires Collection optimistic locking.")
		}
		identity, err := identityPredicate(s, row)
		if err != nil {
			return nil, err
		}
		version, err := c.encodeValue(c.Fields[c.OptimisticLock], req.IfVersion)
		if err != nil {
			return nil, err
		}
		versionMatch := and(identity, join(" = ", s.col(c.OptimisticLock), bound(version)))
		present, err := e.matchesVersion(s, versionMatch)
		if err != nil {
			return nil, err
		}
		if !present {
			return nil, c.problem("VERSION_CONFLICT", "Repository record version does not match.")
		}
	}
	if req.Action == repoinput.DeleteOne {
		e.capture(c, row)
		result := object{"deleted": true}
		if selection != nil {
			visible := maps.Clone(row)
			if err := e.project(c, visible, selection); err != nil {
				return nil, err
			}
			result["record"] = visible
		}
		return result, e.remove(c, row)
	}
	row, err = e.saveScoped(c, row, req.Mutation, nil, e.scope, "")
	if err != nil {
		return nil, err
	}
	e.capture(c, row)
	return row, e.project(c, row, selection)
}

func (e *execution) matchesVersion(s source, where clause) (bool, error) {
	if e.dialect != sqlsyntax.MySQL {
		return e.exists(s.from(), where)
	}
	// A locking read sees the current version even if the caller already
	// established a repeatable-read snapshot before acquiring the row lock.
	query := join("", raw("SELECT 1 FROM "), s.from(), raw(" WHERE "), where, raw(" FOR UPDATE"))
	var present int
	err := e.queryRow(query).Scan(&present)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return present != 0, err
}

func (e *execution) one(s source, from, where clause, relation, lock bool) (object, error) {
	fields, columns := allColumns(s)
	query := join("", raw("SELECT "), join(",", columns...), raw(" FROM "), from, raw(" WHERE "))
	if e.dialect == sqlsyntax.Oracle && lock && !s.collection.ReadOnly {
		// Oracle disallows FETCH FIRST with FOR UPDATE. Lock only the target
		// table when the relation query also joins a through table.
		query = join("", query, and(where, raw("ROWNUM <= 2")), raw(" FOR UPDATE OF "), columns[0])
	} else {
		page, err := e.dialect.Pagination(new(int64(2)), nil, false)
		if err != nil {
			return nil, err
		}
		query = join("", raw("SELECT "), page.Prefix, join(",", columns...), raw(" FROM "), from, raw(" WHERE "), where, page.Suffix)
		if e.dialect == sqlsyntax.MySQL {
			query = join("", query, raw(" FOR UPDATE"))
		}
	}
	rows, err := e.readRows(query, fields)
	if err != nil {
		return nil, err
	}
	if len(rows) > 1 {
		if relation {
			return nil, s.collection.problem("MULTIPLE_RELATION_TARGETS_MATCHED", "More than one relation target matched.")
		}
		return nil, s.collection.problem("MULTIPLE_RECORDS_MATCHED", "More than one repository record matched.")
	}
	if len(rows) == 0 {
		if relation {
			return nil, nil
		}
		return nil, s.collection.problem("RECORD_NOT_FOUND", "Repository record was not found.")
	}
	return rows[0], nil
}

func allColumns(s source) ([]Field, []clause) {
	fields := make([]Field, 0, len(s.collection.Fields))
	cols := make([]clause, 0, len(s.collection.Fields))
	for _, name := range orderedFields(s.collection) {
		f := s.collection.Fields[name]
		fields = append(fields, f)
		cols = append(cols, s.col(name))
	}
	return fields, cols
}

func valuePredicate(s source, values object) (clause, error) {
	var predicate clause
	for _, name := range slices.Sorted(maps.Keys(values)) {
		col, err := s.scalar(name)
		if err != nil {
			return clause{}, err
		}
		field := s.collection.Fields[name]
		value, err := s.collection.encodeValue(field, values[name])
		if err != nil {
			return clause{}, err
		}
		if s.collection.dialect == sqlsyntax.Oracle && value != nil {
			predicate = and(predicate, join(" = ", oracleComparisonOperand(field, col), oracleComparisonOperand(field, bound(value))))
		} else {
			predicate = and(predicate, equalsValue(col, value))
		}
	}
	if predicate.Empty() {
		return raw("1 = 1"), nil
	}
	return predicate, nil
}

func identityPredicate(s source, row object) (clause, error) {
	if values := identity(s.collection, row); values != nil {
		return valuePredicate(s, values)
	}
	return valuePredicate(s, row)
}

func (e *execution) remove(c *Collection, row object) error {
	if c.ReadOnly {
		return c.problem("READ_ONLY_COLLECTION", "Collection is read-only.")
	}
	s := source{collection: c}
	where, err := identityPredicate(s, row)
	if err != nil {
		return err
	}
	q := join("", raw("DELETE FROM "), c.table, raw(" WHERE "), where)
	result, err := e.exec(q)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return c.problem("MULTIPLE_RECORDS_MATCHED", "The repository record could not be identified uniquely.")
	}
	return nil
}

func (e *execution) save(c *Collection, old object, m *repoinput.Mutation, injected object) (object, error) {
	return e.saveScoped(c, old, m, injected, MutationScope{}, "")
}

func (e *execution) saveScoped(c *Collection, old object, m *repoinput.Mutation, injected object, scope MutationScope, clientKey string) (object, error) {
	if c.ReadOnly {
		return nil, c.problem("READ_ONLY_COLLECTION", "Collection is read-only.")
	}
	if m == nil {
		m = &repoinput.Mutation{}
	}
	values := make(object, len(m.Values)+len(injected)+1)
	maps.Copy(values, m.Values)
	for name := range values {
		f, ok := c.Fields[name]
		if !ok {
			return nil, c.invalid()
		}
		if f.Managed {
			return nil, c.problem("FIELD_NOT_WRITABLE", "Managed fields cannot be assigned.")
		}
	}
	maps.Copy(values, injected)
	if old == nil && c.OptimisticLock != "" {
		values[c.OptimisticLock] = int64(1)
	}
	type deletion struct {
		target *Collection
		row    object
	}
	var deletions []deletion
	relationNames := slices.Sorted(maps.Keys(m.Relations))
	for _, name := range relationNames {
		r, ok := c.Relations[name]
		if !ok {
			return nil, c.invalid()
		}
		if r.Type == "belongsTo" {
			if _, explicit := values[r.ForeignKey]; explicit {
				return nil, c.problem("INVALID_MUTATION", "A relation and its foreign key cannot both be assigned.")
			}
			pending, err := e.writeBelongsTo(c, r, old, values, m.Relations[name], scope.Relations[name])
			if err != nil {
				return nil, err
			}
			if pending != nil {
				deletions = append(deletions, deletion{r.Target, pending})
			}
		}
	}
	row, err := e.saveRow(c, old, values, m.Atomic)
	if err != nil {
		return nil, err
	}
	if old == nil {
		if err := e.recordTarget(c, row, clientKey); err != nil {
			return nil, err
		}
	}
	for _, d := range deletions {
		if err := e.remove(d.target, d.row); err != nil {
			return nil, err
		}
	}
	for _, name := range relationNames {
		r := c.Relations[name]
		if r.Type != "belongsTo" {
			if err := e.writeChildren(c, r, row, m.Relations[name], scope.Relations[name]); err != nil {
				return nil, err
			}
		}
	}
	return row, e.assertScope(c, row, scope.Filter, "SCOPE_VIOLATION")
}

func (e *execution) saveRow(c *Collection, old, values object, atomic map[string]repoinput.NumericMutation) (object, error) {
	s := source{collection: c}
	columns := make([]clause, 0, len(values))
	parameters := make([]clause, 0, len(values))
	assignments := make([]clause, 0, len(values)+len(atomic)+1)
	for _, name := range slices.Sorted(maps.Keys(values)) {
		field, ok := c.Fields[name]
		if !ok {
			return nil, c.invalid()
		}
		value, err := c.encodeValue(field, values[name])
		if err != nil {
			return nil, err
		}
		col := c.column(field.Column)
		parameter := bound(value)
		if old == nil {
			columns = append(columns, col)
			parameters = append(parameters, parameter)
		} else {
			assignments = append(assignments, join(" = ", col, parameter))
		}
	}
	var before, after, where clause
	op := sqlsyntax.Insert
	computed := make(map[string]clause, len(atomic)+1)
	if old == nil {
		before = join("", raw("INSERT INTO "), c.table)
		if len(columns) == 0 && e.dialect == sqlsyntax.Oracle {
			for _, name := range orderedFields(c) {
				field := c.Fields[name]
				if !field.generated {
					columns = append(columns, c.column(field.Column))
					parameters = append(parameters, raw("DEFAULT"))
					break
				}
			}
			if len(columns) == 0 {
				return nil, c.problem("INVALID_MUTATION", "The collection has no column that accepts DEFAULT.")
			}
		}
		if len(columns) != 0 || e.dialect == sqlsyntax.MySQL {
			before = join("", before, wrap(join(",", columns...)))
			after = join("", raw(" VALUES "), wrap(join(",", parameters...)))
		} else {
			after = raw(" DEFAULT VALUES")
		}
	} else {
		op = sqlsyntax.Update
		for _, name := range slices.Sorted(maps.Keys(atomic)) {
			operation := atomic[name]
			field, ok := c.Fields[name]
			op := map[string]string{"increment": "+", "decrement": "-", "multiply": "*", "divide": "/"}[operation.Operation]
			if !ok || field.Managed || op == "" {
				return nil, c.invalid()
			}
			value, err := c.encodeValue(field, operation.Value)
			if err != nil {
				return nil, err
			}
			col := c.column(field.Column)
			operator := op
			if e.dialect == sqlsyntax.MySQL && op == "/" && integerField(field) {
				operator = "DIV"
			}
			expression := join(" "+operator+" ", col, bound(value))
			if integerField(field) {
				if e.dialect == sqlsyntax.SQLite {
					expression = call("nb_integer_"+operation.Operation, col, bound(fmt.Sprint(operation.Value)))
				} else if e.dialect == sqlsyntax.Oracle && op == "/" {
					expression = call("trunc", expression)
				}
			}
			computed[name] = expression
			assignments = append(assignments, join(" = ", col, expression))
		}
		if c.OptimisticLock != "" {
			col := c.column(c.Fields[c.OptimisticLock].Column)
			expression := join("", col, raw(" + 1"))
			computed[c.OptimisticLock] = expression
			assignments = append(assignments, join(" = ", col, expression))
		}
		if len(assignments) == 0 {
			return old, nil
		}
		var err error
		where, err = identityPredicate(s, old)
		if err != nil {
			return nil, err
		}
		before = join("", raw("UPDATE "), c.table, raw(" SET "), join(",", assignments...))
		after = join("", raw(" WHERE "), where)
	}
	return e.executeWrite(c, op, before, after, where, old, values, computed)
}

func integerField(field Field) bool {
	return field.Type == "integer" || field.Type == "bigInt" || field.Type == "increments"
}
