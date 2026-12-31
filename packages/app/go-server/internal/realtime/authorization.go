package realtime

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

type AuthorizationContext struct {
	Principal *Principal
	Topic     string
	Params    map[string]string
}

type authorizationGate struct {
	mu         sync.Mutex
	maxActive  int
	maxWaiting int
	active     int
	waiting    list.List
}

type authorizationWaiter struct {
	ready    chan struct{}
	position *list.Element
}

func (g *authorizationGate) acquire(ctx context.Context) error {
	g.mu.Lock()
	if err := ctx.Err(); err != nil {
		g.mu.Unlock()
		return err
	}
	if g.active < g.maxActive {
		g.active++
		g.mu.Unlock()
		return nil
	}
	if g.waiting.Len() >= g.maxWaiting {
		g.mu.Unlock()
		return failure("AUTHORIZATION_BUSY", "Realtime authorization capacity is exhausted.")
	}
	waiter := &authorizationWaiter{ready: make(chan struct{})}
	waiter.position = g.waiting.PushBack(waiter)
	g.mu.Unlock()
	select {
	case <-waiter.ready:
		return nil
	case <-ctx.Done():
		g.mu.Lock()
		if waiter.position == nil {
			g.releaseLocked()
		} else {
			g.waiting.Remove(waiter.position)
		}
		g.mu.Unlock()
		return ctx.Err()
	}
}

func (g *authorizationGate) releaseLocked() {
	if first := g.waiting.Front(); first != nil {
		waiter := g.waiting.Remove(first).(*authorizationWaiter)
		waiter.position = nil
		close(waiter.ready)
	} else {
		g.active--
	}
}

func (g *authorizationGate) release() {
	g.mu.Lock()
	g.releaseLocked()
	g.mu.Unlock()
}

func (g *authorizationGate) counts() (int, int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.active, g.waiting.Len()
}

type authorizationResult struct {
	allowed bool
	err     error
}

func (s *Service) checkAuthorization(parent context.Context, callback func(context.Context) (bool, error)) (allowed bool, err error) {
	started := time.Now()
	ctx, cancel := context.WithTimeout(parent, s.options.AuthorizationTimeout)
	defer cancel()
	defer func() {
		if parent.Err() != nil {
			allowed, err = false, cancelled()
		} else if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			allowed, err = false, failure("AUTHORIZATION_TIMEOUT", "Realtime authorization timed out.")
		}
		s.mu.Lock()
		s.metrics.AuthorizationDuration += time.Since(started)
		if !allowed || err != nil {
			s.metrics.AuthorizationFailures++
		}
		if protocol, ok := err.(*ProtocolError); ok && protocol.Code == "AUTHORIZATION_TIMEOUT" {
			s.metrics.AuthorizationTimeouts++
		}
		s.mu.Unlock()
	}()
	if err := s.authorizations.acquire(ctx); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		s.authorizations.release()
		return false, err
	}
	result := make(chan authorizationResult, 1)
	go func() {
		// The callback continues to occupy the slot if it ignores cancellation.
		outcome := callAuthorization(ctx, callback)
		s.authorizations.release()
		result <- outcome
	}()
	select {
	case outcome := <-result:
		return outcome.allowed, outcome.err
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

func callAuthorization(ctx context.Context, callback func(context.Context) (bool, error)) (result authorizationResult) {
	defer func() {
		if value := recover(); value != nil {
			result = authorizationResult{err: fmt.Errorf("authorization callback panicked: %v", value)}
		}
	}()
	if err := ctx.Err(); err != nil {
		return authorizationResult{err: err}
	}
	result.allowed, result.err = callback(ctx)
	return result
}

func (s *Service) authorize(ctx context.Context, connection *Connection, definition *topicDefinition, topic string) error {
	policy := definition.options
	if (policy.Audience == AudienceUser || policy.Authenticated) && connection.principal == nil {
		return failure("AUTHENTICATION_REQUIRED", "Realtime topic requires authentication.")
	}
	if connection.principal != nil && connection.validatePrincipal != nil {
		valid, err := s.checkAuthorization(ctx, connection.validatePrincipal)
		if err != nil {
			return err
		}
		if !valid {
			s.terminate(connection, 1008, "account session expired")
			return failure("AUTHENTICATION_REQUIRED", "Realtime session is no longer valid.")
		}
	}
	if policy.Authorize != nil {
		allowed, err := s.checkAuthorization(ctx, func(ctx context.Context) (bool, error) {
			var principal *Principal
			if connection.principal != nil {
				copy := *connection.principal
				principal = &copy
			}
			return policy.Authorize(ctx, AuthorizationContext{Principal: principal, Topic: topic, Params: definition.params(topic)})
		})
		if err != nil {
			return err
		}
		if !allowed {
			return failure("FORBIDDEN", "Realtime subscription is not allowed.")
		}
	}
	if ctx.Err() != nil {
		return cancelled()
	}
	return nil
}
