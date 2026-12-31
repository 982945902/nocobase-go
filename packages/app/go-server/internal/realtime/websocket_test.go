package realtime

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func newTestService(t *testing.T, options Options) *Service {
	t.Helper()
	service, err := NewService(options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := service.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	return service
}

func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestWebSocketSubscriptionExchange(t *testing.T) {
	ctx := testContext(t)
	service := newTestService(t, Options{})
	topic, err := service.DefineTopic("notifications:in-app", TopicOptions{Audience: AudienceUser})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var identity ConnectionContext
		if user := r.Header.Get("X-Test-User"); user != "" {
			identity.Principal = &Principal{UserID: user, SessionID: user + "-session"}
		}
		service.ServeWebSocket(w, r, identity)
	}))
	t.Cleanup(server.Close)

	open := func(user, origin string) (*websocket.Conn, *http.Response, error) {
		headers := http.Header{"X-Test-User": {user}}
		if origin != "" {
			headers.Set("Origin", origin)
		}
		return websocket.Dial(ctx, server.URL+WebSocketPath, &websocket.DialOptions{HTTPHeader: headers})
	}
	fetch, err := server.Client().Get(server.URL + WebSocketPath)
	if err != nil {
		t.Fatal(err)
	}
	defer fetch.Body.Close()
	if fetch.StatusCode != http.StatusUpgradeRequired || fetch.Header.Get("Upgrade") != "websocket" {
		t.Fatalf("plain route returned %d, %v", fetch.StatusCode, fetch.Header)
	}
	if _, response, err := open("owner", "https://outside.example"); err == nil || response == nil || response.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin result: response=%v err=%v", response, err)
	}
	connect := func(user, origin string) *websocket.Conn {
		t.Helper()
		connection, _, err := open(user, origin)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = connection.CloseNow() })
		return connection
	}
	owner, other, anonymous := connect("owner", server.URL), connect("other", ""), connect("", "")
	send := func(connection *websocket.Conn, kind websocket.MessageType, message string) {
		t.Helper()
		if err := connection.Write(ctx, kind, []byte(message)); err != nil {
			t.Fatal(err)
		}
	}
	read := func(connection *websocket.Conn) ServerMessage {
		t.Helper()
		kind, data, err := connection.Read(ctx)
		if err != nil || kind != websocket.MessageText {
			t.Fatalf("read: kind=%v data=%s err=%v", kind, data, err)
		}
		message, err := ParseServerMessage(data)
		if err != nil {
			t.Fatal(err)
		}
		return message
	}

	send(anonymous, websocket.MessageText, `{"type":"subscribe","id":"anonymous","topic":"notifications:in-app"}`)
	if message := read(anonymous); message.Type != TypeError || message.ID != "anonymous" || message.Code != "AUTHENTICATION_REQUIRED" {
		t.Fatalf("anonymous subscription: %+v", message)
	}
	send(owner, websocket.MessageBinary, "\xef\xbb\xbf"+`{"type":"subscribe","id":"first","topic":"notifications:in-app"}`)
	first := read(owner)
	if first.Type != TypeSubscribed || first.ID != "first" || first.SubscriptionID == "" || first.Topic != topic.Name() {
		t.Fatalf("subscription: %+v", first)
	}
	send(owner, websocket.MessageText, `{"type":"subscribe","id":"again","topic":"notifications:in-app"}`)
	if duplicate := read(owner); duplicate.ID != "again" || duplicate.SubscriptionID != first.SubscriptionID {
		t.Fatalf("duplicate subscription: %+v", duplicate)
	}
	send(other, websocket.MessageText, `{"type":"subscribe","id":"other","topic":"notifications:in-app"}`)
	if reply := read(other); reply.Type != TypeSubscribed || reply.SubscriptionID == first.SubscriptionID {
		t.Fatalf("other subscription: %+v", reply)
	}
	send(owner, websocket.MessageText, `{"type":"publish","id":"client-publish","topic":"notifications:in-app","payload":null}`)
	if message := read(owner); message.Type != TypeError || message.ID != "client-publish" || message.Code != "PUBLISH_FORBIDDEN" {
		t.Fatalf("client publication: %+v", message)
	}

	result, err := topic.PublishFor(ctx, "owner", map[string]string{"text": "你好"})
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if event := read(owner); event.Type != TypeEvent || event.EventID != result.EventID || event.Topic != topic.Name() || string(event.Payload) != `{"text":"你好"}` || event.PublishedAt == "" {
		t.Fatalf("event: %+v", event)
	}
	send(other, websocket.MessageBinary, `{"type":"ping","id":"heartbeat-1"}`)
	if message := read(other); message.Type != TypePong || message.ID != "heartbeat-1" {
		t.Fatalf("private event reached another user or ping failed: %+v", message)
	}

	service.Recover()
	for _, connection := range []*websocket.Conn{owner, other, anonymous} {
		if resync := read(connection); resync.Type != TypeResync {
			t.Fatalf("recovery: %+v", resync)
		}
	}
	send(owner, websocket.MessageText, fmt.Sprintf(`{"type":"unsubscribe","id":"stop","subscriptionId":%q}`, first.SubscriptionID))
	if reply := read(owner); reply.Type != TypeUnsubscribed || reply.ID != "stop" || reply.SubscriptionID != first.SubscriptionID || reply.Topic != topic.Name() {
		t.Fatalf("unsubscribe: %+v", reply)
	}
	if _, err := topic.PublishFor(ctx, "owner", nil); err != nil {
		t.Fatal(err)
	}
	if err := service.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	send(owner, websocket.MessageText, `{"type":"ping","id":"heartbeat-2"}`)
	if message := read(owner); message.Type != TypePong || message.ID != "heartbeat-2" {
		t.Fatalf("event delivered after unsubscribe: %+v", message)
	}
}

func TestWebSocketFragmentedMessagesAndLimits(t *testing.T) {
	service := newTestService(t, Options{MaxMessageBytes: 128})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		service.ServeWebSocket(w, r, ConnectionContext{})
	}))
	t.Cleanup(server.Close)

	t.Run("fragmentation and native ping", func(t *testing.T) {
		connection, reader := openRawSocket(t, server)
		writeMasked(t, connection, 1, []byte(`{"type":"pi`))
		writeMasked(t, connection, 0x89, []byte("native"))
		if opcode, data := readRawFrame(t, reader); opcode != 0x8a || string(data) != "native" {
			t.Fatalf("native pong: opcode=%x data=%q", opcode, data)
		}
		writeMasked(t, connection, 0x80, []byte(`ng","id":"fragment"}`))
		opcode, data := readRawFrame(t, reader)
		message, err := ParseServerMessage(data)
		if err != nil || opcode != 0x81 || message.Type != TypePong || message.ID != "fragment" {
			t.Fatalf("fragmented ping: opcode=%x data=%s err=%v", opcode, data, err)
		}
		payload := []byte(`{"type":"ping"}` + strings.Repeat(" ", 128-len(`{"type":"ping"}`)))
		writeMasked(t, connection, 0x81, payload)
		_, data = readRawFrame(t, reader)
		if message, err := ParseServerMessage(data); err != nil || message.Type != TypePong {
			t.Fatalf("inclusive configured limit: %s, %v", data, err)
		}
		writeMasked(t, connection, 0x81, append(payload, ' '))
		_, data = readRawFrame(t, reader)
		if message, err := ParseServerMessage(data); err != nil || message.Code != "MESSAGE_TOO_LARGE" {
			t.Fatalf("configured message limit: %s, %v", data, err)
		}
		writeMasked(t, connection, 1, bytes.Repeat([]byte{' '}, MaxMessageBytes/2))
		writeMasked(t, connection, 0x80, bytes.Repeat([]byte{' '}, MaxMessageBytes/2+1))
		if opcode, data := readRawFrame(t, reader); opcode != 0x88 || len(data) < 2 || binary.BigEndian.Uint16(data) != 1009 {
			t.Fatalf("assembled message limit: opcode=%x data=%x", opcode, data)
		}
	})

	t.Run("unmasked client frame", func(t *testing.T) {
		connection, reader := openRawSocket(t, server)
		if _, err := connection.Write([]byte{0x81, 0x00}); err != nil {
			t.Fatal(err)
		}
		if _, err := reader.ReadByte(); err != io.EOF {
			t.Fatalf("mask validation should close the connection: %v", err)
		}
	})

	t.Run("invalid text encoding", func(t *testing.T) {
		connection, reader := openRawSocket(t, server)
		writeMasked(t, connection, 0x81, []byte{0xff})
		if opcode, data := readRawFrame(t, reader); opcode != 0x88 || len(data) < 2 || binary.BigEndian.Uint16(data) != 1007 {
			t.Fatalf("text validation: opcode=%x data=%x", opcode, data)
		}
	})
}

func openRawSocket(t *testing.T, server *httptest.Server) (net.Conn, *bufio.Reader) {
	t.Helper()
	connection, err := net.DialTimeout("tcp", server.Listener.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = connection.Close() })
	if err := connection.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	_, err = fmt.Fprintf(connection, "GET /ws HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n", server.Listener.Addr())
	if err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(connection)
	response, err := http.ReadResponse(reader, nil)
	if err != nil || response.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade: response=%v err=%v", response, err)
	}
	return connection, reader
}

func writeMasked(t *testing.T, connection net.Conn, opcode byte, payload []byte) {
	t.Helper()
	frame := []byte{opcode}
	if len(payload) < 126 {
		frame = append(frame, byte(len(payload))|128)
	} else {
		frame = binary.BigEndian.AppendUint16(append(frame, 126|128), uint16(len(payload)))
	}
	mask := [4]byte{0x13, 0x26, 0x39, 0x4c}
	frame = append(frame, mask[:]...)
	for index, value := range payload {
		frame = append(frame, value^mask[index%4])
	}
	if _, err := connection.Write(frame); err != nil {
		t.Fatal(err)
	}
}

func readRawFrame(t *testing.T, reader *bufio.Reader) (byte, []byte) {
	t.Helper()
	var header [2]byte
	if _, err := io.ReadFull(reader, header[:]); err != nil {
		t.Fatal(err)
	}
	if header[1] >= 126 {
		t.Fatalf("expected short unmasked server frame, got header %x", header)
	}
	data := make([]byte, header[1])
	if _, err := io.ReadFull(reader, data); err != nil {
		t.Fatal(err)
	}
	return header[0], data
}
