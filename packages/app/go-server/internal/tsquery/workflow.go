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

type workflowGrant struct {
	collection *collection.Collection
	input      repoinput.Collection
	columns    []string
	insert     []string
	returning  []string
}

// NewWorkflow grants the listed managed collections to Workflow only.
func NewWorkflow(db *sql.DB, dialect sqlsyntax.Dialect, catalog *collection.Catalog, collections []string) *Adapter {
	a := New(db, dialect, catalog, nil)
	a.workflow = make(map[string]workflowGrant, len(collections))
	if catalog == nil {
		return a
	}
	for _, name := range collections {
		managed, ok := catalog.Lookup(name)
		if !ok {
			continue
		}
		input := *managed.Input()
		input.Fields = make(map[string]repoinput.Field, len(managed.Fields))
		for field := range managed.Fields {
			if value, ok := managed.Input().Fields[field]; ok && value.Relation == nil {
				input.Fields[field] = value
			}
		}
		columns := slices.Sorted(maps.Keys(input.Fields))
		a.workflow[name] = workflowGrant{collection: managed, input: input, columns: columns, insert: columns, returning: columns}
	}
	return a
}

type workflowRequest struct {
	Operation     string                     `json:"operation"`
	Table         string                     `json:"table"`
	InTransaction *bool                      `json:"inTransaction"`
	Filter        repoinput.Object           `json:"filter"`
	Sort          repoinput.Object           `json:"sort"`
	Select        repoinput.Object           `json:"select"`
	Limit         *int64                     `json:"limit"`
	Offset        *int64                     `json:"offset"`
	Values        map[string]json.RawMessage `json:"values"`
	Create        map[string]json.RawMessage `json:"create"`
	Update        map[string]json.RawMessage `json:"update"`
	Increments    map[string]json.RawMessage `json:"increments"`
}

// Workflow executes a direct workflow repository call against either the
// host's active transaction or the default connection.
func (a *Adapter) Workflow(ctx context.Context, tx *sql.Tx, payload json.RawMessage) (json.RawMessage, error) {
	if a == nil || a.db == nil || a.dialect != sqlsyntax.PostgreSQL {
		return nil, errors.New("workflow repository requires PostgreSQL")
	}
	var req workflowRequest
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	decoder.UseNumber()
	if err := decoder.Decode(&req); err != nil {
		return nil, fmt.Errorf("invalid workflow repository request: %w", err)
	}
	if decoder.Decode(new(json.RawMessage)) != io.EOF {
		return nil, errors.New("invalid workflow repository request: unexpected trailing data")
	}
	if req.InTransaction == nil {
		return nil, errors.New("workflow repository requires an inTransaction flag")
	}
	if !*req.InTransaction {
		tx = nil
	} else if tx == nil {
		return nil, errors.New("workflow repository requires an active transaction")
	}
	grant, ok := a.workflow[req.Table]
	if !ok || len(grant.columns) == 0 {
		return nil, fmt.Errorf("workflow repository is not granted on collection %q", req.Table)
	}
	var result any
	var err error
	switch action := repoinput.Action(req.Operation); action {
	case repoinput.FindOne, repoinput.FindMany, repoinput.Count, repoinput.Exists:
		result, err = grant.read(ctx, tx, action, req)
	case repoinput.CreateOne, repoinput.UpdateOne, repoinput.DeleteOne, "updateMany", "deleteMany", "upsertOne":
		if grant.collection.ReadOnly {
			return nil, fmt.Errorf("workflow collection %q is read-only", req.Table)
		}
		result, err = a.workflowWrite(ctx, tx, grant, req)
	default:
		return nil, errors.New("unsupported workflow repository operation")
	}
	if err != nil {
		var pg interface{ SQLState() string }
		if errors.As(err, &pg) {
			return nil, fmt.Errorf("workflow repository %s failed (SQLSTATE %s)", req.Operation, pg.SQLState())
		}
		return nil, err
	}
	return json.Marshal(result)
}

func (g workflowGrant) read(ctx context.Context, tx *sql.Tx, action repoinput.Action, req workflowRequest) (any, error) {
	if req.Values != nil || req.Create != nil || req.Update != nil || req.Increments != nil ||
		(action != repoinput.FindOne && action != repoinput.FindMany && (req.Sort != nil || req.Select != nil)) ||
		(action != repoinput.FindMany && (req.Limit != nil || req.Offset != nil)) {
		return nil, errors.New("unsupported workflow read options")
	}
	options := repoinput.Object{}
	if action == repoinput.FindOne || action == repoinput.FindMany {
		if req.Select == nil {
			req.Select = repoinput.Object{"kind": "select", "version": 1, "root": repoinput.Object{"kind": "selection"}}
		}
		if root := workflowObject(req.Select["root"]); root != nil {
			if _, ok := root["fields"]; !ok {
				root["fields"] = g.columns
			}
		}
		options["select"] = req.Select
	}
	if req.Filter != nil {
		options["filter"] = req.Filter
	}
	if req.Sort != nil {
		options["sort"] = req.Sort
	}
	if req.Limit != nil {
		options["limit"] = *req.Limit
	}
	if req.Offset != nil {
		options["offset"] = *req.Offset
	}
	input, err := repoinput.Normalize(action, options, &g.input, nil)
	if err != nil {
		return nil, err
	}
	if tx == nil {
		return g.collection.Execute(ctx, input)
	}
	result, err := g.collection.ExecuteTx(ctx, tx, input, collection.MutationScope{})
	return result.Data, err
}

func (a *Adapter) workflowWrite(ctx context.Context, tx *sql.Tx, g workflowGrant, req workflowRequest) (any, error) {
	statement, err := (compiler{dialect: a.dialect, columns: g.columns, fields: g.collection.Fields, workflow: true}).workflowMutation(g, req)
	if err != nil {
		return nil, err
	}
	text, args := a.dialect.Compile(statement)
	if len(args) > 999 {
		return nil, errors.New("too many workflow repository parameters")
	}
	execute := func(db executor) (any, error) {
		if req.Operation == "updateMany" && req.Select != nil {
			rows, err := readRows(ctx, db, text, args, g.collection.Fields)
			if err != nil {
				return nil, err
			}
			return map[string]any{"updatedCount": len(rows), "records": rows}, nil
		}
		if len(g.returning) == 0 && (req.Operation == "createOne" || req.Operation == "updateOne" || req.Operation == "upsertOne") {
			result, err := db.ExecContext(ctx, text, args...)
			if err != nil {
				return nil, err
			}
			count, err := result.RowsAffected()
			if err != nil {
				return nil, err
			}
			if count == 0 {
				return nil, errors.New("repository record was not found")
			}
			return map[string]any{"createdTargets": []any{}}, nil
		}
		return runWorkflowMutation(ctx, db, g.collection.Fields, req.Operation, text, args)
	}
	if tx == nil {
		return execute(a.db)
	}
	// Each write runs in its own savepoint, so a uniqueness violation caught
	// by a workflow does not leave the caller's transaction unusable.
	const savepoint = "nocobase_workflow_repository"
	if _, err := tx.ExecContext(ctx, "SAVEPOINT "+savepoint); err != nil {
		return nil, err
	}
	result, err := execute(tx)
	if err != nil {
		if _, rollbackErr := tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT "+savepoint); rollbackErr == nil {
			_, _ = tx.ExecContext(ctx, "RELEASE SAVEPOINT "+savepoint)
		}
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, "RELEASE SAVEPOINT "+savepoint); err != nil {
		return nil, err
	}
	return result, nil
}

func runWorkflowMutation(ctx context.Context, db executor, fields map[string]collection.Field, operation, text string, args []any) (any, error) {
	switch operation {
	case "updateMany", "deleteMany", "deleteOne":
		result, err := db.ExecContext(ctx, text, args...)
		if err != nil {
			return nil, err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return nil, err
		}
		switch operation {
		case "updateMany":
			return map[string]int64{"updatedCount": count}, nil
		case "deleteOne":
			if count == 0 {
				return nil, errors.New("workflow repository record was not found")
			}
			return map[string]bool{"deleted": true}, nil
		default:
			return map[string]int64{"deletedCount": count}, nil
		}
	}
	rows, err := readRows(ctx, db, text, args, fields)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, errors.New("workflow repository record was not found")
	}
	row := rows[0]
	for name, value := range row {
		if value == nil {
			continue
		}
		switch fields[name].Type {
		case "json":
			if text, ok := value.(string); ok {
				row[name] = json.RawMessage(text)
			}
		case "bigInt", "decimal":
			row[name] = fmt.Sprint(value)
		}
	}
	return map[string]any{"record": row, "createdTargets": []any{}}, nil
}

func (c compiler) workflowMutation(g workflowGrant, req workflowRequest) (sqlsyntax.Fragment, error) {
	if req.Sort != nil || (req.Select != nil && req.Operation != "updateMany") || req.Limit != nil || req.Offset != nil ||
		(req.Operation != "upsertOne" && (req.Create != nil || req.Update != nil)) {
		return sqlsyntax.Fragment{}, errors.New("unsupported workflow mutation options")
	}
	table := g.collection.TableIdentifier()
	var statement sqlsyntax.Fragment
	var err error
	switch req.Operation {
	case "createOne":
		if req.Filter != nil || req.Increments != nil {
			return sqlsyntax.Fragment{}, errors.New("workflow createOne only supports values")
		}
		statement, err = c.repositoryInsert(table, req.Values)
	case "upsertOne":
		if req.Values != nil {
			return sqlsyntax.Fragment{}, errors.New("workflow upsertOne only supports filter, create and update")
		}
		filter := make(map[string]json.RawMessage, len(req.Filter))
		for name, value := range req.Filter {
			var err error
			filter[name], err = json.Marshal(value)
			if err != nil {
				return sqlsyntax.Fragment{}, err
			}
		}
		statement, err = c.repositoryUpsert(table, g.collection, g.insert, repositoryRequest{
			Filter: filter, Create: req.Create, Update: req.Update, Increments: req.Increments,
		})
	default:
		filter, err := repoinput.NormalizeFilter(req.Filter, &g.input, nil)
		if err != nil {
			return sqlsyntax.Fragment{}, err
		}
		where, err := c.workflowPredicate(workflowObject(filter["root"]))
		if err != nil {
			return sqlsyntax.Fragment{}, err
		}
		where = join("", raw(" WHERE "), where)
		if req.Operation == "updateOne" || req.Operation == "deleteOne" {
			// A scalar subquery prevents a partial write if multiple rows match.
			where = join("", raw(" WHERE (tableoid, ctid) = (SELECT tableoid, ctid FROM "), table, where, raw(" LIMIT 2 FOR UPDATE)"))
		}
		if req.Operation == "deleteOne" || req.Operation == "deleteMany" {
			if req.Values != nil || req.Increments != nil {
				return sqlsyntax.Fragment{}, errors.New("workflow delete only supports a filter")
			}
			return join("", raw("DELETE FROM "), table, where), nil
		}
		assignments, err := c.repositoryAssignments(raw(""), req.Values, req.Increments)
		if err != nil {
			return sqlsyntax.Fragment{}, err
		}
		statement = join("", raw("UPDATE "), table, raw(" SET "), assignments, where)
		if req.Operation == "updateMany" {
			if req.Select == nil {
				return statement, nil
			}
			root := workflowObject(req.Select["root"])
			fields, _ := root["fields"].([]any)
			includes, ok := root["includes"].([]any)
			if req.Select["kind"] != "select" || req.Select["version"] != json.Number("1") || root["kind"] != "selection" || len(fields) == 0 || root["includes"] != nil && (!ok || len(includes) != 0) {
				return sqlsyntax.Fragment{}, errors.New("expected scalar update projection")
			}
			selected := make([]string, 0, len(fields))
			for _, field := range fields {
				name, ok := field.(string)
				if !ok || !slices.Contains(g.returning, name) || slices.Contains(selected, name) {
					return sqlsyntax.Fragment{}, errors.New("invalid or unauthorized update projection")
				}
				selected = append(selected, name)
			}
			g.returning = selected
		}
	}
	if err != nil || len(g.returning) == 0 {
		return statement, err
	}
	c.columns = g.returning
	projection, err := c.repositoryProjection()
	return join("", statement, raw(" RETURNING "), projection), err
}

func workflowObject(value any) repoinput.Object {
	object, _ := value.(repoinput.Object)
	return object
}

// workflowPredicate compiles the scalar subset used by workflow mutations.
// The normalizer has already verified field types and barred relation paths.
func (c compiler) workflowPredicate(node repoinput.Object) (sqlsyntax.Fragment, error) {
	if node["kind"] == "group" {
		items, _ := node["items"].([]any)
		if len(items) == 0 {
			return sqlsyntax.Fragment{}, errors.New("workflow mutation requires a nonempty predicate")
		}
		parts := make([]sqlsyntax.Fragment, 0, len(items))
		for _, item := range items {
			part, err := c.workflowPredicate(workflowObject(item))
			if err != nil {
				return sqlsyntax.Fragment{}, err
			}
			parts = append(parts, part)
		}
		logic := " AND "
		if node["logic"] == "or" {
			logic = " OR "
		}
		return wrap(join(logic, parts...)), nil
	}
	path, _ := node["path"].([]string)
	if node["kind"] != "condition" || len(path) != 1 || node["mode"] == "insensitive" {
		return sqlsyntax.Fragment{}, errors.New("unsupported workflow mutation predicate")
	}
	column, err := c.column(path[0])
	if err != nil {
		return sqlsyntax.Fragment{}, err
	}
	value := node["value"]
	var comparison string
	switch node["operator"] {
	case "$empty", "$eq":
		if value == nil {
			return join("", column, raw(" IS NULL")), nil
		}
		comparison = " = "
	case "$notEmpty":
		return join("", column, raw(" IS NOT NULL")), nil
	case "$isTruly", "$isFalsy":
		return join(" = ", column, bind(node["operator"] == "$isTruly")), nil
	case "$lt", "$dateBefore":
		comparison = " < "
	case "$gt", "$dateAfter":
		comparison = " > "
	case "$lte", "$dateNotAfter":
		comparison = " <= "
	case "$gte", "$dateNotBefore":
		comparison = " >= "
	default:
		return sqlsyntax.Fragment{}, errors.New("unsupported workflow mutation comparison")
	}
	if value == nil {
		return sqlsyntax.Fragment{}, errors.New("workflow ordered comparison requires a value")
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return sqlsyntax.Fragment{}, err
	}
	param, err := c.fieldValue(path[0], encoded)
	if err != nil {
		return sqlsyntax.Fragment{}, err
	}
	return join(comparison, column, bind(param)), nil
}
