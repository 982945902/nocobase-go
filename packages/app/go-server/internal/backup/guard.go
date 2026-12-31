package backup

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"nocobase.local/server/internal/backup/lease"
)

// EnterRunningApplication acquires the same shared storage lease used by the
// application startup guard. Release it after all application work has stopped.
func EnterRunningApplication(ctx context.Context, storage string) (func() error, error) {
	release, err := lease.Try(ctx, filepath.Join(storage, ".nocobase-backup", "application.sqlite"), false)
	if err == nil && release == nil {
		err = failure("RESTORE_IN_PROGRESS", "The application is being restored. Retry after the restore finishes.", nil)
	}
	return release, err
}

// EnterStoppedApplication prevents application startup during offline maintenance.
func EnterStoppedApplication(ctx context.Context, storage string) (func() error, error) {
	release, err := lease.Try(ctx, filepath.Join(storage, ".nocobase-backup", "application.sqlite"), true)
	if err == nil && release == nil {
		err = problem("RESTORE_APP_RUNNING", "Stop the application and let active operations finish before restoring.")
	}
	return release, err
}

func guardStopped(ctx context.Context, storage string, listener func(context.Context) bool, connections []Connection, operation func() error) error {
	release, err := EnterStoppedApplication(ctx, storage)
	if err != nil {
		return err
	}
	defer release()
	if listener != nil && listener(ctx) {
		return problem("RESTORE_APP_RUNNING", "Stop the application and let active operations finish before restoring.")
	}
	if err := assertDatabasesIdle(ctx, connections); err != nil {
		return err
	}
	return operation()
}

func assertDatabasesIdle(ctx context.Context, connections []Connection) error {
	for _, conn := range connections {
		if conn.SchemaManagement == "external" {
			continue
		}
		var err error
		switch conn.Dialect {
		case "postgres":
			err = postgresIdle(ctx, conn)
		case "mysql":
			err = mysqlIdle(ctx, conn)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func runningListener(host string, port int, name, base string) func(context.Context) bool {
	return func(ctx context.Context) bool {
		switch host {
		case "", "0.0.0.0":
			host = "127.0.0.1"
		case "::":
			host = "::1"
		}
		if port == 0 {
			port = 13000
		}
		endpoint := "http://" + net.JoinHostPort(strings.Trim(host, "[]"), strconv.Itoa(port)) + strings.TrimRight(base, "/") + "/api/healthz"
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return false
		}
		client := http.Client{Timeout: time.Second, Transport: &http.Transport{DisableKeepAlives: true}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		res, err := client.Do(req)
		if err != nil {
			return false
		}
		defer res.Body.Close()
		if res.StatusCode != 200 || !strings.Contains(res.Header.Get("Content-Type"), "application/json") {
			return false
		}
		var health struct {
			App struct{ Name, BasePath string }
		}
		return json.NewDecoder(http.MaxBytesReader(nil, res.Body, 1<<20)).Decode(&health) == nil && health.App.Name == name && health.App.BasePath == base
	}
}
