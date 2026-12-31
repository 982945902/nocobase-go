package models

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"golang.org/x/text/unicode/norm"
	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/secrets"
)

const modelKeyPurpose = "@nocobase/app-plugin-agents/model-service-keys"

const (
	chat      = "chat"
	embedding = "embedding"
	rerank    = "rerank"
)

// Provider describes the model kinds and default endpoint offered by a provider.
type Provider struct {
	Name           string   `json:"name"`
	Title          string   `json:"title"`
	DefaultBaseURL *string  `json:"defaultBaseUrl"`
	KeyRequired    bool     `json:"keyRequired"`
	Kinds          []string `json:"kinds"`
}

var builtinProviders = []Provider{
	{"openai", "OpenAI", new("https://api.openai.com/v1"), true, []string{chat, embedding}},
	{"anthropic", "Anthropic", new("https://api.anthropic.com/v1"), true, []string{chat}},
	{"google", "Google Gemini", new("https://generativelanguage.googleapis.com/v1beta"), true, []string{chat, embedding}},
	{"deepseek", "DeepSeek", new("https://api.deepseek.com"), true, []string{chat}},
	{"alibaba", "Alibaba Qwen", new("https://dashscope.aliyuncs.com/compatible-mode/v1"), true, []string{chat, embedding}},
	{"moonshotai", "Moonshot Kimi", new("https://api.moonshot.ai/v1"), true, []string{chat}},
	{"ollama", "Ollama", new("http://127.0.0.1:11434/api"), false, []string{chat, embedding}},
	{"cohere", "Cohere", new("https://api.cohere.com/v2"), true, []string{chat, embedding, rerank}},
	{"openai-compatible", "OpenAI-compatible", nil, false, []string{chat, embedding, rerank}},
}

var extraProviders struct {
	sync.RWMutex
	items []providerRegistration
}

type providerRegistration struct {
	Provider
	protocol string
}

var providerNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// RegisterProvider lets application plugins expose additional providers through a supported
// wire protocol. Their calls pass through the same guarded transport as built-in providers.
func RegisterProvider(p Provider, protocol string) (unregister func(), err error) {
	if !providerNamePattern.MatchString(p.Name) || len(p.Name) > 32 || strings.TrimSpace(p.Title) == "" || len(p.Kinds) == 0 {
		return nil, errors.New("invalid model provider registration")
	}
	adapter := builtinProvider(protocol)
	if adapter.Name == "" {
		return nil, errors.New("unsupported model provider protocol")
	}
	for _, kind := range p.Kinds {
		if !slices.Contains(adapter.Kinds, kind) {
			return nil, errors.New("model kind is unsupported by the provider protocol")
		}
	}
	p.DefaultBaseURL, err = normalizeBaseURL(p.DefaultBaseURL)
	if err != nil {
		return nil, err
	}
	p.Kinds = slices.Clone(p.Kinds)
	extraProviders.Lock()
	if providerLocked(p.Name).Name != "" {
		extraProviders.Unlock()
		return nil, errors.New("model provider is already registered")
	}
	extraProviders.items = append(extraProviders.items, providerRegistration{p, protocol})
	extraProviders.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			extraProviders.Lock()
			extraProviders.items = slices.DeleteFunc(extraProviders.items, func(item providerRegistration) bool { return item.Name == p.Name })
			extraProviders.Unlock()
		})
	}, nil
}

func builtinProvider(name string) Provider {
	for _, p := range builtinProviders {
		if p.Name == name {
			return p
		}
	}
	return Provider{}
}

func providerLocked(name string) providerRegistration {
	if p := builtinProvider(name); p.Name != "" {
		return providerRegistration{p, name}
	}
	for _, p := range extraProviders.items {
		if p.Name == name {
			return p
		}
	}
	return providerRegistration{}
}

func providerOf(name string) providerRegistration {
	extraProviders.RLock()
	defer extraProviders.RUnlock()
	return providerLocked(name)
}

func listProviders() []Provider {
	extraProviders.RLock()
	defer extraProviders.RUnlock()
	result := make([]Provider, 0, len(builtinProviders)+len(extraProviders.items))
	result = append(result, builtinProviders...)
	for _, item := range extraProviders.items {
		result = append(result, item.Provider)
	}
	return result
}

func kindValid(kind string) bool { return kind == chat || kind == embedding || kind == rerank }

func kindOf(kind string) string {
	if kindValid(kind) {
		return kind
	}
	return chat
}

func limit(s string, n int) bool { return len(utf16.Encode([]rune(s))) <= n }

func trimLimit(s string, n int) string {
	units := utf16.Encode([]rune(s))
	if len(units) <= n {
		return s
	}
	if units[n-1] >= 0xd800 && units[n-1] <= 0xdbff {
		n--
	}
	return string(utf16.Decode(units[:n]))
}

func now() database.UTCDateTime {
	return database.UTCDateTime(time.Now().UTC().Format("2006-01-02T15:04:05.000Z"))
}

type modelInput struct {
	Value      string `json:"value"`
	Label      string `json:"label"`
	Kind       string `json:"kind"`
	Dimensions *int   `json:"dimensions"`
}

type capabilities struct {
	WebSearch       bool     `json:"webSearch"`
	ImageMediaTypes []string `json:"imageMediaTypes,omitempty"`
}

type modelOption struct {
	modelInput
	Capabilities capabilities `json:"capabilities"`
	Agent        *chatAgent   `json:"agent,omitempty"`
}

type service struct {
	Name     string
	Title    string
	Provider string
	BaseURL  *string
	Key      *string
	Enabled  bool
	Models   []modelInput
}

type catalogService struct {
	Name     string        `json:"name"`
	Title    string        `json:"title"`
	Provider string        `json:"provider"`
	Models   []modelOption `json:"models"`
}

type serviceView struct {
	catalogService
	BaseURL    *string          `json:"baseUrl"`
	APIKeySet  bool             `json:"apiKeySet"`
	Enabled    bool             `json:"enabled"`
	ChatAgents *agentSaveResult `json:"chatAgents,omitempty"`
}

var maasHost = regexp.MustCompile(`^[a-z0-9-]+\.(cn-beijing|ap-southeast-1|cn-hongkong)\.maas\.aliyuncs\.com$`)

func (s service) modelCapabilities(m modelInput) capabilities {
	if m.Kind != chat {
		return capabilities{}
	}
	var official bool
	switch s.Provider {
	case "ollama":
		official = s.BaseURL != nil && strings.TrimRight(*s.BaseURL, "/") == "https://ollama.com/api"
	case "openai", "anthropic", "deepseek", "google", "alibaba":
		official = s.BaseURL == nil
		if s.BaseURL != nil {
			u, err := url.Parse(*s.BaseURL)
			want, _ := url.Parse(*providerOf(s.Provider).DefaultBaseURL)
			if err == nil && u.Scheme == "https" && (u.Port() == "" || u.Port() == "443") && u.User == nil && u.RawQuery == "" && u.Fragment == "" {
				path := strings.TrimRight(u.EscapedPath(), "/")
				host := strings.ToLower(u.Hostname())
				official = host == want.Hostname() && (path == want.Path || s.Provider == "deepseek" && path == "/v1")
				if s.Provider == "alibaba" && path == want.Path {
					official = official || host == "dashscope-intl.aliyuncs.com" || host == "cn-hongkong.dashscope.aliyuncs.com" || maasHost.MatchString(host)
				}
			}
		}
	}
	c := capabilities{WebSearch: official}
	if official && s.Provider == "deepseek" && m.Value == "deepseek-flash" && (s.BaseURL == nil || !strings.HasSuffix(strings.TrimRight(*s.BaseURL, "/"), "/v1")) {
		c.ImageMediaTypes = []string{"image/jpeg", "image/png", "image/gif", "image/webp"}
	}
	return c
}

func (s service) catalog(kind string) catalogService {
	item := catalogService{s.Name, s.Title, s.Provider, []modelOption{}}
	for _, m := range s.Models {
		if kind == "" || m.Kind == kind {
			item.Models = append(item.Models, modelOption{modelInput: m, Capabilities: s.modelCapabilities(m)})
		}
	}
	return item
}

func (s service) view() serviceView {
	return serviceView{catalogService: s.catalog(""), BaseURL: s.BaseURL, APIKeySet: s.Key != nil, Enabled: s.Enabled}
}

type store interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

const serviceColumns = `"name", "title", "provider", "base_url", "api_key_encrypted", "enabled", "models"`

func scanService(row interface{ Scan(...any) error }) (service, error) {
	var s service
	var raw []byte
	if err := row.Scan(&s.Name, &s.Title, &s.Provider, &s.BaseURL, &s.Key, &s.Enabled, &raw); err != nil {
		return s, err
	}
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) == nil {
		for _, item := range items {
			var m modelInput
			if json.Unmarshal(item, &m) == nil {
				s.Models = append(s.Models, m)
			}
		}
	}
	s.Models = normalizedModels(s.Models)
	return s, nil
}

func allServices(ctx context.Context, db store) ([]service, error) {
	rows, err := db.QueryContext(ctx, `SELECT `+serviceColumns+` FROM "ag_model_services" ORDER BY "sort", "name"`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []service{}
	for rows.Next() {
		s, err := scanService(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, s)
	}
	return result, rows.Err()
}

func getService(ctx context.Context, db store, name string) (service, error) {
	return scanService(db.QueryRowContext(ctx, `SELECT `+serviceColumns+` FROM "ag_model_services" WHERE "name" = ?`, name))
}

func normalizedModels(items []modelInput) []modelInput {
	result := make([]modelInput, 0, len(items))
	seen := make(map[string]bool, len(items))
	for _, m := range items {
		m.Value = strings.TrimSpace(m.Value)
		if m.Value == "" || seen[m.Value] {
			continue
		}
		seen[m.Value] = true
		m.Label = strings.TrimSpace(m.Label)
		if m.Label == "" {
			m.Label = m.Value
		}
		m.Kind = kindOf(m.Kind)
		if m.Kind != embedding || m.Dimensions != nil && *m.Dimensions < 1 {
			m.Dimensions = nil
		}
		result = append(result, m)
	}
	return result
}

func cleanModels(p string, items []modelInput) ([]modelInput, error) {
	option := providerOf(p)
	kinds := option.Kinds
	if kinds == nil {
		kinds = []string{chat}
	}
	for _, m := range items {
		kind := kindOf(m.Kind)
		if !slices.Contains(kinds, kind) {
			title := option.Title
			if title == "" {
				title = p
			}
			return nil, invalid(fmt.Sprintf("%s serves no %s models.", title, kind))
		}
	}
	return normalizedModels(items), nil
}

var slugPattern = regexp.MustCompile(`[^a-z0-9]+`)

func nameFrom(title, fallback string) string {
	slug := strings.Trim(slugPattern.ReplaceAllString(strings.ToLower(norm.NFKD.String(title)), "-"), "-")
	if slug == "" {
		return fallback
	}
	return slug[:min(48, len(slug))]
}

func normalizeBaseURL(value *string) (*string, error) {
	value = trimmed(value)
	if value == nil {
		return nil, nil
	}
	if !limit(*value, 500) {
		return nil, invalid("The base URL is too long.")
	}
	parsed, err := url.Parse(*value)
	if err != nil || parsed.Hostname() == "" {
		return nil, invalid("The base URL is not a URL.")
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, invalid("The base URL must start with http:// or https://.")
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, invalid("The base URL cannot contain credentials, a query or a fragment.")
	}
	return new(strings.TrimRight(*value, "/")), nil
}

func trimmed(value *string) *string {
	if value == nil {
		return nil
	}
	if s := strings.TrimSpace(*value); s != "" {
		return &s
	}
	return nil
}

func saveKey(keys secrets.Keyring, name string, key *string) (*string, error) {
	if key == nil {
		return nil, nil
	}
	if !keys.Ready() {
		return nil, invalid("Set a secrets key before saving a model service API key.")
	}
	sealed, err := keys.Seal(*key, name)
	if err != nil {
		return nil, err
	}
	return &sealed, nil
}

func keyring(h *host.Host) (secrets.Keyring, error) {
	return secrets.New(h.Config.SecretKeys, modelKeyPurpose)
}

type ModelRef struct {
	ModelService string `json:"modelService"`
	Model        string `json:"model"`
}

type modelDefaults struct {
	Chat *ModelRef `json:"chat"`
}

func readSetting(ctx context.Context, db store, name string, result any) error {
	var raw []byte
	err := db.QueryRowContext(ctx, `SELECT "value" FROM "ag_settings" WHERE "key" = ?`, name).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, result)
}

func writeSetting(ctx context.Context, db *sql.DB, tx *sql.Tx, name string, value any, actor *string) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	query := `INSERT INTO "ag_settings" ("key", "value", "updated_by_id", "updated_at") VALUES (?, ?, ?, ?) ON CONFLICT("key") DO UPDATE SET "value" = excluded."value", "updated_by_id" = excluded."updated_by_id", "updated_at" = excluded."updated_at"`
	switch {
	case database.IsMySQL(db):
		query = `INSERT INTO "ag_settings" ("key", "value", "updated_by_id", "updated_at") VALUES (?, ?, ?, ?) ON DUPLICATE KEY UPDATE "value" = VALUES("value"), "updated_by_id" = VALUES("updated_by_id"), "updated_at" = VALUES("updated_at")`
	case database.IsOracle(db):
		query = `MERGE INTO "ag_settings" s USING (SELECT ? AS "key", ? AS "value", ? AS "updated_by_id", ? AS "updated_at" FROM dual) v ON (s."key"=v."key")
			WHEN MATCHED THEN UPDATE SET s."value"=v."value",s."updated_by_id"=v."updated_by_id",s."updated_at"=v."updated_at"
			WHEN NOT MATCHED THEN INSERT ("key","value","updated_by_id","updated_at") VALUES (v."key",v."value",v."updated_by_id",v."updated_at")`
	}
	_, err = tx.ExecContext(ctx, query, name, string(raw), actor, now())
	return err
}

func offers(s service, model, kind string) (modelInput, bool) {
	if s.Enabled {
		for _, m := range s.Models {
			if m.Kind == kind && m.Value == model {
				return m, true
			}
		}
	}
	return modelInput{}, false
}

func effectiveModel(services []service, preferred *ModelRef) *ModelRef {
	if preferred != nil {
		for _, s := range services {
			if s.Name == preferred.ModelService {
				if _, found := offers(s, preferred.Model, chat); found {
					return preferred
				}
			}
		}
	}
	for _, s := range services {
		if !s.Enabled {
			continue
		}
		for _, m := range s.Models {
			if m.Kind == chat {
				return &ModelRef{s.Name, m.Value}
			}
		}
	}
	return nil
}

func ensureDefault(ctx context.Context, db *sql.DB, tx *sql.Tx) error {
	var defaults modelDefaults
	if err := readSetting(ctx, tx, "models", &defaults); err != nil {
		return err
	}
	if defaults.Chat != nil && strings.TrimSpace(defaults.Chat.ModelService) != "" && strings.TrimSpace(defaults.Chat.Model) != "" {
		return nil
	}
	services, err := allServices(ctx, tx)
	if err != nil {
		return err
	}
	if first := effectiveModel(services, nil); first != nil {
		return writeSetting(ctx, db, tx, "models", modelDefaults{Chat: first}, nil)
	}
	return nil
}

func lockSettings(ctx context.Context, db *sql.DB, tx *sql.Tx, name string) error {
	query := `INSERT INTO "ag_settings" ("key", "value", "updated_at") VALUES (?, '{}', ?) ON CONFLICT("key") DO UPDATE SET "updated_at" = "ag_settings"."updated_at"`
	switch {
	case database.IsMySQL(db):
		query = `INSERT INTO "ag_settings" ("key", "value", "updated_at") VALUES (?, '{}', ?) ON DUPLICATE KEY UPDATE "updated_at" = "ag_settings"."updated_at"`
	case database.IsOracle(db):
		// A settings row can be absent. Hold the write lock through commit.
		_, err := tx.ExecContext(ctx, `LOCK TABLE "ag_settings" IN SHARE ROW EXCLUSIVE MODE`)
		return err
	}
	_, err := tx.ExecContext(ctx, query, name, now())
	return err
}
