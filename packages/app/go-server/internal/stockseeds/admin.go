package stockseeds

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf16"

	"github.com/google/uuid"

	auth "nocobase.local/server/internal/authentication"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/migration"
)

var (
	adminUsername = regexp.MustCompile(`^[a-zA-Z0-9_.]{3,30}$`)
	adminEmail    = regexp.MustCompile(`^[^\s@]+@[^\s@]+\.[^\s@]+$`)
)

type adminSeed struct {
	credentials          config.InitialAdmin
	minLength, maxLength int
	production           bool
}

func (s adminSeed) username() string {
	if s.credentials.Username == "" {
		return "nocobase"
	}
	return s.credentials.Username
}

func (s adminSeed) run(ctx context.Context, conn migration.Conn) error {
	user := identifier(conn, "user")
	exists := `SELECT EXISTS (SELECT 1 FROM ` + user + `)`
	switch {
	case isOracle(conn):
		exists = `SELECT CASE WHEN EXISTS (SELECT 1 FROM "user") THEN 1 ELSE 0 END FROM dual`
	case isMSSQL(conn):
		exists = `SELECT CASE WHEN EXISTS (SELECT 1 FROM [user]) THEN 1 ELSE 0 END`
	}
	var hasUser bool
	if err := conn.QueryRowContext(ctx, exists).Scan(&hasUser); err != nil {
		return err
	}
	if hasUser {
		return nil
	}

	username := s.username()
	if !adminUsername.MatchString(username) {
		return errors.New("users.initialAdmin.username must contain 3–30 letters, digits, underscores or dots")
	}
	email := s.credentials.Email
	if email == "" {
		email = "admin@nocobase.com"
	}
	if !adminEmail.MatchString(email) || strings.ContainsFunc(email, unicode.IsSpace) {
		return errors.New("users.initialAdmin.email must be a valid email address")
	}
	password := s.credentials.Password
	switch strings.TrimSpace(password) {
	case "":
		return errors.New("users.initialAdmin.password is required before the first start; set it in config.yml or via INITIAL_ADMIN_PASSWORD")
	case "admin123", "replace-with-a-unique-secret":
		if s.production {
			return errors.New("users.initialAdmin.password must be replaced with a unique password before the first start in production")
		}
	}
	minLength, maxLength := s.minLength, s.maxLength
	if minLength <= 0 {
		minLength = 8
	}
	if maxLength <= 0 {
		maxLength = 128
	}
	var length int
	for _, r := range password {
		length += utf16.RuneLen(r)
	}
	if length < minLength || length > maxLength {
		return fmt.Errorf("users.initialAdmin.password must be %d to %d characters long, as auth.emailAndPassword requires", minLength, maxLength)
	}
	hash, err := auth.HashPassword(password)
	if err != nil {
		return err
	}
	now, userID := now(conn), uuid.NewString()
	insertUser := `INSERT INTO ` + user + ` (id, name, username, email, email_verified, created_at, updated_at)
		VALUES (?, 'Super Admin', ?, ?, true, ?, ?)`
	insertAccount := `INSERT INTO account (id, account_id, provider_id, user_id, password, created_at, updated_at)
		VALUES (?, ?, 'credential', ?, ?, ?, ?)`
	switch {
	case isOracle(conn):
		insertUser = `INSERT INTO "user" ("id", "name", "username", "email", "email_verified", "created_at", "updated_at")
			VALUES (?, 'Super Admin', ?, ?, 1, ` + oracleTimestamp + `, ` + oracleTimestamp + `)`
		insertAccount = `INSERT INTO "account" ("id", "account_id", "provider_id", "user_id", "password", "created_at", "updated_at")
			VALUES (?, ?, 'credential', ?, ?, ` + oracleTimestamp + `, ` + oracleTimestamp + `)`
	case isMSSQL(conn):
		insertUser = `INSERT INTO [user] ([id], [name], [username], [email], [email_verified], [created_at], [updated_at])
			VALUES (?, N'Super Admin', ?, ?, 1, ` + mssqlTimestamp + `, ` + mssqlTimestamp + `)`
		insertAccount = `INSERT INTO [account] ([id], [account_id], [provider_id], [user_id], [password], [created_at], [updated_at])
			VALUES (?, ?, N'credential', ?, ?, ` + mssqlTimestamp + `, ` + mssqlTimestamp + `)`
	}
	_, err = conn.ExecContext(ctx, insertUser, userID, strings.ToLower(username), strings.ToLower(email), now, now)
	if err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, insertAccount, uuid.NewString(), userID, userID, hash, now, now)
	return err
}
