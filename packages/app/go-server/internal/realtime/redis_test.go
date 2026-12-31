package realtime

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

func redisFixture(t *testing.T) (redis.Options, *redis.Client) {
	t.Helper()
	binary, err := exec.LookPath("redis-server")
	if err != nil {
		binary = "/opt/homebrew/bin/redis-server"
		if _, err := os.Stat(binary); err != nil {
			t.Skip("redis-server is required for realtime Redis integration tests")
		}
	}
	// Use a short, private path so the socket fits in sockaddr_un on macOS.
	dir, err := os.MkdirTemp("/tmp", "nb-rt-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "redis.sock")
	cmd := exec.Command(binary, "--port", "0", "--unixsocket", socket, "--unixsocketperm", "700",
		"--dir", dir, "--save", "", "--appendonly", "no")
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stopped := make(chan struct{})
	go func() {
		cmd.Wait()
		close(stopped)
	}()
	t.Cleanup(func() {
		cmd.Process.Kill()
		<-stopped
	})
	options := redis.Options{Network: "unix", Addr: socket, MaxRetries: -1, Protocol: 2}
	admin := redis.NewClient(&options)
	t.Cleanup(func() { admin.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := admin.Ping(ctx).Err(); err == nil {
			return options, admin
		}
		select {
		case <-ticker.C:
		case <-stopped:
			t.Fatalf("isolated Redis exited: %s", &output)
		case <-ctx.Done():
			t.Fatal("isolated Redis failed to start")
		}
	}
}

func TestRedisBrokerFanoutAndRevocation(t *testing.T) {
	options, admin := redisFixture(t)
	newService := func(namespace string) *Service {
		t.Helper()
		broker, err := NewRedisBroker(RedisBrokerOptions{Connection: options, Namespace: namespace})
		if err != nil {
			t.Fatal(err)
		}
		service := newTestService(t, Options{Broker: broker, Namespace: namespace})
		setup, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		defer cancel()
		if err := service.Setup(setup); err != nil {
			t.Fatalf("setup for %q: %v", namespace, err)
		}
		return service
	}
	first, second, isolated := newService("shared"), newService("shared"), newService("isolated")
	ctx := testContext(t)
	const topicName = "test:changes"
	addSubscriber := func(service *Service, user, session string) (*Topic, *testTransport) {
		t.Helper()
		topic, err := service.DefineTopic(topicName, TopicOptions{Audience: AudienceUser})
		if err != nil {
			t.Fatal(err)
		}
		socket := newTestTransport()
		connection, err := service.Connect(socket, ConnectionContext{Principal: &Principal{UserID: user, SessionID: session}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := service.Subscribe(connection, topicName, ""); err != nil {
			t.Fatal(err)
		}
		return topic, socket
	}
	publisher, local := addSubscriber(first, "owner", "local")
	_, remote := addSubscriber(second, "owner", "remote")
	_, unrelated := addSubscriber(isolated, "owner", "remote")
	channel := "nocobase:realtime:shared"
	for _, malformed := range []string{
		`invalid`,
		`{"type":"event","event":{"namespace":"shared","origin":"remote","eventId":"malformed","topic":"test:changes","publishedAt":"2026-10-01T00:00:00Z"}}`,
		`{"type":"control","control":{"namespace":"isolated","origin":"remote","kind":"disconnect-user","subjectId":"owner"}}`,
		`{"type":"control","control":{"namespace":"shared","origin":"remote","kind":"unknown","subjectId":"owner"}}`,
	} {
		if err := admin.Publish(ctx, channel, malformed).Err(); err != nil {
			t.Fatal(err)
		}
	}
	result, err := publisher.PublishFor(ctx, "owner", map[string]bool{"changed": true})
	if err != nil {
		t.Fatal(err)
	}
	for _, socket := range []*testTransport{local, remote} {
		if event := socket.read(ctx, t); event.Type != TypeEvent || event.EventID != result.EventID || string(event.Payload) != `{"changed":true}` {
			t.Fatalf("unexpected event: %+v", event)
		}
	}
	if got := first.Diagnostics(); got.Received != 1 || got.Duplicates != 0 {
		t.Fatalf("unexpected local delivery diagnostics: %+v", got)
	}
	if count, err := first.DisconnectSession(ctx, "remote"); err != nil || count != 0 {
		t.Fatalf("remote session revocation returned %d, %v", count, err)
	}
	if closed := receiveValue(ctx, t, remote.closed); closed.code != 1001 || closed.reason != "account session revoked" {
		t.Fatalf("unexpected remote session close: %+v", closed)
	}
	if count, err := second.DisconnectUser(ctx, "owner"); err != nil || count != 0 {
		t.Fatalf("remote user revocation returned %d, %v", count, err)
	}
	if closed := receiveValue(ctx, t, local.closed); closed.code != 1001 || closed.reason != "account session revoked" {
		t.Fatalf("unexpected remote user close: %+v", closed)
	}
	if isolated.Diagnostics().Connections != 1 || len(unrelated.sent) != 0 || len(unrelated.closed) != 0 {
		t.Fatal("a different namespace received shared traffic")
	}
}

func TestRedisBrokerSetupRequiresSubscriptionAcknowledgement(t *testing.T) {
	options, admin := redisFixture(t)
	ctx := testContext(t)
	if err := admin.Do(ctx, "ACL", "SETUSER", "realtime", "on", ">fixture-password", "&*", "+@all", "-subscribe").Err(); err != nil {
		t.Fatal(err)
	}
	options.Username, options.Password = "realtime", "fixture-password"
	broker, err := NewRedisBroker(RedisBrokerOptions{Connection: options, Namespace: "startup"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { broker.Shutdown(context.Background()) })
	receive := func(BrokerEvent) error { return nil }
	states := make(chan BrokerState, 4)
	callbacks := BrokerCallbacks{OnStateChange: func(state BrokerState) { states <- state }}
	if err := broker.Setup(ctx, receive, callbacks); err == nil {
		t.Fatal("setup succeeded without Redis subscription permission")
	}
	if state := receiveValue(ctx, t, states); state != BrokerConnecting || len(states) != 0 {
		t.Fatalf("unexpected state during failed setup: %s", state)
	}
	if err := admin.Do(ctx, "ACL", "SETUSER", "realtime", "+subscribe").Err(); err != nil {
		t.Fatal(err)
	}
	if err := broker.Setup(ctx, receive, callbacks); err != nil {
		t.Fatal(err)
	}
	if state := receiveValue(ctx, t, states); state != BrokerConnecting {
		t.Fatalf("setup retry reported %s", state)
	}
	if state := receiveValue(ctx, t, states); state != BrokerReady {
		t.Fatalf("acknowledged setup reported %s", state)
	}
}

func TestRedisBrokerRecoveryResync(t *testing.T) {
	options, admin := redisFixture(t)
	ctx := testContext(t)
	broker, err := NewRedisBroker(RedisBrokerOptions{Connection: options, Namespace: "recovery"})
	if err != nil {
		t.Fatal(err)
	}
	service := newTestService(t, Options{Broker: broker, Namespace: "recovery"})
	topic, err := service.DefineTopic("test:recovery", TopicOptions{Audience: AudiencePublic})
	if err != nil {
		t.Fatal(err)
	}
	socket := newTestTransport()
	connection, err := service.Connect(socket, ConnectionContext{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Subscribe(connection, topic.Name(), ""); err != nil {
		t.Fatal(err)
	}
	if killed, err := admin.ClientKillByFilter(ctx, "TYPE", "pubsub").Result(); err != nil || killed != 1 {
		t.Fatalf("interrupt Redis subscription: killed %d, %v", killed, err)
	}
	if message := socket.read(ctx, t); message.Type != TypeResync || service.Diagnostics().BrokerState != BrokerReady {
		t.Fatalf("unexpected recovery message or state: %+v, %s", message, service.Diagnostics().BrokerState)
	}
	result, err := topic.Publish(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if message := socket.read(ctx, t); message.Type != TypeEvent || message.EventID != result.EventID || len(socket.closed) != 0 {
		t.Fatalf("unexpected post-recovery message: %+v", message)
	}
}

func TestRedisBrokerDoesNotRetryAmbiguousPublish(t *testing.T) {
	options, _ := redisFixture(t)
	ctx := testContext(t)
	var loseReply atomic.Bool
	loseReply.Store(true)
	admitted := make(chan struct{})
	options.Dialer = func(dialCtx context.Context, network, addr string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(dialCtx, network, addr)
		if err != nil {
			return nil, err
		}
		return &losePublishReplyConn{Conn: conn, loseReply: &loseReply, admitted: admitted, done: ctx.Done()}, nil
	}
	broker, err := NewRedisBroker(RedisBrokerOptions{Connection: options, Namespace: "ambiguous"})
	if err != nil {
		t.Fatal(err)
	}
	events := make(chan BrokerEvent, 8)
	var first atomic.Bool
	if err := broker.Setup(ctx, func(event BrokerEvent) error {
		if first.CompareAndSwap(false, true) {
			close(admitted)
		}
		events <- event
		return nil
	}, BrokerCallbacks{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { broker.Shutdown(context.Background()) })
	event := BrokerEvent{EventID: "original", Origin: "origin", Namespace: "ambiguous", Topic: "test:ambiguous", Payload: []byte(`true`), PublishedAt: "2026-10-01T00:00:00Z"}
	if err := broker.Publish(ctx, event); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("expected an ambiguous publish error, got %v", err)
	}
	if received := receiveValue(ctx, t, events); received.EventID != "original" {
		t.Fatalf("unexpected first event: %+v", received)
	}
	event.EventID = "barrier"
	if err := broker.Publish(ctx, event); err != nil {
		t.Fatal(err)
	}
	if received := receiveValue(ctx, t, events); received.EventID != "barrier" {
		t.Fatalf("ambiguous publication was retried: %+v", received)
	}
}

// losePublishReplyConn discards one successful Redis reply after the server
// executes the publish, simulating a connection lost during acknowledgement.
type losePublishReplyConn struct {
	net.Conn
	loseReply *atomic.Bool
	admitted  <-chan struct{}
	done      <-chan struct{}
}

func (c *losePublishReplyConn) Write(data []byte) (int, error) {
	n, err := c.Conn.Write(data)
	if err == nil && bytes.Contains(data, []byte("$7\r\npublish\r\n")) && c.loseReply.CompareAndSwap(true, false) {
		select {
		case <-c.admitted:
			return n, io.ErrUnexpectedEOF
		case <-c.done:
			return n, context.DeadlineExceeded
		}
	}
	return n, err
}
