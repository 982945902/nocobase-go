package authsettings

import (
	"context"
	"database/sql"
	"errors"
	"net/mail"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/sijms/go-ora/v2/network"
	"golang.org/x/oauth2"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/secrets"
)

func (s *service) resolveOAuthUser(ctx context.Context, p provider, data oauthState, profile oauthProfile, token *oauth2.Token, binding string) (string, bool, string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", false, "", err
	}
	defer tx.Rollback()
	var id, providerID, subject string
	err = tx.QueryRowContext(ctx, `SELECT "user_id","provider_id","account_id" FROM "account" WHERE "provider_id"=? AND "account_id"=?`, p.id, profile.Subject).Scan(&id, &providerID, &subject)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", false, "", err
	}
	exists := err == nil
	// Stock MySQL collations may match a different provider or subject. Both
	// identifiers must match exactly before an existing account can sign in.
	if exists && (providerID != p.id || subject != profile.Subject || data.LinkUser != "" && data.LinkUser != id) {
		return "", false, "account_already_linked", nil
	}
	now := s.oauthDate(time.Now())
	oracle := database.IsOracle(s.db)
	onConflict := ` ON CONFLICT DO NOTHING`
	if database.IsMySQL(s.db) {
		onConflict = ` ON DUPLICATE KEY UPDATE "id"="id"`
	} else if oracle {
		onConflict = ""
	}
	created := false
	if !exists {
		id = data.LinkUser
		if id != "" {
			var active bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM "user" WHERE "id"=? AND "kind"='person' AND "deleted_at" IS NULL AND "disabled_at" IS NULL)`, id).Scan(&active); err != nil {
				return "", false, "", err
			}
			if !active {
				return "", false, "account_not_linked", nil
			}
			if p.managed == nil && record(record(s.cfg.Auth.Settings["account"])["accountLinking"])["allowDifferentEmails"] != true {
				var current string
				if err := tx.QueryRowContext(ctx, `SELECT "email" FROM "user" WHERE "id"=?`, id).Scan(&current); err != nil {
					return "", false, "", err
				}
				if !profile.Verified || !strings.EqualFold(current, profile.Email) {
					return "", false, "account_not_linked", nil
				}
			}
		} else {
			if p.values["signUp"] == "existing" || p.values["disableSignUp"] == true || (p.values["disableImplicitSignUp"] == true && !data.RequestSignUp) {
				return "", false, "signup_disabled", nil
			}
			email := strings.ToLower(strings.TrimSpace(profile.Email))
			address, err := mail.ParseAddress(email)
			if err != nil || address.Address != email || address.Name != "" || len(email) > 320 {
				return "", false, "email_not_found", nil
			}
			// Even a verified address never authenticates an already-existing account: only this provider's immutable subject does.
			var emailExists bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM "user" WHERE lower("email")=?)`, email).Scan(&emailExists); err != nil {
				return "", false, "", err
			}
			if emailExists {
				return "", false, "account_not_linked", nil
			}
			id = uuid.NewString()
			name := strings.TrimSpace(profile.Name)
			if name == "" {
				name = email
			}
			if utf8.RuneCountInString(name) > 255 {
				name = string([]rune(name)[:255])
			}
			var image any
			if safeProviderURL(profile.Image) {
				image = profile.Image
			}
			verified := any(profile.Verified)
			if oracle {
				verified = 0
				if profile.Verified {
					verified = 1
				}
			}
			result, err := tx.ExecContext(ctx, `INSERT INTO "user" ("id","name","email","email_verified","image","kind","created_at","updated_at") VALUES (?,?,?,?,?,'person',?,?)`+onConflict, id, name, email, verified, image, now, now)
			if oracle && oracleUniqueViolation(err) {
				return "", false, "account_not_linked", nil
			}
			if err != nil {
				return "", false, "", err
			}
			affected, err := result.RowsAffected()
			if err != nil {
				return "", false, "", err
			}
			if affected == 0 {
				return "", false, "account_not_linked", nil
			}
			if err = s.authz.InitializePerson(ctx, tx, id, now); err != nil {
				return "", false, "", err
			}
			created = true
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO "account" ("id","account_id","provider_id","user_id","created_at","updated_at") VALUES (?,?,?,?,?,?)`+onConflict, uuid.NewString(), profile.Subject, p.id, id, now, now)
		if oracle && oracleUniqueViolation(err) {
			return "", false, "account_already_linked", nil
		}
		if err != nil {
			return "", false, "", err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return "", false, "", err
		}
		if affected == 0 {
			return "", false, "account_already_linked", nil
		}
	}
	if err := s.saveProviderTokens(ctx, tx, p.id, profile.Subject, id, now, binding, token, false); err != nil {
		return "", false, "", err
	}
	if err := tx.Commit(); err != nil {
		return "", false, "", err
	}
	return id, created, "", nil
}

func oracleUniqueViolation(err error) bool {
	var duplicate *network.OracleError
	return errors.As(err, &duplicate) && duplicate.ErrCode == 1
}

func (s *service) saveProviderTokens(ctx context.Context, tx *sql.Tx, providerID, subject, userID string, now any, binding string, token *oauth2.Token, refreshing bool) error {
	encrypt := record(s.cfg.Auth.Settings["account"])["encryptOAuthTokens"] != false
	ring, err := secrets.New(s.cfg.SecretKeys, tokenPurpose)
	if err != nil {
		return err
	}
	// Session creation needs only the immutable subject; don't persist bearer credentials without an available keyring.
	if encrypt && !ring.Ready() {
		return nil
	}
	seal := func(value, field string) (any, error) {
		if value == "" {
			return nil, nil
		}
		prefix := tokenBindingPrefix + binding + "."
		if !encrypt {
			return prefix + "plain." + value, nil
		}
		sealed, err := ring.Seal(value, providerID, subject, userID, field, binding)
		return prefix + sealed, err
	}
	access, err := seal(token.AccessToken, "access")
	if err != nil {
		return err
	}
	refresh, err := seal(token.RefreshToken, "refresh")
	if err != nil {
		return err
	}
	idToken, _ := token.Extra("id_token").(string)
	id, err := seal(idToken, "id")
	if err != nil {
		return err
	}
	var expiry, scope any
	if !token.Expiry.IsZero() {
		expiry = s.oauthDate(token.Expiry)
	}
	if value := text(token.Extra("scope")); value != "" && !refreshing {
		scope = strings.Join(strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == ' ' }), ",")
	}
	optionalText := `?`
	if database.IsOracle(s.db) {
		optionalText = `TO_CLOB(?)`
	}
	_, err = tx.ExecContext(ctx, `UPDATE "account" SET "access_token"=?, "refresh_token"=COALESCE(`+optionalText+`,"refresh_token"), "id_token"=COALESCE(`+optionalText+`,"id_token"), "access_token_expires_at"=?, "scope"=COALESCE(`+optionalText+`,"scope"), "updated_at"=? WHERE "provider_id"=? AND "account_id"=? AND "user_id"=?`, access, refresh, id, expiry, scope, now, providerID, subject, userID)
	return err
}
