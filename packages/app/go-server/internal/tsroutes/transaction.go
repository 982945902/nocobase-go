package tsroutes

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"nocobase.local/server/internal/concurrency"
	"nocobase.local/server/internal/script"
	"nocobase.local/server/internal/tsquery"
)

type transactionScope struct {
	waitingLocks  map[string]*lockWait
	leases        map[string]concurrency.Lease
	transactions  tsquery.Transactions
	notifications map[string]pendingNotification
}
type scopeKey struct{}
type borrowedKey struct{}
type scopedInstance struct{ script.Instance }

func (i scopedInstance) Invoke(ctx context.Context, data json.RawMessage) (out json.RawMessage, err error) {
	tx, _ := ctx.Value(borrowedKey{}).(*sql.Tx)
	scope := &transactionScope{transactions: tsquery.Transactions{Borrowed: tx}}
	defer func() {
		if releaseErr := scope.releaseLocks(); releaseErr != nil {
			err = errors.Join(err, releaseErr)
		}
	}()
	defer scope.transactions.Close()
	return i.Instance.Invoke(context.WithValue(ctx, scopeKey{}, scope), data)
}

func (s *serviceRuntime) transactionCall(ctx context.Context, method string, data json.RawMessage) (json.RawMessage, error) {
	scope, _ := ctx.Value(scopeKey{}).(*transactionScope)
	if scope == nil {
		return nil, errors.New("transaction requires a plugin invocation")
	}
	if s.options.Broker != nil && s.options.Broker.Service != nil {
		scope.transactions.OnBegin = s.options.Broker.Service.Track
		scope.transactions.OnFinish = s.options.Broker.Service.Finish
	}
	return scope.transactions.Call(ctx, s.options.Query, method, data)
}

// CallService invokes an exported service token in its owning provider's container.
// A caller-owned transaction is passed as the final argument and stays caller-owned.
func (p *Prepared) CallService(ctx context.Context, tx *sql.Tx, token, method string, args ...any) (json.RawMessage, error) {
	s := p.services
	if s == nil {
		return nil, errors.New("plugin has no service providers")
	}
	if !s.ready.Load() {
		return nil, errors.New("plugin services are not ready")
	}
	if tx != nil {
		if s.options.Query == nil {
			return nil, errors.New("plugin has no database grant")
		}
		ctx = context.WithValue(ctx, borrowedKey{}, tx)
	}
	if p.owner == ConcurrencyPlugin && token == "concurrencyServiceToken" && method == "selectDefault" {
		if len(args) != 1 {
			return nil, concurrency.ErrConfiguration
		}
		if err := concurrency.ValidateConfig(args[0], s.options.AppName); err != nil {
			return nil, err
		}
		args = []any{ConcurrencyConfig(nil, args[0])["concurrency"]}
	}
	if args == nil {
		args = []any{}
	}
	data, err := json.Marshal(map[string]any{"service": map[string]any{"token": token, "method": method, "args": args, "transactional": tx != nil}})
	if err != nil {
		return nil, err
	}
	instance, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	ctx, cancel := instance.requestContext(ctx)
	defer cancel()
	return invokeService(ctx, instance, data)
}
