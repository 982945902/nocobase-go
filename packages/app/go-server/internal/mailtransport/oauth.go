package mailtransport

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

const maxProviderJSON = 56 << 20

type OAuthIdentity struct {
	Address       string
	DisplayName   string
	IsPrimary     bool
	CanSend       bool
	SignatureHTML string
}

type Authorization struct {
	Address     string
	DisplayName string
	Subject     string
	Identities  []OAuthIdentity
	Credential  Credential
}

type OAuthRequest struct {
	RedirectURI string
	State       string
	Verifier    string
	Code        string
	Scopes      []string
}

func (c *Client) configureOAuth() error {
	config := &c.config.OAuth
	if c.config.Provider == "gmail" {
		if config.APIBaseURL == "" {
			config.APIBaseURL = "https://gmail.googleapis.com/gmail/v1"
		}
		if config.AuthorizationEndpoint == "" {
			config.AuthorizationEndpoint = "https://accounts.google.com/o/oauth2/v2/auth"
		}
		if config.TokenEndpoint == "" {
			config.TokenEndpoint = "https://oauth2.googleapis.com/token"
		}
		if len(config.Scopes) == 0 {
			config.Scopes = []string{"https://www.googleapis.com/auth/gmail.modify", "https://www.googleapis.com/auth/gmail.settings.basic"}
		}
	} else {
		if config.APIBaseURL == "" {
			config.APIBaseURL = "https://graph.microsoft.com/v1.0"
		}
		tenant := config.TenantID
		if tenant == "" {
			tenant = config.Tenant
		}
		if tenant == "" {
			tenant = "common"
		}
		authority := strings.TrimRight(config.AuthorityBaseURL, "/")
		if authority == "" {
			authority = "https://login.microsoftonline.com"
		}
		if config.AuthorizationEndpoint == "" {
			config.AuthorizationEndpoint = authority + "/" + url.PathEscape(tenant) + "/oauth2/v2.0/authorize"
		}
		if config.TokenEndpoint == "" {
			config.TokenEndpoint = authority + "/" + url.PathEscape(tenant) + "/oauth2/v2.0/token"
		}
		if len(config.Scopes) == 0 {
			config.Scopes = []string{"openid", "profile", "email", "offline_access", "https://graph.microsoft.com/User.Read", "https://graph.microsoft.com/Mail.ReadWrite", "https://graph.microsoft.com/Mail.Send"}
		}
	}
	config.APIBaseURL = strings.TrimRight(config.APIBaseURL, "/")
	for _, endpoint := range []string{config.APIBaseURL, config.AuthorizationEndpoint, config.TokenEndpoint} {
		parsed, err := url.Parse(endpoint)
		if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.Fragment != "" || parsed.Opaque != "" {
			return errors.New("invalid OAuth provider endpoint")
		}
	}
	client := http.Client{}
	if config.HTTPClient != nil {
		client = *config.HTTPClient
	}
	if client.Timeout == 0 {
		client.Timeout = 30 * time.Second
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	c.http = &client
	return nil
}

func (c *Client) oauthScopes(requested []string) ([]string, error) {
	if len(requested) == 0 {
		return slices.Clone(c.config.OAuth.Scopes), nil
	}
	for _, scope := range requested {
		if !slices.Contains(c.config.OAuth.Scopes, scope) {
			return nil, errors.New("OAuth scope is not configured for this provider")
		}
	}
	return requested, nil
}

func (c *Client) AuthorizationURL(input OAuthRequest) (string, error) {
	if c.http == nil {
		return "", ErrUnsupported
	}
	if c.config.OAuth.ClientID == "" || input.RedirectURI == "" || input.State == "" || input.Verifier == "" {
		return "", ErrCredentials
	}
	scopes, err := c.oauthScopes(input.Scopes)
	if err != nil {
		return "", err
	}
	endpoint, err := url.Parse(c.config.OAuth.AuthorizationEndpoint)
	if err != nil {
		return "", ErrCredentials
	}
	values := endpoint.Query()
	hash := sha256.Sum256([]byte(input.Verifier))
	values.Set("code_challenge", base64.RawURLEncoding.EncodeToString(hash[:]))
	values.Set("code_challenge_method", "S256")
	values.Set("client_id", c.config.OAuth.ClientID)
	values.Set("response_type", "code")
	values.Set("redirect_uri", input.RedirectURI)
	values.Set("state", input.State)
	values.Set("scope", strings.Join(scopes, " "))
	if c.config.Provider == "gmail" {
		values.Set("access_type", "offline")
		values.Set("prompt", "consent")
		values.Set("include_granted_scopes", "true")
	} else {
		values.Set("response_mode", "query")
	}
	endpoint.RawQuery = values.Encode()
	return endpoint.String(), nil
}

func (c *Client) ExchangeAuthorization(ctx context.Context, input OAuthRequest) (Authorization, error) {
	if c.http == nil {
		return Authorization{}, ErrUnsupported
	}
	if input.Code == "" || input.RedirectURI == "" || input.Verifier == "" {
		return Authorization{}, ErrCredentials
	}
	scopes, err := c.oauthScopes(input.Scopes)
	if err != nil {
		return Authorization{}, err
	}
	values := url.Values{"grant_type": {"authorization_code"}, "redirect_uri": {input.RedirectURI}, "code": {input.Code}, "code_verifier": {input.Verifier}}
	if c.config.Provider == "microsoft" {
		values.Set("scope", strings.Join(scopes, " "))
	}
	credential, err := c.exchangeToken(ctx, values, Credential{Scopes: scopes})
	if err != nil {
		return Authorization{}, err
	}
	return c.authorizationProfile(ctx, credential)
}

func (c *Client) RefreshAuthorization(ctx context.Context, credential Credential) (Credential, error) {
	if c.http == nil {
		return Credential{}, ErrUnsupported
	}
	if credential.RefreshToken == "" {
		return Credential{}, ErrCredentials
	}
	values := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {credential.RefreshToken}}
	if c.config.Provider == "microsoft" && len(credential.Scopes) > 0 {
		values.Set("scope", strings.Join(credential.Scopes, " "))
	}
	return c.exchangeToken(ctx, values, credential)
}

func (c *Client) exchangeToken(ctx context.Context, values url.Values, previous Credential) (Credential, error) {
	config := c.config.OAuth
	if config.ClientID == "" || config.ClientSecret == "" {
		return Credential{}, ErrCredentials
	}
	values.Set("client_id", config.ClientID)
	values.Set("client_secret", config.ClientSecret)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, config.TokenEndpoint, strings.NewReader(values.Encode()))
	if err != nil {
		return Credential{}, ErrCredentials
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := c.http.Do(request)
	if err != nil {
		return Credential{}, protocolError(ctx, "OAuth", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return Credential{}, ErrCredentials
	}
	data, err := readLimited(response.Body, 1<<20)
	if err != nil {
		return Credential{}, protocolError(ctx, "OAuth", err)
	}
	var token struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
		Scope        string `json:"scope"`
	}
	if json.Unmarshal(data, &token) != nil || token.AccessToken == "" {
		return Credential{}, ErrCredentials
	}
	previous.AccessToken = token.AccessToken
	if token.RefreshToken != "" {
		previous.RefreshToken = token.RefreshToken
	}
	previous.ExpiresAt = time.Time{}
	if token.ExpiresIn > 0 && token.ExpiresIn <= 365*24*60*60 {
		previous.ExpiresAt = time.Now().Add(time.Duration(token.ExpiresIn) * time.Second)
	}
	if token.Scope != "" {
		previous.Scopes = strings.Fields(token.Scope)
	}
	return previous, nil
}

func validAccess(credential Credential) bool {
	return credential.AccessToken != "" && (credential.ExpiresAt.IsZero() || time.Until(credential.ExpiresAt) > time.Minute)
}

func (c *Client) access(ctx context.Context, account Account) (string, error) {
	credential, err := c.credential(ctx, account)
	if err != nil {
		return "", err
	}
	if validAccess(credential) {
		return credential.AccessToken, nil
	}
	updated, err := c.RefreshAuthorization(ctx, credential)
	if err == nil && c.config.OAuth.StoreCredential != nil {
		err = c.config.OAuth.StoreCredential(ctx, account, credential, updated)
	}
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if current, resolveErr := c.credential(ctx, account); resolveErr == nil && validAccess(current) && current.AccessToken != credential.AccessToken {
			return current.AccessToken, nil
		}
		return "", err
	}
	return updated.AccessToken, nil
}

type providerHTTPError struct{ code int }

func (e *providerHTTPError) Error() string {
	return fmt.Sprintf("mail provider returned HTTP %d", e.code)
}
func (e *providerHTTPError) Is(other error) bool {
	return (e.code == 404 && other == ErrNotFound) || ((e.code == 401 || e.code == 403) && other == ErrCredentials)
}

func (c *Client) providerURL(path string) (string, error) {
	base, err := url.Parse(c.config.OAuth.APIBaseURL)
	if err != nil {
		return "", ErrInvalidCursor
	}
	if strings.HasPrefix(path, "/") && !strings.HasPrefix(path, "//") && !strings.Contains(path, "\\") {
		path = c.config.OAuth.APIBaseURL + path
	}
	parsed, err := url.Parse(path)
	if err != nil || parsed.User != nil || parsed.Fragment != "" || parsed.Scheme != base.Scheme || !strings.EqualFold(parsed.Host, base.Host) || !strings.HasPrefix(parsed.Path, base.Path+"/") || strings.Contains(parsed.Path, "\\") {
		return "", ErrInvalidCursor
	}
	for _, segment := range strings.Split(parsed.Path, "/") {
		if segment == "." || segment == ".." {
			return "", ErrInvalidCursor
		}
	}
	return parsed.String(), nil
}

func (c *Client) apiRequest(ctx context.Context, token, method, path, contentType string, body io.Reader) (*http.Response, error) {
	endpoint, err := c.providerURL(path)
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return nil, ErrInvalidCursor
	}
	request.Header.Set("Authorization", "Bearer "+token)
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	if c.config.Provider == "microsoft" {
		request.Header.Set("Prefer", `IdType="ImmutableId"`)
	}
	response, err := c.http.Do(request)
	if err != nil {
		return nil, protocolError(ctx, "HTTP mail provider", err)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		response.Body.Close()
		return nil, &providerHTTPError{code: response.StatusCode}
	}
	return response, nil
}

func (c *Client) apiJSON(ctx context.Context, token, method, path string, input, output any) error {
	var reader io.Reader
	var contentType string
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return err
		}
		reader, contentType = bytes.NewReader(data), "application/json"
	}
	response, err := c.apiRequest(ctx, token, method, path, contentType, reader)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if output == nil {
		return nil
	}
	data, err := readLimited(response.Body, maxProviderJSON)
	if err != nil {
		return protocolError(ctx, "HTTP mail provider", err)
	}
	if err := json.Unmarshal(data, output); err != nil {
		return errors.New("invalid JSON from mail provider")
	}
	return nil
}

func (c *Client) apiBytes(ctx context.Context, token, method, path string, limit int64) ([]byte, error) {
	response, err := c.apiRequest(ctx, token, method, path, "", nil)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	return readLimited(response.Body, limit)
}

func apiSubmissionError(err error) (SendResult, error) {
	var detail *providerHTTPError
	if errors.As(err, &detail) && detail.code < 500 {
		return SendResult{Status: "failed"}, err
	}
	return SendResult{Status: "submission_unknown"}, err
}
