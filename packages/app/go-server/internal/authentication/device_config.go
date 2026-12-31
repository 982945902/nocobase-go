package authentication

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const deviceSettingPrefix = "auth.authenticators."

var deviceDurationPattern = regexp.MustCompile(`^\+? ?(\d+(?:\.\d+)?) ?(s|secs?|seconds?|m|mins?|minutes?|h|hrs?|hours?|d|days?|w|weeks?|mo|months?|y|yrs?|years?)(?: from now)?$`)

type devicePolicy struct {
	clients            []string
	verificationURI    string
	lifetime, interval time.Duration
}

func (s *Service) devicePolicy(ctx context.Context) (*devicePolicy, error) {
	entries := s.options.DeviceAuthenticators
	if s.configStore {
		rows, err := s.db.QueryContext(ctx, `SELECT "path", "value", "sealed_value" IS NOT NULL FROM "config_entries" WHERE "path" LIKE 'auth.authenticators.%' ORDER BY "path"`)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var copied bool
		for rows.Next() {
			var path string
			var raw []byte
			var sealed bool
			if err := rows.Scan(&path, &raw, &sealed); err != nil {
				return nil, err
			}
			name, field, nested := strings.Cut(strings.TrimPrefix(path, deviceSettingPrefix), ".")
			if !nested || strings.Contains(field, ".") || name == "" {
				continue
			}
			if !copied {
				entries = make(map[string]map[string]any, len(entries))
				for name, entry := range s.options.DeviceAuthenticators {
					entries[name] = maps.Clone(entry)
				}
				copied = true
			}
			if entries[name] == nil {
				entries[name] = make(map[string]any)
			}
			var value any
			if sealed || json.Unmarshal(raw, &value) != nil {
				// A setting that cannot be read must never widen the client allowlist.
				value = struct{}{}
			}
			entries[name][field] = value
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	for _, name := range slices.Sorted(maps.Keys(entries)) {
		entry := entries[name]
		if entry["type"] != "device-authorization" || entry["enabled"] == false {
			continue
		}
		if entry["enabled"] != nil && entry["enabled"] != true {
			return nil, errors.New("invalid device authenticator enabled setting")
		}
		return readDevicePolicy(entry)
	}
	return nil, nil
}

func readDevicePolicy(entry map[string]any) (*devicePolicy, error) {
	policy := &devicePolicy{clients: []string{"nocobase-cli"}, verificationURI: "/device", lifetime: 10 * time.Minute, interval: 5 * time.Second}
	switch clients := entry["clientIds"].(type) {
	case nil:
	case []string:
		policy.clients = clients
	case []any:
		policy.clients = make([]string, 0, len(clients))
		for _, value := range clients {
			client, ok := value.(string)
			if !ok {
				return nil, errors.New("invalid device authenticator client ID")
			}
			policy.clients = append(policy.clients, client)
		}
	default:
		return nil, errors.New("invalid device authenticator client IDs")
	}
	if value := entry["verificationUri"]; value != nil {
		uri, ok := value.(string)
		if _, err := url.Parse(uri); !ok || err != nil {
			return nil, errors.New("invalid device verification URI")
		}
		if uri != "" {
			policy.verificationURI = uri
		}
	}
	var err error
	policy.lifetime, err = parseDeviceDuration(entry["expiresIn"], policy.lifetime)
	if err != nil {
		return nil, err
	}
	policy.interval, err = parseDeviceDuration(entry["interval"], policy.interval)
	if err != nil || policy.interval.Milliseconds() > 1<<31-1 {
		return nil, errors.New("invalid device polling interval")
	}
	return policy, nil
}

func parseDeviceDuration(value any, fallback time.Duration) (time.Duration, error) {
	if value == nil {
		return fallback, nil
	}
	text, _ := value.(string)
	match := deviceDurationPattern.FindStringSubmatch(strings.ToLower(text))
	if match == nil {
		return 0, errors.New("invalid device authenticator duration")
	}
	unit := time.Second
	switch match[2][0] {
	case 'm':
		unit = time.Minute
		if strings.HasPrefix(match[2], "mo") {
			unit = 30 * 24 * time.Hour
		}
	case 'h':
		unit = time.Hour
	case 'd':
		unit = 24 * time.Hour
	case 'w':
		unit = 7 * 24 * time.Hour
	case 'y':
		unit = 365*24*time.Hour + 6*time.Hour
	}
	amount, err := strconv.ParseFloat(match[1], 64)
	nanos := amount * float64(unit)
	if err != nil || nanos < float64(time.Millisecond) || nanos >= float64(1<<63) {
		return 0, errors.New("invalid device authenticator duration")
	}
	return time.Duration(nanos).Truncate(time.Millisecond), nil
}

func (s *Service) deviceVerificationURLs(r *http.Request, uri, userCode string) (string, string) {
	origin := requestOrigin(r)
	if s.options.PublicOrigin != "" {
		origin = s.origins[0]
	}
	basePath := strings.Trim(s.options.BasePath, "/")
	base := &url.URL{Scheme: origin.Scheme, Host: origin.Host, Path: "/api/auth"}
	if basePath != "" {
		prefix := "/" + basePath
		base.Path = prefix + base.Path
		if strings.HasPrefix(uri, "/") && !strings.HasPrefix(uri, prefix+"/") {
			uri = prefix + "/" + strings.Trim(uri, "/")
		}
	}
	verification, _ := base.Parse(uri) // Validated when loading the policy.
	plain := verification.String()
	query := verification.Query()
	query.Set("user_code", userCode)
	verification.RawQuery = query.Encode()
	return plain, verification.String()
}
