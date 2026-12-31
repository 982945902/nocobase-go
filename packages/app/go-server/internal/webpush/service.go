package webpush

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/text/language"

	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/notification"
	"nocobase.local/server/internal/secrets"
)

const Type = "web-push"

// Settings contains application-wide VAPID and outbound push configuration.
type Settings struct {
	PrivateKey string
	Contact    string
	ProxyURL   string
	Channel    string
	MaxDevices int
}

// Service owns the subscriptions, push credentials, and transport of one application.
type Service struct {
	db             *sql.DB
	scope          string
	keys           secrets.Keyring
	settings       func(context.Context) (Settings, error)
	cfg            config.Config
	hooksMu        sync.RWMutex
	beforeSend     map[string]BeforeSendHook
	afterSubscribe []subscriptionHook
	clientMu       sync.Mutex
	client         *http.Client
	proxy          string
	limiterMu      sync.Mutex
	cooldowns      map[string]time.Time
	nextCleanup    time.Time
}

// NewAppService binds live settings and their configuration provenance to an application.
func NewAppService(db *sql.DB, base string, cfg config.Config) (*Service, error) {
	if _, err := SettingsFromConfig(context.Background(), nil, cfg); err != nil {
		return nil, err
	}
	service, err := NewService(db, base, cfg.SecretKeys, func(ctx context.Context) (Settings, error) {
		return SettingsFromConfig(ctx, db, cfg)
	})
	if err != nil {
		return nil, err
	}
	service.cfg = cfg
	return service, nil
}

func NewService(db *sql.DB, base string, keys []config.SecretKey, settings func(context.Context) (Settings, error)) (*Service, error) {
	ring, err := secrets.New(keys, subscriptionPurpose)
	if err != nil {
		return nil, err
	}
	return &Service{db: db, scope: strings.TrimRight(base, "/") + "/", keys: ring, settings: settings, beforeSend: make(map[string]BeforeSendHook), cooldowns: make(map[string]time.Time)}, nil
}

func (s *Service) Metadata(string) map[string]any {
	return map[string]any{
		"addable": false, "fields": []map[string]any{},
		"contributor": "@nocobase/app-plugin-notification-web-push", "reachesUsers": true,
	}
}

func (s *Service) target(value string) (string, error) {
	if !strings.HasPrefix(value, "/") || strings.HasPrefix(value, "//") || strings.ContainsFunc(value, func(r rune) bool { return r <= ' ' || r == 0x7f || r == '\\' }) {
		return "", pushError("endpoint")
	}
	target, err := url.Parse(value)
	if err != nil {
		return "", pushError("endpoint")
	}
	// Browsers resolve encoded dot segments. Preserve escaped non-dot path components.
	escaped := target.EscapedPath()
	segments := strings.Split(strings.TrimPrefix(escaped, "/"), "/")
	resolved := segments[:0]
	for index, segment := range segments {
		switch strings.ToLower(segment) {
		case "..", "%2e.", ".%2e", "%2e%2e":
			if len(resolved) != 0 {
				resolved = resolved[:len(resolved)-1]
			}
		case ".", "%2e":
		default:
			resolved = append(resolved, segment)
			continue
		}
		if index == len(segments)-1 {
			resolved = append(resolved, "")
		}
	}
	normalized := "/" + strings.Join(resolved, "/")
	if strings.HasPrefix(normalized, "//") || !strings.HasPrefix(normalized, s.scope) {
		return "", pushError("endpoint")
	}
	return normalized + strings.TrimPrefix(target.String(), target.EscapedPath()), nil
}

type pushPayload struct {
	Title        string  `json:"title"`
	Body         string  `json:"body"`
	URL          string  `json:"url"`
	DedupeKey    string  `json:"dedupeKey"`
	Badge        *int    `json:"badge,omitempty"`
	BadgeVersion *int64  `json:"badgeVersion,omitempty"`
	BadgeScope   *string `json:"badgeScope,omitempty"`
}

type pushMessage struct {
	pushPayload
	TTL             int
	Urgency         string
	RequireDelivery bool
	Hook            *hookCall
}

type hookCall struct {
	name    string
	context any
}

func stringField(fields map[string]any, name string, limit int, required bool) (string, error) {
	value, exists := fields[name]
	if !exists && !required {
		return "", nil
	}
	text, ok := value.(string)
	if !ok || (limit >= 0 && utf16Length(text) > limit) {
		return "", fmt.Errorf("invalid Web Push %s", name)
	}
	return text, nil
}

func intField(fields map[string]any, name string, max int64) (*int64, error) {
	value, exists := fields[name]
	if !exists {
		return nil, nil
	}
	var number float64
	switch value := value.(type) {
	case float64:
		number = value
	case json.Number:
		parsed, err := value.Float64()
		if err != nil {
			return nil, fmt.Errorf("invalid Web Push %s", name)
		}
		number = parsed
	case int:
		number = float64(value)
	case int64:
		number = float64(value)
	default:
		return nil, fmt.Errorf("invalid Web Push %s", name)
	}
	if math.IsNaN(number) || number < 0 || number > float64(max) || math.Trunc(number) != number {
		return nil, fmt.Errorf("invalid Web Push %s", name)
	}
	result := int64(number)
	return &result, nil
}

func (s *Service) parseMessage(fields map[string]any) (pushMessage, error) {
	message := pushMessage{TTL: 300, Urgency: "normal"}
	for _, field := range []struct {
		name     string
		dest     *string
		limit    int
		required bool
	}{
		{"title", &message.Title, 200, true}, {"body", &message.Body, -1, false},
		{"url", &message.URL, 4096, true}, {"dedupeKey", &message.DedupeKey, 512, true},
	} {
		value, err := stringField(fields, field.name, field.limit, field.required)
		if err != nil {
			return message, err
		}
		*field.dest = value
	}
	var err error
	message.URL, err = s.target(message.URL)
	if err != nil {
		return message, err
	}
	badge, err := intField(fields, "badge", 1_000_000)
	if err != nil {
		return message, err
	}
	version, err := intField(fields, "badgeVersion", 1<<53-1)
	if err != nil {
		return message, err
	}
	badgeScope, err := stringField(fields, "badgeScope", 128, false)
	if err != nil {
		return message, err
	}
	if badge != nil && version != nil {
		count := int(*badge)
		message.Badge, message.BadgeVersion, message.BadgeScope = &count, version, &badgeScope
	}
	ttl, err := intField(fields, "ttl", 2_419_200)
	if err != nil {
		return message, err
	}
	if ttl != nil {
		message.TTL = int(*ttl)
	}
	if urgency, exists := fields["urgency"]; exists {
		switch urgency {
		case "very-low", "low", "normal", "high":
			message.Urgency = urgency.(string)
		default:
			return message, errors.New("invalid Web Push urgency")
		}
	}
	if required, exists := fields["requireDelivery"]; exists {
		value, ok := required.(bool)
		if !ok {
			return message, errors.New("invalid Web Push requireDelivery")
		}
		message.RequireDelivery = value
	}
	if hook, exists := fields["beforeSend"]; exists {
		object, ok := hook.(map[string]any)
		name, nameOK := object["name"].(string)
		if !ok || !nameOK {
			return message, errors.New("invalid Web Push beforeSend")
		}
		message.Hook = &hookCall{name: name, context: object["context"]}
	}
	return message, nil
}

func recipient(value any) (id, userID string, ok bool) {
	object, _ := value.(map[string]any)
	id, idOK := object["id"].(string)
	userID, userOK := object["userId"].(string)
	return id, userID, idOK && userOK
}

func (s *Service) ValidateMessage(_ string, _ map[string]any, fields map[string]any) ([]any, error) {
	message, err := s.parseMessage(fields)
	if err != nil {
		return nil, err
	}
	if _, err := encodePayload(message.pushPayload); err != nil {
		return nil, err
	}
	to, _ := fields["to"].([]any)
	if len(to) == 0 {
		return nil, errors.New("Web Push requires at least one device")
	}
	for _, target := range to {
		if _, _, valid := recipient(target); !valid {
			return nil, errors.New("invalid Web Push recipient")
		}
	}
	return to, nil
}

func (s *Service) ResolveUser(ctx context.Context, userID string) ([]any, error) {
	if !s.keys.Ready() {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT "id" FROM `+table+` WHERE "user_id" = ? AND "enabled" = ? ORDER BY "id"`, userID, s.enabledArg(true))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var devices []any
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		devices = append(devices, map[string]any{"id": id, "userId": userID})
	}
	return devices, rows.Err()
}

func truncate(value string, fits func(string) bool) string {
	if fits(value) {
		return value
	}
	runes := []rune(value)
	lower, upper := 0, len(runes)
	for lower < upper {
		mid := (lower + upper + 1) / 2
		if fits(string(runes[:mid]) + "…") {
			lower = mid
		} else {
			upper = mid - 1
		}
	}
	if lower == 0 && !fits("…") {
		return ""
	}
	return string(runes[:lower]) + "…"
}

func encodePayload(payload pushPayload) ([]byte, error) {
	encoded, err := jsonBytes(payload)
	if err == nil && len(encoded) > maxPayload {
		err = pushError("payload")
	}
	return encoded, err
}

func (s *Service) compose(delivery notification.Delivery) pushMessage {
	message := pushMessage{TTL: 300, Urgency: "normal"}
	message.Title, _ = delivery.Message["title"].(string)
	message.Body, _ = delivery.Message["body"].(string)
	message.URL = s.scope
	if target, ok := delivery.Message["target"].(map[string]any); ok && target["type"] == "route" {
		if route, ok := target["path"].(string); ok {
			if next, err := s.target(s.scope + strings.TrimLeft(route, "/")); err == nil {
				message.URL = next
			}
		}
	}
	key := delivery.IdempotencyKey
	if key == "" {
		key = delivery.NotificationID
	}
	message.DedupeKey = truncate(delivery.Kind+":"+key, func(value string) bool { return utf16Length(value) <= 512 })
	message.Title = truncate(message.Title, func(value string) bool { return utf16Length(value) <= 200 })
	body := message.Body
	message.Body = ""
	message.Title = truncate(message.Title, func(value string) bool {
		payload := message.pushPayload
		payload.Title = value
		_, err := encodePayload(payload)
		return err == nil
	})
	message.Body = truncate(body, func(value string) bool {
		payload := message.pushPayload
		payload.Body = value
		_, err := encodePayload(payload)
		return err == nil
	})
	return message
}

func (s *Service) Send(ctx context.Context, delivery notification.Delivery) error {
	id, userID, valid := recipient(delivery.Recipient)
	if !valid {
		return deliveryError("PUSH_DEVICE_UNAVAILABLE", "recipient", "Web Push device is unavailable.")
	}
	var message pushMessage
	if _, explicit := delivery.Message["to"]; explicit {
		var err error
		message, err = s.parseMessage(delivery.Message)
		if err != nil {
			return deliveryError("PUSH_PAYLOAD_INVALID", "provider", "Web Push payload is invalid.")
		}
	} else {
		message = s.compose(delivery)
	}
	row, err := getDevice(ctx, s.db, userID, id)
	if err != nil {
		var missing interface{ HTTPStatus() int }
		if !errors.As(err, &missing) || missing.HTTPStatus() != http.StatusNotFound {
			return err
		}
	}
	if !row.Enabled {
		if !message.RequireDelivery {
			return nil
		}
		return deliveryError("PUSH_DEVICE_UNAVAILABLE", "recipient", "Web Push device is unavailable.")
	}
	settings, err := s.settings(ctx)
	if err != nil {
		return err
	}
	return s.deliver(ctx, settings, row, message)
}

func deliveryError(code, category, message string) *notification.DeliveryError {
	return &notification.DeliveryError{Code: code, Category: category, Message: message}
}

func (s *Service) deliver(ctx context.Context, settings Settings, row subscriptionRow, message pushMessage) error {
	if settings.Contact == "" {
		settings.Contact = defaultContact
	}
	key, err := vapidKey(settings.PrivateKey)
	if err != nil || !s.keys.Ready() || !validContact(settings.Contact) {
		return deliveryError("PUSH_NOT_CONFIGURED", "configuration", "Web Push is not configured.")
	}
	sub, err := s.openSubscription(row)
	if err != nil {
		return deliveryError("PUSH_NOT_CONFIGURED", "configuration", "Web Push subscription could not be opened.")
	}
	if sub.ServerKey != "" && sub.ServerKey != key.public {
		return deliveryError("PUSH_KEY_CHANGED", "recipient", "Web Push device subscribed with an earlier VAPID key and must subscribe again.")
	}
	message, send, err := s.preparePush(ctx, row, message)
	if err != nil || !send {
		return err
	}
	if ctx.Err() != nil {
		return deliveryError("PUSH_ABORTED", "timeout", "Web Push send cancelled.")
	}
	payload, err := encodePayload(message.pushPayload)
	if err != nil {
		return deliveryError("PUSH_PAYLOAD_INVALID", "provider", "Web Push payload is invalid.")
	}
	endpoint, err := endpointURL(sub.Endpoint)
	if err != nil {
		return deliveryError("PUSH_DEVICE_UNAVAILABLE", "recipient", "Web Push device is unavailable.")
	}
	status, err := s.requestPush(ctx, endpoint, sub, key, settings.Contact, settings.ProxyURL, payload, message.TTL, message.Urgency)
	if err != nil {
		var network *pushRequestError
		if errors.As(err, &network) {
			if network.submitted {
				failure := deliveryError("PUSH_UNCONFIRMED", "network", "Web Push delivery could not be confirmed.")
				failure.Unknown = true
				return failure
			}
			failure := deliveryError("PUSH_UNREACHABLE", "network", "Web Push service could not be reached.")
			failure.Retryable = true
			return failure
		}
		return deliveryError("PUSH_NOT_CONFIGURED", "configuration", "Web Push request could not be prepared.")
	}
	if status >= 200 && status < 300 {
		return nil
	}
	code, category := "PUSH_REJECTED", "provider"
	switch {
	case status == http.StatusNotFound || status == http.StatusGone:
		query := `DELETE FROM ` + table + ` WHERE "id" = ? AND "user_id" = ? AND "endpoint_hash" = ? AND `
		if database.IsOracle(s.db) {
			query += `DBMS_LOB.COMPARE("subscription_sealed", ?) = 0`
		} else {
			query += `"subscription_sealed" = ?`
		}
		_, _ = s.db.ExecContext(ctx, query, row.ID, row.userID, row.endpointHash, s.sealedArg(row.sealed))
		code, category = "PUSH_SUBSCRIPTION_EXPIRED", "recipient"
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		code, category = "PUSH_AUTH_REJECTED", "authentication"
	case status == http.StatusRequestEntityTooLarge:
		code = "PUSH_PAYLOAD_INVALID"
	case status == http.StatusTooManyRequests:
		code, category = "PUSH_RATE_LIMITED", "rate_limit"
	case status >= 500:
		code = "PUSH_SERVICE_UNAVAILABLE"
	}
	failure := deliveryError(code, category, fmt.Sprintf("Web Push service rejected the request (%d).", status))
	failure.Retryable = status == http.StatusTooManyRequests || status >= 500
	return failure
}

const testCooldown = 30 * time.Second

func (s *Service) takeTest(userID string) (time.Time, bool) {
	now := time.Now()
	s.limiterMu.Lock()
	defer s.limiterMu.Unlock()
	if !now.Before(s.nextCleanup) {
		for id, until := range s.cooldowns {
			if !now.Before(until) {
				delete(s.cooldowns, id)
			}
		}
		s.nextCleanup = now.Add(testCooldown)
	}
	if now.Before(s.cooldowns[userID]) {
		return time.Time{}, false
	}
	expires := now.Add(testCooldown)
	s.cooldowns[userID] = expires
	return expires, true
}

func (s *Service) releaseTest(userID string, expires time.Time) {
	s.limiterMu.Lock()
	defer s.limiterMu.Unlock()
	if s.cooldowns[userID] == expires {
		delete(s.cooldowns, userID)
	}
}

var testLocales = language.NewMatcher([]language.Tag{
	language.AmericanEnglish, language.German, language.Spanish, language.French, language.Indonesian, language.Japanese,
	language.Korean, language.BrazilianPortuguese, language.Russian, language.Vietnamese, language.SimplifiedChinese, language.TraditionalChinese,
})
var testTitles = [...]string{
	"Test notification", "Testbenachrichtigung", "Notificación de prueba", "Notification de test", "Notifikasi uji", "テスト通知",
	"테스트 알림", "Notificação de teste", "Тестовое уведомление", "Thông báo thử", "测试通知", "測試通知",
}

func (s *Service) test(ctx context.Context, userID, id string, checkChannel func(context.Context, string, string) error) error {
	row, err := getDevice(ctx, s.db, userID, id)
	if err != nil {
		return err
	}
	if !row.Enabled {
		return pushError("paused")
	}
	settings, err := s.settings(ctx)
	if err != nil {
		return err
	}
	if settings.PrivateKey == "" || !s.keys.Ready() {
		return pushError("unavailable")
	}
	expires, ok := s.takeTest(userID)
	if !ok {
		return pushError("limited")
	}
	if checkChannel != nil && checkChannel(ctx, settings.Channel, Type) != nil {
		s.releaseTest(userID, expires)
		return pushError("unavailable")
	}
	locale, _ := language.Parse(row.Locale)
	_, index, _ := testLocales.Match(locale)
	message := pushMessage{pushPayload: pushPayload{Title: testTitles[index], URL: s.scope, DedupeKey: "test:" + uuid.NewString()}, TTL: 300, Urgency: "normal", RequireDelivery: true}
	if err := s.deliver(ctx, settings, row, message); err != nil {
		s.releaseTest(userID, expires)
		var failure *notification.DeliveryError
		if !errors.As(err, &failure) {
			return err
		}
		switch failure.Category {
		case "configuration":
			return pushError("unavailable")
		case "recipient":
			current, err := getDevice(ctx, s.db, userID, id)
			if err == nil && !current.Enabled {
				return pushError("paused")
			}
			return pushError("expired")
		case "authentication":
			return pushError("gateway_auth")
		case "network", "timeout":
			return pushError("network")
		case "rate_limit":
			return pushError("gateway_limited")
		default:
			return pushError("gateway")
		}
	}
	return nil
}
