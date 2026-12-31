package authsettings

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/oauth2"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/secrets"
)

const tokenPurpose = "@nocobase/app-plugin-authentication/oauth-account"
const tokenBindingPrefix = "nb-oauth1."

type storedTokens struct {
	subject, access, refresh, id, scope string
	accessExpiry, refreshExpiry         time.Time
}

// ProviderAccountOperation resolves or refreshes tokens for the linked account owned by the authenticated session.
func ProviderAccountOperation(r *http.Request, db *sql.DB, cfg config.Config, operation, providerID, accountID, userID string, hooks Hooks) (any, bool, error) {
	if operation != "get-access-token" && operation != "refresh-token" {
		return nil, false, nil
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	s := newService(db, cfg, []Hooks{hooks})
	state, err := s.load(ctx)
	if err != nil {
		return nil, true, err
	}
	var p provider
	for _, option := range providers(cfg, s.compile(state)) {
		if option.id == providerID && providerSupported(option) {
			p = option
			break
		}
	}
	if p.id == "" {
		return nil, false, nil
	}
	var t storedTokens
	err = readAccountTokens(ctx, db, providerID, accountID, userID, &t)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, true, oauthFault("ACCOUNT_NOT_FOUND", "Account not found")
	}
	if err != nil {
		return nil, true, err
	}
	accessed := operation == "get-access-token"
	due := func(t storedTokens) bool {
		return !t.accessExpiry.IsZero() && time.Until(t.accessExpiry) < 5*time.Second
	}
	needRefresh := !accessed || t.refresh != "" && due(t)
	fail := func() (any, bool, error) {
		if accessed {
			return nil, true, oauthFault("FAILED_TO_GET_ACCESS_TOKEN", "Failed to get a valid access token")
		}
		return nil, true, oauthFault("FAILED_TO_REFRESH_ACCESS_TOKEN", "Failed to refresh access token")
	}
	if !accessed && t.refresh == "" {
		return nil, true, oauthFault("REFRESH_TOKEN_NOT_FOUND", "Refresh token not found")
	}
	if !needRefresh {
		access, _, err := s.openProviderToken(t.access, p.id, t.subject, userID, "access")
		if err != nil {
			return fail()
		}
		id, _, err := s.openProviderToken(t.id, p.id, t.subject, userID, "id")
		if err != nil {
			return fail()
		}
		return tokenResponse(access, id, t), true, nil
	}
	release, err := s.leaseRefresh(ctx, accountID)
	if err != nil {
		return fail()
	}
	defer release()
	if err := readAccountTokens(ctx, db, providerID, accountID, userID, &t); err != nil {
		return fail()
	}
	if accessed && !due(t) {
		access, _, err := s.openProviderToken(t.access, p.id, t.subject, userID, "access")
		if err != nil {
			return fail()
		}
		id, _, err := s.openProviderToken(t.id, p.id, t.subject, userID, "id")
		if err != nil {
			return fail()
		}
		return tokenResponse(access, id, t), true, nil
	}
	remote, err := remoteProvider(ctx, p, s.callback(p.id))
	if err != nil {
		return fail()
	}
	refresh, binding, err := s.openProviderToken(t.refresh, p.id, t.subject, userID, "refresh")
	if err != nil || refresh == "" || binding != remote.binding(p) {
		return fail()
	}
	if !t.refreshExpiry.IsZero() && time.Now().After(t.refreshExpiry) {
		return fail()
	}
	result, err := remote.refresh(ctx, p, refresh)
	if err != nil || result.AccessToken == "" {
		return fail()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, true, err
	}
	defer tx.Rollback()
	var current storedTokens
	if err := readAccountTokens(ctx, tx, providerID, accountID, userID, &current); err != nil {
		return fail()
	}
	if current.access != t.access || current.refresh != t.refresh {
		return fail()
	}
	if err := s.saveProviderTokens(ctx, tx, p.id, t.subject, userID, s.oauthDate(time.Now()), binding, result, true); err != nil {
		return fail()
	}
	if err := tx.Commit(); err != nil {
		return nil, true, err
	}
	id, _ := result.Extra("id_token").(string)
	if id == "" {
		id, _, err = s.openProviderToken(t.id, p.id, t.subject, userID, "id")
		if err != nil {
			return fail()
		}
	}
	t.accessExpiry = result.Expiry
	if accessed {
		return tokenResponse(result.AccessToken, id, t), true, nil
	}
	if result.RefreshToken != "" {
		refresh = result.RefreshToken
	}
	reply := map[string]any{"accessToken": result.AccessToken, "refreshToken": refresh, "providerId": p.id, "accountId": accountID, "scope": t.scope}
	attachTokenDates(reply, id, t)
	if !t.refreshExpiry.IsZero() {
		reply["refreshTokenExpiresAt"] = t.refreshExpiry
	}
	return reply, true, nil
}

type tokenReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func readAccountTokens(ctx context.Context, db tokenReader, provider, id, user string, t *storedTokens) error {
	var access, refresh, idToken, scope, accessExpiry, refreshExpiry sql.NullString
	var providerID string
	err := db.QueryRowContext(ctx, `SELECT "provider_id","account_id","access_token","refresh_token","id_token","scope","access_token_expires_at","refresh_token_expires_at" FROM "account" WHERE "id"=? AND "provider_id"=? AND "user_id"=?`, id, provider, user).Scan(&providerID, &t.subject, &access, &refresh, &idToken, &scope, &accessExpiry, &refreshExpiry)
	if err != nil {
		return err
	}
	if providerID != provider {
		return sql.ErrNoRows
	}
	t.access, t.refresh, t.id, t.scope = access.String, refresh.String, idToken.String, scope.String
	t.accessExpiry, t.refreshExpiry = parseOAuthTime(accessExpiry.String), parseOAuthTime(refreshExpiry.String)
	return nil
}

func parseOAuthTime(value string) time.Time {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999", "2006-01-02 15:04:05.999999999Z07:00", "2006-01-02 15:04:05.999999999Z07", "2006-01-02 15:04:05.999999999"} {
		if t, err := time.Parse(layout, value); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func attachTokenDates(result map[string]any, id string, t storedTokens) {
	if id != "" {
		result["idToken"] = id
	}
	if !t.accessExpiry.IsZero() {
		result["accessTokenExpiresAt"] = t.accessExpiry
	}
}

func tokenResponse(access, id string, t storedTokens) map[string]any {
	scopes := strings.FieldsFunc(t.scope, func(r rune) bool { return r == ',' || r == ' ' })
	if scopes == nil {
		scopes = []string{}
	}
	result := map[string]any{"accessToken": access, "scopes": scopes}
	attachTokenDates(result, id, t)
	return result
}

func (r remote) binding(p provider) string {
	// Rotated secrets do not change the identity of a linked account, but tokens never follow a replacement endpoint or client.
	identity := strings.Join([]string{p.id, p.kind, r.config.ClientID, r.config.Endpoint.TokenURL, r.issuer}, "\x00")
	digest := sha256.Sum256([]byte(identity))
	return hex.EncodeToString(digest[:])
}

func (r remote) refresh(ctx context.Context, p provider, refresh string) (*oauth2.Token, error) {
	if isWeChat(p) {
		return wechatExchange(ctx, wechatRefresh, url.Values{"appid": {r.config.ClientID}, "grant_type": {"refresh_token"}, "refresh_token": {refresh}})
	}
	return r.config.TokenSource(context.WithValue(ctx, oauth2.HTTPClient, probeClient), &oauth2.Token{RefreshToken: refresh}).Token()
}

func (s *service) openProviderToken(raw, provider, subject, user, field string) (plaintext, binding string, err error) {
	if raw == "" {
		return "", "", nil
	}
	if !strings.HasPrefix(raw, tokenBindingPrefix) {
		if record(s.cfg.Auth.Settings["account"])["encryptOAuthTokens"] == false && field != "refresh" {
			return raw, "", nil
		}
		return "", "", errors.New("unrecognized provider token envelope")
	}
	binding, encoded, ok := strings.Cut(strings.TrimPrefix(raw, tokenBindingPrefix), ".")
	if !ok || !statePattern.MatchString(binding) {
		return "", "", errors.New("provider token binding is invalid")
	}
	if strings.HasPrefix(encoded, "plain.") {
		if record(s.cfg.Auth.Settings["account"])["encryptOAuthTokens"] != false {
			return "", "", errors.New("provider token encryption is required")
		}
		return strings.TrimPrefix(encoded, "plain."), binding, nil
	}
	ring, err := secrets.New(s.cfg.SecretKeys, tokenPurpose)
	if err != nil {
		return "", "", err
	}
	plaintext, err = ring.Open(encoded, provider, subject, user, field, binding)
	return plaintext, binding, err
}

func (s *service) leaseRefresh(ctx context.Context, accountID string) (func(), error) {
	id := sha256.Sum256([]byte("authsettings.refresh." + accountID))
	key := hex.EncodeToString(id[:])
	owner := randomState()
	now := time.Now()
	mysql := database.IsMySQL(s.db)
	query := `INSERT INTO "verification" ("id","identifier","value","expires_at","created_at","updated_at") VALUES (?,'authsettings.refresh',?,?,?,?)`
	oracle := database.IsOracle(s.db)
	if oracle {
		query = `MERGE INTO "verification" v
			USING (SELECT ? AS lease_id, ? AS owner_id, ? AS expiry, ? AS created, ? AS updated FROM dual) incoming
			ON (v."id"=incoming.lease_id)
			WHEN MATCHED THEN UPDATE SET v."value"=incoming.owner_id, v."expires_at"=incoming.expiry, v."updated_at"=incoming.updated
				WHERE v."identifier"='authsettings.refresh' AND v."expires_at"<=incoming.updated
			WHEN NOT MATCHED THEN INSERT ("id","identifier","value","expires_at","created_at","updated_at")
				VALUES (incoming.lease_id,'authsettings.refresh',incoming.owner_id,incoming.expiry,incoming.created,incoming.updated)`
	} else if mysql {
		query += ` ON DUPLICATE KEY UPDATE
			"value"=IF("identifier"='authsettings.refresh' AND "expires_at"<=VALUES("updated_at"),VALUES("value"),"value"),
			"updated_at"=IF("identifier"='authsettings.refresh' AND "expires_at"<=VALUES("updated_at"),VALUES("updated_at"),"updated_at"),
			"expires_at"=IF("identifier"='authsettings.refresh' AND "expires_at"<=VALUES("updated_at"),VALUES("expires_at"),"expires_at")`
	} else {
		query += ` ON CONFLICT("id") DO UPDATE SET "value"=excluded."value","expires_at"=excluded."expires_at","updated_at"=excluded."updated_at" WHERE "verification"."identifier"=excluded."identifier" AND "verification"."expires_at"<=excluded."updated_at"`
	}
	result, err := s.db.ExecContext(ctx, query, key, owner, s.oauthDate(now.Add(30*time.Second)), s.oauthDate(now), s.oauthDate(now))
	if oracle && oracleUniqueViolation(err) {
		return nil, errors.New("provider token refresh already in progress")
	}
	if err != nil {
		return nil, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return nil, err
	}
	if affected != 1 && !(mysql && affected == 2) {
		return nil, errors.New("provider token refresh already in progress")
	}
	return func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		owned := `"value"=?`
		if oracle {
			owned = `DBMS_LOB.COMPARE("value", TO_CLOB(?))=0`
		}
		_, _ = s.db.ExecContext(cleanup, `DELETE FROM "verification" WHERE "id"=? AND "identifier"='authsettings.refresh' AND `+owned, key, owner)
	}, nil
}
