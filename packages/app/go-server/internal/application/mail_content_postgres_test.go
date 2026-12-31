package application

import (
	"bufio"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"nocobase.local/server/internal/secrets"
)

func TestPostgresMailContent(t *testing.T) {
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	settings := fmt.Sprintf(`{"mail":{"allowPlaintext":true,"allowedPrivateHosts":["127.0.0.1"],"providers":{"local":{"type":"imap-smtp","imap":{"host":"127.0.0.1","port":%[1]d,"secure":false},"smtp":{"host":"127.0.0.1","port":%[1]d,"secure":false}}}}}`, listener.Addr().(*net.TCPAddr).Port)
	cfg, password := stagePostgresPlugins(t, settings, "app-plugin-mail-example")
	ctx := t.Context()
	app, err := Start(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := app.Close(); err != nil {
			t.Error(err)
		}
	}()
	request := pluginRequests(t, &app)
	var login struct{ User struct{ ID string } }
	owner := request(nil, "POST", "auth/sign-in/username", fmt.Sprintf(`{"username":"testroot","password":%q}`, password), 200, &login)
	account, message, ref := uuid.NewString(), uuid.NewString(), uuid.NewString()
	keys, err := secrets.New(cfg.SecretKeys, "@nocobase/app-plugin-mail/credentials")
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := keys.Seal(fmt.Sprintf(`{"provider":"imap-smtp","username":"fixture","password":%q}`, rand.Text()), ref, "account")
	if err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := app.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO mail_credentials(reference,value,purpose,created_at,updated_at) VALUES(?,?,'account',now(),now())`, ref, sealed)
	exec(`INSERT INTO mail_accounts(id,user_id,provider_type,provider_name,address,credential_reference,scopes,status,sync_folder_ids,created_at,updated_at) VALUES(?,?,'imap-smtp','local','reader@example.test',?,'[]','active','["Archive"]',now(),now())`, account, login.User.ID, ref)
	exec(`INSERT INTO mail_messages(id,account_id,provider_message_id,recipients,reply_to,"references",subject,sort_at,attachments,content_status,content_error,imap_id_source,note,todo,starred,created_at,updated_at) VALUES(?,?,'stable-id','{"to":[],"cc":[],"bcc":[]}','[]','[]','Preserved',now(),'[]','failed','temporary','locator','private',true,true,now(),now())`, message, account)
	exec(`INSERT INTO mail_message_imap_locations(id,account_id,message_id,provider_folder_id,uid_validity,uid,status,created_at,updated_at) VALUES(?,?,?,'Archive','52',7,'valid',now(),now())`, uuid.NewString(), account, message)
	const raw = "Subject: Raw subject\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=content\r\n\r\n--content\r\nContent-Type: text/plain\r\n\r\nRestored body\r\n--content\r\nContent-Type: application/octet-stream\r\nContent-Disposition: attachment; filename=proof.bin\r\n\r\nxyz\r\n--content--\r\n"
	type detail struct {
		ID, ContentStatus, ContentError, Subject, Text, Note string
		Starred, Todo                                        bool
		Attachments                                          []struct{ FileName, ProviderAttachmentID string }
	}
	retry := func(during string, partial bool, status int) detail {
		t.Helper()
		done := make(chan error, 1)
		if err := listener.SetDeadline(time.Now().Add(6 * time.Second)); err != nil {
			t.Fatal(err)
		}
		go func() {
			done <- serveMailContent(listener, raw, partial, func() error {
				if during == "" {
					return nil
				}
				res, err := app.db.ExecContext(ctx, during, message)
				if err != nil {
					return err
				}
				if n, err := res.RowsAffected(); err != nil || n != 1 {
					return fmt.Errorf("concurrent change affected %d messages", n)
				}
				return nil
			})
		}()
		var reply mailPluginData[detail]
		request(owner, "POST", "mail/accounts/"+account+"/messages/"+message+"/retryContent", "", status, &reply)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		return reply.Data
	}
	late := retry(`UPDATE mail_message_imap_locations SET uid=8 WHERE message_id=?`, false, 200)
	if late.ID != message || late.ContentStatus != "failed" || late.Text != "" || len(late.Attachments) != 0 {
		t.Fatal("retired IMAP attachment was restored")
	}
	exec(`UPDATE mail_message_imap_locations SET uid=7 WHERE message_id=?`, message)
	complete := retry(`UPDATE mail_messages SET content_status='complete',text='Already fetched' WHERE id=?`, true, 200)
	if complete.ContentStatus != "complete" || complete.Text != "Already fetched" {
		t.Fatal("late partial response overwrote complete body")
	}
	exec(`UPDATE mail_messages SET content_status='deferred',text=NULL WHERE id=?`, message)
	exec(`ALTER TABLE mail_messages ADD CONSTRAINT reject_content CHECK(content_status!='complete') NOT VALID`)
	retry("", false, 500)
	exec(`ALTER TABLE mail_messages DROP CONSTRAINT reject_content`)
	var intact bool
	if err := app.db.QueryRowContext(ctx, `SELECT content_status='deferred' AND text IS NULL AND json_array_length(attachments::json)=0 AND content_error='temporary' FROM mail_messages WHERE id=?`, message).Scan(&intact); err != nil || !intact {
		t.Fatal("failed content write left partial state", err)
	}
	restored := retry("", false, 200)
	if restored.ID != message || restored.ContentStatus != "complete" || restored.ContentError != "" || strings.TrimSpace(restored.Text) != "Restored body" || restored.Subject != "Preserved" || !restored.Todo || !restored.Starred || restored.Note != "private" || len(restored.Attachments) != 1 || restored.Attachments[0].FileName != "proof.bin" || !strings.HasPrefix(restored.Attachments[0].ProviderAttachmentID, "imap-attachment:") {
		t.Fatalf("unexpected recovered content status=%s attachments=%d", restored.ContentStatus, len(restored.Attachments))
	}
	for _, reject := range []string{"imap", "smtp", ""} {
		username, pass := rand.Text(), rand.Text()
		done := make(chan error, 1)
		if err := listener.SetDeadline(time.Now().Add(8 * time.Second)); err != nil {
			t.Fatal(err)
		}
		go func() { done <- verifyMailboxLogin(listener, username, pass, reject) }()
		body := fmt.Sprintf(`{"type":"imap-smtp","name":"local","address":"reader@example.test","username":%q,"password":%q,"initialSyncReceivedAfter":"2026-01-01T00:00:00Z","syncFolderIds":[]}`, username, pass)
		var reply struct {
			Data struct {
				ID            string
				SyncFolderIDs []string
			}
			Error struct{ Reason string }
		}
		status := 201
		if reject != "" {
			status = 400
		}
		request(owner, "POST", "me/mail/accounts/connect", body, status, &reply)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		var current, value string
		if err := app.db.QueryRowContext(ctx, "SELECT c.reference,c.value FROM mail_accounts a JOIN mail_credentials c ON a.credential_reference=c.reference WHERE a.id=?", account).Scan(&current, &value); err != nil {
			t.Fatal(err)
		}
		if reject != "" {
			if current != ref || reply.Error.Reason != "MAIL_ACCOUNT_CREDENTIALS_INVALID" {
				t.Fatal("refused sign-in changed mailbox or lost error", reject)
			}
			continue
		}
		if current == ref || strings.Contains(value, pass) || strings.Contains(value, username) || reply.Data.ID != account || len(reply.Data.SyncFolderIDs) != 1 || reply.Data.SyncFolderIDs[0] != "Archive" {
			t.Fatal("IMAP reconnect failed to rotate privately or preserve selection")
		}
	}
}

func verifyMailboxLogin(listener net.Listener, username, password, reject string) error {
	imap, err := listener.Accept()
	if err != nil {
		return err
	}
	defer imap.Close()
	if err := imap.SetDeadline(time.Now().Add(4 * time.Second)); err != nil {
		return err
	}
	if _, err := io.WriteString(imap, "* OK [CAPABILITY IMAP4rev1] Ready\r\n"); err != nil {
		return err
	}
	reader := bufio.NewReader(imap)
	loggedIn := false
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return err
		}
		tag, op, _ := strings.Cut(strings.TrimSpace(line), " ")
		switch {
		case strings.HasPrefix(op, "LOGIN ") && strings.Contains(op, username) && strings.Contains(op, password):
			if reject == "imap" {
				_, err = io.WriteString(imap, tag+" NO rejected\r\n")
				return err
			}
			loggedIn = true
		case op == "CAPABILITY":
			if _, err = io.WriteString(imap, "* CAPABILITY IMAP4rev1\r\n"); err != nil {
				return err
			}
		case loggedIn && op == "NOOP":
		default:
			return fmt.Errorf("invalid IMAP login sequence")
		}
		if _, err = io.WriteString(imap, tag+" OK completed\r\n"); err != nil {
			return err
		}
		if op == "NOOP" {
			break
		}
	}
	smtp, err := listener.Accept()
	if err != nil {
		return err
	}
	defer smtp.Close()
	if err = smtp.SetDeadline(time.Now().Add(4 * time.Second)); err != nil {
		return err
	}
	reader = bufio.NewReader(smtp)
	auth := "AUTH PLAIN " + base64.StdEncoding.EncodeToString([]byte("\x00"+username+"\x00"+password))
	for _, step := range []struct{ response, command string }{{"220 localhost ESMTP", "EHLO "}, {"250-localhost\r\n250 AUTH PLAIN", auth}, {"235 Authenticated", "NOOP"}} {
		if _, err = io.WriteString(smtp, step.response+"\r\n"); err != nil {
			return err
		}
		line, err := reader.ReadString('\n')
		if err != nil {
			return err
		}
		if !strings.HasPrefix(line, step.command) {
			return fmt.Errorf("invalid SMTP login sequence")
		}
		if step.command == auth && reject == "smtp" {
			_, err = io.WriteString(smtp, "535 Rejected\r\n")
			return err
		}
	}
	_, err = io.WriteString(smtp, "250 OK\r\n")
	return err
}

func serveMailContent(listener net.Listener, raw string, partial bool, beforeFetch func() error) error {
	conn, err := listener.Accept()
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return err
	}
	if _, err := io.WriteString(conn, "* OK [CAPABILITY IMAP4rev1] Ready\r\n"); err != nil {
		return err
	}
	reader := bufio.NewReader(conn)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return err
		}
		tag, op, _ := strings.Cut(strings.TrimSpace(line), " ")
		var response string
		switch {
		case strings.HasPrefix(op, "LOGIN "):
		case op == "CAPABILITY":
			response = "* CAPABILITY IMAP4rev1\r\n"
		case strings.HasPrefix(op, "EXAMINE ") && strings.Contains(op, "Archive"):
			response = "* 1 EXISTS\r\n* OK [UIDVALIDITY 52] UIDs valid\r\n* OK [UIDNEXT 8] Next UID\r\n"
		case strings.HasPrefix(op, "UID FETCH 7 ") && strings.Contains(op, "BODY.PEEK[]"):
			if err := beforeFetch(); err != nil {
				return err
			}
			size := len(raw)
			if partial {
				raw = raw[:10]
			}
			_, err := fmt.Fprintf(conn, "* 1 FETCH (UID 7 RFC822.SIZE %d BODY[]<0> {%d}\r\n%s)\r\n%s OK completed\r\n", size, len(raw), raw, tag)
			return err
		default:
			return fmt.Errorf("unexpected IMAP operation")
		}
		if _, err := io.WriteString(conn, response+tag+" OK completed\r\n"); err != nil {
			return err
		}
	}
}
