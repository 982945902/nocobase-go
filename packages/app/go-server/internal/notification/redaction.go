package notification

import (
	"encoding/json"
	"net/mail"
	"regexp"
	"strings"
)

var e164 = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)
var safeErrorCode = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,64}$`)

func maskRecipient(value string) string {
	if strings.Contains(value, "@") {
		if address, err := mail.ParseAddress(value); err == nil {
			value = address.Address
		}
		if local, domain, ok := strings.Cut(value, "@"); ok && local != "" && domain != "" {
			chars := []rune(local)
			return string(chars[:min(2, len(chars))]) + "***@" + domain
		}
	}
	if e164.MatchString(value) {
		if len(value) > 10 {
			return value[:6] + "****" + value[len(value)-4:]
		}
		return value[:3] + "****" + value[len(value)-2:]
	}
	return value
}

var categoryMessages = map[string]string{
	"authentication": "Authentication failed", "channel": "Channel unavailable",
	"configuration": "Channel configuration is invalid", "content": "Message content was rejected",
	"network": "Network error", "provider": "Provider unavailable", "rate_limit": "Rate limited by the provider",
	"recipient": "Recipient was rejected", "storage": "Storage error", "timeout": "Request timed out", "unknown": "Delivery failed",
}

func safeFailure(code, category string) (string, string, string) {
	if code != "" && !safeErrorCode.MatchString(code) {
		code = "DELIVERY_FAILED"
	}
	message, ok := categoryMessages[category]
	if !ok {
		category = "unknown"
		message = categoryMessages[category]
	}
	if code == "DELIVERY_LEASE_EXPIRED" || code == "LEASE_EXPIRED" {
		message = "Provider result is unknown after worker interruption"
	}
	return code, category, message
}

func safeSnapshot(raw []byte) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	var previous struct{ Code, Category string }
	_ = json.Unmarshal(raw, &previous)
	code, category, message := safeFailure(previous.Code, previous.Category)
	result := map[string]string{"category": category, "message": message}
	if code != "" {
		result["code"] = code
	}
	encoded, _ := json.Marshal(result)
	return encoded
}
