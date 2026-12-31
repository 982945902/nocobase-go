package realtime

import (
	"context"
	"time"
)

type PublishOptions struct{ UserID string }

type PublishResult struct {
	EventID string `json:"eventId"`
	Topic   string `json:"topic"`
}

type delivery struct {
	encoded []byte
	done    chan struct{}
}

func (s *Service) Publish(ctx context.Context, topic string, payload any, options ...PublishOptions) (PublishResult, error) {
	if err := ValidateTopic(topic); err != nil {
		return PublishResult{}, err
	}
	s.mu.Lock()
	closed := s.closed
	definition := s.findTopicLocked(topic)
	s.mu.Unlock()
	if closed {
		return PublishResult{}, serviceClosed()
	}
	if definition == nil {
		return PublishResult{}, failure("TOPIC_NOT_FOUND", "Realtime topic is not registered.")
	}
	var selected PublishOptions
	if len(options) != 0 {
		selected = options[0]
	}
	return s.publish(ctx, definition, topic, payload, selected)
}

func (s *Service) publish(ctx context.Context, definition *topicDefinition, topic string, payload any, options PublishOptions) (PublishResult, error) {
	s.mu.Lock()
	closed := s.closed
	registered := s.definitions[definition.pattern] == definition
	s.mu.Unlock()
	if closed {
		return PublishResult{}, serviceClosed()
	}
	if !registered {
		return PublishResult{}, failure("TOPIC_CLOSED", "Realtime topic is closed.")
	}
	if definition.options.Audience == AudienceUser && options.UserID == "" {
		return PublishResult{}, failure("USER_AUDIENCE_REQUIRED", "Realtime topic requires a user audience.")
	}
	if definition.options.Audience == AudiencePublic && options.UserID != "" {
		return PublishResult{}, failure("INVALID_AUDIENCE", "Realtime topic does not accept a user audience.")
	}
	if parse := definition.options.ParsePayload; parse != nil {
		parsed, err := parse(payload)
		if err != nil {
			return PublishResult{}, err
		}
		payload = parsed
	}
	snapshot, err := encodeJSON(payload)
	if err != nil {
		return PublishResult{}, failure("INVALID_PAYLOAD", "Realtime payload must contain finite, acyclic JSON data.")
	}
	event := BrokerEvent{
		EventID: newID(), Origin: s.origin, Namespace: s.options.Namespace, Topic: topic,
		UserID: options.UserID, Payload: snapshot, PublishedAt: time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
	}
	if _, err := s.encodeEvent(event); err != nil {
		return PublishResult{}, err
	}
	if err := s.Setup(ctx); err != nil {
		return PublishResult{}, err
	}
	s.mu.Lock()
	registered = !s.closed && s.definitions[definition.pattern] == definition
	s.mu.Unlock()
	if !registered {
		return PublishResult{}, failure("TOPIC_CLOSED", "Realtime topic is closed.")
	}
	err = s.options.Broker.Publish(ctx, event)
	s.mu.Lock()
	if err != nil {
		s.metrics.PublishFailures++
	} else {
		s.metrics.Published++
	}
	s.mu.Unlock()
	if err != nil {
		return PublishResult{}, err
	}
	return PublishResult{EventID: event.EventID, Topic: topic}, nil
}

func (s *Service) encodeEvent(event BrokerEvent) ([]byte, error) {
	encoded, err := EncodeServerMessage(ServerMessage{
		Type: TypeEvent, EventID: event.EventID, Topic: event.Topic, Payload: event.Payload, PublishedAt: event.PublishedAt,
	})
	if err != nil {
		return nil, failure("INVALID_PAYLOAD", "Realtime payload must contain finite, acyclic JSON data.")
	}
	if len(encoded) > s.options.MaxMessageBytes {
		return nil, messageTooLarge()
	}
	return encoded, nil
}

func (s *Service) receive(event BrokerEvent) error {
	s.mu.Lock()
	if s.closed || event.Namespace != s.options.Namespace {
		s.mu.Unlock()
		return nil
	}
	if _, exists := s.recent[event.EventID]; exists {
		s.metrics.Duplicates++
		s.mu.Unlock()
		return nil
	}
	s.recordEventLocked(event.EventID)
	s.metrics.Received++
	definition := s.findTopicLocked(event.Topic)
	if definition == nil || definition.options.Audience == AudiencePublic && event.UserID != "" ||
		definition.options.Audience == AudienceUser && event.UserID == "" {
		s.mu.Unlock()
		return nil
	}
	entries := s.byTopic[event.Topic]
	if len(entries) == 0 {
		s.mu.Unlock()
		return nil
	}
	encoded, err := s.encodeEvent(event)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	var overflowing []*Connection
	for entry := range entries {
		if entry.definition != definition || definition.options.Audience == AudienceUser && entry.value.UserID != event.UserID {
			continue
		}
		if definition.options.Delivery == DeliveryLatest && len(entry.queue) != 0 {
			entry.queue[0].encoded = encoded
			s.metrics.Coalesced++
			continue
		}
		connection := entry.connection
		if connection.queued >= s.options.MaxPendingMessagesPerConnection {
			overflowing = append(overflowing, connection)
			continue
		}
		item := &delivery{encoded: encoded, done: make(chan struct{})}
		entry.queue = append(entry.queue, item)
		connection.queued++
		s.deliveries[item] = struct{}{}
		if !entry.delivering {
			entry.delivering = true
			go s.deliver(entry)
		}
	}
	s.mu.Unlock()
	for _, connection := range overflowing {
		s.terminate(connection, 1013, "realtime delivery backlog")
	}
	return nil
}

func (s *Service) recordEventLocked(eventID string) {
	if len(s.recentOrder) < s.options.MaxRecentEventIDs {
		s.recentOrder = append(s.recentOrder, eventID)
	} else {
		delete(s.recent, s.recentOrder[s.recentNext])
		s.recentOrder[s.recentNext] = eventID
		s.recentNext = (s.recentNext + 1) % len(s.recentOrder)
	}
	s.recent[eventID] = struct{}{}
}

func (s *Service) deliver(entry *subscriptionState) {
	select {
	case <-entry.ready:
	case <-entry.ctx.Done():
	}
	for {
		s.mu.Lock()
		if len(entry.queue) == 0 {
			entry.delivering = false
			s.mu.Unlock()
			return
		}
		item := entry.queue[0]
		entry.queue[0] = nil
		entry.queue = entry.queue[1:]
		s.mu.Unlock()

		change := s.deliverOne(entry, item)

		s.mu.Lock()
		s.completeDeliveryLocked(entry, item)
		s.mu.Unlock()
		s.notify(change)
	}
}

func (s *Service) deliverOne(entry *subscriptionState, item *delivery) subscriptionChange {
	connection := entry.connection
	if entry.ctx.Err() != nil {
		return subscriptionChange{}
	}
	err := s.authorize(entry.ctx, connection, entry.definition, entry.value.Topic)
	if err == nil {
		if s.sendEncoded(connection, entry, item.encoded) {
			s.mu.Lock()
			s.metrics.Delivered++
			s.mu.Unlock()
		}
		return subscriptionChange{}
	}
	s.mu.Lock()
	if connection.subscriptions[entry.value.Topic] != entry {
		s.mu.Unlock()
		return subscriptionChange{}
	}
	change := s.removeSubscriptionLocked(entry)
	s.mu.Unlock()
	s.sendError(connection, entry.requestID, err)
	return change
}

func (s *Service) completeDeliveryLocked(entry *subscriptionState, item *delivery) {
	delete(s.deliveries, item)
	entry.connection.queued--
	close(item.done)
}

// Flush waits for locally admitted deliveries at the time of the call.
func (s *Service) Flush(ctx context.Context) error {
	return s.PendingDeliveries().Wait(ctx)
}

type DeliverySnapshot []<-chan struct{}

func (s *Service) PendingDeliveries() DeliverySnapshot {
	s.mu.Lock()
	work := make(DeliverySnapshot, 0, len(s.deliveries))
	for item := range s.deliveries {
		work = append(work, item.done)
	}
	s.mu.Unlock()
	return work
}

func (work DeliverySnapshot) Wait(ctx context.Context) error {
	for _, done := range work {
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}
