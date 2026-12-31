package notifyproviders

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"

	"nocobase.local/server/internal/notification"
)

func onlyKeys(message map[string]any, allowed ...string) bool {
	for key := range message {
		found := false
		for _, name := range allowed {
			if key == name {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func addresses(value any) ([]any, bool) {
	switch v := value.(type) {
	case string:
		return []any{v}, true
	case []any:
		return v, len(v) != 0
	case []string:
		if len(v) == 0 {
			return nil, false
		}
		result := make([]any, len(v))
		for i, item := range v {
			result[i] = item
		}
		return result, true
	default:
		return nil, false
	}
}

func (t *Transport) ValidateMessage(channelType string, config, message map[string]any) ([]any, error) {
	switch channelType {
	case "email", "smtp", "resend":
		if err := validateEmail(message); err != nil {
			return nil, err
		}
		to, ok := addresses(message["to"])
		if !ok {
			return nil, errors.New("Email to must contain valid email addresses.")
		}
		recipients := make([]any, 0, len(to))
		for _, recipient := range to {
			if _, ok := parseMailbox(text(recipient)); !ok {
				return nil, errors.New("Email to must contain valid email addresses.")
			}
			recipients = append(recipients, map[string]any{"address": recipient})
		}
		return recipients, nil
	case "sms":
		return validateSMSMessage(config, message)
	case "feishu-webhook", "dingtalk-webhook", "wecom-webhook":
		if _, err := validateWebhook(message); err != nil {
			return nil, err
		}
		return []any{map[string]any{"webhook": true}}, nil
	default:
		return nil, errInvalidMessage
	}
}

func validateWebhook(message map[string]any) (string, error) {
	if !onlyKeys(message, "text", "title", "target", "format", "payloads", "actionUrl") {
		return "", errInvalidMessage
	}
	if !requiredText(message["text"]) {
		return "", errors.New("IM text is required.")
	}
	if value, exists := message["title"]; exists {
		if _, ok := value.(string); !ok {
			return "", errors.New("IM title must be a string.")
		}
	}
	if value, exists := message["format"]; exists && value != "text" && value != "markdown" {
		return "", errors.New("Unsupported IM format.")
	}
	if payloads, exists := message["payloads"]; exists {
		if object(payloads) == nil {
			return "", errors.New("IM payloads must be an object.")
		}
		for _, payload := range object(payloads) {
			if object(payload) == nil {
				return "", errors.New("IM Provider payload must be an object.")
			}
		}
	}
	if value, exists := message["target"]; exists && value != nil {
		target := object(value)
		if target["type"] != "url" {
			return "", errors.New("IM notifications require a full URL target.")
		}
		raw := text(target["url"])
		u, err := url.Parse(raw)
		unsafe := strings.ContainsFunc(raw, func(r rune) bool { return r <= ' ' || r == 127 || r == '\\' })
		if err != nil || unsafe || u.Hostname() == "" || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") {
			return "", errors.New("IM notifications require a full HTTP or HTTPS URL target.")
		}
		return raw, nil
	}
	return "", nil
}

func (t *Transport) sendWebhook(ctx context.Context, channelType string, config map[string]any, delivery notification.Delivery) error {
	endpoint, err := webhookURL(channelType, config["webhookUrl"])
	if err != nil {
		return failure("INVALID_PROVIDER_CONFIG", "configuration", err.Error(), false, false)
	}
	link, err := validateWebhook(delivery.Message)
	if err != nil {
		return failure("IM_CONTENT_INVALID", "content", err.Error(), false, false)
	}
	provider := strings.TrimSuffix(channelType, "-webhook")
	body := object(object(delivery.Message["payloads"])[provider])
	if body == nil {
		body = webhookBody(provider, delivery.Message, link)
	}
	secret := text(config["secret"])
	if secret != "" && provider == "feishu" {
		timestamp := strconv.FormatInt(t.now().Unix(), 10)
		body = maps.Clone(body)
		body["timestamp"] = timestamp
		body["sign"] = signBase64(timestamp+"\n"+secret, "")
	}
	if secret != "" && provider == "dingtalk" {
		timestamp := strconv.FormatInt(t.now().UnixMilli(), 10)
		query := endpoint.Query()
		query.Set("timestamp", timestamp)
		query.Set("sign", signBase64(secret, timestamp+"\n"+secret))
		endpoint.RawQuery = query.Encode()
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return failure("IM_CONTENT_INVALID", "content", "IM message could not be encoded.", false, false)
	}
	headers := http.Header{"X-Nocobase-Delivery-Id": {delivery.ID}}
	result, err := t.post(ctx, endpoint.String(), "application/json", encoded, headers)
	if err != nil {
		return err
	}
	if result.status < 200 || result.status >= 300 {
		return failure(strconv.Itoa(result.status), httpCategory(result.status), "Provider request failed with HTTP "+strconv.Itoa(result.status)+".", result.status == 429, result.status >= 500)
	}
	if result.body == nil {
		return failure("INVALID_PROVIDER_RESPONSE", "provider", "Provider returned an invalid response.", false, false)
	}
	code, detail := result.body["errcode"], text(result.body["errmsg"])
	if provider == "feishu" {
		code, detail = result.body["StatusCode"], text(result.body["StatusMessage"])
		if _, exists := result.body["StatusCode"]; !exists {
			code = result.body["code"]
		}
		if _, exists := result.body["StatusMessage"]; !exists {
			detail = text(result.body["msg"])
		}
	}
	if code == json.Number("0") {
		return nil
	}
	return webhookRefusal(scalar(code), detail)
}

func webhookBody(provider string, message map[string]any, link string) map[string]any {
	title, body := text(message["title"]), text(message["text"])
	if message["format"] != "markdown" {
		parts := []string{}
		for _, part := range []string{title, body, link} {
			if part != "" {
				parts = append(parts, part)
			}
		}
		content := strings.Join(parts, "\n")
		if provider == "feishu" {
			return map[string]any{"msg_type": "text", "content": map[string]any{"text": content}}
		}
		return map[string]any{"msgtype": "text", "text": map[string]any{"content": content}}
	}
	if link != "" {
		body += "\n\n[" + link + "](" + link + ")"
	}
	if provider == "feishu" {
		card := map[string]any{"elements": []map[string]any{{"tag": "markdown", "content": body}}}
		if title != "" {
			card["header"] = map[string]any{"title": map[string]any{"tag": "plain_text", "content": title}}
		}
		return map[string]any{"msg_type": "interactive", "card": card}
	}
	heading := strings.TrimSpace(title)
	if heading != "" {
		body = "### " + heading + "\n\n" + body
	}
	if provider == "wecom" {
		return map[string]any{"msgtype": "markdown", "markdown": map[string]any{"content": body}}
	}
	if heading == "" {
		heading, _, _ = strings.Cut(strings.TrimSpace(text(message["text"])), "\n")
	}
	return map[string]any{"msgtype": "markdown", "markdown": map[string]any{"title": clip(heading, 64, ""), "text": body}}
}

func clip(value string, units int, suffix string) string {
	// Provider limits count UTF-16 code units.
	width := func(r rune) int {
		if r > 0xffff {
			return 2
		}
		return 1
	}
	length := 0
	for _, r := range value {
		length += width(r)
	}
	if length <= units {
		return value
	}
	for _, r := range suffix {
		units -= width(r)
	}
	for i, r := range value {
		units -= width(r)
		if units < 0 {
			return value[:i] + suffix
		}
	}
	return value
}

func signBase64(key, value string) string {
	mac := hmac.New(sha256.New, []byte(key))
	_, _ = io.WriteString(mac, value)
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func containsAny(value string, fragments ...string) bool {
	for _, fragment := range fragments {
		if strings.Contains(value, fragment) {
			return true
		}
	}
	return false
}

func webhookRefusal(code, detail string) error {
	category, message, retry := "provider", "IM Provider rejected the message.", false
	lowerCode, detail := strings.ToLower(code), strings.ToLower(detail)
	switch {
	case code == "429" || code == "45009" || code == "130101" || containsAny(detail, "rate limit", "too many", "too fast", "frequency", "frequent", "限流", "频率", "频繁"):
		category, message, retry = "rate_limit", "IM Provider rate-limited the message.", true
	case code == "310000" && containsAny(detail, "keyword", "关键词"):
		category, message = "content", "IM Provider requires a keyword in the message."
	case code == "310000" && containsAny(detail, "whitelist", "白名单"):
		category, message = "configuration", "IM Provider does not allow this server."
	case containsAny(lowerCode, "token", "sign") || containsAny(detail, "token", "sign", "签名", "timestamp"):
		category, message = "authentication", "IM Provider authentication failed."
	default:
		retry = code == "-1" || containsAny(detail, "system busy", "internal error", "temporarily unavailable", "系统繁忙")
	}
	// Numeric provider codes cannot disclose a webhook token or payload copied into a response.
	if _, err := strconv.ParseInt(code, 10, 64); err != nil {
		code = "IM_PROVIDER_REJECTED"
	}
	return failure(code, category, message, retry, false)
}

const maxResponseBytes = 64 * 1024

type providerResponse struct {
	status int
	body   map[string]any
}

func (t *Transport) post(ctx context.Context, endpoint, contentType string, body []byte, headers http.Header) (providerResponse, error) {
	var connected atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { connected.Store(true) }})
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return providerResponse{}, failure("INVALID_PROVIDER_CONFIG", "configuration", "Provider address is invalid.", false, false)
	}
	request.GetBody = nil // A broken reused connection must not silently replay a submission.
	request.Header = headers
	request.Header.Set("Content-Type", contentType)
	response, err := t.httpClient.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return providerResponse{}, failure("HTTP_ABORTED", "timeout", "Provider network request failed.", !connected.Load(), connected.Load())
		}
		return providerResponse{}, failure("HTTP_NETWORK_ERROR", "network", "Provider network request failed.", !connected.Load(), connected.Load())
	}
	defer response.Body.Close()
	result := providerResponse{status: response.StatusCode}
	if response.StatusCode >= 300 && response.StatusCode < 400 {
		return result, nil
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return providerResponse{}, failure("HTTP_ABORTED", "timeout", "Provider network request failed.", false, true)
		}
		return result, nil
	}
	if len(data) <= maxResponseBytes {
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.UseNumber()
		var extra any
		if decoder.Decode(&result.body) != nil || decoder.Decode(&extra) != io.EOF {
			result.body = nil
		}
	}
	return result, nil
}

func httpCategory(status int) string {
	switch {
	case status == 401 || status == 403:
		return "authentication"
	case status == 404 || status >= 300 && status < 400:
		return "configuration"
	case status == 429:
		return "rate_limit"
	case status >= 500:
		return "provider"
	default:
		return "content"
	}
}
