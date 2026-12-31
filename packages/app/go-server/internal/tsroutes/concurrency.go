package tsroutes

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"maps"
	"sync"
	"time"

	"nocobase.local/server/internal/concurrency"
	"nocobase.local/server/internal/script"
)

const ConcurrencyPlugin = "@nocobase/app-plugin-concurrency"

// The stock provider selects and owns backend instances. Consumers receive
// opaque manager IDs and can release only leases held by their own invocation.
type ConcurrencyBinding struct {
	Backends map[string]concurrency.Implementation
	provider *serviceRuntime
}

type lockWait struct {
	canceled bool
	lease    string
}

type lockInstances struct{ instances sync.Map }

func (m *lockInstances) close(ctx context.Context) error {
	var err error
	m.instances.Range(func(key, value any) bool {
		m.instances.Delete(key)
		err = errors.Join(err, value.(concurrency.Instance).Shutdown(ctx))
		return true
	})
	return err
}

func (s *transactionScope) releaseLocks() error {
	var err error
	for _, lease := range s.leases {
		err = errors.Join(err, lease.Release())
	}
	return err
}

func (g *providerGeneration) concurrencyCall(ctx context.Context, method string, data json.RawMessage) (json.RawMessage, error) {
	b := g.runtime.options.Concurrency
	if b == nil || b.provider == nil {
		return nil, errors.New("concurrency provider unavailable")
	}
	if g.runtime == b.provider {
		switch method {
		case "concurrency.start":
			var request struct {
				Key, Adapter, Namespace string
				TTL                     int64
			}
			if json.Unmarshal(data, &request) != nil || request.Namespace == "" || request.TTL < 0 || request.TTL > 2147483647 {
				return nil, concurrency.ErrConfiguration
			}
			impl, ok := b.Backends[request.Adapter]
			if !ok {
				return nil, concurrency.ErrConfiguration
			}
			entry := concurrency.BackendConfig{Key: request.Key, Adapter: request.Adapter, Namespace: request.Namespace, TTL: time.Duration(request.TTL) * time.Millisecond}
			if err := impl.Validate(entry); err != nil {
				return nil, err
			}
			instance, err := impl.Create(entry)
			if err != nil {
				return nil, err
			}
			if err = instance.Start(ctx); err != nil {
				return nil, errors.Join(err, instance.Shutdown(context.WithoutCancel(ctx)))
			}
			id := rand.Text()
			g.locks.instances.Store(id, instance)
			return json.Marshal(id)
		case "concurrency.stop":
			var request struct{ ID string }
			if err := json.Unmarshal(data, &request); err != nil {
				return nil, err
			}
			if i, ok := g.locks.instances.Load(request.ID); ok {
				if err := i.(concurrency.Instance).Shutdown(ctx); err != nil {
					return nil, err
				}
				g.locks.instances.Delete(request.ID)
			}
			return json.RawMessage("null"), nil
		default:
			return nil, concurrency.ErrConfiguration
		}
	}
	provider, err := b.provider.acquire(ctx)
	if err != nil {
		return nil, err
	}
	if method == "concurrency.select" {
		input, err := json.Marshal(struct {
			Selection json.RawMessage `json:"concurrency"`
		}{data})
		if err != nil {
			return nil, err
		}
		ctx, cancel := provider.requestContext(ctx)
		defer cancel()
		return invokeService(ctx, provider, input)
	}
	scope, _ := ctx.Value(scopeKey{}).(*transactionScope)
	if scope == nil {
		return nil, errors.New("locks require a plugin invocation")
	}
	switch method {
	case "concurrency.acquire":
		var request struct {
			ID, Name, Ticket string
			TTL              int64
			Timeout          *int64
		}
		if json.Unmarshal(data, &request) != nil || request.TTL < 0 || request.TTL > 2147483647 || request.Timeout != nil && (*request.Timeout < 0 || *request.Timeout > 2147483647) {
			return nil, concurrency.ErrConfiguration
		}
		value, ok := provider.locks.instances.Load(request.ID)
		if !ok {
			return nil, concurrency.ErrAbort
		}
		lock, err := value.(concurrency.Instance).Manager().CreateLock(request.Name, concurrency.LockOptions{TTL: time.Duration(request.TTL) * time.Millisecond})
		if err != nil {
			return nil, err
		}
		acquire := func(ctx context.Context) (string, error) {
			var lease concurrency.Lease
			var err error
			if request.Timeout == nil {
				lease, err = lock.Lock(ctx)
			} else {
				lease, err = lock.TryLock(ctx, time.Duration(*request.Timeout)*time.Millisecond)
			}
			if err != nil || lease == nil {
				return "", err
			}
			if scope.leases == nil {
				scope.leases = make(map[string]concurrency.Lease)
			}
			id := rand.Text()
			scope.leases[id] = lease
			return id, nil
		}
		if request.Ticket == "" || script.IsCallback(ctx) {
			id, err := acquire(ctx)
			if err != nil {
				return nil, err
			}
			return json.Marshal(id)
		}
		if scope.waitingLocks == nil {
			scope.waitingLocks = make(map[string]*lockWait)
		}
		if scope.waitingLocks[request.Ticket] != nil {
			return nil, concurrency.ErrConfiguration
		}
		waiting := &lockWait{}
		result, err := script.Await(ctx, func(wait context.Context) error {
			if waiting.canceled {
				return concurrency.ErrAbort
			}
			var err error
			waiting.lease, err = acquire(wait)
			return err
		})
		if err == nil {
			scope.waitingLocks[request.Ticket] = waiting
		}
		return result, err
	case "concurrency.cancel", "concurrency.result":
		var request struct{ Ticket string }
		if err := json.Unmarshal(data, &request); err != nil {
			return nil, err
		}
		waiting := scope.waitingLocks[request.Ticket]
		if waiting == nil {
			return nil, concurrency.ErrAbort
		}
		if method == "concurrency.cancel" {
			waiting.canceled = true
			return json.RawMessage("null"), nil
		}
		delete(scope.waitingLocks, request.Ticket)
		return json.Marshal(waiting.lease)
	case "concurrency.release":
		var request struct{ Lease string }
		if err := json.Unmarshal(data, &request); err != nil {
			return nil, err
		}
		lease := scope.leases[request.Lease]
		if lease == nil {
			return nil, concurrency.ErrRelease
		}
		if err := lease.Release(); err != nil {
			return nil, err
		}
		delete(scope.leases, request.Lease)
		return json.RawMessage("null"), nil
	}
	return nil, concurrency.ErrConfiguration
}

// Database connections stay in the host, including when the provider is inspected.
func ConcurrencyConfig(settings map[string]any, value any) map[string]any {
	out := maps.Clone(settings)
	if out == nil {
		out = make(map[string]any)
	}
	delete(out, "concurrency")
	if value == nil {
		return out
	}
	section, ok := value.(map[string]any)
	if !ok {
		out["concurrency"] = value
		return out
	}
	section = maps.Clone(section)
	out["concurrency"] = section
	if backends, ok := section["backends"].(map[string]any); ok {
		entries := maps.Clone(backends)
		section["backends"] = entries
		for key, v := range entries {
			if entry, ok := v.(map[string]any); ok && entry["adapter"] != "mutex" {
				clean := maps.Clone(entry)
				delete(clean, "connection")
				entries[key] = clean
			}
		}
	}
	return out
}
