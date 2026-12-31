package config_test

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/appearance"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/drive"
)

func TestOracleConfigStore(t *testing.T) {
	root := os.Getenv("NOCOBASE_ORACLE_STORE_TEST_ROOT")
	if root == "" {
		t.Skip("set NOCOBASE_ORACLE_STORE_TEST_ROOT to a disposable, initialized Oracle app root")
	}
	cfg, err := config.Load(config.Options{Root: root, BaseEnv: map[string]string{}})
	if err != nil {
		t.Fatalf("load app configuration: %v", err)
	}
	manager, err := database.NewManager(cfg.Database, cfg.Paths.Storage)
	if err != nil {
		t.Fatalf("create database manager: %v", err)
	}
	defer manager.Close()
	ctx := t.Context()
	db, err := manager.Open(ctx, "")
	if err != nil || !database.IsOracle(db) {
		t.Fatal("app root did not open an Oracle database")
	}
	if err := drive.New(cfg, db).Initialize(ctx); err != nil {
		t.Fatalf("initialize Drive: %v", err)
	}
	if _, _, err := appearance.ProjectWithRevision(ctx, db, cfg); err != nil {
		t.Fatalf("project appearance: %v", errors.Unwrap(err))
	}
	if enabled, err := config.APIKeyAuthenticatorEnabled(ctx, db, cfg); err != nil || !enabled {
		t.Fatalf("resolve API key authenticator: enabled=%t, error=%v", enabled, errors.Unwrap(err))
	}

	const titlePath = "client.app.title"
	const apiKeyPath = "auth.authenticators.api-key.enabled"
	const sealedPath = "oracle-store-test.sealed"
	paths := []string{titlePath, apiKeyPath, sealedPath}
	before, err := config.LoadStore(ctx, db, nil)
	if err != nil {
		t.Fatalf("load revision: %v", errors.Unwrap(err))
	}
	if len(before.Entries) != 0 {
		t.Fatal("revision-only lookup returned entries")
	}
	envelope := strings.Repeat("E", 5000)
	changes := func(config.StoreSnapshot) (map[string]config.StoreChange, error) {
		return map[string]config.StoreChange{
			titlePath:  {Value: json.RawMessage(`"Oracle appearance fixture"`)},
			apiKeyPath: {Value: json.RawMessage(`false`)},
			sealedPath: {SealedValue: envelope},
		}, nil
	}
	if _, err := config.UpdateStoreEntries(ctx, db, paths, before.Revision, "", changes); err != nil {
		t.Fatalf("write configuration entries: %v", errors.Unwrap(err))
	}
	loaded, err := config.LoadStore(ctx, db, paths)
	if err != nil {
		t.Fatalf("read configuration entries: %v", errors.Unwrap(err))
	}
	if loaded.Revision == before.Revision || string(loaded.Entries[titlePath].Value) != `"Oracle appearance fixture"` || !loaded.Entries[sealedPath].Sealed || loaded.Entries[sealedPath].Value != nil {
		t.Fatal("configuration snapshot did not preserve the committed revision and entry visibility")
	}
	runtime, appearanceRevision, err := appearance.ProjectWithRevision(ctx, db, cfg)
	if err != nil {
		t.Fatalf("project stored appearance: %v", errors.Unwrap(err))
	}
	app, _ := runtime.Config["app"].(map[string]any)
	if app["title"] != "Oracle appearance fixture" || appearanceRevision != loaded.Revision {
		t.Error("appearance did not project the title at the committed revision")
	}
	if enabled, err := config.APIKeyAuthenticatorEnabled(ctx, db, cfg); err != nil || enabled {
		t.Errorf("resolve disabled API key authenticator: enabled=%t, error=%v", enabled, errors.Unwrap(err))
	}
	var storedEnvelope sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT "sealed_value" FROM "config_entries" WHERE "path" = ?`, sealedPath).Scan(&storedEnvelope); err != nil {
		t.Fatalf("read stored envelope: %v", err)
	}
	if !storedEnvelope.Valid || storedEnvelope.String != envelope {
		t.Fatal("stored CLOB differs from the submitted envelope")
	}

	// Simultaneous writers with the same revision can commit only once.
	start := make(chan struct{})
	results := make(chan error, 2)
	for range 2 {
		go func() {
			<-start
			_, err := config.UpdateStoreEntries(ctx, db, paths, loaded.Revision, "fixture", changes)
			results <- err
		}()
	}
	close(start)
	var committed, conflicts int
	for range 2 {
		err := <-results
		var apiErr *apierror.Error
		switch {
		case err == nil:
			committed++
		case errors.As(err, &apiErr) && apiErr.HTTPStatus() == http.StatusConflict:
			conflicts++
		default:
			t.Errorf("concurrent update: %v", err)
		}
	}
	if committed != 1 || conflicts != 1 {
		t.Errorf("concurrent updates committed=%d, conflicted=%d", committed, conflicts)
	}
	latest, err := config.LoadStore(ctx, db, paths)
	if err != nil {
		t.Fatalf("load current revision: %v", errors.Unwrap(err))
	}
	removed, err := config.UpdateStoreEntries(ctx, db, paths, latest.Revision, "fixture", func(config.StoreSnapshot) (map[string]config.StoreChange, error) {
		return map[string]config.StoreChange{titlePath: {}, apiKeyPath: {}, sealedPath: {}}, nil
	})
	if err != nil {
		t.Fatalf("remove configuration entries: %v", errors.Unwrap(err))
	}
	if removed.Revision == latest.Revision || len(removed.Entries) != 0 {
		t.Fatal("removal did not advance the revision and clear the snapshot")
	}
}
