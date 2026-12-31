package mail

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"strings"
	"testing"
)

func TestMailCredentialIsolation(t *testing.T) {
	secret := rand.Text() + rand.Text()
	for _, path := range []string{"/me/mail/accounts/connect", "/mail/settings/providers", "/mail/settings/runtime"} {
		method := "POST"
		if path == "/mail/settings/runtime" {
			method = "PATCH"
		}
		m := NewMetadata(nil, "actor", method, path, "")
		if m.scope.connect {
			m.connection = &connectionAttempt{}
		}
		body := obj{"password": secret, "username": secret, "clientSecret": secret, "pushWebhookSecret": secret, "imap": obj{"password": secret}, "quota": []any{obj{"accessToken": secret}}}
		raw, _ := json.Marshal(body)
		safe := m.ProtectBody(raw)
		if bytes.Contains(safe, []byte(secret)) || !json.Valid(safe) {
			t.Fatalf("secret exposed in %s", path)
		}
		if m.scope.connect {
			var data obj
			if json.Unmarshal(safe, &data) != nil || data["username"] != m.connection.subject || data["password"] != m.connection.marker || m.connection.input.Password != secret || m.connection.input.Username != secret {
				t.Fatal("lost host binding")
			}
			raw, _ = json.Marshal(obj{"username": strings.Repeat("界", 4001), "password": "  "})
			var invalid obj
			if json.Unmarshal(m.ProtectBody(raw), &invalid) != nil || invalid["username"] != nil || invalid["password"] != "" {
				t.Fatal("invalid input became a usable credential")
			}
		} else if m.settings.secret != secret || m.settings.marker == "" {
			t.Fatal("lost settings secret")
		}
	}
}
