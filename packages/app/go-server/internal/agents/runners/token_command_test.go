package runners

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/authorization"
)

func TestRunTokenCommandArguments(t *testing.T) {
	t.Setenv("NOCOBASE_CONTENT_TYPE", "")
	for _, tc := range []struct {
		name    string
		args    []string
		code    string
		message string
	}{
		{"owner required", nil, "COMMAND_FAILED", "An ownerOnly runner needs --owner <user id>."},
		{"invalid trust", []string{"--trust", "invalid"}, "INVALID_USAGE", "Invalid value for --trust; expected one of: team, ownerOnly."},
		{"missing value", []string{"--owner"}, "COMMAND_FAILED", "Flag --owner expects a value"},
		{"positional", []string{"unused-value"}, "INVALID_USAGE", "This command takes no positional arguments."},
		{"unknown flag", []string{"--ownr=unused-value"}, "INVALID_USAGE", "Unknown flag --ownr."},
		{"unknown tool", []string{"--trust=team", "--tools=zig"}, "COMMAND_FAILED", "Unknown coding tool: zig. Choose from " + strings.Join(catalogTools, ", ") + "."},
		{"redacted tool value", []string{"--trust=team", "--tools=fgreg_example_secret"}, "COMMAND_FAILED", "Unknown coding tool: [redacted]. Choose from " + strings.Join(catalogTools, ", ") + "."},
		{"empty tools", []string{"--trust=team", "--tools= ,, "}, "COMMAND_FAILED", "--tools needs at least one coding tool."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, stderr bytes.Buffer
			code, err := RunTokenCommand(t.Context(), nil, append([]string{"--json"}, tc.args...), &out, &stderr)
			var result struct {
				SchemaVersion int               `json:"schemaVersion"`
				OK            bool              `json:"ok"`
				Command       string            `json:"command"`
				Status        string            `json:"status"`
				Error         tokenCommandError `json:"error"`
				Warnings      []string          `json:"warnings"`
			}
			if code != 2 || err != nil || stderr.Len() != 0 || json.Unmarshal(out.Bytes(), &result) != nil {
				t.Fatal("invalid arguments did not produce a single JSON failure document")
			}
			if result.SchemaVersion != 1 || result.OK || result.Command != "agents runner-token" || result.Status != "failure" || result.Warnings == nil || result.Error.Suggestions == nil || result.Error.Code != tc.code || result.Error.Message != tc.message {
				t.Fatal("unexpected JSON failure envelope")
			}
			if tc.name == "unknown flag" && (len(result.Error.Suggestions) != 2 || result.Error.Suggestions[0].Message != "Did you mean --owner?") {
				t.Fatal("usage error did not suggest the correct option")
			}
		})
	}
	var out, stderr bytes.Buffer
	code, err := RunTokenCommand(t.Context(), nil, []string{"--help", "--json"}, &out, &stderr)
	if code != 0 || err != nil || stderr.Len() != 0 || !strings.Contains(out.String(), "$ nocobase agents runner-token") || !strings.Contains(out.String(), "valid for 10 minutes") {
		t.Fatal("help did not return plain command usage without a database")
	}
	out.Reset()
	code, err = RunTokenCommand(t.Context(), nil, nil, &out, &stderr)
	if code != 2 || err != nil || out.Len() != 0 || stderr.String() != " ›   Error: An ownerOnly runner needs --owner <user id>.\n" {
		t.Fatal("plain argument error changed")
	}
	stderr.Reset()
	code, err = RunTokenCommand(t.Context(), nil, []string{"--trust=team"}, &out, &stderr)
	if code != 1 || !errors.Is(err, ErrTokenCommandNeedsDatabase) || out.Len() != 0 || stderr.Len() != 0 {
		t.Fatal("valid preflight must request a database without writing output")
	}
}

func TestRunTokenCommandPostgresRegistration(t *testing.T) {
	t.Setenv("NOCOBASE_CONTENT_TYPE", "")
	db := RunnerTestDB(t, true)
	ctx := t.Context()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal("could not seed registration fixture", err)
		}
	}
	stamp := nowText()
	for _, user := range []string{"token-member", "token-admin"} {
		exec(`INSERT INTO "user" (id,name,email,created_at,updated_at) VALUES (?,?,?,?,?)`, user, user, user+"@example.invalid", stamp, stamp)
	}
	exec(`INSERT INTO authorization_permission_sets (id,key,grants,created_at,updated_at) VALUES ('token-root','root','[]',?,?) ON CONFLICT(key) DO NOTHING`, stamp, stamp)
	exec(`INSERT INTO authorization_permission_set_assignments (id,subject_type,subject_id,permission_set_key,created_at,updated_at) VALUES ('token-admin-root','user','token-admin','root',?,?)`, stamp, stamp)
	acl := authorization.New(db)
	for _, action := range []string{"read", "manage"} {
		if err := acl.Register(authorization.ActionAccess("agents.runners", action), authorization.ActionOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	principal := func(r *http.Request) (authorization.Principal, error) {
		return authorization.Principal{Type: authorization.UserPrincipal, ID: r.Header.Get("X-Test-Actor")}, nil
	}
	h := &host.Host{DB: db, Authz: acl, Principal: principal, Permissions: func(r *http.Request) (*authorization.Permissions, error) {
		p, err := principal(r)
		if err != nil {
			return nil, err
		}
		return acl.Resolve(r.Context(), p)
	}}
	mux := http.NewServeMux()
	if err := Register(mux, h); err != nil {
		t.Fatal(err)
	}
	request := func(method, path, actor, body string, want int) object {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("X-Test-Actor", actor)
		res := httptest.NewRecorder()
		mux.ServeHTTP(res, req)
		if res.Code != want {
			t.Fatalf("%s %s returned %d, expected %d", method, path, res.Code, want)
		}
		if want >= 400 {
			return nil
		}
		var out object
		if json.Unmarshal(res.Body.Bytes(), &out) != nil {
			t.Fatal("could not decode runner endpoint response")
		}
		return out
	}
	const personal = "/api/me/agents/runners"
	const settings = "/api/settings/agents/runners"
	const register = "/api/agents/runners/register"
	request("POST", personal+"/registrationTokens", "token-member", `{"trust":"team"}`, http.StatusForbidden)
	request("POST", settings+"/registrationTokens", "token-member", `{"trust":"team"}`, http.StatusForbidden)
	request("POST", settings+"/registrationTokens", "token-admin", `{"trust":"team","owner":"token-member"}`, http.StatusBadRequest)
	httpToken := mapping(request("POST", settings+"/registrationTokens", "token-admin", `{"trust":"team"}`, http.StatusCreated)["data"])
	checkStored := func(token, owner, trust string, tools []string) string {
		t.Helper()
		var storedOwner, toolSlots sql.NullString
		var slots sql.NullInt64
		var storedTrust, storedTools, created, expires string
		err := db.QueryRowContext(ctx, `SELECT created_by_id,trust,enabled_tools,slots,tool_slots,created_at,expires_at FROM ag_registration_tokens WHERE token_hash=?`, hash(token)).Scan(&storedOwner, &storedTrust, &storedTools, &slots, &toolSlots, &created, &expires)
		if err != nil || !strings.HasPrefix(token, "fgreg_") || storedOwner.Valid != (owner != "") || storedOwner.String != owner || storedTrust != trust || slots.Valid || toolSlots.Valid {
			t.Fatal("registration credential storage did not preserve its creator, trust and default capacity")
		}
		var stored []string
		if json.Unmarshal([]byte(storedTools), &stored) != nil || !slices.Equal(stored, tools) {
			t.Fatal("stored registration tools differ from command selection")
		}
		createdAt, createdErr := time.Parse(time.RFC3339Nano, created)
		expiresAt, expiresErr := time.Parse(time.RFC3339Nano, expires)
		if createdErr != nil || expiresErr != nil || expiresAt.Sub(createdAt) != 10*time.Minute {
			t.Fatal("registration token must expire ten minutes after creation")
		}
		return expiresAt.UTC().Format("2006-01-02T15:04:05.000Z")
	}
	checkStored(text(httpToken["token"]), "token-admin", "team", []string{"claude", "codex"})
	registerOnce := func(token string, tools []string) string {
		t.Helper()
		body := `{"registrationToken":"` + token + `","name":"Runner token test","hostname":"token.example.invalid","os":"linux","arch":"x64","version":"1.0.0","protocolVersion":18,"features":[],"tools":[]}`
		registered := mapping(request("POST", register, "", body, http.StatusOK)["data"])
		if text(registered["runnerId"]) == "" || text(registered["runnerKey"]) == "" || registered["slots"] != float64(3) || registered["toolSlots"] != nil || !slices.Equal(selected(registered["enabledTools"]), tools) {
			t.Fatal("runner registration did not honor the command's tools and default capacity")
		}
		request("POST", register, "", body, http.StatusUnauthorized)
		return text(registered["runnerId"])
	}
	var out bytes.Buffer
	code, err := RunTokenCommand(ctx, db, []string{"--owner", "token-member", "--json"}, &out, io.Discard)
	var ownerToken struct {
		OK     bool                    `json:"ok"`
		Status string                  `json:"status"`
		Result registrationTokenResult `json:"result"`
	}
	if code != 0 || err != nil || json.Unmarshal(out.Bytes(), &ownerToken) != nil || !ownerToken.OK || ownerToken.Status != "success" || ownerToken.Result.Trust != "ownerOnly" || !slices.Equal(ownerToken.Result.EnabledTools, []string{"claude", "codex"}) {
		t.Fatal("command did not produce a successful owner-only JSON result with default tools")
	}
	if expires := checkStored(ownerToken.Result.Token, "token-member", "ownerOnly", []string{"claude", "codex"}); expires != ownerToken.Result.ExpiresAt {
		t.Fatal("reported token expiry differs from storage")
	}
	ownerRunner := registerOnce(ownerToken.Result.Token, []string{"claude", "codex"})
	request("GET", personal+"/"+ownerRunner, "token-admin", "", http.StatusNotFound)
	out.Reset()
	code, err = RunTokenCommand(ctx, db, []string{"--trust=team", "--tools", " pi, codex,, pi "}, &out, io.Discard)
	teamToken, newline := strings.CutSuffix(out.String(), "\n")
	if code != 0 || err != nil || !newline || !strings.HasPrefix(teamToken, "fgreg_") || strings.ContainsAny(teamToken, " \t\r\n") {
		t.Fatal("plain success must contain only the registration credential and a newline")
	}
	checkStored(teamToken, "", "team", []string{"codex", "pi"})
	entries := array(request("GET", settings+"/registrationTokens", "token-admin", "", http.StatusOK)["data"])
	if len(entries) != 2 {
		t.Fatal("settings must list both outstanding registration tokens")
	}
	creators := make(map[any]bool, len(entries))
	for _, entry := range entries {
		row := mapping(entry)
		if _, present := row["token"]; present {
			t.Fatal("settings returned a registration credential")
		}
		creator, present := row["createdById"]
		if !present {
			t.Fatal("settings omitted token creator metadata")
		}
		creators[creator] = true
	}
	if !creators[nil] || !creators["token-admin"] {
		t.Fatal("settings must show the HTTP actor and the ownerless CLI token's null creator")
	}
	teamRunner := registerOnce(teamToken, []string{"codex", "pi"})
	team := mapping(request("GET", settings+"/"+teamRunner, "token-admin", "", http.StatusOK)["data"])
	owner := mapping(request("GET", personal+"/"+ownerRunner, "token-member", "", http.StatusOK)["data"])
	if team["ownerUserId"] != nil || team["trust"] != "team" || owner["ownerUserId"] != "token-member" || owner["trust"] != "ownerOnly" || owner["status"] != "online" {
		t.Fatal("ownerless team registration must preserve the same-named owner's runner")
	}
}
