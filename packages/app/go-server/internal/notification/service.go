package notification

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/inapp"
	"nocobase.local/server/internal/secrets"
)

const settingsPath = "notification.goRuntime"
const timestampLayout = "2006-01-02T15:04:05.000Z"

var settingsPaths = []string{settingsPath}

func timestamp(t time.Time) string { return t.UTC().Format(timestampLayout) }

func (s *Service) dbTime(t time.Time) any {
	if database.IsMySQL(s.db) || database.IsOracle(s.db) {
		return t.UTC().Truncate(time.Millisecond)
	}
	return timestamp(t)
}

func (s *Service) cursorTime(value string) any {
	if database.IsMySQL(s.db) || database.IsOracle(s.db) {
		// Pagination already validated and normalized the timestamp.
		instant, _ := time.Parse(timestampLayout, value)
		return instant
	}
	return value
}

type Options struct {
	ProviderTransport interface {
		Transport
		SummaryInput(string, map[string]any) map[string]any
	}
	Channels            map[string]Channel
	ChannelOrder        []string // Declaration order of configured channels.
	DefaultEmailChannel string
	DefaultLocale       string
	SecretKeys          []config.SecretKey
	AccountMailConfig   *config.Config
}

type Service struct {
	providers ProviderChannels
	db        *sql.DB
	registry  *Registry
	options   Options
	wake      chan struct{}
	rateMu    sync.Mutex
	rates     map[string]rateWindow
	keyring   secrets.Keyring
	keyError  error
	jobs      *deliveryQueue
	labels    map[string]map[string]map[string]any
	statusMu  sync.Mutex
	watchers  map[*statusWatch]struct{}
}

type storedSettings struct {
	Channels      map[string]Channel                                 `json:"channels,omitempty"`
	Mailers       map[string]map[string]any                          `json:"mailers,omitempty"`
	DefaultMailer string                                             `json:"defaultMailer,omitempty"`
	Values        map[string]any                                     `json:"values,omitempty"`
	Templates     map[string]map[string]map[string]map[string]string `json:"templates,omitempty"`
}

func New(db *sql.DB, registry *Registry, inbox *inapp.Store, options Options) *Service {
	if registry == nil {
		registry = NewRegistry()
	}
	options.Channels = maps.Clone(options.Channels)
	if options.Channels == nil {
		options.Channels = make(map[string]Channel)
	}
	options.ChannelOrder = configuredChannelOrder(options.Channels, options.ChannelOrder)
	if options.DefaultLocale == "" {
		options.DefaultLocale = "en-US"
	}
	if inbox != nil && registry.transport("in-app") == nil {
		_ = registry.Register("in-app", inboxTransport{inbox})
	}
	registerInvitationKind(registry)
	keyring, keyError := secrets.New(options.SecretKeys, "@nocobase/app-plugin-notification/go-runtime")
	options.SecretKeys = nil
	return &Service{db: db, registry: registry, options: options, wake: make(chan struct{}, 1), rates: make(map[string]rateWindow), keyring: keyring, keyError: keyError}
}

func configuredChannelOrder(channels map[string]Channel, declared []string) []string {
	if len(declared) == 0 {
		return keys(channels)
	}
	names := make([]string, 0, len(channels))
	seen := make(map[string]bool, len(channels))
	for _, name := range declared {
		if _, ok := channels[name]; ok && !seen[name] {
			names = append(names, name)
			seen[name] = true
		}
	}
	firstUnordered := len(names)
	for name := range channels {
		if !seen[name] {
			names = append(names, name)
		}
	}
	slices.Sort(names[firstUnordered:])
	return names
}

func (s *Service) decodeSettings(snapshot config.StoreSnapshot) (storedSettings, error) {
	data := storedSettings{Channels: map[string]Channel{}, Mailers: map[string]map[string]any{}, Values: map[string]any{}, Templates: map[string]map[string]map[string]map[string]string{}}
	if item, ok := snapshot.Entries[settingsPath]; ok {
		if item.Sealed {
			return data, errors.New("notification settings could not be read")
		}
		raw := item.Value
		if len(raw) > 0 && raw[0] == '"' {
			var sealed string
			if err := json.Unmarshal(raw, &sealed); err != nil {
				return data, err
			}
			plain, err := s.keyring.Open(sealed, settingsPath)
			if err != nil {
				return data, errors.New("notification settings could not be decrypted")
			}
			raw = []byte(plain)
		}
		if err := json.Unmarshal(raw, &data); err != nil {
			return data, err
		}
	}
	return data, nil
}

func (s *Service) settings(ctx context.Context) (storedSettings, string, error) {
	snap, err := config.LoadStore(ctx, s.db, settingsPaths)
	if err != nil {
		return storedSettings{}, "", err
	}
	data, err := s.decodeSettings(snap)
	if err == nil {
		data = s.materializeScriptSettings(data)
	}
	return data, snap.Revision, err
}

func (s *Service) updateSettings(ctx context.Context, revision, actor string, update func(*storedSettings) error) error {
	_, err := config.UpdateStore(ctx, s.db, settingsPaths, revision, actor, func(snap config.StoreSnapshot) (map[string]json.RawMessage, error) {
		data, err := s.decodeSettings(snap)
		if err != nil {
			return nil, err
		}
		if err = update(&data); err != nil {
			return nil, err
		}
		raw, err := s.encodeSettings(data)
		return map[string]json.RawMessage{settingsPath: raw}, err
	})
	return err
}

func (s *Service) encodeSettings(data storedSettings) (json.RawMessage, error) {
	raw, err := json.Marshal(data)
	if err != nil || !s.keyring.Ready() {
		return raw, err
	}
	sealed, err := s.keyring.Seal(string(raw), settingsPath)
	if err != nil {
		return nil, err
	}
	return json.Marshal(sealed)
}

// SMSChannels exposes only routing metadata, never provider credentials or template parameters.
func (s *Service) SMSChannels(ctx context.Context) (map[string]map[string]any, error) {
	data, _, err := s.settings(ctx)
	if err != nil {
		return nil, err
	}
	result := map[string]map[string]any{}
	for name, c := range s.channels(data) {
		if c.Type == "sms" {
			result[name] = map[string]any{"type": c.Type, "enabled": c.Enabled}
		}
	}
	return result, nil
}

func (s *Service) channels(data storedSettings) map[string]Channel {
	result := maps.Clone(s.options.Channels)
	maps.Copy(result, data.Channels)
	for name, c := range result {
		c.Name = name
		result[name] = c
	}
	return result
}

func (s *Service) retrySettings(data storedSettings) (max, interval int, configured bool) {
	setting := func(key string) any {
		stored := data.Values[key]
		if cfg := s.options.AccountMailConfig; cfg != nil {
			base := cfg.Setting(key)
			if stored == nil || base.Locked || base.Source == "env" {
				return base.Value
			}
		}
		return stored
	}
	attempts, delay := setting(maxAttemptsKey), setting(retryIntervalKey)
	return number(attempts, 1), number(delay, 5000), attempts != nil || delay != nil
}

func number(v any, fallback int) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	default:
		return fallback
	}
}

func text(v any) string { s, _ := v.(string); return s }

func (s *Service) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

type inboxTransport struct{ store *inapp.Store }

func (t inboxTransport) Metadata(string) map[string]any {
	const owner = "@nocobase/app-plugin-notification-in-app"
	return map[string]any{"addable": false, "typeLabel": localizedText{owner, "providers.builtIn", "Built-in"}, "contributor": owner, "reachesUsers": true}
}
func (t inboxTransport) ValidateMessage(_ string, _ map[string]any, message map[string]any) ([]any, error) {
	if message == nil {
		return nil, errors.New("In-app message is required.")
	}
	for field := range message {
		switch field {
		case "to", "title", "body", "target", "actionUrl", "kind", "category", "source":
		default:
			return nil, fmt.Errorf(`Unsupported In-app message field "%s".`, field)
		}
	}
	var ids []any
	switch to := message["to"].(type) {
	case string:
		ids = []any{to}
	case []any:
		ids = to
	case []string:
		ids = make([]any, len(to))
		for i, v := range to {
			ids[i] = v
		}
	}
	if len(ids) == 0 {
		return nil, errors.New("In-app to must contain application user IDs.")
	}
	for _, raw := range ids {
		if id := text(raw); id == "" || strings.TrimSpace(id) != id {
			return nil, errors.New("In-app to must contain application user IDs.")
		}
	}
	if strings.TrimSpace(text(message["body"])) == "" || strings.TrimSpace(text(message["title"])) == "" {
		return nil, errors.New("In-app title and body are required.")
	}
	source, _ := message["source"].(map[string]any)
	for _, field := range []struct {
		data       map[string]any
		key, label string
		limit      int
	}{
		{message, "kind", "kind", 200}, {message, "category", "category", 100},
		{source, "type", "source type", 100}, {source, "id", "source id", 191},
	} {
		if value, present := field.data[field.key]; present {
			v := text(value)
			length := 0
			for _, r := range v {
				length += utf16.RuneLen(r)
			}
			if strings.TrimSpace(v) == "" || length > field.limit {
				return nil, fmt.Errorf("In-app %s must be a non-empty string.", field.label)
			}
		}
	}
	if _, present := message["source"]; present && source["type"] == nil {
		return nil, errors.New("In-app source must have a type.")
	}
	if value, ok := message["target"]; ok && value != nil {
		target, _ := value.(map[string]any)
		if _, err := notifyTarget(map[string]string{"type": text(target["type"]), "path": text(target["path"]), "url": text(target["url"])}); err != nil {
			return nil, err
		}
	}
	return ids, nil
}
func (t inboxTransport) ResolveUser(_ context.Context, id string) ([]any, error) {
	return []any{map[string]any{"userId": id}}, nil
}
func (t inboxTransport) Send(ctx context.Context, d Delivery) error {
	user := text(d.Recipient)
	if recipient, ok := d.Recipient.(map[string]any); ok {
		user = text(recipient["userId"])
		if user == "" {
			user = text(recipient["id"])
		}
	}
	var title *string
	if value, ok := d.Message["title"].(string); ok {
		title = &value
	}
	var target *inapp.Target
	if value := d.Message["target"]; value != nil {
		raw, err := json.Marshal(value)
		if err != nil {
			return err
		}
		if err = json.Unmarshal(raw, &target); err != nil {
			return &DeliveryError{Code: "INVALID_MESSAGE", Category: "content", Message: "Invalid in-app notification target."}
		}
	}
	_, err := t.store.Send(ctx, inapp.Delivery{DeliveryID: d.ID, NotificationID: d.NotificationID, UserID: user, Title: title, Body: text(d.Message["body"]), Target: target, Kind: d.Kind, Category: text(d.Message["category"]), SourceType: d.SourceType, SourceID: d.SourceID})
	if errors.Is(err, inapp.ErrRecipientNotFound) {
		return &DeliveryError{Code: "IN_APP_NOTIFICATION_RECIPIENT_NOT_FOUND", Category: "recipient", Message: err.Error()}
	}
	return err
}
