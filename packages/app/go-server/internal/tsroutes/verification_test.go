package tsroutes

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/caching"
	"nocobase.local/server/internal/collection"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/migration"
	"nocobase.local/server/internal/moe"
	"nocobase.local/server/internal/notification"
	"nocobase.local/server/internal/notifyproviders"
	"nocobase.local/server/internal/stockpg"
	"nocobase.local/server/internal/verification"
)

type offlineSMS struct {
	*notifyproviders.Transport
	messages []notification.Delivery
}

func (o *offlineSMS) Send(_ context.Context, d notification.Delivery) error {
	o.messages = append(o.messages, d)
	return nil
}

func TestPostgresVerifiedSMSRecipients(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	db, _ := providerPostgres(t)
	_, err := stockpg.Install(ctx, db)
	check(err)
	runner, err := migration.New(db, migration.Options{Migrations: verification.Migrations(), OnChecksumMismatch: migration.Error})
	check(err)
	_, err = runner.Latest(ctx)
	check(err)
	catalog, err := collection.LoadDialect(ctx, db, "postgres", "")
	check(err)
	const user, phone = "recipient", "+12025550117"
	_, err = db.ExecContext(ctx, `INSERT INTO "user" (id,name,email,created_at,updated_at) VALUES (?,?,?,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, user, user, "recipient@example.test")
	check(err)
	cache, err := caching.New(nil)
	check(err)
	defer cache.Close()
	keys := []config.SecretKey{{Version: 4, Key: strings.Repeat("c", 64)}}
	transport := &offlineSMS{Transport: notifyproviders.New()}
	registry := notification.NewRegistry()
	check(registry.RegisterKind(notification.Kind{ID: "parcel", Category: "Orders", CategoryKey: "orders", Name: "Arrival", Channels: map[string]string{"sms": "required"}}))
	templates := map[string]any{"otp": map[string]any{"templateId": "local-otp"}, "notification": map[string]any{"templateId": "local-notice"}}
	channel := notification.Channel{Type: "sms", Enabled: true, Config: map[string]any{"templates": templates, "service": "aliyun", "signName": "Offline", "aliyun": map[string]any{"accessKeyId": "offline", "accessKeySecret": "offline"}}}
	notices := notification.New(db, registry, nil, notification.Options{SecretKeys: keys, ProviderTransport: transport, Channels: map[string]notification.Channel{"text": channel}})
	access := verification.Access{Principal: func(*http.Request) (authorization.Principal, error) {
		return authorization.Principal{ID: user, Type: authorization.UserPrincipal}, nil
	}}
	binding, err := verification.NewBinding(access, keys, cache, notices, slog.New(slog.NewTextHandler(io.Discard, nil)))
	check(err)
	mux := http.NewServeMux()
	install := func(options Options) *Prepared {
		t.Helper()
		options.Compiler = moe.Compiler{}
		options.Notifications = notices
		p, err := Prepare(ctx, options)
		check(err)
		check(p.Boot(ctx))
		t.Cleanup(func() { check(p.Shutdown(context.Background())) })
		check(p.Register(mux, nil))
		check(p.Start(ctx))
		check(p.Ready(ctx))
		return p
	}
	providers := install(Options{Entry: "../../../../plugins/app-plugin-notification-providers/server/index.ts"})
	for _, tc := range []struct {
		directory, template bool
		issues              int
	}{{false, true, 1}, {true, false, 1}, {true, true, 0}} {
		names := map[string]bool{}
		if tc.template {
			names["notification"] = true
		}
		issues, err := providers.services.DiagnoseSMS(ctx, tc.directory, names)
		check(err)
		if len(issues) != tc.issues || len(issues) > 0 && !issues[0].BlocksTest {
			t.Fatal("SMS test availability ignored directory or template")
		}
	}
	options := Options{Entry: "../../../../plugins/app-plugin-verification/server/index.ts", Verification: binding, VerificationCatalog: catalog, Config: map[string]any{"verification": map[string]any{"bindPhone": map[string]string{"channel": "text", "template": "otp"}}}, AuthenticateUser: func(*http.Request) (string, error) { return user, nil }}
	verifier := install(options)
	request := func(method, path string, input map[string]string, status int) string {
		t.Helper()
		data, err := json.Marshal(input)
		check(err)
		req := httptest.NewRequest(method, "/api/verification/"+path, bytes.NewReader(data))
		req.Header.Set("Content-Type", "application/json")
		resp := httptest.NewRecorder()
		mux.ServeHTTP(resp, req)
		if resp.Code != status || resp.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %s: status %d, want %d and no-store", method, path, resp.Code, status)
		}
		return resp.Body.String()
	}
	send := map[string]string{"scene": "bindPhone", "phone": phone}
	timing := request("POST", "codes/send", send, 200)
	if len(transport.messages) != 1 {
		t.Fatal("expected exactly one offline OTP delivery")
	}
	first := transport.messages[0]
	params, _ := first.Message["params"].(map[string]any)
	otp, _ := params["code"].(string)
	if len(otp) != 6 || first.Message["template"] != "otp" || first.Message["to"] != phone || strings.Contains(timing, phone) {
		t.Fatal("invalid OTP delivery or unsafe response")
	}
	request("POST", "codes/send", send, 429)
	bound := request("PUT", "me/phone", map[string]string{"phone": phone, "code": otp}, 200)
	if !strings.Contains(bound, "••••0117") || strings.Contains(bound, phone) {
		t.Fatal("expected masked phone")
	}
	request("PUT", "me/phone", map[string]string{"phone": phone, "code": otp}, 403)
	ids := make([]string, 501)
	for i := range ids {
		ids[i] = fmt.Sprintf("unknown-%d", i)
	}
	ids[500] = user
	rows, err := verifier.services.smsRecipients(ctx, ids, map[string]bool{"notification": true})
	check(err)
	if len(rows) != 1 || len(rows[user]) != 1 {
		t.Fatal("verified recipient lost at batch boundary")
	}
	plan := func() *notification.RecipientPlan {
		t.Helper()
		p, _, err := notices.PlanRecipientNotify(ctx, "parcel", `{"kind":"parcel","to":["recipient","other"],"source":{"type":"order"}}`, []string{user, "other"}, nil)
		check(err)
		return p
	}
	delete(templates, "notification")
	if groups, _ := plan().RenderOptions(); len(groups) != 0 {
		t.Fatal("OTP-only channel selected a recipient")
	}
	templates["notification"] = map[string]any{"templateId": "local-notice"}
	result, err := notices.DispatchRecipientNotify(ctx, plan(), []notification.RenderedNotification{{Title: "Arrival", Body: " "}})
	check(err)
	if len(result.Skipped) != 1 || result.Skipped[0].UserID != "other" || result.Skipped[0].Reason != "no_recipient" || len(transport.messages) != 2 {
		t.Fatal("misrouted user notification")
	}
	notice := transport.messages[1]
	recipient, _ := notice.Recipient.(map[string]any)
	fields, _ := notice.Message["params"].(map[string]any)
	if recipient["phone"] != phone || notice.Message["template"] != "notification" || fields["body"] != "Arrival" {
		t.Fatal("incorrect SMS recipient, template or fallback text")
	}
	check(verifier.Shutdown(ctx))
	if groups, _ := plan().RenderOptions(); len(groups) != 0 {
		t.Fatal("directory still available after shutdown")
	}
}
