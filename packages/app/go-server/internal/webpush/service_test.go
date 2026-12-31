package webpush

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	_ "modernc.org/sqlite"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/notification"
	"nocobase.local/server/internal/stockdb"
	"nocobase.local/server/internal/stockpg"
)

func TestWebPushDeviceLifecycle(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "devices.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := stockdb.Install(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	testWebPushDeviceLifecycle(t, db)
	testLiveSettings(t, db)
}

func TestPostgresWebPushDeviceLifecycle(t *testing.T) {
	dsn := os.Getenv("NOCOBASE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set NOCOBASE_TEST_POSTGRES_DSN to a PostgreSQL database with permission to create a database")
	}
	options, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal("invalid PostgreSQL test DSN")
	}
	admin, err := pgx.ConnectConfig(t.Context(), options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close(context.Background()) })
	name := "nb_webpush_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	quoted := pgx.Identifier{name}.Sanitize()
	if _, err := admin.Exec(t.Context(), "CREATE DATABASE "+quoted); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(context.Background(), "DROP DATABASE "+quoted); err != nil {
			t.Error(err)
		}
	})
	manager, err := database.NewManager(config.Database{
		Dialect: "postgres", Database: name, Host: options.Host, Port: int(options.Port),
		Username: options.User, Password: options.Password, SSL: options.TLSConfig != nil,
	}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	db, err := manager.Open(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stockpg.Install(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	testWebPushDeviceLifecycle(t, db)
	testLiveSettings(t, db)
}

func TestOracleWebPushDeviceLifecycle(t *testing.T) {
	root := os.Getenv("NOCOBASE_TEST_NOTICES_ORACLE_ROOT")
	if root == "" {
		t.Skip("set NOCOBASE_TEST_NOTICES_ORACLE_ROOT to a dedicated stock Oracle application")
	}
	cfg, err := config.Load(config.Options{Root: root, BaseEnv: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	manager, err := database.NewManager(cfg.Database, cfg.Paths.Storage)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	db, err := manager.Open(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	testWebPushDeviceLifecycle(t, db)
	paths := []string{privateKeyPath, contactPath}
	original := make(map[string]config.StoreChange, len(paths))
	for _, path := range paths {
		var plain, sealed sql.NullString
		err := db.QueryRowContext(t.Context(), `SELECT "value", "sealed_value" FROM "config_entries" WHERE "path"=?`, path).Scan(&plain, &sealed)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			t.Fatal(err)
		}
		if plain.Valid {
			original[path] = config.StoreChange{Value: json.RawMessage(plain.String)}
		} else {
			original[path] = config.StoreChange{SealedValue: sealed.String}
		}
	}
	t.Cleanup(func() {
		ctx := context.Background()
		snapshot, err := config.LoadStore(ctx, db, paths)
		if err != nil {
			t.Error(err)
			return
		}
		if _, err := config.UpdateStoreEntries(ctx, db, paths, snapshot.Revision, "", func(config.StoreSnapshot) (map[string]config.StoreChange, error) {
			return original, nil
		}); err != nil {
			t.Error(err)
		}
	})
	testLiveSettings(t, db)
}

func testLiveSettings(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := t.Context()
	opts := config.Options{Root: t.TempDir(), BaseEnv: map[string]string{"SECRETS_KEYS": "1:" + base64URL.EncodeToString(bytes.Repeat([]byte{3}, 32))}}
	cfg, err := config.Load(opts)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := NewAppService(db, "/test", cfg)
	if err != nil {
		t.Fatal(err)
	}
	paths := []string{privateKeyPath, contactPath}
	snapshot, err := config.LoadStore(ctx, db, paths)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	encoded := base64URL.EncodeToString(key.Bytes())
	withoutKeys := cfg
	withoutKeys.SecretKeys = nil
	unsealed, err := NewAppService(db, "/test", withoutKeys)
	if err != nil {
		t.Fatal(err)
	}
	view, err := unsealed.RuntimeSettings(ctx, true, snapshot)
	if err != nil || view["settings"].([]map[string]any)[0]["editable"] != true {
		t.Fatal("authorized secret setting unavailable", err)
	}
	if change, err := unsealed.ApplyRuntimeSetting(privateKeyPath, encoded); err == nil || change.SealedValue != "" || change.Value != nil {
		t.Fatal("accepted an unsealed secret")
	}
	changes := map[string]config.StoreChange{}
	for path, value := range map[string]string{privateKeyPath: encoded, contactPath: "mailto:operator@example.test"} {
		change, err := svc.ApplyRuntimeSetting(path, value)
		if err != nil {
			t.Fatal(err)
		}
		changes[path] = change
	}
	prepare := func(config.StoreSnapshot) (map[string]config.StoreChange, error) { return changes, nil }
	written, err := config.UpdateStoreEntries(ctx, db, paths, snapshot.Revision, "", prepare)
	if err != nil {
		t.Fatal(err)
	}
	private := written.Entries[privateKeyPath]
	if !private.Sealed || private.Value != nil || written.Revision == snapshot.Revision {
		t.Fatalf("secret setting or revision invalid: %+v", private)
	}
	if _, err := config.UpdateStoreEntries(ctx, db, paths, snapshot.Revision, "", prepare); err == nil {
		t.Fatal("stale revision accepted")
	} else {
		var conflict *apierror.Error
		if !errors.As(err, &conflict) || conflict.HTTPStatus() != http.StatusConflict {
			t.Fatal(err)
		}
	}
	settings, err := svc.settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if settings.PrivateKey != encoded || settings.Contact != "mailto:operator@example.test" {
		t.Fatal("application did not read its updated settings")
	}
	group, err := svc.RuntimeSettings(ctx, true, written)
	if err != nil {
		t.Fatal(err)
	}
	fields := group["settings"].([]map[string]any)
	if fields[0]["value"] != true || fields[0]["source"] != "store" || fields[0]["generate"] != "p256PrivateKey" {
		t.Fatal("private key field did not return its redacted state")
	}
	opts.Env = map[string]string{"WEB_PUSH_CONTACT": "mailto:environment@example.test"}
	cfg, err = config.Load(opts)
	if err != nil {
		t.Fatal(err)
	}
	settings, err = SettingsFromConfig(ctx, db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if settings.PrivateKey != encoded || settings.Contact != "mailto:environment@example.test" {
		t.Fatal("environment precedence or sealed key lost")
	}
}

func testWebPushDeviceLifecycle(t *testing.T, db *sql.DB) {
	t.Helper()
	vapidPrivate, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	encodedKey := base64URL.EncodeToString(vapidPrivate.Bytes())
	receiver, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	auth := make([]byte, 16)
	if _, err := rand.Read(auth); err != nil {
		t.Fatal(err)
	}
	keyring := []config.SecretKey{{Version: 1, Key: base64URL.EncodeToString(bytes.Repeat([]byte{7}, 32))}}
	settings := Settings{PrivateKey: encodedKey, Contact: "mailto:ops@example.test", MaxDevices: 1}
	svc, err := NewService(db, "/test", keyring, func(context.Context) (Settings, error) { return settings, nil })
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	svc.RegisterAPI(mux, func(r *http.Request) (authorization.Principal, error) {
		return authorization.Principal{Type: authorization.UserPrincipal, ID: r.Header.Get("X-Test-User")}, nil
	}, nil, nil)
	const subscriptions = "/api/webPush/subscriptions"
	call := func(method, path, user, body string, want int) []byte {
		t.Helper()
		request := httptest.NewRequest(method, path, strings.NewReader(body))
		request.Header.Set("X-Test-User", user)
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, request)
		if response.Code != want {
			t.Fatalf("%s %s: got %d, want %d: %s", method, path, response.Code, want, response.Body.String())
		}
		if response.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("device response was cacheable")
		}
		return response.Body.Bytes()
	}
	call(http.MethodGet, "/api/webPush/key", "", "", http.StatusUnauthorized)
	publicKey := base64URL.EncodeToString(vapidPrivate.PublicKey().Bytes())
	if got := call(http.MethodGet, "/api/webPush/key", "owner", "", 200); !bytes.Contains(got, []byte(publicKey)) {
		t.Fatalf("unexpected public key response: %s", got)
	}
	input := func(endpoint, replaces string) string {
		return fmt.Sprintf(`{"name":"Browser","locale":"fr-FR"%s,"subscription":{"endpoint":%q,"keys":{"p256dh":%q,"auth":%q}}}`, replaces, endpoint, base64URL.EncodeToString(receiver.PublicKey().Bytes()), base64URL.EncodeToString(auth))
	}
	const endpoint = "https://fcm.googleapis.com/send/first"
	first := input(endpoint, "")
	call(http.MethodPost, subscriptions, "owner", input("https://127.0.0.1/private", ""), 400)
	decode := func(data []byte) device {
		t.Helper()
		var response struct{ Data device }
		if err := json.Unmarshal(data, &response); err != nil {
			t.Fatal(err)
		}
		if response.Data.ID == "" || bytes.Contains(data, []byte("endpoint")) || bytes.Contains(data, []byte("p256dh")) {
			t.Fatalf("invalid public device response: %s", data)
		}
		return response.Data
	}
	var subscribed string
	stopSubscribe, err := svc.AfterSubscribe("bind", func(ctx context.Context, userID, deviceID string) error {
		_, err := getDevice(ctx, db, userID, deviceID)
		subscribed = deviceID
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	registered := decode(call(http.MethodPost, subscriptions, "owner", first, 200))
	stopSubscribe()
	if subscribed != registered.ID {
		t.Fatal("subscription callback did not receive the saved device")
	}
	row, err := getDevice(t.Context(), db, "owner", registered.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(row.sealed, "nbs1.1.") || strings.Contains(row.sealed, endpoint) {
		t.Fatal("subscription was not sealed")
	}
	call(http.MethodPost, subscriptions, "other", first, 403)
	call(http.MethodPatch, subscriptions+"/"+registered.ID, "other", `{"enabled":false}`, 404)
	call(http.MethodPost, subscriptions, "owner", input("https://fcm.googleapis.com/send/over-limit", ""), 409)
	paused := decode(call(http.MethodPatch, subscriptions+"/"+registered.ID, "owner", `{"enabled":false}`, 200))
	if paused.Enabled {
		t.Fatal("paused device remained enabled")
	}
	replace := `,"replaces":"` + registered.ID + `"`
	renewed := decode(call(http.MethodPost, subscriptions, "owner", input("https://fcm.googleapis.com/send/renewed", replace), 200))
	if renewed.ID != registered.ID || renewed.Enabled {
		t.Fatalf("renewal changed identity or paused state: %+v", renewed)
	}
	call(http.MethodPatch, subscriptions+"/"+registered.ID, "owner", `{"enabled":true}`, 200)
	if targets, err := svc.ResolveUser(t.Context(), "owner"); err != nil || len(targets) != 1 {
		t.Fatalf("resolved %v: %v", targets, err)
	}

	requests := make(chan *http.Request, 2)
	var gatewayStatus atomic.Int32
	gatewayStatus.Store(http.StatusCreated)
	gateway := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			http.Error(w, "bad body", 400)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		requests <- r
		w.WriteHeader(int(gatewayStatus.Load()))
	}))
	defer gateway.Close()
	localTransport := gateway.Client().Transport.(*http.Transport).Clone()
	localTransport.TLSClientConfig.ServerName = "example.com"
	localTransport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, gateway.Listener.Addr().String())
	}
	svc.client = &http.Client{Transport: localTransport}
	defer svc.client.CloseIdleConnections()
	stopSend, err := svc.BeforeSend("subject", func(_ context.Context, userID, deviceID string, hookContext any) (map[string]any, bool, error) {
		if userID != "owner" || deviceID != registered.ID {
			return nil, false, errors.New("wrong hook recipient")
		}
		return map[string]any{"title": hookContext}, true, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	message := map[string]any{"to": []any{map[string]any{"id": registered.ID, "userId": "owner"}}, "title": "Original", "url": "/test/records", "dedupeKey": "stable", "ttl": 600, "urgency": "high", "beforeSend": map[string]any{"name": "subject", "context": "Delivery"}}
	recipients, err := svc.ValidateMessage(Type, nil, message)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Send(t.Context(), notification.Delivery{Message: message, Recipient: recipients[0]}); err != nil {
		t.Fatal(err)
	}
	request := <-requests
	if request.URL.Path != "/send/renewed" || request.Header.Get("TTL") != "600" || request.Header.Get("Urgency") != "high" || request.Header.Get("Content-Encoding") != "aes128gcm" {
		t.Fatalf("wrong push request: %s %v", request.URL, request.Header)
	}
	assertVAPID(t, request.Header.Get("Authorization"), vapidPrivate, settings.Contact)
	if payload := decryptPush(t, request, receiver, auth); payload.Title != "Delivery" || payload.URL != "/test/records" || payload.DedupeKey != "stable" {
		t.Fatalf("wrong payload: %+v", payload)
	}
	stopSend()
	var unavailable *notification.DeliveryError
	if err := svc.Send(t.Context(), notification.Delivery{Message: message, Recipient: recipients[0]}); !errors.As(err, &unavailable) || unavailable.Code != "PUSH_HOOK_UNAVAILABLE" {
		t.Fatalf("removed hook did not refuse delivery: %v", err)
	}
	call(http.MethodPost, subscriptions+"/"+registered.ID+"/test", "owner", "", 202)
	if payload := decryptPush(t, <-requests, receiver, auth); payload.Title != "Notification de test" {
		t.Fatalf("wrong localized test notification: %+v", payload)
	}
	call(http.MethodPost, subscriptions+"/"+registered.ID+"/test", "owner", "", 429)
	call(http.MethodDelete, subscriptions+"/"+registered.ID, "owner", "", 204)
	registered = decode(call(http.MethodPost, subscriptions, "owner", first, 200))
	gatewayStatus.Store(http.StatusGone)
	var expired *notification.DeliveryError
	if err := svc.Send(t.Context(), notification.Delivery{Message: map[string]any{"title": "Expired"}, Recipient: map[string]any{"id": registered.ID, "userId": "owner"}}); !errors.As(err, &expired) || expired.Code != "PUSH_SUBSCRIPTION_EXPIRED" {
		t.Fatalf("expired subscription: %v", err)
	}
	if got := call(http.MethodGet, subscriptions, "owner", "", 200); !bytes.Contains(got, []byte(`"data":[]`)) {
		t.Fatalf("deleted device persisted: %s", got)
	}
}

func assertVAPID(t *testing.T, header string, private *ecdh.PrivateKey, subject string) {
	t.Helper()
	token, public, ok := strings.Cut(strings.TrimPrefix(header, "vapid t="), ", k=")
	parts := strings.Split(token, ".")
	if !ok || len(parts) != 3 || public != base64URL.EncodeToString(private.PublicKey().Bytes()) {
		t.Fatal("malformed VAPID authorization")
	}
	claims, err := base64URL.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var values map[string]any
	if err := json.Unmarshal(claims, &values); err != nil || values["aud"] != "https://fcm.googleapis.com" || values["sub"] != subject {
		t.Fatalf("bad VAPID claims: %s (%v)", claims, err)
	}
	key, err := vapidKey(base64URL.EncodeToString(private.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	signature, err := base64URL.DecodeString(parts[2])
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256([]byte(strings.Join(parts[:2], ".")))
	if len(signature) != 64 || !ecdsa.Verify(&key.private.PublicKey, hash[:], new(big.Int).SetBytes(signature[:32]), new(big.Int).SetBytes(signature[32:])) {
		t.Fatal("invalid VAPID signature")
	}
}

func decryptPush(t *testing.T, req *http.Request, receiver *ecdh.PrivateKey, auth []byte) pushPayload {
	t.Helper()
	body, err := io.ReadAll(req.Body)
	if err != nil || len(body) < 104 || body[20] != 65 {
		t.Fatalf("invalid encrypted push body: %v", err)
	}
	sender, err := receiver.Curve().NewPublicKey(body[21:86])
	if err != nil {
		t.Fatal(err)
	}
	shared, err := receiver.ECDH(sender)
	if err != nil {
		t.Fatal(err)
	}
	derive := func(secret, salt []byte, info string, size int) []byte {
		t.Helper()
		key, err := hkdf.Key(sha256.New, secret, salt, info, size)
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	ikm := derive(shared, auth, "WebPush: info\x00"+string(receiver.PublicKey().Bytes())+string(sender.Bytes()), 32)
	block, err := aes.NewCipher(derive(ikm, body[:16], "Content-Encoding: aes128gcm\x00", 16))
	if err != nil {
		t.Fatal(err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	decrypted, err := aead.Open(nil, derive(ikm, body[:16], "Content-Encoding: nonce\x00", 12), body[86:], nil)
	if err != nil || len(decrypted) == 0 || decrypted[len(decrypted)-1] != 2 {
		t.Fatalf("invalid plaintext: %v", err)
	}
	var payload pushPayload
	if err := json.Unmarshal(decrypted[:len(decrypted)-1], &payload); err != nil {
		t.Fatal(err)
	}
	return payload
}
