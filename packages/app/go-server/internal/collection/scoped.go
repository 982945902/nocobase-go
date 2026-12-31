package collection

import (
	"context"
	"database/sql"
	"slices"

	"nocobase.local/server/internal/repoinput"
	"nocobase.local/server/internal/sqlsyntax"
)

// MutationScope contains normalized server-owned filters. The root filter
// checks the row after writing. A mutation's request filter scopes its lookup.
type MutationScope struct {
	Filter    repoinput.Object
	Relations map[string]MutationScope
}

// Result carries identity and version before any projection removes fields.
type Result struct {
	Data           any
	Identity       repoinput.Object
	Version        any
	CreatedTargets []CreatedTarget
}

type CreatedTarget struct {
	ClientKey  string         `json:"clientKey"`
	Collection string         `json:"collection"`
	Unique     UniqueSelector `json:"unique"`
}

// UniqueSelector is the wire representation of a created relation target's identity.
type UniqueSelector struct {
	Kind   string           `json:"kind"`
	Fields []string         `json:"fields"`
	Values repoinput.Object `json:"values"`
}

// Database is the connection backing the collection, used for atomic operation receipts.
func (c *Collection) Database() *sql.DB { return c.db }

// Stream visits a normalized FindMany request in page order. The visitor runs
// synchronously and can stop the underlying query by returning an error.
func (c *Collection) Stream(ctx context.Context, req repoinput.Request, visit func(repoinput.Object) error) error {
	if req.Action != repoinput.FindMany {
		return c.problem("INVALID_STREAM", "Only findMany can stream records.")
	}
	tx, err := c.db.BeginTx(ctx, txOptions(c.dialect, false))
	if err != nil {
		return c.storageError(err)
	}
	defer tx.Rollback()
	e := execution{ctx: ctx, tx: tx, dialect: c.dialect}
	s := e.source(c)
	where, err := e.filter(s, req.Filter)
	if err != nil {
		return c.storageError(err)
	}
	selection := asObject(req.Select["root"])
	query, fields, err := e.selectionQuery(s, s.from(), where, selection, req)
	if err != nil {
		return c.storageError(err)
	}
	var visitError error
	emit := func(row object) error {
		if err := e.project(c, row, selection); err != nil {
			return err
		}
		visitError = visit(row)
		return visitError
	}
	backward := req.Direction == "backward"
	// Reverse pagination needs page order, and nested queries on some drivers
	// need the parent row cursor to be closed before expanding relations.
	if backward || c.dialect != sqlsyntax.SQLite && len(asList(selection["includes"])) != 0 {
		rows, readErr := e.readRows(query, fields)
		if readErr != nil {
			return c.storageError(readErr)
		}
		if backward {
			slices.Reverse(rows)
		}
		for _, row := range rows {
			if err = emit(row); err != nil {
				break
			}
		}
	} else {
		err = e.scanRows(query, fields, emit)
	}
	if visitError != nil {
		return visitError
	}
	if err != nil {
		return c.storageError(err)
	}
	if err := tx.Commit(); err != nil {
		return c.storageError(err)
	}
	return nil
}

func identity(c *Collection, row object) object {
	_, values := uniqueIdentity(c, row)
	return values
}

func uniqueIdentity(c *Collection, row object) ([]string, object) {
	for _, key := range c.Unique {
		values := make(object, len(key))
		for _, name := range key {
			if row[name] != nil {
				values[name] = row[name]
			}
		}
		if len(values) != 0 && len(values) == len(key) {
			return key, values
		}
	}
	return nil, nil
}

func (e *execution) capture(c *Collection, row object) {
	e.result.Identity = identity(c, row)
	e.result.Version = row[c.OptimisticLock]
}

func (e *execution) recordTarget(c *Collection, row object, clientKey string) error {
	if clientKey == "" {
		return nil
	}
	fields, values := uniqueIdentity(c, row)
	if fields == nil {
		return c.problem("INVALID_UNIQUE_SELECTOR", "A created relation target requires a non-null unique key when using clientKey.")
	}
	e.result.CreatedTargets = append(e.result.CreatedTargets, CreatedTarget{clientKey, c.Name, UniqueSelector{"unique", fields, values}})
	return nil
}

func (e *execution) assertScope(c *Collection, row, scope object, code string) error {
	if scope == nil {
		return nil
	}
	s := e.source(c)
	key, err := identityPredicate(s, row)
	if err != nil {
		return err
	}
	filter, err := e.filter(s, scope)
	if err != nil {
		return err
	}
	matched, err := e.exists(s.from(), and(key, filter))
	if err != nil {
		return err
	}
	if !matched {
		return c.problem(code, "Record is outside the scope allowed by Policy.")
	}
	return nil
}
