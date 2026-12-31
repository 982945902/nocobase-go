package mail

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/mailtransport"
)

type CallbackHandler func(context.Context, *Metadata, map[string]any) (json.RawMessage, error)
type browserAuthorization struct {
	state, binding, code, marker, session, handle string
	denied, consumed, exchanging, complete        bool
	record                                        obj
	sealed                                        string
}

func (b *Binding) handleCallback(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	q := r.URL.Query()
	state := q.Get("state")
	if state == "" {
		return refusal(apierror.InvalidArgument, "MAIL_AUTHORIZATION_STATE_REQUIRED", "Mail authorization state is required.")
	}
	s := b.service
	settings, err := s.runtimeSettings(r.Context())
	if err != nil {
		return err
	}
	callback := text(settings["oauthCallbackUrl"]["value"])
	ret := text(settings["oauthReturnUrl"]["value"])
	target := s.callbackURL(r, callback)
	name := bindingCookie(state)
	a := &browserAuthorization{state: state, code: q.Get("code"), denied: q.Get("error") != "", marker: token(32), handle: newID()}
	if cookie, e := r.Cookie(name); e == nil {
		a.binding = cookie.Value
	}

	if s.Principal != nil && a.binding != "" {
		principal, e := s.Principal(r)
		if e == nil {
			a.session = principal.ID
		} else {
			var public *apierror.Error
			if !errors.As(e, &public) || public.HTTPStatus() != 401 {
				a.binding = ""
			}
		}
	}
	m := &Metadata{db: s.DB, job: jobMutation{service: s}, scope: metadataScope{job: startSync, transaction: true}, callback: a}
	defer m.Close()
	query := url.Values{"state": {a.marker}}
	if a.denied {
		query.Set("error", "access_denied")
	}
	if a.code != "" {
		query.Set("code", a.handle)
	}
	cookie := ""
	if a.binding != "" {
		cookie = bindingCookie(a.marker) + "=" + a.marker
	}
	origin := "http://" + r.Host
	if r.TLS != nil {
		origin = "https://" + r.Host
	}
	input := obj{"url": origin + r.URL.EscapedPath() + "?" + query.Encode(), "cookie": cookie, "base": s.Config.App.PublicBasePath, "app": obj{"publicOrigin": s.Config.App.PublicOrigin}, "mail": obj{"oauthCallbackUrl": callback, "oauthReturnUrl": ret}}

	b.mu.Lock()
	invoke := b.callback
	b.mu.Unlock()
	if invoke == nil {
		return errMetadataScope
	}
	raw, err := invoke(r.Context(), m, input)
	if err != nil {
		return err
	}
	var response struct {
		Status           int
		Location, Cookie string
	}
	if json.Unmarshal(raw, &response) != nil || response.Status != 302 {
		return errMetadataScope
	}
	clear, err := http.ParseSetCookie(response.Cookie)
	if err != nil || clear.Name != bindingCookie(a.marker) || clear.Path != target.Path || clear.Domain != "" || !clear.HttpOnly || clear.SameSite != http.SameSiteLaxMode || clear.MaxAge >= 0 {
		return errMetadataScope
	}
	clear.Name = name
	clear.Value = ""
	http.SetCookie(w, clear)
	dest, err := url.Parse(response.Location)
	if err != nil || !validAppURL(dest) {
		return errMetadataScope
	}
	expected, err := url.Parse(s.appURL(ret))
	if err != nil || !validAppURL(expected) || dest.Host != expected.Host || dest.Scheme != expected.Scheme || dest.Path != expected.Path {
		return errMetadataScope
	}
	values := expected.Query()
	values.Set("mailAuthorization", "failure")
	if dest.Query().Get("mailAuthorization") == "success" {
		if m.connection == nil || !m.connection.committed || m.accountID == "" {
			return errMetadataScope
		}
		values.Set("mailAuthorization", "success")
		values.Set("mailAccountId", m.accountID)
	}
	if dest.Query().Encode() != values.Encode() {
		return errMetadataScope
	}
	http.Redirect(w, r, dest.String(), response.Status)
	return nil
}

func (m *Metadata) callbackCall(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	a := m.callback
	if method == "browserActor" {
		return a.session, nil
	}
	if method == "releaseCredential" {
		var in struct{ Handle string }
		if json.Unmarshal(raw, &in) != nil {
			return nil, errMetadataScope
		}
		if a.consumed && in.Handle == a.handle {
			a.sealed = ""
			a.code = ""
			a.complete = true
			return true, nil
		}
	}
	if a.complete {
		return nil, errMetadataScope
	}
	if a.consumed {
		if method == "verifier" {
			var in struct{ Handle string }
			if json.Unmarshal(raw, &in) != nil || in.Handle != a.handle || a.sealed == "" {
				return nil, errMetadataScope
			}
			return obj{"codeVerifier": a.handle}, nil
		}
		if method == "provider" {
			var in struct{ Code, CodeVerifier, State, RedirectURI string }
			if a.denied || a.code == "" || a.exchanging || a.sealed == "" || json.Unmarshal(raw, &in) != nil || in.Code != a.handle || in.CodeVerifier != a.handle || in.State != a.marker || in.RedirectURI != a.record["redirect_uri"] {
				return nil, errMetadataScope
			}
			a.exchanging = true
			return nil, nil
		}
		return m.connectCall(ctx, method, raw)
	}

	switch method {
	case "begin", "rollback":
		return m.transaction(ctx, method)
	case "commit":
		result, err := m.transaction(ctx, method)
		if err == nil && a.record != nil && a.record["consumed_at"] != nil {
			a.consumed = true
			m.actor = text(a.record["user_id"])
			m.connection = &connectionAttempt{input: accountInput{Type: text(a.record["provider_type"]), Name: text(a.record["provider_name"])}}
		}
		return result, err
	case "query":
		var q metadataQuery
		if m.tx == nil {
			return nil, errMetadataScope
		}
		if json.Unmarshal(raw, &q) != nil || !q.Transaction || q.Table != "mailAuthorizationStates" || len(q.Conditions) < 2 || q.Conditions[0] != (metadataCondition{"stateHash", "=", hash(a.marker)}) || q.Conditions[1] != (metadataCondition{"consumedAt", "is", nil}) {
			return nil, errMetadataScope
		}

		if q.Operation == "select" {
			row, err := readOne(ctx, m.tx, "SELECT * FROM mail_authorization_states WHERE state_hash=? AND consumed_at IS NULL AND expires_at>?", hash(a.state), now())
			if err != nil {
				return nil, err
			}
			if row == nil || a.binding == "" || !secretMatches(hash(a.binding), text(row["browser_binding_hash"])) || a.session != "" && row["user_id"] != a.session {
				return obj{"rows": []obj{}}, nil
			}
			a.record = row
			item := fields(row, "user_id", "provider_type", "provider_name", "redirect_uri", "scopes", "sync_folder_ids", "initial_sync_received_after", "expires_at")
			item["stateHash"] = hash(a.marker)
			item["browserBindingHash"] = hash(a.marker)
			item["verifierCredentialReference"] = a.handle
			return obj{"rows": []obj{item}}, nil
		}

		if q.Operation != "update" || a.record == nil {
			return nil, errMetadataScope
		}
		stamp := now()
		res, err := m.tx.ExecContext(ctx, "UPDATE mail_authorization_states SET consumed_at=? WHERE state_hash=? AND consumed_at IS NULL AND expires_at>? AND browser_binding_hash=? AND user_id=?", stamp, hash(a.state), stamp, hash(a.binding), a.record["user_id"])
		if err != nil {
			return nil, err
		}
		n, err := res.RowsAffected()
		if err != nil || n == 0 {
			return obj{"updatedCount": n}, err
		}
		a.record["consumed_at"] = stamp
		vault, err := readOne(ctx, m.tx, "DELETE FROM mail_credentials WHERE reference=? AND purpose='authorization' RETURNING value,expires_at", a.record["verifier_credential_reference"])
		if err != nil {
			return nil, err
		}
		if text(vault["expires_at"]) > string(stamp) {
			a.sealed = text(vault["value"])
		}
		return obj{"updatedCount": 1}, nil
	}
	return nil, errMetadataScope
}

func (m *Metadata) exchangeCode(ctx context.Context) (any, error) {
	a, s, c := m.callback, m.job.service, m.connection
	if !a.exchanging || !a.consumed || a.sealed == "" || c == nil {
		return nil, errMetadataScope
	}
	reject := obj{"ok": false, "error": publicFailure(mailtransport.ErrCredentials)}
	var v struct{ CodeVerifier string }
	err := s.decodeCredential(a.sealed, text(a.record["verifier_credential_reference"]), "authorization", &v)
	a.sealed = ""
	if err != nil {
		return reject, nil
	}
	config, err := s.provider(ctx, c.input.Type, c.input.Name)
	if err != nil {
		return reject, nil
	}
	client, err := s.transport(config)
	if err != nil {
		return reject, nil
	}
	scopes, err := storedStrings(a.record["scopes"])
	if err != nil {
		return reject, nil
	}
	auth, err := client.ExchangeAuthorization(ctx, mailtransport.OAuthRequest{Code: a.code, Verifier: v.CodeVerifier, State: a.state, RedirectURI: text(a.record["redirect_uri"]), Scopes: scopes})
	a.code = ""

	if err != nil || strings.TrimSpace(auth.Address) == "" {
		return reject, nil
	}
	out := mailtransport.ConnectedAccount{Address: auth.Address, DisplayName: auth.DisplayName, AuthorizationSubject: auth.Subject, Credential: auth.Credential}
	for _, i := range auth.Identities {
		out.Identities = append(out.Identities, mailtransport.ConnectedIdentity{Address: i.Address, DisplayName: i.DisplayName, Primary: i.IsPrimary, CanSend: i.CanSend, SignatureHTML: i.SignatureHTML})
	}
	return c.projectAuthorized(out)
}
