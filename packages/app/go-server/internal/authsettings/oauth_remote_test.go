package authsettings

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"golang.org/x/oauth2"
)

func TestOIDCVerifiesSignedIdentityAndNonce(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var identity *httptest.Server
	identity = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(discoveryDocument{Issuer: identity.URL, Authorization: identity.URL + "/authorize", Token: identity.URL + "/token", JWKS: identity.URL + "/keys"})
		case "/keys":
			_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, Algorithm: string(jose.RS256), Use: "sig"}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer identity.Close()
	p := provider{id: "enterprise", kind: "oidc", values: map[string]any{"clientId": "test-client", "clientSecret": "test-only", "discoveryUrl": identity.URL + "/.well-known/openid-configuration"}}
	remote, err := remoteProvider(t.Context(), p, "http://localhost/callback")
	if err != nil {
		t.Fatal(err)
	}
	signed := func(audience, nonce string) string {
		t.Helper()
		jwt, _ := json.Marshal(map[string]any{"iss": identity.URL, "sub": "enterprise-user", "aud": audience, "nonce": nonce, "iat": time.Now().Unix(), "exp": time.Now().Add(time.Minute).Unix(), "email": "person@example.com", "email_verified": true})
		object, err := signer.Sign(jwt)
		if err != nil {
			t.Fatal(err)
		}
		serial, err := object.CompactSerialize()
		if err != nil {
			t.Fatal(err)
		}
		return serial
	}
	token := func(value string) *oauth2.Token {
		return (&oauth2.Token{}).WithExtra(map[string]any{"id_token": value})
	}
	profile, err := remote.profile(t.Context(), p, token(signed("test-client", "issued-nonce")), "issued-nonce")
	if err != nil || profile.Subject != "enterprise-user" || !profile.Verified {
		t.Fatalf("verified profile = %+v, %v", profile, err)
	}
	for _, credentials := range []struct{ name, client, nonce string }{{"wrong audience", "other-client", "issued-nonce"}, {"wrong nonce", "test-client", "other-nonce"}} {
		t.Run(credentials.name, func(t *testing.T) {
			if _, err := remote.profile(t.Context(), p, token(signed(credentials.client, credentials.nonce)), "issued-nonce"); err == nil {
				t.Fatal("incorrect assertion was accepted")
			}
		})
	}
}
