package realtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	redisSetupTimeout = 5 * time.Second
	redisMaxEnvelope  = 2 * MaxMessageBytes
)

type RedisBrokerOptions struct {
	Namespace    string
	Connection   redis.Options
	SetupTimeout time.Duration
	Logger       *slog.Logger
}

// RedisBroker uses transient Redis Pub/Sub. Each instance owns its client and
// subscription. Successful publishes acknowledge admission to Redis.
type RedisBroker struct {
	client       *redis.Client
	channel      string
	namespace    string
	setupTimeout time.Duration
	logger       *slog.Logger

	mu       sync.Mutex
	run      *redisBrokerRun
	state    BrokerState
	shutdown chan struct{}
}

type redisBrokerRun struct {
	ctx     context.Context
	cancel  context.CancelFunc
	started chan struct{}
	done    chan struct{}
	err     error
}

var (
	_ Broker        = (*RedisBroker)(nil)
	_ ControlBroker = (*RedisBroker)(nil)
)

// NewRedisBroker constructs a broker without opening Redis connections.
func NewRedisBroker(options RedisBrokerOptions) (*RedisBroker, error) {
	if strings.TrimSpace(options.Namespace) == "" {
		return nil, errors.New("realtime Redis broker requires a namespace")
	}
	if options.SetupTimeout < 0 {
		return nil, errors.New("realtime Redis setup timeout must be positive")
	}
	if options.SetupTimeout == 0 {
		options.SetupTimeout = redisSetupTimeout
	}
	if options.Logger == nil {
		options.Logger = slog.Default()
	}
	connection := options.Connection
	if connection.Addr == "" {
		connection.Addr = "127.0.0.1:6379"
	}
	if connection.Protocol == 0 {
		connection.Protocol = 2
	}
	// A lost reply can mean Redis already executed PUBLISH.
	connection.MaxRetries = -1
	connection.ContextTimeoutEnabled = true
	return &RedisBroker{
		client: redis.NewClient(&connection), channel: "nocobase:realtime:" + options.Namespace,
		namespace: options.Namespace, setupTimeout: options.SetupTimeout,
		logger: options.Logger, state: BrokerConnecting,
	}, nil
}

func (b *RedisBroker) Setup(ctx context.Context, receive func(BrokerEvent) error, callbacks BrokerCallbacks) error {
	if receive == nil {
		return errors.New("realtime Redis broker requires a receiver")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	b.mu.Lock()
	if b.shutdown != nil || b.run != nil && b.run.ctx.Err() != nil {
		b.mu.Unlock()
		return errors.New("realtime Redis broker is closed")
	}
	run := b.run
	if run == nil {
		runCtx, cancel := context.WithCancel(ctx)
		run = &redisBrokerRun{ctx: runCtx, cancel: cancel, started: make(chan struct{}), done: make(chan struct{})}
		b.run = run
		go b.listen(run, receive, callbacks)
	}
	b.mu.Unlock()
	select {
	case <-run.started:
		return run.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (b *RedisBroker) Shutdown(ctx context.Context) error {
	b.mu.Lock()
	shutdown := b.shutdown
	if shutdown == nil {
		shutdown = make(chan struct{})
		b.shutdown = shutdown
		b.state = BrokerClosed
		run := b.run
		if run != nil {
			run.cancel()
		}
		go func() {
			if run != nil {
				<-run.done
			}
			b.client.Close()
			close(shutdown)
		}()
	}
	b.mu.Unlock()
	select {
	case <-shutdown:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Both envelopes use the same channel and format as the application Redis adapter.
type redisEnvelope struct {
	Type    string         `json:"type"`
	Event   *BrokerEvent   `json:"event,omitempty"`
	Control *BrokerControl `json:"control,omitempty"`
}

func (b *RedisBroker) Publish(ctx context.Context, event BrokerEvent) error {
	return b.publish(ctx, event.Namespace, redisEnvelope{Type: TypeEvent, Event: &event})
}

func (b *RedisBroker) PublishControl(ctx context.Context, control BrokerControl) error {
	return b.publish(ctx, control.Namespace, redisEnvelope{Type: "control", Control: &control})
}

func (b *RedisBroker) publish(ctx context.Context, namespace string, message redisEnvelope) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if namespace != b.namespace {
		return errors.New("realtime Redis message namespace does not match its broker")
	}
	b.mu.Lock()
	ready := b.state == BrokerReady && b.run.ctx.Err() == nil
	b.mu.Unlock()
	if !ready {
		return errors.New("realtime Redis broker is not ready")
	}
	data, err := json.Marshal(message)
	if err != nil {
		return err
	}
	if len(data) > redisMaxEnvelope {
		return messageTooLarge()
	}
	return b.client.Publish(ctx, b.channel, data).Err()
}

func (b *RedisBroker) listen(run *redisBrokerRun, receive func(BrokerEvent) error, callbacks BrokerCallbacks) {
	defer close(run.done)
	b.setState(BrokerConnecting, callbacks)
	pubsub, err := b.subscribe(run.ctx)
	if err != nil {
		b.mu.Lock()
		run.err = fmt.Errorf("setup realtime Redis broker: %w", err)
		closed := b.shutdown != nil
		if !closed {
			b.run = nil
		}
		b.mu.Unlock()
		run.cancel()
		if closed {
			b.setState(BrokerClosed, callbacks)
		}
		close(run.started)
		return
	}
	defer b.setState(BrokerClosed, callbacks)
	if run.ctx.Err() != nil || !b.setState(BrokerReady, callbacks) {
		run.err = context.Canceled
		pubsub.Close()
		close(run.started)
		return
	}
	close(run.started)
	for run.ctx.Err() == nil {
		err = b.consume(run.ctx, pubsub, receive, callbacks.OnControl)
		if run.ctx.Err() != nil {
			return
		}
		b.setState(BrokerRecovering, callbacks)
		b.logger.Warn("Realtime Redis subscription interrupted", "error", err)
		pubsub = b.reconnect(run.ctx)
		if pubsub == nil {
			return
		}
		if b.setState(BrokerReady, callbacks) && callbacks.OnRecovery != nil {
			callbacks.OnRecovery()
		}
	}
	pubsub.Close()
}

func (b *RedisBroker) setState(state BrokerState, callbacks BrokerCallbacks) bool {
	b.mu.Lock()
	active := state == BrokerClosed || b.shutdown == nil
	if active {
		b.state = state
	}
	b.mu.Unlock()
	if active && callbacks.OnStateChange != nil {
		callbacks.OnStateChange(state)
	}
	return active
}

func (b *RedisBroker) subscribe(ctx context.Context) (*redis.PubSub, error) {
	ctx, cancel := context.WithTimeout(ctx, b.setupTimeout)
	defer cancel()
	if err := b.client.Ping(ctx).Err(); err != nil {
		return nil, err
	}
	pubsub := b.client.Subscribe(ctx)
	if err := pubsub.Subscribe(ctx, b.channel); err != nil {
		pubsub.Close()
		return nil, err
	}
	reply, err := pubsub.Receive(ctx)
	if err == nil {
		if ack, ok := reply.(*redis.Subscription); ok && ack.Kind == "subscribe" && ack.Channel == b.channel {
			return pubsub, nil
		}
		err = errors.New("missing Redis subscription acknowledgement")
	}
	pubsub.Close()
	return nil, err
}

func (b *RedisBroker) reconnect(ctx context.Context) *redis.PubSub {
	delay := 100 * time.Millisecond
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
		}
		pubsub, err := b.subscribe(ctx)
		if err == nil {
			return pubsub
		}
		delay = min(delay*2, time.Second)
		timer.Reset(delay)
	}
}

func (b *RedisBroker) consume(ctx context.Context, pubsub *redis.PubSub, receive func(BrokerEvent) error, control func(BrokerControl)) error {
	// Closing the subscriber unblocks an idle socket when its service stops.
	stop := context.AfterFunc(ctx, func() { pubsub.Close() })
	defer func() {
		stop()
		pubsub.Close()
	}()
	for ctx.Err() == nil {
		message, err := pubsub.ReceiveMessage(ctx)
		if err != nil {
			return err
		}
		if ctx.Err() == nil && message.Channel == b.channel {
			b.deliver(message.Payload, receive, control)
		}
	}
	return ctx.Err()
}

func (b *RedisBroker) deliver(payload string, receive func(BrokerEvent) error, control func(BrokerControl)) {
	if len(payload) > redisMaxEnvelope {
		return
	}
	var message struct {
		Type  string `json:"type"`
		Event *struct {
			BrokerEvent
			UserID json.RawMessage `json:"userId"`
		} `json:"event"`
		Control *BrokerControl `json:"control"`
	}
	if json.Unmarshal([]byte(payload), &message) != nil {
		return
	}
	switch message.Type {
	case TypeEvent:
		wire := message.Event
		if wire == nil || wire.Namespace != b.namespace || !redisIdentifier(wire.Origin) ||
			!redisIdentifier(wire.EventID) || len(wire.Payload) == 0 || ValidateTopic(wire.Topic) != nil {
			return
		}
		if _, err := time.Parse(time.RFC3339Nano, wire.PublishedAt); err != nil {
			return
		}
		if wire.UserID != nil && (json.Unmarshal(wire.UserID, &wire.BrokerEvent.UserID) != nil || !redisIdentifier(wire.BrokerEvent.UserID)) {
			return
		}
		if err := receive(wire.BrokerEvent); err != nil {
			b.logger.Warn("Realtime Redis event delivery failed", "error", err)
		}
	case "control":
		value := message.Control
		if control != nil && value != nil && value.Namespace == b.namespace && redisIdentifier(value.Origin) &&
			redisIdentifier(value.SubjectID) && (value.Kind == DisconnectUser || value.Kind == DisconnectSession) {
			control(*value)
		}
	}
}

func redisIdentifier(value string) bool {
	if value == "" {
		return false
	}
	if len(value) <= 256 {
		return true
	}
	// The interoperable wire limit is in UTF-16 code units.
	units := 0
	for _, char := range value {
		units++
		if char > 0xffff {
			units++
		}
		if units > 256 {
			return false
		}
	}
	return true
}
