package mailtransport

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
)

var testAccount = Account{ID: "mailbox-a", Address: "author@example.com", CredentialReference: "key-a"}

func submission() Submission {
	return Submission{Identity: Address{Address: "author@example.com", Name: "Élodie"},
		To: []Address{{Address: "to@example.net"}}, BCC: []Address{{Address: "private@example.net"}},
		Subject: "Résumé", Text: "Hello", HTML: `<p>Hello <img src="cid:logo"></p>`,
		Attachments: []Attachment{{FileName: "café.png", ContentType: "image/png", ContentID: "logo", Inline: true, Size: 3, Content: []byte{0, 1, 2}}}}
}

func TestMIMERoundTrip(t *testing.T) {
	input := submission()
	for _, includeBCC := range []bool{true, false} {
		wire, id, err := compose(input, includeBCC)
		if err != nil {
			t.Fatal(err)
		}
		message, err := parseMIME(wire, true)
		if err != nil {
			t.Fatal(err)
		}
		if message.InternetMessageID != id || message.Subject != input.Subject || message.From == nil || message.From.Name != input.Identity.Name || message.Text != input.Text || message.HTML != input.HTML {
			t.Fatalf("MIME fields did not round-trip: %#v", message)
		}
		if (len(message.BCC) == 1) != includeBCC || len(message.Attachments) != 1 {
			t.Fatalf("unexpected BCC or attachments: %#v", message)
		}
		attachment := message.Attachments[0]
		if attachment.FileName != "café.png" || !attachment.Inline || attachment.ContentID != "logo" || string(attachment.Content) != "\x00\x01\x02" {
			t.Fatalf("incorrect attachment: %#v", attachment)
		}
	}
	input.Subject = "test\r\nBcc: injected@example.net"
	if _, _, err := compose(input, false); err == nil {
		t.Fatal("accepted a header injection")
	}
}

func protocolClient(t *testing.T, handler func(net.Conn) error) (*Client, <-chan error) {
	t.Helper()
	client, err := New(Config{Provider: "imap-smtp", IMAP: Endpoint{Host: "192.0.2.1", Port: 143}, SMTP: Endpoint{Host: "192.0.2.1", Port: 587}, AllowPlaintext: true, AllowedPrivateHosts: []string{"192.0.2.1"}}, func(_ context.Context, account Account) (Credential, error) {
		if account != testAccount {
			return Credential{}, errors.New("account and reference do not match")
		}
		return Credential{Username: "mail-user", Password: "mail-pass"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	client.dialTCP = func(_ context.Context, _, _ string) (net.Conn, error) {
		local, peer := net.Pipe()
		_ = peer.SetDeadline(time.Now().Add(2 * time.Second))
		go func() { defer peer.Close(); done <- handler(peer) }()
		return local, nil
	}
	return client, done
}

func TestSMTPSubmission(t *testing.T) {
	for _, lostResponse := range []bool{false, true} {
		name := "accepted"
		if lostResponse {
			name = "submission_unknown"
		}
		t.Run(name, func(t *testing.T) {
			client, done := protocolClient(t, func(conn net.Conn) error {
				input := bufio.NewReader(conn)
				if _, err := io.WriteString(conn, "220 smtp.test ESMTP\r\n"); err != nil {
					return err
				}
				commands := []struct{ prefix, response string }{
					{"EHLO ", "250-smtp.test\r\n250 AUTH PLAIN\r\n"},
					{"AUTH PLAIN " + base64.StdEncoding.EncodeToString([]byte("\x00mail-user\x00mail-pass")), "235 Authenticated\r\n"},
					{"MAIL FROM:<author@example.com>", "250 OK\r\n"},
					{"RCPT TO:<to@example.net>", "250 OK\r\n"},
					{"RCPT TO:<private@example.net>", "550 No mailbox\r\n"},
					{"DATA", "354 End with dot\r\n"},
				}
				for _, command := range commands {
					line, err := input.ReadString('\n')
					if err != nil {
						return err
					}
					if !strings.HasPrefix(line, command.prefix) {
						return fmt.Errorf("unexpected SMTP command before %q", command.prefix)
					}
					if _, err = io.WriteString(conn, command.response); err != nil {
						return err
					}
				}
				var message strings.Builder
				for {
					line, err := input.ReadString('\n')
					if err != nil {
						return err
					}
					if line == ".\r\n" {
						break
					}
					message.WriteString(line)
				}
				if strings.Contains(message.String(), "private@example.net") {
					return errors.New("BCC leaked into data")
				}
				if !lostResponse {
					_, err := io.WriteString(conn, "250 Queued\r\n")
					return err
				}
				return nil
			})
			result, err := client.Send(context.Background(), testAccount, submission())
			if result.Status != name || result.RecipientError == nil || (err != nil) != lostResponse {
				t.Fatalf("unexpected submission outcome: %#v, %v", result, err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestIMAPOriginalAndIsolation(t *testing.T) {
	raw := "Subject: Test\r\n\r\nhello"
	client, done := protocolClient(t, func(conn net.Conn) error {
		reader := bufio.NewReader(conn)
		if _, err := io.WriteString(conn, "* OK [CAPABILITY IMAP4rev1] Ready\r\n"); err != nil {
			return err
		}
		commands := map[string]string{
			"LOGIN": "", "CAPABILITY": "* CAPABILITY IMAP4rev1\r\n",
			"EXAMINE": "* 1 EXISTS\r\n* OK [UIDVALIDITY 52] UIDs valid\r\n* OK [UIDNEXT 8] Next UID\r\n",
			"UID":     fmt.Sprintf("* 1 FETCH (UID 7 RFC822.SIZE %d BODY[]<0> {%d}\r\n%s)\r\n", len(raw), len(raw), raw),
		}
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				return err
			}
			tag, request, _ := strings.Cut(strings.TrimSpace(line), " ")
			command, arguments, _ := strings.Cut(request, " ")
			data, ok := commands[command]
			if !ok {
				return fmt.Errorf("unexpected IMAP command %q", command)
			}
			if command == "UID" && !strings.HasPrefix(arguments, "FETCH 7 ") {
				return errors.New("FETCH did not use the scoped UID")
			}
			if _, err := io.WriteString(conn, data+tag+" OK completed\r\n"); err != nil {
				return err
			}
			if command == "UID" {
				return nil
			}
		}
	})
	id := locate("INBOX", 52, imap.UID(7)).id()
	other := testAccount
	other.ID = "mailbox-b"
	if _, err := client.GetOriginal(context.Background(), other, id); !errors.Is(err, ErrCredentials) {
		t.Fatalf("account mismatch: %v", err)
	}
	data, err := client.GetOriginal(context.Background(), testAccount, id)
	if serverErr := <-done; serverErr != nil {
		t.Fatal(serverErr)
	}
	if err != nil || string(data) != raw {
		t.Fatalf("original MIME: %q %v", data, err)
	}
	otherAttachment := encodeOpaque("imap-attachment:", attachmentLocator{imapLocator: locate("INBOX", 52, 8), Attachment: 0})
	if _, err := client.GetAttachment(context.Background(), testAccount, id, otherAttachment); !errors.Is(err, ErrNotFound) {
		t.Fatalf("attachment locator escaped its message: %v", err)
	}
}

func TestIMAPFetchesAttachmentPartWithoutDownloadingMessage(t *testing.T) {
	client, done := protocolClient(t, func(conn net.Conn) error {
		if _, err := io.WriteString(conn, "* OK [CAPABILITY IMAP4rev1] Ready\r\n"); err != nil {
			return err
		}
		reader := bufio.NewReader(conn)
		parts := 0
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				return err
			}
			tag, request, _ := strings.Cut(strings.TrimSpace(line), " ")
			var response string
			switch {
			case strings.HasPrefix(request, "LOGIN "):
			case request == "CAPABILITY":
				response = "* CAPABILITY IMAP4rev1\r\n"
			case strings.HasPrefix(request, "EXAMINE "):
				response = "* 1 EXISTS\r\n* OK [UIDVALIDITY 52] UIDs valid\r\n* OK [UIDNEXT 8] Next UID\r\n"
			case strings.HasPrefix(request, "UID FETCH 7 ") && strings.Contains(request, "BODYSTRUCTURE") && parts == 0:
				parts++
				response = "* 1 FETCH (UID 7 FLAGS () BODYSTRUCTURE (\"APPLICATION\" \"OCTET-STREAM\" NIL \"<part-id>\" NIL \"BASE64\" 4 NIL (\"ATTACHMENT\" (\"FILENAME\" \"blob.bin\"))))\r\n"
			case strings.HasPrefix(request, "UID FETCH 7 ") && strings.Contains(request, "BODY.PEEK[1]<0.") && parts == 1:
				parts++
				response = "* 1 FETCH (UID 7 BODY[1]<0> {4}\r\nAAEC)\r\n"
			default:
				return fmt.Errorf("unexpected IMAP request: %q", request)
			}
			if _, err := io.WriteString(conn, response+tag+" OK completed\r\n"); err != nil {
				return err
			}
			if parts == 2 {
				return nil
			}
		}
	})
	locator := locate("INBOX", 52, 7)
	id := encodeOpaque("imap-attachment:", attachmentLocator{imapLocator: locator, Attachment: 0})
	attachment, err := client.GetAttachment(context.Background(), testAccount, locator.id(), id)
	if serverErr := <-done; serverErr != nil {
		t.Fatal(serverErr)
	}
	if err != nil || attachment.FileName != "blob.bin" || attachment.Size != 3 || string(attachment.Content) != "\x00\x01\x02" || attachment.ContentID != "part-id" {
		t.Fatalf("unexpected attachment: %#v %v", attachment, err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func apiTestClient(t *testing.T, provider string, roundTrip roundTripFunc) *Client {
	t.Helper()
	client, err := New(Config{Provider: provider, OAuth: OAuthConfig{ClientID: "client", ClientSecret: "secret", HTTPClient: &http.Client{Transport: roundTrip}}}, func(_ context.Context, account Account) (Credential, error) {
		if account != testAccount {
			return Credential{}, ErrCredentials
		}
		return Credential{AccessToken: "account-a-token"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func jsonResponse(status int, content string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(content)), Header: make(http.Header)}
}

func TestOAuthRefreshUsesAccountScopedWinningCredential(t *testing.T) {
	current := Credential{AccessToken: "expired", RefreshToken: "initial-refresh", ExpiresAt: time.Now().Add(-time.Hour)}
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "oauth2.googleapis.com" {
			if err := r.ParseForm(); err != nil {
				t.Fatal(err)
			}
			if r.Form.Get("refresh_token") != "initial-refresh" || r.Form.Get("grant_type") != "refresh_token" {
				t.Fatal("unexpected OAuth refresh form")
			}
			return jsonResponse(http.StatusOK, `{"access_token":"candidate","expires_in":3600}`), nil
		}
		if r.Header.Get("Authorization") != "Bearer winner" {
			t.Fatal("provider request used a credential that was not committed")
		}
		return jsonResponse(http.StatusOK, `{"labels":[{"id":"INBOX","name":"Inbox"}]}`), nil
	})
	config := Config{Provider: "gmail", OAuth: OAuthConfig{ClientID: "client", ClientSecret: "secret", HTTPClient: &http.Client{Transport: transport}}}
	config.OAuth.StoreCredential = func(_ context.Context, account Account, previous, next Credential) error {
		if account != testAccount || previous.AccessToken != "expired" || next.AccessToken != "candidate" || next.RefreshToken != previous.RefreshToken {
			t.Fatal("refresh persistence used the wrong account or token")
		}
		current = Credential{AccessToken: "winner", RefreshToken: "rotated", ExpiresAt: time.Now().Add(time.Hour)}
		return ErrCredentials
	}
	client, err := New(config, func(_ context.Context, account Account) (Credential, error) {
		if account != testAccount {
			return Credential{}, ErrCredentials
		}
		return current, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	folders, err := client.ListFolders(context.Background(), testAccount)
	if err != nil || len(folders) != 2 || folders[1].ProviderFolderID != gmailArchive {
		t.Fatalf("refresh did not recover from a concurrent update: %#v %v", folders, err)
	}
}

func TestGmailDraftUpdateThenSend(t *testing.T) {
	calls := 0
	client := apiTestClient(t, "gmail", func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Header.Get("Authorization") != "Bearer account-a-token" {
			t.Fatal("wrong OAuth account token")
		}
		var payload map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		switch calls {
		case 1:
			if r.Method != "PUT" || !strings.HasSuffix(r.URL.Path, "/drafts/draft-1") || payload["message"] == nil {
				t.Fatalf("incorrect update request: %s %s %v", r.Method, r.URL, payload)
			}
			return jsonResponse(200, `{"id":"draft-1","message":{"id":"updated-1"}}`), nil
		case 2:
			if r.Method != "POST" || !strings.HasSuffix(r.URL.Path, "/drafts/send") || len(payload) != 1 || string(payload["id"]) != `"draft-1"` {
				t.Fatalf("incorrect send request: %s %s %v", r.Method, r.URL, payload)
			}
			return jsonResponse(200, `{"id":"sent-1"}`), nil
		default:
			t.Fatal("unexpected request")
			return nil, nil
		}
	})
	input := submission()
	input.DraftProviderDraftID = "draft-1"
	result, err := client.Send(context.Background(), testAccount, input)
	if err != nil || result.Status != "accepted" || result.ProviderMessageID != "sent-1" || calls != 2 {
		t.Fatalf("draft send: %#v %v", result, err)
	}
}

func TestGraphLargeAttachmentUsesScopedUpload(t *testing.T) {
	const size = graphUploadChunkSize + 7
	var uploads int
	client := apiTestClient(t, "microsoft", func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "upload.outlook.com" {
			if r.Header.Get("Authorization") != "" {
				t.Fatal("mailbox credentials were sent to the upload origin")
			}
			start := uploads * graphUploadChunkSize
			end := min(start+graphUploadChunkSize, size)
			wantRange := fmt.Sprintf("bytes %d-%d/%d", start, end-1, size)
			if r.Method != "PUT" || r.Header.Get("Content-Range") != wantRange || r.ContentLength != int64(end-start) {
				t.Fatalf("incorrect upload chunk: %s %v", r.Method, r.Header)
			}
			if count, err := io.Copy(io.Discard, r.Body); err != nil || int(count) != end-start {
				t.Fatalf("chunk body: %d %v", count, err)
			}
			uploads++
			return jsonResponse(http.StatusAccepted, ""), nil
		}
		if r.Header.Get("Authorization") != "Bearer account-a-token" || r.Method != "POST" {
			t.Fatalf("incorrect Graph request: %s %s", r.Method, r.URL)
		}
		switch r.URL.Path {
		case "/v1.0/me/messages":
			return jsonResponse(http.StatusCreated, `{"id":"draft-a"}`), nil
		case "/v1.0/me/messages/draft-a/attachments/createUploadSession":
			return jsonResponse(http.StatusCreated, `{"uploadUrl":"https://upload.outlook.com/session"}`), nil
		case "/v1.0/me/messages/draft-a/send":
			if uploads != 2 {
				t.Fatalf("send occurred before all chunks arrived: %d", uploads)
			}
			return jsonResponse(http.StatusAccepted, ""), nil
		default:
			t.Fatalf("unexpected Graph operation: %s", r.URL.Path)
			return nil, nil
		}
	})
	input := submission()
	input.Attachments = []Attachment{{FileName: "large.bin", Size: size, Content: make([]byte, size)}}
	result, err := client.Send(context.Background(), testAccount, input)
	if err != nil || result.Status != "accepted" || result.ProviderMessageID != "draft-a" || uploads != 2 {
		t.Fatalf("unexpected Graph send outcome: %#v %v", result, err)
	}
}

func TestIMAPRejectsPrivateAndMappedAddresses(t *testing.T) {
	for _, host := range []string{"127.0.0.1", "[::1]", "::ffff:10.1.0.1", "64:ff9b::a00:1"} {
		endpoint := Endpoint{Host: host, Port: 993, Secure: true}
		if _, err := New(Config{Provider: "imap-smtp", IMAP: endpoint, SMTP: endpoint}, nil); !errors.Is(err, ErrHostNotAllowed) {
			t.Errorf("%s should require a deployment allowlist: %v", host, err)
		}
	}
}

func TestGraphRejectsCrossOriginContinuation(t *testing.T) {
	calls := 0
	client := apiTestClient(t, "microsoft", func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Host != "graph.microsoft.com" {
			t.Fatal("cross-origin request attempted")
		}
		return jsonResponse(200, `{"value":[],"@odata.nextLink":"https://other.example/v1.0/me/messages"}`), nil
	})
	options := ListOptions{FolderIDs: []string{"inbox"}}
	page, err := client.ListMessages(context.Background(), testAccount, options)
	if err != nil || page.NextCursor == "" {
		t.Fatalf("first page: %#v %v", page, err)
	}
	options.Cursor = page.NextCursor
	if _, err := client.ListMessages(context.Background(), testAccount, options); !errors.Is(err, ErrInvalidCursor) || calls != 1 {
		t.Fatalf("continuation allowed: %v", err)
	}
}
