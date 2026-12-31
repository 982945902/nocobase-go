package mail

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

type authorizationAttempt struct {
	request *http.Request
	input   struct {
		Type, Name, InitialSyncReceivedAfter string
		Scopes                               []string
		SyncFolderIDs                        []string
	}
	callback                                             *url.URL
	state, verifier, binding, marker, reference, expires string
	configured, saved                                    bool
}

func (a *authorizationAttempt) protect(body []byte) []byte {
	var fields obj
	if json.Unmarshal(body, &fields) != nil {
		return []byte("!")
	}
	if fields == nil {
		return []byte("null")
	}
	for k, v := range fields {
		switch k {
		case "type", "name", "initialSyncReceivedAfter":
			if _, ok := v.(string); !ok {
				fields[k] = nil
			}
		case "scopes", "syncFolderIds":
			if values, ok := v.([]any); ok {
				for i, v := range values {
					if _, ok := v.(string); !ok {
						values[i] = nil
					}
				}
			} else if v != nil {
				fields[k] = false
			}
		default:
			fields[k] = nil
		}
	}
	safe, _ := json.Marshal(fields)
	_ = json.Unmarshal(safe, &a.input)
	return safe
}
func mailLoopback(u *url.URL) bool {
	switch strings.ToLower(u.Hostname()) {
	case "127.0.0.1", "::1", "localhost":
		return true
	}
	return false
}
func (m *Metadata) authorizationCall(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	a, s := m.authorization, m.job.service
	switch method {
	case "settings":
		return m.settingsSnapshot(ctx)
	case "connectConfig":
		var provider struct{ Type, Name string }
		if json.Unmarshal(raw, &provider) != nil || provider.Type != a.input.Type || provider.Name != a.input.Name || a.configured {
			return nil, errMetadataScope
		}
		entry, err := s.provider(ctx, provider.Type, provider.Name)
		if err != nil {
			return false, nil
		}
		if provider.Type != "gmail" && provider.Type != "microsoft" {
			return false, nil
		}
		if _, err := s.transport(entry); err != nil {
			return false, nil
		}
		config := obj{"type": provider.Type, "name": provider.Name, "clientId": entry["clientId"]}
		if text(entry["clientSecret"]) != "" {
			config["clientSecret"] = "[redacted]"
		}
		for _, field := range []string{"tenant", "authorityBaseUrl", "authorizationEndpoint"} {
			if v := text(entry[field]); v != "" {
				config[field] = v
			}
		}
		if entry["scopes"] != nil {
			var scopes []string
			if json.Unmarshal([]byte(encode(entry["scopes"])), &scopes) != nil {
				return nil, errMetadataScope
			}
			config["scopes"] = scopes
		}
		a.configured = true
		return config, nil
	case "prepareAuthorization":
		var in struct{ RedirectURI, BrowserBinding string }
		if !a.configured || a.reference != "" || json.Unmarshal(raw, &in) != nil || in.BrowserBinding == "" {
			return nil, errMetadataScope
		}
		settings, err := s.runtimeSettings(ctx)
		if err != nil {
			return nil, err
		}
		callback := text(settings["oauthCallbackUrl"]["value"])
		expected := s.callbackURL(a.request, callback)
		actual, err := url.Parse(in.RedirectURI)
		if err != nil || !validAppURL(actual) || !actual.IsAbs() {
			return nil, errMetadataScope
		}
		if !strings.Contains(callback, "://") && mailLoopback(expected) && mailLoopback(actual) && strings.EqualFold(actual.Host, a.request.Host) && actual.Port() == expected.Port() {
			expected.Host = actual.Host
		}
		if actual.String() != expected.String() {
			return nil, errMetadataScope
		}
		a.callback = actual
		a.marker = in.BrowserBinding
		a.binding = token(32)
		a.state = token(32)
		a.verifier = token(64)
		a.reference = "mail:" + newID()
		a.expires = string(future(oauthTTL))
		sum := sha256.Sum256([]byte(a.verifier))
		return obj{"state": a.state, "codeChallenge": base64.RawURLEncoding.EncodeToString(sum[:]), "expiresAt": a.expires, "verifierCredentialReference": a.reference}, nil
	case "releaseCredential":
		var in struct{ Handle string }
		if a.saved || a.reference == "" || json.Unmarshal(raw, &in) != nil || in.Handle != a.reference {
			return nil, errMetadataScope
		}
		a.verifier = ""
		a.reference = ""
		return true, nil
	case "query":
		var q metadataQuery
		if !a.configured || a.saved || a.verifier == "" || json.Unmarshal(raw, &q) != nil || q.Table != "mailAuthorizationStates" || q.Operation != "insert" || q.Transaction {
			return nil, errMetadataScope
		}
		d := q.Data
		if d["stateHash"] != hash(a.state) || d["userId"] != m.actor || d["providerType"] != a.input.Type || d["providerName"] != a.input.Name || d["redirectUri"] != a.callback.String() || d["verifierCredentialReference"] != a.reference || d["browserBindingHash"] != hash(a.marker) || d["expiresAt"] != a.expires {
			return nil, errMetadataScope
		}
		var scopes []string
		if json.Unmarshal([]byte(encode(d["scopes"])), &scopes) != nil || !slices.Equal(scopes, a.input.Scopes) {
			return nil, errMetadataScope
		}
		initial, e := time.Parse(time.RFC3339Nano, a.input.InitialSyncReceivedAfter)
		if e != nil || d["initialSyncReceivedAfter"] != initial.UTC().Format(timestampLayout) {
			return nil, errMetadataScope
		}
		var folders any
		if a.input.SyncFolderIDs != nil {
			if len(a.input.SyncFolderIDs) != 0 || encode(d["syncFolderIds"]) != "[]" {
				return nil, errMetadataScope
			}
			folders = "[]"
		} else if d["syncFolderIds"] != nil {
			return nil, errMetadataScope
		}
		err := s.atomic(ctx, func(tx sqlWriter) error {
			if err := s.lockProviderConfig(ctx, tx, a.input.Type, a.input.Name); err != nil {
				return err
			}
			if err := s.insertCredential(ctx, tx, a.reference, "authorization", obj{"codeVerifier": a.verifier}, a.expires); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO mail_authorization_states(state_hash,user_id,provider_type,provider_name,redirect_uri,verifier_credential_reference,scopes,expires_at,initial_sync_received_after,created_at,sync_folder_ids,browser_binding_hash) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, d["stateHash"], m.actor, a.input.Type, a.input.Name, a.callback.String(), a.reference, encode(scopes), a.expires, d["initialSyncReceivedAfter"], d["createdAt"], folders, hash(a.binding))
			return err
		})
		if err != nil {
			return nil, err
		}
		a.verifier = ""
		a.saved = true
		return obj{"insertedCount": 1}, nil
	}
	return nil, errMetadataScope
}
func (m *Metadata) BindAuthorizationCookie(headers map[string][]string) error {
	a := m.authorization
	if a == nil || !a.saved || len(headers["set-cookie"]) != 1 {
		return errMetadataScope
	}
	c, err := http.ParseSetCookie(headers["set-cookie"][0])
	if err != nil || c.Name != bindingCookie(a.state) || c.Value != a.marker || c.Domain != "" || c.Path != a.callback.Path || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.MaxAge != int(oauthTTL.Seconds()) || c.Secure != (a.callback.Scheme == "https") {
		return errMetadataScope
	}
	c.Value = a.binding
	headers["set-cookie"][0] = c.String()
	a.binding = ""
	return nil
}
