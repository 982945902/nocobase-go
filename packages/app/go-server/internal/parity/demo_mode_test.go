package parity

import (
	"bufio"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestPostgresDemoModelCLIPolicy(t *testing.T) {
	settings := record{"demoMode": record{"enabled": true}}
	original, candidate, _, _ := postgresMutationPairWithConfig(t, settings, "1:"+rand.Text()+rand.Text())
	for _, app := range []testApp{original, candidate} {
		demoResponse(t, app, rand.Text(), "disabled")
	}
}

func TestPostgresDemoModeParity(t *testing.T) {
	settings := record{"agents": record{"cli": record{"enabled": true, "readOnly": false}}, "demoMode": record{"enabled": true, "dailyReset": record{"hour": 4, "minute": 32, "timezone": "Asia/Shanghai", "language": "zh-CN"}}}
	original, candidate, password, dbs := postgresMutationPairWithConfig(t, settings, "1:"+rand.Text()+rand.Text())
	var want, got record
	t.Run("original", func(t *testing.T) { want = exerciseDemoMode(t, original, password, dbs[0]) })
	t.Run("moe", func(t *testing.T) { got = exerciseDemoMode(t, candidate, password, dbs[1]) })
	if !t.Failed() {
		explorerDiff(t, "demoMode", want, got)
	}
}

func exerciseDemoMode(t *testing.T, admin testApp, password string, dsn url.URL) record {
	visitor := newTestApp(t, admin.url)
	results := record{}
	call := func(a testApp, step, method, path string, body record, status int) record {
		t.Helper()
		r := mutationRequest(t, a, step, method, "demoMode/"+path, body, "", "", status)
		results[step] = r
		return r
	}
	if mutationObject(t, call(visitor, "status", "GET", "status", nil, 200), "data")["enabled"] != true {
		t.Fatal("demo not enabled")
	}
	call(visitor, "anonymous", "GET", "configuration", nil, 401)
	call(visitor, "noModelKey", "GET", "models/v1/models", nil, 401)
	call(visitor, "unknown", "POST", "accounts/missing/signIn", nil, 404)
	call(visitor, "before", "GET", "accounts", nil, 200)
	for _, step := range []string{"entered", "existing"} {
		r := call(visitor, step, "POST", "accounts/signInDefault", nil, 200)
		if mutationObject(t, r, "data")["signedIn"] != (step == "entered") {
			t.Fatal("default sign-in did not preserve an existing session")
		}
	}
	call(visitor, "current", "GET", "accounts", nil, 200)
	call(visitor, "visitorRead", "GET", "data", nil, 200)
	call(visitor, "visitorWrite", "PUT", "configuration/mocks", record{"expectedRevision": 0, "value": record{"dataset.model": false}}, 403)
	call(visitor, "switch", "POST", "accounts/parityroot/signIn", nil, 200)
	call(visitor, "switched", "GET", "accounts", nil, 200)
	mutationRequest(t, admin, "password sign-in", "POST", "auth/sign-in/username", record{"username": "parityroot", "password": password}, "", "", 200)
	call(admin, "configuration", "GET", "configuration", nil, 200)
	call(admin, "collections", "GET", "configuration/collections", nil, 200)
	call(admin, "state", "GET", "data", nil, 200)
	for _, op := range []string{"import", "clear", "reset"} {
		call(admin, op, "POST", "data/"+op, record{}, 404)
	}
	call(admin, "passphrase", "POST", "data/resetWithPassphrase", record{"password": rand.Text()}, 400)
	db, err := sql.Open("pgx", dsn.String())
	if err != nil {
		t.Fatal("test DB unavailable")
	}
	defer db.Close()
	var key string
	if err := db.QueryRowContext(t.Context(), `SELECT model_key FROM demo_mode_model WHERE id='default' AND model_service IS NOT NULL`).Scan(&key); err != nil || key == "" {
		t.Fatal("missing local model binding")
	}

	model := newTestApp(t, admin.url)
	demoResponse(t, model, rand.Text(), "invalid")
	for _, step := range []string{"list", "text", "stream"} {
		results[step] = demoResponse(t, model, key, step)
	}
	save := func(step, section string, rev, status int, v any) {
		t.Helper()
		r := call(admin, step, "PUT", "configuration/"+section, record{"expectedRevision": rev, "value": v}, status)
		if status == 200 && mutationObject(t, r, "data")["revision"] != float64(rev+1) {
			t.Fatal("missing committed revision")
		}
	}
	save("unknownMock", "mocks", 0, 400, record{"bad": true})
	save("allowed", "collections", 0, 200, []string{})
	save("conflict", "collections", 0, 409, []string{})
	save("mockOff", "mocks", 1, 200, record{"dataset.model": false})
	save("chatOff", "chat", 2, 200, record{"enabled": false, "tools": record{}})
	call(admin, "after", "GET", "configuration", nil, 200)
	return results
}

func demoResponse(t *testing.T, app testApp, key, mode string) any {
	t.Helper()
	method, path, payload := "GET", "models", ""
	if mode == "text" || mode == "stream" {
		method, path = "POST", "chat/completions"
		payload = `{"messages":[{"role":"user","content":"hello"}]}`
		if mode == "stream" {
			payload = `{"stream":true,"messages":[{"role":"user","content":"你好"}]}`
		}
	}
	req, err := http.NewRequestWithContext(t.Context(), method, app.url+"/main/api/demoMode/models/v1/"+path, strings.NewReader(payload))
	if err != nil {
		t.Fatal("cannot create model request")
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")

	resp, err := app.client.Do(req)
	if err != nil {
		t.Fatal("model request failed")
	}
	defer resp.Body.Close()
	if mode == "disabled" || mode == "invalid" {
		status, reason := 403, "CLI_DISABLED"
		if mode == "invalid" {
			status, reason = 401, "DEMO_MODEL_KEY_REQUIRED"
		}
		var issue struct{ Error struct{ Reason string } }
		if json.NewDecoder(io.LimitReader(resp.Body, 2048)).Decode(&issue) != nil || issue.Error.Reason != reason || resp.StatusCode != status {
			t.Fatalf("model %s: HTTP %d (%.60s)", mode, resp.StatusCode, issue.Error.Reason)
		}
		return nil
	}
	if resp.StatusCode != 200 {
		t.Fatalf("model %s: HTTP %d", mode, resp.StatusCode)
	}
	body := io.LimitReader(resp.Body, 1<<20)
	var id string
	normalize := func(r record) {
		t.Helper()
		v := mutationString(t, r, "id")
		created, ok := r["created"].(float64)
		if !ok || created <= 0 || !strings.HasPrefix(v, "chatcmpl-") || id != "" && id != v || r["model"] != "demo-chat" {
			t.Fatal("invalid model frame metadata")
		}
		id = v
		delete(r, "id")
		delete(r, "created")
	}
	if mode != "stream" {
		var r record
		if json.NewDecoder(body).Decode(&r) != nil {
			t.Fatal("model JSON missing")
		}
		if mode == "text" {
			normalize(r)
		}
		return r
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatal("expected SSE")
	}
	var events []any
	scanner := bufio.NewScanner(body)
	done := false
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			continue
		}
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok || done {
			t.Fatal("invalid model event order")
		}
		if data == "[DONE]" {
			done = true
			continue
		}
		var r record
		if json.Unmarshal([]byte(data), &r) != nil {
			t.Fatal("invalid model event")
		}
		normalize(r)
		events = append(events, r)
	}
	if !done || scanner.Err() != nil || len(events) < 4 {
		t.Fatal("incomplete model stream")
	}
	return events
}
