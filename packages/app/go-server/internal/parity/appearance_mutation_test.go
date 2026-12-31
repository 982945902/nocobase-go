package parity

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

const appearanceSettingsPath = "config/appearance"
const appearanceAssetsPath = appearanceSettingsPath + "/assets"

var appearanceAssetURL = regexp.MustCompile(`^/api/config/appearance/assets/[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}\.svg$`)

func TestPostgresAppearanceMutationParity(t *testing.T) {
	upstream, packaged := os.Getenv("NB_EXTENSION_PG_REFERENCE_DIST"), os.Getenv("NB_EXTENSION_PG_DIST")
	if upstream != "" && packaged != "" {
		requirePairedPlugin(t, upstream, packaged, "@nocobase/app-plugin-config")
	}
	disk := t.TempDir()
	original, native, password, databases := postgresMutationPairWithConfig(t, record{
		"config": record{"node": record{"id": "appearance-parity"}},
		"client": record{"app": record{"title": "Fixture Appearance", "logo": record{"light": "/fixture-logo.svg"}, "watermark": true}},
		"drive":  record{"default": "appearanceParity", "disks": record{"appearanceParity": record{"driver": "fs", "location": disk, "visibility": "private"}}},
	}, "")
	var want, got map[string]record
	originalPassed := t.Run("original", func(t *testing.T) { want = exerciseAppearanceMutations(t, original, password, disk, databases[0]) })
	nativePassed := t.Run("native", func(t *testing.T) { got = exerciseAppearanceMutations(t, native, password, disk, databases[1]) })
	if originalPassed && nativePassed {
		for step, expected := range want {
			if !reflect.DeepEqual(got[step], expected) {
				for field, value := range expected {
					if reflect.DeepEqual(got[step][field], value) {
						continue
					}
					if field == "items" {
						compareAppearanceItems(t, step, got[step][field].([]any), value.([]any))
						continue
					}
					t.Errorf("%s: field %s differs from reference", step, field)
				}
				for field := range got[step] {
					if _, exists := expected[field]; !exists {
						t.Errorf("%s: unexpected response field %s", step, field)
					}
				}
			}
		}
	}
}

func compareAppearanceItems(t *testing.T, step string, got, want []any) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("%s: got %d appearance items, want %d", step, len(got), len(want))
	}
	byPath := make(map[string]record, len(got))
	for _, raw := range got {
		entry := raw.(record)
		byPath[entry["path"].(string)] = entry
	}
	for index, raw := range want {
		expected := raw.(record)
		path := expected["path"].(string)
		if index < len(got) && got[index].(record)["path"] != path {
			t.Errorf("%s: expected %s at item index %d", step, path, index)
		}
		entry := byPath[path]
		if entry == nil {
			t.Errorf("%s: missing appearance item %s", step, path)
			continue
		}
		for field, value := range expected {
			if actual, exists := entry[field]; !exists || !reflect.DeepEqual(actual, value) {
				t.Errorf("%s: appearance item %s field %s differs from reference", step, path, field)
			}
		}
		for field := range entry {
			if _, exists := expected[field]; !exists {
				t.Errorf("%s: appearance item %s has unexpected field %s", step, path, field)
			}
		}
	}
}

func exerciseAppearanceMutations(t *testing.T, admin testApp, password, disk string, dsn url.URL) map[string]record {
	t.Helper()
	request := func(step, method, path string, input record, status int) record {
		t.Helper()
		return mutationRequest(t, admin, step, method, path, input, "", "", status)
	}
	request("administrator sign-in", http.MethodPost, "auth/sign-in/username", record{"username": "parityroot", "password": password}, 200)
	read := func() record {
		t.Helper()
		return mutationObject(t, request("read appearance", http.MethodGet, appearanceSettingsPath, nil, 200), "data")
	}
	results := make(map[string]record)
	checkError := func(step string, body record, status int, reason string) record {
		t.Helper()
		problem := mutationObject(t, body, "error")
		if problem["reason"] != reason || problem["code"] != float64(status) || problem["requestId"] != mutationRequestID {
			t.Errorf("%s: expected structured %s error, got reason %v", step, reason, problem["reason"])
		}
		results[step] = problem
		return problem
	}
	assertDisk := func(filenames ...string) {
		t.Helper()
		entries, err := os.ReadDir(filepath.Join(disk, "appearance"))
		if (err != nil && !os.IsNotExist(err)) || len(entries) != len(filenames) {
			t.Fatal("unexpected number of branding assets on the default disk")
		}
		for i, name := range filenames {
			if entries[i].Name() != name || entries[i].IsDir() {
				t.Fatal("unexpected branding asset on the default disk")
			}
		}
	}
	db, err := sql.Open("pgx", dsn.String())
	if err != nil {
		t.Fatal("could not open configuration test database")
	}
	defer db.Close()
	assertNode := func(revision string) {
		t.Helper()
		var applied bool
		err := db.QueryRowContext(t.Context(), `SELECT store_revision = $1 AND heartbeat_at >= started_at
			AND json_array_length(errors) = 0 FROM config_nodes WHERE node_id = 'appearance-parity'`, revision).Scan(&applied)
		if err != nil || !applied {
			t.Fatalf("configuration node did not report the applied revision: %v", err)
		}
	}
	initial := read()
	initialRevision := mutationString(t, initial, "revision")
	assertNode(initialRevision)
	for _, field := range []string{"storeEnabled", "canManage", "uploadsEnabled"} {
		if initial[field] != true {
			t.Fatalf("appearance fixture requires %s", field)
		}
	}
	results["initial appearance"] = initial
	assertDisk()
	anonymous := newTestApp(t, admin.url)
	image := []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="1" height="1"><rect width="1" height="1"/></svg>`)
	upload := func(app testApp, key string, files [][]byte, status int) record {
		t.Helper()
		var body bytes.Buffer
		parts := multipart.NewWriter(&body)
		for _, contents := range files {
			part, err := parts.CreatePart(textproto.MIMEHeader{
				"Content-Disposition": {`form-data; name="file"; filename="brand.svg"`},
				"Content-Type":        {"image/svg+xml"},
			})
			if err != nil {
				t.Fatal("could not create upload part")
			}
			if _, err := part.Write(contents); err != nil {
				t.Fatal("could not write upload part")
			}
		}
		if err := parts.Close(); err != nil {
			t.Fatal("could not finish upload")
		}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, app.url+"/main/api/"+appearanceAssetsPath, &body)
		if err != nil {
			t.Fatal("could not create upload request")
		}
		req.Header.Set("Origin", app.url)
		req.Header.Set("X-Request-Id", mutationRequestID)
		req.Header.Set("Content-Type", parts.FormDataContentType())
		if key != "" {
			req.Header.Set("X-API-Key", key)
		}
		res, err := app.client.Do(req)
		if err != nil {
			t.Fatal("branding upload request failed")
		}
		defer res.Body.Close()
		var result record
		if res.StatusCode != status || json.NewDecoder(res.Body).Decode(&result) != nil {
			t.Fatalf("branding upload returned HTTP %d, want %d and JSON", res.StatusCode, status)
		}
		return result
	}
	issueKey := func(action string) (string, string) {
		t.Helper()
		issued := mutationObject(t, request("issue appearance "+action+" key", http.MethodPost, "apiKeys", record{
			"name": "Appearance parity " + action, "expiresInDays": 10,
			"permissions": record{"grants": []any{record{
				"resource": record{"type": "resource", "id": "config.appearance"},
				"actions":  []any{record{"action": action}},
			}}},
		}, 201), "data")
		return mutationString(t, issued, "secret"), mutationString(t, mutationObject(t, issued, "key"), "id")
	}
	checkScope := func(problem record, keyID, action string) {
		t.Helper()
		suffix := " is not scoped to resource:config.appearance." + action
		if problem["message"] != "The credential "+keyID+suffix {
			t.Error("credential denial did not identify the denied permission")
		}
		problem["message"] = "The credential <key-id>" + suffix
	}
	revokeKey := func(keyID string) {
		t.Helper()
		request("revoke appearance key", http.MethodDelete, "apiKeys/"+url.PathEscape(keyID), nil, 204)
	}
	key, keyID := issueKey("read")
	manager, managerID := issueKey("manage")
	checkScope(checkError("manage-only read", mutationRequest(t, anonymous, "manage-only read", http.MethodGet, appearanceSettingsPath, nil, "", manager, 403), 403, "AUTHORIZATION_DENIED"), managerID, "read")
	reader := mutationObject(t, mutationRequest(t, anonymous, "read-only appearance", http.MethodGet, appearanceSettingsPath, nil, "", key, 200), "data")
	if reader["canManage"] != false || reader["revision"] != initialRevision {
		t.Fatal("read-only appearance view does not expose the current revision and permission")
	}
	for _, entry := range reader["items"].([]any) {
		if !reflect.DeepEqual(entry.(record)["actions"], []any{}) {
			t.Fatal("read-only appearance view offers a mutation")
		}
	}
	results["read-only appearance"] = reader
	for _, access := range []struct {
		name, key, reason string
		status            int
	}{
		{"read-only", key, "AUTHORIZATION_DENIED", 403},
		{"anonymous", "", "AUTHENTICATION_REQUIRED", 401},
	} {
		input := record{"revision": initialRevision, "title": "Denied Appearance"}
		patch := checkError(access.name+" patch", mutationRequest(t, anonymous, access.name+" patch", http.MethodPatch, appearanceSettingsPath, input, "", access.key, access.status), access.status, access.reason)
		asset := checkError(access.name+" upload", upload(anonymous, access.key, [][]byte{image}, access.status), access.status, access.reason)
		if access.key != "" {
			checkScope(patch, keyID, "manage")
			checkScope(asset, keyID, "manage")
		}
	}
	revokeKey(keyID)
	checkError("revoked key read", mutationRequest(t, anonymous, "revoked key read", http.MethodGet, appearanceSettingsPath, nil, "", key, 401), 401, "INVALID_API_KEY")
	for _, invalid := range []struct {
		name, reason string
		files        [][]byte
		status       int
	}{
		{"forged SVG", "INVALID_FILE", [][]byte{[]byte(`<html><svg/></html>`)}, 400},
		{"multiple files", "INVALID_FILE", [][]byte{image, image}, 400},
		{"oversized file", "FILE_TOO_LARGE", [][]byte{make([]byte, 2*1024*1024+1)}, 413},
	} {
		checkError(invalid.name, upload(admin, "", invalid.files, invalid.status), invalid.status, invalid.reason)
	}
	if !reflect.DeepEqual(read(), initial) {
		t.Fatal("denied or invalid requests changed appearance settings")
	}
	assertDisk()

	image = append(image, bytes.Repeat([]byte(" "), (2<<20)-len(image))...)
	asset := mutationObject(t, upload(anonymous, manager, [][]byte{image}, 201), "data")
	assetURL := mutationString(t, asset, "url")
	if !appearanceAssetURL.MatchString(assetURL) {
		t.Fatal("uploaded branding URL is not relative to the application mount")
	}
	filename := filepath.Base(assetURL)
	t.Cleanup(func() {
		if err := os.Remove(filepath.Join(disk, "appearance", filename)); err != nil {
			t.Error("could not clean up the uploaded branding fixture")
		}
	})
	assertDisk(filename)
	if !reflect.DeepEqual(read(), initial) {
		t.Fatal("upload attached a branding asset before saving the appearance settings")
	}
	assertAsset := func() {
		t.Helper()
		res, err := anonymous.client.Get(anonymous.url + "/main" + assetURL)
		if err != nil {
			t.Fatal("public branding asset request failed")
		}
		defer res.Body.Close()
		data, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != 200 || !bytes.Equal(data, image) {
			t.Fatal("public branding read did not return the uploaded bytes")
		}
		for field, expected := range map[string]string{
			"Content-Type": "image/svg+xml", "Content-Length": strconv.Itoa(len(image)),
			"X-Content-Type-Options": "nosniff", "Cache-Control": "public, max-age=31536000, immutable",
			"Content-Security-Policy": "sandbox; default-src 'none'; style-src 'unsafe-inline'",
		} {
			if res.Header.Get(field) != expected {
				t.Errorf("public branding response has unexpected %s", field)
			}
		}
	}
	assertAsset()
	checkError("missing branding asset", mutationRequest(t, anonymous, "missing branding asset", http.MethodGet, appearanceAssetsPath+"/00000000-0000-0000-0000-000000000000.svg", nil, "", "", 404), 404, "APPEARANCE_ASSET_NOT_FOUND")

	assertRuntime := func(title, logo, locale string, watermark any) {
		languages := mutationObject(t, mutationRequest(t, anonymous, "public locales", http.MethodGet, "i18n/locales", nil, "", "", 200), "data")
		if languages["defaultLocale"] != locale {
			t.Fatal("locale list did not follow the application default")
		}
		results["languages "+locale] = languages
		t.Helper()
		res, err := anonymous.client.Get(anonymous.url + "/main/")
		if err != nil {
			t.Fatal("browser runtime request failed")
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		match := runtimeConfig.FindSubmatch(body)
		var runtime record
		if err != nil || res.StatusCode != 200 || len(match) != 2 || json.Unmarshal(match[1], &runtime) != nil {
			t.Fatal("browser shell omitted its runtime configuration")
		}
		app := mutationObject(t, mutationObject(t, runtime, "config"), "app")
		i18n := mutationObject(t, mutationObject(t, runtime, "public"), "i18n")
		if app["title"] != title || mutationObject(t, app, "logo")["light"] != logo || app["watermark"] != watermark || i18n["defaultLocale"] != locale {
			t.Fatal("browser runtime did not project the effective branding and locale")
		}
	}
	assertRuntime("Fixture Appearance", "/fixture-logo.svg", "en-US", true)
	visitor := newTestApp(t, admin.url)
	for _, tc := range []struct {
		locale string
		status int
	}{{" zh-CN ", 200}, {"fr-FR", 200}, {" ", 400}} {
		step := "set locale " + tc.locale
		results[step] = mutationRequest(t, visitor, step, http.MethodPut, "i18n/locale", record{"locale": tc.locale}, "", "", tc.status)
	}
	patch := func(step string, input record) record {
		t.Helper()
		updated := mutationObject(t, mutationRequest(t, anonymous, step, http.MethodPatch, appearanceSettingsPath, input, "", manager, 200), "data")
		if updated["takesEffect"] != "now" {
			t.Fatalf("%s did not apply live", step)
		}
		results[step] = record{"takesEffect": updated["takesEffect"], "hint": mutationString(t, updated, "hint")}
		delete(updated, "takesEffect")
		delete(updated, "hint")
		if !reflect.DeepEqual(read(), updated) {
			t.Fatalf("%s response differs from a fresh read", step)
		}
		return updated
	}
	current := patch("save appearance", record{
		"revision": initialRevision, "title": "Parity Appearance", "logoLight": assetURL, "watermark": "", "defaultLocale": "zh-CN", "defaultColorScheme": "dark",
	})
	currentRevision := mutationString(t, current, "revision")
	assertNode(currentRevision)
	if initialRevision == currentRevision {
		t.Fatal("saving appearance did not advance the revision")
	}
	assertRuntime("Parity Appearance", assetURL, "zh-CN", "")
	changed := map[string]any{
		"client.app.title": "Parity Appearance", "client.app.logo.light": assetURL, "client.app.watermark": "",
		"i18n.defaultLocale": "zh-CN", "client.app.defaultColorScheme": "dark",
	}
	for _, entry := range current["items"].([]any) {
		item := entry.(record)
		path := mutationString(t, item, "path")
		if expected, ok := changed[path]; ok {
			if item["value"] != expected || item["source"] != "store" || item["status"] != "customized" || !reflect.DeepEqual(item["actions"], []any{"set", "reset"}) {
				t.Errorf("%s did not expose the stored value and reset action", path)
			}
			delete(changed, path)
		}
	}
	if len(changed) != 0 {
		t.Fatal("appearance readback omitted changed settings")
	}
	for _, invalid := range []struct {
		name, reason string
		input        record
		status       int
	}{
		{"unknown field", "INVALID_INPUT", record{"revision": currentRevision, "unrelated": true}, 400},
		{"unsupported locale", "CONFIG_LOCALE_UNSUPPORTED", record{"revision": currentRevision, "defaultLocale": "fr-FR"}, 400},
		{"invalid image URL", "CONFIG_INVALID", record{"revision": currentRevision, "logoLight": "relative.svg", "title": "Must not persist"}, 400},
		{"stale revision", "CONFIG_REVISION_CONFLICT", record{"revision": initialRevision, "title": "Stale Appearance"}, 409},
	} {
		problem := checkError(invalid.name, request(invalid.name, http.MethodPatch, appearanceSettingsPath, invalid.input, invalid.status), invalid.status, invalid.reason)
		if invalid.status == 409 && mutationObject(t, problem, "metadata")["current"] != currentRevision {
			t.Error("stale appearance write omitted the current revision")
		}
		if invalid.reason == "CONFIG_INVALID" {
			metadata := mutationObject(t, problem, "metadata")
			if metadata["hint"] != "Correct the listed paths and submit the changes again with dryRun first." {
				t.Error("invalid image URL omitted the configuration validation hint")
			}
			paths, _ := metadata["paths"].([]any)
			if len(paths) != 1 {
				t.Errorf("invalid image URL identified %d paths, want one", len(paths))
			} else {
				issue := paths[0].(record)
				if issue["path"] != "client.app.logo.light" || issue["reason"] != "invalid" {
					t.Error("invalid image URL did not identify the light logo setting")
				}
				const expected = "Use a root-relative path, HTTP(S) URL or inline image."
				message, _ := issue["message"].(string)
				if message != expected {
					// The reference masks configured secrets wherever they appear in diagnostics.
					parts := strings.Split(message, "[redacted]")
					for i := range parts {
						parts[i] = regexp.QuoteMeta(parts[i])
					}
					if len(parts) < 2 || !regexp.MustCompile("^"+strings.Join(parts, ".+")+"$").MatchString(expected) {
						t.Error("invalid image URL did not describe the accepted image URLs")
					}
					issue["message"] = expected
				}
			}
		}
		if !reflect.DeepEqual(read(), current) {
			t.Fatalf("%s changed appearance settings", invalid.name)
		}
	}
	if !reflect.DeepEqual(patch("reset absent field", record{"revision": initialRevision, "favicon": nil}), current) || results["reset absent field"]["hint"] != "Nothing changed." {
		t.Fatal("resetting an absent override changed state")
	}
	reset := patch("reset appearance", record{
		"revision": currentRevision, "title": nil, "logoLight": nil, "watermark": nil, "defaultLocale": nil, "defaultColorScheme": nil,
	})
	if mutationString(t, reset, "revision") == currentRevision {
		t.Fatal("resetting stored overrides did not advance the revision")
	}
	revokeKey(managerID)
	assertNode(mutationString(t, reset, "revision"))
	delete(reset, "revision")
	baseline := make(record, len(initial)-1)
	for name, value := range initial {
		if name != "revision" {
			baseline[name] = value
		}
	}
	if !reflect.DeepEqual(reset, baseline) {
		t.Fatal("cleanup did not restore the initial appearance values and actions")
	}
	assertRuntime("Fixture Appearance", "/fixture-logo.svg", "en-US", true)
	assertDisk(filename)
	assertAsset()
	for _, entry := range current["items"].([]any) {
		item := entry.(record)
		for key, value := range item {
			if text, ok := value.(string); ok && strings.Contains(text, assetURL) {
				item[key] = strings.ReplaceAll(text, assetURL, "<uploaded-asset>")
			}
		}
	}
	results["saved appearance"] = current
	results["reset appearance view"] = reset
	return results
}
