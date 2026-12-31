package messagebroker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"nocobase.local/server/internal/realtime"
)

// Realtime creates a broker for a single service. Each instance fans out events
// and controls from its own cursor, starting at the current end of the stream.
func (b *Broker) Realtime(namespace string) *RealtimeAdapter {
	return &RealtimeAdapter{broker: b, namespace: namespace, wake: make(chan struct{}, 1)}
}

// RealtimeAdapter adapts the database stream to the typed realtime broker APIs.
type RealtimeAdapter struct {
	broker    *Broker
	namespace string
	wake      chan struct{}

	mu     sync.Mutex
	runCtx context.Context
	cancel context.CancelFunc
	done   chan struct{}
	closed bool
}

var (
	_ realtime.Broker        = (*RealtimeAdapter)(nil)
	_ realtime.ControlBroker = (*RealtimeAdapter)(nil)
)

func (a *RealtimeAdapter) Setup(ctx context.Context, receive func(realtime.BrokerEvent) error, callbacks realtime.BrokerCallbacks) error {
	if a.namespace == "" || receive == nil {
		return errors.New("realtime database broker requires a namespace and receiver")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	a.mu.Lock()
	if a.closed || a.runCtx != nil && a.runCtx.Err() != nil {
		a.mu.Unlock()
		return errors.New("realtime database broker is closed")
	}
	if a.done != nil {
		a.mu.Unlock()
		return nil
	}
	var cursor int64
	err := a.broker.db.QueryRowContext(ctx, `SELECT COALESCE(MAX("id"), 0) FROM "message_broker_sqlite_messages"
		WHERE "stream" = ? AND "kind" IN (?, ?)`, a.namespace, realtimeEvent, realtimeControl).Scan(&cursor)
	if err != nil {
		a.mu.Unlock()
		return err
	}
	a.runCtx, a.cancel = context.WithCancel(ctx)
	a.done = make(chan struct{})
	started := make(chan struct{})
	go a.run(a.runCtx, a.done, started, cursor, receive, callbacks)
	a.mu.Unlock()
	return await(ctx, started)
}

func (a *RealtimeAdapter) Publish(ctx context.Context, event realtime.BrokerEvent) error {
	if event.Namespace != a.namespace {
		return errors.New("realtime event namespace does not match its broker")
	}
	return a.publish(ctx, realtimeEvent, event)
}

func (a *RealtimeAdapter) PublishControl(ctx context.Context, control realtime.BrokerControl) error {
	if control.Namespace != a.namespace {
		return errors.New("realtime control namespace does not match its broker")
	}
	return a.publish(ctx, realtimeControl, control)
}

func (a *RealtimeAdapter) publish(ctx context.Context, kind int, value any) error {
	a.mu.Lock()
	ready := !a.closed && a.runCtx != nil && a.runCtx.Err() == nil
	a.mu.Unlock()
	if !ready {
		return errors.New("realtime database broker is not ready")
	}
	expiresAt := time.Now().Add(realtimeRetention).UnixMilli()
	if err := a.broker.publish(ctx, a.namespace, kind, value, &expiresAt); err != nil {
		return err
	}
	signal(a.wake)
	return nil
}

func (a *RealtimeAdapter) Shutdown(ctx context.Context) error {
	a.mu.Lock()
	a.closed = true
	done := a.done
	if a.cancel != nil {
		a.cancel()
	}
	a.mu.Unlock()
	return await(ctx, done)
}

type frame struct {
	id   int64
	kind int
	body []byte
}

func (a *RealtimeAdapter) run(ctx context.Context, done, started chan<- struct{}, cursor int64, receive func(realtime.BrokerEvent) error, callbacks realtime.BrokerCallbacks) {
	defer close(done)
	state := func(value realtime.BrokerState) {
		if callbacks.OnStateChange != nil {
			callbacks.OnStateChange(value)
		}
	}
	state(realtime.BrokerReady)
	close(started)
	defer state(realtime.BrokerClosed)
	ticker := time.NewTicker(a.broker.options.RealtimePollInterval)
	defer ticker.Stop()
	recovering := false
	for ctx.Err() == nil {
		frames, err := a.readFrames(ctx, cursor)
		if err == nil {
			for _, frame := range frames {
				if ctx.Err() != nil {
					return
				}
				if err = a.receive(frame, receive, callbacks.OnControl); err != nil {
					break
				}
				cursor = frame.id
			}
		}
		if ctx.Err() != nil {
			return
		}
		if err != nil && !recovering {
			recovering = true
			state(realtime.BrokerRecovering)
			a.broker.report(fmt.Errorf("realtime database broker delivery: %w", err))
		} else if err == nil {
			if recovering {
				recovering = false
				state(realtime.BrokerReady)
				if callbacks.OnRecovery != nil {
					callbacks.OnRecovery()
				}
			}
			if len(frames) == relayBatchSize {
				continue
			}
		}
		select {
		case <-ctx.Done():
		case <-a.wake:
		case <-ticker.C:
		}
	}
}

func (a *RealtimeAdapter) readFrames(ctx context.Context, cursor int64) ([]frame, error) {
	rows, err := a.broker.db.QueryContext(ctx, `SELECT "id", "kind", "body" FROM "message_broker_sqlite_messages"
		WHERE "stream" = ? AND "id" > ? AND "kind" IN (?, ?) ORDER BY "id"`+a.broker.limitBatch(),
		a.namespace, cursor, realtimeEvent, realtimeControl, relayBatchSize)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var frames []frame
	for rows.Next() {
		var f frame
		if err := rows.Scan(&f.id, &f.kind, &f.body); err != nil {
			return nil, err
		}
		frames = append(frames, f)
	}
	return frames, rows.Err()
}

func (a *RealtimeAdapter) receive(frame frame, receive func(realtime.BrokerEvent) error, control func(realtime.BrokerControl)) error {
	if frame.kind == realtimeEvent {
		var event realtime.BrokerEvent
		if err := json.Unmarshal(frame.body, &event); err != nil {
			a.broker.report(fmt.Errorf("decode realtime event %d: %w", frame.id, err))
			return nil
		}
		return receive(event)
	}
	if control != nil {
		var event realtime.BrokerControl
		if err := json.Unmarshal(frame.body, &event); err != nil {
			a.broker.report(fmt.Errorf("decode realtime control %d: %w", frame.id, err))
			return nil
		}
		control(event)
	}
	return nil
}
