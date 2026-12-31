package parity

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"nocobase.local/server/internal/application"
	"nocobase.local/server/internal/config"
)

func TestPostgresOfflineMailMutationParity(t *testing.T) {
	upstream, packaged := os.Getenv("NB_EXTENSION_PG_REFERENCE_DIST"), os.Getenv("NB_EXTENSION_PG_DIST")
	host, username := os.Getenv("NB_DATABASE_TEST_PG_HOST"), os.Getenv("NB_DATABASE_TEST_PG_USERNAME")
	if upstream == "" || packaged == "" || host == "" || username == "" {
		t.Skip("requires original and native SDK distributions with the offline mail example and a private PostgreSQL Unix socket")
	}
	requirePairedPlugin(t, upstream, packaged, "@nocobase/app-plugin-mail-example")
	if !filepath.IsAbs(host) {
		t.Fatal("PostgreSQL host must be an absolute Unix socket directory")
	}
	if info, err := os.Stat(filepath.Join(host, ".s.PGSQL.5432")); err != nil || info.Mode()&os.ModeSocket == 0 {
		t.Fatal("private PostgreSQL Unix socket unavailable")
	}
	dsn := url.URL{Scheme: "postgresql", User: url.User(username), Path: "/postgres", RawQuery: url.Values{
		"host": {host}, "port": {"5432"}, "sslmode": {"disable"},
	}.Encode()}
	admin, err := sql.Open("pgx", dsn.String())
	if err != nil {
		t.Fatal("could not configure PostgreSQL test connection")
	}
	t.Cleanup(func() { admin.Close() })
	createDatabase := func() string {
		t.Helper()
		name := "nb_mail_" + strings.ToLower(rand.Text())
		if _, err := admin.ExecContext(t.Context(), "CREATE DATABASE "+name+" TEMPLATE template0"); err != nil {
			t.Fatal("could not create disposable mail database")
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if _, err := admin.ExecContext(ctx, "DROP DATABASE "+name); err != nil {
				t.Error("could not drop disposable mail database")
			}
		})
		return name
	}

	providers := record{
		"demo":          record{"type": "mail-example"},
		"demo-microsoft": record{"type": "mail-example-microsoft"},
		"demo-imap-smtp": record{"type": "mail-example-imap-smtp"},
	}
	password, secret, seals := rand.Text(), rand.Text()+rand.Text(), "1:"+rand.Text()+rand.Text()
	originalDB, nativeDB := createDatabase(), createDatabase()
	original := startOriginalMailExample(t, upstream, password, secret, seals, record{
		"database": record{"default": "main", "connections": record{"main": record{
			"dialect": "postgres", "database": originalDB, "username": username, "host": host, "port": 5432, "ssl": false,
		}}},
		"mail": record{"providers": providers},
	})
	nativeRoot := t.TempDir()
	nativeConfig := writeMailParityConfig(t, nativeRoot, record{"mail": record{"providers": providers}})
	cfg, err := config.Load(config.Options{Root: nativeRoot, CodeDir: packaged, ConfigPath: nativeConfig, BaseEnv: map[string]string{
		"DB_DIALECT": "postgres", "DB_DATABASE": nativeDB, "DB_USERNAME": username, "DB_HOST": host, "DB_PORT": "5432", "DB_SSL": "false",
		"AUTH_SECRET": secret, "SECRETS_KEYS": seals, "INITIAL_ADMIN_USERNAME": "parityroot", "INITIAL_ADMIN_PASSWORD": password,
	}})
	if err != nil {
		t.Fatal("could not load native mail configuration")
	}
	app, err := application.Start(t.Context(), cfg)
	if err != nil {
		t.Fatal("could not start native mail application")
	}
	t.Cleanup(func() {
		if err := app.Close(); err != nil {
			t.Error("could not close native mail application")
		}
	})
	server := httptest.NewServer(app)
	t.Cleanup(server.Close)
	candidate := newTestApp(t, server.URL)
	for _, client := range []testApp{original, candidate} {
		mutationRequest(t, client, "sign in to mail", http.MethodPost, "auth/sign-in/username", record{"username": "parityroot", "password": password}, "", "", 200)
	}

	for _, profile := range []struct {
		name, typ, address string
	}{
		{"demo", "mail-example", "sam@example.test"},
		{"demo-microsoft", "mail-example-microsoft", "alex-microsoft@example.test"},
		{"demo-imap-smtp", "mail-example-imap-smtp", "casey-imap@example.test"},
	} {
		t.Run(profile.name, func(t *testing.T) {
			var want, got map[string]record
			originalPassed := t.Run("original", func(t *testing.T) { want = exerciseOfflineMail(t, original, profile.name, profile.typ, profile.address) })
			nativePassed := t.Run("native", func(t *testing.T) { got = exerciseOfflineMail(t, candidate, profile.name, profile.typ, profile.address) })
			if originalPassed && nativePassed {
				for step, body := range want {
					for field, value := range body {
						if !reflect.DeepEqual(value, got[step][field]) {
							t.Errorf("%s: %s differs from the original response", step, field)
						}
					}
				}
			}
		})
	}
}

func writeMailParityConfig(t *testing.T, root string, settings record) string {
	t.Helper()
	path := filepath.Join(root, "config.json")
	data, err := json.Marshal(settings)
	if err != nil || os.WriteFile(path, data, 0600) != nil {
		t.Fatal("could not write temporary mail configuration")
	}
	return path
}

// The shared original launcher only accepts database configuration. The offline
// example also needs its explicit provider instances and a key for its vault.
func startOriginalMailExample(t *testing.T, dist, password, secret, seals string, settings record) testApp {
	t.Helper()
	root := t.TempDir()
	path := writeMailParityConfig(t, root, settings)
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal("could not allocate loopback address for original mail application")
	}
	address := listener.Addr().(*net.TCPAddr)
	listener.Close()
	app := newTestApp(t, "http://"+address.String())
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	command := func(ctx context.Context, script string, args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, "node", append([]string{filepath.Join(dist, script)}, args...)...)
		cmd.Dir = root
		cmd.Env = []string{
			"PATH=" + os.Getenv("PATH"), "APP_SERVER_HOST=127.0.0.1", "APP_SERVER_PORT=" + strconv.Itoa(address.Port),
			"APP_CONFIG_FILE=" + path, "APP_STORAGE_DIR=" + filepath.Join(root, "storage"), "AUTH_SECRET=" + secret,
			"INITIAL_ADMIN_USERNAME=parityroot", "INITIAL_ADMIN_PASSWORD=" + password, "SECRETS_KEYS=" + seals,
		}
		return cmd
	}
	migration, stopMigration := context.WithTimeout(ctx, 45*time.Second)
	defer stopMigration()
	if err := command(migration, "cli/index.js", "db", "apply", "--json").Run(); err != nil {
		t.Fatal("could not migrate original mail application")
	}
	server := command(ctx, "server/standalone.js")
	if err := server.Start(); err != nil {
		t.Fatal("could not launch original mail application")
	}
	done := make(chan struct{})
	go func() { server.Wait(); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	deadline := time.NewTimer(20 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		if res, err := app.client.Get(app.url + "/main/api/healthz"); err == nil {
			res.Body.Close()
			if res.StatusCode == http.StatusOK {
				return app
			}
		}
		select {
		case <-done:
			t.Fatal("original mail application stopped before becoming healthy")
		case <-deadline.C:
			t.Fatal("original mail application did not become healthy")
		case <-tick.C:
		}
	}
}

func exerciseOfflineMail(t *testing.T, app testApp, name, typ, address string) map[string]record {
	t.Helper()
	results := map[string]record{}
	request := func(step, method, path string, data record, status int) record {
		return mutationRequest(t, app, step, method, path, data, "", "", status)
	}
	list := func(step, path string) []any {
		t.Helper()
		body := request(step, http.MethodGet, path, nil, 200)
		items, ok := body["data"].([]any)
		if !ok {
			t.Fatalf("%s: expected a list", step)
		}
		return items
	}
	find := func(step string, items []any, key, value string) record {
		t.Helper()
		for _, item := range items {
			if row, ok := item.(record); ok && row[key] == value {
				return row
			}
		}
		t.Fatalf("%s: missing expected %s", step, key)
		return nil
	}
	check := func(step string, row, expected record) {
		t.Helper()
		actual := record{}
		for field, want := range expected {
			actual[field] = row[field]
			if !reflect.DeepEqual(row[field], want) {
				t.Errorf("%s: unexpected %s", step, field)
			}
		}
		results[step] = actual
	}
	poll := func(step string, ready func() bool) {
		t.Helper()
		deadline := time.NewTimer(15 * time.Second)
		defer deadline.Stop()
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for !ready() {
			select {
			case <-deadline.C:
				t.Fatalf("%s: timed out", step)
			case <-t.Context().Done():
				t.Fatalf("%s: canceled", step)
			case <-tick.C:
			}
		}
	}

	const baseSettings = "mail/settings/"
	settingsView := func() record {
		t.Helper()
		return mutationObject(t, request("mail settings overview", "GET", baseSettings+"overview", nil, 200), "data")
	}
	view := settingsView()
	configuration := mutationObject(t, view, "configuration")
	check("mail configuration permissions", configuration, record{"canManage": true, "storeEnabled": true})
	results["mail settings metadata"] = record{"providers": view["providers"], "types": view["providerTypes"], "accounts": view["accounts"]}
	runtimeView := mutationObject(t, view, "runtime")
	normalizeCallback := func(runtime record) {
		t.Helper()
		field := mutationObject(t, runtime, "oauthCallbackUrl")
		if field["value"] != app.url+"/main/mail/oauth/callback" {
			t.Fatal("mail callback origin or path differs from request")
		}
		field["value"] = "/main/mail/oauth/callback"
	}
	normalizeCallback(runtimeView)
	results["mail runtime overview"] = runtimeView
	if name == "demo" {
		revision := func() string {
			return mutationString(t, mutationObject(t, settingsView(), "configuration"), "revision")
		}
		initial := mutationString(t, configuration, "revision")
		key := rand.Text() + rand.Text()
		create := record{"revision": initial, "type": "microsoft", "title": "Offline Settings", "enabled": false, "clientId": "offline-id", "clientSecret": key}
		saved := mutationObject(t, request("create disabled mail provider", "POST", baseSettings+"providers", create, 201), "data")
		check("new provider metadata", saved, record{"enabled": false, "editable": true, "deletable": true, "title": "Offline Settings", "type": "microsoft"})
		newName := mutationString(t, saved, "name")
		target := baseSettings + "providers/" + url.PathEscape(newName)
		raw, err := json.Marshal(saved)
		if err != nil || bytes.Contains(raw, []byte(key)) {
			t.Fatal("provider secret escaped")
		}
		results["mail provider creation"] = saved
		check("mail provider duplicate", mutationObject(t, request("duplicate title", "POST", baseSettings+"providers", create, 409), "error"), record{"reason": "MAIL_PROVIDER_NAME_TAKEN"})
		check("stale mail configuration", mutationObject(t, request("stale provider edit", "PATCH", target, record{"revision": initial, "enabled": false}, 409), "error"), record{"reason": "CONFIG_REVISION_CONFLICT"})
		results["mail provider changes"] = mutationObject(t, request("patch mail provider", "PATCH", target, record{"revision": revision(), "tenant": "common", "title": "Edited offline", "clientSecret": "[redacted]"}, 200), "data")
		auth := record{"type": "microsoft", "name": newName, "initialSyncReceivedAfter": "2026-01-01T00:00:00Z", "syncFolderIds": []string{}}
		const grantRoute = "me/mail/authorizations"
		check("disabled OAuth provider", mutationObject(t, request("disabled OAuth provider", "POST", grantRoute, auth, 400), "error"), record{"reason": "MAIL_PROVIDER_UNAVAILABLE"})
		request("enable Microsoft provider", "PATCH", target, record{"revision": revision(), "enabled": true}, 200)
		auth["scopes"] = []string{"unknown"}
		check("unsupported Microsoft scope", mutationObject(t, request("unsupported Microsoft scope", "POST", grantRoute, auth, 400), "error"), record{"reason": "MAIL_PROVIDER_REQUEST_FAILED"})
		auth["scopes"] = []string{"openid", "profile"}
		grant := mutationObject(t, request("start OAuth authorization", "POST", grantRoute, auth, 201), "data")
		u, err := url.Parse(mutationString(t, grant, "authorizationUrl"))
		if err != nil {
			t.Fatal("invalid Microsoft authorization URL")
		}
		params := u.Query()
		if u.Scheme != "https" || u.Host != "login.microsoftonline.com" || params.Get("redirect_uri") != app.url+"/main/mail/oauth/callback" || params.Get("code_challenge_method") != "S256" || len(params.Get("code_challenge")) != 43 || params.Get("state") != mutationString(t, grant, "state") || params.Get("scope") != "openid profile" {
			t.Fatal("invalid Microsoft grant parameters")
		}
		params.Del("state")
		params.Del("code_challenge")
		params.Del("redirect_uri")
		results["Microsoft OAuth URL"] = record{"path": u.Path, "query": params.Encode()}
		request("delete mail provider", "DELETE", target+"?revision="+url.QueryEscape(revision()), nil, 204)
		check("deployed mail provider", mutationObject(t, request("delete deployed mail provider", "DELETE", baseSettings+"providers/demo?revision="+url.QueryEscape(revision()), nil, 400), "error"), record{"reason": "MAIL_PROVIDER_NOT_DELETABLE"})
		for _, v := range []struct {
			step  string
			batch any
		}{{"change", float64(24)}, {"clear", nil}} {
			data := mutationObject(t, request(v.step+" mail runtime", "PATCH", baseSettings+"runtime", record{"revision": revision(), "syncBatchSize": v.batch}, 200), "data")
			normalizeCallback(data)
			results[v.step+" mail runtime"] = data
		}
	}
	provider := find("list offline provider", list("list mail providers", "me/mail/providers"), "name", name)
	check("list offline provider", provider, record{"type": typ, "configured": true})
	check("offline provider capabilities", mutationObject(t, provider, "capabilities"), record{"receive": true, "folders": true, "pushNotifications": false})
	const accounts = "me/mail/accounts"
	input := record{
		"type": typ, "name": name, "address": "invalid@example.invalid", "displayName": "Parity Offline Mail",
		"password": rand.Text(), "initialSyncReceivedAfter": time.Now().UTC().AddDate(0, 0, -30).Format(time.RFC3339),
	}
	failed := mutationObject(t, request("reject address outside the offline fixture", http.MethodPost, accounts+"/connect", input, 400), "error")
	check("offline address error", failed, record{"reason": "MAIL_PROVIDER_REQUEST_FAILED", "status": "FAILED_PRECONDITION"})
	check("offline address error metadata", mutationObject(t, failed, "metadata"), record{"code": "MAIL_EXAMPLE_ADDRESS_REQUIRED", "category": "configuration", "retryable": false})
	input["address"] = address
	connected := mutationObject(t, request("connect offline account", http.MethodPost, accounts+"/connect", input, 201), "data")
	accountID := mutationString(t, connected, "id")
	accountFields := record{"address": address, "displayName": input["displayName"], "status": "active"}
	check("connect offline account", connected, accountFields)
	check("connected account provider", mutationObject(t, connected, "provider"), record{"name": name, "type": typ})
	for _, private := range []string{"credentialReference", "username", "password"} {
		if _, exposed := connected[private]; exposed {
			t.Errorf("connect account exposed %s", private)
		}
	}
	check("list connected account", find("list connected account", list("list connected accounts", accounts), "id", accountID), accountFields)

	personalPath := accounts + "/" + url.PathEscape(accountID)
	started := mutationObject(t, request("start mailbox sync", http.MethodPost, personalPath+"/sync", record{"mode": "initial"}, 202), "data")
	runPath := "me/mail/syncRuns/" + url.PathEscape(mutationString(t, started, "id"))
	if started["accountId"] != accountID {
		t.Fatal("sync run is not linked to the connected account")
	}
	check("start mailbox sync", started, record{"mode": "initial"})
	poll("complete mailbox sync", func() bool {
		run := mutationObject(t, request("read mailbox sync", http.MethodGet, runPath, nil, 200), "data")
		switch run["status"] {
		case "pending", "running":
			return false
		case "completed":
			if run["accountId"] != accountID {
				t.Fatal("completed sync run is not linked to the connected account")
			}
			check("complete mailbox sync", run, record{"mode": "initial", "status": "completed", "historyComplete": true})
			return true
		default:
			t.Fatal("mailbox sync entered an unexpected state")
			return false
		}
	})

	foldersPath := personalPath + "/folders"
	folders := list("list synced mailbox folders", foldersPath)
	check("list inbox folder", find("find inbox folder", folders, "type", "inbox"), record{"providerFolderId": "demo-inbox"})
	check("list sent folder", find("find sent folder", folders, "type", "sent"), record{"providerFolderId": "demo-sent"})
	messagesPath := "mail/messages?" + url.Values{"accountId": {accountID}, "folderId": {"demo-inbox"}}.Encode()
	messages := list("list synchronized inbox messages", messagesPath)
	if len(messages) != 4 {
		t.Fatalf("inbox contains %d messages, want 4", len(messages))
	}
	project := find("find synchronized fixture message", messages, "providerMessageId", "demo-project-update")
	messageID := mutationString(t, project, "id")
	if project["accountId"] != accountID {
		t.Fatal("fixture message is not linked to the connected account")
	}
	check("list synchronized fixture message", project, record{"subject": "Project update and brief", "hasAttachments": true})
	messagePath := "mail/accounts/" + url.PathEscape(accountID) + "/messages/" + url.PathEscape(messageID)
	retried := mutationObject(t, request("retry complete message", http.MethodPost, messagePath+"/retryContent", nil, 200), "data")
	check("complete message body", retried, record{"providerMessageId": "demo-project-update", "contentStatus": "complete", "text": "Here is the project update. The attached brief is a synthetic text file."})
	if retried["id"] != messageID || retried["accountId"] != accountID {
		t.Fatal("retry returned another message")
	}
	check("original unavailable", mutationObject(t, request("unsupported original", http.MethodGet, messagePath+"/original", nil, 400), "error"), record{"reason": "MAIL_PROVIDER_OPERATION_UNSUPPORTED"})
	check("unknown message attachment", mutationObject(t, request("missing attachment", http.MethodGet, messagePath+"/attachments/absent", nil, 404), "error"), record{"reason": "MAIL_ATTACHMENT_NOT_FOUND"})
	for _, id := range []string{"demo-project-brief", messageID + ":demo-project-brief"} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, app.url+"/main/api/"+messagePath+"/attachments/"+url.PathEscape(id), nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Origin", app.url)
		res, err := app.client.Do(req)
		if err != nil {
			t.Fatal("download failed")
		}
		data, err := io.ReadAll(io.LimitReader(res.Body, 4096))
		res.Body.Close()
		if err != nil || res.StatusCode != 200 || string(data) != "NocoBase Mail demo attachment\nSynthetic content for local testing only.\n" {
			t.Fatalf("provider attachment mismatch, status %d", res.StatusCode)
		}
		step := "download by provider id"
		if id != "demo-project-brief" {
			step = "download by message attachment id"
		}
		results[step] = record{"disposition": res.Header.Get("Content-Disposition"), "type": res.Header.Get("Content-Type"), "size": res.ContentLength, "nosniff": res.Header.Get("X-Content-Type-Options")}
	}
	var upload bytes.Buffer
	form := multipart.NewWriter(&upload)
	for _, filename := range []string{"first.bin", "second.bin"} {
		part, err := form.CreateFormFile("file", filename)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = part.Write([]byte(filename)); err != nil {
			t.Fatal(err)
		}
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	post, err := http.NewRequestWithContext(t.Context(), http.MethodPost, app.url+"/main/api/mail/attachments", &upload)
	if err != nil {
		t.Fatal(err)
	}
	post.Header.Set("Origin", app.url)
	post.Header.Set("Content-Type", form.FormDataContentType())
	uploaded, err := app.client.Do(post)
	if err != nil {
		t.Fatal("mail upload failed")
	}
	var uploadReply record
	err = json.NewDecoder(uploaded.Body).Decode(&uploadReply)
	uploaded.Body.Close()
	if err != nil || uploaded.StatusCode != 201 {
		t.Fatalf("unexpected upload status %d", uploaded.StatusCode)
	}
	uploadData := mutationObject(t, uploadReply, "data")
	check("first multipart file", uploadData, record{"size": float64(9), "fileName": "first.bin", "contentType": "application/octet-stream"})
	uploadID := mutationString(t, uploadData, "id")
	download, err := app.client.Get(app.url + "/main/api/mail/attachments/" + url.PathEscape(uploadID))
	if err != nil {
		t.Fatal("uploaded file unavailable")
	}
	fileData, err := io.ReadAll(io.LimitReader(download.Body, 32))
	download.Body.Close()
	if err != nil || download.StatusCode != 200 || string(fileData) != "first.bin" {
		t.Fatalf("uploaded content mismatch, status %d", download.StatusCode)
	}

	label := mutationObject(t, request("create label", http.MethodPost, "me/mail/labels", record{"name": "Project " + name, "color": "green"}, 201), "data")
	labelID := mutationString(t, label, "id")
	changeLabels := func(step string, data record) []any {
		t.Helper()
		row := mutationObject(t, request(step, http.MethodPost, messagePath+"/modifyLabels", data, 200), "data")
		ids, ok := row["labelIds"].([]any)
		if !ok || row["id"] != messageID {
			t.Fatalf("%s: missing labels or wrong message", step)
		}
		return ids
	}
	for _, step := range []string{"add duplicate labels", "reapply label"} {
		ids := changeLabels(step, record{"addLabelIds": []string{labelID, labelID}, "removeLabelIds": []string{labelID}})
		if len(ids) != 1 || ids[0] != labelID {
			t.Fatalf("%s: add did not take precedence", step)
		}
	}
	teamAccount := find("read team owner", list("team accounts", "mail/management/accounts"), "id", accountID)
	check("team owner", teamAccount, record{"address":address, "ownerName":"parityroot", "canMoveMessages":false})
	teamBase := "mail/management/accounts/"+url.PathEscape(accountID)
	find("team inbox", list("team folders",teamBase+"/folders"),"providerFolderId","demo-inbox")
	privateFields := record{"note":"only the owner sees this", "todo":true}
	check("owner annotations",mutationObject(t, request("set private annotations",http.MethodPatch,messagePath,privateFields,200),"data"),privateFields)
	shared := record{"subject":"Project update and brief", "todo":false, "labelIds":[]any{}}
	teamMessage := mutationObject(t,request("read team message",http.MethodGet,teamBase+"/messages/"+url.PathEscape(messageID),nil,200),"data")
	summary := find("find team message", list("team inbox query", "mail/management/messages?"+url.Values{"folderId":{"demo-inbox"}, "accountId":{accountID},"participant":{"alex@example.test"}, "q":{"Project"}}.Encode()), "id",messageID)
	for _, row := range []record{teamMessage, summary} {
		if _, exists := row["note"]; exists {t.Fatal("private annotation in team response")}
	}
	check("team detail",teamMessage,shared)
	check("team summary",summary,shared)
	labelPath := "mail/messages?labelId=" + url.QueryEscape(labelID)
	matches := list("filter by new label", labelPath)
	if len(matches) != 1 || find("find labeled message", matches, "id", messageID)["accountId"] != accountID {
		t.Fatal("label filter returned a different message")
	}
	bad := request("reject mixed label ownership", http.MethodPost, messagePath+"/modifyLabels", record{"addLabelIds": []string{"missing"}, "removeLabelIds": []string{labelID}}, 400)
	check("invalid label", mutationObject(t, bad, "error"), record{"reason": "MAIL_LABEL_NOT_FOUND", "status": "INVALID_ARGUMENT"})
	if len(list("label after failed request", labelPath)) != 1 {
		t.Fatal("failed request removed a valid label")
	}
	if len(changeLabels("remove message label", record{"removeLabelIds": []string{labelID}})) != 0 || len(list("filter after removal", labelPath)) != 0 {
		t.Fatal("removed label still matches")
	}
	check("read synchronized message flags", mutationObject(t, request("read synchronized message", http.MethodGet, messagePath, nil, 200), "data"), record{"read": true, "starred": true})
	flags := record{"read": false, "starred": false}
	check("update message flags", mutationObject(t, request("update message flags", http.MethodPatch, messagePath, flags, 200), "data"), flags)
	check("reload updated message flags", mutationObject(t, request("reload updated message", http.MethodGet, messagePath, nil, 200), "data"), flags)

	const process = "mail/management/messages/batchApply"
	target := record{"accountId": accountID, "messageId": messageID}
	for _, action := range []string{"markRead", "star", "markUnread", "unstar"} {
		step := "team " + action
		result := mutationObject(t, request(step, http.MethodPost, process, record{"action": action, "items": []record{{"accountId": accountID, "messageId": "missing"}, target}}, 200), "data")
		items, ok := result["items"].([]any)
		if !ok || len(items) != 2 {
			t.Fatal("team batch omitted result")
		}
		check(step+" rejection", items[0].(record), record{"status": "failed", "error": record{"code": "MAIL_MANAGEMENT_ACTION_FAILED", "category": "unknown", "retryable": false}})
		check(step+" update", items[1].(record), record{"status": "succeeded"})
		after := mutationObject(t, request(step+" refresh", http.MethodGet, messagePath, nil, 200), "data")
		check(step+" saved flags", after, record{"read": action == "markRead" || action == "star", "starred": action == "star" || action == "markUnread", "note": "only the owner sees this", "todo": true})
	}
	for _, action := range []string{"move", "archive", "delete"} {
		step := "team unsupported " + action
		result := mutationObject(t, request(step, http.MethodPost, process, record{"action": action, "providerFolderId": "demo-sent", "items": []record{target}}, 200), "data")
		items, ok := result["items"].([]any)
		if !ok || len(items) != 1 {
			t.Fatal("team batch result missing")
		}
		item := items[0].(record)
		check(step, item, record{"status": "failed"})
		check(step+" reason", mutationObject(t, item, "error"), record{"code": "MAIL_MANAGEMENT_ACTION_FAILED"})
	}
	request("reject empty batch", http.MethodPost, process, record{"action": "star", "items": []record{}}, 400)
	request("clear private annotations", http.MethodPatch, messagePath, record{"note": nil, "todo": false}, 200)
	cleared := mutationObject(t, request("verify clear annotations", http.MethodGet, messagePath, nil, 200), "data")
	if _, ok := cleared["note"]; ok || cleared["todo"] != false {
		t.Fatal("owner annotation not cleared")
	}

	movePayload := record{"providerFolderId": "demo-sent"}
	for _, tc := range []struct {
		step, method, path, reason string
		payload                    record
	}{
		{"missing move folder", http.MethodPost, messagePath + "/move", "MAIL_FOLDER_NOT_FOUND", record{"providerFolderId": "missing"}},
		{"unsupported move", http.MethodPost, messagePath + "/move", "MAIL_PROVIDER_OPERATION_UNSUPPORTED", movePayload},
		{"unsupported permanent delete", http.MethodDelete, messagePath + "?permanently=true", "MAIL_PROVIDER_OPERATION_UNSUPPORTED", nil},
	} {
		failure := mutationObject(t, request(tc.step, tc.method, tc.path, tc.payload, 400), "error")
		check(tc.step, failure, record{"reason": tc.reason})
	}
	request("invalid permanent flag", http.MethodDelete, messagePath+"?permanently=yes", nil, 400)
	check("message after refused actions", mutationObject(t, request("load after refused actions", http.MethodGet, messagePath, nil, 200), "data"), record{"subject": "Project update and brief"})
	identity := find("mailbox identity", list("list identities", personalPath+"/identities"), "address", address)
	input["password"] = rand.Text()
	input["syncFolderIds"] = []string{}
	reconnected := mutationObject(t, request("reconnect offline mailbox", http.MethodPost, accounts+"/connect", input, 201), "data")
	if reconnected["id"] != accountID || reconnected["initialSyncReceivedAfter"] != connected["initialSyncReceivedAfter"] || !reflect.DeepEqual(reconnected["syncFolderIds"], connected["syncFolderIds"]) {
		t.Fatal("reconnection changed the account or its synchronization policy")
	}
	check("reconnected mailbox", reconnected, accountFields)
	renewed := find("reconnected identity", list("list reconnected identities", personalPath+"/identities"), "address", address)
	if renewed["id"] != identity["id"] {
		t.Fatal("reconnect replaced the sending identity")
	}
	draftInput := record{"accountId": accountID, "identityId": mutationString(t, identity, "id"), "subject": "Never sent", "text": "Local draft", "draftKey": "delete-" + name, "draftRevision": 1, "idempotencyKey": "draft-" + name}
	draft := mutationObject(t, request("save local draft", http.MethodPost, "mail/messages/saveDraft", draftInput, 200), "data")
	check("local draft", draft, record{"draft": true, "subject": "Never sent"})
	draftPath := "mail/accounts/" + url.PathEscape(accountID) + "/messages/" + url.PathEscape(mutationString(t, draft, "id"))
	const savePath = "mail/messages/saveDraft"
	draftInput["draftMessageId"] = draft["id"]
	draftInput["text"] = "edited body"
	draftInput["inReplyToMessageId"] = messageID
	draftInput["draftRevision"] = 3
	updatedDraft := mutationObject(t, request("update reply draft", http.MethodPost, savePath, draftInput, 200), "data")
	if updatedDraft["id"] != draft["id"] || mutationObject(t, updatedDraft, "draftSource")["replyToMessageId"] != messageID {
		t.Fatal("draft edit lost message linkage")
	}
	check("edited draft", updatedDraft, record{"text": "edited body", "draft": true})
	for _, rev := range []int{3, 2} {
		draftInput["draftRevision"] = rev
		step := fmt.Sprintf("reject revision %d", rev)
		check(step, mutationObject(t, request(step, http.MethodPost, savePath, draftInput, 409), "error"), record{"reason": "MAIL_DRAFT_REVISION_OUTDATED"})
	}
	check("no draft conflict", mutationObject(t, request("missing conflict", http.MethodPost, draftPath+"/resolveDraftConflict", record{"action": "useRemote"}, 400), "error"), record{"reason": "MAIL_DRAFT_CONFLICT_NOT_FOUND"})
	draftInput["attachmentIds"] = []string{"unavailable"}
	check("unknown attachment", mutationObject(t, request("unknown draft attachment", http.MethodPost, savePath, draftInput, 400), "error"), record{"reason": "MAIL_ATTACHMENT_NOT_FOUND"})
	check("local draft move", mutationObject(t, request("move local draft", http.MethodPost, draftPath+"/move", movePayload, 400), "error"), record{"reason": "MAIL_DRAFT_LOCAL_ONLY"})
	request("delete local draft", http.MethodDelete, draftPath, nil, 204)
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		step := "removed draft " + method
		check(step, mutationObject(t, request(step, method, draftPath, nil, 404), "error"), record{"reason": "MAIL_MESSAGE_NOT_FOUND"})
	}

	const batchURL = "mail/messages/sendBulk"
	seed := record{"accountId": accountID, "identityId": identity["id"], "subject": "Night shift", "text": "First report", "draftKey": "night-" + name, "draftRevision": 1, "idempotencyKey": "seed-" + name}
	source := mutationObject(t, request("save bulk draft", "POST", savePath, seed, 200), "data")
	compose := record{"accountId": accountID, "identityId": identity["id"], "text": seed["text"], "subject": seed["subject"], "draftKey": seed["draftKey"], "sourceDraftMessageId": source["id"], "recipients": []record{{"address": "reporter@example.test"}, {"address": "reader@example.test"}}, "scheduledAt": time.Now().UTC().Add(time.Hour).Format(time.RFC3339), "idempotencyKey": "night-batch-" + name}
	submitBatch := func(step string) []string {
		t.Helper()
		rows, ok := request(step, "POST", batchURL, compose, 200)["data"].([]any)
		if !ok || len(rows) != 2 {
			t.Fatal("expected two deliveries")
		}
		var ids []string
		for i, raw := range rows {
			r := raw.(record)
			ids = append(ids, mutationString(t, r, "id"))
			if r["accountId"] != accountID {
				t.Fatal("wrong bulk sender")
			}
			check(fmt.Sprintf("scheduled recipient %d", i), r, record{"status": "pending"})
		}
		if ids[0] == ids[1] {
			t.Fatal("bulk deliveries shared an ID")
		}
		return ids
	}
	children := submitBatch("queue two reports")
	request("bulk removed draft", "GET", "mail/accounts/"+url.PathEscape(accountID)+"/messages/"+url.PathEscape(mutationString(t, source, "id")), nil, 404)
	if !reflect.DeepEqual(submitBatch("replay two reports"), children) {
		t.Fatal("bulk replay changed delivery IDs")
	}
	compose["text"] = "Revised report"
	check("bulk changed input", mutationObject(t, request("bulk conflict", "POST", batchURL, compose, 409), "error"), record{"reason": "MAIL_IDEMPOTENCY_CONFLICT"})

	previewPath := personalPath + "/previewSyncFolders"
	selection := record{"syncFolderIds": []string{"demo-sent", "demo-sent"}}
	allFolders := record{"syncFolderIds": nil}
	for _, tc := range []struct {
		step string
		body record
		want string
	}{{"preview all", allFolders, "0"}, {"preview sent", selection, "4"}} {
		data := mutationObject(t, request(tc.step, http.MethodPost, previewPath, tc.body, 200), "data")
		if fmt.Sprint(data["removedMessageCount"]) != tc.want {
			t.Fatal(tc.step, "incorrect folder removal count")
		}
		results[tc.step] = data
	}
	request("unknown folder", http.MethodPatch, personalPath, record{"syncFolderIds": []string{"nonexistent"}}, 400)
	request("empty folder selection", http.MethodPost, previewPath, record{"syncFolderIds": []string{}}, 400)
	check("pause sync", mutationObject(t, request("pause account", http.MethodPatch, personalPath, record{"status": "suspended"}, 200), "data"), record{"status": "suspended"})
	check("suspended preview", mutationObject(t, request("inactive preview", http.MethodPost, previewPath, selection, 400), "error"), record{"reason": "MAIL_ACCOUNT_INACTIVE"})
	for _, tc := range []struct {
		step  string
		body  record
		count int
	}{{"resume sent only", record{"status": "active", "syncFolderIds": selection["syncFolderIds"]}, 0}, {"restore all", allFolders, 4}} {
		updated := mutationObject(t, request(tc.step, http.MethodPatch, personalPath, tc.body, 200), "data")
		run := mutationObject(t, updated, "syncRun")
		check(tc.step, run, record{"mode": "initial"})
		if run["accountId"] != accountID || updated["id"] != accountID || updated["status"] != "active" {
			t.Fatal(tc.step, "wrong sync owner")
		}
		if tc.count == 0 {
			check("normalized selection", updated, record{"syncFolderIds": []any{"demo-sent"}})
		}
		same := mutationObject(t, request("save unchanged selection", http.MethodPatch, personalPath, tc.body, 200), "data")
		if same["syncRun"] != nil {
			t.Fatal("unchanged folders restarted synchronization")
		}
		path := "me/mail/syncRuns/" + url.PathEscape(mutationString(t, run, "id"))
		poll(tc.step, func() bool {
			current := mutationObject(t, request("wait for selected folders", http.MethodGet, path, nil, 200), "data")
			switch current["status"] {
			case "pending", "running":
				return false
			case "completed":
				return true
			default:
				t.Fatal(tc.step, "folder sync failed")
				return false
			}
		})
		if len(list("read selected inbox", messagesPath)) != tc.count {
			t.Fatal(tc.step, "incorrect inbox contents")
		}
	}

	const singlePath = "mail/messages/send"
	letter := record{"accountId": accountID, "identityId": identity["id"], "subject": "Receipt", "text": "Initial", "to": []record{{"address": "reader@example.test"}}, "idempotencyKey": "delivery-" + name}
	submitLetter := func(step string) record {
		t.Helper()
		return mutationObject(t, request(step, "POST", singlePath, letter, 200), "data")
	}
	accepted := submitLetter("immediate send")
	check("immediate delivery", accepted, record{"status": "accepted"})
	if accepted["accountId"] != accountID || mutationString(t, accepted, "id") != submitLetter("replay immediate send")["id"] {
		t.Fatal("immediate receipt changed")
	}
	letter["text"] = "New"
	check("single send conflict", mutationObject(t, request("changed single delivery", "POST", singlePath, letter, 409), "error"), record{"reason": "MAIL_IDEMPOTENCY_CONFLICT"})
	letter["idempotencyKey"] = "later-" + name
	letter["scheduledAt"] = time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	pending := submitLetter("schedule single delivery")
	check("pending delivery", pending, record{"status": "pending"})
	if mutationString(t, pending, "id") != submitLetter("replay scheduled delivery")["id"] {
		t.Fatal("scheduled receipt changed")
	}

	removing := mutationObject(t, request("disconnect mailbox", http.MethodDelete, personalPath, nil, 202), "data")
	if removing["id"] != accountID {
		t.Fatal("disconnect response is not linked to the connected account")
	}
	check("disconnect mailbox", removing, record{"status": "removing"})
	poll("wait for mailbox removal", func() bool {
		for _, item := range list("list accounts after disconnect", accounts) {
			account, ok := item.(record)
			if ok && account["id"] == accountID {
				return false
			}
		}
		return true
	})
	check("removed mailbox error", mutationObject(t, request("list folders of removed mailbox", http.MethodGet, foldersPath, nil, 404), "error"), record{"reason": "MAIL_ACCOUNT_NOT_FOUND", "status": "NOT_FOUND"})
	check("repeated disconnect error", mutationObject(t, request("disconnect removed mailbox", http.MethodDelete, personalPath, nil, 404), "error"), record{"reason": "MAIL_ACCOUNT_NOT_FOUND", "status": "NOT_FOUND"})
	if len(list("list messages of removed mailbox", messagesPath)) != 0 {
		t.Fatal("messages of the removed account are still visible")
	}
	return results
}
