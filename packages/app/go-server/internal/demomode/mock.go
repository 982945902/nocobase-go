package demomode

import (
	"context"
	"fmt"
	"slices"

	"nocobase.local/server/internal/apierror"
)

// MockAdapter simulates an application-owned model, tool, or runner call.
type MockAdapter struct {
	ID             string                                  `json:"id"`
	Title          string                                  `json:"title"`
	Kind           string                                  `json:"kind"`
	Scope          string                                  `json:"scope"`
	DefaultEnabled *bool                                   `json:"defaultEnabled,omitempty"`
	Invoke         func(context.Context, any) (any, error) `json:"-"`
}

// RegisterMock registers an adapter during application startup.
func (s *Service) RegisterMock(adapter MockAdapter) error {
	if adapter.ID == "" || len(adapter.ID) > 128 || adapter.Title == "" || adapter.Scope == "" || !slices.Contains([]string{"model", "tool", "runner"}, adapter.Kind) || adapter.Invoke == nil {
		return fmt.Errorf("invalid demo adapter %q", adapter.ID)
	}
	if s.adapters == nil {
		s.adapters = make(map[string]MockAdapter)
	}
	if _, exists := s.adapters[adapter.ID]; exists {
		return fmt.Errorf("demo adapter %q is already registered", adapter.ID)
	}
	s.adapters[adapter.ID] = adapter
	return nil
}

func (s *Service) InvokeMock(ctx context.Context, id string, input any) (any, error) {
	if !s.Enabled() || s.db == nil {
		return nil, demoError(apierror.FailedPrecondition, "DEMO_MOCK_UNAVAILABLE", "This demo call has no enabled adapter.")
	}
	adapter, available := s.adapters[id]
	if !available {
		return nil, demoError(apierror.FailedPrecondition, "DEMO_MOCK_UNAVAILABLE", "This demo call has no enabled adapter.")
	}
	p, err := s.readPolicy(ctx)
	if err != nil {
		return nil, err
	}
	if !p.Mocks[id] {
		return nil, demoError(apierror.FailedPrecondition, "DEMO_MOCK_UNAVAILABLE", "This demo call has no enabled adapter.")
	}
	return adapter.Invoke(ctx, input)
}

// ChatToolPolicy reads the current demo admission policy for application-owned tool wiring.
// An unconfigured tool is denied until an application registers a suitable policy.
func (s *Service) ChatToolPolicy(ctx context.Context, tool string) (string, error) {
	if !s.Enabled() {
		return "", nil
	}
	p, err := s.readPolicy(ctx)
	if err != nil {
		return "", err
	}
	if !p.Chat.Enabled {
		return "", demoError(apierror.FailedPrecondition, "DEMO_CHAT_DISABLED", "Chat is disabled in this demo.")
	}
	return p.Chat.Tools[tool], nil
}
