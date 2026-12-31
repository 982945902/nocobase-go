package notification

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"nocobase.local/server/internal/apierror"
)

type NotificationSkip struct {
	UserID      string `json:"userId"`
	ChannelType string `json:"channelType"`
	Reason      string `json:"reason"`
}

type NotifyResult struct {
	Kind    string             `json:"kind"`
	Send    *notifySend        `json:"send,omitempty"`
	Skipped []NotificationSkip `json:"skipped"`
}

type notifySend struct {
	NotificationID string           `json:"notificationId"`
	IdempotencyKey string           `json:"idempotencyKey"`
	Deduplicated   bool             `json:"deduplicated"`
	Status         string           `json:"status"`
	Deliveries     []notifyDelivery `json:"deliveries"`
}

type notifyDelivery struct {
	ID          string `json:"id"`
	ChannelName string `json:"channelName"`
	ChannelType string `json:"channelType"`
	Provider    struct {
		Type string `json:"type"`
	} `json:"provider"`
	AttemptCount int             `json:"attemptCount"`
	Status       string          `json:"status"`
	NextRunAt    *string         `json:"nextRunAt,omitempty"`
	Error        json.RawMessage `json:"error,omitempty"`
	CreatedAt    string          `json:"createdAt"`
	UpdatedAt    string          `json:"updatedAt"`
}

type RenderGroup struct {
	ChannelType string `json:"channelType"`
	Locale      string `json:"locale"`
}

type RenderedNotification struct {
	Title string  `json:"title"`
	Body  string  `json:"body"`
	HTML  *string `json:"html"`
}

type recipientRenderGroup struct {
	RenderGroup
	channel    Channel
	recipients []any
}

// RecipientPlan holds the addresses, preference decisions, and routing chosen for one notify call.
type RecipientPlan struct {
	input       Dispatch
	fingerprint string
	explicitKey bool
	groups      []recipientRenderGroup
	skipped     []NotificationSkip
	targetURL   string
}

func (p *RecipientPlan) RenderOptions() ([]RenderGroup, string) {
	groups := make([]RenderGroup, len(p.groups))
	for i, group := range p.groups {
		groups[i] = group.RenderGroup
	}
	return groups, p.targetURL
}

// PlanRecipientNotify reads the canonical request produced by the JS SDK bridge. Render data is opaque to Go.
func (s *Service) PlanRecipientNotify(ctx context.Context, kindID string, canonical string, to []string, key *string) (*RecipientPlan, *NotifyResult, error) {
	kind, ok := s.registry.kind(kindID)
	if !ok {
		return nil, nil, kindNotFound()
	}
	var request struct {
		Kind         string
		To           []string
		ChannelTypes []string
		Target       map[string]string
		Source       struct{ Type, ReferenceID, Label, Path string }
	}
	if err := json.Unmarshal([]byte(canonical), &request); err != nil {
		return nil, nil, err
	}
	if request.Kind != kindID || request.To == nil || to == nil {
		return nil, nil, errors.New("invalid notification request")
	}
	if (kind.ChannelSelection == "sender") != (request.ChannelTypes != nil) {
		return nil, nil, errors.New("invalid notification channel selection")
	}
	for _, channel := range request.ChannelTypes {
		if kind.Channels[channel] != "sender" {
			return nil, nil, errors.New("undeclared notification channel type")
		}
	}
	userIDs := make([]string, 0, len(to))
	seen := make(map[string]bool, len(to))
	for _, id := range to {
		if id == "" || id != strings.TrimSpace(id) {
			return nil, nil, errors.New("Notification to must list application user ids.")
		}
		if !seen[id] {
			seen[id] = true
			userIDs = append(userIDs, id)
		}
	}
	if len(request.To) != len(userIDs) {
		return nil, nil, errors.New("invalid notification request recipients")
	}
	for _, id := range request.To {
		if !seen[id] {
			return nil, nil, errors.New("invalid notification request recipients")
		}
		delete(seen, id)
	}
	source := request.Source
	if strings.TrimSpace(source.Type) == "" || utf8.RuneCountInString(source.Type) > 100 || utf8.RuneCountInString(source.ReferenceID) > 191 || utf8.RuneCountInString(source.Label) > 191 ||
		(source.Path != "" && (utf8.RuneCountInString(source.Path) > 2000 || !notificationRoute(source.Path))) {
		return nil, nil, problem(apierror.InvalidArgument, "NOTIFICATION_SOURCE_INVALID", "The notification source is invalid.")
	}
	idempotencyKey := ""
	if key != nil {
		idempotencyKey = *key
		if idempotencyKey == "" || idempotencyKey != strings.TrimSpace(idempotencyKey) || utf8.RuneCountInString(idempotencyKey) > 191 {
			return nil, nil, errors.New("Notification idempotencyKey must be a non-empty trimmed string of at most 191 characters.")
		}
	} else {
		idempotencyKey = "notify:" + kindID + ":" + uuid.NewString()
		if utf8.RuneCountInString(idempotencyKey) > 191 {
			idempotencyKey = "notify:" + uuid.NewString()
		}
	}
	fingerprint := fmt.Sprintf("notify:v1:%x", sha256.Sum256([]byte(canonical)))
	if key != nil {
		var existing string
		var saved sql.NullString
		err := s.db.QueryRowContext(ctx, `SELECT "id","request_fingerprint" FROM "notification_dispatches" WHERE "idempotency_key"=?`, *key).Scan(&existing, &saved)
		if err == nil {
			if saved.String != fingerprint {
				return nil, nil, idempotencyConflict()
			}
			result, err := s.replayNotify(ctx, kindID, *key, existing)
			return nil, &result, err
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, nil, err
		}
	}
	plan := &RecipientPlan{
		input: Dispatch{
			Kind: kindID, IdempotencyKey: idempotencyKey, SourceType: source.Type, owner: kind.Contributor,
			SourceID: source.ReferenceID, SourceLabel: source.Label, SourcePath: source.Path,
			Message: map[string]any{"kind": kindID, "category": kind.CategoryKey, "key": idempotencyKey},
		},
		fingerprint: fingerprint, explicitKey: key != nil, skipped: []NotificationSkip{},
	}
	contentSource := map[string]any{"type": source.Type}
	if source.ReferenceID != "" {
		contentSource["referenceId"] = source.ReferenceID
	}
	if source.Label != "" {
		contentSource["label"] = source.Label
	}
	if source.Path != "" {
		contentSource["path"] = source.Path
	}
	plan.input.Message["source"] = contentSource
	if request.Target != nil {
		target, err := notifyTarget(request.Target)
		if err != nil {
			return nil, nil, err
		}
		plan.input.Message["target"] = target
		plan.targetURL = s.RenderOptions(request.Target)["targetUrl"]
	}
	if len(userIDs) == 0 || len(kind.Channels) == 0 || request.ChannelTypes != nil && len(request.ChannelTypes) == 0 {
		return plan, nil, nil
	}
	settings, _, err := s.settings(ctx)
	if err != nil {
		return nil, nil, err
	}
	choices, localeOf, err := s.notifyPreferences(ctx, kind, userIDs)
	if err != nil {
		return nil, nil, err
	}
	channels := s.channels(settings)
	channelNames := s.recipientChannelOrder(settings)
	for _, channelType := range kind.policyTypes(kind.Channels) {
		policy := kind.Channels[channelType]
		if request.ChannelTypes != nil && !slices.Contains(request.ChannelTypes, channelType) {
			continue
		}
		receivers := make([]string, 0, len(userIDs))
		for _, id := range userIDs {
			if policy == "sender" || preferenceEnabled(policy, choices[id], preferenceKey{kind.ID, channelType}) {
				receivers = append(receivers, id)
			} else {
				plan.skipped = append(plan.skipped, NotificationSkip{id, channelType, "preference"})
			}
		}
		if len(receivers) == 0 {
			continue
		}
		channel := s.notifyChannel(channelType, channelNames, channels, settings)
		if channel.Name == "" {
			if policy == "required" {
				return nil, nil, problem(apierror.FailedPrecondition, "NOTIFICATION_CHANNEL_UNAVAILABLE", fmt.Sprintf("Required notification channel type %q is unavailable.", channelType))
			}
			for _, id := range receivers {
				plan.skipped = append(plan.skipped, NotificationSkip{id, channelType, "no_channel"})
			}
			continue
		}
		resolve := func(id string) ([]any, error) { return s.recipients(ctx, channel, id) }
		if _, custom := s.registry.transport(channel.Type).(userResolver); channelType == "email" && !custom {
			addresses, err := s.notifyEmails(ctx, receivers)
			if err != nil {
				return nil, nil, err
			}
			resolve = func(id string) ([]any, error) {
				if address := addresses[id]; address != "" {
					return []any{map[string]any{"address": address}}, nil
				}
				return nil, nil
			}
		} else if channel.Type == "sms" && s.providers != nil {
			recipients, err := s.resolveSMS(ctx, channel, receivers)
			if err != nil {
				return nil, nil, err
			}
			resolve = func(id string) ([]any, error) { return recipients[id], nil }
		}
		groupIndexes := make(map[string]int)
		for _, id := range receivers {
			recipients, err := resolve(id)
			if err != nil {
				return nil, nil, err
			}
			if len(recipients) == 0 {
				plan.skipped = append(plan.skipped, NotificationSkip{id, channelType, "no_recipient"})
				continue
			}
			locale := localeOf(id)
			index, exists := groupIndexes[locale]
			if !exists {
				index = len(plan.groups)
				groupIndexes[locale] = index
				plan.groups = append(plan.groups, recipientRenderGroup{RenderGroup: RenderGroup{channelType, locale}, channel: channel})
			}
			group := &plan.groups[index]
			group.recipients = append(group.recipients, recipients...)
		}
	}
	return plan, nil, nil
}

func notificationRoute(path string) bool {
	return strings.HasPrefix(path, "/") && !strings.HasPrefix(path, "//") && strings.IndexFunc(path, unsafeNotificationTarget) == -1
}

func unsafeNotificationTarget(r rune) bool { return r == '\\' || r <= ' ' || r == 127 }

func notifyTarget(value map[string]string) (map[string]any, error) {
	switch value["type"] {
	case "route":
		if path := value["path"]; notificationRoute(path) {
			return map[string]any{"type": "route", "path": path}, nil
		}
	case "url":
		address := value["url"]
		u, err := url.Parse(address)
		if err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" && u.User == nil && strings.IndexFunc(address, unsafeNotificationTarget) == -1 {
			return map[string]any{"type": "url", "url": address}, nil
		}
	}
	return nil, errors.New("Invalid notification target: use an internal route path or a complete HTTP(S) URL.")
}

// An override keeps the configured channel's position. Store-only names follow configured channels.
func (s *Service) recipientChannelOrder(settings storedSettings) []string {
	names := slices.Clip(s.options.ChannelOrder)
	firstStored := len(names)
	for name := range settings.Channels {
		if _, configured := s.options.Channels[name]; !configured {
			names = append(names, name)
		}
	}
	slices.Sort(names[firstStored:])
	return names
}

func (s *Service) notifyChannel(channelType string, names []string, channels map[string]Channel, settings storedSettings) Channel {
	for _, name := range names {
		channel := channels[name]
		if !channel.Enabled || s.registry.family(channel.Type) != channelType {
			continue
		}
		if s.resolvesUsers(channel) && s.validateChannel(channel, settings) == nil {
			return channel
		}
	}
	return Channel{}
}

// Account email channels reach only enabled people with a deliverable address.
func (s *Service) notifyEmails(ctx context.Context, userIDs []string) (map[string]string, error) {
	addresses := make(map[string]string)
	for ids := range slices.Chunk(userIDs, 500) {
		args := make([]any, len(ids))
		for i, id := range ids {
			args[i] = id
		}
		rows, err := s.db.QueryContext(ctx, `SELECT "id","email" FROM "user" WHERE "kind"='person' AND "deleted_at" IS NULL AND "disabled_at" IS NULL AND "id" IN (`+notifyPlaceholders(len(ids))+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			var email sql.NullString
			if err := rows.Scan(&id, &email); err != nil {
				rows.Close()
				return nil, err
			}
			if normalized := strings.ToLower(strings.TrimSpace(email.String)); normalized != "" && !strings.HasSuffix(normalized, ".invalid") {
				addresses[id] = email.String
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return addresses, nil
}

func notifyPlaceholders(count int) string { return strings.Repeat("?,", count-1) + "?" }

func (s *Service) notifyPreferences(ctx context.Context, kind Kind, userIDs []string) (map[string]map[preferenceKey]bool, func(string) string, error) {
	fallback := s.options.DefaultLocale
	if len(kind.Locales) != 0 && !slices.Contains(kind.Locales, fallback) {
		fallback = kind.Locales[0]
	}
	choices := make(map[string]map[preferenceKey]bool)
	locales := make(map[string]string)
	localeOf := func(id string) string {
		if locale := locales[id]; locale != "" {
			return locale
		}
		return fallback
	}
	adjustable := false
	for _, policy := range kind.Channels {
		adjustable = adjustable || policy == "on" || policy == "off"
	}
	for batch := range slices.Chunk(userIDs, 500) {
		args := make([]any, len(batch)+1)
		for i, id := range batch {
			args[i+1] = id
		}
		users := `"user_id" IN (` + notifyPlaceholders(len(batch)) + `)`
		if adjustable {
			args[0] = kind.ID
			rows, err := s.db.QueryContext(ctx, `SELECT "user_id","channel_type","enabled" FROM "notification_preferences" WHERE "kind"=? AND `+users, args...)
			if err != nil {
				return nil, nil, err
			}
			if err = readNotifyChoices(rows, kind.ID, choices); err != nil {
				return nil, nil, err
			}
		}
		if kind.LocaleMode != "combined" && len(kind.Locales) > 1 {
			args[0] = "i18n.locale"
			rows, err := s.db.QueryContext(ctx, `SELECT "user_id","value" FROM "user_preferences" WHERE "key"=? AND `+users, args...)
			if err != nil {
				return nil, nil, err
			}
			if err = readNotifyLocales(rows, kind.Locales, locales); err != nil {
				return nil, nil, err
			}
		}
	}
	return choices, localeOf, nil
}

func readNotifyChoices(rows *sql.Rows, kind string, choices map[string]map[preferenceKey]bool) error {
	defer rows.Close()
	for rows.Next() {
		var id, channelType string
		var enabled bool
		if err := rows.Scan(&id, &channelType, &enabled); err != nil {
			return err
		}
		if choices[id] == nil {
			choices[id] = make(map[preferenceKey]bool)
		}
		choices[id][preferenceKey{kind, channelType}] = enabled
	}
	return rows.Err()
}

func readNotifyLocales(rows *sql.Rows, offered []string, locales map[string]string) error {
	defer rows.Close()
	for rows.Next() {
		var id, locale string
		var value []byte
		if err := rows.Scan(&id, &value); err != nil {
			return err
		}
		if json.Unmarshal(value, &locale) == nil && slices.Contains(offered, locale) {
			locales[id] = locale
		}
	}
	return rows.Err()
}

// DispatchRecipientNotify completes the invocation's plan with one durable dispatch.
func (s *Service) DispatchRecipientNotify(ctx context.Context, plan *RecipientPlan, rendered []RenderedNotification) (NotifyResult, error) {
	if len(rendered) != len(plan.groups) {
		return NotifyResult{}, errors.New("notification renderings do not match the plan")
	}
	if len(plan.groups) == 0 && !plan.explicitKey {
		return NotifyResult{Kind: plan.input.Kind, Skipped: plan.skipped}, nil
	}
	var targets []target
	for i, group := range plan.groups {
		content := rendered[i]
		if group.ChannelType == "in-app" && strings.TrimSpace(content.Body) == "" {
			content.Body = content.Title
		}
		if strings.TrimSpace(content.Title) == "" {
			return NotifyResult{}, problem(apierror.InvalidArgument, "NOTIFICATION_MESSAGE_INVALID", "The notification message requires a title.")
		}
		message := make(map[string]any, len(plan.input.Message)+3)
		for field, value := range plan.input.Message {
			message[field] = value
		}
		message["title"], message["body"] = content.Title, content.Body
		if content.HTML != nil {
			message["html"] = *content.HTML
		}
		transport := s.registry.transport(group.channel.Type)
		validator, validates := transport.(messageValidator)
		for _, recipient := range group.recipients {
			composed, err := s.compose(ctx, group.channel, message, recipient)
			if err != nil {
				return NotifyResult{}, err
			}
			if _, addressed := composed["to"]; validates && addressed {
				resolved, err := validator.ValidateMessage(group.channel.Type, group.channel.Config, composed)
				if err != nil || len(resolved) == 0 {
					return NotifyResult{}, problem(apierror.InvalidArgument, "NOTIFICATION_MESSAGE_INVALID", "The notification message is invalid for its channel.")
				}
			}
			targets = append(targets, target{group.channel, recipient, composed})
		}
	}
	stored, err := s.persistDispatch(ctx, plan.input, targets, plan.fingerprint, plan.skipped)
	if err != nil {
		return NotifyResult{}, err
	}
	if stored.existing {
		return s.replayNotify(ctx, plan.input.Kind, plan.input.IdempotencyKey, stored.id)
	}
	if err = s.submitDispatch(ctx, stored.deliveries); err != nil {
		return NotifyResult{}, err
	}
	return s.notifyResult(ctx, plan.input.Kind, plan.input.IdempotencyKey, stored.id, false, plan.skipped)
}

func (s *Service) replayNotify(ctx context.Context, kind, key, id string) (NotifyResult, error) {
	var skipped []NotificationSkip
	var raw []byte
	if err := s.db.QueryRowContext(ctx, `SELECT "skipped" FROM "notification_dispatches" WHERE "id"=?`, id).Scan(&raw); err != nil {
		return NotifyResult{}, err
	}
	if len(raw) != 0 {
		if err := json.Unmarshal(raw, &skipped); err != nil {
			return NotifyResult{}, err
		}
	}
	_, deliveries, err := s.log(ctx, id, false)
	if err != nil {
		return NotifyResult{}, err
	}
	var pending []string
	for _, delivery := range deliveries {
		if delivery.Status == "pending" {
			pending = append(pending, delivery.ID)
		}
	}
	if len(pending) != 0 {
		if err = s.submitDispatch(ctx, pending); err != nil {
			return NotifyResult{}, err
		}
		return s.notifyResult(ctx, kind, key, id, true, skipped)
	}
	return buildNotifyResult(kind, key, id, true, skipped, deliveries), nil
}

func (s *Service) notifyResult(ctx context.Context, kind, key, id string, replay bool, skipped []NotificationSkip) (NotifyResult, error) {
	_, deliveries, err := s.log(ctx, id, false)
	if err != nil {
		return NotifyResult{}, err
	}
	return buildNotifyResult(kind, key, id, replay, skipped, deliveries), nil
}

func buildNotifyResult(kind, key, id string, replay bool, skipped []NotificationSkip, deliveries []DeliveryView) NotifyResult {
	if skipped == nil {
		skipped = []NotificationSkip{}
	}
	result := NotifyResult{Kind: kind, Skipped: skipped}
	if len(deliveries) != 0 {
		send := &notifySend{NotificationID: id, IdempotencyKey: key, Deduplicated: replay, Status: summarize(deliveries), Deliveries: make([]notifyDelivery, len(deliveries))}
		for i, delivery := range deliveries {
			send.Deliveries[i] = deliverySnapshot(delivery)
		}
		result.Send = send
	}
	return result
}
