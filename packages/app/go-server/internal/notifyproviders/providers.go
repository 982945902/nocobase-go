package notifyproviders

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"nocobase.local/server/internal/notification"
)

// MailerResolver returns the current settings for a named mailer. An empty name selects the default mailer.
type MailerResolver func(ctx context.Context, name string) (map[string]any, error)

type Transport struct {
	resolveMailer MailerResolver
	httpClient    *http.Client
	now           func() time.Time
}

func New(resolver ...MailerResolver) *Transport {
	t := &Transport{
		httpClient: &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		now:        time.Now,
	}
	if len(resolver) != 0 {
		t.resolveMailer = resolver[0]
	}
	return t
}

func (t *Transport) Send(ctx context.Context, delivery notification.Delivery) error {
	channelType, config := delivery.Channel.Type, delivery.Channel.Config
	if err := t.ValidateConfig(channelType, config); err != nil {
		return failure("INVALID_PROVIDER_CONFIG", "configuration", err.Error(), false, false)
	}
	if channelType == "email" {
		if t.resolveMailer == nil {
			return failure("MAILER_NOT_CONFIGURED", "configuration", "Email channel mailer is not configured.", false, false)
		}
		mailer, err := t.resolveMailer(ctx, text(config["mailer"]))
		if err != nil || mailer == nil {
			return failure("MAILER_NOT_CONFIGURED", "configuration", "Email channel mailer is not available.", false, false)
		}
		channelType, config = text(mailer["provider"]), mailer
		if channelType != "smtp" && channelType != "resend" {
			return failure("INVALID_PROVIDER_CONFIG", "configuration", "Email channel mailer must use SMTP or Resend.", false, false)
		}
		if err := t.ValidateConfig(channelType, config); err != nil {
			return failure("INVALID_PROVIDER_CONFIG", "configuration", err.Error(), false, false)
		}
	}
	switch channelType {
	case "smtp", "resend":
		return t.sendEmail(ctx, channelType, config, delivery)
	case "sms":
		return t.sendSMS(ctx, config, delivery)
	default:
		return t.sendWebhook(ctx, channelType, config, delivery)
	}
}

// Compose turns notification content into the message schema of a built-in channel.
func (t *Transport) Compose(channelType string, content map[string]any, recipient any) map[string]any {
	title, body := text(content["title"]), text(content["body"])
	switch channelType {
	case "email", "smtp", "resend":
		message := map[string]any{"to": recipientValue(recipient, "address"), "subject": title, "text": body}
		if html := text(content["html"]); html != "" {
			message["html"] = html
		}
		return message
	case "sms":
		if strings.TrimSpace(body) == "" {
			body = title
		}
		return map[string]any{
			"to": recipientValue(recipient, "phone"), "template": "notification",
			"params": map[string]any{"title": clip(title, 60, "…"), "body": clip(body, 200, "…")},
		}
	case "feishu-webhook", "dingtalk-webhook", "wecom-webhook":
		if strings.TrimSpace(body) == "" {
			body = title
		}
		message := map[string]any{"title": title, "text": body}
		if target := object(content["target"]); target["type"] == "url" {
			message["target"] = target
		}
		return message
	default:
		return nil
	}
}

func failure(code, category, message string, retryable, unknown bool) error {
	return &notification.DeliveryError{Code: code, Category: category, Message: message, Retryable: retryable, Unknown: unknown}
}

func text(value any) string {
	s, _ := value.(string)
	return s
}

func object(value any) map[string]any {
	m, _ := value.(map[string]any)
	return m
}

func recipientValue(value any, key string) string {
	if s, ok := value.(string); ok {
		return s
	}
	return text(object(value)[key])
}

var errInvalidMessage = errors.New("Provider message is invalid.")
