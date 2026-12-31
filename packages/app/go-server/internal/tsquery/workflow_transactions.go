package tsquery

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
)

// Transactions owns the roots opened by one invocation, never the caller's transaction.
// Promise.all can interleave roots, but each root has its own savepoint stack.
type Transactions struct {
	Borrowed *sql.Tx
	OnBegin  func(*sql.Tx)
	OnFinish func(*sql.Tx, bool)
	roots    map[string]*transaction
}

type transaction struct {
	tx    *sql.Tx
	depth int
}

func (w *Transactions) Close() {
	for _, root := range w.roots {
		root.tx.Rollback()
		if w.OnFinish != nil {
			w.OnFinish(root.tx, false)
		}
	}
	w.roots = nil
	w.Borrowed = nil
}

func (w *Transactions) Lookup(id string) *sql.Tx {
	if id == "" {
		return w.Borrowed
	}
	if root := w.roots[id]; root != nil {
		return root.tx
	}
	return nil
}

func (w *Transactions) Call(ctx context.Context, adapter *Adapter, method string, payload json.RawMessage) (json.RawMessage, error) {
	if method == "workflow.begin" || method == "tsquery.begin" {
		tx, err := adapter.Begin(ctx)
		if err != nil {
			return nil, err
		}
		if w.roots == nil {
			w.roots = make(map[string]*transaction)
		}
		id := uuid.NewString()
		w.roots[id] = &transaction{tx: tx}
		if w.OnBegin != nil {
			w.OnBegin(tx)
		}
		return json.Marshal(id)
	}
	var request struct {
		Transaction *string
		Input       json.RawMessage
	}
	if err := json.Unmarshal(payload, &request); err != nil {
		return nil, err
	}
	if request.Transaction == nil {
		switch method {
		case "workflow.repository":
			return adapter.Workflow(ctx, nil, request.Input)
		case "tsquery.repository":
			return adapter.rootRepository(ctx, request.Input)
		}
		return nil, errors.New("missing transaction handle")
	}
	id := *request.Transaction
	tx := w.Lookup(id)
	if tx == nil {
		return nil, errors.New("database transaction is no longer active")
	}
	var value any
	var err error
	switch method {
	case "workflow.repository":
		return adapter.Workflow(ctx, tx, request.Input)
	case "tsquery.transactionQuery":
		value, err = adapter.ExecuteTx(ctx, tx, request.Input)
	case "tsquery.repository":
		value, err = adapter.Repository(ctx, tx, request.Input)
	default:
		if id == "" {
			return nil, errors.New("cannot finish a caller-owned transaction")
		}
		return json.RawMessage(`null`), w.finish(ctx, id, method)
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(value)
}

func (w *Transactions) finish(ctx context.Context, id, method string) error {
	root := w.roots[id]
	switch method {
	case "workflow.commit", "tsquery.commit":
		if root.depth != 0 {
			return errors.New("cannot commit with open savepoints")
		}
		delete(w.roots, id)
		err := root.tx.Commit()
		if w.OnFinish != nil {
			w.OnFinish(root.tx, err == nil)
		}
		return err
	case "workflow.abort", "tsquery.rollback":
		delete(w.roots, id)
		err := root.tx.Rollback()
		if w.OnFinish != nil {
			w.OnFinish(root.tx, false)
		}
		return err
	case "workflow.savepoint", "tsquery.savepoint", "workflow.release", "tsquery.release", "workflow.rollback", "tsquery.rollbackSavepoint":
		return root.savepoint(ctx, method)
	default:
		return errors.New("unsupported transaction method")
	}
}

func (s *transaction) savepoint(ctx context.Context, method string) error {
	tx := s.tx
	if method == "workflow.savepoint" || method == "tsquery.savepoint" {
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("SAVEPOINT workflow_%d", s.depth+1)); err != nil {
			return err
		}
		s.depth++
		return nil
	}
	if s.depth == 0 {
		return errors.New("no active savepoint")
	}
	name := fmt.Sprintf("workflow_%d", s.depth)
	if method == "workflow.rollback" || method == "tsquery.rollbackSavepoint" {
		if _, err := tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT "+name); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, "RELEASE SAVEPOINT "+name); err != nil {
		return err
	}
	s.depth--
	return nil
}
