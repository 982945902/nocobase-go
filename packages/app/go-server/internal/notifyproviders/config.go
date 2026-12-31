package notifyproviders

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"nocobase.local/server/internal/config"
)

var webhookHosts = map[string][]string{
	"feishu-webhook":   {"open.feishu.cn", "open.larksuite.com"},
	"dingtalk-webhook": {"oapi.dingtalk.com"},
	"wecom-webhook":    {"qyapi.weixin.qq.com"},
}

var hostName = regexp.MustCompile(`(?i)^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]*[a-z0-9])?)+$`)

func matchesHost(value, suffix string) bool {
	value = strings.ToLower(value)
	return value == suffix || strings.HasSuffix(value, "."+suffix)
}

func webhookURL(channelType string, value any) (*url.URL, error) {
	raw := strings.TrimSpace(text(value))
	if raw == "" {
		return nil, errors.New("webhookUrl is required.")
	}
	u, err := url.Parse(raw)
	switch {
	case err != nil || u.Hostname() == "":
		return nil, errors.New("Invalid URL")
	case u.Scheme != "https":
		return nil, errors.New("Provider URL must use HTTPS.")
	case u.User != nil:
		return nil, errors.New("Provider URL must not contain embedded credentials.")
	case u.Port() != "" && u.Port() != "443":
		return nil, errors.New("Provider URL must not set a port.")
	case strings.Contains(raw, "#"):
		return nil, errors.New("Provider URL must not contain a fragment.")
	}
	for _, suffix := range webhookHosts[channelType] {
		if matchesHost(u.Hostname(), suffix) {
			return u, nil
		}
	}
	return nil, errors.New("Webhook URL must use the provider's official host.")
}

func requiredText(value any) bool { return strings.TrimSpace(text(value)) != "" }

func integer(value any) int {
	switch n := value.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		if n >= 1 && n <= 65535 && n == float64(int(n)) {
			return int(n)
		}
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return int(i)
		}
	}
	return 0
}

func scalar(value any) string {
	switch v := value.(type) {
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case int:
		return strconv.Itoa(v)
	case int64:
		return strconv.FormatInt(v, 10)
	case json.Number:
		return v.String()
	default:
		return text(v)
	}
}

func DeploymentChannel(cfg config.Config, name string, entry map[string]any) (string, error) {
	kind, err := config.ResolveChannelType(entry)
	if err != nil || kind == "" {
		return kind, err
	}
	var transport Transport
	if kind == "email" {
		if enabled, present := entry["enabled"]; present {
			if _, ok := enabled.(bool); !ok {
				return kind, errors.New("Email channel enabled must be a boolean.")
			}
		}
		if err := transport.ValidateConfig(kind, entry); err != nil || entry["enabled"] == false {
			return kind, err
		}
		mailers := object(cfg.Setting("mailers").Value)
		selected := entry["mailer"]
		if selected == nil {
			selected = mailers["default"]
		}
		path := "notification.channels." + name + ".mailer"
		mailer := text(selected)
		if mailer == "" || mailer == "default" || mailer != strings.TrimSpace(mailer) {
			return kind, fmt.Errorf("%s: Must reference a named mailer.", path)
		}
		settings := object(mailers[mailer])
		if settings == nil || settings["enabled"] == false {
			return kind, fmt.Errorf("%s: Referenced mailer is missing or disabled.", path)
		}
		provider := text(settings["provider"])
		if provider != "smtp" && provider != "resend" {
			return kind, fmt.Errorf("%s.provider: Must be smtp or resend.", path)
		}
		return kind, transport.ValidateConfig(provider, settings)
	}
	if _, present := entry["mailer"]; present {
		return kind, errors.New("Inline channels cannot include a mailer reference.")
	}
	if entry["enabled"] == false {
		return kind, nil
	}
	switch kind {
	case "smtp", "resend":
		if transport.ValidateConfig(kind, entry) != nil {
			return kind, errors.New("Invalid built-in email channel configuration.")
		}
	case "sms":
		return kind, validateSMSConfig(entry, false)
	case "feishu-webhook", "wecom-webhook", "dingtalk-webhook":
		if _, err := webhookURL(kind, entry["webhookUrl"]); err != nil {
			return kind, err
		}
		if secret, present := entry["secret"]; present && kind != "wecom-webhook" && !requiredText(secret) {
			return kind, errors.New("secret must be a non-empty string.")
		}
	}
	return kind, nil
}

func (t *Transport) ValidateConfig(channelType string, config map[string]any) error {
	if value, exists := config["enabled"]; exists {
		if _, ok := value.(bool); !ok {
			return errors.New("Channel enabled must be a boolean.")
		}
	}
	switch channelType {
	case "email":
		for key := range config {
			switch key {
			case "type", "provider", "enabled", "mailer":
			default:
				return errors.New("Email channels cannot mix mailer references and inline configuration.")
			}
		}
		if v, exists := config["type"]; exists && v != "email" {
			return errors.New("Email channel type must be email.")
		}
		if v, exists := config["provider"]; exists && v != "email" {
			return errors.New("Email channels cannot mix mailer references and inline configuration.")
		}
		if v, exists := config["mailer"]; exists && (!requiredText(v) || text(v) != strings.TrimSpace(text(v))) {
			return errors.New("Email channel mailer must be a named mailer.")
		}
	case "smtp", "resend":
		for _, key := range []string{"from", "replyTo"} {
			if value, exists := config[key]; exists && (!requiredText(value) || strings.ContainsAny(text(value), "\r\n")) {
				return fmt.Errorf("Email %s is invalid.", key)
			}
		}
		if channelType == "resend" {
			if !requiredText(config["apiKey"]) {
				return errors.New("Resend API key is required.")
			}
			if !requiredText(config["from"]) {
				return errors.New("Resend sender is required.")
			}
			return nil
		}
		if !requiredText(config["host"]) || strings.ContainsAny(text(config["host"]), "\r\n /@?#") {
			return errors.New("SMTP host is required and must be a host name or address.")
		}
		if port := integer(config["port"]); port < 1 || port > 65535 {
			return errors.New("SMTP port must be an integer between 1 and 65535.")
		}
		if value, exists := config["secure"]; exists {
			if _, ok := value.(bool); !ok {
				return errors.New("SMTP secure must be a boolean.")
			}
		}
		if value, exists := config["auth"]; exists {
			auth := object(value)
			_, user := auth["user"].(string)
			_, pass := auth["pass"].(string)
			if !user || !pass {
				return errors.New("SMTP authentication is invalid.")
			}
		}
	case "sms":
		return validateSMSConfig(config, true)
	case "feishu-webhook", "dingtalk-webhook", "wecom-webhook":
		if _, err := webhookURL(channelType, config["webhookUrl"]); err != nil {
			return err
		}
		if value, exists := config["secret"]; exists && channelType != "wecom-webhook" && !requiredText(value) {
			return errors.New("Webhook signing secret must be a non-empty string.")
		}
	default:
		return errors.New("Notification channel type is unsupported.")
	}
	return nil
}

var credentialKeys = map[string]bool{
	"webhookurl": true, "secret": true, "pass": true, "password": true, "apikey": true,
	"accesskeyid": true, "accesskeysecret": true, "secretid": true, "secretkey": true,
}

func (t *Transport) MaskConfig(_ string, config map[string]any) map[string]any {
	if config == nil {
		return nil
	}
	return maskObject(config)
}

func maskObject(config map[string]any) map[string]any {
	result := make(map[string]any, len(config))
	for key, value := range config {
		parts := strings.Split(key, ".")
		if credentialKeys[strings.ToLower(parts[len(parts)-1])] {
			if text(value) != "" {
				result[key] = "••••••"
			} else {
				result[key] = "not set"
			}
			continue
		}
		result[key] = maskValue(value)
	}
	return result
}

func maskValue(value any) any {
	switch current := value.(type) {
	case map[string]any:
		return maskObject(current)
	case []any:
		values := make([]any, len(current))
		for i, item := range current {
			values[i] = maskValue(item)
		}
		return values
	default:
		return value
	}
}
