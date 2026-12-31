package tsquery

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

	"nocobase.local/server/internal/collection"
	"nocobase.local/server/internal/repoinput"
	"nocobase.local/server/internal/sqlsyntax"
)

type repositoryRequest struct {
	Filter     map[string]json.RawMessage `json:"filter"`
	Create     map[string]json.RawMessage `json:"create"`
	Update     map[string]json.RawMessage `json:"update"`
	Increments map[string]json.RawMessage `json:"increments"`
}

// Begin opens a PostgreSQL transaction whose lifetime is owned by the host invocation.
func (a *Adapter) Begin(ctx context.Context) (*sql.Tx, error) {
	if a == nil || a.db == nil || a.dialect != sqlsyntax.PostgreSQL {
		return nil, errors.New("database transactions require PostgreSQL")
	}
	return a.db.BeginTx(ctx, nil)
}

// Repository runs a granted operation in the host's active PostgreSQL transaction.
func (a *Adapter) Repository(ctx context.Context, tx *sql.Tx, payload json.RawMessage) (any, error) {
	if tx == nil {
		return nil, errors.New("repository operation requires an active PostgreSQL transaction")
	}
	return a.repository(ctx, tx, payload)
}

func (a *Adapter) rootRepository(ctx context.Context, payload json.RawMessage) (json.RawMessage, error) {
	value, err := a.repository(ctx, nil, payload)
	if err != nil {
		return nil, err
	}
	return json.Marshal(value)
}

func (a *Adapter) repository(ctx context.Context, tx *sql.Tx, payload json.RawMessage) (any, error) {
	if a == nil || a.db == nil || a.dialect != sqlsyntax.PostgreSQL || a.catalog == nil {
		return nil, errors.New("repository operation requires PostgreSQL")
	}
	var req workflowRequest
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	decoder.UseNumber()
	if err := decoder.Decode(&req); err != nil {
		return nil, fmt.Errorf("invalid repository request: %w", err)
	}
	if decoder.Decode(new(json.RawMessage)) != io.EOF || req.InTransaction != nil {
		return nil, errors.New("invalid repository request")
	}
	grant := a.grants[req.Table]
	var columns []string
	read := false
	switch req.Operation {
	case "findOne", "findMany", "count", "exists":
		read = true
		columns = grant.Select
	case "createOne":
		columns = grant.Insert
	case "updateOne", "updateMany":
		columns = grant.Update
	case "deleteOne", "deleteMany":
		columns = grant.Delete
	case "upsertOne":
		if len(grant.Insert) != 0 {
			columns = grant.Update
		}
	default:
		return nil, errors.New("unsupported repository operation")
	}
	if len(columns) == 0 {
		return nil, fmt.Errorf("repository %s is not granted on table %q", req.Operation, req.Table)
	}
	managed, ok := a.catalog.Lookup(req.Table)
	if !ok || (managed.ReadOnly && !read) {
		return nil, fmt.Errorf("collection %q is unavailable for %s", req.Table, req.Operation)
	}
	input := *managed.Input()
	input.Fields = make(map[string]repoinput.Field, len(columns))
	for _, name := range columns {
		field, ok := managed.Input().Fields[name]
		if !ok || field.Relation != nil {
			return nil, fmt.Errorf("unknown repository field %q", name)
		}
		input.Fields[name] = field
	}
	g := workflowGrant{collection: managed, input: input, columns: columns, insert: grant.Insert, returning: grant.Select}
	var value any
	var err error
	if read {
		value, err = g.read(ctx, tx, repoinput.Action(req.Operation), req)
	} else {
		value, err = a.workflowWrite(ctx, tx, g, req)
	}
	var pg interface{ SQLState() string }
	if errors.As(err, &pg) {
		return nil, fmt.Errorf("repository %s failed (SQLSTATE %s)", req.Operation, pg.SQLState())
	}
	return value, err
}

func (c compiler) repositoryProjection() (sqlsyntax.Fragment, error) {
	columns := make([]sqlsyntax.Fragment, 0, len(c.columns))
	for _, name := range c.columns {
		column, err := c.project(name)
		if err != nil {
			return sqlsyntax.Fragment{}, err
		}
		columns = append(columns, column)
	}
	return join(", ", columns...), nil
}

func (c compiler) repositoryInsert(table sqlsyntax.Fragment, fields map[string]json.RawMessage) (sqlsyntax.Fragment, error) {
	if len(fields) == 0 {
		return sqlsyntax.Fragment{}, errors.New("repository create requires values")
	}
	columns := make([]sqlsyntax.Fragment, 0, len(fields))
	values := make([]sqlsyntax.Fragment, 0, len(fields))
	for _, name := range slices.Sorted(maps.Keys(fields)) {
		column, err := c.column(name)
		if err != nil {
			return sqlsyntax.Fragment{}, err
		}
		value, err := c.fieldValue(name, fields[name])
		if err != nil {
			return sqlsyntax.Fragment{}, err
		}
		columns = append(columns, column)
		values = append(values, bind(value))
	}
	return join("", raw("INSERT INTO "), table, raw(" "), wrap(join(", ", columns...)), raw(" VALUES "), wrap(join(", ", values...))), nil
}

func (c compiler) repositoryAssignments(qualifier sqlsyntax.Fragment, values, increments map[string]json.RawMessage) (sqlsyntax.Fragment, error) {
	if len(values)+len(increments) == 0 {
		return sqlsyntax.Fragment{}, errors.New("repository update requires assignments")
	}
	parts := make([]sqlsyntax.Fragment, 0, len(values)+len(increments))
	for _, name := range slices.Sorted(maps.Keys(values)) {
		column, err := c.column(name)
		if err != nil {
			return sqlsyntax.Fragment{}, err
		}
		value, err := c.fieldValue(name, values[name])
		if err != nil {
			return sqlsyntax.Fragment{}, err
		}
		parts = append(parts, join(" = ", column, bind(value)))
	}
	for _, name := range slices.Sorted(maps.Keys(increments)) {
		column, err := c.column(name)
		if err != nil {
			return sqlsyntax.Fragment{}, err
		}
		if _, duplicate := values[name]; duplicate {
			return sqlsyntax.Fragment{}, fmt.Errorf("multiple assignments to repository field %q", name)
		}
		switch c.fields[name].Type {
		case "smallInt", "integer", "bigInt", "decimal", "number", "float", "double":
		default:
			return sqlsyntax.Fragment{}, fmt.Errorf("repository increment requires a numeric field: %q", name)
		}
		amount, err := repositoryNumber(increments[name])
		if err != nil {
			return sqlsyntax.Fragment{}, err
		}
		parts = append(parts, join("", column, raw(" = "), qualifier, column, raw(" + "), bind(amount)))
	}
	return join(", ", parts...), nil
}

func (c compiler) repositoryUpsert(table sqlsyntax.Fragment, managed *collection.Collection, insertColumns []string, req repositoryRequest) (sqlsyntax.Fragment, error) {
	var key []string
	for _, candidate := range managed.Unique {
		if len(candidate) != len(req.Filter) {
			continue
		}
		if slices.IndexFunc(candidate, func(name string) bool { return req.Filter[name] == nil }) == -1 {
			key = candidate
			break
		}
	}
	if len(key) == 0 {
		return sqlsyntax.Fragment{}, errors.New("repository upsert requires an exact unique-key filter")
	}
	conflict := make([]sqlsyntax.Fragment, 0, len(key))
	for _, name := range key {
		column, err := c.column(name)
		if err != nil {
			return sqlsyntax.Fragment{}, err
		}
		filter, err := c.fieldValue(name, req.Filter[name])
		if err != nil {
			return sqlsyntax.Fragment{}, err
		}
		create, err := c.fieldValue(name, req.Create[name])
		if err != nil || filter == nil || create != filter {
			return sqlsyntax.Fragment{}, fmt.Errorf("repository upsert create value must match filter field %q", name)
		}
		conflict = append(conflict, column)
	}
	writer := c
	writer.columns = insertColumns
	insert, err := writer.repositoryInsert(join("", table, raw(" AS repository_target")), req.Create)
	if err != nil {
		return sqlsyntax.Fragment{}, err
	}
	assignments, err := c.repositoryAssignments(raw("repository_target."), req.Update, req.Increments)
	if err != nil {
		return sqlsyntax.Fragment{}, err
	}
	return join("", insert, raw(" ON CONFLICT "), wrap(join(", ", conflict...)), raw(" DO UPDATE SET "), assignments), nil
}

func repositoryScalar(input json.RawMessage) (any, error) {
	if len(input) > 0 && (input[0] == '-' || input[0] >= '0' && input[0] <= '9') {
		return repositoryNumber(input)
	}
	return scalar(input)
}

func repositoryNumber(input json.RawMessage) (any, error) {
	if len(input) == 0 || (input[0] != '-' && (input[0] < '0' || input[0] > '9')) {
		return nil, errors.New("repository operation requires a finite number")
	}
	number := json.Number(input)
	if value, err := number.Int64(); err == nil {
		return value, nil
	}
	if value, err := number.Float64(); err == nil {
		return value, nil
	}
	return nil, errors.New("repository operation requires a finite number")
}
