package notifyproviders

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"net/textproto"
	"strings"
	"testing"
	"time"

	"nocobase.local/server/internal/notification"
)

func TestEmailThroughNamedMailer(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	received := make(chan smtpResult, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			received <- smtpResult{err: err}
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
		received <- receiveMail(conn)
	}()
	transport := New(func(_ context.Context, name string) (map[string]any, error) {
		if name != "ops" {
			return nil, errors.New("unexpected mailer name")
		}
		return map[string]any{"provider": "smtp", "host": "127.0.0.1", "port": listener.Addr().(*net.TCPAddr).Port, "from": "Ops <sender@example.com>", "replyTo": "reply@example.com"}, nil
	})
	message := transport.Compose("email", map[string]any{"title": "通知", "body": ".Plain part", "html": "<p>HTML part</p>"}, "Alice <alice@example.com>")
	message["to"] = []string{text(message["to"]), "bob@example.com"}
	channel := notification.Channel{Type: "email", Config: map[string]any{"mailer": "ops"}}
	recipients, err := transport.ValidateMessage(channel.Type, channel.Config, message)
	if err != nil || len(recipients) != 2 {
		t.Fatalf("recipients=%v error=%v", recipients, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := transport.Send(ctx, notification.Delivery{Channel: channel, Message: message, Recipient: recipients[0]}); err != nil {
		t.Fatal(err)
	}
	result := <-received
	if result.err != nil {
		t.Fatal(result.err)
	}
	if result.from != "MAIL FROM:<sender@example.com>" || result.to != "RCPT TO:<alice@example.com>" {
		t.Fatalf("incorrect envelope: %q %q", result.from, result.to)
	}
	parsed, err := mail.ReadMessage(strings.NewReader(result.data))
	if err != nil {
		t.Fatal(err)
	}
	subject, err := new(mime.WordDecoder).DecodeHeader(parsed.Header.Get("Subject"))
	if err != nil || subject != "通知" || !strings.Contains(parsed.Header.Get("Reply-To"), "reply@example.com") {
		t.Fatalf("incorrect headers: %v", parsed.Header)
	}
	mediaType, params, err := mime.ParseMediaType(parsed.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/alternative" {
		t.Fatalf("incorrect MIME type: %s, %v", mediaType, err)
	}
	parts := multipart.NewReader(parsed.Body, params["boundary"])
	for _, expected := range []string{".Plain part", "<p>HTML part</p>"} {
		part, err := parts.NextPart()
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(part)
		if err != nil || string(body) != expected {
			t.Fatalf("MIME part=%q error=%v", body, err)
		}
	}
}

type smtpResult struct {
	from, to, data string
	err            error
}

func receiveMail(conn net.Conn) smtpResult {
	wire := textproto.NewReader(bufio.NewReader(conn))
	send := func(line string) error { _, err := fmt.Fprint(conn, line+"\r\n"); return err }
	result := smtpResult{}
	if result.err = send("220 localhost SMTP"); result.err != nil {
		return result
	}
	for {
		command, err := wire.ReadLine()
		if err != nil {
			result.err = err
			return result
		}
		switch {
		case strings.HasPrefix(command, "EHLO "):
			err = send("250 localhost")
		case strings.HasPrefix(command, "MAIL FROM:"):
			result.from, err = command, send("250 OK")
		case strings.HasPrefix(command, "RCPT TO:"):
			result.to, err = command, send("250 OK")
		case command == "DATA":
			if result.err = send("354 End with a dot"); result.err != nil {
				return result
			}
			data, err := wire.ReadDotBytes()
			if err != nil {
				result.err = err
				return result
			}
			result.data, result.err = string(data), send("250 accepted")
			return result
		default:
			err = fmt.Errorf("unexpected SMTP command %q", command)
		}
		if err != nil {
			result.err = err
			return result
		}
	}
}

func TestOfficialProviderRequestsOverLoopback(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			t.Errorf("wrong method: %s", req.Method)
		}
		var result string
		switch req.Host {
		case "api.resend.com":
			var payload map[string]any
			if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
				t.Error(err)
			}
			if req.Header.Get("Authorization") != "Bearer mail-key" || req.Header.Get("Idempotency-Key") != "delivery-fixed" || payload["reply_to"] != "reply@example.com" || payload["text"] != nil {
				t.Errorf("incorrect Resend request: %v", payload)
			}
			result = `{"id":"mail-id"}`
		case "open.larksuite.com":
			var payload map[string]any
			if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
				t.Error(err)
			}
			if req.URL.Path != "/open-apis/bot/v2/hook/token" || req.Header.Get("X-Nocobase-Delivery-Id") != "delivery-fixed" || payload["timestamp"] != "1700000000" || payload["msg_type"] != "interactive" || payload["sign"] == "" {
				t.Errorf("incorrect Feishu payload: %v", payload)
			}
			result = `{"code":0}`
		case "oapi.dingtalk.com":
			query := req.URL.Query()
			if query.Get("access_token") != "private-token" || query.Get("timestamp") != "1700000000000" || query.Get("sign") == "" {
				t.Error("DingTalk request lost the token or signing parameters")
			}
			result = `{"errcode":0}`
		case "qyapi.weixin.qq.com":
			if req.URL.Query().Get("key") != "private-token" {
				t.Error("WeCom request lost the key")
			}
			out.Header().Set("Location", "https://external.invalid/leaked")
			out.WriteHeader(http.StatusFound)
		case aliyunEndpoint:
			if err := req.ParseForm(); err != nil {
				t.Error(err)
			}
			if req.Form.Get("PhoneNumbers") != "13800138000" || req.Form.Get("Signature") == "" || req.Form.Get("TemplateParam") != `{"1":"1234"}` {
				t.Errorf("incorrect Aliyun form: %v", req.Form)
			}
			result = `{"Code":"OK","BizId":"sms-id"}`
		case tencentEndpoint:
			var payload map[string]any
			if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
				t.Error(err)
			}
			if req.Header.Get("X-Tc-Region") != tencentRegion || !strings.HasPrefix(req.Header.Get("Authorization"), "TC3-HMAC-SHA256 Credential=tencent-id/") || payload["SmsSdkAppId"] != "200" {
				t.Errorf("incorrect Tencent request: %v", payload)
			}
			result = `{"Response":{"Error":{"Code":"AuthFailure.SignatureFailure","Message":"echoed secret"}}}`
		default:
			t.Errorf("unexpected host %s", req.Host)
		}
		_, _ = io.WriteString(out, result)
	}))
	defer server.Close()
	transport := New()
	transport.now = func() time.Time { return time.Unix(1700000000, 0) }
	testTransport := server.Client().Transport.(*http.Transport).Clone()
	testTransport.TLSClientConfig.ServerName = "example.com"
	testTransport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
	}
	defer testTransport.CloseIdleConnections()
	transport.httpClient.Transport = testTransport
	smsConfig := func(service string, options map[string]any) map[string]any {
		return map[string]any{"service": service, "signName": "Application", "templates": map[string]any{"code": map[string]any{"templateId": "template", "params": map[string]any{"1": "otp"}}}, service: options}
	}
	im := map[string]any{"text": "Body", "format": "markdown", "target": map[string]any{"type": "url", "url": "https://application.example.com/path"}}
	sms := map[string]any{"to": "+8613800138000", "template": "code", "params": map[string]any{"otp": "1234"}}
	tests := []struct {
		kind            string
		config, message map[string]any
		errorCode       string
	}{
		{"resend", map[string]any{"apiKey": "mail-key", "from": "sender@example.com", "replyTo": "reply@example.com"}, map[string]any{"to": "recipient@example.com", "subject": "Subject", "html": "<p>Body</p>"}, ""},
		{"feishu-webhook", map[string]any{"webhookUrl": "https://open.larksuite.com/open-apis/bot/v2/hook/token", "secret": "feishu-secret"}, im, ""},
		{"dingtalk-webhook", map[string]any{"webhookUrl": "https://oapi.dingtalk.com/robot/send?access_token=private-token", "secret": "dingtalk-secret"}, im, ""},
		{"wecom-webhook", map[string]any{"webhookUrl": "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=private-token"}, im, "302"},
		{"sms", smsConfig("aliyun", map[string]any{"accessKeyId": "aliyun-id", "accessKeySecret": "aliyun-secret"}), sms, ""},
		{"sms", smsConfig("tencent", map[string]any{"secretId": "tencent-id", "secretKey": "tencent-secret", "sdkAppId": 200}), sms, "SMS_AUTH_FAILED"},
	}
	for i, test := range tests {
		t.Run(fmt.Sprintf("%s-%d", test.kind, i), func(t *testing.T) {
			recipients, err := transport.ValidateMessage(test.kind, test.config, test.message)
			if err != nil {
				t.Fatal(err)
			}
			channel := notification.Channel{Type: test.kind, Config: test.config}
			err = transport.Send(context.Background(), notification.Delivery{ID: "delivery-fixed", Channel: channel, Message: test.message, Recipient: recipients[0]})
			if test.errorCode == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else {
				var deliveryErr *notification.DeliveryError
				if !errors.As(err, &deliveryErr) || deliveryErr.Code != test.errorCode || strings.Contains(err.Error(), "echoed secret") {
					t.Fatalf("unexpected provider error: %#v", err)
				}
			}
		})
	}
}

func TestWebhookValidationAndSecretMasking(t *testing.T) {
	transport := New()
	for _, invalid := range []string{"https://open.feishu.cn.attacker.invalid/token", "http://open.feishu.cn/token", "https://secret@open.feishu.cn/token", "https://open.feishu.cn:444/token", "https://open.feishu.cn/token#credential"} {
		if err := transport.ValidateConfig("feishu-webhook", map[string]any{"webhookUrl": invalid}); err == nil || strings.Contains(err.Error(), invalid) {
			t.Fatalf("unsafe validation result: %v", err)
		}
	}
	config := map[string]any{"webhookUrl": "https://open.feishu.cn/hook/webhook-private", "secret": "signing-private", "auth": map[string]any{"pass": "password-private"}, "tencent.secretKey": "tencent-private"}
	inputs := []any{transport.MaskConfig("feishu-webhook", config)}
	projected := transport.SummaryInput("feishu-webhook", config)
	if projected["webhookUrl"] != "https://open.feishu.cn" || projected["secret"] != "set" {
		t.Fatal("webhook summary lost its origin or credential presence")
	}
	config["apiKey"] = "api-private"
	config["service"] = "tencent"
	config["tencent"] = map[string]any{"secretId": "private-id", "secretKey": "private-key", "sdkAppId": 200}
	config["templates"] = map[string]any{"notification": map[string]any{"templateId": "private-template"}}
	for _, kind := range []string{"feishu-webhook", "smtp", "resend", "sms"} {
		inputs = append(inputs, transport.SummaryInput(kind, config))
	}
	data, err := json.Marshal(inputs)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "private") || text(config["secret"]) != "signing-private" {
		t.Fatal("credentials exposed or source config changed")
	}
}
