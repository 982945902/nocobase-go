package parity

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"nocobase.local/server/internal/configcli"
)

func TestPostgresConfigCheckParity(t *testing.T) {
	referenceDist, goDist := os.Getenv("NB_EXTENSION_PG_REFERENCE_DIST"), os.Getenv("NB_EXTENSION_PG_DIST")
	host, username := os.Getenv("NB_DATABASE_TEST_PG_HOST"), os.Getenv("NB_DATABASE_TEST_PG_USERNAME")
	if referenceDist == "" || goDist == "" || host == "" || username == "" {
		t.Skip("requires both PostgreSQL extension builds and the private test cluster settings")
	}
	referenceDist, err := filepath.Abs(referenceDist)
	if err != nil {
		t.Fatal(err)
	}
	goDist, err = filepath.Abs(goDist)
	if err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	if err := os.Symlink(goDist, filepath.Join(root, "dist")); err != nil {
		t.Fatal(err)
	}
	storagePath := filepath.Join(root, "storage")
	t.Setenv("APP_STORAGE_DIR", storagePath)
	t.Setenv("NOCOBASE_DEV_ISOLATED", "true")

	password, authSecret := rand.Text(), rand.Text()+rand.Text()
	var key [32]byte
	rand.Read(key[:])
	sealingKey := hex.EncodeToString(key[:])
	zuluSecret, alphaSecret, oidcSecret := rand.Text(), rand.Text(), rand.Text()
	privateValues := []string{password, authSecret, sealingKey, zuluSecret, alphaSecret, oidcSecret}

	// Marshal the database separately so the authenticator entries retain the order in the JSON fixture.
	database, err := json.Marshal(record{
		"default": "main",
		"connections": record{"main": record{
			"dialect": "postgres", "database": "postgres", "host": host, "port": 5432,
			"username": username, "password": password, "ssl": false,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	type checkCase struct {
		name, entries string
		invalid       bool
	}
	authenticators := []checkCase{
		{"multiple residual fields", `{"username":{"type":"username","zzz":1,"aaa":2}}`, false},
		{"missing duplicate providers", `{"zulu":{"type":"social"},"alpha":{"type":"social"}}`, true},
		{"surrounding URL whitespace", fmt.Sprintf(`{"team":{"type":"oidc","discoveryUrl":" https://sso.example.invalid/ ","clientSecret":%q,"clientId":"rt"}}`, oidcSecret), false},
		{"social duplicate", fmt.Sprintf(`{
			"zulu":{"type":"social","provider":"github","clientId":"first-app","clientSecret":%q},
			"alpha":{"type":"social","provider":"github","clientId":"second-app","clientSecret":%q}
		}`, zuluSecret, alphaSecret), true},
		{"two-factor duplicate", `{
			"two-factor":{"enabled":false},
			"zulu":{"type":"two-factor","enabled":true},
			"alpha":{"type":"two-factor","enabled":true}
		}`, true},
		{"username duplicate", `{
			"username":{"type":"username","enabled":true},
			"alternate":{"type":"username","enabled":true}
		}`, true},
		{"invalid authenticator fields", fmt.Sprintf(`{
			"zulu":{"type":"oidc","discoveryUrl":"https://sso.example.invalid/.well-known/openid-configuration",
				"tokenUrl":"/oauth/token","scopes":["openid",5],"clientId":"sso-app","clientSecret":%q},
			"alpha":{"type":"social","provider":"github","clientId":"social-app","clientSecret":%q,"signUp":"sometimes"},
			"device":{"type":"device-authorization","clientIds":["nocobase-cli"," "]},
			"two-factor":{"type":"two-factor","enabled":true,"trustDeviceDays":2.5},
			"username":{"type":"username","enabled":"true"}
		}`, oidcSecret, alphaSecret), true},
		{"unexpected deployed field", `{
			"username":{"type":"username","enabled":true,"issuer":"Unused issuer"}
		}`, false},
		{"empty client ID array", fmt.Sprintf(`{
			"zulu":{"type":"social","provider":"github","clientId":[],"clientSecret":%q}
		}`, zuluSecret), true},
		{"absent client secret", `{
			"zulu":{"type":"social","provider":"github","clientId":"social-app"}
		}`, true},
		{"disabled authenticator with invalid field", `{
			"two-factor":{"type":"two-factor","enabled":false,"trustDeviceDays":2.5}
		}`, true},
		{"valid overrides with disabled duplicate", fmt.Sprintf(`{
			"device":{"type":"device-authorization","clientIds":["nocobase-cli","other-cli"]},
			"two-factor":{"type":"two-factor","enabled":true,"trustDeviceDays":7},
			"zulu":{"type":"social","provider":"github","clientId":"social-app","clientSecret":%q,"signUp":"existing"},
			"alpha":{"type":"social","provider":"github","clientId":"backup-app","clientSecret":%q,"enabled":false},
			"team":{"type":"oidc","authorizationUrl":"https://sso.example.invalid/authorize",
				"tokenUrl":"https://sso.example.invalid/token","scopes":["openid","profile"],"clientId":"sso-app","clientSecret":%q}
		}`, zuluSecret, alphaSecret, oidcSecret), false},
	}

	type result struct {
		Findings    []map[string]any
		Connections []json.RawMessage
	}
	type failure struct {
		Code    string
		Message string
		Details *result
	}
	type outcome struct {
		status         string
		exitCode       int
		failureCode    string
		failureMessage string
		findings       []map[string]any
	}
	args := []string{"config", "check", "--no-connect", "--json"}
	check := func(tc checkCase, ext, fixture string) {
		t.Run(tc.name, func(t *testing.T) {
			configPath := filepath.Join(root, "config."+ext)
			t.Setenv("APP_CONFIG_FILE", configPath)
			if err := os.WriteFile(configPath, []byte(fixture), 0600); err != nil {
				t.Fatal(err)
			}

			readOutcome := func(name string, stdout, stderr []byte, exitCode int, runErr error) outcome {
				t.Helper()
				for _, private := range privateValues {
					value := []byte(private)
					if bytes.Contains(stdout, value) || bytes.Contains(stderr, value) ||
						runErr != nil && bytes.Contains([]byte(runErr.Error()), value) {
						t.Fatalf("%s config check disclosed a private fixture value", name)
					}
				}
				if runErr != nil {
					t.Fatalf("%s config check could not run: %v", name, runErr)
				}
				var envelope struct {
					Command string
					OK      *bool
					Status  string
					Result  *result
					Error   *failure
				}
				if err := json.Unmarshal(stdout, &envelope); err != nil {
					t.Fatalf("%s config check (exit %d) did not return a JSON envelope: %v\nstdout: %s\nstderr: %s", name, exitCode, err, stdout, stderr)
				}
				if envelope.Command != "config check" || envelope.OK == nil || *envelope.OK == tc.invalid {
					t.Fatalf("%s config check returned an unexpected outcome (exit %d): %s", name, exitCode, stdout)
				}

				checked := envelope.Result
				out := outcome{status: envelope.Status, exitCode: exitCode}
				if tc.invalid {
					if envelope.Error == nil || envelope.Error.Code == "" || checked != nil || exitCode <= 0 {
						t.Fatalf("%s config check returned an invalid failure envelope (exit %d): %s", name, exitCode, stdout)
					}
					checked = envelope.Error.Details
					out.failureCode = envelope.Error.Code
					out.failureMessage = envelope.Error.Message
				} else if envelope.Error != nil || exitCode != 0 {
					t.Fatalf("%s config check returned an invalid success envelope (exit %d): %s", name, exitCode, stdout)
				}
				if checked == nil || checked.Findings == nil || checked.Connections == nil || len(checked.Connections) != 0 {
					t.Fatalf("%s config check returned invalid findings or connections: %s", name, stdout)
				}
				out.findings = checked.Findings
				return out
			}

			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			var referenceStderr bytes.Buffer
			cmd := exec.CommandContext(ctx, "node", append([]string{filepath.Join(referenceDist, "cli", "index.js")}, args...)...)
			cmd.Dir = root
			cmd.Env = []string{
				"PATH=" + os.Getenv("PATH"),
				"APP_CONFIG_FILE=" + configPath,
				"APP_STORAGE_DIR=" + storagePath,
				"NOCOBASE_DEV_ISOLATED=true",
			}
			cmd.Stderr = &referenceStderr
			referenceStdout, err := cmd.Output()
			referenceExit := 0
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) && exitErr.ExitCode() >= 0 {
				referenceExit, err = exitErr.ExitCode(), nil
			}
			want := readOutcome("original", referenceStdout, referenceStderr.Bytes(), referenceExit, err)

			var goStdout, goStderr bytes.Buffer
			goExit, err := configcli.Run(ctx, root, args, &goStdout, &goStderr)
			got := readOutcome("Go", goStdout.Bytes(), goStderr.Bytes(), goExit, err)

			if got.exitCode != want.exitCode || got.status != want.status ||
				got.failureCode != want.failureCode || got.failureMessage != want.failureMessage {
				t.Errorf("Go config check returned exit %d, status %q and failure %q (%q); original returned exit %d, status %q and failure %q (%q)",
					got.exitCode, got.status, got.failureCode, got.failureMessage, want.exitCode, want.status, want.failureCode, want.failureMessage)
			}
			if !reflect.DeepEqual(got.findings, want.findings) {
				goFindings, _ := json.MarshalIndent(got.findings, "", "  ")
				referenceFindings, _ := json.MarshalIndent(want.findings, "", "  ")
				t.Errorf("ordered findings differ\nGo: %s\noriginal: %s", goFindings, referenceFindings)
			}
		})
	}
	channels := []checkCase{
		{"legacy SMTP and web push", fmt.Sprintf(`{"system":{"provider":"smtp","host":"mail.example.test","port":587,"auth":{"user":"test","pass":%q}},"inbox":{"type":"in-app"},"legacy":{"provider":"web-push"}}`, alphaSecret), false},
		{"channel selectors and residual order", `{"zzz":{"type":"web-push","provider":"email","mailer":"mail"},"aaa":{"provider":"smtp","mailer":"mail"},"dis":{"enabled":false},"no":{},"empty":{"provider":" ","host":"mail.example.test"},"bad":{"type":"smtp","enabled":"x"}}`, true},
		{"mailer reference and disabled channels", `{"alice":{"provider":"email"},"bob":{"type":"email","mailer":"missing"},"charlie":{"provider":"smtp","enabled":false},"delta":{"type":"smtp","enabled":true},"readonly":{"type":"email","enabled":false,"mailer":"mail"}}`, true},
		{"SMS and webhook requirements", `{"invalid":{"provider":"sms"},"campaign":{"type":"feishu-webhook"},"text":{"type":"sms","service":"aliyun","signName":"Test","templates":{"a":{"templateId":"a"}}}}`, true},
		{"private webhook diagnostics", fmt.Sprintf(`{"first":{"type":"feishu-webhook","webhookUrl":"http://open.feishu.cn/%s"},"second":{"provider":"dingtalk-webhook","webhookUrl":"https://oapi.dingtalk.com/%s","secret":5}}`, alphaSecret, zuluSecret), true},
	}
	jsonFixture := func(auth, channels string) string {
		return fmt.Sprintf(`{
			"database":%s,
			"config":{"store":{"type":"none"}},
			"secrets":{"keys":[{"version":1,"key":%q}]},
			"auth":{"secret":%q,"authenticators":%s},
			"notification":{"channels":%s}
		}`, database, sealingKey, authSecret, auth, channels)
	}
	for _, tc := range authenticators {
		check(tc, "json", jsonFixture(tc.entries, "{}"))
	}
	for _, tc := range channels {
		check(tc, "json", jsonFixture("{}", tc.entries))
	}
	check(checkCase{name: "YAML declaration order", invalid: true}, "yml", fmt.Sprintf(`database: %s
config: {store: {type: none}}
secrets: {keys: [{version: 1, key: %q}]}
auth:
  secret: %q
  authenticators:
    two-factor: {trustDeviceDays: 366}
    zulu: {type: username, zz: 1, aa: 2}
    alpha: {type: username}
`, database, sealingKey, authSecret))
	check(checkCase{name: "TOML declaration order", invalid: true}, "toml", fmt.Sprintf(`[database]
default = 'main'
[database.connections.main]
dialect = 'postgres'
database = 'postgres'
host = %q
username = %q
password = %q
port = 5432
ssl = false
[config.store]
type = 'none'
[[secrets.keys]]
version = 1
key = %q
[auth]
secret = %q
[auth.authenticators]
two-factor = {trustDeviceDays = -1}
zulu = {type = 'username', zz = 1, aa = 2}
[auth.authenticators.alpha]
type = 'username'
`, host, username, password, sealingKey, authSecret))
}
