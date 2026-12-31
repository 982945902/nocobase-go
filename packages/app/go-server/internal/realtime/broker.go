package realtime

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
)

type BrokerState string

const (
	BrokerConnecting  BrokerState = "connecting"
	BrokerReady       BrokerState = "ready"
	BrokerRecovering  BrokerState = "recovering"
	BrokerClosed      BrokerState = "closed"
	DisconnectUser                = "disconnect-user"
	DisconnectSession             = "disconnect-session"
)

type BrokerEvent struct {
	EventID     string          `json:"eventId"`
	Origin      string          `json:"origin"`
	Namespace   string          `json:"namespace"`
	Topic       string          `json:"topic"`
	UserID      string          `json:"userId,omitempty"`
	Payload     json.RawMessage `json:"payload"`
	PublishedAt string          `json:"publishedAt"`
}

type BrokerControl struct {
	Origin    string `json:"origin"`
	Namespace string `json:"namespace"`
	Kind      string `json:"kind"`
	SubjectID string `json:"subjectId"`
}

type BrokerCallbacks struct {
	OnStateChange func(BrokerState)
	OnRecovery    func()
	OnControl     func(BrokerControl)
}

// Broker instances belong to a single service. Publish should pass local events
// through receive as well. An adapter must not retry an ambiguous publish.
type Broker interface {
	Setup(ctx context.Context, receive func(BrokerEvent) error, callbacks BrokerCallbacks) error
	Publish(context.Context, BrokerEvent) error
	Shutdown(context.Context) error
}

type ControlBroker interface {
	PublishControl(context.Context, BrokerControl) error
}

func NewMemoryBroker() Broker { return &memoryBroker{} }

type memoryBroker struct {
	mu      sync.Mutex
	receive func(BrokerEvent) error
	closed  bool
}

func (b *memoryBroker) Setup(ctx context.Context, receive func(BrokerEvent) error, callbacks BrokerCallbacks) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return errors.New("realtime broker is closed")
	}
	b.receive = receive
	b.mu.Unlock()
	callbacks.OnStateChange(BrokerReady)
	return nil
}

func (b *memoryBroker) Publish(ctx context.Context, event BrokerEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.mu.Lock()
	receive := b.receive
	b.mu.Unlock()
	if receive == nil {
		return errors.New("realtime broker is not ready")
	}
	return receive(event)
}

func (b *memoryBroker) Shutdown(context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	b.receive = nil
	return nil
}
