package tsdatabase

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const postgresCaptureDSN = "NOCOBASE_TS_DATABASE_POSTGRES_DSN"

// Capture runs a packaging command with an isolated database when PostgreSQL is configured.
func Capture(ctx context.Context, cmd *exec.Cmd) (source []byte, result error) {
	dsn := os.Getenv(postgresCaptureDSN)
	if dsn == "" {
		return cmd.Output()
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("invalid %s", postgresCaptureDSN)
	}
	admin, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("cannot connect to the PostgreSQL packaging server")
	}
	defer admin.Close(context.Background())
	name := "nb_plugin_" + strings.ToLower(rand.Text())
	if _, err := admin.Exec(ctx, `CREATE DATABASE `+name+` TEMPLATE template0`); err != nil {
		return nil, fmt.Errorf("create PostgreSQL plugin capture database: %w", err)
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := admin.Exec(cleanup, `DROP DATABASE `+name+` WITH (FORCE)`); err != nil {
			result = errors.Join(result, fmt.Errorf("drop plugin capture database %s: %w", name, err))
		}
	}()
	_, secure := admin.PgConn().Conn().(*tls.Conn)
	settings, err := json.Marshal(map[string]any{"host": cfg.Host, "port": cfg.Port, "username": cfg.User, "password": cfg.Password, "database": name, "ssl": secure})
	if err != nil {
		return nil, err
	}
	cmd.Env = append(cmd.Environ(), postgresCaptureDSN+"=")
	cmd.Stdin = bytes.NewReader(settings)
	cmd.Args = append(cmd.Args, "--postgres")
	return cmd.Output()
}
