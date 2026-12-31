package mail

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/mailtransport"
)

const oauthTTL = 10 * time.Minute

var googlePushKeys = oidc.NewRemoteKeySet(context.Background(), "https://www.googleapis.com/oauth2/v3/certs")

func hash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}
func secretMatches(left, right string) bool {
	return subtle.ConstantTimeCompare([]byte(hash(left)), []byte(hash(right))) == 1
}
func token(size int) string {
	value := make([]byte, size)
	_, _ = rand.Read(value)
	return base64.RawURLEncoding.EncodeToString(value)
}
func bindingCookie(state string) string { return "nb_mail_oauth_" + hash(state)[:16] }
func validAppURL(u *url.URL) bool {
	return u != nil && u.Opaque == "" && u.User == nil && u.Fragment == "" && ((u.IsAbs() && u.Host != "" && (u.Scheme == "https" || u.Scheme == "http")) || (!u.IsAbs() && u.Host == "" && strings.HasPrefix(u.Path, "/") && !strings.HasPrefix(u.Path, "//") && !strings.Contains(u.Path, "\\")))
}
func (s *service) appURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || !validAppURL(u) {
		return raw
	}
	if u.IsAbs() {
		return u.String()
	}
	base := strings.TrimRight(s.Config.App.PublicBasePath, "/")
	u.Path = base + "/" + strings.TrimLeft(u.Path, "/")
	u.RawPath = ""
	return u.String()
}
func (s *service) callbackURL(r *http.Request, value string) *url.URL {
	raw := firstNonblank(value, "/mail/oauth/callback")
	u, err := url.Parse(s.appURL(raw))
	if err != nil || !validAppURL(u) {
		u = &url.URL{Path: "/mail/oauth/callback"}
	}
	if u.IsAbs() {
		return u
	}
	if base, err := url.Parse(s.Config.App.PublicOrigin); err == nil && base.Scheme != "" && base.Host != "" {
		u.Scheme, u.Host = base.Scheme, base.Host
		return u
	}
	u.Scheme = "http"
	if r.TLS != nil {
		u.Scheme = "https"
	}
	u.Host = r.Host
	return u
}

// CallbackPath is the application-local route for the configured OAuth callback.
func CallbackPath(cfg config.Config) string {
	raw := firstNonblank(text(cfg.Setting("mail.oauthCallbackUrl").Value), "/mail/oauth/callback")
	u, err := url.Parse(raw)
	path := "/mail/oauth/callback"
	if err == nil && validAppURL(u) && u.Path != "" {
		path = u.Path
	}
	base := strings.TrimRight(cfg.App.PublicBasePath, "/")
	if base != "" && strings.HasPrefix(path, base+"/") {
		path = strings.TrimPrefix(path, base)
	}
	return path
}

func (s *service) registerCallbacks(mux *http.ServeMux, callback, push func(http.ResponseWriter, *http.Request) error) {
	mux.HandleFunc("GET "+CallbackPath(s.Config), apierror.HandlerFunc(callback))
	for _, path := range []string{"/mail/webhooks/{providerType}/{providerName}", "/mail/webhooks/{providerType}/{providerName}/{secret}"} {
		mux.HandleFunc("POST "+path, apierror.HandlerFunc(push))
	}
}
func (s *service) startAuthorization(r request) error {
	var in struct {
		Type    string          `json:"type"`
		Name    string          `json:"name"`
		Scopes  []string        `json:"scopes"`
		Initial string          `json:"initialSyncReceivedAfter"`
		Folders json.RawMessage `json:"syncFolderIds"`
	}
	if err := r.body(&in); err != nil {
		return err
	}
	initial, err := parseInitial(in.Initial)
	if err != nil {
		return err
	}
	selection, err := parseFolders(in.Folders, true)
	if err != nil {
		return err
	}
	config, err := s.provider(r.Context(), in.Type, in.Name)
	if err != nil {
		return err
	}
	if _, registered := s.registeredProvider(in.Type); in.Type == "imap-smtp" || registered {
		return invalid("type", "This provider connects with mailbox credentials.")
	}
	client, err := s.transport(config)
	if err != nil {
		return err
	}
	settings, err := s.runtimeSettings(r.Context())
	if err != nil {
		return err
	}
	callback := s.callbackURL(r.Request, text(settings["oauthCallbackUrl"]["value"]))
	state, verifier, binding := token(32), token(64), token(32)
	expires, reference := future(oauthTTL), "mail:"+newID()
	target, err := client.AuthorizationURL(mailtransport.OAuthRequest{RedirectURI: callback.String(), State: state, Verifier: verifier, Scopes: in.Scopes})
	if err != nil {
		return refusal(apierror.InvalidArgument, "MAIL_PROVIDER_REQUEST_FAILED", "The mail provider rejected the requested authorization.")
	}
	var folders any
	if selection != nil {
		folders = encode(selection)
	}
	if in.Scopes == nil {
		in.Scopes = []string{}
	}
	err = s.atomic(r.Context(), func(tx sqlWriter) error {
		if err := s.insertCredential(r.Context(), tx, reference, "authorization", obj{"codeVerifier": verifier}, expires); err != nil {
			return err
		}
		_, err := tx.ExecContext(r.Context(), `INSERT INTO mail_authorization_states (state_hash,user_id,provider_type,provider_name,redirect_uri,verifier_credential_reference,scopes,expires_at,initial_sync_received_after,created_at,sync_folder_ids,browser_binding_hash) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`, hash(state), r.actor, in.Type, in.Name, callback.String(), reference, encode(in.Scopes), expires, optionalTime(initial), now(), folders, hash(binding))
		return err
	})
	if err != nil {
		return err
	}
	http.SetCookie(r.w, &http.Cookie{Name: bindingCookie(state), Value: binding, Path: callback.Path, MaxAge: int(oauthTTL.Seconds()), HttpOnly: true, Secure: callback.Scheme == "https", SameSite: http.SameSiteLaxMode})
	return r.data(201, obj{"authorizationUrl": target, "state": state, "expiresAt": expires})
}
func (s *service) oauthCallback(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	state := r.URL.Query().Get("state")
	if state == "" {
		return refusal(apierror.InvalidArgument, "MAIL_AUTHORIZATION_STATE_REQUIRED", "Mail authorization state is required.")
	}
	settings, err := s.runtimeSettings(r.Context())
	if err != nil {
		return err
	}
	callback := s.callbackURL(r, text(settings["oauthCallbackUrl"]["value"]))
	cookieName := bindingCookie(state)
	http.SetCookie(w, &http.Cookie{Name: cookieName, Path: callback.Path, MaxAge: -1, HttpOnly: true, Secure: callback.Scheme == "https", SameSite: http.SameSiteLaxMode})
	saved, err := s.finishAuthorization(r, state, cookieName)
	target, parseErr := url.Parse(s.appURL(text(settings["oauthReturnUrl"]["value"])))
	if parseErr != nil || !validAppURL(target) {
		target, _ = url.Parse(s.appURL("/mailboxes/accounts"))
	}
	query := target.Query()
	query.Set("mailAuthorization", "failure")
	if err == nil {
		query.Set("mailAuthorization", "success")
		query.Set("mailAccountId", saved)
	}
	target.RawQuery = query.Encode()
	http.Redirect(w, r, target.String(), http.StatusFound)
	return nil
}
func (s *service) finishAuthorization(r *http.Request, state, cookieName string) (string, error) {
	ctx := r.Context()
	binding, err := r.Cookie(cookieName)
	if err != nil || binding.Value == "" {
		return "", errors.New("mail browser binding is missing")
	}
	var actor string
	if s.Principal != nil {
		principal, err := s.Principal(r)
		if err == nil {
			actor = principal.ID
		} else {
			var public *apierror.Error
			if !errors.As(err, &public) || public.HTTPStatus() != http.StatusUnauthorized {
				return "", err
			}
		}
	}
	row, err := readOne(ctx, s.sql, `SELECT * FROM mail_authorization_states WHERE state_hash=? AND consumed_at IS NULL AND expires_at>?`, hash(state), now())
	if err != nil {
		return "", err
	}
	if row == nil || actor != "" && actor != row["user_id"] || row["browser_binding_hash"] == nil || !secretMatches(hash(binding.Value), text(row["browser_binding_hash"])) {
		return "", errors.New("mail authorization state is invalid")
	}
	result, err := s.sql.ExecContext(ctx, `UPDATE mail_authorization_states SET consumed_at=? WHERE state_hash=? AND consumed_at IS NULL AND expires_at>? AND browser_binding_hash=?`, now(), hash(state), now(), row["browser_binding_hash"])
	if err != nil {
		return "", err
	}
	n, err := result.RowsAffected()
	if err != nil || n == 0 {
		return "", errors.New("mail authorization state was consumed")
	}
	reference := text(row["verifier_credential_reference"])
	defer func() {
		_, _ = s.sql.ExecContext(context.WithoutCancel(ctx), `DELETE FROM mail_credentials WHERE reference=? AND purpose='authorization'`, reference)
	}()
	code := r.URL.Query().Get("code")
	if code == "" || r.URL.Query().Get("error") != "" {
		return "", errors.New("mail authorization was denied")
	}
	secret, err := readOne(ctx, s.sql, `SELECT value FROM mail_credentials WHERE reference=? AND purpose='authorization' AND expires_at>?`, reference, now())
	if err != nil {
		return "", err
	}
	if secret == nil {
		return "", errors.New("mail authorization verifier expired")
	}
	var verifier struct {
		CodeVerifier string `json:"codeVerifier"`
	}
	if err := s.decodeCredential(text(secret["value"]), reference, "authorization", &verifier); err != nil {
		return "", err
	}
	typ, name := text(row["provider_type"]), text(row["provider_name"])
	provider, err := s.provider(ctx, typ, name)
	if err != nil {
		return "", err
	}
	client, err := s.transport(provider)
	if err != nil {
		return "", err
	}
	scopes, err := storedStrings(row["scopes"])
	if err != nil {
		return "", err
	}
	auth, err := client.ExchangeAuthorization(ctx, mailtransport.OAuthRequest{RedirectURI: text(row["redirect_uri"]), State: state, Verifier: verifier.CodeVerifier, Code: code, Scopes: scopes})
	if err != nil {
		return "", err
	}
	selection, err := storedStrings(row["sync_folder_ids"])
	if err != nil {
		return "", err
	}
	identity := strings.ToLower(strings.TrimSpace(auth.Address))
	if identity == "" {
		return "", errors.New("mail account has no address")
	}
	actor = text(row["user_id"])
	existing, err := readOne(ctx, s.sql, `SELECT * FROM mail_accounts WHERE provider_type=? AND provider_name=? AND (LOWER(address)=? OR authorization_subject=?)`, typ, name, identity, nullable(auth.Subject))
	if err != nil {
		return "", err
	}
	if existing == nil {
		created, err := s.createAccount(ctx, actor, typ, name, identity, auth.DisplayName, auth.Subject, auth.Credential, firstNonblank(text(row["initial_sync_received_after"]), time.Now().AddDate(0, -1, 0).UTC().Format(timestampLayout)), selection)
		if err != nil {
			return "", err
		}
		existing = created
	} else {
		if existing["user_id"] != actor || existing["status"] == "removing" {
			return "", errors.New("mail account already connected")
		}
		err = s.atomic(ctx, func(tx sqlWriter) error {
			next := "mail:" + newID()
			if err := s.insertCredential(ctx, tx, next, "account", auth.Credential, nil); err != nil {
				return err
			}
			result, err := tx.ExecContext(ctx, `UPDATE mail_accounts SET credential_reference=?,address=?,display_name=?,authorization_subject=?,scopes=?,status='active',updated_at=? WHERE id=? AND user_id=? AND credential_reference=? AND status<>'removing'`, next, identity, nullable(auth.DisplayName), nullable(auth.Subject), encode(nonNil(auth.Credential.Scopes)), now(), existing["id"], actor, existing["credential_reference"])
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if n != 1 {
				return errors.New("mail account changed during authorization")
			}
			_, err = tx.ExecContext(ctx, `DELETE FROM mail_credentials WHERE reference=? AND purpose='account'`, existing["credential_reference"])
			return err
		})
		if err != nil {
			return "", err
		}
	}
	id := text(existing["id"])
	if len(auth.Identities) > 0 {
		err := s.atomic(ctx, func(tx sqlWriter) error {
			if _, err := tx.ExecContext(ctx, `UPDATE mail_identities SET primary_for_account_id=NULL WHERE account_id=?`, id); err != nil {
				return err
			}
			for _, alias := range auth.Identities {
				var primary any
				if alias.IsPrimary {
					primary = id
				}
				address := strings.ToLower(alias.Address)
				existing, err := readOne(ctx, tx, `SELECT id FROM mail_identities WHERE account_id=? AND address=?`, id, address)
				if err != nil {
					return err
				}
				if existing == nil {
					_, err = tx.ExecContext(ctx, `INSERT INTO mail_identities (id,account_id,address,display_name,primary_for_account_id,can_send) VALUES (?,?,?,?,?,?)`, newID(), id, address, nullable(alias.DisplayName), primary, alias.CanSend)
				} else {
					_, err = tx.ExecContext(ctx, `UPDATE mail_identities SET display_name=?,primary_for_account_id=?,can_send=? WHERE id=?`, nullable(alias.DisplayName), primary, alias.CanSend, existing["id"])
				}
				if err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return "", err
		}
	}
	return id, nil
}
func storedStrings(v any) ([]string, error) {
	if v == nil {
		return nil, nil
	}
	var values []string
	err := json.Unmarshal([]byte(text(v)), &values)
	return values, err
}
func nonNil[T any](values []T) []T {
	if values == nil {
		return []T{}
	}
	return values
}

func (s *service) pushWebhook(w http.ResponseWriter, r *http.Request) error {
	reject := func(code int) error { return respond(w, code, obj{"accepted": false}) }
	settings, err := s.runtimeSettings(r.Context())
	if err != nil {
		return err
	}
	secret := text(settings["pushWebhookSecret"]["value"])
	typ, name := r.PathValue("providerType"), r.PathValue("providerName")
	if settings["pushEnabled"]["value"] == false || secret == "" || text(settings["pushWebhookUrl"]["value"]) == "" {
		return reject(401)
	}
	audience := text(s.Config.Setting("mail.gmailPushAudience").Value)
	signer := text(settings["gmailPushServiceAccount"]["value"])
	proof := typ == "gmail" && audience != "" && signer != ""
	supplied := r.PathValue("secret")
	if supplied == "" && !proof || supplied != "" && !secretMatches(supplied, secret) {
		return reject(401)
	}
	if proof && !verifyGooglePush(r.Context(), r.Header.Get("Authorization"), audience, signer) {
		return reject(401)
	}
	if _, err := s.provider(r.Context(), typ, name); err != nil {
		return reject(404)
	}
	if typ != "gmail" && typ != "microsoft" {
		return reject(404)
	}
	const limit = 1 << 20
	data, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		return reject(400)
	}
	if len(data) > limit {
		return reject(413)
	}
	if typ == "microsoft" && r.URL.Query().Has("validationToken") {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(200)
		_, err := io.WriteString(w, r.URL.Query().Get("validationToken"))
		return err
	}
	var input obj
	if json.Unmarshal(data, &input) != nil {
		return reject(400)
	}
	ids := []string{}
	if typ == "gmail" {
		payload := text(object(input["message"])["data"])
		raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(payload, "="))
		if err != nil {
			raw, err = base64.StdEncoding.DecodeString(payload)
		}
		var notification obj
		if err != nil || json.Unmarshal(raw, &notification) != nil || text(notification["emailAddress"]) == "" {
			return reject(400)
		}
		rows, err := readRows(r.Context(), s.sql, `SELECT id FROM mail_accounts WHERE provider_type=? AND provider_name=? AND status='active' AND LOWER(address)=?`, typ, name, strings.ToLower(text(notification["emailAddress"])))
		if err != nil {
			return err
		}
		for _, row := range rows {
			ids = append(ids, text(row["id"]))
		}
	} else {
		list, ok := input["value"].([]any)
		if !ok {
			return reject(400)
		}
		if len(list) > 100 {
			return reject(413)
		}
		for _, entry := range list {
			data := object(entry)
			id, ok := data["subscriptionId"].(string)
			if !ok || id == "" {
				return reject(400)
			}
			clientState, ok := data["clientState"].(string)
			if !ok {
				return reject(400)
			}
			if !secretMatches(clientState, secret) {
				return reject(401)
			}
			row, err := readOne(r.Context(), s.sql, `SELECT a.id FROM mail_accounts a JOIN mail_push_subscriptions p ON p.account_id=a.id WHERE a.provider_type=? AND a.provider_name=? AND a.status='active' AND p.provider_subscription_id=?`, typ, name, id)
			if err != nil {
				return err
			}
			if row != nil {
				ids = append(ids, text(row["id"]))
			}
		}
	}
	for _, id := range ids {
		if err := s.requestPushSync(r.Context(), id); err != nil {
			return err
		}
	}
	return respond(w, 202, obj{"accepted": true})
}
func verifyGooglePush(ctx context.Context, authorizationHeader, audience, signer string) bool {
	scheme, token, ok := strings.Cut(authorizationHeader, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || len(token) > 16384 {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	verifier := oidc.NewVerifier("https://accounts.google.com", googlePushKeys, &oidc.Config{ClientID: audience})
	parsed, err := verifier.Verify(ctx, token)
	if err != nil {
		return false
	}
	var claims struct {
		Email    string `json:"email"`
		Verified bool   `json:"email_verified"`
	}
	return parsed.Claims(&claims) == nil && claims.Verified && strings.EqualFold(claims.Email, signer)
}
