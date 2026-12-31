package demomode

import (
	"context"

	"nocobase.local/server/internal/apierror"
)

type conversationKey struct{}

// ConversationContext admits a host-authorized online conversation persistence
// operation. The extra SQL rules apply only to this operation's context.
func (s *Service) ConversationContext(ctx context.Context) (context.Context, error) {
	if !s.Enabled() {
		return ctx, nil
	}
	if _, err := s.ChatToolPolicy(ctx, ""); err != nil {
		return nil, err
	}
	return context.WithValue(ctx, conversationKey{}, s), nil
}

func (s *Service) conversationAllowed(ctx context.Context, write sqlWrite) bool {
	if ctx.Value(conversationKey{}) != s || write.statement != "insert" && write.statement != "update" {
		return false
	}
	switch write.table {
	case "ag_conversations", "ag_conversation_messages", "ag_runs", "ag_run_usage":
		return true
	default:
		return false
	}
}

// ExecuteChatTool runs only an explicitly declared local read or registered mock.
// Fresh strict SQL scope also applies when a background execution outlives HTTP.
func (s *Service) ExecuteChatTool(ctx context.Context, key string, readOnly bool, mock string, arguments any, run func(context.Context) (any, error)) (any, error) {
	if !s.Enabled() {
		return run(ctx)
	}
	decision, err := s.ChatToolPolicy(ctx, key)
	if err != nil {
		return nil, err
	}
	if decision == "" {
		switch {
		case mock != "":
			decision = "mock"
		case readOnly:
			decision = "read"
		}
	}
	strict := &requestState{owner: s, strict: true}
	defer strict.ended.Store(true)
	ctx = context.WithValue(ctx, requestKey{}, strict)
	switch {
	case decision == "read" && readOnly:
		return run(ctx)
	case decision == "mock" && mock != "":
		return s.InvokeMock(ctx, mock, arguments)
	default:
		return nil, demoError(apierror.FailedPrecondition, "DEMO_TOOL_UNAVAILABLE", "This tool is unavailable in demo chat.")
	}
}
