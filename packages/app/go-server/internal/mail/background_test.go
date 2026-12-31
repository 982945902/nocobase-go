package mail

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/jobs"
	"nocobase.local/server/internal/mailtransport"
)

func TestMailOutboxRecoveryFencesOldDeliveries(t *testing.T) {
	ctx := t.Context()
	db := mailTestDB(t, "sqlite")
	if _, err := migrateMail(t, db).Latest(ctx); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.Options{Root: t.TempDir(), BaseEnv: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	service, err := jobs.NewService(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := service.Shutdown(); err != nil {
			t.Error(err)
		}
	})
	s, err := newService(&host.Host{DB: db, Config: cfg, Jobs: service})
	if err != nil {
		t.Fatal(err)
	}
	queue, err := s.registerJobs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := queue.executor.Setup(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan jobs.Event, 8)
	if _, err := queue.executor.Subscribe(func(event jobs.Event) error {
		if event.Name == jobs.JobEnd || event.Name == jobs.JobError {
			ended <- event
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	stamp, stale := now(), future(-time.Hour)
	account, submission := newID(), newID()
	execMail(t, db, `INSERT INTO mail_accounts (id,user_id,provider_type,provider_name,address,credential_reference,status,scopes,created_at,updated_at) VALUES (?,'owner','imap-smtp','absent','owner@example.test','fixture','active','[]',?,?)`, account, stamp, stamp)
	execMail(t, db, `INSERT INTO mail_submissions (id,account_id,idempotency_key,request_fingerprint,status,requested_by,compose_input,created_at,updated_at) VALUES (?,?,'fixture','fixture','pending','owner',?,?,?)`, submission, account, encode(composeInput{AccountID: account}), stale, stale)
	oldEvent := newID()
	original := sendTask{Version: 1, SubmissionID: submission}
	execMail(t, db, `INSERT INTO mail_outbox (id,type,aggregate_id,deduplication_key,payload,status,available_at,created_at,published_at) VALUES (?,'sendScheduledMail',?,?,?,'published',?,?,?)`, oldEvent, submission, "scheduled-send:"+submission, encode(original), stale, stale, stale)
	if err := s.recoverSubmissions(ctx); err != nil {
		t.Fatal(err)
	}
	original.EventID = oldEvent
	if err := s.deliver(ctx, original); err != nil {
		t.Fatal(err)
	}
	row, err := readOne(ctx, db, `SELECT status FROM mail_submissions WHERE id=?`, submission)
	if err != nil || row["status"] != "pending" {
		t.Fatalf("obsolete send event changed the submission: %v %v", row, err)
	}
	if err := s.publishOutbox(ctx, queue); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-ended:
		if result.Name != jobs.JobEnd || result.JobName != mailJobScope+"/send-scheduled-mail" {
			t.Fatalf("send job: %+v", result)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("send job was not consumed")
	}
	rows, err := readRows(ctx, db, `SELECT payload FROM mail_outbox WHERE aggregate_id=? AND status='pending'`, submission)
	if err != nil || len(rows) != 1 {
		t.Fatalf("transient send must leave one durable retry: %v %v", rows, err)
	}
	if payload := object(jsonValue(rows[0]["payload"], nil)); number(payload["retry"]) != 1 {
		t.Fatalf("send retry lost its attempt: %v", payload)
	}

	// Expired claims are ambiguous and close their drafts without another attempt.
	draft := newID()
	created, err := readOne(ctx, db, `SELECT * FROM mail_accounts WHERE id=?`, account)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.upsertMessage(ctx, db, created, mailtransport.Message{ProviderMessageID: "local-draft:recovery", Draft: true}, draft); err != nil {
		t.Fatal(err)
	}
	execMail(t, db, `UPDATE mail_submissions SET status='submitting',lease_token=?,lease_expires_at=?,compose_input=? WHERE id=?`, newID(), stale, encode(composeInput{AccountID: account, DraftID: draft, DraftKey: "recovery"}), submission)
	if err := s.recoverSubmissions(ctx); err != nil {
		t.Fatal(err)
	}
	row, err = readOne(ctx, db, `SELECT status,error,lease_token FROM mail_submissions WHERE id=?`, submission)
	if err != nil || row["status"] != "unknown" || row["lease_token"] != nil || object(jsonValue(row["error"], nil))["code"] != "MAIL_SEND_RESULT_UNKNOWN" {
		t.Fatalf("ambiguous submission recovery: %v %v", row, err)
	}
	row, err = readOne(ctx, db, `SELECT id FROM mail_messages WHERE id=?`, draft)
	if err != nil || row != nil {
		t.Fatalf("recovered submission left its draft: %v %v", row, err)
	}

	run, err := s.newSyncRun(ctx, db, account, "owner", "initial", obj{})
	if err != nil {
		t.Fatal(err)
	}
	runID := text(run["id"])
	execMail(t, db, `UPDATE mail_sync_runs SET updated_at=? WHERE id=?`, stale, runID)
	execMail(t, db, `UPDATE mail_outbox SET status='published',published_at=? WHERE aggregate_id=?`, stale, runID)
	if err := s.recoverSyncRuns(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.processSync(ctx, syncTask{Version: 1, SyncRunID: runID, ExpectedPhase: "preparing"}); err != nil {
		t.Fatal(err)
	}
	row, err = readOne(ctx, db, `SELECT status,revision FROM mail_sync_runs WHERE id=?`, runID)
	if err != nil || row["status"] != "pending" || number(row["revision"]) != 1 {
		t.Fatalf("obsolete sync job changed the checkpoint: %v %v", row, err)
	}
}

func TestMailDeliveryAcceptancePersistsRefreshes(t *testing.T) {
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	root := t.TempDir()
	deployment := fmt.Sprintf(`mail:
  allowPlaintext: true
  allowedPrivateHosts: [127.0.0.1]
  providers:
    local:
      type: imap-smtp
      imap: {host: 127.0.0.1, port: %d}
      smtp: {host: 127.0.0.1, port: %d}
`, port, port)
	if err := os.WriteFile(filepath.Join(root, "app.yml"), []byte(deployment), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.Options{Root: root, ConfigPath: "app.yml", BaseEnv: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	db := mailTestDB(t, "sqlite")
	if _, err := migrateMail(t, db).Latest(ctx); err != nil {
		t.Fatal(err)
	}
	s, err := newService(&host.Host{DB: db, Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	account, identity, submission, event := newID(), newID(), newID(), newID()
	stamp := now()
	execMail(t, db, `INSERT INTO mail_accounts (id,user_id,provider_type,provider_name,address,credential_reference,status,scopes,created_at,updated_at) VALUES (?,'owner','imap-smtp','local','owner@example.test',?,'active','[]',?,?)`, account, account, stamp, stamp)
	if err := s.insertCredential(ctx, db, account, "account", mailtransport.Credential{Username: "owner@example.test", Password: "fixture"}, nil); err != nil {
		t.Fatal(err)
	}
	execMail(t, db, `INSERT INTO mail_identities (id,account_id,address,can_send) VALUES (?,?,'owner@example.test',TRUE)`, identity, account)
	input := composeInput{AccountID: account, IdentityID: identity, To: []mailtransport.Address{{Address: "to@example.test"}}, Subject: "Local delivery", Text: "A test message"}
	execMail(t, db, `INSERT INTO mail_submissions (id,account_id,idempotency_key,request_fingerprint,status,requested_by,compose_input,created_at,updated_at) VALUES (?,?,'fixture','fixture','pending','owner',?,?,?)`, submission, account, encode(input), stamp, stamp)
	task := sendTask{Version: 1, SubmissionID: submission, EventID: event}
	execMail(t, db, `INSERT INTO mail_outbox (id,type,aggregate_id,deduplication_key,payload,status,available_at,created_at,published_at) VALUES (?,'sendScheduledMail',?,?,?,'published',?,?,?)`, event, submission, "scheduled-send:"+submission, encode(task), stamp, stamp, stamp)
	if err := listener.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	smtp := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			smtp <- err
			return
		}
		defer conn.Close()
		if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
			smtp <- err
			return
		}
		smtp <- acceptMailFixture(conn)
	}()
	if err := s.deliver(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := <-smtp; err != nil {
		t.Fatal(err)
	}
	// A replay must leave the accepted submission and its three refresh events intact.
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.deliver(ctx, task); err != nil {
		t.Fatal(err)
	}
	row, err := readOne(ctx, db, `SELECT status,provider_message_id FROM mail_submissions WHERE id=?`, submission)
	if err != nil || row["status"] != "accepted" || text(row["provider_message_id"]) == "" {
		t.Fatalf("delivery acceptance was lost: %v %v", row, err)
	}
	rows, err := readRows(ctx, db, `SELECT deduplication_key FROM mail_outbox WHERE aggregate_id=? AND type='requestMailboxSync' AND status='pending' ORDER BY available_at`, submission)
	if err != nil || len(rows) != 3 {
		t.Fatalf("acceptance did not persist three refreshes: %v %v", rows, err)
	}
	for index, delay := range []int{0, 5000, 30000} {
		if rows[index]["deduplication_key"] != fmt.Sprintf("sent-sync:%s:%d", submission, delay) {
			t.Fatalf("incorrect delayed refreshes: %v", rows)
		}
	}
}

func acceptMailFixture(conn net.Conn) error {
	reader := textproto.NewReader(bufio.NewReader(conn))
	for _, command := range []struct{ prefix, response string }{
		{"", "220 smtp.test ESMTP\r\n"},
		{"EHLO ", "250-smtp.test\r\n250 AUTH PLAIN\r\n"},
		{"AUTH PLAIN ", "235 Authenticated\r\n"},
		{"MAIL FROM:", "250 OK\r\n"},
		{"RCPT TO:", "250 OK\r\n"},
		{"DATA", "354 End with dot\r\n"},
	} {
		if command.prefix != "" {
			line, err := reader.ReadLine()
			if err != nil {
				return err
			}
			if !strings.HasPrefix(line, command.prefix) {
				return fmt.Errorf("expected SMTP command %q", command.prefix)
			}
		}
		if _, err := io.WriteString(conn, command.response); err != nil {
			return err
		}
	}
	if _, err := io.Copy(io.Discard, reader.DotReader()); err != nil {
		return err
	}
	_, err := io.WriteString(conn, "250 Queued\r\n")
	return err
}
