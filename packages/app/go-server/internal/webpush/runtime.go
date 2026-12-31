package webpush

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/secrets"
)

const privateKeyPath = "push.privateKey"
const contactPath = "push.contact"

func (s *Service) RuntimeSettings(ctx context.Context, canConfigure bool, snapshot config.StoreSnapshot) (map[string]any, error) {
	settings, err := s.settings(ctx)
	if err != nil {
		return nil, err
	}
	render := func(path, label, input string, value any) map[string]any {
		setting := s.cfg.Setting(path)
		source := "default"
		field := map[string]any{"key": path, "label": label, "input": input, "value": value}
		switch setting.Source {
		case "env":
			source = "environment"
			field["variable"] = setting.Variable
		case "deployment":
			source = "config"
		}
		if entry, ok := snapshot.Entries[path]; ok && s.cfg.StoreEnabled() && !setting.Locked && source != "environment" && entry.Sealed == (input == "secret") {
			source = "store"
		}
		field["source"] = source
		field["editable"] = canConfigure && s.cfg.StoreEnabled() && !setting.Locked && source != "environment"
		return field
	}
	private := render(privateKeyPath, "VAPID private key", "secret", settings.PrivateKey != "")
	private["generate"] = "p256PrivateKey"
	contact := render(contactPath, "Contact", "text", settings.Contact)
	contact["placeholder"] = "mailto:ops@example.org"
	return map[string]any{"key": "push", "title": "Browser push", "settings": []map[string]any{private, contact}}, nil
}

func (s *Service) ApplyRuntimeSetting(key string, value any) (config.StoreChange, error) {
	var change config.StoreChange
	if key != privateKeyPath && key != contactPath {
		return change, invalidField(key, "Unknown browser push setting.")
	}
	if !s.cfg.StoreEnabled() {
		return change, apierror.New(apierror.Options{Status: apierror.FailedPrecondition, Domain: "config", Reason: "CONFIG_STORE_DISABLED", Message: "The configuration store is disabled."})
	}
	if s.cfg.Setting(key).Locked {
		return change, apierror.New(apierror.Options{Status: apierror.FailedPrecondition, Domain: "config", Reason: "CONFIG_PATH_NOT_WRITABLE", Message: "This configuration setting is locked."})
	}
	if value == nil {
		return change, nil
	}
	text, ok := value.(string)
	if !ok {
		return change, invalidField(key, "Expected a string.")
	}
	if key == contactPath {
		if !validContact(text) {
			return change, invalidField(key, "Expected a mailto address or HTTPS URL.")
		}
		change.Value, _ = json.Marshal(text)
		return change, nil
	}
	if _, err := vapidKey(text); err != nil {
		return change, invalidField(key, "Expected a valid 32-byte P-256 private key.")
	}
	ring, err := secrets.New(s.cfg.SecretKeys, config.EntrySealingPurpose)
	if err != nil {
		return change, err
	}
	if !ring.Ready() {
		return change, apierror.New(apierror.Options{Status: apierror.FailedPrecondition, Domain: "config", Reason: "CONFIG_SECRET_REQUIRES_SEALED_STORE", Message: "Configure a secrets key before saving a VAPID private key."})
	}
	plain, _ := json.Marshal(text)
	change.SealedValue, err = ring.Seal(string(plain), key)
	return change, err
}

func (s *Service) SummaryContext(ctx context.Context, _ string, _ map[string]any) ([]map[string]any, error) {
	settings, err := s.settings(ctx)
	if err != nil {
		return nil, err
	}
	state := "unset"
	if settings.PrivateKey != "" {
		state = "set"
	}
	contact := ""
	if address, ok := strings.CutPrefix(settings.Contact, "mailto:"); ok {
		mailbox, host, ok := strings.Cut(address, "@")
		if ok && mailbox != "" {
			contact = "mailto:" + string([]rune(mailbox)[0]) + "***@" + host
		}
	} else if addr, err := url.Parse(settings.Contact); err == nil && addr.Host != "" {
		contact = addr.Scheme + "://" + addr.Host
	}
	proxy := ""
	if addr, err := pushProxy(settings.ProxyURL); err == nil && addr != nil {
		proxy = addr.Scheme + "://" + addr.Host
	}
	summary := func(label, value string) map[string]any {
		view := map[string]any{"label": label, "value": value}
		if value == "" {
			view["status"] = "unset"
		}
		return view
	}
	return []map[string]any{
		{"label": "VAPID private key", "value": "••••••", "status": state},
		summary("Contact", contact), summary("Proxy", proxy),
	}, nil
}
