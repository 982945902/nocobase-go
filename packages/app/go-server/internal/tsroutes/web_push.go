package tsroutes

import (
	"context"
	"errors"
	"maps"

	"nocobase.local/server/internal/notification"
	"nocobase.local/server/internal/tsquery"
	"nocobase.local/server/internal/webpush"
)

type pushCallKey struct{}

type pushTransport struct {
	*webpush.Service
	runtime *serviceRuntime
}

func (t pushTransport) invoke(ctx context.Context, input map[string]any, result any) error {
	return t.runtime.invokeJSON(ctx, map[string]any{"webPush": input}, result)
}

func (t pushTransport) ResolveUser(ctx context.Context, user string) ([]any, error) {
	var recipients []any
	err := t.invoke(ctx, map[string]any{"operation": "resolve", "userId": user}, &recipients)
	return recipients, err
}

func (t pushTransport) ComposeContext(ctx context.Context, content map[string]any, recipient any) (map[string]any, error) {
	var message map[string]any
	err := t.invoke(ctx, map[string]any{"operation": "compose", "message": content, "recipient": recipient}, &message)
	return message, err
}

func (t pushTransport) ValidateContext(ctx context.Context, message map[string]any) (map[string]any, []any, error) {
	var result struct {
		Message    map[string]any
		Recipients []any
	}
	err := t.invoke(ctx, map[string]any{"operation": "validate", "message": message}, &result)
	return result.Message, result.Recipients, err
}

func (t pushTransport) Send(ctx context.Context, d notification.Delivery) error {
	target, _ := d.Recipient.(map[string]any)
	id, _ := target["id"].(string)
	user, _ := target["userId"].(string)
	if user == "" || id == "" {
		return errors.New("invalid push recipient")
	}
	message := d.Message
	if _, explicit := message["to"]; !explicit {
		content := maps.Clone(message)
		content["kind"] = d.Kind
		key := d.IdempotencyKey
		if key == "" {
			key = d.NotificationID
		}
		content["key"] = key
		var err error
		message, err = t.ComposeContext(ctx, content, d.Recipient)
		if err != nil {
			return err
		}
	}
	ctx = context.WithValue(ctx, pushCallKey{}, &webpush.Invocation{UserID: user, DeviceID: id})
	var result struct {
		Status, Disposition string
		Error               notification.DeliveryError
	}
	if err := t.invoke(ctx, map[string]any{"operation": "send", "message": message, "recipient": d.Recipient}, &result); err != nil {
		return err
	}
	switch result.Status {
	case "accepted":
		return nil
	case "submission_unknown":
		result.Error.Unknown = true
	case "failed":
		result.Error.Retryable = result.Disposition == "same_provider"
	default:
		return errors.New("invalid Web Push delivery result")
	}
	return &result.Error
}

func WebPushGrant() tsquery.Grant {
	fields := []string{"id", "userId", "endpointHash", "subscriptionSealed", "name", "locale", "enabled", "createdAt", "updatedAt"}
	return tsquery.Grant{Select: fields, Insert: fields, Update: []string{"id", "userId", "endpointHash", "subscriptionSealed", "name", "locale", "enabled", "updatedAt"}, Delete: []string{"id", "userId", "endpointHash"}}
}
