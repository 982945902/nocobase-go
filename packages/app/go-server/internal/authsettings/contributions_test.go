package authsettings

import (
	"context"
	"testing"
)

func TestSignInMethodGrants(t *testing.T) {
	owners := []string{"@local/one", "@local/two"}
	for _, raw := range []map[string]any{
		{"@local/absent": signInGrant{Methods: []string{"directory"}}},
		{owners[0]: signInGrant{HiddenProviders: []string{"*"}}},
		{owners[0]: signInGrant{Methods: []string{"password"}}},
		{owners[0]: signInGrant{AuthenticatorTypes: map[string][]string{"username": {}}}},
		{owners[0]: signInGrant{AuthenticatorTypes: map[string][]string{"ping": {"/*"}}}},
		{owners[0]: signInGrant{AuthenticatorTypes: map[string][]string{"ping": {"/ping"}}}, owners[1]: signInGrant{AuthenticatorTypes: map[string][]string{"other": {"/ping"}}}},
		{owners[0]: signInGrant{AuthenticatorTypes: map[string][]string{"ping": {}}}, owners[1]: signInGrant{AuthenticatorTypes: map[string][]string{"ping": {}}}},
		{owners[0]: signInGrant{AuthenticatorTypes: map[string][]string{"office": {}}, OAuthProviders: map[string]oauthGrant{"credential": {Type: "office", Entry: "staff", Kind: "oidc", DiscoveryURL: "https://example.test/.well-known/openid-configuration"}}}},
		{owners[0]: signInGrant{AuthenticatorTypes: map[string][]string{"office": {}}, OAuthProviders: map[string]oauthGrant{"staff": {Type: "other", Entry: "staff", Kind: "oidc", DiscoveryURL: "https://example.test/.well-known/openid-configuration"}}}},
		{owners[0]: signInGrant{AuthenticatorTypes: map[string][]string{"office": {}}, OAuthProviders: map[string]oauthGrant{"staff": {Type: "office", Entry: "staff", Kind: "oidc", DiscoveryURL: "http://example.test/.well-known/openid-configuration"}}}},
		{owners[0]: signInGrant{Methods: []string{"api-key"}}},
		{owners[0]: signInGrant{Methods: []string{"directory"}}, owners[1]: signInGrant{Methods: []string{"directory"}}},
	} {
		if _, err := NewSignInRegistry(raw, owners); err == nil {
			t.Fatalf("accepted invalid deployment grant %v", raw)
		}
	}
	registry, err := NewSignInRegistry(map[string]any{owners[0]: signInGrant{Methods: []string{"directory"}, HiddenProviders: []string{"private"}}}, owners)
	if err != nil {
		t.Fatal(err)
	}
	view := SignInView{Methods: []SignInMethod{{ID: "directory", Status: "enabled"}}, Hidden: []string{"private"}}
	read := func(context.Context, bool) (SignInView, error) { return view, nil }
	if err := registry.RegisterTypes(owners[0], []string{"employee"}, nil); err == nil {
		t.Fatal("method grant authorized a new authenticator")
	}
	if err := registry.Register(owners[1], view, read); err == nil {
		t.Fatal("untrusted plugin registered a trusted method")
	}
	if err := registry.Register(owners[0], view, read); err != nil {
		t.Fatal(err)
	}
	view.Hidden = []string{"github"}
	if _, err := registry.view(t.Context(), false); err == nil {
		t.Fatal("plugin hid an undeclared provider after registration")
	}
	view.Hidden = nil
	view.Methods[0].ID = "api-key"
	if _, err := registry.view(t.Context(), true); err == nil {
		t.Fatal("plugin replaced a native sign-in method after registration")
	}
}

func TestOAuthProviderBindings(t *testing.T) {
	const owner = "@local/directory"
	const origin = "https://example.test"
	grant := oauthGrant{Type: "office", Entry: "staff", Kind: "oidc", AuthorizationURL: origin + "/auth", TokenURL: origin + "/token", UserInfoURL: origin + "/info"}
	registry, err := NewSignInRegistry(map[string]any{owner: signInGrant{AuthenticatorTypes: map[string][]string{"office": {}}, OAuthProviders: map[string]oauthGrant{"staff": grant}}}, []string{owner})
	if err != nil {
		t.Fatal(err)
	}
	s := service{hooks: Hooks{SignInRegistry: registry}}
	d := definition{id: "office", extension: &extensionType{source: typeSource{owner: owner}}, fields: []field{{path: "clientSecret", secret: true}}}
	a := authenticator{name: "staff", kind: "office", values: map[string]any{"clientId": "staff-app", "clientSecret": "local-test-key"}}
	for _, test := range []struct{ key, value string }{{"tokenUrl", origin + "/untrusted"}, {"userInfoUrl", origin + "/other"}, {"authorizationUrl", "https://other.example.test/auth"}, {"clientId", "untrusted"}, {"id", "other"}, {"discoveryUrl", origin + "/discovery"}, {"kind", "social"}} {
		values := map[string]any{"id": "staff", "kind": "oidc", "authorizationUrl": grant.AuthorizationURL, "tokenUrl": grant.TokenURL, "userInfoUrl": grant.UserInfoURL, "clientId": "staff-app", "secret": true}
		values[test.key] = test.value
		built := extensionBuild{Providers: []map[string]any{values}}
		if s.bindProviders(&d, &a, &built, map[string]string{}) == "" || values["clientSecret"] != nil {
			t.Errorf("accepted untrusted %s", test.key)
		}
	}
}
