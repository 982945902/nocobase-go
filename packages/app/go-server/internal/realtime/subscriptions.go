package realtime

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

type Subscription struct {
	ID           string
	ConnectionID string
	Topic        string
	UserID       string
	CreatedAt    time.Time
}

type SubscriptionSelector struct {
	SubscriptionID string
	Topic          string
}

type pendingSubscription struct {
	ctx        context.Context
	cancel     context.CancelFunc
	definition *topicDefinition
	done       chan struct{}
	entry      *subscriptionState
	err        error
}

type subscriptionState struct {
	value      Subscription
	requestID  string
	definition *topicDefinition
	connection *Connection
	ctx        context.Context
	cancel     context.CancelFunc
	ready      chan struct{}
	readyOnce  sync.Once
	queue      []*delivery
	delivering bool
}

func (e *subscriptionState) markReady() { e.readyOnce.Do(func() { close(e.ready) }) }

type topicListener struct{ call func(int) }

type subscriptionChange struct {
	listeners []*topicListener
	count     int
}

func (s *Service) Subscribe(connection *Connection, topic, requestID string) (Subscription, error) {
	entry, pending, err := s.beginSubscribe(connection, topic, requestID)
	if err != nil {
		return Subscription{}, err
	}
	if pending != nil {
		<-pending.done
		entry, err = pending.entry, pending.err
		if err != nil {
			return Subscription{}, err
		}
	}
	entry.markReady()
	return entry.value, nil
}

func (s *Service) beginSubscribe(connection *Connection, topic, requestID string) (*subscriptionState, *pendingSubscription, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, nil, serviceClosed()
	}
	if _, ok := s.connections[connection]; !ok {
		return nil, nil, cancelled()
	}
	if err := ValidateTopic(topic); err != nil {
		return nil, nil, err
	}
	definition := s.findTopicLocked(topic)
	if definition == nil {
		return nil, nil, failure("TOPIC_NOT_FOUND", "Realtime topic is not registered.")
	}
	if entry := connection.subscriptions[topic]; entry != nil {
		return entry, nil, nil
	}
	if pending := connection.pending[topic]; pending != nil {
		return nil, pending, nil
	}
	if len(connection.subscriptions)+len(connection.pending) >= s.options.MaxSubscriptionsPerConnection {
		return nil, nil, failure("TOO_MANY_SUBSCRIPTIONS", "Realtime connection has too many subscriptions.")
	}
	ctx, cancel := context.WithCancel(connection.ctx)
	pending := &pendingSubscription{ctx: ctx, cancel: cancel, definition: definition, done: make(chan struct{})}
	connection.pending[topic] = pending
	go s.finishSubscribe(connection, topic, requestID, pending)
	return nil, pending, nil
}

func (s *Service) finishSubscribe(connection *Connection, topic, requestID string, pending *pendingSubscription) {
	defer pending.cancel()
	err := s.Setup(pending.ctx)
	if err == nil {
		err = s.authorize(pending.ctx, connection, pending.definition, topic)
	}
	s.mu.Lock()
	if connection.pending[topic] != pending || pending.ctx.Err() != nil {
		pending.err = cancelled()
		s.mu.Unlock()
		close(pending.done)
		return
	}
	delete(connection.pending, topic)
	if err != nil {
		pending.err = err
		s.mu.Unlock()
		close(pending.done)
		return
	}
	ctx, cancel := context.WithCancel(connection.ctx)
	value := Subscription{ID: newID(), ConnectionID: connection.ID, Topic: topic, CreatedAt: time.Now()}
	if connection.principal != nil {
		value.UserID = connection.principal.UserID
	}
	entry := &subscriptionState{
		value: value, requestID: requestID, connection: connection, definition: pending.definition,
		ctx: ctx, cancel: cancel, ready: make(chan struct{}),
	}
	pending.entry = entry
	connection.subscriptions[topic] = entry
	entries := s.byTopic[topic]
	if entries == nil {
		entries = make(map[*subscriptionState]struct{})
		s.byTopic[topic] = entries
	}
	entries[entry] = struct{}{}
	change := s.subscriptionChangeLocked(topic)
	s.mu.Unlock()
	close(pending.done)
	s.notify(change)
}

func (s *Service) Unsubscribe(connection *Connection, selector SubscriptionSelector) []Subscription {
	s.mu.Lock()
	if _, exists := s.connections[connection]; !exists {
		s.mu.Unlock()
		return nil
	}
	if pending := connection.pending[selector.Topic]; pending != nil {
		pending.cancel()
		delete(connection.pending, selector.Topic)
	}
	var removed []Subscription
	var changes []subscriptionChange
	for topic, entry := range connection.subscriptions {
		if selector.Topic != "" && selector.Topic != topic || selector.SubscriptionID != "" && selector.SubscriptionID != entry.value.ID {
			continue
		}
		removed = append(removed, entry.value)
		change := s.removeSubscriptionLocked(entry)
		if len(change.listeners) != 0 {
			changes = append(changes, change)
		}
	}
	s.mu.Unlock()
	for _, change := range changes {
		s.notify(change)
	}
	return removed
}

func (s *Service) removeSubscriptionLocked(entry *subscriptionState) subscriptionChange {
	topic := entry.value.Topic
	entry.cancel()
	for _, item := range entry.queue {
		s.completeDeliveryLocked(entry, item)
	}
	entry.queue = nil
	delete(entry.connection.subscriptions, topic)
	delete(s.byTopic[topic], entry)
	if len(s.byTopic[topic]) == 0 {
		delete(s.byTopic, topic)
	}
	return s.subscriptionChangeLocked(topic)
}

func (s *Service) unregister(definition *topicDefinition) {
	s.mu.Lock()
	if s.definitions[definition.pattern] != definition {
		s.mu.Unlock()
		return
	}
	delete(s.definitions, definition.pattern)
	var removed []*subscriptionState
	var changes []subscriptionChange
	for connection := range s.connections {
		for topic, pending := range connection.pending {
			if pending.definition == definition {
				pending.cancel()
				delete(connection.pending, topic)
			}
		}
		for _, entry := range connection.subscriptions {
			if entry.definition == definition {
				removed = append(removed, entry)
				change := s.removeSubscriptionLocked(entry)
				if len(change.listeners) != 0 {
					changes = append(changes, change)
				}
			}
		}
	}
	s.mu.Unlock()
	for _, change := range changes {
		s.notify(change)
	}
	for _, entry := range removed {
		s.send(entry.connection, nil, ServerMessage{
			Type: TypeUnsubscribed, ID: entry.requestID, Topic: entry.value.Topic, SubscriptionID: entry.value.ID,
		})
	}
}

func (s *Service) SubscriptionCount(topic string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.byTopic[topic])
}

func (s *Service) OnTopicSubscriptionChange(topic string, callback func(int)) (func(), error) {
	if err := ValidateTopic(topic); err != nil {
		return nil, err
	}
	listener := &topicListener{call: callback}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, serviceClosed()
	}
	if s.listeners[topic] == nil {
		s.listeners[topic] = make(map[*topicListener]struct{})
	}
	s.listeners[topic][listener] = struct{}{}
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.listeners[topic], listener)
		if len(s.listeners[topic]) == 0 {
			delete(s.listeners, topic)
		}
	}, nil
}

func (s *Service) subscriptionChangeLocked(topic string) subscriptionChange {
	listeners := s.listeners[topic]
	if len(listeners) == 0 {
		return subscriptionChange{}
	}
	change := subscriptionChange{count: len(s.byTopic[topic]), listeners: make([]*topicListener, 0, len(listeners))}
	for listener := range listeners {
		change.listeners = append(change.listeners, listener)
	}
	return change
}

func (s *Service) notify(change subscriptionChange) {
	for _, listener := range change.listeners {
		func() {
			defer func() {
				if value := recover(); value != nil {
					s.report(fmt.Errorf("%v", value), "Realtime subscription listener failed.")
				}
			}()
			listener.call(change.count)
		}()
	}
}

// HandleClientMessage accepts the assembled JSON payload irrespective of transport.
func (s *Service) HandleClientMessage(connection *Connection, data []byte) {
	s.handleClientMessage(connection, data, false)
}

func (s *Service) handleClientMessage(connection *Connection, data []byte, asyncSubscribe bool) {
	if connection == nil || connection.service != s || connection.ctx.Err() != nil {
		return
	}
	if len(data) > s.options.MaxMessageBytes {
		s.sendError(connection, "", messageTooLarge())
		return
	}
	message, err := ParseClientMessage(data)
	if err != nil {
		s.sendError(connection, "", err)
		return
	}
	switch message.Type {
	case TypeSubscribe:
		entry, pending, err := s.beginSubscribe(connection, message.Topic, message.ID)
		if pending != nil && asyncSubscribe {
			go s.replySubscribed(connection, message.ID, entry, pending, err)
			return
		}
		s.replySubscribed(connection, message.ID, entry, pending, err)
	case TypeUnsubscribe:
		removed := s.Unsubscribe(connection, SubscriptionSelector{SubscriptionID: message.SubscriptionID, Topic: message.Topic})
		reply := ServerMessage{Type: TypeUnsubscribed, ID: message.ID, SubscriptionID: message.SubscriptionID, Topic: message.Topic}
		if len(removed) != 0 && reply.Topic == "" {
			reply.Topic = removed[0].Topic
		}
		if len(removed) == 1 && reply.SubscriptionID == "" {
			reply.SubscriptionID = removed[0].ID
		}
		s.send(connection, nil, reply)
	case TypePublish:
		s.sendError(connection, message.ID, failure("PUBLISH_FORBIDDEN", "Client publish is not allowed."))
	case TypePing:
		s.send(connection, nil, ServerMessage{Type: TypePong, ID: message.ID})
	}
}

func (s *Service) replySubscribed(connection *Connection, id string, entry *subscriptionState, pending *pendingSubscription, err error) {
	if pending != nil {
		<-pending.done
		entry, err = pending.entry, pending.err
	}
	if err != nil {
		s.sendError(connection, id, err)
		return
	}
	s.send(connection, entry, ServerMessage{Type: TypeSubscribed, ID: id, Topic: entry.value.Topic, SubscriptionID: entry.value.ID})
	entry.markReady()
}

func (s *Service) sendError(connection *Connection, id string, err error) {
	var protocol *ProtocolError
	if !errors.As(err, &protocol) {
		s.report(err, "Realtime operation failed.")
		protocol = failure("REALTIME_ERROR", "Realtime operation failed.")
	}
	if protocol.Code != "SUBSCRIPTION_CANCELLED" {
		s.send(connection, nil, ServerMessage{Type: TypeError, ID: id, Code: protocol.Code, Message: protocol.Message})
	}
}

func (s *Service) send(connection *Connection, entry *subscriptionState, message ServerMessage) bool {
	encoded, err := EncodeServerMessage(message)
	if err != nil {
		s.report(err, "Realtime message encoding failed.")
		return false
	}
	return s.sendEncoded(connection, entry, encoded)
}

func (s *Service) sendEncoded(connection *Connection, entry *subscriptionState, encoded []byte) bool {
	connection.output.Lock()
	s.mu.Lock()
	_, active := s.connections[connection]
	active = active && !s.closed && (entry == nil || connection.subscriptions[entry.value.Topic] == entry)
	s.mu.Unlock()
	if !active {
		connection.output.Unlock()
		return false
	}
	if transport, ok := connection.transport.(interface{ ReadyState() int }); ok && transport.ReadyState() != 1 {
		connection.output.Unlock()
		s.Disconnect(connection)
		return false
	}
	buffered := 0
	if transport, ok := connection.transport.(interface{ BufferedAmount() int }); ok {
		buffered = transport.BufferedAmount()
	}
	if buffered > s.options.MaxBufferedBytesPerConnection-len(encoded) {
		connection.output.Unlock()
		s.terminate(connection, 1013, "realtime send buffer limit")
		return false
	}
	err := connection.transport.Send(encoded)
	connection.output.Unlock()
	if err != nil {
		s.report(err, "Realtime socket send failed.")
		s.terminate(connection, 1011, "realtime send failed")
		return false
	}
	return true
}
