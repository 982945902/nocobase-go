package parity

import (
	"crypto/ecdh"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"io"
	"os"
	"strings"
	"testing"

	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/secrets"
	"nocobase.local/server/internal/webpush"
)

func TestPostgresWebPushMutationParity(t *testing.T) {
	upstream, packaged := os.Getenv("NB_EXTENSION_PG_REFERENCE_DIST"), os.Getenv("NB_EXTENSION_PG_DIST")
	if upstream == "" || packaged == "" || os.Getenv("NB_DATABASE_TEST_PG_HOST") == "" {
		t.Skip("requires stock applications and isolated PostgreSQL")
	}
	requirePairedPlugin(t, upstream, packaged, webpush.PackageName)
	key, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var seal [32]byte
	if _, err := rand.Read(seal[:]); err != nil {
		t.Fatal(err)
	}
	sealingKey := hex.EncodeToString(seal[:])
	box, err := secrets.New([]config.SecretKey{{Version: 7, Key: sealingKey}}, "web-push/subscription")
	if err != nil {
		t.Fatal("cannot initialize the test keyring")
	}
	settings := record{"push": record{"privateKey": hex.EncodeToString(key.Bytes()), "contact": "mailto:offline@example.test", "maxDevices": 1}}
	original, native, password, databases := postgresMutationPairWithConfig(t, settings, "7:"+sealingKey)
	var worker string
	for i, app := range []testApp{original, native} {
		t.Run([]string{"original", "go"}[i], func(t *testing.T) {
			res, err := app.client.Get(app.url + "/main/push-worker.js")
			if err != nil {
				t.Fatal("cannot fetch worker")
			}
			body, err := io.ReadAll(res.Body)
			res.Body.Close()
			if err != nil || res.StatusCode != 200 || res.Header.Get("Cache-Control") != "no-cache" || !strings.Contains(string(body), `"api":"/main/api"`) {
				t.Fatal("worker not mounted under public base path")
			}
			if i == 0 {
				worker = string(body)
			} else if string(body) != worker {
				t.Fatal("worker differs from original")
			}
			const path = "webPush/subscriptions"
			res, err = app.client.Get(app.url + "/main/api/" + path)
			if err != nil {
				t.Fatal("cannot inspect anonymous device request")
			}
			res.Body.Close()
			if res.StatusCode != 401 || res.Header.Get("Cache-Control") != "no-store" {
				t.Fatal("anonymous subscription response must be uncached and unauthorized")
			}
			user := mutationString(t, mutationObject(t, app.post(t, "auth/sign-in/username", record{"username": "parityroot", "password": password}, "", 200), "user"), "id")
			read := mutationRequest(t, app, "push key", "GET", "webPush/key", nil, "", "", 200)
			if mutationObject(t, read, "data")["publicKey"] != base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes()) {
				t.Fatal("public push key mismatch")
			}
			call := func(step, method, suffix string, body record, status int) record {
				t.Helper()
				return mutationRequest(t, app, step, method, path+suffix, body, "", "", status)
			}
			assertReason := func(body record, reason string) {
				t.Helper()
				if mutationObject(t, body, "error")["reason"] != reason {
					t.Fatalf("expected %s", reason)
				}
			}
			const endpoint = "https://fcm.googleapis.com/fcm/send/offline-"
			sub := record{"endpoint": "https://example.test/forbidden", "keys": record{"p256dh": strings.Repeat("a", 87), "auth": strings.Repeat("b", 22)}}
			input := record{"name": "Browser", "locale": "de-DE", "subscription": sub}
			assertReason(call("unsupported endpoint", "POST", "", input, 400), "PUSH_ENDPOINT")
			sub["endpoint"] = endpoint + "one"
			device := mutationObject(t, call("save", "POST", "", input, 200), "data")
			id := mutationString(t, device, "id")
			if len(device) != 6 || device["enabled"] != true || device["name"] != "Browser" {
				t.Fatal("unexpected public device projection")
			}
			db, err := sql.Open("pgx", databases[i].String())
			if err != nil {
				t.Fatal("cannot open test database")
			}
			defer db.Close()
			var sealed string
			if err := db.QueryRowContext(t.Context(), `SELECT subscription_sealed FROM web_push_subscriptions WHERE id=$1 AND user_id=$2`, id, user).Scan(&sealed); err != nil || strings.Contains(sealed, endpoint) {
				t.Fatal("missing or unsealed subscription")
			}
			plain, err := box.Open(sealed, id, user)
			if err != nil || !strings.Contains(plain, endpoint+"one") || !strings.Contains(plain, base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes())) {
				t.Fatal("subscription is not interoperable with the application keyring")
			}
			if _, err := box.Open(sealed, id, "another"); err == nil {
				t.Fatal("subscription not bound to owner")
			}
			sub["endpoint"] = endpoint + "two"
			assertReason(call("device limit", "POST", "", input, 409), "PUSH_DEVICE_LIMIT_REACHED")
			paused := mutationObject(t, call("pause", "PATCH", "/"+id, record{"enabled": false}, 200), "data")
			if paused["enabled"] != false || paused["id"] != id || len(paused) != 6 {
				t.Fatal("incorrect device after pause")
			}
			input["replaces"], input["name"] = id, "Ignored"
			renewed := mutationObject(t, call("replace", "POST", "", input, 200), "data")
			if renewed["id"] != id || renewed["enabled"] != false || renewed["name"] != "Browser" {
				t.Fatal("replacement changed identity, name or pause state")
			}
			delete(input, "replaces")
			input["name"] = "Renamed"
			renewed = mutationObject(t, call("renew", "POST", "", input, 200), "data")
			if renewed["id"] != id || renewed["enabled"] != false || renewed["name"] != "Renamed" {
				t.Fatal("renewal did not preserve device state")
			}
			list, ok := call("list", "GET", "", nil, 200)["data"].([]any)
			if !ok || len(list) != 1 || list[0].(record)["id"] != id || len(list[0].(record)) != 6 {
				t.Fatal("incorrect device list")
			}
			call("delete", "DELETE", "/"+id, nil, 204)
			assertReason(call("deleted", "DELETE", "/"+id, nil, 404), "PUSH_MISSING")
			assertReason(call("missing device test", "POST", "/"+id+"/test", nil, 404), "PUSH_MISSING")
		})
	}
}
