package authsettings

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nocobase.local/server/internal/authentication"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/notification"
	"nocobase.local/server/internal/notifyproviders"
	"nocobase.local/server/internal/users"
)

func TestAccountMailersSwitchWithoutRestart(t *testing.T) {
	for _, dialect := range []string{"sqlite", "postgres"} {
		t.Run(dialect, func(t *testing.T) { accountMailersSwitch(t, dialect) })
	}
}

func accountMailersSwitch(t *testing.T, dialect string) {
	db := stockDatabase(t, dialect)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	results := make(chan string, 3)
	failures := make(chan error, 1)
	go func() {
		for i := 0; i < 3; i++ {
			conn, err := listener.Accept()
			if err != nil {
				failures <- err
				return
			}
			_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
			from, err := receiveSender(conn)
			conn.Close()
			if err != nil {
				failures <- err
				return
			}
			results <- from
		}
	}()
	dir := t.TempDir()
	input := fmt.Sprintf(`mailers:
  default: primary
  primary:
    provider: smtp
    host: 127.0.0.1
    port: %d
    from: primary@example.com
  secondary:
    provider: smtp
    host: 127.0.0.1
    port: %d
    from: secondary@example.com
`, listener.Addr().(*net.TCPAddr).Port, listener.Addr().(*net.TCPAddr).Port)
	path := filepath.Join(dir, "config.yml")
	if err := os.WriteFile(path, []byte(input), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.Options{Root: dir, ConfigPath: path, BaseEnv: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	registry := notification.NewRegistry()
	if err := registry.Register("smtp", notifyproviders.New()); err != nil {
		t.Fatal(err)
	}
	service := notification.New(db, registry, nil, notification.Options{AccountMailConfig: &cfg})
	defaultName, mailers, err := service.AccountMailers(t.Context())
	if err != nil || defaultName != "primary" || mailers["secondary"] != "smtp" {
		t.Fatalf("mail settings = %v %v %v", defaultName, mailers, err)
	}
	if available, err := service.CanSendAccountMail(t.Context()); err != nil || !available {
		t.Fatalf("mailer availability = %v %v", available, err)
	}
	send := func(want string, deliver func() error) {
		t.Helper()
		if err := deliver(); err != nil {
			t.Fatal(err)
		}
		select {
		case from := <-results:
			if !strings.Contains(from, want) {
				t.Fatalf("sender = %q, expected %q", from, want)
			}
		case err := <-failures:
			t.Fatal(err)
		case <-time.After(3 * time.Second):
			t.Fatal("SMTP delivery timed out")
		}
	}
	reset := func() error {
		return service.SendPasswordReset(t.Context(), authentication.AccountEmail{Email: "recipient@example.com", URL: "https://app.example/reset"})
	}
	send("primary@example.com", reset)
	paths := []string{resetPath + "mailer", invitationsPath}
	before, err := config.LoadStore(t.Context(), db, paths)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := config.UpdateStore(t.Context(), db, paths, before.Revision, "root", func(config.StoreSnapshot) (map[string]json.RawMessage, error) {
		return map[string]json.RawMessage{paths[0]: json.RawMessage(`"secondary"`), paths[1]: json.RawMessage(`"secondary"`)}, nil
	}); err != nil {
		t.Fatal(err)
	}
	send("secondary@example.com", reset)
	send("secondary@example.com", func() error {
		return service.SendInvitation(t.Context(), users.InvitationMail{To: "recipient@example.com", URL: "https://app.example/invite"})
	})
}

func receiveSender(conn net.Conn) (string, error) {
	reader := textproto.NewReader(bufio.NewReader(conn))
	write := func(line string) error { _, err := fmt.Fprint(conn, line+"\r\n"); return err }
	if err := write("220 local SMTP"); err != nil {
		return "", err
	}
	var sender string
	for {
		line, err := reader.ReadLine()
		if err != nil {
			return "", err
		}
		switch {
		case strings.HasPrefix(line, "MAIL FROM:"):
			sender = line
		case line == "DATA":
			if err := write("354 End with a dot"); err != nil {
				return "", err
			}
			if _, err := reader.ReadDotBytes(); err != nil {
				return "", err
			}
			return sender, write("250 accepted")
		}
		if err := write("250 OK"); err != nil {
			return "", err
		}
	}
}
