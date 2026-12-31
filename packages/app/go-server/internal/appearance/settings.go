package appearance

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"golang.org/x/text/language"
	"golang.org/x/text/language/display"

	"nocobase.local/server/internal/config"
)

const localePath = "i18n.defaultLocale"

const (
	logoPath   = "client.app.logo"
	footerPath = "client.layout.sidebarFooter"
)

type field struct {
	name, path string
	choices    []string
}

var fields = []field{
	{name: "defaultLocale", path: localePath},
	{name: "personalSettingsOpenMode", path: "client.personalSettings.openMode", choices: []string{"page", "dialog"}},
	{name: "title", path: "client.app.title"},
	{name: "defaultColorScheme", path: "client.app.defaultColorScheme", choices: []string{"light", "dark", "system"}},
	{name: "defaultTheme", path: "client.app.defaultTheme", choices: []string{"compact", "default"}},
	{name: "logoLight", path: logoPath + ".light"},
	{name: "logoDark", path: logoPath + ".dark"},
	{name: "logoMark", path: logoPath + ".mark"},
	{name: "logoMarkDark", path: logoPath + ".markDark"},
	{name: "favicon", path: "client.app.favicon"},
	{name: "watermark", path: "client.app.watermark"},
	{name: "systemSettingsEntry", path: "client.systemSettings.entry", choices: []string{"sidebar", "header", "none"}},
	{name: "sidebarVariant", path: "client.layout.sidebarVariant", choices: []string{"sidebar", "floating", "inset"}},
	{name: "sidebarFooterTitle", path: footerPath + ".title"},
	{name: "sidebarFooterSubtitle", path: footerPath + ".subtitle"},
	{name: "sidebarFooterHref", path: footerPath + ".href"},
}

var storePaths = func() []string {
	paths := make([]string, 0, len(fields))
	for _, f := range fields {
		paths = append(paths, f.path)
	}
	return paths
}()

func (f field) parent() string {
	for _, parent := range []string{logoPath, footerPath} {
		if strings.HasPrefix(f.path, parent+".") {
			return parent
		}
	}
	return ""
}

func (f field) offered(cfg config.Config) bool {
	return f.parent() != footerPath || cfg.AllowsCustomSidebarFooter()
}

func scalarParent(cfg config.Config, f field) string {
	if parent := f.parent(); parent != "" {
		value := cfg.Setting(parent).Value
		if _, mapping := value.(map[string]any); !mapping && value != nil {
			return parent
		}
	}
	return ""
}

func readonly(cfg config.Config, f field, source config.Setting) string {
	switch {
	case !f.offered(cfg), scalarParent(cfg, f) != "":
		return "notWritable"
	case source.Locked:
		return "locked"
	case !cfg.StoreEnabled():
		return "storeDisabled"
	default:
		return ""
	}
}

func defaultValue(cfg config.Config, f field, source config.Setting) any {
	if source.Value != nil {
		return source.Value
	}
	switch f.name {
	case "personalSettingsOpenMode":
		return "page"
	case "defaultLocale":
		if cfg.DefaultLocale != "" {
			return cfg.DefaultLocale
		}
		return "en-US"
	default:
		return nil
	}
}

func snapshot(ctx context.Context, db *sql.DB, cfg config.Config) (config.StoreSnapshot, error) {
	if !cfg.StoreEnabled() {
		return config.StoreSnapshot{Revision: "0"}, nil
	}
	return config.LoadStore(ctx, db, storePaths)
}

func storedValue(f field, entry config.StoreEntry) any {
	if entry.Sealed || len(entry.Value) == 0 {
		return nil
	}
	var value any
	if json.Unmarshal(entry.Value, &value) != nil || value == nil || f.validation(value) != "" {
		return nil
	}
	return value
}

// Project applies the persisted appearance fields to the browser's runtime payload.
func Project(ctx context.Context, db *sql.DB, cfg config.Config) (config.RuntimeConfig, error) {
	runtime, _, err := ProjectWithRevision(ctx, db, cfg)
	return runtime, err
}

// ProjectWithRevision returns the browser runtime and the store revision of the same read.
func ProjectWithRevision(ctx context.Context, db *sql.DB, cfg config.Config) (config.RuntimeConfig, string, error) {
	stored, err := snapshot(ctx, db, cfg)
	if err != nil {
		return config.RuntimeConfig{}, "", err
	}
	runtime := cfg.RuntimeConfig()
	for _, f := range fields {
		source := cfg.Setting(f.path)
		if readonly(cfg, f, source) != "" || source.Variable != "" {
			continue
		}
		value := storedValue(f, stored.Entries[f.path])
		if value == nil {
			continue
		}
		if f.path == localePath {
			setRuntimeValue(&runtime.Public, f.path, value)
		} else {
			setRuntimeValue(&runtime.Config, strings.TrimPrefix(f.path, "client."), value)
		}
	}
	return runtime, stored.Revision, nil
}

func setRuntimeValue(root *map[string]any, path string, value any) {
	if *root == nil {
		*root = make(map[string]any)
	}
	current := *root
	for {
		segment, rest, more := strings.Cut(path, ".")
		if !more {
			current[segment] = value
			return
		}
		child, _ := current[segment].(map[string]any)
		if child == nil {
			child = make(map[string]any)
			current[segment] = child
		}
		current, path = child, rest
	}
}

// DefaultLocale returns the effective default locale in a projected runtime.
func DefaultLocale(runtime config.RuntimeConfig) string {
	i18n, _ := runtime.Public["i18n"].(map[string]any)
	if locale, ok := i18n["defaultLocale"].(string); ok && locale != "" {
		return locale
	}
	return "en-US"
}

type localeOption struct {
	Locale string `json:"locale"`
	Label  string `json:"label"`
}

func locales(fallback any) []localeOption {
	options := []localeOption{{"en-US", "English"}, {"zh-CN", "简体中文"}, {"ja-JP", "日本語"}}
	if locale, _ := fallback.(string); locale != "" && !slices.ContainsFunc(options, func(option localeOption) bool { return option.Locale == locale }) {
		label := locale
		if tag, err := language.Parse(locale); err == nil {
			if name := display.Self.Name(tag); name != "" {
				label = name
			}
		}
		options = append(options, localeOption{locale, label})
	}
	return options
}

var imageURL = regexp.MustCompile(`(?i)^(?:/[^/\\]|/$|https?://.+|data:image/.+)`)

func (f field) validation(value any) string {
	if f.name == "watermark" {
		if _, ok := value.(bool); ok {
			return ""
		}
	}
	text, ok := value.(string)
	if !ok {
		return "must be a string."
	}
	trimmed := strings.TrimSpace(text)
	if len(f.choices) > 0 && !slices.Contains(f.choices, text) {
		return "Use one of " + strings.Join(f.choices, ", ") + "."
	}
	switch f.name {
	case "title", "sidebarFooterTitle", "sidebarFooterSubtitle":
		if trimmed == "" {
			return "must be a non-empty string."
		}
	case "defaultLocale":
		if _, err := language.Parse(text); err != nil {
			return "Use a valid locale such as en-US or zh-CN."
		}
	case "sidebarFooterHref":
		parsed, err := url.Parse(trimmed)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" || parsed.User != nil || strings.ContainsFunc(trimmed, unicode.IsSpace) {
			return "Use an HTTP(S) URL."
		}
	case "watermark":
		if trimmed != "" && !imageURL.MatchString(trimmed) {
			return "Use a root-relative path, HTTP(S) URL or inline image, or leave it empty for no watermark."
		}
	case "favicon", "logoLight", "logoDark", "logoMark", "logoMarkDark":
		if !imageURL.MatchString(trimmed) {
			return "Use a root-relative path, HTTP(S) URL or inline image."
		}
	}
	return ""
}
