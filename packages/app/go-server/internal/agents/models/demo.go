package models

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/secrets"
)

const DemoServiceName = "demo-model"

// DemoEndpoint addresses only the demo model API on the application's own listener.
func DemoEndpoint(h *host.Host) (string, string, error) {
	server := h.Config.Server
	name := strings.Trim(server.Host, "[]")
	switch name {
	case "", "0.0.0.0", "::", "localhost":
		name = "127.0.0.1"
	default:
		ip, err := netip.ParseAddr(name)
		if err != nil || !ip.IsLoopback() {
			return "", "", fmt.Errorf("the demo model listener must be reachable on a loopback address")
		}
	}
	port := server.Port
	if port == 0 {
		port = 13000
	}
	address := net.JoinHostPort(name, strconv.Itoa(port))
	return "http://" + address + strings.TrimRight(h.Config.App.PublicBasePath, "/") + "/api/demoMode/models/v1", address, nil
}

// ProvisionDemoService manages the catalog row tied to the demo deployment's model.
// This is a startup operation for installed demo and Agents plugins.
func ProvisionDemoService(ctx context.Context, h *host.Host, name, baseURL, key string, enabled bool) (string, error) {
	if !h.Config.HasPlugin("demo-mode") || !h.Config.HasPlugin("agents") {
		return "", fmt.Errorf("the demo model requires the demo-mode and agents plugins")
	}
	tx, err := h.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if err := lockSettings(ctx, h.DB, tx, "models"); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE "demo_mode_model" SET "model_key"="model_key" WHERE "id"='default'`); err != nil {
		return "", err
	}
	var bound sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT "model_service" FROM "demo_mode_model" WHERE "id"='default'`).Scan(&bound); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if !enabled {
		if bound.Valid && bound.String == name {
			if _, err := tx.ExecContext(ctx, `UPDATE "ag_model_services" SET "enabled"=?,"updated_at"=? WHERE "name"=?`, false, now(), name); err != nil {
				return "", err
			}
			if err := ensureDefault(ctx, h.DB, tx); err != nil {
				return "", err
			}
		}
		return name, tx.Commit()
	}
	check, _, err := DemoEndpoint(h)
	if err != nil || check != baseURL || key == "" {
		return "", fmt.Errorf("invalid application demo model endpoint")
	}
	keys, err := keyring(h)
	if err != nil {
		return "", err
	}
	if bound.Valid {
		name = bound.String
	} else {
		base := name
		for index := 2; ; index++ {
			var used bool
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM "ag_model_services" WHERE "name"=?`, name).Scan(&used); err != nil {
				return "", err
			}
			if !used {
				break
			}
			name = base + "-" + strconv.Itoa(index)
		}
	}
	sealed, err := saveKey(keys, name, &key)
	if err != nil {
		return "", err
	}
	models, err := json.Marshal([]modelInput{{Value: "demo-chat", Label: "Demo chat", Kind: chat}})
	if err != nil {
		return "", err
	}
	stamp := now()
	if !bound.Valid {
		query := `INSERT INTO "ag_model_services" ("name","title","provider","base_url","api_key_encrypted","enabled","models","sort","created_at","updated_at") VALUES (?,'Demo model','openai-compatible',?,?,?,?,0,?,?)`
		result, err := tx.ExecContext(ctx, query, name, baseURL, sealed, true, string(models), stamp, stamp)
		if err != nil {
			return "", err
		}
		if count, err := result.RowsAffected(); err != nil || count != 1 {
			return "", fmt.Errorf("the configured model service name %q is already in use", name)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE "demo_mode_model" SET "model_service"=? WHERE "id"='default' AND "model_service" IS NULL`, name); err != nil {
			return "", err
		}
	} else {
		result, err := tx.ExecContext(ctx, `UPDATE "ag_model_services" SET "base_url"=?,"api_key_encrypted"=?,"enabled"=?,"models"=?,"updated_at"=? WHERE "name"=? AND "provider"='openai-compatible'`, baseURL, sealed, true, string(models), stamp, name)
		if err != nil {
			return "", err
		}
		if count, err := result.RowsAffected(); err != nil || count != 1 {
			return "", fmt.Errorf("the persisted demo model service %q is unavailable", name)
		}
	}
	if err := ensureDefault(ctx, h.DB, tx); err != nil {
		return "", err
	}
	return name, tx.Commit()
}

func demoModelSelection(ctx context.Context, h *host.Host) (Selection, bool, error) {
	if !h.Config.HasPlugin("demo-mode") || h.Config.Setting("demoMode.enabled").Value != true {
		return Selection{}, false, nil
	}
	var raw []byte
	if err := h.DB.QueryRowContext(ctx, `SELECT "value" FROM "demo_mode_configuration" WHERE "id"='default'`).Scan(&raw); err != nil {
		return Selection{}, true, err
	}
	var policy struct{ Chat struct{ Enabled *bool } }
	if err := json.Unmarshal(raw, &policy); err != nil {
		return Selection{}, true, err
	}
	if policy.Chat.Enabled != nil && !*policy.Chat.Enabled {
		return Selection{}, true, modelFailure("config", "unexpected", "Online demo chat is disabled.")
	}
	var name sql.NullString
	err := h.DB.QueryRowContext(ctx, `SELECT "model_service" FROM "demo_mode_model" WHERE "id"='default'`).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) || err == nil && name.String == "" {
		return Selection{}, true, modelFailure("config", "unexpected", "The simulated model is unavailable in this demo.")
	}
	return Selection{ProviderID: name.String, ModelID: "demo-chat"}, true, err
}

func openHostConnection(ctx context.Context, h *host.Host, s service, keys secrets.Keyring) (connection, error) {
	c, err := openConnection(s, keys)
	if err != nil || !h.Config.HasPlugin("demo-mode") || h.Config.Setting("demoMode.enabled").Value != true {
		return c, err
	}
	refused := modelFailure("config", "unexpected", "Only the simulated model is available in this demo.")
	if s.Provider != "openai-compatible" || s.BaseURL == nil || c.key == "" {
		return c, refused
	}
	baseURL, address, err := DemoEndpoint(h)
	if err != nil || *s.BaseURL != baseURL {
		return c, refused
	}
	var key string
	err = h.DB.QueryRowContext(ctx, `SELECT "model_key" FROM "demo_mode_model" WHERE "id"='default' AND "model_service"=?`, s.Name).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) || err == nil && key != c.key {
		return c, refused
	}
	if err != nil {
		return c, err
	}
	transport := &http.Transport{
		DisableKeepAlives: true, ResponseHeaderTimeout: 30 * time.Second, MaxResponseHeaderBytes: 1 << 20,
		DialContext: func(ctx context.Context, network, target string) (net.Conn, error) {
			if target != address {
				return nil, fmt.Errorf("invalid demo model destination")
			}
			return (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, network, address)
		},
	}
	c.demoClient = &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return c, nil
}
