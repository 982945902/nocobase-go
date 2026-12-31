package authsettings

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/oauth2"
	"nocobase.local/server/internal/authentication"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
)

func TestNativeOracleOAuthPersistence(t *testing.T) {
	root := os.Getenv("NOCOBASE_ORACLE_AUTH_ROOT")
	if root == "" {
		t.Skip("set NOCOBASE_ORACLE_AUTH_ROOT for a dedicated seeded Oracle schema")
	}
	ctx := t.Context()
	cfg, err := config.Load(config.Options{Root: root, BaseEnv: map[string]string{}})
	if err != nil {
		t.Fatal("load private Oracle configuration")
	}
	manager, err := database.NewManager(cfg.Database, cfg.Paths.Storage)
	if err != nil {
		t.Fatal("configure private Oracle database")
	}
	defer manager.Close()
	db, err := manager.Open(ctx, "")
	if err != nil || !database.IsOracle(db) {
		t.Fatal("open private Oracle database")
	}
	var owner string
	if err := db.QueryRowContext(ctx, `SELECT "id" FROM "user" WHERE "username" = 'parityroot'`).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	auth, err := authentication.New(db, authentication.Options{Secret: "oracle-oauth-persistence-fixture-signing-secret"})
	if err != nil {
		t.Fatal(err)
	}
	cfg.Auth.Settings = map[string]any{"account": map[string]any{"encryptOAuthTokens": false, "accountLinking": map[string]any{"allowDifferentEmails": true}}}
	s := newService(db, cfg, []Hooks{{ExternalAuth: auth}})
	stateID, providerID := uuid.NewString(), uuid.NewString()
	state := oauthState{Provider: providerID, LinkUser: owner, Browser: uuid.NewString()}
	encoded, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Exec(`DELETE FROM "verification" WHERE "id" = ?`, stateID)
	if err := s.storeOAuthState(ctx, stateID, state, encoded); err != nil {
		t.Fatal("store OAuth state:", err)
	}
	if found, err := s.takeOAuthState(ctx, providerID, stateID, state.Browser); err != nil || found.LinkUser != owner {
		t.Fatalf("consume OAuth state: %v", err)
	}
	if _, err := s.takeOAuthState(ctx, providerID, stateID, state.Browser); err == nil {
		t.Fatal("OAuth state was reusable")
	}

	defer db.Exec(`DELETE FROM "account" WHERE "provider_id" = ?`, providerID)
	p := provider{id: providerID}
	profile := oauthProfile{Subject: "local-subject"}
	expires := time.Now().UTC().Truncate(time.Millisecond).Add(time.Hour)
	token := &oauth2.Token{AccessToken: "local-access", RefreshToken: "local-refresh", Expiry: expires}
	if id, created, fault, err := s.resolveOAuthUser(ctx, p, state, profile, token, "fixture"); err != nil || id != owner || created || fault != "" {
		t.Fatalf("link OAuth account: created=%v fault=%v err=%v", created, fault, err)
	}
	var accountID string
	if err := db.QueryRowContext(ctx, `SELECT "id" FROM "account" WHERE "provider_id" = ?`, providerID).Scan(&accountID); err != nil {
		t.Fatal(err)
	}
	var saved storedTokens
	if err := readAccountTokens(ctx, db, providerID, accountID, owner, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.refresh != "nb-oauth1.fixture.plain.local-refresh" || !saved.accessExpiry.Equal(expires) {
		t.Fatal("stored OAuth token or expiration did not round trip")
	}

	leaseID := sha256.Sum256([]byte("authsettings.refresh." + accountID))
	defer db.Exec(`DELETE FROM "verification" WHERE "id" = ?`, hex.EncodeToString(leaseID[:]))
	release, err := s.leaseRefresh(ctx, accountID)
	if err != nil {
		t.Fatal("acquire refresh lease:", err)
	}
	if _, err := s.leaseRefresh(ctx, accountID); err == nil {
		t.Fatal("active refresh lease could be acquired again")
	}
	release()
	release, err = s.leaseRefresh(ctx, accountID)
	if err != nil {
		t.Fatal("reacquire released refresh lease:", err)
	}
	release()
}
