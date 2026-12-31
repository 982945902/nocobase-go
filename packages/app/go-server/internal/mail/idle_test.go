package mail

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/mailtransport"
)

func TestIMAPIdleQueuesDurableSync(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	root := t.TempDir()
	port := listener.Addr().(*net.TCPAddr).Port
	deployment := fmt.Sprintf(`mail:
  pushEnabled: false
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
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	db := mailTestDB(t, "sqlite")
	if _, err := migrateMail(t, db).Latest(ctx); err != nil {
		t.Fatal(err)
	}
	h := &host.Host{DB: db, Config: cfg}
	s, err := newService(h)
	if err != nil {
		t.Fatal(err)
	}
	inbox := newID()
	for id, folders := range map[string]string{inbox: `["INBOX"]`, newID(): `["Sent"]`} {
		stamp := now()
		execMail(t, db, `INSERT INTO mail_accounts (id,user_id,provider_type,provider_name,address,credential_reference,status,scopes,sync_folder_ids,created_at,updated_at) VALUES (?,?,'imap-smtp','local',?,?,'active','[]',?,?,?)`, id, "owner", id+"@example.test", id, folders, stamp, stamp)
		if err := s.insertCredential(ctx, db, id, "account", mailtransport.Credential{Username: id, Password: "fixture"}, nil); err != nil {
			t.Fatal(err)
		}
	}
	newMail := make(chan struct{})
	peerDone := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
			err = serveIdleFixture(ctx, conn, inbox, newMail)
		}
		peerDone <- err
	}()
	start, err := PrepareIMAPIdle(ctx, h)
	if err != nil {
		t.Fatal(err)
	}
	stop, err := start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	waitPending := func() {
		t.Helper()
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			row, err := readOne(ctx, db, `SELECT account_id FROM mail_push_pending`)
			if err != nil {
				t.Fatal(err)
			}
			if row != nil {
				if row["account_id"] != inbox {
					t.Fatalf("notification attributed to the wrong mailbox: %+v", row)
				}
				return
			}
			select {
			case err := <-peerDone:
				t.Fatalf("IMAP connection ended before scheduling synchronization: %v", err)
			case <-ctx.Done():
				t.Fatal("no synchronization scheduled")
			case <-ticker.C:
			}
		}
	}
	waitPending()
	if err := s.queueDueSync(ctx); err != nil {
		t.Fatal(err)
	}
	first, err := readOne(ctx, db, `SELECT id,policy FROM mail_sync_runs WHERE account_id=?`, inbox)
	if err != nil || text(object(jsonValue(first["policy"], nil))["receivedAfter"]) == "" {
		t.Fatalf("older mailbox did not get an initial synchronization date: %+v (%v)", first, err)
	}
	close(newMail)
	waitPending()
	if err := s.queueDueSync(ctx); err != nil {
		t.Fatal(err)
	}
	waitPending()
	execMail(t, db, `UPDATE mail_sync_runs SET status='completed',active_key=NULL WHERE id=?`, first["id"])
	if err := s.queueDueSync(ctx); err != nil {
		t.Fatal(err)
	}
	second, err := readOne(ctx, db, `SELECT id FROM mail_sync_runs WHERE active_key=?`, inbox)
	if err != nil || second == nil || second["id"] == first["id"] {
		t.Fatalf("INBOX update was dropped while the first sync was active: %+v (%v)", second, err)
	}
	stop()
	if err := <-peerDone; err != nil && err != io.EOF {
		t.Fatalf("IMAP connection did not close on application stop: %v", err)
	}
}

func serveIdleFixture(ctx context.Context, conn net.Conn, username string, newMail <-chan struct{}) error {
	reader := bufio.NewReader(conn)
	if _, err := io.WriteString(conn, "* OK [CAPABILITY IMAP4rev1 IDLE] ready\r\n"); err != nil {
		return err
	}
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return err
		}
		fields := strings.Fields(line)
		switch fields[1] {
		case "LOGIN":
			if strings.Trim(fields[2], `"`) != username {
				return fmt.Errorf("a mailbox excluding INBOX connected")
			}
			_, err = fmt.Fprintf(conn, "%s OK [CAPABILITY IMAP4rev1 IDLE] logged in\r\n", fields[0])
		case "EXAMINE":
			_, err = fmt.Fprintf(conn, "* 1 EXISTS\r\n* OK [UIDVALIDITY 1] valid\r\n%s OK [READ-ONLY] selected\r\n", fields[0])
		case "IDLE":
			if _, err = io.WriteString(conn, "+ idling\r\n"); err != nil {
				return err
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-newMail:
			}
			_, err = io.WriteString(conn, "* 2 EXISTS\r\n")
		default:
			return fmt.Errorf("unexpected IMAP command: %q", line)
		}
		if err != nil {
			return err
		}
	}
}
