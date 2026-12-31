package authsettings

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/oauth2"
)

const wechatRefresh = "https://api.weixin.qq.com/sns/oauth2/refresh_token"

func isWeChat(p provider) bool { return p.kind == "social" && p.id == "wechat" }

func wechatAuthorize(c oauth2.Config, state string, values map[string]any) (string, error) {
	target, err := url.Parse(c.Endpoint.AuthURL)
	if err != nil {
		return "", err
	}
	language := "cn"
	if values["lang"] == "en" {
		language = "en"
	}
	target.RawQuery = url.Values{"appid": {c.ClientID}, "redirect_uri": {c.RedirectURL}, "state": {state}, "scope": {strings.Join(c.Scopes, ",")}, "response_type": {"code"}, "lang": {language}}.Encode()
	target.Fragment = "wechat_redirect"
	return target.String(), nil
}

func wechatExchange(ctx context.Context, address string, query url.Values) (*oauth2.Token, error) {
	var result struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int    `json:"expires_in"`
		OpenID       string `json:"openid"`
		UnionID      string `json:"unionid"`
		Scope        string `json:"scope"`
		ErrorCode    int    `json:"errcode"`
	}
	if err := providerJSON(ctx, http.MethodGet, address+"?"+query.Encode(), "", &result); err != nil {
		return nil, err
	}
	if result.ErrorCode != 0 || result.AccessToken == "" {
		return nil, invalidRemote()
	}
	token := &oauth2.Token{AccessToken: result.AccessToken, RefreshToken: result.RefreshToken, TokenType: "Bearer"}
	if result.ExpiresIn > 0 {
		token.Expiry = time.Now().Add(time.Duration(result.ExpiresIn) * time.Second)
	}
	return token.WithExtra(map[string]any{"scope": result.Scope, "openid": result.OpenID, "unionid": result.UnionID}), nil
}

func wechatProfile(ctx context.Context, address string, token *oauth2.Token) (oauthProfile, error) {
	openID := text(token.Extra("openid"))
	if openID == "" || token.AccessToken == "" {
		return oauthProfile{}, invalidRemote()
	}
	var result struct {
		OpenID    string `json:"openid"`
		UnionID   string `json:"unionid"`
		Name      string `json:"nickname"`
		Email     string `json:"email"`
		Image     string `json:"headimgurl"`
		ErrorCode int    `json:"errcode"`
	}
	query := url.Values{"access_token": {token.AccessToken}, "openid": {openID}, "lang": {"zh_CN"}}
	if err := providerJSON(ctx, http.MethodGet, address+"?"+query.Encode(), "", &result); err != nil {
		return oauthProfile{}, err
	}
	if result.ErrorCode != 0 || result.OpenID != "" && result.OpenID != openID {
		return oauthProfile{}, invalidRemote()
	}
	subject := result.UnionID
	if subject == "" {
		subject = text(token.Extra("unionid"))
	}
	if subject == "" {
		subject = openID
	}
	if len(subject) > 320 {
		return oauthProfile{}, invalidRemote()
	}
	email := result.Email
	if email == "" {
		email = subject + "@wechat.placeholder.invalid"
	}
	return oauthProfile{Subject: subject, Name: result.Name, Image: result.Image, Email: email}, nil
}
