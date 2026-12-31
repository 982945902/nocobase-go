// Package session manages the application-server session cookie and state.
package session

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"nocobase.local/server/internal/config"
)

const CookiePurpose = "@nocobase/session/cookie"

var durationPattern = regexp.MustCompile(`^(\d+(?:\.\d+)?)\s*([a-zA-Z]+)$`)

type settings struct {
	Enabled         bool
	Default         string
	Stores          map[string]json.RawMessage
	Cookie          cookieSettings
	Lifetime        lifetimeSettings
	Secret          string
	PreviousSecrets []string
	GCLottery       struct{ Hits, Total int }
}

type cookieSettings struct {
	Name, Path, Domain, SameSite                 string
	Secure, HTTPOnly, Partitioned, ExpireOnClose bool
}

type lifetimeSettings struct {
	Absolute, Inactivity json.RawMessage
	Rolling              bool
}

type storeSettings struct {
	Driver, Base, URL, Host, Username, Password, KeyPrefix string
	Port, DB, TTL                                          int
	TLS                                                    bool
}

func readSettings(cfg config.Config) (settings, storeSettings, error) {
	path := strings.Trim(strings.TrimSpace(cfg.App.PublicBasePath), "/")
	path = "/" + path
	result := settings{
		Enabled:  true,
		Default:  "memory",
		Cookie:   cookieSettings{Name: "nocobase_session_" + cookieScope(path), Path: path, HTTPOnly: true, SameSite: "lax"},
		Lifetime: lifetimeSettings{Absolute: json.RawMessage(`"2h"`), Rolling: true},
	}
	result.GCLottery.Hits, result.GCLottery.Total = 2, 100
	if value := cfg.Setting("session").Value; value != nil {
		data, err := json.Marshal(value)
		if err != nil {
			return settings{}, storeSettings{}, err
		}
		if err := json.Unmarshal(data, &result); err != nil {
			return settings{}, storeSettings{}, fmt.Errorf("session settings: %w", err)
		}
	}
	if result.Cookie.Partitioned {
		result.Cookie.Secure = true
	}
	if !validCookieName(result.Cookie.Name) {
		return settings{}, storeSettings{}, fmt.Errorf("session.cookie.name is invalid")
	}
	if result.GCLottery.Hits > result.GCLottery.Total {
		return settings{}, storeSettings{}, fmt.Errorf("session.gcLottery.hits must not exceed session.gcLottery.total")
	}
	if strings.TrimSpace(result.Secret) == "replace-with-a-unique-secret" {
		return settings{}, storeSettings{}, fmt.Errorf("session.secret is still set to the placeholder from config.example.yml. Replace it with a unique value, for example one generated with: openssl rand -hex 32")
	}
	builtIn := map[string]storeSettings{
		"memory": {Driver: "memory", Base: "nocobase:session:"},
		"fs":     {Driver: "fs", Base: filepath.Join(cfg.Paths.Storage, "sessions")},
		"redis":  {Driver: "redis", Base: "nocobase:session:", Host: "127.0.0.1", Port: 6379},
		"null":   {Driver: "null"},
	}
	store, known := builtIn[result.Default]
	if raw := result.Stores[result.Default]; raw != nil && string(raw) != "null" {
		if err := json.Unmarshal(raw, &store); err != nil {
			return settings{}, storeSettings{}, fmt.Errorf("session store %q: %w", result.Default, err)
		}
	} else if !known || raw != nil {
		return settings{}, storeSettings{}, fmt.Errorf("default session store %q is not configured", result.Default)
	}
	return result, store, nil
}

func validCookieName(value string) bool {
	return (&http.Cookie{Name: value}).Valid() == nil
}

func (c cookieSettings) makeCookie(value string, maxAge int) *http.Cookie {
	return &http.Cookie{
		Name: c.Name, Value: value, Path: c.Path, Domain: c.Domain, MaxAge: maxAge,
		Secure: c.Secure, HttpOnly: c.HTTPOnly, Partitioned: c.Partitioned,
		SameSite: map[string]http.SameSite{"lax": http.SameSiteLaxMode, "strict": http.SameSiteStrictMode, "none": http.SameSiteNoneMode}[strings.ToLower(c.SameSite)],
	}
}

func parseDuration(value json.RawMessage, label string) (time.Duration, error) {
	text := string(value)
	if len(value) > 0 && value[0] == '"' {
		if err := json.Unmarshal(value, &text); err != nil {
			return 0, err
		}
	}
	text = strings.TrimSpace(text)
	amount, err := strconv.ParseFloat(text, 64)
	if err != nil {
		parts := durationPattern.FindStringSubmatch(text)
		if parts == nil {
			return 0, fmt.Errorf("%s session duration %q is invalid", label, text)
		}
		amount, _ = strconv.ParseFloat(parts[1], 64)
		unit := strings.ToLower(parts[2])
		multiplier := map[string]float64{
			"ms": 1, "millisecond": 1, "milliseconds": 1,
			"s": 1000, "sec": 1000, "second": 1000, "seconds": 1000,
			"m": 60000, "min": 60000, "minute": 60000, "minutes": 60000,
			"h": 3600000, "hr": 3600000, "hour": 3600000, "hours": 3600000,
			"d": 86400000, "day": 86400000, "days": 86400000,
			"w": 604800000, "week": 604800000, "weeks": 604800000,
		}[unit]
		if multiplier == 0 {
			return 0, fmt.Errorf("%s session duration unit %q is unsupported", label, parts[2])
		}
		amount *= multiplier
	}
	nanoseconds := amount * float64(time.Millisecond)
	if math.IsNaN(amount) || nanoseconds < 1 || nanoseconds >= float64(math.MaxInt64) {
		return 0, fmt.Errorf("%s session duration must be positive and representable", label)
	}
	return time.Duration(nanoseconds), nil
}
