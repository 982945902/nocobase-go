// Package tsquery exposes a structured SQL subset to TypeScript providers.
package tsquery

import (
	"bytes"
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"nocobase.local/server/internal/collection"
	"nocobase.local/server/internal/sqlsyntax"
)

// Module implements the runtime subset of @nocobase/db.
//
//go:embed module.js
var Module string

// Grant lists the columns usable by each operation. A missing or empty list
// denies that operation. For delete the list governs the predicate columns.
type Grant struct {
	Select []string
	Insert []string
	Update []string
	Delete []string
}

// Grants explicitly authorizes logical table names on the default connection.
type Grants map[string]Grant

type Adapter struct {
	db        *sql.DB
	dialect   sqlsyntax.Dialect
	grants    Grants
	catalog   *collection.Catalog
	workflow  map[string]workflowGrant
	scheduler *schedulerAccess
}

type datasetClearKey struct{}

var datasetClearPermission = new(bool)

// AllowDatasetClear authorizes predicate-free structured deletes for a trusted
// dataset operation. Each delete still needs an active transaction and a grant.
func AllowDatasetClear(ctx context.Context) context.Context {
	return context.WithValue(ctx, datasetClearKey{}, datasetClearPermission)
}

// New copies the grants and borrows the application's database connection.
func New(db *sql.DB, dialect sqlsyntax.Dialect, catalog *collection.Catalog, grants Grants) *Adapter {
	snapshot := make(Grants, len(grants))
	for table, grant := range grants {
		snapshot[table] = Grant{
			Select: slices.Clone(grant.Select), Insert: slices.Clone(grant.Insert),
			Update: slices.Clone(grant.Update), Delete: slices.Clone(grant.Delete),
		}
	}
	return &Adapter{db: db, dialect: dialect, grants: snapshot, catalog: catalog}
}

type request struct {
	Operation    string                     `json:"operation"`
	Table        string                     `json:"table"`
	AllowAllRows bool                       `json:"allowAllRows"`
	Columns      []string                   `json:"columns"`
	All          bool                       `json:"all"`
	Count        string                     `json:"count"`
	Group        []string                   `json:"group"`
	Where        []condition                `json:"where"`
	Having       *condition                 `json:"having"`
	Join         *queryJoin                 `json:"join"`
	AllFrom      *string                    `json:"allFrom"`
	Order        []order                    `json:"order"`
	Limit        *int64                     `json:"limit"`
	Offset       *int64                     `json:"offset"`
	Values       map[string]json.RawMessage `json:"values"`
}

type condition struct {
	Column   string          `json:"column"`
	Operator string          `json:"operator"`
	Value    json.RawMessage `json:"value"`
	Or       []condition     `json:"or"`
	And      []condition     `json:"and"`
	Not      *condition      `json:"not"`
	Ref      string          `json:"ref"`
	Count    bool            `json:"count"`
}

type queryJoin struct {
	Table string `json:"table"`
	Left  string `json:"left"`
	Right string `json:"right"`
}

type order struct {
	Column    string `json:"column"`
	Direction string `json:"direction"`
}

// Execute handles the tsquery.execute host method. All values are bound after
// the operation, predicates, ordering and columns pass authorization.
func (a *Adapter) Execute(ctx context.Context, payload json.RawMessage) (any, error) {
	if a == nil || a.db == nil {
		return nil, errors.New("database queries are unavailable")
	}
	return a.execute(ctx, a.db, payload)
}

func (a *Adapter) ExecuteTx(ctx context.Context, tx *sql.Tx, payload json.RawMessage) (any, error) {
	if tx == nil || a == nil || a.dialect != sqlsyntax.PostgreSQL {
		return nil, errors.New("structured query requires an active PostgreSQL transaction")
	}
	return a.execute(ctx, tx, payload)
}

type executor interface {
	rowQuerier
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func (a *Adapter) execute(ctx context.Context, db executor, payload json.RawMessage) (any, error) {
	var req request
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		return nil, fmt.Errorf("invalid structured query: %w", err)
	}
	if decoder.Decode(new(json.RawMessage)) != io.EOF {
		return nil, errors.New("invalid structured query: unexpected trailing data")
	}
	if req.AllowAllRows {
		if req.Operation != "delete" || a.scheduler != nil || a.workflow != nil {
			return nil, errors.New("allowAllRows only supports ordinary structured deletes")
		}
		permission, _ := ctx.Value(datasetClearKey{}).(*bool)
		tx, _ := db.(*sql.Tx)
		if permission != datasetClearPermission || tx == nil {
			return nil, errors.New("allowAllRows requires a dataset clear scope and an active transaction")
		}
		// Reject even empty or null options. The clear form accepts only its target and opt-in.
		var clear struct {
			Operation    string `json:"operation"`
			Table        string `json:"table"`
			AllowAllRows bool   `json:"allowAllRows"`
		}
		decoder := json.NewDecoder(bytes.NewReader(payload))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&clear); err != nil {
			return nil, fmt.Errorf("invalid allowAllRows options: %w", err)
		}
	}
	if a.scheduler != nil {
		return a.executeScheduler(ctx, db, req)
	}
	statement, err := a.statement(req)
	if err != nil {
		return nil, err
	}
	text, args := a.dialect.Compile(statement)
	if len(args) > 999 {
		return nil, errors.New("too many structured query parameters")
	}
	if req.Operation == "select" {
		managed, _ := a.catalog.Lookup(req.Table)
		return readRows(ctx, db, text, args, managed.Fields)
	}
	result, err := db.ExecContext(ctx, text, args...)
	if err != nil {
		return nil, fmt.Errorf("execute structured mutation: %w", err)
	}
	return mutationResult(req.Operation, result)
}

func mutationResult(operation string, result sql.Result) (any, error) {
	count, err := result.RowsAffected()
	if err != nil {
		return nil, err
	}
	switch operation {
	case "insert":
		return map[string]any{"insertedCount": count, "rows": []any{}}, nil
	case "update":
		return map[string]int64{"updatedCount": count}, nil
	default:
		return map[string]int64{"deletedCount": count}, nil
	}
}

type rowQuerier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func readRows(ctx context.Context, db rowQuerier, text string, args []any, fields map[string]collection.Field) ([]map[string]any, error) {
	rows, err := db.QueryContext(ctx, text, args...)
	if err != nil {
		return nil, fmt.Errorf("execute structured select: %w", err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	values := make([]any, len(columns))
	dest := make([]any, len(columns))
	for i := range values {
		dest[i] = &values[i]
	}
	result := make([]map[string]any, 0)
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		row := make(map[string]any, len(columns))
		for i, name := range columns {
			switch value := values[i].(type) {
			case []byte:
				if fields[name].Type == "blob" {
					row[name] = value
					continue
				}
				if fields[name].Type == "json" {
					row[name] = json.RawMessage(value)
				} else {
					row[name] = string(value)
				}
			case time.Time:
				row[name] = value.UTC().Format(time.RFC3339Nano)
			default:
				row[name] = value
			}
		}
		result = append(result, row)
	}
	return result, rows.Err()
}
