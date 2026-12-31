package locales

import (
	"context"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/session"
)

const baseLocale = "en-US"
const sessionKey = "locale"

var qualityParameter = regexp.MustCompile(`^\s*q=([\d.]+)\s*$`)

type requestKey struct{}

type requestLocales struct {
	locale, fallback string
}

// FromContext returns the negotiated language for a request.
func FromContext(ctx context.Context) string {
	value, _ := ctx.Value(requestKey{}).(requestLocales)
	return value.locale
}

// DefaultFromContext returns the effective application default for this request.
func DefaultFromContext(ctx context.Context) string {
	value, _ := ctx.Value(requestKey{}).(requestLocales)
	return value.fallback
}

// Preference returns the resolved locale or the original preference header for standalone handlers.
func Preference(r *http.Request) string {
	if locale := FromContext(r.Context()); locale != "" {
		return locale
	}
	return r.Header.Get("Accept-Language")
}

// Middleware resolves the request language from the app session, Accept-Language, and app default.
func Middleware(declared []string, defaultLocale func(context.Context) (string, error)) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return apierror.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
			fallback, err := defaultLocale(r.Context())
			if err != nil {
				return err
			}
			locale := Resolve(r.Context(), strings.Join(r.Header.Values("Accept-Language"), ","), declared, fallback)
			ctx := context.WithValue(r.Context(), requestKey{}, requestLocales{locale: locale, fallback: fallback})
			next.ServeHTTP(w, r.WithContext(ctx))
			return nil
		})
	}
}

// Resolve applies the application's request language rules to a session and header.
func Resolve(ctx context.Context, header string, declared []string, fallback string) string {
	if active := session.FromContext(ctx); active != nil {
		if data, err := active.Get(); err == nil {
			if stored, _ := data[sessionKey].(string); stored != "" {
				if stored == baseLocale {
					return baseLocale
				}
				if matched := matchLocale(stored, declared, fallback); matched != "" {
					return matched
				}
				return fallback
			}
		}
	}
	for _, tag := range acceptedLanguages(header) {
		if matched := matchLocale(tag, declared, fallback); matched != "" {
			return matched
		}
	}
	return fallback
}

func matchLocale(tag string, declared []string, fallback string) string {
	for _, candidate := range declared {
		if strings.EqualFold(candidate, tag) {
			return candidate
		}
	}
	if strings.EqualFold(fallback, tag) {
		return fallback
	}
	language, _, _ := strings.Cut(strings.ToLower(tag), "-")
	var first, chineseScript string
	chinese := language == "zh"
	traditional := chinese && traditionalChinese(tag)
	for index := range len(declared) + 1 {
		candidate := fallback
		if index < len(declared) {
			candidate = declared[index]
		}
		base, _, _ := strings.Cut(candidate, "-")
		if !strings.EqualFold(language, base) {
			continue
		}
		if !chinese {
			return candidate
		}
		if first == "" {
			first = candidate
		}
		if chineseScript == "" && traditionalChinese(candidate) == traditional {
			chineseScript = candidate
		}
	}
	if chineseScript != "" {
		return chineseScript
	}
	return first
}

func traditionalChinese(tag string) bool {
	parts := strings.Split(strings.ToLower(tag), "-")[1:]
	if slices.Contains(parts, "hant") {
		return true
	}
	if slices.Contains(parts, "hans") {
		return false
	}
	return slices.Contains(parts, "tw") || slices.Contains(parts, "hk") || slices.Contains(parts, "mo")
}

func acceptedLanguages(header string) []string {
	if header == "" {
		return nil
	}
	type preference struct {
		tag     string
		quality float64
	}
	var ranked []preference
	for item := range strings.SplitSeq(header, ",") {
		tag, parameters, _ := strings.Cut(item, ";")
		tag = strings.TrimSpace(tag)
		if tag == "" || tag == "*" {
			continue
		}
		quality := 1.0
		for parameter := range strings.SplitSeq(parameters, ";") {
			if fields := qualityParameter.FindStringSubmatch(parameter); fields != nil {
				quality, _ = strconv.ParseFloat(fields[1], 64)
				break
			}
		}
		if quality > 0 {
			ranked = append(ranked, preference{tag, quality})
		}
	}
	slices.SortStableFunc(ranked, func(a, b preference) int {
		if a.quality > b.quality {
			return -1
		}
		if a.quality < b.quality {
			return 1
		}
		return 0
	})
	result := make([]string, len(ranked))
	for index, entry := range ranked {
		result[index] = entry.tag
	}
	return result
}
