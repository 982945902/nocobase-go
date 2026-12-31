package notification

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"nocobase.local/server/internal/apierror"
)

type PluginSender struct {
	Service  *Service
	Owner    string
	Channels map[string]string
}

type SendRequest struct {
	IdempotencyKey string
	Label, Path    string
	Channels       []string
	Canonical      string
}

func (s *Service) openMessage(id string, raw []byte) ([]byte, error) {
	if len(raw) == 0 || raw[0] != '"' {
		return raw, nil
	}
	var sealed string
	if err := json.Unmarshal(raw, &sealed); err != nil {
		return nil, err
	}
	plain, err := s.keyring.Open(sealed, "delivery", id)
	return []byte(plain), err
}

func deliverySnapshot(delivery DeliveryView) notifyDelivery {
	snapshot := notifyDelivery{
		ID: delivery.ID, ChannelName: delivery.ChannelName, ChannelType: delivery.ChannelType,
		AttemptCount: delivery.AttemptCount, Status: delivery.Status, NextRunAt: delivery.NextRunAt,
		Error: delivery.LastError, CreatedAt: delivery.CreatedAt, UpdatedAt: delivery.UpdatedAt,
	}
	snapshot.Provider.Type = delivery.ProviderType
	return snapshot
}

func (p PluginSender) Send(ctx context.Context, request SendRequest) (*notifySend, error) {
	s := p.Service
	key := request.IdempotencyKey
	var body struct {
		Kind     string
		Source   struct{ Type, ReferenceID string }
		Messages map[string]any
	}
	if p.Owner == "" || key == "" || key != strings.TrimSpace(key) || utf8.RuneCountInString(key) > 191 || len(request.Channels) == 0 ||
		json.Unmarshal([]byte(request.Canonical), &body) != nil || len(body.Messages) != len(request.Channels) {
		return nil, errors.New("invalid notification send request")
	}
	source := body.Source
	if strings.TrimSpace(source.Type) == "" || utf8.RuneCountInString(source.Type) > 100 || utf8.RuneCountInString(source.ReferenceID) > 191 || utf8.RuneCountInString(request.Label) > 191 ||
		(request.Path != "" && (utf8.RuneCountInString(request.Path) > 2000 || !notificationRoute(request.Path))) {
		return nil, errors.New("invalid notification source")
	}
	if body.Kind != "" {
		kind, ok := s.registry.kind(body.Kind)
		if !ok || kind.Contributor != p.Owner {
			return nil, errors.New("notification kind is not registered by this plugin")
		}
	}
	var targets []target
	for _, channel := range request.Channels {
		provider := p.Channels[channel]
		raw, present := body.Messages[channel]
		if provider == "" || !present {
			return nil, errors.New("notification send channel is not granted to this plugin")
		}
		delete(body.Messages, channel)
		message, _ := raw.(map[string]any)
		_, expanded, err := s.resolveMessage(ctx, channel, provider, message)
		if err != nil {
			var invalid *apierror.Error
			if !errors.As(err, &invalid) {
				return nil, errors.New("Could not load notification settings.")
			}
			if invalid.HTTPStatus() == 400 {
				if provider == "in-app" {
					return nil, invalid
				}
				return nil, errors.New("Invalid notification message.")
			}
			return nil, problem(apierror.FailedPrecondition, "NOTIFICATION_TRANSPORT_UNAVAILABLE", fmt.Sprintf(`Notification Channel "%s" is not enabled.`, channel))
		}
		targets = append(targets, expanded...)
	}
	input := Dispatch{owner: p.Owner, IdempotencyKey: key, Kind: body.Kind, SourceType: source.Type,
		SourceID: source.ReferenceID, SourceLabel: request.Label, SourcePath: request.Path}
	fingerprint := fmt.Sprintf("v2:%x", sha256.Sum256([]byte(request.Canonical)))
	stored, err := s.persistDispatch(ctx, input, targets, fingerprint, nil)
	if err != nil {
		return nil, err
	}
	var result NotifyResult
	if stored.existing {
		_, owned, err := p.receipt(ctx, stored.id, "", "")
		if err != nil {
			return nil, err
		}
		if !owned {
			return nil, idempotencyConflict()
		}
		result, err = s.replayNotify(ctx, input.Kind, key, stored.id)
		return result.Send, err
	}
	if err := s.submitDispatch(ctx, stored.deliveries); err != nil {
		return nil, err
	}
	result, err = s.notifyResult(ctx, input.Kind, key, stored.id, false, nil)
	return result.Send, err
}

// Ownership comes from the host-written envelope, never a plugin-supplied source or key.
func (p PluginSender) receipt(ctx context.Context, id, key, deliveryID string) (string, bool, error) {
	query := `SELECT n."id", n."kind", n."request_fingerprint", d."id", d."message_snapshot", d."channel_name", d."provider_type"
	 FROM "notification_dispatches" n LEFT JOIN "notification_deliveries" d ON d."notification_id"=n."id" WHERE `
	var selector string
	switch {
	case deliveryID != "":
		// Authorize the entire receipt even when retrying one of its deliveries.
		query += `n."id"=(SELECT "notification_id" FROM "notification_deliveries" WHERE "id"=?)`
		selector = deliveryID
	case key != "":
		query += `n."idempotency_key"=?`
		selector = key
	case id != "":
		query += `n."id"=?`
		selector = id
	default:
		return "", false, nil
	}
	rows, err := p.Service.db.QueryContext(ctx, query, selector)
	if err != nil {
		return "", false, err
	}
	defer rows.Close()
	owned := false
	for rows.Next() {
		var kind, fingerprint, delivery, channel, provider sql.NullString
		var raw []byte
		if err := rows.Scan(&id, &kind, &fingerprint, &delivery, &raw, &channel, &provider); err != nil {
			return "", false, err
		}
		direct := strings.HasPrefix(fingerprint.String, "v2:")
		if direct {
			if !provider.Valid || p.Channels[channel.String] != provider.String {
				return "", false, nil
			}
		} else {
			registered, ok := p.Service.registry.kind(kind.String)
			if !strings.HasPrefix(fingerprint.String, "notify:v1:") || !ok || registered.Contributor != p.Owner {
				return "", false, nil
			}
			if !delivery.Valid {
				return id, true, nil
			}
		}
		if !owned && (deliveryID == "" || deliveryID == delivery.String) {
			data, err := p.Service.openMessage(delivery.String, raw)
			var envelope struct {
				Owner  string `json:"owner"`
				Direct bool   `json:"direct"`
			}
			if err != nil || json.Unmarshal(data, &envelope) != nil || envelope.Owner == "" || envelope.Owner != p.Owner || envelope.Direct != direct {
				return "", false, nil
			}
			owned = true
		}
	}
	return id, owned, rows.Err()
}

func (p PluginSender) Status(ctx context.Context, id, key string) (map[string]any, error) {
	id, ok, err := p.receipt(ctx, id, key, "")
	if err != nil || !ok {
		return nil, err
	}
	data, deliveries, err := p.Service.log(ctx, id, false)
	if err != nil {
		return nil, err
	}
	log := data["log"].(map[string]any)
	summary := map[string]int{"total": len(deliveries), "pending": 0, "processing": 0, "retrying": 0, "accepted": 0, "failed": 0, "unknown": 0}
	items := make([]notifyDelivery, len(deliveries))
	for i, d := range deliveries {
		items[i] = deliverySnapshot(d)
		status := d.Status
		if status == "preparing" || status == "submitting" {
			status = "processing"
		}
		summary[status]++
	}
	status := log["status"]
	return map[string]any{
		"notificationId": id, "idempotencyKey": log["idempotencyKey"], "status": status, "updatedAt": log["updatedAt"],
		"terminal": status != "pending" && status != "processing", "requiresAction": summary["failed"]+summary["unknown"] > 0,
		"summary": summary, "deliveries": items,
	}, nil
}

func (p PluginSender) Retry(ctx context.Context, deliveryID, actor, reason string) (any, error) {
	if strings.TrimSpace(reason) == "" {
		return nil, errors.New("A retry reason is required.")
	}
	_, owned, err := p.receipt(ctx, "", "", deliveryID)
	if err != nil {
		return nil, err
	}
	if !owned {
		return nil, fmt.Errorf(`Notification Delivery "%s" was not found.`, deliveryID)
	}
	details, err := p.Service.retry(ctx, deliveryID, actor, reason)
	if err != nil {
		var problem *apierror.Error
		if errors.As(err, &problem) && problem.Payload("").Reason == "NOTIFICATION_DELIVERY_RETRY_NOT_ALLOWED" && problem.Error() == notRetryable().Error() {
			return nil, errors.New("Only a failed Notification Delivery can be retried.")
		}
		return nil, err
	}
	return deliverySnapshot(details["delivery"].(DeliveryView)), nil
}
