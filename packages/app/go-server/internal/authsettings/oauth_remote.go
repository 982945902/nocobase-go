package authsettings

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

type socialEndpoint struct {
	authorize, token, profile, discovery string
	scopes                               []string
}

var socials = map[string]socialEndpoint{
	"google":    {discovery: "https://accounts.google.com/.well-known/openid-configuration", scopes: []string{"openid", "email", "profile"}},
	"microsoft": {discovery: "https://login.microsoftonline.com/{tenant}/v2.0/.well-known/openid-configuration", scopes: []string{"openid", "email", "profile"}},
	"apple":     {discovery: "https://appleid.apple.com/.well-known/openid-configuration", scopes: []string{"openid", "name", "email"}},
	"github":    {authorize: "https://github.com/login/oauth/authorize", token: "https://github.com/login/oauth/access_token", profile: "https://api.github.com/user", scopes: []string{"read:user", "user:email"}},
	"gitlab":    {discovery: "https://gitlab.com/.well-known/openid-configuration", scopes: []string{"openid", "email", "profile"}},
	"discord":   {authorize: "https://discord.com/oauth2/authorize", token: "https://discord.com/api/oauth2/token", profile: "https://discord.com/api/users/@me", scopes: []string{"identify", "email"}},
	"slack":     {discovery: "https://slack.com/.well-known/openid-configuration", scopes: []string{"openid", "email", "profile"}},
	"line":      {discovery: "https://access.line.me/.well-known/openid-configuration", scopes: []string{"openid", "profile", "email"}},
	"wechat":    {authorize: "https://open.weixin.qq.com/connect/qrconnect", token: "https://api.weixin.qq.com/sns/oauth2/access_token", profile: "https://api.weixin.qq.com/sns/userinfo", scopes: []string{"snsapi_login"}},
}
var tenantPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9.-]{0,126}$`)

func providerSupported(p provider) bool {
	if len(p.missing) > 0 || !providerPattern.MatchString(p.id) || p.id == "credential" {
		return false
	}
	if p.kind == "social" {
		if _, exists := socials[p.id]; !exists {
			return false
		}
		if p.id == "microsoft" {
			tenant := text(p.values["tenantId"])
			return tenant == "" || tenantPattern.MatchString(tenant)
		}
		return true
	}
	if p.kind != "oidc" {
		return false
	}
	if discovery := text(p.values["discoveryUrl"]); discovery != "" {
		return safeProviderURL(discovery)
	}
	for _, key := range []string{"authorizationUrl", "tokenUrl"} {
		if !safeProviderURL(text(p.values[key])) {
			return false
		}
	}
	return safeProviderURL(text(p.values["userInfoUrl"]))
}

func safeProviderURL(value string) bool {
	u, valid := endpoint(value)
	if !valid {
		return false
	}
	switch strings.ToLower(u.Hostname()) {
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	return u.Scheme == "https"
}

func providerJSON(ctx context.Context, method, address, bearer string, target any) error {
	if !safeProviderURL(address) {
		return invalidRemote()
	}
	request, err := http.NewRequestWithContext(ctx, method, address, nil)
	if err != nil {
		return err
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", "NocoBase")
	if bearer != "" {
		request.Header.Set("Authorization", "Bearer "+bearer)
	}
	response, err := probeClient.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("provider status %d", response.StatusCode)
	}
	decoder := json.NewDecoder(io.LimitReader(response.Body, 1<<20))
	decoder.UseNumber()
	return decoder.Decode(target)
}

type remote struct {
	config                 oauth2.Config
	issuer, jwks, userInfo string
}
type discoveryDocument struct {
	Issuer        string `json:"issuer"`
	Authorization string `json:"authorization_endpoint"`
	Token         string `json:"token_endpoint"`
	UserInfo      string `json:"userinfo_endpoint"`
	JWKS          string `json:"jwks_uri"`
}

func (r remote) exchange(ctx context.Context, p provider, code string, options []oauth2.AuthCodeOption) (*oauth2.Token, error) {
	if isWeChat(p) {
		return wechatExchange(ctx, r.config.Endpoint.TokenURL, url.Values{"appid": {r.config.ClientID}, "secret": {r.config.ClientSecret}, "code": {code}, "grant_type": {"authorization_code"}})
	}
	return r.config.Exchange(context.WithValue(ctx, oauth2.HTTPClient, probeClient), code, options...)
}

func (r remote) endpoints() [5]string {
	return [5]string{r.config.Endpoint.AuthURL, r.config.Endpoint.TokenURL, r.issuer, r.jwks, r.userInfo}
}

func remoteProvider(ctx context.Context, p provider, redirect string) (remote, error) {
	values := p.values
	options := socials[p.id]
	scopes := splitList(values["scopes"])
	discovery, authorize, token, userInfo := text(values["discoveryUrl"]), text(values["authorizationUrl"]), text(values["tokenUrl"]), text(values["userInfoUrl"])
	if p.kind == "social" {
		discovery, authorize, token, userInfo = options.discovery, options.authorize, options.token, options.profile
		if p.id == "microsoft" {
			tenant := text(values["tenantId"])
			if tenant == "" {
				tenant = "common"
			}
			if !tenantPattern.MatchString(tenant) || strings.Contains(tenant, "..") {
				return remote{}, invalidRemote()
			}
			discovery = strings.Replace(discovery, "{tenant}", tenant, 1)
		}
		if len(scopes) == 0 {
			scopes = options.scopes
		}
	} else if len(scopes) == 0 {
		scopes = []string{"openid", "profile", "email"}
	}
	clientID, secret := valueString(values["clientId"]), valueString(values["clientSecret"])
	method := text(record(values["tokenEndpointAuth"])["method"])
	if method == "" {
		method = text(values["tokenEndpointAuthMethod"])
	}
	style := oauth2.AuthStyleAutoDetect
	switch method {
	case "client_secret_basic":
		style = oauth2.AuthStyleInHeader
	case "none":
		secret = ""
		fallthrough
	case "client_secret_post":
		style = oauth2.AuthStyleInParams
	case "":
	default:
		return remote{}, invalidRemote()
	}
	result := remote{config: oauth2.Config{ClientID: clientID, ClientSecret: secret, RedirectURL: redirect, Scopes: scopes}}
	if discovery != "" {
		var doc discoveryDocument
		if err := providerJSON(ctx, http.MethodGet, discovery, "", &doc); err != nil {
			return remote{}, err
		}
		if !safeProviderURL(doc.Issuer) || !safeProviderURL(doc.JWKS) {
			return remote{}, invalidRemote()
		}
		if authorize == "" {
			authorize = doc.Authorization
		}
		if token == "" {
			token = doc.Token
		}
		if userInfo == "" {
			userInfo = doc.UserInfo
		}
		result.issuer, result.jwks = doc.Issuer, doc.JWKS
	}
	if !safeProviderURL(authorize) || !safeProviderURL(token) || (userInfo != "" && !safeProviderURL(userInfo)) {
		return remote{}, invalidRemote()
	}
	result.userInfo = userInfo
	result.config.Endpoint = oauth2.Endpoint{AuthURL: authorize, TokenURL: token, AuthStyle: style}
	return result, nil
}

type oauthProfile struct {
	Subject, Email, Name, Image string
	Verified                    bool
}

func (r remote) profile(ctx context.Context, p provider, token *oauth2.Token, nonce string) (oauthProfile, error) {
	if isWeChat(p) {
		return wechatProfile(ctx, r.userInfo, token)
	}
	claims := map[string]any{}
	if r.issuer != "" {
		raw, _ := token.Extra("id_token").(string)
		if raw == "" {
			return oauthProfile{}, invalidRemote()
		}
		ctx = oidc.ClientContext(ctx, probeClient)
		issuer := r.issuer
		if p.id == "microsoft" && p.kind == "social" && strings.Contains(issuer, "{tenantid}") {
			// Microsoft's common endpoint declares an issuer template. Verify the token against the concrete issuer,
			// then check the signed tenant claim below before accepting the account.
			verifier := oidc.NewVerifier(issuer, oidc.NewRemoteKeySet(ctx, r.jwks), &oidc.Config{ClientID: r.config.ClientID, SkipIssuerCheck: true})
			id, err := verifier.Verify(ctx, raw)
			if err != nil || id.Nonce != nonce || id.Claims(&claims) != nil {
				return oauthProfile{}, invalidRemote()
			}
			tenant := text(claims["tid"])
			if !tenantPattern.MatchString(tenant) || strings.Replace(issuer, "{tenantid}", tenant, 1) != id.Issuer {
				return oauthProfile{}, invalidRemote()
			}
			claims["sub"] = id.Subject
		} else {
			verifier := oidc.NewVerifier(issuer, oidc.NewRemoteKeySet(ctx, r.jwks), &oidc.Config{ClientID: r.config.ClientID})
			id, err := verifier.Verify(ctx, raw)
			if err != nil || id.Nonce != nonce || id.Claims(&claims) != nil {
				return oauthProfile{}, invalidRemote()
			}
			claims["sub"] = id.Subject
		}
		if r.userInfo != "" && text(claims["email"]) == "" && token.AccessToken != "" {
			extra := map[string]any{}
			if err := providerJSON(ctx, http.MethodGet, r.userInfo, token.AccessToken, &extra); err == nil && text(claims["sub"]) == text(extra["sub"]) {
				for key, value := range extra {
					if claims[key] == nil {
						claims[key] = value
					}
				}
			}
		}
	} else {
		if r.userInfo == "" || token.AccessToken == "" {
			return oauthProfile{}, invalidRemote()
		}
		if err := providerJSON(ctx, http.MethodGet, r.userInfo, token.AccessToken, &claims); err != nil {
			return oauthProfile{}, err
		}
	}
	profile := oauthProfile{Subject: text(claims["sub"]), Email: text(claims["email"]), Name: text(claims["name"]), Image: text(claims["picture"]), Verified: claims["email_verified"] == true || claims["email_verified"] == "true"}
	if profile.Subject == "" {
		profile.Subject = text(claims["id"])
		if number, ok := claims["id"].(json.Number); ok {
			profile.Subject = number.String()
		}
	}
	if p.id == "github" && p.kind == "social" {
		var emails []struct {
			Email    string `json:"email"`
			Primary  bool   `json:"primary"`
			Verified bool   `json:"verified"`
		}
		if err := providerJSON(ctx, http.MethodGet, "https://api.github.com/user/emails", token.AccessToken, &emails); err == nil {
			for _, entry := range emails {
				if entry.Primary && entry.Verified {
					profile.Email, profile.Verified = entry.Email, true
					break
				}
			}
		}
		profile.Image = text(claims["avatar_url"])
		if profile.Name == "" {
			profile.Name = text(claims["login"])
		}
	}
	if p.id == "discord" && p.kind == "social" {
		profile.Verified = claims["verified"] == true
		if profile.Name == "" {
			profile.Name = text(claims["username"])
		}
	}
	if profile.Subject == "" || len(profile.Subject) > 320 {
		return oauthProfile{}, invalidRemote()
	}
	return profile, nil
}
