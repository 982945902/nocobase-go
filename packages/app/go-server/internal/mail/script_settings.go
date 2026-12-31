package mail

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"unicode/utf16"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/config"
)

const (
	overviewSettings = "overview"
	createSettings   = "create"
	patchSettings    = "patch"
	deleteSettings   = "delete"
	runtimeSettings  = "runtime"
)

type mailSettings struct {
	name, revision, marker, secret string
	input                          obj
	stored                         map[string]any
	providers                      map[string]obj
	committed                      bool
}

func maskInvalidMailSecrets(data obj, allowed string) {
	for key, value := range data {
		if key != allowed && (mailSecretField(key) || (key == "username" && allowed != "password") || key == "accessToken" || key == "refreshToken") {
			data[key] = ""
			continue
		}
		switch nested := value.(type) {
		case obj:
			maskInvalidMailSecrets(nested, "")
		case []any:
			if len(nested) > 0 {
				data[key] = []any{nil}
			}
		}
	}
}

func (m *Metadata) ProtectBody(body []byte) []byte {
	if m.authorization != nil {
		return m.authorization.protect(body)
	}
	if m.connection != nil {
		return m.connection.protect(body)
	}
	op := m.scope.settings
	if op == "" {
		return body
	}
	if op == overviewSettings || op == deleteSettings {
		return nil
	}
	v := &m.settings
	if !json.Valid(body) {
		return []byte("!")
	}
	if json.Unmarshal(body, &v.input) != nil || v.input == nil {
		return []byte("null")
	}
	v.revision = text(v.input["revision"])
	if op == createSettings {
		v.name = text(v.input["name"])
	}
	key := "clientSecret"
	if op == runtimeSettings {
		key = "pushWebhookSecret"
	}
	maskInvalidMailSecrets(v.input, key)
	if raw, ok := v.input[key]; ok {
		x, valid := raw.(string)
		if op == runtimeSettings {
			valid = valid && webhookSecretPattern.MatchString(x)
		} else {
			x = strings.TrimSpace(x)
			valid = valid && x != "" && len(utf16.Encode([]rune(x))) <= 2048
		}
		if !valid {
			v.input[key] = ""
		} else if x != "[redacted]" || op == createSettings {
			v.secret = x
			v.marker = rand.Text() + rand.Text()
			v.input[key] = v.marker
		}
	}
	safe, _ := json.Marshal(v.input)
	return safe
}

func (m *Metadata) settingsCall(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	switch method {
	case "settings":
		return m.settingsSnapshot(ctx)
	case "messages":
		var query messageSelect
		group := []string{"providerType", "providerName", "status"}
		if json.Unmarshal(raw, &query) != nil || query.Table != metaAccounts || !slices.Equal(query.Group, group) || len(query.Columns) != 4 || query.Columns[3].Column != "*" || query.Columns[3].Alias != "count" || len(query.Filters) != 0 {
			return nil, errMetadataScope
		}
		for i, name := range group {
			if query.Columns[i].Column != name {
				return nil, errMetadataScope
			}
		}
		return readRows(ctx, m.db, `SELECT provider_type AS "providerType",provider_name AS "providerName",status,count(*) AS count FROM mail_accounts GROUP BY provider_type,provider_name,status`)
	case "saveSettings":
		if m.scope.settings == overviewSettings || m.settings.committed || m.settings.stored == nil {
			return nil, errMetadataScope
		}
		m.settings.committed = true
		result, err := m.updateSettings(ctx, raw)
		if err != nil {
			if api := apierror.Recognize(err); api != nil {
				return obj{"failure": api.Payload("")}, nil
			}
			return nil, err
		}
		return result, nil
	}
	return nil, errMetadataScope
}

func mailLeaves(path string, value any, visit func(string, any)) {
	if children, ok := value.(obj); ok {
		for k, v := range children {
			mailLeaves(path+"."+k, v, visit)
		}
		return
	}
	visit(path, value)
}

func setMailLeaf(root obj, path string, value any) {
	for {
		key, tail, more := strings.Cut(path, ".")
		if !more {
			if value == nil {
				delete(root, key)
			} else {
				root[key] = value
			}
			return
		}
		if object(root[key]) == nil {
			root[key] = obj{}
		}
		root = object(root[key])
		path = tail
	}
}

func mailSecretField(key string) bool {
	return key == "clientSecret" || key == "password" || key == "apiKey" || key == "secret" || key == "pushWebhookSecret"
}

func (m *Metadata) settingsSnapshot(ctx context.Context) (obj, error) {
	s := m.job.service
	cfg := s.Config
	v := &m.settings
	revision, store := "0", "none"
	v.stored = map[string]any{}
	if cfg.StoreEnabled() {
		store = "database"
		rows, err := readRows(ctx, s.sql, `SELECT m.revision::text AS revision,e.path,e.value::text AS value,e.sealed_value FROM config_meta m LEFT JOIN config_entries e ON e.path LIKE 'mail.%' WHERE m.id='store' ORDER BY e.path`)
		if err != nil || len(rows) == 0 {
			return nil, errors.New("mail configuration unavailable")
		}
		revision = text(rows[0]["revision"])
		for _, row := range rows {
			path := text(row["path"])
			if path == "" {
				continue
			}
			value, err := s.settingValue(path, row)
			if err != nil {
				return nil, err
			}
			v.stored[path] = value
		}
	}
	keys := map[string]bool{}
	for k := range runtimeDefaults {
		keys["mail."+k] = true
	}
	keys["mail.gmailPushAudience"] = true
	providers := map[string]bool{}
	var names []string
	add := func(name string) {
		if !providers[name] && providerNamePattern.MatchString(name) {
			providers[name] = true
			names = append(names, name)
		}
	}
	for _, name := range cfg.MailProviderOrder() {
		add(name)
	}
	declared := len(names)
	for name := range object(cfg.Setting("mail.providers").Value) {
		add(name)
	}
	slices.Sort(names[declared:])
	leaves := obj{}
	for path, value := range v.stored {
		mailLeaves(path, value, func(p string, x any) { leaves[p] = x })
	}
	var paths []string
	for path := range leaves {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	for _, path := range paths {
		if rest, ok := strings.CutPrefix(path, providerRoot); ok {
			name, _, _ := strings.Cut(rest, ".")
			add(name)
		}
	}
	for _, name := range names {
		prefix := providerRoot + name + "."
		for _, field := range []string{"type", "title", "enabled", "clientSecret", "password", "apiKey", "secret"} {
			keys[prefix+field] = true
		}
		for _, fields := range editableProviderFields {
			for _, field := range fields {
				keys[prefix+field] = true
			}
		}
	}
	effective := obj{"mail": obj{"providers": obj{}}, "app": obj{"publicOrigin": cfg.App.PublicOrigin}, "config": obj{"locked": cfg.Setting("config.locked").Value}}
	base, saved := obj{}, obj{}
	items := []obj{}
	v.providers = map[string]obj{}
	for path := range keys {
		prop := cfg.Setting(path)
		source, value := prop.Source, prop.Value
		stored, has := leaves[path]
		if has && source != "env" {
			source, value = "store", stored
		}
		field := strings.TrimPrefix(path, "mail.")
		if rest, ok := strings.CutPrefix(path, providerRoot); ok {
			name, f, _ := strings.Cut(rest, ".")
			field = f
			if value == nil {
				continue
			}
			if v.providers[name] == nil {
				v.providers[name] = obj{}
			}
			setMailLeaf(v.providers[name], field, value)
		}
		mask := func(val any) any {
			if val == nil {
				return nil
			}
			if mailSecretField(field) {
				if strings.TrimSpace(text(val)) == "" {
					return ""
				}
				if v.secret != "" && text(val) == v.secret {
					return v.marker
				}
				return "[redacted]"
			}
			switch val.(type) {
			case string, int, float64, bool, int64:
				return val
			}
			return nil
		}
		current := mask(value)
		setMailLeaf(effective, path, current)
		if has {
			setMailLeaf(saved, path, mask(stored))
		}
		initial := mask(prop.BaseValue)
		if initial == nil && !strings.HasPrefix(path, providerRoot) {
			initial = runtimeDefaults[field]
		}
		if initial != nil {
			setMailLeaf(base, path, initial)
		}
		edit := cfg.StoreEnabled() && !prop.Locked && (strings.HasPrefix(path, providerRoot) || runtimeWritable(field))
		item := obj{"path": path, "value": current, "source": source, "stored": has, "editable": edit}
		if initial != nil {
			item["baseValue"] = initial
		}
		if prop.Variable != "" {
			item["variable"] = prop.Variable
		}
		items = append(items, item)
	}
	return obj{"revision": revision, "store": store, "items": items, "settings": effective, "layers": obj{"defaults": base, "store": saved}, "fields": editableProviderFields, "writable": cfg.StoreEnabled() && !cfg.Setting("mail.providers").Locked, "order": names}, nil
}

func runtimeWritable(field string) bool {
	switch field {
	case "automaticSyncIntervalMs", "syncBatchSize", "logRetentionDays", "oauthReturnUrl", "pushEnabled", "pushWebhookUrl", "pushWebhookSecret":
		return true
	}
	return false
}

func (m *Metadata) updateSettings(ctx context.Context, raw json.RawMessage) (obj, error) {
	s := m.job.service
	v := &m.settings
	op := m.scope.settings
	var in struct {
		Actor, ExpectedRevision string
		Changes                 []struct {
			Op, Path string
			Value    any
		}
	}
	if json.Unmarshal(raw, &in) != nil || in.Actor != m.actor || in.ExpectedRevision == "" || in.ExpectedRevision != v.revision || len(in.Changes) > 32 {
		return nil, errMetadataScope
	}
	if err := s.checkWritable("mail"); err != nil {
		return nil, err
	}
	name := v.name
	if op == createSettings && name == "" && len(in.Changes) == 1 {
		name = strings.TrimPrefix(in.Changes[0].Path, providerRoot)
	}
	prefix := providerRoot + name
	if op != runtimeSettings && (!providerNamePattern.MatchString(name) || name == "constructor" || name == "prototype") {
		return nil, configFailure("CONFIG_PATH_INVALID", "Invalid provider name.")
	}
	if op != runtimeSettings {
		if err := s.checkWritable(prefix); err != nil {
			return nil, err
		}
	}
	if op == createSettings && (v.providers[name] != nil || len(in.Changes) != 1) {
		return nil, errMetadataScope
	}
	if (op == patchSettings || op == deleteSettings) && v.providers[name] == nil {
		return nil, errMetadataScope
	}
	changes := map[string]config.StoreChange{}
	desired := obj{}
	input := obj{}
	mailLeaves("", v.input, func(p string, x any) { input[strings.TrimPrefix(p, ".")] = x })
	if op == runtimeSettings {
		prefix = "mail"
		if minutes, ok := input["automaticSyncIntervalMinutes"]; ok {
			if n, ok := minutes.(float64); ok {
				minutes = n * 60000
			}
			input["automaticSyncIntervalMs"] = minutes
		}
	}
	for _, change := range in.Changes {
		switch {
		case op == deleteSettings:
			if change.Op != "unset" || change.Path != prefix || len(in.Changes) != 1 || s.Config.Setting(prefix).Value != nil {
				return nil, errMetadataScope
			}
			for path := range v.stored {
				if path == prefix || strings.HasPrefix(path, prefix+".") {
					if err := s.checkWritable(path); err != nil {
						return nil, err
					}
					changes[path] = config.StoreChange{}
				}
			}
			ctx = config.WithStoreCheck(ctx, func(row func(context.Context, string, ...any) *sql.Row) error {
				var used bool
				if err := row(ctx, "SELECT EXISTS(SELECT 1 FROM mail_accounts WHERE provider_name=?)", name).Scan(&used); err != nil {
					return err
				}
				if used {
					return refusal(apierror.FailedPrecondition, "MAIL_PROVIDER_IN_USE", "Accounts are still connected through this Provider.")
				}
				return nil
			})
		case op == createSettings:
			if change.Op != "set" || change.Path != prefix || object(change.Value) == nil {
				return nil, errMetadataScope
			}
			mailLeaves("", change.Value, func(p string, x any) { desired[strings.TrimPrefix(p, ".")] = x })
		default:
			field, ok := strings.CutPrefix(change.Path, prefix+".")
			if !ok || field == "" || change.Op != "set" && change.Op != "unset" {
				return nil, errMetadataScope
			}
			desired[field] = change.Value
		}
	}
	if op == deleteSettings && len(changes) == 0 {
		return nil, errMetadataScope
	}
	merged := obj{}
	mergeObject(merged, v.providers[name])
	typ := text(merged["type"])
	if op == createSettings {
		typ = text(desired["type"])
		if providerLabel(typ) == "" {
			return nil, errMetadataScope
		}
	}
	for field, value := range desired {
		path := prefix + "." + field
		if err := s.checkWritable(path); err != nil {
			return nil, err
		}
		original, ok := input[field]
		if !ok {
			return nil, errMetadataScope
		}
		if op == runtimeSettings {
			if !runtimeWritable(field) {
				return nil, errMetadataScope
			}
		} else if !(field == "type" && op == createSettings) && (!slices.Contains(editableProviderFields[typ], field) || !slices.Contains(strings.Fields("title enabled clientId clientSecret tenant pushTopicName quota.projectId quota.unitsPerUserPerMinute quota.unitsPerProjectPerMinute imap.host imap.port imap.secure imap.rejectUnauthorized smtp.host smtp.port smtp.secure smtp.rejectUnauthorized sentCopyMode sentFolder"), field)) {
			return nil, configFailure("CONFIG_INVALID", "This setting does not belong to the Provider type.")
		}
		if raw, ok := original.(string); ok && op != runtimeSettings {
			original = strings.TrimSpace(raw)
		}
		if field == "oauthReturnUrl" && value != nil && s.appURL(text(value)) == original {
			original = value
		}
		if value == nil && original != nil && encode(original) != encode(s.Config.Setting(path).BaseValue) && encode(original) != encode(runtimeDefaults[field]) {
			return nil, errMetadataScope
		}
		if value != nil && !reflect.DeepEqual(original, value) {
			return nil, errMetadataScope
		}
		var change config.StoreChange
		if value != nil {
			if field == "pushWebhookUrl" {
				u, err := url.Parse(text(value))
				base, e := url.Parse(s.Config.App.PublicOrigin)
				if err != nil || e != nil || u.Scheme != "https" || base.Scheme != u.Scheme || !strings.EqualFold(u.Host, base.Host) || u.Host == "" {
					return nil, configFailure("CONFIG_INVALID", "The webhook URL must use the public application origin.")
				}
			}
			if mailSecretField(field) {
				if v.marker == "" || value != v.marker {
					return nil, errMetadataScope
				}
				value = v.secret
				if !s.storeKeys.Ready() {
					return nil, configFailure("CONFIG_SECRET_REQUIRES_SEALED_STORE", "A secrets key is required.")
				}
				sealed, err := s.storeKeys.Seal(encode(value), path)
				if err != nil {
					return nil, err
				}
				change.SealedValue = sealed
			} else {
				change.Value = json.RawMessage(encode(value))
			}
		} else {
			value = s.Config.Setting(path).Value
		}
		if op != runtimeSettings {
			setMailLeaf(merged, field, value)
		}
		changes[path] = change
	}
	if (op == createSettings || op == patchSettings) && providerLabel(typ) != "" {
		if typ != "imap-smtp" && (text(merged["clientId"]) == "" || text(merged["clientSecret"]) == "") {
			return nil, configFailure("CONFIG_INVALID", "OAuth client ID and secret are required.")
		}
		if _, err := s.transport(merged); err != nil {
			return nil, configFailure("CONFIG_INVALID", "Invalid mail provider settings.")
		}
	}
	paths := make([]string, 0, len(changes))
	for path := range changes {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	if _, err := config.UpdateStoreEntries(ctx, s.DB, paths, v.revision, m.actor, func(snapshot config.StoreSnapshot) (map[string]config.StoreChange, error) { return changes, nil }); err != nil {
		return nil, err
	}
	result := settingsEffect(paths, s)
	snapshot, err := m.settingsSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	result["snapshot"] = snapshot
	return result, nil
}
