package runner

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"strings"
	"time"
)

// The helper relays Git data, not a signing socket. Only the worker has deployment keys.
func (b *gitBroker) serveSSH(ctx context.Context, w http.ResponseWriter, args []string) {
	identity, cmd := b.sshRequest(args)
	if identity == nil || ctx.Err() != nil {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	conn.SetDeadline(time.Time{})
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	if _, err = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: git-ssh\r\n\r\n"); err != nil {
		return
	}
	stream := httputil.NewChunkedWriter(conn)
	result := identity.relay(ctx, cmd, rw.Reader, stream)
	if stream.Close() == nil {
		fmt.Fprintf(conn, "\r\n%s\n", string(result))
	}
}

func (k *sshIdentity) relay(ctx context.Context, command string, in io.Reader, out io.Writer) sshFailure {
	client, err := k.connect(ctx)
	if err != nil {
		var failure sshFailure
		if errors.As(err, &failure) {
			return failure
		}
		return sshConnect
	}
	defer client.Close()
	stop := context.AfterFunc(ctx, func() { client.Close() })
	defer stop()
	session, err := client.NewSession()
	if err != nil {
		return sshConnect
	}
	defer session.Close()
	input, err := session.StdinPipe()
	if err != nil {
		return sshConnect
	}
	session.Stdout = out
	if err = session.Start(command); err != nil {
		return sshAuth
	}
	go func() { _, _ = io.Copy(input, in); input.Close() }()
	if err = session.Wait(); err != nil {
		if strings.HasPrefix(command, "git-receive-pack ") {
			return sshPush
		}
		return sshAuth
	}
	return ""
}

func GitSSH(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	socket, nonce := os.Getenv(gitSocketEnv), os.Getenv(gitNonceEnv)
	if socket == "" || nonce == "" {
		return sshAuth
	}
	conn, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "unix", socket)
	if err != nil {
		return sshAuth
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	body, err := json.Marshal(helperRequest{Action: "ssh", Args: args})
	if err != nil {
		return sshAuth
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://unix/", bytes.NewReader(body))
	if err != nil {
		return sshAuth
	}
	request.Header.Set("X-Run-Nonce", nonce)
	request.Header.Set("Connection", "Upgrade")
	request.Header.Set("Upgrade", "git-ssh")
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if request.Write(conn) != nil {
		return sshAuth
	}
	r := bufio.NewReader(conn)
	resp, err := http.ReadResponse(r, request)
	if err != nil {
		return sshAuth
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		return sshAuth
	}
	conn.SetDeadline(time.Time{})
	go func() { _, _ = io.Copy(conn, in); conn.(*net.UnixConn).CloseWrite() }()
	if _, err = io.Copy(out, httputil.NewChunkedReader(r)); err != nil {
		return sshConnect
	}
	if line, err := r.ReadString('\n'); err != nil || line != "\r\n" {
		return sshConnect
	}
	line, err := r.ReadString('\n')
	if err != nil {
		return sshConnect
	}
	switch code := sshFailure(strings.TrimSuffix(line, "\n")); code {
	case "":
		return nil
	case sshAuth, sshPin, sshConnect, sshPush:
		return code
	default:
		return sshConnect
	}
}
