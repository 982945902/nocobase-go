package authsettings

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"golang.org/x/oauth2"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/database"
)

const oauthIdentifier = "authsettings.oauth."
const oauthStateTTL = 5 * time.Minute

func oauthStateKey(provider, state, browser string) string {
	digest := sha256.Sum256([]byte(provider + "\x00" + state + "\x00" + browser))
	return oauthIdentifier + hex.EncodeToString(digest[:])
}

var statePattern = regexp.MustCompile(`^[a-f0-9]{64}$`)
var providerPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)

type oauthState struct {
	Provider, Fingerprint, Browser, Verifier, Nonce string
	Endpoints                                       [5]string
	Callback, Failure, NewUser, LinkUser            string
	LinkSession, Redirect                           string
	RequestSignUp                                   bool
}

func (s *service) registerOAuth(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/auth/sign-in/social", s.beginOAuth(false))
	mux.HandleFunc("POST /api/auth/sign-in/oauth2", s.beginOAuth(false))
	mux.HandleFunc("POST /api/auth/link-social", s.beginOAuth(true))
	mux.HandleFunc("POST /api/auth/oauth2/link", s.beginOAuth(true))
	mux.HandleFunc("GET /api/auth/callback/{provider}", s.finishOAuth)
	mux.HandleFunc("POST /api/auth/callback/{provider}", s.finishOAuth)
	mux.HandleFunc("GET /api/auth/oauth2/callback/{provider}", s.finishOAuth)
}

func (s *service) findProvider(ctx context.Context, id string) (provider, error) {
	if !providerPattern.MatchString(id) || id == "credential" {
		return provider{}, nil
	}
	state, err := s.load(ctx)
	if err != nil {
		return provider{}, err
	}
	for _, p := range providers(s.cfg, s.compile(state)) {
		if p.id == id && s.providerAvailable(p) && providerSupported(p) {
			return p, nil
		}
	}
	return provider{}, nil
}

func randomState() string {
	var random [32]byte
	_, _ = rand.Read(random[:])
	return hex.EncodeToString(random[:])
}

func providerFingerprint(p provider) string {
	data, _ := json.Marshal(p.values)
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

func (s *service) oauthCookie(state, browser string, maxAge int) *http.Cookie {
	origin := s.appOrigin()
	secure := strings.HasPrefix(origin, "https://")
	site := http.SameSiteLaxMode
	if secure {
		site = http.SameSiteNoneMode
	}
	return &http.Cookie{Name: "nb_oauth_" + state[:16], Value: browser, Path: s.authPath(), MaxAge: maxAge, HttpOnly: true, Secure: secure, SameSite: site}
}

func (s *service) beginOAuth(link bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if err := s.startOAuth(w, r, link); err != nil {
			writeOAuthError(w, r, err)
		}
	}
}

func (s *service) startOAuth(w http.ResponseWriter, r *http.Request, link bool) error {
	if s.hooks.ExternalAuth == nil {
		return oauthFault("PROVIDER_NOT_FOUND", "The sign-in provider is unavailable.")
	}
	if !s.hooks.ExternalAuth.PrepareExternalSignIn(w, r) {
		return nil
	}
	var linkUser, linkSession string
	if link {
		actor, err := s.hooks.ExternalAuth.BrowserOnly(r)
		if err != nil {
			return err
		}
		linkUser, linkSession = actor.UserID, actor.SessionID
	}
	input, err := decode(w, r)
	if err != nil {
		return err
	}
	id := text(input["provider"])
	if id == "" {
		id = text(input["providerId"])
	}
	p, err := s.findProvider(r.Context(), id)
	if err != nil {
		return err
	}
	if p.id == "" {
		return oauthFault("PROVIDER_NOT_FOUND", "The sign-in provider is unavailable.")
	}
	if input["idToken"] != nil {
		return oauthFault("ID_TOKEN_NOT_SUPPORTED", "Use the provider authorization redirect.")
	}
	if s.appOrigin() == "" {
		return oauthFault("PUBLIC_ORIGIN_REQUIRED", "Configure the application public origin before using this provider.")
	}
	callback, err := s.safeRedirect(text(input["callbackURL"]))
	if err != nil {
		return err
	}
	var failure, newUser string
	if value := text(input["errorCallbackURL"]); value != "" {
		failure, err = s.safeRedirect(value)
		if err != nil {
			return err
		}
	}
	if value := text(input["newUserCallbackURL"]); value != "" {
		newUser, err = s.safeRedirect(value)
		if err != nil {
			return err
		}
	}
	redirect := s.callback(p.id)
	if strings.HasSuffix(r.URL.Path, "/oauth2/link") || strings.HasSuffix(r.URL.Path, "/sign-in/oauth2") {
		redirect = s.appOrigin() + s.authPath() + "/oauth2/callback/" + p.id
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	remote, err := remoteProvider(ctx, p, redirect)
	if err != nil {
		return oauthFault("PROVIDER_UNAVAILABLE", "Could not load the sign-in provider.")
	}
	key := randomState()
	data := oauthState{
		Provider: p.id, Fingerprint: providerFingerprint(p), Browser: randomState(),
		Endpoints: remote.endpoints(), Callback: callback, Failure: failure, NewUser: newUser,
		LinkUser: linkUser, LinkSession: linkSession, Redirect: redirect, RequestSignUp: input["requestSignUp"] == true,
	}
	options := []oauth2.AuthCodeOption{}
	if p.values["pkce"] != false && !isWeChat(p) {
		data.Verifier = oauth2.GenerateVerifier()
		options = append(options, oauth2.S256ChallengeOption(data.Verifier))
	}
	if remote.issuer != "" {
		data.Nonce = randomState()
		options = append(options, oauth2.SetAuthURLParam("nonce", data.Nonce))
	}
	if p.id == "apple" && p.kind == "social" {
		options = append(options, oauth2.SetAuthURLParam("response_mode", "form_post"))
	}
	encoded, err := json.Marshal(data)
	if err != nil {
		return err
	}
	if err := s.storeOAuthState(r.Context(), key, data, encoded); err != nil {
		return err
	}
	http.SetCookie(w, s.oauthCookie(key, data.Browser, int(oauthStateTTL/time.Second)))
	authURL := remote.config.AuthCodeURL(key, options...)
	if isWeChat(p) {
		authURL, err = wechatAuthorize(remote.config, key, p.values)
		if err != nil {
			return err
		}
	}
	if input["disableRedirect"] != true {
		w.Header().Set("Location", authURL)
	}
	return jsonResponse(w, 200, map[string]any{"url": authURL, "redirect": input["disableRedirect"] != true})
}

func (s *service) oauthDate(t time.Time) any {
	if database.IsPostgres(s.db) || database.IsOracle(s.db) {
		return t.UTC().Truncate(time.Millisecond)
	}
	return database.UTCDateTime(t.UTC().Format("2006-01-02T15:04:05.000Z"))
}

func (s *service) storeOAuthState(ctx context.Context, key string, data oauthState, encoded []byte) error {
	if storage := s.hooks.ExternalAuth.SecondaryStorage(); storage != nil {
		return storage.Set(ctx, oauthStateKey(data.Provider, key, data.Browser), encoded, oauthStateTTL)
	}
	now := time.Now().UTC()
	if _, err := s.db.ExecContext(ctx, `DELETE FROM "verification" WHERE "identifier" LIKE 'authsettings.oauth.%' AND "expires_at" <= ?`, s.oauthDate(now)); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO "verification"("id", "identifier", "value", "expires_at", "created_at", "updated_at") VALUES (?, ?, ?, ?, ?, ?)`, key, oauthIdentifier+data.Provider, string(encoded), s.oauthDate(now.Add(oauthStateTTL)), s.oauthDate(now), s.oauthDate(now))
	return err
}

func readOAuthState(raw []byte, id, browser string) (oauthState, error) {
	var data oauthState
	if json.Unmarshal(raw, &data) != nil || data.Provider != id || subtle.ConstantTimeCompare([]byte(browser), []byte(data.Browser)) != 1 {
		return oauthState{}, oauthFault("INVALID_STATE", "The authorization state is invalid.")
	}
	return data, nil
}

func (s *service) takeOAuthState(ctx context.Context, id, key, browser string) (oauthState, error) {
	if storage := s.hooks.ExternalAuth.SecondaryStorage(); storage != nil {
		raw, err := storage.Take(ctx, oauthStateKey(id, key, browser))
		if err != nil {
			return oauthState{}, err
		}
		if raw != nil {
			return readOAuthState(raw, id, browser)
		}
		// An authorization redirect issued before Redis was enabled may still be in flight.
	}
	var raw []byte
	err := s.db.QueryRowContext(ctx, `SELECT "value" FROM "verification" WHERE "id"=? AND "identifier"=? AND "expires_at" > ?`, key, oauthIdentifier+id, s.oauthDate(time.Now())).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return oauthState{}, oauthFault("INVALID_STATE", "The authorization state is invalid.")
	}
	if err != nil {
		return oauthState{}, err
	}
	data, err := readOAuthState(raw, id, browser)
	if err != nil {
		return oauthState{}, err
	}
	result, err := s.db.ExecContext(ctx, `DELETE FROM "verification" WHERE "id"=? AND "identifier"=? AND "expires_at" > ?`, key, oauthIdentifier+id, s.oauthDate(time.Now()))
	if err != nil {
		return oauthState{}, err
	}
	consumed, err := result.RowsAffected()
	if err != nil {
		return oauthState{}, err
	}
	if consumed != 1 {
		return oauthState{}, oauthFault("INVALID_STATE", "The authorization state is invalid.")
	}
	return data, nil
}

func (s *service) safeRedirect(target string) (string, error) {
	base, err := url.Parse(s.appOrigin())
	if err != nil || base.Host == "" {
		return "", oauthFault("PUBLIC_ORIGIN_REQUIRED", "Configure the application public origin before using this provider.")
	}
	if target == "" {
		return s.appOrigin() + strings.TrimRight(s.cfg.App.PublicBasePath, "/") + "/", nil
	}
	parsed, err := url.Parse(target)
	if err != nil || parsed.User != nil || strings.ContainsAny(target, "\\\r\n") || strings.HasPrefix(target, "//") {
		return "", oauthFault("INVALID_CALLBACK_URL", "The callback URL is invalid.")
	}
	if prefix := strings.TrimRight(s.cfg.App.PublicBasePath, "/"); prefix != "" && strings.HasPrefix(target, "/") {
		path := parsed.EscapedPath()
		if path != prefix && !strings.HasPrefix(path, prefix+"/") {
			if path != "/" {
				path = strings.TrimRight(path, "/")
			}
			parsed.RawPath = prefix + path
			parsed.Path, err = url.PathUnescape(parsed.RawPath)
			if err != nil {
				return "", oauthFault("INVALID_CALLBACK_URL", "The callback URL is invalid.")
			}
		}
	}
	result := base.ResolveReference(parsed)
	if !strings.EqualFold(result.Host, base.Host) || result.Scheme != base.Scheme {
		return "", oauthFault("INVALID_CALLBACK_URL", "The callback URL must use the application origin.")
	}
	return result.String(), nil
}

func oauthFault(code, message string) error {
	if code == "PROVIDER_NOT_FOUND" {
		return fault(apierror.NotFoundStatus, code, message, nil)
	}
	return fault(apierror.InvalidArgument, code, message, nil)
}

func writeOAuthError(w http.ResponseWriter, r *http.Request, err error) {
	var failure *apierror.Error
	if errors.As(err, &failure) {
		payload := failure.Payload("")
		_ = jsonResponse(w, failure.HTTPStatus(), map[string]string{"code": payload.Reason, "message": payload.Message})
		return
	}
	apierror.Write(w, r, err)
}

func (s *service) finishOAuth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if err := s.completeOAuth(w, r); err != nil {
		writeOAuthError(w, r, err)
	}
}

func (s *service) completeOAuth(w http.ResponseWriter, r *http.Request) error {
	if s.hooks.ExternalAuth == nil {
		return oauthFault("PROVIDER_NOT_FOUND", "The sign-in provider is unavailable.")
	}
	if r.Method == http.MethodPost {
		r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
		if err := r.ParseForm(); err != nil {
			return oauthFault("INVALID_STATE", "The authorization state is invalid.")
		}
	}
	id, key := r.PathValue("provider"), r.FormValue("state")
	if !providerPattern.MatchString(id) || !statePattern.MatchString(key) {
		return oauthFault("INVALID_STATE", "The authorization state is invalid.")
	}
	cookie, err := r.Cookie(s.oauthCookie(key, "", 0).Name)
	if err != nil || !statePattern.MatchString(cookie.Value) {
		return oauthFault("INVALID_STATE", "The authorization state is invalid.")
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	data, err := s.takeOAuthState(ctx, id, key, cookie.Value)
	if err != nil {
		return err
	}
	http.SetCookie(w, s.oauthCookie(key, "", -1))
	fail := func(code string) error {
		if data.Failure == "" {
			return oauthFault(strings.ToUpper(code), "The provider could not complete authorization.")
		}
		target, err := url.Parse(data.Failure)
		if err != nil {
			return err
		}
		query := target.Query()
		query.Set("error", code)
		target.RawQuery = query.Encode()
		http.Redirect(w, r, target.String(), http.StatusFound)
		return nil
	}
	if r.FormValue("error") != "" || r.FormValue("code") == "" {
		return fail("oauth_authorization_failed")
	}
	if data.LinkUser != "" {
		// A cross-site form callback may omit the ordinary SameSite=Lax session cookie.
		// The OAuth cookie proves browser ownership, and the initiating session must still be active.
		active, err := s.hooks.ExternalAuth.HasActiveSession(ctx, data.LinkUser, data.LinkSession)
		if err != nil {
			return err
		}
		if !active {
			return fail("account_not_linked")
		}
	}
	p, err := s.findProvider(ctx, id)
	if err != nil {
		return err
	}
	if p.id == "" || data.Fingerprint != providerFingerprint(p) {
		return fail("provider_not_found")
	}
	remote, err := remoteProvider(ctx, p, data.Redirect)
	if err != nil || remote.endpoints() != data.Endpoints {
		return fail("oauth_provider_unavailable")
	}
	options := []oauth2.AuthCodeOption{}
	if data.Verifier != "" {
		options = append(options, oauth2.VerifierOption(data.Verifier))
	}
	token, err := remote.exchange(ctx, p, r.FormValue("code"), options)
	if err != nil {
		return fail("oauth_code_exchange_failed")
	}
	profile, err := remote.profile(ctx, p, token, data.Nonce)
	if err != nil {
		return fail("unable_to_get_user_info")
	}
	userID, created, refusal, err := s.resolveOAuthUser(ctx, p, data, profile, token, remote.binding(p))
	if err != nil {
		return err
	}
	if refusal != "" {
		return fail(refusal)
	}
	if data.LinkUser == "" {
		user, err := s.hooks.ExternalAuth.FinishExternalSignIn(w, r, userID, true)
		if err != nil {
			return err
		}
		if user == nil {
			return nil
		}
	}
	target := data.Callback
	if created && data.NewUser != "" {
		target = data.NewUser
	}
	http.Redirect(w, r, target, http.StatusFound)
	return nil
}

func invalidRemote() error { return fmt.Errorf("provider metadata is invalid") }
