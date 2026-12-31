package chat

import (
	"net/http"

	"nocobase.local/server/internal/apierror"
)

func runnerUnavailableInDemo() error {
	return apierror.New(apierror.Options{Status: apierror.FailedPrecondition, Domain: "demoMode", Reason: "DEMO_MOCK_UNAVAILABLE", Message: "This demo call has no enabled adapter."})
}

// demoRequest grants the narrowly scoped persistence allowance only for an
// authenticated person's own online conversation operations.
func (s *service) demoRequest(r *http.Request, actor actor, route string) (*http.Request, error) {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return r, nil
	}
	const conversation = "/conversations/{conversationId}"
	switch route {
	case "/chatAttachments", "/chatAttachments/{attachmentId}":
		return nil, apierror.New(apierror.Options{Status: apierror.FailedPrecondition, Domain: "demoMode", Reason: "DEMO_TOOL_UNAVAILABLE", Message: "Attachments are unavailable in demo chat."})
	case "/conversations":
		if actor.runID != "" {
			return nil, runnerUnavailableInDemo()
		}
	case conversation:
		if r.Method != http.MethodPatch {
			return r, nil
		}
		fallthrough
	case conversation + "/config", conversation + "/messages", conversation + "/approval", conversation + "/stop", conversation + "/finalize", conversation + "/markRead", conversation + "/markSeen":
		if actor.runID != "" {
			return nil, runnerUnavailableInDemo()
		}
		c, err := owned(r.Context(), s.h.DB, queryID(r), actor.id)
		if err != nil {
			return nil, err
		}
		if c.mode != "online" {
			return nil, runnerUnavailableInDemo()
		}
	case conversation + "/queue", conversation + "/resend", conversation + "/switchAgent", conversation + "/switchRunner":
		return nil, runnerUnavailableInDemo()
	default:
		return r, nil
	}
	ctx, err := s.options.Demo.ConversationContext(r.Context())
	if err != nil {
		return nil, err
	}
	return r.WithContext(ctx), nil
}
