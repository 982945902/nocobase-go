package realtime

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	mathrand "math/rand/v2"
	"sync"
	"time"
)

const WebSocketPath = "/ws"

// Transport sends immutable realtime JSON messages and closes with a websocket status.
// The service serializes sends and closes for each connection.
type Transport interface {
	Send([]byte) error
	Close(code int, reason string) error
}

type Principal struct {
	UserID    string
	SessionID string
}

type ConnectionContext struct {
	Principal         *Principal
	ValidatePrincipal func(context.Context) (bool, error)
}

type Connection struct {
	ID                string
	ConnectedAt       time.Time
	service           *Service
	transport         Transport
	principal         *Principal
	validatePrincipal func(context.Context) (bool, error)
	ctx               context.Context
	cancel            context.CancelFunc
	output            sync.Mutex

	// The service mutex protects connection state and the subscription indexes.
	subscriptions map[string]*subscriptionState
	pending       map[string]*pendingSubscription
	queued        int
}

type Options struct {
	Broker                          Broker
	Namespace                       string
	Logger                          *slog.Logger
	MaxConnections                  int
	MaxSubscriptionsPerConnection   int
	MaxMessageBytes                 int
	MaxBufferedBytesPerConnection   int
	MaxPendingMessagesPerConnection int
	MaxConcurrentAuthorizations     int
	MaxPendingAuthorizations        int
	MaxRecentEventIDs               int
	AuthorizationTimeout            time.Duration
	SessionCheckInterval            time.Duration
}

type Diagnostics struct {
	Connections           int
	Subscriptions         int
	PendingSubscriptions  int
	QueuedDeliveries      int
	ActiveAuthorizations  int
	WaitingAuthorizations int
	AuthorizationTimeouts uint64
	AuthorizationFailures uint64
	AuthorizationDuration time.Duration
	Published             uint64
	PublishFailures       uint64
	Received              uint64
	Duplicates            uint64
	Coalesced             uint64
	Delivered             uint64
	BrokerState           BrokerState
}

type Service struct {
	options        Options
	origin         string
	ctx            context.Context
	cancel         context.CancelFunc
	authorizations authorizationGate

	mu          sync.Mutex
	connections map[*Connection]struct{}
	definitions map[string]*topicDefinition
	byTopic     map[string]map[*subscriptionState]struct{}
	listeners   map[string]map[*topicListener]struct{}
	deliveries  map[*delivery]struct{}
	recent      map[string]struct{}
	recentOrder []string
	recentNext  int
	metrics     Diagnostics
	setup       *setupAttempt
	closed      bool
	closeOnce   sync.Once
	closeErr    error
}

type setupAttempt struct {
	done chan struct{}
	err  error
}

func NewService(options Options) (*Service, error) {
	for _, limit := range []struct {
		target   *int
		fallback int
	}{
		{&options.MaxConnections, 10_000},
		{&options.MaxSubscriptionsPerConnection, 64},
		{&options.MaxMessageBytes, MaxMessageBytes},
		{&options.MaxBufferedBytesPerConnection, 1024 * 1024},
		{&options.MaxPendingMessagesPerConnection, 64},
		{&options.MaxConcurrentAuthorizations, 256},
		{&options.MaxPendingAuthorizations, 2048},
		{&options.MaxRecentEventIDs, 10_000},
	} {
		if *limit.target < 0 {
			return nil, errors.New("realtime limits must be positive integers")
		}
		if *limit.target == 0 {
			*limit.target = limit.fallback
		}
	}
	if options.MaxMessageBytes > MaxMessageBytes {
		return nil, errors.New("realtime message limit exceeds the protocol maximum")
	}
	if options.AuthorizationTimeout < 0 || options.SessionCheckInterval < 0 {
		return nil, errors.New("realtime timeouts must be positive")
	}
	if options.AuthorizationTimeout == 0 {
		options.AuthorizationTimeout = 5 * time.Second
	}
	if options.SessionCheckInterval == 0 {
		options.SessionCheckInterval = 30 * time.Second
	}
	if options.Namespace == "" {
		options.Namespace = "default"
	}
	if options.Broker == nil {
		options.Broker = NewMemoryBroker()
	}
	if options.Logger == nil {
		options.Logger = slog.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Service{
		options: options, origin: newID(), ctx: ctx, cancel: cancel,
		authorizations: authorizationGate{maxActive: options.MaxConcurrentAuthorizations, maxWaiting: options.MaxPendingAuthorizations},
		connections:    make(map[*Connection]struct{}),
		definitions:    make(map[string]*topicDefinition),
		byTopic:        make(map[string]map[*subscriptionState]struct{}),
		listeners:      make(map[string]map[*topicListener]struct{}),
		deliveries:     make(map[*delivery]struct{}),
		recent:         make(map[string]struct{}),
		metrics:        Diagnostics{BrokerState: BrokerConnecting},
	}, nil
}

func newID() string {
	var raw [16]byte
	rand.Read(raw[:])
	raw[6] = raw[6]&15 | 64
	raw[8] = raw[8]&63 | 128
	return fmt.Sprintf("%x-%x-%x-%x-%x", raw[:4], raw[4:6], raw[6:8], raw[8:10], raw[10:])
}

func serviceClosed() *ProtocolError {
	return failure("SERVICE_CLOSED", "Realtime service is closed.")
}

func (s *Service) Setup(ctx context.Context) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return serviceClosed()
	}
	attempt := s.setup
	if attempt == nil {
		attempt = &setupAttempt{done: make(chan struct{})}
		s.setup = attempt
		go s.setupBroker(attempt)
	}
	s.mu.Unlock()
	select {
	case <-attempt.done:
		return attempt.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Service) setupBroker(attempt *setupAttempt) {
	attempt.err = s.options.Broker.Setup(s.ctx, s.receive, BrokerCallbacks{
		OnStateChange: func(state BrokerState) {
			s.mu.Lock()
			if !s.closed {
				s.metrics.BrokerState = state
			}
			s.mu.Unlock()
		},
		OnRecovery: s.Recover,
		OnControl:  s.receiveControl,
	})
	s.mu.Lock()
	if attempt.err != nil && !s.closed {
		s.setup = nil
	}
	close(attempt.done)
	s.mu.Unlock()
}

func (s *Service) Connect(transport Transport, identity ConnectionContext) (*Connection, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, serviceClosed()
	}
	if len(s.connections) >= s.options.MaxConnections {
		s.mu.Unlock()
		if err := transport.Close(1013, "realtime connection limit"); err != nil {
			s.report(err, "Realtime socket close failed.")
		}
		return nil, failure("TOO_MANY_CONNECTIONS", "Realtime connection limit reached.")
	}
	var principal *Principal
	if identity.Principal != nil {
		copy := *identity.Principal
		principal = &copy
	}
	ctx, cancel := context.WithCancel(s.ctx)
	connection := &Connection{
		ID: newID(), ConnectedAt: time.Now(), service: s, transport: transport,
		principal: principal, validatePrincipal: identity.ValidatePrincipal,
		ctx: ctx, cancel: cancel, subscriptions: make(map[string]*subscriptionState),
		pending: make(map[string]*pendingSubscription),
	}
	s.connections[connection] = struct{}{}
	s.mu.Unlock()
	if principal != nil && identity.ValidatePrincipal != nil {
		go s.checkSessions(connection)
	}
	return connection, nil
}

func (c *Connection) Done() <-chan struct{} { return c.ctx.Done() }

func (s *Service) Disconnect(connection *Connection) {
	s.detach(connection)
}

func (s *Service) detach(connection *Connection) bool {
	s.mu.Lock()
	if _, exists := s.connections[connection]; !exists {
		s.mu.Unlock()
		return false
	}
	delete(s.connections, connection)
	connection.cancel()
	clear(connection.pending)
	var changes []subscriptionChange
	for _, entry := range connection.subscriptions {
		change := s.removeSubscriptionLocked(entry)
		if len(change.listeners) != 0 {
			changes = append(changes, change)
		}
	}
	s.mu.Unlock()
	for _, change := range changes {
		s.notify(change)
	}
	return true
}

func (s *Service) terminate(connection *Connection, code int, reason string) {
	if s.detach(connection) {
		s.closeTransport(connection, code, reason)
	}
}

func (s *Service) closeTransport(connection *Connection, code int, reason string) {
	connection.output.Lock()
	err := connection.transport.Close(code, reason)
	connection.output.Unlock()
	if err != nil {
		s.report(err, "Realtime socket close failed.")
	}
}

func (s *Service) Recover() {
	data, _ := EncodeServerMessage(ServerMessage{Type: TypeResync})
	for _, connection := range s.connectionSnapshot() {
		s.sendEncoded(connection, nil, data)
	}
}

func (s *Service) connectionSnapshot() []*Connection {
	s.mu.Lock()
	defer s.mu.Unlock()
	connections := make([]*Connection, 0, len(s.connections))
	for connection := range s.connections {
		connections = append(connections, connection)
	}
	return connections
}

func (s *Service) DisconnectUser(ctx context.Context, userID string) (int, error) {
	return s.revoke(ctx, DisconnectUser, userID)
}

func (s *Service) DisconnectSession(ctx context.Context, sessionID string) (int, error) {
	return s.revoke(ctx, DisconnectSession, sessionID)
}

// DisconnectSubscribedUser never broadcasts an account-wide revocation on behalf of a plugin.
func (s *Service) DisconnectSubscribedUser(ctx context.Context, userID string, owns func(string) bool) (int, error) {
	if userID == "" {
		return 0, nil
	}
	var sessions map[string]bool
	s.mu.Lock()
	for connection := range s.connections {
		principal := connection.principal
		if principal == nil || principal.UserID != userID || principal.SessionID == "" {
			continue
		}
		for topic := range connection.subscriptions {
			if owns(topic) {
				if sessions == nil {
					sessions = make(map[string]bool)
				}
				sessions[principal.SessionID] = true
				break
			}
		}
	}
	s.mu.Unlock()
	count := 0
	for session := range sessions {
		n, err := s.DisconnectSession(ctx, session)
		count += n
		if err != nil {
			return count, err
		}
	}
	return count, nil
}

// DisconnectSubscribedSession limits plugin revocation to sessions on its own topics.
func (s *Service) DisconnectSubscribedSession(ctx context.Context, sessionID string, owns func(string) bool) (int, error) {
	if sessionID == "" {
		return 0, nil
	}
	s.mu.Lock()
	for connection := range s.connections {
		if connection.principal == nil || connection.principal.SessionID != sessionID {
			continue
		}
		for topic := range connection.subscriptions {
			if owns(topic) {
				s.mu.Unlock()
				return s.DisconnectSession(ctx, sessionID)
			}
		}
	}
	s.mu.Unlock()
	return 0, nil
}

func (s *Service) revoke(ctx context.Context, kind, subject string) (int, error) {
	if s.ctx.Err() != nil {
		return 0, serviceClosed()
	}
	control := BrokerControl{Kind: kind, SubjectID: subject, Namespace: s.options.Namespace, Origin: s.origin}
	count := s.disconnectMatching(control)
	if broker, ok := s.options.Broker.(ControlBroker); ok {
		if err := s.Setup(ctx); err != nil {
			return count, err
		}
		return count, broker.PublishControl(ctx, control)
	}
	return count, nil
}

func (s *Service) receiveControl(control BrokerControl) {
	if control.Origin != s.origin && control.Namespace == s.options.Namespace && s.ctx.Err() == nil {
		s.disconnectMatching(control)
	}
}

func (s *Service) disconnectMatching(control BrokerControl) int {
	if control.SubjectID == "" {
		return 0
	}
	count := 0
	for _, connection := range s.connectionSnapshot() {
		principal := connection.principal
		if principal == nil {
			continue
		}
		if (control.Kind == DisconnectUser && principal.UserID == control.SubjectID ||
			control.Kind == DisconnectSession && principal.SessionID == control.SubjectID) && s.detach(connection) {
			count++
			s.closeTransport(connection, 1001, "account session revoked")
		}
	}
	return count
}

func (s *Service) Close() error {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		s.cancel()
		s.metrics.BrokerState = BrokerClosed
		clear(s.recent)
		s.recentOrder = nil
		attempt := s.setup
		s.mu.Unlock()
		for _, connection := range s.connectionSnapshot() {
			s.terminate(connection, 1001, "realtime service closed")
		}
		s.mu.Lock()
		clear(s.definitions)
		clear(s.listeners)
		s.mu.Unlock()
		if attempt != nil {
			<-attempt.done
		}
		s.closeErr = s.options.Broker.Shutdown(context.Background())
	})
	return s.closeErr
}

func (s *Service) Diagnostics() Diagnostics {
	s.mu.Lock()
	defer s.mu.Unlock()
	result := s.metrics
	result.Connections = len(s.connections)
	result.QueuedDeliveries = len(s.deliveries)
	for connection := range s.connections {
		result.Subscriptions += len(connection.subscriptions)
		result.PendingSubscriptions += len(connection.pending)
	}
	result.ActiveAuthorizations, result.WaitingAuthorizations = s.authorizations.counts()
	return result
}

func (s *Service) checkSessions(connection *Connection) {
	interval := s.options.SessionCheckInterval
	next := func() time.Duration { return interval - time.Duration(mathrand.Int64N(int64(interval))/2) }
	timer := time.NewTimer(next())
	defer timer.Stop()
	for {
		select {
		case <-connection.ctx.Done():
			return
		case <-timer.C:
		}
		valid, err := s.checkAuthorization(connection.ctx, connection.validatePrincipal)
		if connection.ctx.Err() != nil {
			return
		}
		if err != nil {
			s.terminate(connection, 1008, "account session unavailable")
			return
		}
		if !valid {
			s.terminate(connection, 1008, "account session expired")
			return
		}
		timer.Reset(next())
	}
}

func (s *Service) report(err error, message string) {
	s.options.Logger.Error(message, "err", err)
}
