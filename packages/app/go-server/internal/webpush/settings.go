package webpush

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"

	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/secrets"
)

const defaultContact = "mailto:admin@example.com"

// SettingsFromConfig resolves deployment defaults, environment and the two live push settings.
func SettingsFromConfig(ctx context.Context, db *sql.DB, cfg config.Config) (Settings, error) {
	privateKey := cfg.Setting("push.privateKey")
	contact := cfg.Setting("push.contact")
	proxy := cfg.Setting("push.proxyUrl")
	limit := cfg.Setting("push.maxDevices")
	result := Settings{Contact: defaultContact, MaxDevices: defaultMaxDevices}
	result.PrivateKey, _ = privateKey.Value.(string)
	if value, ok := contact.Value.(string); ok {
		result.Contact = value
	}
	result.ProxyURL, _ = proxy.Value.(string)
	result.Channel, _ = cfg.Setting("push.channel").Value.(string)
	if limit.Value != nil {
		result.MaxDevices = 0
		switch value := limit.Value.(type) {
		case int:
			result.MaxDevices = value
		case float64:
			if value == math.Trunc(value) && value >= 1 && value <= min(float64(math.MaxInt), 1<<53-1) {
				result.MaxDevices = int(value)
			}
		}
	}
	if cfg.StoreEnabled() && db != nil {
		if err := applyPushOverrides(ctx, db, cfg, privateKey, contact, &result); err != nil {
			return Settings{}, err
		}
	}
	if result.PrivateKey != "" {
		if _, err := vapidKey(result.PrivateKey); err != nil {
			return Settings{}, err
		}
	}
	if !validContact(result.Contact) {
		return Settings{}, errors.New("invalid Web Push contact")
	}
	if _, err := pushProxy(result.ProxyURL); err != nil {
		return Settings{}, err
	}
	if result.MaxDevices < 1 || int64(result.MaxDevices) > 1<<53-1 {
		return Settings{}, errors.New("Web Push maxDevices must be a positive whole number")
	}
	return result, nil
}

func applyPushOverrides(ctx context.Context, db *sql.DB, cfg config.Config, privateKey, contact config.Setting, settings *Settings) error {
	rows, err := db.QueryContext(ctx, `SELECT "path", "value", "sealed_value" FROM "config_entries" WHERE "path" IN ('push.privateKey','push.contact')`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var path string
		var plain, sealed sql.NullString
		if err := rows.Scan(&path, &plain, &sealed); err != nil {
			return err
		}
		switch path {
		case "push.privateKey":
			if privateKey.Locked || privateKey.Source == "env" || !sealed.Valid {
				continue
			}
			keyring, err := secrets.New(cfg.SecretKeys, config.EntrySealingPurpose)
			if err != nil {
				return err
			}
			opened, err := keyring.Open(sealed.String, path)
			if errors.Is(err, secrets.ErrNotConfigured) {
				return err
			}
			if err == nil {
				var key string
				if json.Unmarshal([]byte(opened), &key) == nil {
					if _, keyErr := vapidKey(key); key == "" || keyErr == nil {
						settings.PrivateKey = key
					}
				}
			}
		case "push.contact":
			if contact.Locked || contact.Source == "env" || sealed.Valid || !plain.Valid {
				continue
			}
			var value string
			if json.Unmarshal([]byte(plain.String), &value) == nil && validContact(value) {
				settings.Contact = value
			}
		}
	}
	return rows.Err()
}
