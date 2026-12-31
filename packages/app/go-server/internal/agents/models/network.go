package models

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"nocobase.local/server/internal/secrets"
)

const providerUserAgent = "nocobase-agents/3.0.0-beta.6"

// ModelError contains a bounded, credential-free provider failure.
type ModelError struct {
	Code    string
	Status  int
	Message string
	failure *checkFailure
}

func (e *ModelError) Error() string { return e.Message }

func (e *ModelError) HTTPStatus() int { return e.Status }

func modelFailure(code, reason, message string) *ModelError {
	return &ModelError{Code: code, Message: message, failure: &checkFailure{Reason: reason}}
}

type connection struct {
	provider   providerRegistration
	baseURL    string
	key        string
	demoClient *http.Client
}

func openConnection(s service, keys secrets.Keyring) (connection, error) {
	c := connection{provider: providerOf(s.Provider)}
	if c.provider.Name == "" {
		err := modelFailure("config", "providerUnavailable", fmt.Sprintf("The model provider %q is not available: the plugin that provided it is not registered.", s.Provider))
		err.failure.Provider = s.Provider
		return c, err
	}
	if s.BaseURL != nil {
		c.baseURL = *s.BaseURL
	} else if c.provider.DefaultBaseURL != nil {
		c.baseURL = *c.provider.DefaultBaseURL
	}
	if s.Key != nil {
		key, err := keys.Open(*s.Key, s.Name)
		if err != nil {
			return c, modelFailure("auth", "unexpected", "The service’s API key cannot be read with this application’s secrets keys; set it again.")
		}
		c.key = key
	}
	return c, nil
}

// The server makes requests on behalf of less privileged callers. Resolve once and
// dial the vetted IP directly so DNS changes cannot redirect the actual connection.
func providerDial(allowOllama bool) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		hostname, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
		if allowOllama && hostname == "127.0.0.1" && port == "11434" {
			return dialer.DialContext(ctx, network, addr)
		}
		ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", hostname)
		if err != nil {
			return nil, err
		}
		var failure error
		for _, ip := range ips {
			ip = ip.Unmap()
			if !allowedIP(ip) {
				continue
			}
			conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if err == nil {
				return conn, nil
			}
			failure = err
		}
		if failure != nil {
			return nil, failure
		}
		return nil, errors.New("provider address is not permitted")
	}
}

var nonglobal = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("168.63.129.16/32"), netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"), netip.MustParsePrefix("::/96"),
	netip.MustParsePrefix("64:ff9b::/96"), netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("100::/64"), netip.MustParsePrefix("2001::/32"),
	netip.MustParsePrefix("2001:db8::/32"), netip.MustParsePrefix("2002::/16"),
}

func allowedIP(ip netip.Addr) bool {
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.Zone() != "" {
		return false
	}
	for _, prefix := range nonglobal {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}

func newProviderClient(allowOllama bool) *http.Client {
	return &http.Client{
		Transport:     &http.Transport{DialContext: providerDial(allowOllama), ForceAttemptHTTP2: true, TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: 30 * time.Second, IdleConnTimeout: 90 * time.Second, MaxIdleConns: 32, MaxResponseHeaderBytes: 1 << 20},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

var publicClient = newProviderClient(false)
var ollamaClient = newProviderClient(true)

func (c connection) invoke(ctx context.Context, method, endpoint string, payload any, conversation string) (*http.Response, error) {
	if c.baseURL == "" {
		return nil, modelFailure("config", "baseUrlRequired", "Set the base URL of the provider’s API.")
	}
	var body io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(data)
	}
	request, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.baseURL, "/")+endpoint, body)
	if err != nil || request.URL.Hostname() == "" || request.URL.User != nil || request.URL.Fragment != "" || request.URL.Scheme != "http" && request.URL.Scheme != "https" {
		return nil, modelFailure("config", "baseUrlRequired", "Set a valid base URL for the provider’s API.")
	}
	request.Header.Set("User-Agent", providerUserAgent)
	if payload != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if c.key != "" {
		switch c.provider.protocol {
		case "anthropic":
			request.Header.Set("x-api-key", c.key)
		case "google":
			request.Header.Set("x-goog-api-key", c.key)
		default:
			request.Header.Set("Authorization", "Bearer "+c.key)
		}
	}
	if c.provider.protocol == "anthropic" {
		request.Header.Set("anthropic-version", "2023-06-01")
	}
	hostname := strings.ToLower(request.URL.Hostname())
	if hostname == "opencode.ai" || strings.HasSuffix(hostname, ".opencode.ai") {
		if conversation == "" {
			conversation = uuid.NewString()
		}
		digest := sha256.Sum256([]byte(conversation))
		request.Header.Set("x-opencode-session", hex.EncodeToString(digest[:16]))
	}
	client := publicClient
	if c.demoClient != nil {
		client = c.demoClient
	} else if c.provider.Name == "ollama" && c.baseURL == *providerOf("ollama").DefaultBaseURL {
		client = ollamaClient
	}
	response, err := client.Do(request)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, modelFailure("network", "timeout", "The model did not answer in time.")
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, modelFailure("network", "unreachable", "The provider could not be reached.")
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		defer response.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(response.Body, 64<<10))
		return nil, providerFailure(response.StatusCode, raw, c.key)
	}
	return response, nil
}

func providerFailure(status int, raw []byte, key string) *ModelError {
	var payload struct {
		Error   json.RawMessage `json:"error"`
		Message string          `json:"message"`
	}
	var fields struct {
		Message string `json:"message"`
		Code    string `json:"code"`
		Type    string `json:"type"`
		Status  string `json:"status"`
	}
	_ = json.Unmarshal(raw, &payload)
	if json.Unmarshal(payload.Error, &fields) != nil {
		_ = json.Unmarshal(payload.Error, &fields.Message)
	}
	message := fields.Message
	if message == "" {
		message = payload.Message
	}
	failure := &ModelError{Status: status, Code: "unknown"}
	normalized := strings.ToLower(message)
	switch {
	case fields.Code == "context_length_exceeded" || strings.Contains(normalized, "maximum context length") || strings.Contains(normalized, "context window") || strings.Contains(normalized, "too many tokens"):
		failure.Code = "contextOverflow"
	case status == 402 || fields.Code == "insufficient_quota" || fields.Type == "insufficient_quota":
		failure.Code = "quota"
	case status == 401 || status == 403 || strings.Contains(string(raw), "API_KEY_INVALID"):
		failure.Code = "auth"
	case status == 429:
		failure.Code = "rateLimit"
	case status == 404 || fields.Code == "model_not_found":
		failure.Code = "config"
	case fields.Code == "content_filter" || strings.Contains(normalized, "content filter"):
		failure.Code = "filtered"
	case status >= 500:
		failure.Code = "network"
	case status == 400 || status == 422:
		failure.Code = "badResponse"
	}
	if key != "" {
		message = strings.ReplaceAll(message, key, "[redacted]")
		message = strings.ReplaceAll(message, url.QueryEscape(key), "[redacted]")
	}
	if message == "" {
		failure.Message = fmt.Sprintf("The provider answered HTTP %d.", status)
		failure.failure = &checkFailure{Reason: "httpStatus", Status: status}
	} else {
		failure.Message = trimLimit(message, 500)
	}
	return failure
}

func readProviderJSON(response *http.Response, data any) error {
	defer response.Body.Close()
	body := &io.LimitedReader{R: response.Body, N: 8 << 20}
	decoder := json.NewDecoder(body)
	if err := decoder.Decode(data); err != nil {
		return err
	}
	if err := decoder.Decode(new(json.RawMessage)); err != io.EOF || body.N == 0 {
		return errors.New("invalid provider JSON response")
	}
	return nil
}
