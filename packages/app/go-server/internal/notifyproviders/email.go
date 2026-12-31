package notifyproviders

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"nocobase.local/server/internal/notification"
)

// Only one mailbox may enter an envelope or appear in a message header.
var bareMailbox = regexp.MustCompile(`^[^\s@<>,;:"()[\]\\]+@[^\s@<>,;:"()[\]\\]+$`)
var namedMailbox = regexp.MustCompile(`^(?:"(?:[^"\\\r\n]|\\[^\r\n])*"|[^",;:@<>()[\]\\\r\n]*)\s*<([^<>]+)>$`)

func parseMailbox(value string) (*mail.Address, bool) {
	if len(value) > 320 || strings.TrimSpace(value) != value || strings.ContainsAny(value, "\r\n\x00") {
		return nil, false
	}
	mailbox := value
	if named := namedMailbox.FindStringSubmatch(value); named != nil {
		mailbox = named[1]
	}
	if !bareMailbox.MatchString(mailbox) {
		return nil, false
	}
	parsed, err := mail.ParseAddress(value)
	return parsed, err == nil
}

func validateEmail(message map[string]any) error {
	if !onlyKeys(message, "to", "subject", "text", "html", "from", "replyTo", "actionUrl") {
		return errInvalidMessage
	}
	if !requiredText(message["subject"]) || strings.ContainsAny(text(message["subject"]), "\r\n\x00") ||
		(!requiredText(message["text"]) && !requiredText(message["html"])) {
		return errors.New("Email subject and text or HTML are required.")
	}
	for _, key := range []string{"text", "html"} {
		if value, exists := message[key]; exists {
			if _, ok := value.(string); !ok {
				return errors.New("Email text and HTML must be strings.")
			}
		}
	}
	for _, key := range []string{"from", "replyTo"} {
		if value, exists := message[key]; exists {
			if _, ok := parseMailbox(text(value)); !ok {
				return fmt.Errorf("Email %s must be an email address.", key)
			}
		}
	}
	return nil
}

func (t *Transport) sendEmail(ctx context.Context, channelType string, config map[string]any, delivery notification.Delivery) error {
	message := delivery.Message
	if err := validateEmail(message); err != nil {
		return failure("EMAIL_CONTENT_INVALID", "content", err.Error(), false, false)
	}
	recipient := recipientValue(delivery.Recipient, "address")
	to, ok := parseMailbox(recipient)
	if !ok {
		return failure("EMAIL_RECIPIENT_INVALID", "recipient", "Email recipient must be an email address.", false, false)
	}
	from := fallback(message["from"], text(config["from"]))
	replyTo := fallback(message["replyTo"], text(config["replyTo"]))
	if channelType == "resend" {
		return t.sendResend(ctx, config, delivery, recipient, from, replyTo)
	}
	return t.sendSMTP(ctx, config, message, to, from, replyTo)
}

func (t *Transport) sendResend(ctx context.Context, config map[string]any, delivery notification.Delivery, recipient, from, replyTo string) error {
	message := delivery.Message
	body := map[string]any{"from": from, "to": []string{recipient}, "subject": text(message["subject"])}
	if html, exists := message["html"]; exists {
		body["html"] = html
	}
	if text(message["text"]) != "" || body["html"] == nil {
		body["text"] = text(message["text"])
	}
	if replyTo != "" {
		body["reply_to"] = replyTo
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return failure("EMAIL_CONTENT_INVALID", "content", "Email message could not be encoded.", false, false)
	}
	headers := http.Header{"Authorization": {"Bearer " + text(config["apiKey"])}, "User-Agent": {"nocobase-go"}}
	if key := delivery.IdempotencyKey; key != "" {
		headers.Set("Idempotency-Key", key)
	} else if delivery.ID != "" {
		headers.Set("Idempotency-Key", delivery.ID)
	}
	result, err := t.post(ctx, "https://api.resend.com/emails", "application/json", encoded, headers)
	if err != nil {
		return err
	}
	if result.status >= 200 && result.status < 300 {
		if result.body == nil {
			return failure("INVALID_PROVIDER_RESPONSE", "network", "Resend returned an invalid response.", false, true)
		}
		return nil
	}
	code, category, retryable := resendRefusal(result.status, text(result.body["name"]))
	return failure(code, category, "Resend request failed.", retryable, false)
}

func resendRefusal(status int, code string) (string, string, bool) {
	switch code {
	case "missing_api_key", "restricted_api_key", "invalid_api_key", "invalid_access", "security_error":
		return code, "authentication", false
	case "invalid_from_address", "invalid_region":
		return code, "configuration", false
	case "rate_limit_exceeded":
		return code, "rate_limit", true
	case "monthly_quota_exceeded", "daily_quota_exceeded":
		return code, "rate_limit", false
	case "internal_server_error":
		return code, "provider", true
	case "invalid_idempotent_request":
		return code, "content", false
	case "concurrent_idempotent_requests":
		return code, "provider", true
	}
	return "HTTP_" + strconv.Itoa(status), httpCategory(status), status == 429 || status >= 500
}

func (t *Transport) sendSMTP(ctx context.Context, config, message map[string]any, to *mail.Address, from, replyTo string) error {
	var sender, reply *mail.Address
	for _, header := range []struct {
		value   string
		address **mail.Address
	}{{from, &sender}, {replyTo, &reply}} {
		if header.value == "" {
			continue
		}
		var ok bool
		*header.address, ok = parseMailbox(header.value)
		if !ok {
			return failure("EMAIL_ADDRESS_INVALID", "configuration", "Email sender or reply address is invalid.", false, false)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	host := smtpHost(config)
	address := net.JoinHostPort(host, strconv.Itoa(integer(config["port"])))
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	tlsConfig := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
	var conn net.Conn
	var err error
	if config["secure"] == true {
		conn, err = (&tls.Dialer{NetDialer: dialer, Config: tlsConfig}).DialContext(ctx, "tcp", address)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", address)
	}
	if err != nil {
		return smtpFailure(ctx, err, "network", false)
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		return smtpFailure(ctx, err, "network", false)
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	client, err := smtp.NewClient(conn, host)
	if err != nil {
		return smtpFailure(ctx, err, "network", false)
	}
	defer client.Close()
	if config["secure"] != true {
		if ok, _ := client.Extension("STARTTLS"); ok {
			if err := client.StartTLS(tlsConfig); err != nil {
				return smtpFailure(ctx, err, "network", false)
			}
		}
	}
	if auth := object(config["auth"]); auth != nil {
		if _, ok := client.TLSConnectionState(); !ok {
			return failure("SMTP_TLS_REQUIRED", "configuration", "SMTP authentication requires a TLS connection.", false, false)
		}
		advertised, mechanisms := client.Extension("AUTH")
		if !advertised {
			return failure("SMTP_AUTH_UNAVAILABLE", "authentication", "SMTP server does not advertise authentication.", false, false)
		}
		user, pass := text(auth["user"]), text(auth["pass"])
		var mechanism smtp.Auth
		for _, name := range strings.Fields(strings.ToUpper(mechanisms)) {
			switch name {
			case "PLAIN":
				mechanism = smtp.PlainAuth("", user, pass, host)
			case "LOGIN":
				if mechanism == nil {
					mechanism = loginAuth{user: user, pass: pass}
				}
			case "CRAM-MD5":
				if mechanism == nil {
					mechanism = smtp.CRAMMD5Auth(user, pass)
				}
			}
		}
		if mechanism == nil {
			return failure("SMTP_AUTH_UNAVAILABLE", "authentication", "SMTP server does not support a compatible authentication method.", false, false)
		}
		if err := client.Auth(mechanism); err != nil {
			return smtpFailure(ctx, err, "authentication", false)
		}
	}
	envelopeFrom := ""
	if sender != nil {
		envelopeFrom = sender.Address
	}
	if err := client.Mail(envelopeFrom); err != nil {
		return smtpFailure(ctx, err, "content", false)
	}
	if err := client.Rcpt(to.Address); err != nil {
		return smtpFailure(ctx, err, "recipient", false)
	}
	writer, err := client.Data()
	if err != nil {
		return smtpFailure(ctx, err, "provider", false)
	}
	if err := writeMail(writer, t.now(), message, to, sender, reply); err != nil {
		return smtpFailure(ctx, err, "network", false)
	}
	if err := writer.Close(); err != nil {
		return smtpFailure(ctx, err, "provider", true)
	}
	// Acceptance is final after DATA, even if the connection closes before QUIT.
	return nil
}

func smtpHost(config map[string]any) string {
	return strings.TrimPrefix(strings.TrimSuffix(text(config["host"]), "]"), "[")
}

type loginAuth struct{ user, pass string }

func (a loginAuth) Start(*smtp.ServerInfo) (string, []byte, error) { return "LOGIN", nil, nil }
func (a loginAuth) Next(challenge []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	switch strings.ToLower(strings.TrimSpace(string(challenge))) {
	case "username:", "username":
		return []byte(a.user), nil
	case "password:", "password":
		return []byte(a.pass), nil
	default:
		return nil, errors.New("Unexpected SMTP login challenge.")
	}
}

func smtpFailure(ctx context.Context, err error, category string, submitted bool) error {
	var response *textproto.Error
	if errors.As(err, &response) {
		return failure("SMTP_"+strconv.Itoa(response.Code), category, "SMTP delivery failed.", response.Code >= 400 && response.Code < 500, false)
	}
	if ctx.Err() != nil {
		return failure("SMTP_TIMEOUT", "timeout", "SMTP delivery timed out.", !submitted, submitted)
	}
	if category != "authentication" {
		category = "network"
	}
	return failure("SMTP_DELIVERY_FAILED", category, "SMTP delivery failed.", category == "network" && !submitted, submitted)
}

func writeMail(out io.Writer, now time.Time, message map[string]any, to, from, reply *mail.Address) error {
	date := now.Format(time.RFC1123Z)
	messageID, err := uuid.NewRandom()
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(out, "Date: %s\r\nMessage-ID: <%s@localhost>\r\nTo: %s\r\nSubject: %s\r\nMIME-Version: 1.0\r\n", date, messageID, to.String(), mime.QEncoding.Encode("UTF-8", text(message["subject"]))); err != nil {
		return err
	}
	for _, header := range []struct {
		name string
		addr *mail.Address
	}{{"From", from}, {"Reply-To", reply}} {
		if header.addr != nil {
			if _, err := fmt.Fprintf(out, "%s: %s\r\n", header.name, header.addr.String()); err != nil {
				return err
			}
		}
	}
	plain, html := text(message["text"]), text(message["html"])
	if plain != "" && html != "" {
		multi := multipart.NewWriter(out)
		if _, err := fmt.Fprintf(out, "Content-Type: multipart/alternative; boundary=\"%s\"\r\n\r\n", multi.Boundary()); err != nil {
			return err
		}
		for _, part := range []struct{ kind, body string }{{"plain", plain}, {"html", html}} {
			partWriter, err := multi.CreatePart(textproto.MIMEHeader{"Content-Type": {"text/" + part.kind + "; charset=UTF-8"}, "Content-Transfer-Encoding": {"quoted-printable"}})
			if err != nil {
				return err
			}
			if err := writeQuoted(partWriter, part.body); err != nil {
				return err
			}
		}
		return multi.Close()
	}
	kind, body := "plain", plain
	if html != "" {
		kind, body = "html", html
	}
	if _, err := fmt.Fprintf(out, "Content-Type: text/%s; charset=UTF-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n", kind); err != nil {
		return err
	}
	return writeQuoted(out, body)
}

func writeQuoted(out io.Writer, body string) error {
	encoded := quotedprintable.NewWriter(out)
	if _, err := io.WriteString(encoded, body); err != nil {
		return err
	}
	return encoded.Close()
}
