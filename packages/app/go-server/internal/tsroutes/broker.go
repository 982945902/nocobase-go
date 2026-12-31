package tsroutes

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"nocobase.local/server/internal/messagebroker"
	"nocobase.local/server/internal/script"
)

const BrokerPlugin = "@nocobase/app-plugin-message-broker"

type pluginStore struct{ runtime *serviceRuntime }

func (p pluginStore) Enqueue(ctx context.Context, tx *sql.Tx, publisher string, message messagebroker.Message, tracked bool) (string, error) {
	id, err := p.runtime.options.Broker.Service.GenerateID()
	if err != nil {
		return "", err
	}
	var ticket string
	err = p.runtime.invokeJSON(context.WithValue(ctx, borrowedKey{}, tx), map[string]any{"brokerStore": map[string]any{"tracked": tracked, "id": strconv.FormatInt(id, 10), "publisher": publisher, "message": message}}, &ticket)
	return ticket, err
}

func (p pluginStore) Claim(ctx context.Context, tx *sql.Tx, subscription, messageID string) (bool, error) {
	// Wait outside the VM: a competing consumer may need that VM again before it commits.
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext($1),hashtext($2))`, subscription, messageID); err != nil {
		return false, err
	}
	var claimed bool
	err := p.runtime.invokeJSON(context.WithValue(ctx, borrowedKey{}, tx), map[string]any{"brokerStore": map[string]any{"subscription": subscription, "messageId": messageID}}, &claimed)
	return claimed, err
}

func (p pluginStore) Finish(ctx context.Context, ids []string, committed bool) error {
	var result json.RawMessage
	return p.runtime.invokeJSON(ctx, map[string]any{"brokerStore": map[string]any{"finish": ids, "committed": committed}}, &result)
}

func (b *BrokerBinding) publishEncoded(ctx context.Context, payload json.RawMessage) (json.RawMessage, error) {
	var in struct {
		Name    string
		Message messagebroker.Message
	}
	if err := json.Unmarshal(payload, &in); err != nil {
		return nil, err
	}
	id, err := b.Service.Publish(ctx, in.Name, in.Message)
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]string{"messageId": id})
}

type BrokerBinding struct {
	Service       *messagebroker.Broker
	Publishers    map[string]bool
	Subscriptions map[string]Subscription
}

type Subscription struct {
	Topic       string
	MaxAttempts int
	RetryDelay  time.Duration
	Concurrency int
	Ordered     bool
}

type brokerConsumers struct {
	service  *messagebroker.Broker
	bindings map[string]Subscription
	closing  chan struct{}
	done     chan struct{}
	cancel   context.CancelFunc
}

func (c *brokerConsumers) bind(b *BrokerBinding, names []string) error {
	if b == nil {
		return errors.New("broker subscriptions require an application grant")
	}
	c.service = b.Service
	c.bindings = make(map[string]Subscription, len(names))
	for _, name := range names {
		binding, ok := b.Subscriptions[name]
		if !ok || binding.Topic == "" || binding.MaxAttempts <= 0 || binding.RetryDelay < 0 || binding.Concurrency < 0 {
			return fmt.Errorf("invalid or unauthorized subscription %q", name)
		}
		binding.Concurrency = max(binding.Concurrency, 1)
		c.bindings[name] = binding
	}
	return nil
}

func (b *BrokerBinding) publish(ctx context.Context, payload json.RawMessage) (json.RawMessage, error) {
	var request struct {
		Name        string
		Transaction *string
		Message     struct {
			Body                                           json.RawMessage
			MessageID                                      *string
			Headers                                        map[string]string
			Key, Type, ContentType, CorrelationID, ReplyTo *string
			Timestamp                                      *int64
		}
	}
	if err := json.Unmarshal(payload, &request); err != nil {
		return nil, err
	}
	if !b.Publishers[request.Name] || b.Service == nil {
		return nil, errors.New("publisher is not available")
	}
	in := request.Message
	if len(in.Body) == 0 || in.MessageID != nil && *in.MessageID == "" {
		return nil, errors.New("invalid message body or id")
	}
	msg := messagebroker.Message{Body: in.Body, Headers: in.Headers, Key: in.Key, Type: in.Type, CorrelationID: in.CorrelationID, ReplyTo: in.ReplyTo, ContentType: in.ContentType}
	if msg.ContentType == nil {
		typ := "application/json"
		msg.ContentType = &typ
	}
	if in.MessageID != nil {
		msg.MessageID = *in.MessageID
	}
	if in.Timestamp != nil {
		msg.Timestamp = time.UnixMilli(*in.Timestamp)
	}
	var id string
	var err error
	if request.Transaction != nil {
		scope, _ := ctx.Value(scopeKey{}).(*transactionScope)
		if scope == nil {
			return nil, errors.New("publishing requires a plugin invocation")
		}
		tx := scope.transactions.Lookup(*request.Transaction)
		if tx == nil {
			return nil, errors.New("publishing requires the active transaction")
		}
		id, err = b.Service.Enqueue(ctx, tx, request.Name, msg)
	} else {
		id, err = b.Service.Publish(ctx, request.Name, msg)
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"messageId": id, "deferred": request.Transaction != nil})
}

func (c *brokerConsumers) start(instance script.Instance, logger *slog.Logger) {
	if len(c.bindings) == 0 {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	c.cancel = cancel
	c.closing, c.done = make(chan struct{}), make(chan struct{})
	var workers sync.WaitGroup
	for name, binding := range c.bindings {
		for range c.service.SubscriptionWorkers(binding.Concurrency) {
			workers.Go(func() { c.run(ctx, instance, logger, name, binding) })
		}
	}
	go func() { workers.Wait(); close(c.done) }()
}

func (c *brokerConsumers) run(ctx context.Context, instance script.Instance, logger *slog.Logger, name string, binding Subscription) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-c.closing:
			return
		case <-timer.C:
		}
		progress, err := c.service.ConsumeSubscription(ctx, name, binding.Topic, binding.MaxAttempts, binding.Ordered,
			func(m messagebroker.Message, tx *sql.Tx) (time.Duration, error) {
				select {
				case <-c.closing:
					return 0, messagebroker.ErrDeliveryAbandoned
				default:
				}
				callCtx := ctx
				if generation, ok := instance.(*providerGeneration); ok {
					var cancel context.CancelFunc
					callCtx, cancel = generation.requestContext(ctx)
					defer cancel()
				}
				delay := binding.RetryDelay
				err := deliverMessage(callCtx, instance, name, m, tx, &delay)
				return delay, err
			})
		if err != nil && !errors.Is(err, messagebroker.ErrDeliveryAbandoned) && logger != nil {
			logger.WarnContext(ctx, "Broker consumption failed", "subscription", name)
		}
		if progress {
			timer.Reset(0)
		} else {
			timer.Reset(100 * time.Millisecond)
		}
	}
}

func (c *brokerConsumers) stop(ctx context.Context) error {
	if c.closing == nil {
		return nil
	}
	close(c.closing)
	defer c.cancel()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.done:
		return nil
	}
}

func deliverMessage(ctx context.Context, instance script.Instance, name string, m messagebroker.Message, tx *sql.Tx, delay *time.Duration) error {
	if !json.Valid(m.Body) {
		return messagebroker.Reject("Cannot decode the body: invalid JSON")
	}
	message := struct {
		messagebroker.Message
		Body      json.RawMessage `json:"body"`
		Timestamp int64           `json:"timestamp"`
	}{m, m.Body, m.Timestamp.UnixMilli()}
	input, err := json.Marshal(map[string]any{"delivery": map[string]any{"name": name, "message": message, "attempt": m.Attempt}})
	if err != nil {
		return err
	}
	out, err := invokeService(context.WithValue(ctx, borrowedKey{}, tx), instance, input)
	if errors.Is(err, script.ErrPoisoned) {
		return messagebroker.Reject(err.Error())
	}
	if errors.Is(err, script.ErrClosed) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return messagebroker.ErrDeliveryAbandoned
	}
	if err != nil {
		return err
	}
	var result struct {
		Kind, Reason string
		Delay        *int64
	}
	if err := json.Unmarshal(out, &result); err != nil {
		return err
	}
	switch result.Kind {
	case "ack":
		return nil
	case "reject":
		return messagebroker.Reject(result.Reason)
	case "retry":
		if result.Delay != nil && *result.Delay >= 0 && *result.Delay <= int64((1<<63-1)/time.Millisecond) {
			*delay = time.Duration(*result.Delay) * time.Millisecond
		}
		return errors.New("retry requested by subscription")
	default:
		return errors.New("invalid broker result")
	}
}
