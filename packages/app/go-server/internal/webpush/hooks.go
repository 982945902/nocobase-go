package webpush

import (
	"context"
	"errors"
	"slices"
	"sync"
)

// BeforeSendHook may amend the payload or skip a push after its current device has been resolved.
type BeforeSendHook func(ctx context.Context, userID, deviceID string, hookContext any) (changes map[string]any, send bool, err error)

// AfterSubscribeHook runs after an authenticated device has been saved.
type AfterSubscribeHook func(ctx context.Context, userID, deviceID string) error

type subscriptionHook struct {
	name string
	run  AfterSubscribeHook
}

// BeforeSend binds a hook name to an application-local delivery policy.
func (s *Service) BeforeSend(name string, hook BeforeSendHook) (func(), error) {
	s.hooksMu.Lock()
	defer s.hooksMu.Unlock()
	if hook == nil || s.beforeSend[name] != nil {
		return nil, errors.New("invalid or duplicate Web Push delivery hook")
	}
	s.beforeSend[name] = hook
	return sync.OnceFunc(func() {
		s.hooksMu.Lock()
		defer s.hooksMu.Unlock()
		delete(s.beforeSend, name)
	}), nil
}

// AfterSubscribe registers an application-local callback in subscription order.
func (s *Service) AfterSubscribe(name string, hook AfterSubscribeHook) (func(), error) {
	s.hooksMu.Lock()
	defer s.hooksMu.Unlock()
	if hook == nil || slices.ContainsFunc(s.afterSubscribe, func(entry subscriptionHook) bool { return entry.name == name }) {
		return nil, errors.New("invalid or duplicate Web Push subscription hook")
	}
	s.afterSubscribe = append(s.afterSubscribe, subscriptionHook{name, hook})
	return sync.OnceFunc(func() {
		s.hooksMu.Lock()
		defer s.hooksMu.Unlock()
		index := slices.IndexFunc(s.afterSubscribe, func(entry subscriptionHook) bool { return entry.name == name })
		s.afterSubscribe = slices.Delete(s.afterSubscribe, index, index+1)
	}), nil
}

func (s *Service) subscribe(ctx context.Context, userID string, input saveInput, publicKey string, limit int) (device, error) {
	saved, err := s.save(ctx, userID, input, publicKey, limit)
	if err != nil {
		return saved, err
	}
	s.hooksMu.RLock()
	hooks := slices.Clone(s.afterSubscribe)
	s.hooksMu.RUnlock()
	for _, hook := range hooks {
		if err := hook.run(ctx, userID, saved.ID); err != nil {
			return saved, err
		}
	}
	return saved, nil
}

func (s *Service) preparePush(ctx context.Context, row subscriptionRow, message pushMessage) (pushMessage, bool, error) {
	if message.Hook == nil {
		return message, true, nil
	}
	s.hooksMu.RLock()
	hook := s.beforeSend[message.Hook.name]
	s.hooksMu.RUnlock()
	if hook == nil {
		return message, false, deliveryError("PUSH_HOOK_UNAVAILABLE", "provider", "Web Push authorization hook unavailable.")
	}
	changes, send, err := hook(ctx, row.userID, row.ID, message.Hook.context)
	if err != nil || !send || len(changes) == 0 {
		return message, send, err
	}
	fields := map[string]any{
		"title": message.Title, "body": message.Body, "url": message.URL, "dedupeKey": message.DedupeKey,
		"ttl": message.TTL, "urgency": message.Urgency, "requireDelivery": message.RequireDelivery,
	}
	if message.Badge != nil {
		fields["badge"] = *message.Badge
	}
	if message.BadgeVersion != nil {
		fields["badgeVersion"] = *message.BadgeVersion
	}
	if message.BadgeScope != nil {
		fields["badgeScope"] = *message.BadgeScope
	}
	for key, value := range changes {
		fields[key] = value
	}
	prepared, err := s.parseMessage(fields)
	if err != nil {
		return message, false, deliveryError("PUSH_PAYLOAD_INVALID", "provider", "Web Push payload or click URL is invalid.")
	}
	return prepared, true, nil
}
