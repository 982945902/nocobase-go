package realtime

import (
	"context"
	"errors"
	"math"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

type testTransport struct {
	sent   chan []byte
	closed chan testClose
}

type testClose struct {
	code   int
	reason string
}

func newTestTransport() *testTransport {
	return &testTransport{sent: make(chan []byte, 64), closed: make(chan testClose, 1)}
}

func (t *testTransport) Send(data []byte) error { t.sent <- data; return nil }
func (t *testTransport) Close(code int, reason string) error {
	t.closed <- testClose{code, reason}
	return nil
}

func (t *testTransport) read(ctx context.Context, test *testing.T) ServerMessage {
	test.Helper()
	data := receiveValue(ctx, test, t.sent)
	message, err := ParseServerMessage(data)
	if err != nil {
		test.Fatal(err)
	}
	return message
}

func receiveValue[T any](ctx context.Context, t *testing.T, channel <-chan T) T {
	t.Helper()
	select {
	case value := <-channel:
		return value
	case <-ctx.Done():
		t.Fatal(ctx.Err())
		var zero T
		return zero
	}
}

func assertProtocolError(t *testing.T, err error, code string) {
	t.Helper()
	var protocol *ProtocolError
	if !errors.As(err, &protocol) || protocol.Code != code {
		t.Fatalf("expected %s, got %#v", code, err)
	}
}

func TestAuthorizationRechecksAndTopicLifecycle(t *testing.T) {
	ctx := testContext(t)
	s := newTestService(t, Options{})
	var allowed atomic.Bool
	allowed.Store(true)
	family, err := s.DefineTopicFamily("jobs:{jobId}:status", TopicOptions{
		Authenticated: true,
		Authorize: func(_ context.Context, access AuthorizationContext) (bool, error) {
			return access.Principal != nil && access.Principal.UserID == "owner" && access.Params["jobId"] == "41" && allowed.Load(), nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.DefineTopic("jobs:41:status", TopicOptions{})
	assertProtocolError(t, err, "TOPIC_ALREADY_REGISTERED")
	ws := newTestTransport()
	connection, err := s.Connect(ws, ConnectionContext{Principal: &Principal{UserID: "owner"}})
	if err != nil {
		t.Fatal(err)
	}
	change := make(chan int, 8)
	removeListener, err := s.OnTopicSubscriptionChange("jobs:41:status", func(count int) { change <- count })
	if err != nil {
		t.Fatal(err)
	}
	defer removeListener()
	call := func(data string) ServerMessage {
		t.Helper()
		s.HandleClientMessage(connection, []byte(data))
		return ws.read(ctx, t)
	}
	if response := call(`{"type":"subscribe","topic":"jobs:42:status","id":"denied"}`); response.Code != "FORBIDDEN" || response.ID != "denied" {
		t.Fatalf("topic authorization: %+v", response)
	}
	if response := call(`{"type":"subscribe","topic":"jobs:41:status","id":"allowed"}`); response.Type != TypeSubscribed || response.ID != "allowed" {
		t.Fatalf("subscription: %+v", response)
	}
	if count := receiveValue(ctx, t, change); count != 1 {
		t.Fatalf("subscription count: %v", count)
	}
	allowed.Store(false)
	if _, err := family.Publish(ctx, map[string]string{"jobId": "41"}, "private"); err != nil {
		t.Fatal(err)
	}
	if event := ws.read(ctx, t); event.Type != TypeError || event.ID != "allowed" || event.Code != "FORBIDDEN" {
		t.Fatalf("delivery access change: %+v", event)
	}
	if count := receiveValue(ctx, t, change); count != 0 {
		t.Fatalf("revoked subscription count: %v", count)
	}
	allowed.Store(true)
	if response := call(`{"type":"subscribe","topic":"jobs:41:status","id":"restored"}`); response.Type != TypeSubscribed {
		t.Fatalf("restored subscription: %+v", response)
	}
	family.Close()
	if response := ws.read(ctx, t); response.Type != TypeUnsubscribed || response.ID != "restored" {
		t.Fatalf("closing topic: %+v", response)
	}
	if _, err := s.DefineTopic("jobs:41:status", TopicOptions{}); err != nil {
		t.Fatal(err)
	}
	_, err = family.Publish(ctx, map[string]string{"jobId": "41"}, "old topic handle")
	assertProtocolError(t, err, "TOPIC_CLOSED")
	_, err = s.Publish(ctx, "jobs:41:status", math.Inf(1))
	assertProtocolError(t, err, "INVALID_PAYLOAD")
}

func TestSubscriptionListenerCanFlushInitialSnapshot(t *testing.T) {
	ctx := testContext(t)
	s := newTestService(t, Options{})
	const topic = "jobs:initial"
	if _, err := s.DefineTopic(topic, TopicOptions{}); err != nil {
		t.Fatal(err)
	}
	ws := newTestTransport()
	connection, err := s.Connect(ws, ConnectionContext{})
	if err != nil {
		t.Fatal(err)
	}
	flushed := make(chan error, 1)
	removeListener, err := s.OnTopicSubscriptionChange(topic, func(count int) {
		if count == 1 {
			_, err := s.Publish(ctx, topic, true)
			if err == nil {
				err = s.Flush(ctx)
			}
			flushed <- err
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer removeListener()
	s.HandleClientMessage(connection, []byte(`{"type":"subscribe","topic":"jobs:initial"}`))
	if ack := ws.read(ctx, t); ack.Type != TypeSubscribed {
		t.Fatalf("subscription acknowledgment: %+v", ack)
	}
	if event := ws.read(ctx, t); event.Type != TypeEvent || string(event.Payload) != "true" {
		t.Fatalf("initial snapshot: %+v", event)
	}
	if err := receiveValue(ctx, t, flushed); err != nil {
		t.Fatal(err)
	}
}

func TestUnsubscribeCancelsPendingAuthorization(t *testing.T) {
	ctx := testContext(t)
	s := newTestService(t, Options{MaxSubscriptionsPerConnection: 1})
	started := make(chan struct{})
	stopped := make(chan struct{})
	_, err := s.DefineTopicFamily("pending:{id}", TopicOptions{
		Authorize: func(ctx context.Context, access AuthorizationContext) (bool, error) {
			if access.Params["id"] == "ready" {
				return true, nil
			}
			close(started)
			<-ctx.Done()
			close(stopped)
			return false, ctx.Err()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ws := newTestTransport()
	connection, err := s.Connect(ws, ConnectionContext{})
	if err != nil {
		t.Fatal(err)
	}
	subscribe := make(chan struct{})
	go func() {
		s.HandleClientMessage(connection, []byte(`{"type":"subscribe","topic":"pending:blocked","id":"blocked"}`))
		close(subscribe)
	}()
	receiveValue(ctx, t, started)
	s.HandleClientMessage(connection, []byte(`{"type":"subscribe","topic":"pending:ready","id":"overflow"}`))
	if response := ws.read(ctx, t); response.Code != "TOO_MANY_SUBSCRIPTIONS" || response.ID != "overflow" {
		t.Fatalf("pending subscription limit: %+v", response)
	}
	s.HandleClientMessage(connection, []byte(`{"type":"unsubscribe","topic":"pending:blocked","id":"cancel"}`))
	if response := ws.read(ctx, t); response.Type != TypeUnsubscribed || response.Topic != "pending:blocked" {
		t.Fatalf("pending cancellation: %+v", response)
	}
	receiveValue(ctx, t, stopped)
	receiveValue(ctx, t, subscribe)
	s.HandleClientMessage(connection, []byte(`{"type":"subscribe","topic":"pending:ready","id":"ready"}`))
	if response := ws.read(ctx, t); response.Type != TypeSubscribed || response.ID != "ready" {
		t.Fatalf("subscribe after cancellation: %+v", response)
	}
}

func TestIdleSessionRevalidation(t *testing.T) {
	ctx := testContext(t)
	s := newTestService(t, Options{SessionCheckInterval: 5 * time.Millisecond})
	ws := newTestTransport()
	connection, err := s.Connect(ws, ConnectionContext{
		Principal:         &Principal{UserID: "user", SessionID: "expired"},
		ValidatePrincipal: func(context.Context) (bool, error) { return false, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if stopped := receiveValue(ctx, t, ws.closed); stopped.code != 1008 || stopped.reason != "account session expired" {
		t.Fatalf("expired session: %+v", stopped)
	}
	receiveValue(ctx, t, connection.Done())
	if count := s.Diagnostics().Connections; count != 0 {
		t.Fatalf("expired connections still registered: %d", count)
	}
}

func TestDeliveryCoalescesSnapshotsAndAdmitsOtherTopics(t *testing.T) {
	ctx := testContext(t)
	s := newTestService(t, Options{MaxPendingMessagesPerConnection: 3})
	var blocked atomic.Bool
	entered := make(chan struct{}, 4)
	unblock := make(chan struct{})
	_, err := s.DefineTopic("position:latest", TopicOptions{Delivery: DeliveryLatest,
		Authorize: func(ctx context.Context, _ AuthorizationContext) (bool, error) {
			if blocked.Load() {
				entered <- struct{}{}
				select {
				case <-unblock:
				case <-ctx.Done():
					return false, ctx.Err()
				}
			}
			return true, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DefineTopic("position:fast", TopicOptions{}); err != nil {
		t.Fatal(err)
	}
	ws := newTestTransport()
	connection, err := s.Connect(ws, ConnectionContext{})
	if err != nil {
		t.Fatal(err)
	}
	for _, topic := range []string{"position:latest", "position:fast"} {
		s.HandleClientMessage(connection, []byte(`{"type":"subscribe","topic":`+strconv.Quote(topic)+`}`))
		if message := ws.read(ctx, t); message.Type != TypeSubscribed {
			t.Fatalf("subscribe %s: %+v", topic, message)
		}
	}
	blocked.Store(true)
	publish := func(topic string, value int) {
		t.Helper()
		if _, err := s.Publish(ctx, topic, value); err != nil {
			t.Fatal(err)
		}
	}
	publish("position:latest", 0)
	receiveValue(ctx, t, entered)
	for number := 1; number <= 10; number++ {
		publish("position:latest", number)
	}
	publish("position:fast", 99)
	if event := ws.read(ctx, t); event.Topic != "position:fast" || string(event.Payload) != "99" {
		t.Fatalf("unrelated topic blocked or received wrong payload: %+v", event)
	}
	close(unblock)
	if err := s.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"0", "10"} {
		if event := ws.read(ctx, t); event.Type != TypeEvent || event.Topic != "position:latest" || string(event.Payload) != expected {
			t.Fatalf("expected snapshot %s, got %+v", expected, event)
		}
	}
	if counts := s.Diagnostics(); counts.Coalesced != 9 || counts.Delivered != 3 || counts.QueuedDeliveries != 0 {
		t.Fatalf("delivery counts: %+v", counts)
	}
}

type hookedBroker struct {
	Broker
	callbacks BrokerCallbacks
	receive   func(BrokerEvent) error
	control   BrokerControl
}

func (b *hookedBroker) Setup(ctx context.Context, receive func(BrokerEvent) error, callbacks BrokerCallbacks) error {
	b.callbacks = callbacks
	b.receive = receive
	return b.Broker.Setup(ctx, receive, callbacks)
}

func (b *hookedBroker) PublishControl(_ context.Context, control BrokerControl) error {
	b.control = control
	return nil
}

func TestBrokerRecoveryDedupeAndRevocation(t *testing.T) {
	ctx := testContext(t)
	broker := &hookedBroker{Broker: NewMemoryBroker()}
	s := newTestService(t, Options{Namespace: "test-app", Broker: broker})
	const topic = "alerts:stream"
	if _, err := s.DefineTopic(topic, TopicOptions{}); err != nil {
		t.Fatal(err)
	}
	first, second := newTestTransport(), newTestTransport()
	for index, ws := range []*testTransport{first, second} {
		connection, err := s.Connect(ws, ConnectionContext{Principal: &Principal{UserID: "u", SessionID: strconv.Itoa(index)}})
		if err != nil {
			t.Fatal(err)
		}
		s.HandleClientMessage(connection, []byte(`{"type":"subscribe","topic":"alerts:stream"}`))
		if message := ws.read(ctx, t); message.Type != TypeSubscribed {
			t.Fatalf("subscribe: %+v", message)
		}
	}
	broker.callbacks.OnStateChange(BrokerRecovering)
	if state := s.Diagnostics().BrokerState; state != BrokerRecovering {
		t.Fatalf("recovering state: %v", state)
	}
	broker.callbacks.OnStateChange(BrokerReady)
	broker.callbacks.OnRecovery()
	for _, ws := range []*testTransport{first, second} {
		if message := ws.read(ctx, t); message.Type != TypeResync {
			t.Fatalf("broker recovery: %+v", message)
		}
	}
	event := BrokerEvent{EventID: "remote-event", Origin: "other", Namespace: "test-app", Topic: topic, Payload: []byte(`false`), PublishedAt: "2026-08-26T00:00:00.000Z"}
	if err := broker.receive(event); err != nil {
		t.Fatal(err)
	}
	if err := broker.receive(event); err != nil {
		t.Fatal(err)
	}
	otherNamespace := event
	otherNamespace.Namespace = "other-app"
	otherNamespace.EventID = "foreign-event"
	if err := broker.receive(otherNamespace); err != nil {
		t.Fatal(err)
	}
	if err := s.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	for _, ws := range []*testTransport{first, second} {
		if message := ws.read(ctx, t); message.Type != TypeEvent || message.EventID != event.EventID || string(message.Payload) != "false" {
			t.Fatalf("broker event: %+v", message)
		}
	}
	if counts := s.Diagnostics(); counts.Received != 1 || counts.Duplicates != 1 || counts.Delivered != 2 {
		t.Fatalf("broker delivery counts: %+v", counts)
	}
	broker.callbacks.OnControl(BrokerControl{Origin: "other", Namespace: "other-app", Kind: DisconnectUser, SubjectID: "u"})
	broker.callbacks.OnControl(BrokerControl{Origin: "other", Namespace: "test-app", Kind: DisconnectSession, SubjectID: "0"})
	if closed := receiveValue(ctx, t, first.closed); closed != (testClose{1001, "account session revoked"}) {
		t.Fatalf("remote session removal: %+v", closed)
	}
	if count, err := s.DisconnectUser(ctx, "u"); err != nil || count != 1 {
		t.Fatalf("local user removal: count=%d err=%v", count, err)
	}
	if closed := receiveValue(ctx, t, second.closed); closed.code != 1001 {
		t.Fatalf("local session removal: %+v", closed)
	}
	if control := broker.control; control.Namespace != "test-app" || control.Kind != DisconnectUser || control.SubjectID != "u" || control.Origin == "" {
		t.Fatalf("outbound control: %+v", control)
	}
}
