package realtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
)

const nativeHeartbeatInterval = 30 * time.Second
const socketWriteTimeout = 5 * time.Second

// AllowsWebSocketOrigin checks the complete browser origin. An absent Origin
// remains valid for non-browser clients. A reverse proxy supplies the external
// scheme using the first X-Forwarded-Proto value, as in the app-server adapter.
func AllowsWebSocketOrigin(r *http.Request) bool {
	origin := strings.Join(r.Header.Values("Origin"), ", ")
	if origin == "" {
		return true
	}
	scheme, _, _ := strings.Cut(r.Header.Get("X-Forwarded-Proto"), ",")
	scheme = strings.ToLower(strings.TrimSpace(scheme))
	if scheme == "" {
		scheme = r.URL.Scheme
	}
	if scheme == "" {
		scheme = "http"
		if r.TLS != nil {
			scheme = "https"
		}
	}
	host := r.Host
	if host == "" {
		host = r.URL.Host
	}
	if host == "" {
		host = "localhost"
	}
	parsed, err := url.Parse(scheme + "://" + host)
	if err != nil || parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Hostname() == "" {
		return false
	}
	if scheme != "http" && scheme != "https" {
		return false
	}
	host = strings.ToLower(parsed.Host)
	if (scheme == "http" && parsed.Port() == "80") || (scheme == "https" && parsed.Port() == "443") {
		host = host[:strings.LastIndexByte(host, ':')]
	}
	return origin == scheme+"://"+host
}

// ServeWebSocket adapts the /ws endpoint. The caller supplies the identity
// resolved during the upgrade and its original-session validation callback.
func (s *Service) ServeWebSocket(w http.ResponseWriter, r *http.Request, identity ConnectionContext) {
	if r.URL.EscapedPath() != WebSocketPath || r.Method != http.MethodGet {
		http.NotFound(w, r)
		return
	}
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		w.Header().Set("Upgrade", "websocket")
		writeSocketError(w, http.StatusUpgradeRequired, "WebSocket upgrade required")
		return
	}
	if !AllowsWebSocketOrigin(r) {
		writeSocketError(w, http.StatusForbidden, "WebSocket origin is not allowed.")
		return
	}
	// The application origin check above also validates the scheme and port.
	socket, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	defer socket.CloseNow()
	socket.SetReadLimit(MaxMessageBytes)
	connection, err := s.Connect(socketTransport{socket}, identity)
	if err != nil {
		return
	}
	defer s.Disconnect(connection)
	go runSocketHeartbeat(connection.ctx, socket)
	for {
		// The socket context is independent of the hijacked HTTP request.
		kind, payload, err := socket.Read(context.Background())
		if err != nil {
			return
		}
		if kind == websocket.MessageText && !utf8.Valid(payload) {
			s.terminate(connection, int(websocket.StatusInvalidFramePayloadData), "invalid websocket text encoding")
			return
		}
		if len(payload) > s.options.MaxMessageBytes {
			s.sendError(connection, "", messageTooLarge())
			continue
		}
		if kind == websocket.MessageBinary {
			payload = bytes.TrimPrefix(payload, []byte{0xef, 0xbb, 0xbf})
			if !utf8.Valid(payload) {
				// Binary JSON follows the browser TextDecoder's replacement behavior.
				payload = []byte(string(bytes.Runes(payload)))
			}
		}
		s.handleClientMessage(connection, payload, true)
	}
}

func writeSocketError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(struct {
		Error string `json:"error"`
	}{Error: message})
}

type socketTransport struct{ socket *websocket.Conn }

func (t socketTransport) Send(payload []byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), socketWriteTimeout)
	defer cancel()
	return t.socket.Write(ctx, websocket.MessageText, payload)
}

func (t socketTransport) Close(code int, reason string) error {
	err := t.socket.Close(websocket.StatusCode(code), reason)
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

func runSocketHeartbeat(ctx context.Context, socket *websocket.Conn) {
	ticker := time.NewTicker(nativeHeartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		pingContext, cancel := context.WithTimeout(ctx, nativeHeartbeatInterval)
		err := socket.Ping(pingContext)
		cancel()
		if err != nil {
			if ctx.Err() == nil {
				_ = socket.CloseNow()
			}
			return
		}
	}
}
