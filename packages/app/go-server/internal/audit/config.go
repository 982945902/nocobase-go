package audit

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/netip"
	"time"

	"github.com/google/uuid"
	"nocobase.local/server/internal/config"
)

// FromConfig reads audit destinations and the application's trusted proxy policy.
func FromConfig(cfg config.Config) (Config, RequestOptions, error) {
	var settings Config
	var requests RequestOptions
	if value := cfg.Setting("audit").Value; value != nil {
		if _, ok := value.(map[string]any); !ok {
			return settings, requests, errors.New("audit configuration must be a mapping")
		}
		encoded, err := json.Marshal(value)
		if err != nil {
			return settings, requests, errors.New("invalid audit configuration")
		}
		decoder := json.NewDecoder(bytes.NewReader(encoded))
		decoder.DisallowUnknownFields()
		decoder.UseNumber()
		if err := decoder.Decode(&settings); err != nil {
			return settings, requests, errors.New("invalid audit configuration fields")
		}
	}
	for _, value := range stringsFrom(cfg.Setting("auth.advanced.ipAddress.trustedProxies").Value) {
		if prefix, err := netip.ParsePrefix(value); err == nil {
			requests.TrustedProxies = append(requests.TrustedProxies, prefix.Masked())
		} else if address, err := netip.ParseAddr(value); err == nil && address.Zone() == "" {
			requests.TrustedProxies = append(requests.TrustedProxies, netip.PrefixFrom(address, address.BitLen()))
		}
	}
	requests.IPAddressHeaders = stringsFrom(cfg.Setting("auth.advanced.ipAddress.ipAddressHeaders").Value)
	return settings, requests, nil
}

func stringsFrom(value any) []string {
	switch values := value.(type) {
	case []string:
		return append([]string{}, values...)
	case []any:
		list := make([]string, 0, len(values))
		for _, entry := range values {
			if text, ok := entry.(string); ok {
				list = append(list, text)
			}
		}
		return list
	default:
		return nil
	}
}

// RecordConfigChange records a committed update or an orchestrated restart
// attempt using changed paths and redacted metadata.
func (s *Service) RecordConfigChange(action string, paths []string, actor string, metadata any) {
	cfg, active := s.activeConfig()
	if !active {
		return
	}
	var label string
	switch action {
	case "update":
		label = "Update configuration"
	case "restart":
		label = "Restart to apply configuration"
	default:
		return
	}
	event := Event{
		RequestID: uuid.NewString(), Resource: "config", Action: action, OperationName: label,
		OperationNameI18n: &Translation{Namespace: ServiceToken, Key: "audit.operations.config." + action},
		Targets:           make([]Target, 0, len(paths)), Roles: []string{}, Actor: Actor{Type: "anonymous"},
		Outcome: "success", Status: 200, OccurredAt: eventTime(time.Now()), Metadata: Snapshot(metadata, cfg.Redact),
	}
	if actor != "" {
		event.Actor = Actor{Type: "user", UserID: actor}
	}
	for _, path := range paths {
		event.Targets = append(event.Targets, Target{Collection: "configEntries", Key: Snapshot(path, cfg.Redact)})
	}
	s.Record(event)
}

func eventTime(at time.Time) string { return at.UTC().Format("2006-01-02T15:04:05.000Z") }
