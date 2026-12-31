package tsroutes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"

	"github.com/google/uuid"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/notification"
	"nocobase.local/server/internal/repoinput"
)

type inboxTransport struct {
	service *serviceRuntime
	channel notification.ChannelDefinition
}

func (t inboxTransport) Metadata(string) map[string]any {
	return map[string]any{"addable": false, "typeLabel": t.channel.Label, "contributor": t.channel.Contributor, "reachesUsers": true}
}

func (t inboxTransport) ResolveUser(ctx context.Context, id string) ([]any, error) {
	var recipients []any
	err := t.service.isolatedRead(ctx, map[string]any{"inbox": map[string]any{"operation": "resolve", "userId": id}}, &recipients)
	return recipients, err
}

func (t inboxTransport) ComposeContext(ctx context.Context, content map[string]any, recipient any) (map[string]any, error) {
	var message map[string]any
	err := t.service.isolatedRead(ctx, map[string]any{"inbox": map[string]any{"operation": "compose", "message": content, "recipient": recipient}}, &message)
	return message, err
}

func (t inboxTransport) ValidateContext(ctx context.Context, message map[string]any) (map[string]any, []any, error) {
	var result struct {
		Message    map[string]any
		Recipients []any
	}
	err := t.service.isolatedRead(ctx, map[string]any{"inbox": map[string]any{"operation": "validate", "message": message}}, &result)
	return result.Message, result.Recipients, err
}

func (t inboxTransport) Send(ctx context.Context, d notification.Delivery) error {
	var result struct {
		Status, Disposition string
		Error               notification.DeliveryError
	}
	if d.Kind != "" || d.SourceType != "" {
		d.Message = maps.Clone(d.Message)
	}
	if d.Kind != "" {
		d.Message["kind"] = d.Kind
	}
	if d.SourceType != "" {
		source := map[string]any{"type": d.SourceType}
		if d.SourceID != "" {
			source["id"] = d.SourceID
		}
		d.Message["source"] = source
	}
	input := map[string]any{"operation": "send", "notificationId": d.NotificationID, "deliveryId": d.ID, "recipient": d.Recipient, "message": d.Message}
	if err := t.service.invokeJSON(ctx, map[string]any{"inbox": input}, &result); err != nil {
		return err
	}
	if result.Status == "accepted" {
		return nil
	}
	if result.Status != "failed" {
		return errors.New("invalid in-app notification delivery result")
	}
	if result.Error.Category == "storage" {
		result.Error.Message = "The inbox message could not be stored."
	}
	result.Error.Retryable = result.Disposition == "same_provider"
	return &result.Error
}

type pendingNotification struct {
	kind string
	plan *notification.RecipientPlan
}

func (s *serviceRuntime) registerKinds(spec manifest) error {
	if len(spec.Kinds) == 0 {
		return nil
	}
	s.kinds = make(map[string]struct{}, len(spec.Kinds))
	for _, kind := range spec.Kinds {
		if grants := s.options.NotificationGrants; grants != nil && len(grants[kind.ID]) == 0 {
			return fmt.Errorf("pluginNotificationGrants does not permit kind %s for %s", kind.ID, spec.Owner)
		}
		if kind.Contributor != spec.Owner || len(kind.Locales) == 0 || kind.ConfiguredSenderChannels || len(kind.PolicyOrder) != len(kind.Channels) {
			return fmt.Errorf("invalid notification kind %q for %s", kind.ID, spec.Owner)
		}
		seen := make(map[string]bool, len(kind.PolicyOrder))
		for _, channel := range kind.PolicyOrder {
			policy := kind.Channels[channel]
			if grants := s.options.NotificationGrants; grants != nil && !slices.Contains(grants[kind.ID], channel) {
				return fmt.Errorf("pluginNotificationGrants does not permit %s on %s for %s", channel, kind.ID, spec.Owner)
			}
			if seen[channel] || (policy == "sender") != (kind.ChannelSelection == "sender") || (policy != "sender" && policy != "required" && policy != "on" && policy != "off") {
				return fmt.Errorf("invalid notification policy for %q", kind.ID)
			}
			seen[channel] = true
		}
		kind.Template = s.notificationTemplate
		release, err := s.options.Notifications.RegisterPluginKind(kind)
		if err != nil {
			return err
		}
		s.releases = append(s.releases, release)
		s.kinds[kind.ID] = struct{}{}
	}
	return nil
}

type phoneDirectoryKey struct{}

func (s *serviceRuntime) smsRecipients(ctx context.Context, ids []string, templates map[string]bool) (map[string][]any, error) {
	var result map[string][]any
	for batch := range slices.Chunk(ids, 500) {
		var rows map[string][]any
		if err := s.invokeJSON(context.WithValue(ctx, phoneDirectoryKey{}, batch), map[string]any{"smsDirectory": map[string]any{"ids": batch, "templates": templates}}, &rows); err != nil {
			return nil, err
		}
		if result == nil {
			result = rows
		} else {
			maps.Copy(result, rows)
		}
	}
	return result, nil
}

func (s *serviceRuntime) phoneRows(ctx context.Context, ids []string, payload json.RawMessage) (json.RawMessage, error) {
	var in struct{ IDs []string }
	if json.Unmarshal(payload, &in) != nil || len(ids) == 0 || !slices.Equal(ids, in.IDs) {
		return nil, errors.New("invalid phone query scope")
	}
	target, ok := s.options.VerificationCatalog.Lookup("userPhones")
	if !ok {
		return nil, errors.New("phone directory unavailable")
	}
	values := make([]any, len(ids))
	for i, id := range ids {
		values[i] = id
	}
	condition := repoinput.Object{"kind": "condition", "path": []string{"userId"}, "operator": "$in", "value": values}
	rows, err := target.Do(ctx, repoinput.FindMany, repoinput.Object{
		"filter": repoinput.Object{"kind": "filter", "version": 1, "root": repoinput.Object{"kind": "group", "logic": "and", "items": []any{condition}}},
		"select": repoinput.Object{"kind": "select", "version": 1, "root": repoinput.Object{"kind": "selection", "fields": []string{"userId", "phone"}}},
		"limit":  len(ids),
	})
	if err != nil {
		return nil, errors.New("phone directory lookup failed")
	}
	return json.Marshal(rows)
}

func (s *serviceRuntime) DiagnoseSMS(ctx context.Context, directory bool, templates map[string]bool) ([]notification.SMSIssue, error) {
	var issues []notification.SMSIssue
	err := s.isolatedRead(ctx, map[string]any{"smsIssues": map[string]any{"directory": directory, "templates": templates}}, &issues)
	return issues, err
}

func (s *serviceRuntime) ComposeSMS(ctx context.Context, title, body string, recipient any) (map[string]any, error) {
	var result map[string]any
	err := s.isolatedRead(ctx, map[string]any{"smsContent": map[string]string{"title": title, "body": body}, "smsRecipient": recipient}, &result)
	return result, err
}

func (s *serviceRuntime) ChannelSummary(ctx context.Context, config map[string]any) ([]map[string]any, error) {
	var entries []map[string]any
	err := s.isolatedRead(ctx, map[string]any{"channelSummary": config}, &entries)
	return entries, err
}

func (s *serviceRuntime) notificationTemplate(ctx context.Context, request notification.TemplateRequest) (notification.TemplateResult, error) {
	var result notification.TemplateResult
	input, err := json.Marshal(struct {
		Template notification.TemplateRequest `json:"notificationTemplate"`
	}{request})
	if err != nil {
		return result, err
	}
	instance, err := s.acquire(ctx)
	if err != nil {
		return result, err
	}
	ctx, cancel := instance.requestContext(ctx)
	defer cancel()
	data, err := invokeService(ctx, instance, input)
	if err != nil {
		return result, err
	}
	err = json.Unmarshal(data, &result)
	return result, err
}

func (g *providerGeneration) notificationCall(ctx context.Context, method string, payload json.RawMessage) (json.RawMessage, error) {
	s := g.runtime
	scope, _ := ctx.Value(scopeKey{}).(*transactionScope)
	if scope == nil {
		return nil, errors.New("notification requires a plugin invocation")
	}
	sender := notification.PluginSender{Service: s.options.Notifications, Owner: s.owner, Channels: s.options.SendChannels}
	switch method {
	case "notification.subscribe":
		var filter struct{ NotificationID, IdempotencyKey string }
		if json.Unmarshal(payload, &filter) != nil || filter.NotificationID == "" && filter.IdempotencyKey == "" {
			return nil, errors.New("notification status filter required")
		}
		if g.statusListeners == nil {
			g.statusListeners = make(map[string]context.CancelFunc)
		}
		if len(g.statusListeners) >= 1024 {
			return nil, errors.New("too many notification status listeners")
		}
		handle := uuid.NewString()
		watch, cancel := context.WithCancel(g.lifetime)
		g.statusListeners[handle] = cancel
		sender.Watch(watch, filter.NotificationID, filter.IdempotencyKey, func(state map[string]any) {
			select {
			case <-watch.Done():
				return
			case <-g.statusReady:
			}
			data, err := json.Marshal(map[string]any{"notificationStatus": map[string]any{"handle": handle, "event": state}})
			if err == nil {
				_, err = invokeService(watch, g, data)
			}
			if err != nil && watch.Err() == nil {
				slog.Warn("Notification status listener failed", "owner", s.owner)
			}
		})
		return json.Marshal(handle)
	case "notification.unsubscribe":
		var request struct{ Handle string }
		if err := json.Unmarshal(payload, &request); err != nil {
			return nil, err
		}
		if cancel := g.statusListeners[request.Handle]; cancel != nil {
			delete(g.statusListeners, request.Handle)
			cancel()
		}
		return json.RawMessage(`null`), nil
	case "notification.sendProviders":
		return json.Marshal(sender.Channels)
	case "notification.send":
		var request notification.SendRequest
		if json.Unmarshal(payload, &request) != nil {
			return nil, errors.New("invalid notification send request")
		}
		result, err := sender.Send(ctx, request)
		if err != nil {
			var problem *apierror.Error
			if errors.As(err, &problem) {
				switch problem.Payload("").Reason {
				case "NOTIFICATION_IDEMPOTENCY_CONFLICT":
					return json.RawMessage(`{"conflict":true}`), nil
				case "NOTIFICATION_TRANSPORT_UNAVAILABLE":
					return json.Marshal(map[string]string{"unavailable": problem.Error()})
				}
			}
			return nil, err
		}
		return json.Marshal(result)
	case "notification.status":
		var request struct{ ID, Key string }
		if json.Unmarshal(payload, &request) != nil {
			return nil, errors.New("invalid notification status request")
		}
		result, err := sender.Status(ctx, request.ID, request.Key)
		if err != nil {
			return nil, err
		}
		return json.Marshal(result)
	case "notification.retry":
		var request struct{ DeliveryID, Reason, RequestedBy string }
		if json.Unmarshal(payload, &request) != nil {
			return nil, errors.New("invalid notification retry request")
		}
		actor, _ := ctx.Value(routeUserKey{}).(string)
		if request.RequestedBy != "" && actor != request.RequestedBy {
			return nil, errors.New("notification retry actor does not match the authenticated user")
		}
		result, err := sender.Retry(ctx, request.DeliveryID, actor, request.Reason)
		if err != nil {
			return nil, err
		}
		return json.Marshal(result)
	}
	if method == "notification.transient" {
		var request struct {
			Channel string
			Message map[string]any
		}
		if json.Unmarshal(payload, &request) != nil {
			return nil, errors.New("invalid transient notification")
		}
		typeID := s.options.TransientChannels[request.Channel]
		if typeID == "" {
			return nil, errors.New("transient notification channel is not granted to this plugin")
		}
		results, err := s.options.Notifications.TransientResults(ctx, request.Channel, typeID, request.Message)
		if err != nil {
			return nil, err
		}
		return json.Marshal(results)
	}
	var input struct {
		ID, Handle, Request string
		IdempotencyKey      *string
		To                  []string
		Rendered            []notification.RenderedNotification
	}
	if err := json.Unmarshal(payload, &input); err != nil {
		return nil, err
	}
	if _, owned := s.kinds[input.ID]; !owned {
		return nil, errors.New("notification kind is not registered by this plugin")
	}
	service := s.options.Notifications
	switch method {
	case "notification.plan":
		plan, replay, err := service.PlanRecipientNotify(ctx, input.ID, input.Request, input.To, input.IdempotencyKey)
		if err != nil {
			return nil, err
		}
		if replay != nil {
			return json.Marshal(struct {
				Replay *notification.NotifyResult `json:"replay"`
			}{replay})
		}
		handle := uuid.NewString()
		if scope.notifications == nil {
			scope.notifications = make(map[string]pendingNotification)
		}
		scope.notifications[handle] = pendingNotification{input.ID, plan}
		groups, targetURL := plan.RenderOptions()
		return json.Marshal(struct {
			Handle    string                     `json:"handle"`
			Groups    []notification.RenderGroup `json:"groups"`
			TargetURL string                     `json:"targetUrl,omitempty"`
		}{handle, groups, targetURL})
	case "notification.dispatch", "notification.discard":
		pending, ok := scope.notifications[input.Handle]
		if !ok || pending.kind != input.ID {
			return nil, errors.New("notification plan does not match this invocation and kind")
		}
		delete(scope.notifications, input.Handle)
		if method == "notification.discard" {
			return json.RawMessage(`null`), nil
		}
		result, err := service.DispatchRecipientNotify(ctx, pending.plan, input.Rendered)
		if err != nil {
			return nil, err
		}
		return json.Marshal(result)
	default:
		return nil, errors.New("unsupported notification operation")
	}
}
