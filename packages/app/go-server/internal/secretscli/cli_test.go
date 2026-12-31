package secretscli

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/secrets"
)

type testEnvelope struct {
	SchemaVersion int             `json:"schemaVersion"`
	OK            bool            `json:"ok"`
	Command       string          `json:"command"`
	Status        string          `json:"status"`
	Warnings      []string        `json:"warnings"`
	Result        json.RawMessage `json:"result"`
	Error         struct {
		Code        string          `json:"code"`
		Details     json.RawMessage `json:"details"`
		Suggestions []suggestion    `json:"suggestions"`
	} `json:"error"`
}

func callJSON(t *testing.T, root string, wantExit int, args ...string) testEnvelope {
	t.Helper()
	var stdout, stderr bytes.Buffer
	exit, err := Run(t.Context(), root, append([]string{"secrets"}, args...), &stdout, &stderr)
	if exit != wantExit || err != nil || stderr.Len() != 0 {
		t.Fatalf("unexpected command outcome (exit %d, error %t, stderr %d bytes)", exit, err != nil, stderr.Len())
	}
	var result testEnvelope
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
		t.Fatal("stdout was not one JSON envelope")
	}
	if result.SchemaVersion != 1 || result.Command != "secrets "+args[0] || result.OK != (wantExit == 0) || result.Warnings == nil {
		t.Fatal("unexpected envelope metadata")
	}
	return result
}

func fixtureRoot(t *testing.T, plugins string) string {
	t.Helper()
	root := t.TempDir()
	t.Setenv("APP_CONFIG_FILE", filepath.Join(root, "config.json"))
	if err := os.WriteFile(filepath.Join(root, "config.json"), []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "dist"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "dist", "foundation-plugins.json"), []byte(plugins), 0600); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestUsageAndMissingKeys(t *testing.T) {
	root := fixtureRoot(t, `{"plugins":[]}`)
	t.Setenv("SECRETS_KEYS", "")
	t.Setenv("NOCOBASE_CONTENT_TYPE", "JSON")
	missing := callJSON(t, root, 1, "status")
	if missing.Status != "failure" || missing.Error.Code != "SECRETS_NOT_CONFIGURED" || len(missing.Error.Suggestions) != 1 {
		t.Fatal("missing keys did not report the configured-key requirement")
	}
	invalid := callJSON(t, root, 2, "rotate", "--batch-size=0", "--dry-run")
	if invalid.Error.Code != "INVALID_USAGE" {
		t.Fatal("invalid batch size did not report invalid usage")
	}
	var help bytes.Buffer
	if exit, err := Run(t.Context(), root, []string{"secrets", "rotate", "--help"}, &help, io.Discard); exit != 0 || err != nil || !strings.Contains(help.String(), "--dry-run") || !strings.Contains(help.String(), "--batch-size") {
		t.Fatal("rotate help omitted command flags")
	}
}

func randomKey(t *testing.T, version int) config.SecretKey {
	t.Helper()
	var material [32]byte
	if _, err := rand.Read(material[:]); err != nil {
		t.Fatal("could not generate fixture key")
	}
	return config.SecretKey{Version: version, Key: hex.EncodeToString(material[:])}
}

func useKeys(t *testing.T, keys ...config.SecretKey) {
	t.Helper()
	var values []string
	for _, key := range keys {
		values = append(values, fmt.Sprintf("%d:%s", key.Version, key.Key))
	}
	t.Setenv("SECRETS_KEYS", strings.Join(values, ","))
}

func ring(t *testing.T, key config.SecretKey, purpose string) secrets.Keyring {
	t.Helper()
	box, err := secrets.New([]config.SecretKey{key}, purpose)
	if err != nil {
		t.Fatal("could not create fixture keyring")
	}
	return box
}

func seal(t *testing.T, box secrets.Keyring, value string, aad ...string) string {
	t.Helper()
	sealed, err := box.Seal(value, aad...)
	if err != nil {
		t.Fatal("could not seal fixture value")
	}
	return sealed
}

func privatePostgres(t *testing.T) *sql.DB {
	t.Helper()
	binary := func(name string) string {
		if dir := os.Getenv("NOCOBASE_SECRETS_TEST_PG_BIN"); dir != "" {
			name = filepath.Join(dir, name)
		}
		path, err := exec.LookPath(name)
		if err != nil {
			t.Skip("isolated PostgreSQL fixture requires initdb and pg_ctl")
		}
		return path
	}
	initdb, pgctl := binary("initdb"), binary("pg_ctl")
	// Keep the socket path short enough for Unix-domain sockets on macOS.
	private, err := os.MkdirTemp("/tmp", "nb-secrets-pg-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(private) })
	data := filepath.Join(private, "data")
	run := func(name string, args ...string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := exec.CommandContext(ctx, name, args...).Run(); err != nil {
			t.Fatalf("private PostgreSQL fixture setup failed (%s)", filepath.Base(name))
		}
	}
	run(initdb, "-D", data, "-A", "trust", "-U", "secretsfixture", "--no-locale", "--encoding=UTF8")
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = exec.CommandContext(ctx, pgctl, "-D", data, "-w", "stop", "-m", "immediate").Run()
	})
	run(pgctl, "-D", data, "-l", filepath.Join(private, "postgres.log"), "-o", "-h '' -k "+private, "-w", "start")
	for name, value := range map[string]string{
		"DB_DIALECT": "postgres", "DB_HOST": private, "DB_PORT": "5432", "DB_DATABASE": "postgres",
		"DB_USERNAME": "secretsfixture", "DB_PASSWORD": "", "DB_SSL": "false",
	} {
		t.Setenv(name, value)
	}
	manager, err := database.NewManager(config.Database{Dialect: "postgres", Database: "postgres", Host: private, Username: "secretsfixture"}, private)
	if err != nil {
		t.Fatal("could not configure the private fixture connection")
	}
	t.Cleanup(func() { _ = manager.Close() })
	db, err := manager.Open(t.Context(), "")
	if err != nil {
		t.Fatal("could not connect to the private PostgreSQL fixture")
	}
	return db
}

func executeFixture(t *testing.T, db *sql.DB, query string, params ...any) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), query, params...); err != nil {
		t.Fatal("could not prepare synthetic database rows")
	}
}

func decodeResult[T any](t *testing.T, raw json.RawMessage) T {
	t.Helper()
	var result T
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal("unexpected result data")
	}
	return result
}

func TestPostgresRotation(t *testing.T) {
	root := fixtureRoot(t, `{"plugins":[
		{"packageName":"@nocobase/app-plugin-config","server":true},
		{"packageName":"@nocobase/app-plugin-notification-web-push","server":true},
		{"packageName":"@nocobase/app-plugin-agents","server":true},
		{"packageName":"@nocobase/app-plugin-mail","server":true}
	]}`)
	old, current, missing := randomKey(t, 1), randomKey(t, 2), randomKey(t, 3)
	useKeys(t, current, old)
	db := privatePostgres(t)
	executeFixture(t, db, `
		CREATE TABLE config_entries (path text PRIMARY KEY, sealed_value text);
		CREATE TABLE web_push_subscriptions (id text PRIMARY KEY, user_id text, subscription_sealed text);
		CREATE TABLE ag_secrets (id text PRIMARY KEY, scope text, scope_id text, name text, value_encrypted text);
		CREATE TABLE ag_model_services (name text PRIMARY KEY, api_key_encrypted text);
		CREATE TABLE mail_credentials (reference text PRIMARY KEY, purpose text, value text)`)
	const legacyMail = `{"fixture":"token"}`
	const malformed = "nbs1.1.invalid"
	const fixture = "synthetic-value"
	cfgOld := ring(t, old, config.EntrySealingPurpose)
	cfgCurrent := ring(t, current, config.EntrySealingPurpose)
	source := seal(t, cfgOld, fixture, "a")
	currentSeal := seal(t, cfgCurrent, fixture, "e")
	executeFixture(t, db, `INSERT INTO config_entries VALUES ('a', ?), ('b', NULL), ('c', ''), ('d', ?), ('e', ?)`, source, malformed, currentSeal)
	pushOld := ring(t, old, "web-push/subscription")
	executeFixture(t, db, `INSERT INTO web_push_subscriptions VALUES ('subscription', 'user', ?)`, seal(t, pushOld, fixture, "subscription", "user"))
	varOld := ring(t, old, "@nocobase/app-plugin-agents/variables")
	executeFixture(t, db, `INSERT INTO ag_secrets VALUES ('var', 'team', '', 'TOKEN', ?)`, seal(t, varOld, fixture, "team", "", "TOKEN"))
	modelUnknown := ring(t, missing, "@nocobase/app-plugin-agents/model-service-keys")
	unknown := seal(t, modelUnknown, fixture, "model")
	executeFixture(t, db, `INSERT INTO ag_model_services VALUES ('model', ?)`, unknown)
	executeFixture(t, db, `INSERT INTO mail_credentials VALUES ('mail:a', 'account', ?)`, legacyMail)

	status := callJSON(t, root, 0, "status", "--batch-size=1", "--json")
	inventory := decodeResult[statusResult](t, status.Result)
	if status.Status != "success" || inventory.CurrentVersion != 2 || inventory.NeedsReseal != 5 || len(inventory.Stores) != 5 {
		t.Fatal("incorrect status inventory totals")
	}
	configStore, mailStore := inventory.Stores[0], inventory.Stores[4]
	if configStore.Total != 3 || configStore.ByVersion["1"] != 1 || configStore.ByVersion["2"] != 1 || configStore.ByVersion["malformed"] != 1 || mailStore.Legacy != 1 {
		t.Fatal("status did not distinguish current, legacy, malformed, and empty values")
	}
	preview := callJSON(t, root, 1, "rotate", "--dry-run", "--batch-size", "1", "--json")
	previewDetails := decodeResult[rotationResult](t, preview.Error.Details)
	if preview.Error.Code != "SECRETS_RESEAL_FAILED" || !previewDetails.DryRun || previewDetails.Resealed != 4 || previewDetails.Failed != 1 || previewDetails.Stores[4].NeedsReseal != 1 {
		t.Fatal("dry run did not report openable and unavailable-key values independently")
	}
	verifyUnchanged := func(query, want string) {
		t.Helper()
		var unchanged bool
		if err := db.QueryRowContext(t.Context(), query, want).Scan(&unchanged); err != nil || !unchanged {
			t.Fatal("a value that should be preserved changed")
		}
	}
	verifyUnchanged(`SELECT sealed_value = ? FROM config_entries WHERE path='a'`, source)
	verifyUnchanged(`SELECT value = ? FROM mail_credentials WHERE reference='mail:a'`, legacyMail)

	partial := callJSON(t, root, 1, "rotate", "--batch-size=1", "--json")
	partialDetails := decodeResult[rotationResult](t, partial.Error.Details)
	if partial.Error.Code != "SECRETS_RESEAL_FAILED" || partialDetails.DryRun || partialDetails.Resealed != 4 || partialDetails.Failed != 1 || partialDetails.Stores[3].NeedsReseal != 1 {
		t.Fatal("rotation did not persist the repairable values and report the remaining failure")
	}
	verifyUnchanged(`SELECT api_key_encrypted = ? FROM ag_model_services WHERE name='model'`, unknown)
	verifyUnchanged(`SELECT sealed_value = ? FROM config_entries WHERE path='d'`, malformed)
	verifyUnchanged(`SELECT sealed_value = ? FROM config_entries WHERE path='e'`, currentSeal)
	useKeys(t, current, old, missing)
	repair := callJSON(t, root, 0, "rotate", "--batch-size=1", "--json")
	if repaired := decodeResult[rotationResult](t, repair.Result); repair.Status != "success" || repaired.Resealed != 1 {
		t.Fatal("rotation did not resume with the recovered key")
	}
	for _, item := range []struct {
		query, purpose, openValue string
		aad                       []string
	}{
		{`SELECT sealed_value FROM config_entries WHERE path='a'`, config.EntrySealingPurpose, fixture, []string{"a"}},
		{`SELECT subscription_sealed FROM web_push_subscriptions`, "web-push/subscription", fixture, []string{"subscription", "user"}},
		{`SELECT value_encrypted FROM ag_secrets`, "@nocobase/app-plugin-agents/variables", fixture, []string{"team", "", "TOKEN"}},
		{`SELECT api_key_encrypted FROM ag_model_services`, "@nocobase/app-plugin-agents/model-service-keys", fixture, []string{"model"}},
		{`SELECT value FROM mail_credentials`, "@nocobase/app-plugin-mail/credentials", legacyMail, []string{"mail:a", "account"}},
	} {
		var stored string
		if err := db.QueryRowContext(t.Context(), item.query).Scan(&stored); err != nil {
			t.Fatal("could not read rotated fixture row")
		}
		plain, err := ring(t, current, item.purpose).Open(stored, item.aad...)
		if err != nil || plain != item.openValue {
			t.Fatal("rotated value did not open with the current key and original associated data")
		}
	}
	useKeys(t, current)
	for _, flags := range [][]string{{"--json"}, {"--dry-run", "--json"}} {
		noop := callJSON(t, root, 0, append([]string{"rotate"}, flags...)...)
		if result := decodeResult[rotationResult](t, noop.Result); noop.Status != "success-noop" || result.Resealed != 0 {
			t.Fatal("rotation rewrote rows already sealed with the current key")
		}
	}
}
