package tsroutes

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"nocobase.local/server/internal/realtime"
	"nocobase.local/server/internal/script"
)

const (
	maxRealtimeResources = 128
	maxTimers            = 128
	minInterval          = 10 * time.Millisecond
	maxTimerDelay        = 2147483647 * time.Millisecond
)

type realtimeBridge struct {
	service  *realtime.Service
	instance script.Instance

	mu        sync.Mutex
	stopping  bool
	workers   sync.WaitGroup
	timers    map[uint64]func()
	listeners map[uint64]func()
	resources map[uint64]realtimeResource
	topics    map[string]uint64
	pending   map[string]pendingAuthorization
}

type realtimeResource struct {
	close  func()
	family *realtime.TopicFamily
	topic  *realtime.Topic
}

type realtimeAuthorizationKey struct{}

type pendingAuthorization struct {
	ctx  context.Context
	done chan authorizationDecision
}

type authorizationDecision struct {
	Allowed bool
	Failed  bool
}

type callbackInput struct {
	Kind      string            `json:"kind"`
	ID        uint64            `json:"id"`
	Topic     string            `json:"topic,omitempty"`
	Params    map[string]string `json:"params,omitempty"`
	UserID    string            `json:"userId,omitempty"`
	SessionID string            `json:"sessionId,omitempty"`
	Ticket    string            `json:"ticket,omitempty"`
}

func newRealtimeBridge(service *realtime.Service) *realtimeBridge {
	return &realtimeBridge{
		service: service, timers: make(map[uint64]func()), listeners: make(map[uint64]func()),
		resources: make(map[uint64]realtimeResource), topics: make(map[string]uint64),
		pending: make(map[string]pendingAuthorization),
	}
}

func (b *realtimeBridge) invoke(ctx context.Context, input callbackInput) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil && input.Kind != "abort" {
		return nil, err
	}
	b.mu.Lock()
	stopping := b.stopping
	b.mu.Unlock()
	if stopping {
		return nil, script.ErrClosed
	}
	raw, err := json.Marshal(struct {
		Callback callbackInput `json:"callback"`
	}{input})
	if err != nil {
		return nil, err
	}
	// A subscriber leaving must not interrupt and invalidate the shared VM.
	// The instance still applies its execution deadline to the callback.
	parent := context.WithoutCancel(ctx)
	if input.Kind == "authorize" || input.Kind == "abort" {
		parent = context.WithValue(script.Callback(parent), realtimeAuthorizationKey{}, ctx)
	} else if input.Kind == "timer" {
		parent = script.Callback(parent)
	}
	return invokeService(parent, b.instance, raw)
}

// Only the decision waits for the policy. The VM stays available to dispatch
// timers, other subscriptions and the AbortSignal for this particular check.
func (b *realtimeBridge) authorize(ctx context.Context, input callbackInput) (bool, error) {
	input.Ticket = rand.Text()
	check := pendingAuthorization{ctx: ctx, done: make(chan authorizationDecision, 1)}
	b.mu.Lock()
	b.pending[input.Ticket] = check
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		delete(b.pending, input.Ticket)
		b.mu.Unlock()
	}()
	if _, err := b.invoke(ctx, input); err != nil {
		return false, err
	}
	select {
	case result := <-check.done:
		if result.Failed {
			return false, errors.New("TS realtime authorization failed")
		}
		return result.Allowed, ctx.Err()
	case <-ctx.Done():
		_, err := b.invoke(ctx, callbackInput{Kind: "abort", Ticket: input.Ticket})
		return false, errors.Join(ctx.Err(), err)
	}
}

func (b *realtimeBridge) call(ctx context.Context, method string, payload json.RawMessage) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if method == "runtime.randomUUID" {
		var bytes [16]byte
		rand.Read(bytes[:])
		bytes[6] = bytes[6]&0x0f | 0x40
		bytes[8] = bytes[8]&0x3f | 0x80
		return json.Marshal(fmt.Sprintf("%x-%x-%x-%x-%x", bytes[:4], bytes[4:6], bytes[6:8], bytes[8:10], bytes[10:]))
	}
	if b.instance == nil {
		return nil, errors.New("TS callbacks require a booting application")
	}
	if method == "runtime.setTimer" || method == "runtime.clearTimer" {
		return b.timer(method, payload)
	}
	if b.service == nil {
		return nil, errors.New("TS plugin realtime is unavailable")
	}
	var input struct {
		ID     uint64
		Ticket string
		authorizationDecision
		Topic         string
		UserID        string
		SessionID     string
		Payload       json.RawMessage
		Params        map[string]string
		Audience      realtime.Audience
		Delivery      realtime.Delivery
		Authenticated bool
		Authorize     bool
		Family        bool
	}
	if err := json.Unmarshal(payload, &input); err != nil {
		return nil, err
	}
	var result any
	var err error
	switch method {
	case "realtime.cancelled", "realtime.complete":
		b.mu.Lock()
		check, ok := b.pending[input.Ticket]
		b.mu.Unlock()
		if method == "realtime.cancelled" {
			return json.Marshal(!ok || check.ctx.Err() != nil)
		}
		if ok {
			select {
			case check.done <- input.authorizationDecision:
			default:
			}
		}
	case "realtime.define":
		options := realtime.TopicOptions{Audience: input.Audience, Delivery: input.Delivery, Authenticated: input.Authenticated}
		if input.Authorize {
			options.Authorize = func(ctx context.Context, authorization realtime.AuthorizationContext) (bool, error) {
				callback := callbackInput{Kind: "authorize", ID: input.ID, Topic: authorization.Topic, Params: authorization.Params}
				if authorization.Principal != nil {
					callback.UserID = authorization.Principal.UserID
					callback.SessionID = authorization.Principal.SessionID
				}
				return b.authorize(ctx, callback)
			}
		}
		err = b.define(input.ID, input.Topic, options, input.Family)
	case "realtime.close":
		b.closeResource(input.ID)
	case "realtime.resolve":
		result, err = b.resolve(input.Topic)
	case "realtime.publish":
		if input.Payload == nil {
			return nil, errors.New("realtime payload must serialize to JSON")
		}
		if input.ID == 0 {
			input.ID, err = b.resolve(input.Topic)
			if err != nil {
				return nil, err
			}
		}
		resource, ok := b.resources[input.ID]
		if !ok {
			return nil, errors.New("TS realtime topic is closed")
		}
		switch {
		case resource.family != nil && input.Topic != "":
			if !resource.family.Matches(input.Topic) {
				return nil, errors.New("TS realtime topic does not match the registered family")
			}
			result, err = b.service.Publish(ctx, input.Topic, input.Payload, realtime.PublishOptions{UserID: input.UserID})
		case resource.family != nil:
			result, err = resource.family.Publish(ctx, input.Params, input.Payload)
		case input.UserID != "":
			result, err = resource.topic.PublishFor(ctx, input.UserID, input.Payload)
		default:
			result, err = resource.topic.Publish(ctx, input.Payload)
		}
	case "realtime.familyTopic":
		resource := b.resources[input.ID]
		if resource.family == nil {
			return nil, errors.New("TS realtime topic family is closed")
		}
		result, err = resource.family.Topic(input.Params)
	case "realtime.count", "realtime.listen":
		if _, err := b.resolve(input.Topic); err != nil {
			return nil, err
		}
		if method == "realtime.count" {
			result = b.service.SubscriptionCount(input.Topic)
		} else {
			err = b.listen(input.ID, input.Topic)
		}
	case "realtime.unlisten":
		b.removeWorker(b.listeners, input.ID)
	case "realtime.disconnectUser", "realtime.disconnectSession":
		owns := func(topic string) bool {
			_, err := b.resolve(topic)
			return err == nil
		}
		if method == "realtime.disconnectUser" {
			result, err = b.service.DisconnectSubscribedUser(ctx, input.UserID, owns)
		} else {
			result, err = b.service.DisconnectSubscribedSession(ctx, input.SessionID, owns)
		}
	case "realtime.setup":
		err = b.service.Setup(ctx)
	case "realtime.flush":
		pending := b.service.PendingDeliveries()
		if len(pending) > 0 {
			return script.Await(ctx, pending.Wait)
		}
	case "realtime.diagnostics":
		d := b.service.Diagnostics()
		result = map[string]any{
			"connections": d.Connections, "subscriptions": d.Subscriptions, "pendingSubscriptions": d.PendingSubscriptions,
			"queuedDeliveries": d.QueuedDeliveries, "activeAuthorizations": d.ActiveAuthorizations, "waitingAuthorizations": d.WaitingAuthorizations,
			"authorizationTimeouts": d.AuthorizationTimeouts, "authorizationFailures": d.AuthorizationFailures,
			"authorizationDurationMs": float64(d.AuthorizationDuration) / float64(time.Millisecond),
			"published":               d.Published, "publishFailures": d.PublishFailures, "received": d.Received, "duplicates": d.Duplicates,
			"coalesced": d.Coalesced, "delivered": d.Delivered, "brokerState": d.BrokerState,
		}
	default:
		return nil, fmt.Errorf("unsupported TS realtime host method %q", method)
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(result)
}

func (b *realtimeBridge) resolve(topic string) (uint64, error) {
	if id := b.topics[topic]; id != 0 {
		return id, nil
	}
	for id, resource := range b.resources {
		if resource.family != nil && resource.family.Matches(topic) {
			return id, nil
		}
	}
	return 0, errors.New("TS realtime topic is not registered by this plugin")
}

// Resource maps are accessed by the serialized VM, and by teardown after it closes.
func (b *realtimeBridge) define(id uint64, name string, options realtime.TopicOptions, family bool) error {
	if id == 0 || b.resources[id].close != nil || len(b.resources) >= maxRealtimeResources {
		return errors.New("TS realtime topic capacity exhausted or invalid topic handle")
	}
	if family {
		topic, err := b.service.DefineTopicFamily(name, options)
		if err != nil {
			return err
		}
		b.resources[id] = realtimeResource{close: topic.Close, family: topic}
	} else {
		topic, err := b.service.DefineTopic(name, options)
		if err != nil {
			return err
		}
		b.topics[name] = id
		b.resources[id] = realtimeResource{close: topic.Close, topic: topic}
	}
	return nil
}

func (b *realtimeBridge) closeResource(id uint64) {
	if resource, exists := b.resources[id]; exists {
		delete(b.resources, id)
		if resource.topic != nil {
			delete(b.topics, resource.topic.Name())
		}
		resource.close()
	}
}

func (b *realtimeBridge) listen(id uint64, topic string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.stopping || id == 0 || b.listeners[id] != nil || len(b.listeners) >= maxRealtimeResources {
		return errors.New("TS realtime listener capacity exhausted or invalid listener handle")
	}
	changes := make(chan struct{}, 1)
	stop := make(chan struct{})
	unlisten, err := b.service.OnTopicSubscriptionChange(topic, func(int) {
		select {
		case changes <- struct{}{}:
		default:
		}
	})
	if err != nil {
		return err
	}
	b.listeners[id] = func() { unlisten(); close(stop) }
	b.workers.Go(func() {
		for {
			select {
			case <-stop:
				return
			case <-changes:
				if !b.runCallback(callbackInput{Kind: "subscription", ID: id, Topic: topic}) {
					return
				}
			}
		}
	})
	return nil
}

func (b *realtimeBridge) timer(method string, payload json.RawMessage) (json.RawMessage, error) {
	var input struct {
		ID     uint64
		Delay  int64
		Repeat bool
	}
	if err := json.Unmarshal(payload, &input); err != nil {
		return nil, err
	}
	if method == "runtime.clearTimer" {
		b.removeWorker(b.timers, input.ID)
		return json.RawMessage("null"), nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.stopping || input.ID == 0 || b.timers[input.ID] != nil || len(b.timers) >= maxTimers {
		return nil, errors.New("TS timer capacity exhausted or invalid timer handle")
	}
	delay := time.Duration(min(max(input.Delay, 1), maxTimerDelay.Milliseconds())) * time.Millisecond
	if input.Repeat {
		delay = max(delay, minInterval)
	}
	stop := make(chan struct{})
	b.timers[input.ID] = func() { close(stop) }
	b.workers.Go(func() {
		defer b.removeWorker(b.timers, input.ID)
		timer := time.NewTimer(delay)
		defer timer.Stop()
		for {
			select {
			case <-stop:
				return
			case <-timer.C:
				if !b.runCallback(callbackInput{Kind: "timer", ID: input.ID}) || !input.Repeat {
					return
				}
				timer.Reset(delay)
			}
		}
	})
	return json.RawMessage("null"), nil
}

func (b *realtimeBridge) runCallback(input callbackInput) bool {
	_, err := b.invoke(context.Background(), input)
	if err != nil && !errors.Is(err, script.ErrClosed) {
		// Plugin exceptions can contain application data. Keep asynchronous logs generic.
		slog.Warn("TS plugin background callback failed", "kind", input.Kind)
	}
	return !errors.Is(err, script.ErrClosed)
}

func (b *realtimeBridge) removeWorker(workers map[uint64]func(), id uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if stop := workers[id]; stop != nil {
		delete(workers, id)
		stop()
	}
}

func (b *realtimeBridge) stop() {
	b.mu.Lock()
	b.stopping = true
	for _, workers := range []map[uint64]func(){b.timers, b.listeners} {
		for id, stop := range workers {
			delete(workers, id)
			stop()
		}
	}
	b.mu.Unlock()
	b.workers.Wait()
}

func (b *realtimeBridge) close() {
	for id := range b.resources {
		b.closeResource(id)
	}
}
