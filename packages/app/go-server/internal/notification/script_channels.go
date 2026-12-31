package notification

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"strings"
	"time"
)

type scriptChannelInput struct {
	Type, ChannelName, Entry string
	Config, Message, Content map[string]any
	Recipients               []any
	UserIDs                  []string
}

// ScriptChannel provides the operations used by the isolated notification service's channel classes.
func (s *Service) ScriptChannel(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	var input scriptChannelInput
	if len(raw) != 0 && json.Unmarshal(raw, &input) != nil {
		return nil, errors.New("invalid notification channel request")
	}
	if method == "types" {
		types := make([]map[string]any, 0)
		for _, kind := range s.registry.allTypes() {
			meta := s.registry.metadata(kind)
			meta["reachesUsers"] = s.resolvesUsers(Channel{Type: kind})
			types = append(types, meta)
		}
		return types, nil
	}
	data, _, err := s.settings(ctx)
	if err != nil {
		return nil, errors.New("could not read notification settings")
	}
	channels := s.channels(data)
	if method == "configs" {
		result := make(map[string]any, len(channels))
		for name, c := range channels {
			entry := map[string]any{"type": c.Type, "enabled": c.Enabled, "hostChannelName": name}
			if c.Type == "email" {
				if mailer := text(c.Config["mailer"]); mailer != "" {
					entry["mailer"] = mailer
				}
			}
			result[name] = entry
		}
		return result, nil
	}
	if method == "settings" {
		if input.Entry == "" {
			return []string{}, nil
		}
		invitation, usesMailer, err := s.invitationEmailSelection(ctx, data)
		if err != nil {
			return nil, errors.New("could not read notification mailer usage")
		}
		if !usesMailer {
			invitation = ""
		}
		// The TS settings handler counts notification channels itself.
		return s.mailerUsers(data, nil, input.Entry, "", invitation), nil
	}
	name := input.ChannelName
	if name == "" {
		name = text(input.Config["hostChannelName"])
	}
	c, stored := channels[name]
	if stored && input.Type != "" && c.Type != input.Type {
		return nil, missingChannel()
	}
	if !stored {
		c = Channel{Name: name, Type: input.Type, Enabled: input.Config["enabled"] != false, Config: input.Config}
	}
	tr := s.registry.transport(c.Type)
	if tr == nil {
		return nil, missingChannel()
	}
	switch method {
	case "channel":
		if !stored {
			return nil, missingChannel()
		}
		return s.channelConfigView(data, c, s.registry.metadata(c.Type), false), nil
	case "validateConfig":
		// Actual mutation candidates are validated by the host after resolving their credentials.
		if stored && c.Enabled && s.validateChannel(c, data) != nil {
			return nil, errors.New("notification channel configuration is invalid")
		}
		return nil, nil
	case "summary":
		return s.scriptChannelSummary(ctx, c, tr)
	case "resendIdempotency":
		return c.Type == "resend" || c.Type == "email" && text(s.namedAccountMailer(data, s.emailConfigEntry(data, c))["provider"]) == "resend", nil
	case "diagnose":
		return s.scriptChannelIssues(ctx, c, tr)
	case "compose":
		return s.scriptComposeChannel(ctx, c, input.Content, input.Recipients)
	case "resolveUsers":
		if c.Type == "sms" {
			result, err := s.resolveSMS(ctx, c, input.UserIDs)
			if err != nil {
				return nil, errors.New("could not resolve notification recipients")
			}
			return result, nil
		}
		result := make(map[string][]any)
		for _, id := range input.UserIDs {
			recipients, err := s.recipients(ctx, c, id)
			if err != nil {
				return nil, errors.New("could not resolve notification recipients")
			}
			if len(recipients) != 0 {
				result[id] = recipients
			}
		}
		return result, nil
	case "validateMessage":
		var recipients []any
		message := input.Message
		if v, ok := tr.(interface {
			ValidateContext(context.Context, map[string]any) (map[string]any, []any, error)
		}); ok {
			message, recipients, err = v.ValidateContext(ctx, message)
		} else if v, ok := tr.(messageValidator); ok {
			recipients, err = v.ValidateMessage(c.Type, c.Config, message)
		} else if recipient := message["to"]; recipient != nil {
			recipients = []any{recipient}
		}
		if err != nil || len(recipients) == 0 {
			return nil, errors.New("invalid notification message or recipients")
		}
		if _, localInbox := tr.(inboxTransport); localInbox {
			inboxRecipients := make([]any, 0, len(recipients))
			for _, recipient := range recipients {
				inboxRecipients = append(inboxRecipients, map[string]any{"userId": recipient})
			}
			recipients = inboxRecipients
		}
		return map[string]any{"message": message, "recipients": recipients}, nil
	default:
		return nil, errors.New("unknown notification channel operation")
	}
}

func (s *Service) scriptComposeChannel(ctx context.Context, c Channel, content map[string]any, recipients []any) (any, error) {
	var first any
	if len(recipients) != 0 {
		first = recipients[0]
	}
	message, err := s.compose(ctx, c, content, first)
	if err != nil || message == nil {
		return nil, errors.New("could not compose notification channel message")
	}
	if _, localInbox := s.registry.transport(c.Type).(inboxTransport); localInbox {
		message = maps.Clone(message)
		delete(message, "key")
		if strings.TrimSpace(text(message["body"])) == "" {
			message["body"] = message["title"]
		}
		if source, ok := message["source"].(map[string]any); ok {
			normalized := map[string]any{"type": source["type"]}
			if id := text(source["referenceId"]); id != "" {
				normalized["id"] = id
			}
			message["source"] = normalized
		}
	} else if len(recipients) < 2 {
		return message, nil
	}
	var key string
	switch s.registry.family(c.Type) {
	case "email":
		key = "address"
	case "sms":
		key = "phone"
	case "in-app":
		key = "userId"
	case "web-push":
		message["to"] = recipients
		return message, nil
	default:
		return message, nil
	}
	to := make([]string, 0, len(recipients))
	for _, recipient := range recipients {
		object, _ := recipient.(map[string]any)
		to = append(to, text(object[key]))
	}
	message["to"] = to
	return message, nil
}

func (s *Service) scriptChannelSummary(ctx context.Context, c Channel, tr Transport) ([]map[string]any, error) {
	if provider, ok := tr.(interface {
		SummaryContext(context.Context, string, map[string]any) ([]map[string]any, error)
	}); ok {
		return provider.SummaryContext(ctx, c.Type, c.Config)
	}
	if s.providers != nil && s.registry.metadata(c.Type)["contributor"] == ProvidersPlugin {
		return s.providers.ChannelSummary(ctx, s.options.ProviderTransport.SummaryInput(c.Type, c.Config))
	}
	return []map[string]any{}, nil
}

func (s *Service) scriptChannelIssues(ctx context.Context, c Channel, tr Transport) ([]map[string]any, error) {
	issues := []map[string]any{}
	switch {
	case c.Type == "sms" && s.providers != nil:
		diagnostics, err := s.providers.DiagnoseSMS(ctx, s.registry.smsDirectory() != nil, notificationTemplates(c))
		if err != nil {
			return nil, errors.New("could not diagnose SMS configuration")
		}
		for _, issue := range diagnostics {
			issues = append(issues, map[string]any{"message": issue.Message, "blocksTest": issue.BlocksTest})
		}
	case c.Type == "web-push":
		summary, err := s.scriptChannelSummary(ctx, c, tr)
		if err != nil {
			return nil, errors.New("could not diagnose browser push configuration")
		}
		return pushChannelIssues(summary), nil
	case c.Type == "dingtalk-webhook" && text(c.Config["secret"]) == "":
		issues = append(issues, channelIssue("No signing secret is set. A DingTalk robot with signing turned on rejects every message without it: set secret to the robot's signing secret, or protect the robot with keywords or an IP allowlist instead.", false))
	case s.registry.family(c.Type) == "email" && s.options.AccountMailConfig != nil && s.options.AccountMailConfig.App.PublicOrigin == "":
		issues = append(issues, channelIssue("Set app.publicOrigin or APP_PUBLIC_ORIGIN to include links to this app in emails.", false))
	}
	return issues, nil
}

// SubmitScriptDelivery runs outside the VM after the host grants the current job one submission.
// It reads the payload and its routing from storage, accepting only attempt identity from the VM.
func (s *Service) SubmitScriptDelivery(ctx context.Context, deliveryID string, raw json.RawMessage) (any, error) {
	var input struct {
		DeliveryID, NotificationID, AttemptID, ChannelName, ProviderType string
		Deadline                                                       time.Time
	}
	if json.Unmarshal(raw, &input) != nil || deliveryID == "" || input.DeliveryID != deliveryID || input.NotificationID == "" || input.AttemptID == "" || input.ChannelName == "" || input.ProviderType == "" || input.Deadline.IsZero() {
		return nil, errors.New("invalid notification delivery submission")
	}
	now := time.Now()
	if !input.Deadline.After(now) {
		return scriptDeliveryFailure("PROVIDER_TIMEOUT", "timeout", false, false), nil
	}
	var d Delivery
	var kind, sourceID sql.NullString
	var started, lease dbTimestamp
	var recipient, message []byte
	err := s.db.QueryRowContext(ctx, `SELECT n."kind",n."source_type",n."source_reference_id",d."recipient_snapshot",d."message_snapshot",a."started_at",d."lease_expires_at"`+deliveryJoin+`
 JOIN "notification_delivery_attempts" a ON a."delivery_id"=d."id" AND a."sequence"=d."attempt_count" AND a."provider_type"=d."provider_type"
 WHERE d."id"=? AND d."notification_id"=? AND d."channel_name"=? AND d."provider_type"=? AND d."status"='submitting'
 AND d."lease_token"<>'' AND d."lease_expires_at">? AND a."id"=? AND a."status"='submitting' AND a."finished_at" IS NULL`,
		deliveryID, input.NotificationID, input.ChannelName, input.ProviderType, s.dbTime(now), input.AttemptID,
	).Scan(&kind, &d.SourceType, &sourceID, &recipient, &message, &started, &lease)
	if errors.Is(err, sql.ErrNoRows) {
		return scriptDeliveryFailure("DELIVERY_LEASE_EXPIRED", "unknown", false, true), nil
	}
	if err != nil {
		return scriptDeliveryFailure("INVALID_SNAPSHOT", "storage", false, false), nil
	}
	startedAt, startedErr := time.Parse(time.RFC3339Nano, string(started))
	leaseEnd, leaseErr := time.Parse(time.RFC3339Nano, string(lease))
	deadline := input.Deadline
	if leaseEnd.Before(deadline) {
		deadline = leaseEnd
	}
	checkedAt := time.Now()
	if startedErr != nil || leaseErr != nil || startedAt.After(checkedAt) || !deadline.After(checkedAt) {
		return scriptDeliveryFailure("DELIVERY_LEASE_EXPIRED", "unknown", false, true), nil
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	data, _, err := s.settings(ctx)
	if err != nil {
		return scriptDeliveryFailure("INVALID_PROVIDER_CONFIG", "configuration", false, false), nil
	}
	channel, ok := s.channels(data)[input.ChannelName]
	transport := s.registry.transport(input.ProviderType)
	if !ok || !channel.Enabled || channel.Type != input.ProviderType || transport == nil || s.validateChannel(channel, data) != nil {
		return scriptDeliveryFailure("CHANNEL_UNAVAILABLE", "channel", false, false), nil
	}
	plain, err := s.openMessage(deliveryID, message)
	var snapshot messageSnapshot
	if err != nil || json.Unmarshal(recipient, &d.Recipient) != nil || d.Recipient == nil || json.Unmarshal(plain, &snapshot) != nil {
		return scriptDeliveryFailure("INVALID_SNAPSHOT", "storage", false, false), nil
	}
	d.ID, d.IdempotencyKey, d.NotificationID = deliveryID, deliveryID, input.NotificationID
	d.Channel, d.Kind, d.SourceID = channel, kind.String, sourceID.String
	d.Message, d.Context = snapshot.Message, snapshot.Context
	if d.Message == nil {
		if json.Unmarshal(plain, &d.Message) != nil || d.Message == nil {
			return scriptDeliveryFailure("INVALID_SNAPSHOT", "storage", false, false), nil
		}
	}
	if snapshot.Direct {
		d.applyMessageSource()
	}
	if ctx.Err() != nil {
		return scriptDeliveryFailure("DELIVERY_LEASE_EXPIRED", "unknown", false, true), nil
	}
	if err := transport.Send(ctx, d); err != nil {
		var failure *DeliveryError
		if errors.As(err, &failure) && failure != nil {
			return scriptDeliveryFailure(failure.Code, failure.Category, failure.Retryable, failure.Unknown), nil
		}
		return scriptDeliveryFailure("PROVIDER_ERROR", "provider", false, true), nil
	}
	return map[string]string{"status": "accepted"}, nil
}

func scriptDeliveryFailure(code, category string, retryable, unknown bool) map[string]any {
	code, category, message := safeFailure(code, category)
	failure := map[string]string{"category": category, "message": message}
	if code != "" {
		failure["code"] = code
	}
	if unknown {
		return map[string]any{"status": "submission_unknown", "error": failure}
	}
	disposition := "never"
	if retryable {
		disposition = "same_provider"
	}
	return map[string]any{"status": "failed", "error": failure, "disposition": disposition}
}
