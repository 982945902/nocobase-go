package notification

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"maps"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"unicode"
	"unicode/utf16"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/config"
)

const scriptNamedSettingsKey = "notification.scriptNamedEntries"
const scriptChannelSection = "notification.channels"
const scriptSecretMarker = "__nocobase_notice_secret_v1_"

var scriptAccountRefs = []string{
	"auth.passwordReset.enabled", "auth.passwordReset.mailer", "auth.passwordReset.emailChannel",
	"auth.emailAndPassword.requireEmailVerification", "users.invitations.mailer", "users.invitations.emailChannel",
}

var scriptMailerFields = map[string][]string{
	"smtp":   {"provider", "enabled", "host", "port", "secure", "auth.user", "auth.pass", "from", "replyTo"},
	"resend": {"provider", "enabled", "apiKey", "from", "replyTo"},
}

var scriptBuiltinFields = map[string][]string{
	"email":            {"mailer"},
	"smtp":             {"host", "port", "secure", "auth.user", "auth.pass", "from", "replyTo"},
	"resend":           {"apiKey", "from", "replyTo"},
	"sms":              {"service", "signName", "templates.*.templateId", "templates.*.params.*", "aliyun.accessKeyId", "aliyun.accessKeySecret", "aliyun.endpoint", "aliyun.regionId", "tencent.secretId", "tencent.secretKey", "tencent.sdkAppId", "tencent.region", "tencent.endpoint"},
	"feishu-webhook":   {"webhookUrl", "secret"},
	"dingtalk-webhook": {"webhookUrl", "secret"},
	"wecom-webhook":    {"webhookUrl"},
	"web-push":         {},
	"in-app":           {},
}

type scriptNoticeObject = map[string]any

type scriptNoticeField struct {
	Path     string `json:"path"`
	Writable bool   `json:"writable"`
}

type scriptNoticeVariant struct {
	Fields []scriptNoticeField `json:"fields"`
}

type scriptNoticeGroup struct {
	Path          string                         `json:"path"`
	Discriminator string                         `json:"discriminator"`
	KeyPattern    string                         `json:"keyPattern"`
	Writable      bool                           `json:"writable"`
	Reserved      []string                       `json:"reserved"`
	Protected     []string                       `json:"protected"`
	Variants      map[string]scriptNoticeVariant `json:"variants"`
}

type scriptNoticeChange struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value any    `json:"value"`
}

type scriptNoticeSecret struct {
	path  string
	value string
}

type scriptNoticeSecretsKey struct{}

type scriptNoticeSecrets struct {
	revision string
	markers  map[string]scriptNoticeSecret
}

func scriptNoticeProblem(status apierror.Status, reason, message string) error {
	return apierror.New(apierror.Options{Status: status, Domain: "config", Reason: reason, Message: message})
}

func scriptNoticeInvalid() error {
	return scriptNoticeProblem(apierror.InvalidArgument, "CONFIG_INVALID", "The notification configuration is invalid.")
}

func scriptNoticeLocked() error {
	return scriptNoticeProblem(apierror.FailedPrecondition, "CONFIG_PATH_NOT_WRITABLE", "This configuration setting is locked or cannot be changed here.")
}

func scriptNoticeConflict(current string) error {
	return apierror.New(apierror.Options{Status: apierror.Aborted, Domain: "config", Reason: "CONFIG_REVISION_CONFLICT", Message: "The configuration store revision changed. Read it and retry.", Metadata: map[string]any{"current": current}})
}

func scriptNoticeRecord(value any) scriptNoticeObject {
	result, _ := value.(scriptNoticeObject)
	return result
}

func scriptNoticeSegment(segment string) bool {
	return segment != "" && segment != "__proto__" && segment != "prototype" && segment != "constructor" && !strings.ContainsAny(segment, ".\x00")
}

func scriptNoticeEntryName(name string) bool {
	return channelName.MatchString(name) && scriptNoticeSegment(name)
}

func scriptNoticeWalk(values scriptNoticeObject, root string, visit func(string, any)) {
	for _, name := range keys(values) {
		if !scriptNoticeSegment(name) {
			continue
		}
		path := name
		if root != "" {
			path = root + "." + name
		}
		value := values[name]
		if child, ok := value.(scriptNoticeObject); ok {
			scriptNoticeWalk(child, path, visit)
		} else {
			visit(path, value)
		}
	}
}

func scriptNoticeMerge(lower, higher scriptNoticeObject) scriptNoticeObject {
	result := make(scriptNoticeObject, len(lower)+len(higher))
	maps.Copy(result, lower)
	for key, value := range higher {
		if child, ok := value.(scriptNoticeObject); ok {
			value = scriptNoticeMerge(scriptNoticeRecord(result[key]), child)
		}
		result[key] = value
	}
	return result
}

func (s *Service) scriptNoticeSetting(path string) config.Setting {
	if cfg := s.options.AccountMailConfig; cfg != nil {
		return cfg.Setting(path)
	}
	return config.Setting{Source: "defaults"}
}

func (s *Service) scriptNoticeStoreEnabled() bool {
	return s.options.AccountMailConfig == nil || s.options.AccountMailConfig.StoreEnabled()
}

func (s *Service) scriptNoticePaths() []string {
	paths := []string{settingsPath, "users.invitations.mailer"}
	if s.scriptNoticePush() != nil {
		paths = append(paths, pushRuntimeKeys...)
	}
	return paths
}

func (s *Service) scriptNoticePush() pushRuntimeSettings {
	push, _ := s.registry.transport("web-push").(pushRuntimeSettings)
	return push
}

func scriptNoticeRuntimePath(path string) bool {
	if path == maxAttemptsKey || path == retryIntervalKey {
		return true
	}
	action, ok := strings.CutPrefix(path, ratePrefix)
	return ok && rateDefaults[action] != 0
}

func scriptNoticeMatch(pattern, value string) bool {
	parts := strings.Split(pattern, ".")
	actual := strings.Split(value, ".")
	if len(parts) != len(actual) {
		return false
	}
	for i, part := range parts {
		if part != "*" && part != actual[i] {
			return false
		}
	}
	return true
}

// The built-in descriptors cover native transports. Installed variants supply extension fields and sensitivity.
func (s *Service) scriptNoticeGroups() []scriptNoticeGroup {
	channels := scriptNoticeGroup{Path: scriptChannelSection, Discriminator: "type", KeyPattern: `^[A-Za-z][A-Za-z0-9_-]*$`, Writable: true, Reserved: []string{}, Protected: []string{"inbox"}, Variants: map[string]scriptNoticeVariant{}}
	mailers := scriptNoticeGroup{Path: "mailers", Discriminator: "provider", KeyPattern: channels.KeyPattern, Writable: true, Reserved: []string{"default"}, Protected: []string{}, Variants: map[string]scriptNoticeVariant{}}
	for provider, fields := range scriptMailerFields {
		variant := scriptNoticeVariant{Fields: []scriptNoticeField{}}
		for _, field := range fields {
			variant.Fields = append(variant.Fields, scriptNoticeField{field, true})
		}
		mailers.Variants[provider] = variant
	}
	for _, kind := range s.registry.allTypes() {
		variant := scriptNoticeVariant{Fields: []scriptNoticeField{{"enabled", true}}}
		builtins := scriptBuiltinFields[kind]
		declared := fields(s.registry.metadata(kind))
		for _, field := range builtins {
			variant.Fields = append(variant.Fields, scriptNoticeField{field, true})
		}
		for _, key := range keys(declared) {
			if key != "enabled" && !slices.Contains(builtins, key) && kind != "email" {
				variant.Fields = append(variant.Fields, scriptNoticeField{key, declared[key]["input"] != "readonly"})
			}
		}
		channels.Variants[kind] = variant
	}
	if cfg := s.options.AccountMailConfig; cfg != nil {
		for _, binding := range cfg.PluginVariants() {
			if binding.Path() != scriptChannelSection || binding.By != "type" {
				continue
			}
			variant := channels.Variants[binding.Variant]
			for _, field := range binding.Fields {
				if !slices.ContainsFunc(variant.Fields, func(item scriptNoticeField) bool { return item.Path == field }) {
					variant.Fields = append(variant.Fields, scriptNoticeField{field, slices.Contains(binding.Writable, field)})
				}
			}
			channels.Variants[binding.Variant] = variant
			for _, name := range binding.Reserved {
				if !slices.Contains(channels.Reserved, name) {
					channels.Reserved = append(channels.Reserved, name)
				}
			}
		}
	}
	return []scriptNoticeGroup{channels, mailers}
}

func scriptNoticeNamedPath(path string) (section, name, field string) {
	for _, group := range []string{scriptChannelSection, "mailers"} {
		if tail, ok := strings.CutPrefix(path, group+"."); ok {
			name, field, _ = strings.Cut(tail, ".")
			return group, name, field
		}
	}
	return "", "", ""
}

func (s *Service) scriptNoticeSensitive(path, kind string) bool {
	if path == "push.privateKey" {
		return true
	}
	section, _, field := scriptNoticeNamedPath(path)
	if section == "" || field == "" {
		return false
	}
	if section == scriptChannelSection {
		if fields(s.registry.metadata(kind))[field]["input"] == "secret" {
			return true
		}
		if cfg := s.options.AccountMailConfig; cfg != nil {
			for _, v := range cfg.PluginVariants() {
				if v.Path() != section || kind != "" && kind != v.Variant {
					continue
				}
				if slices.ContainsFunc(v.Secret, func(secret string) bool {
					return field == secret || strings.HasPrefix(field, secret+".") || v.Aliases[field] == secret
				}) {
					return true
				}
			}
		}
	}
	for part := range strings.SplitSeq(field, ".") {
		switch strings.ToLower(part) {
		case "apikey", "accesskeyid", "accesskeysecret", "credential", "credentials", "pass", "password", "privatekey", "secret", "secretid", "secretkey", "token", "authorization", "webhookurl":
			return true
		}
	}
	return false
}

func scriptNoticeUnsafeURL(value string) bool {
	// A public destination can be shown only if it carries no URL userinfo or query credentials.
	if !strings.Contains(value, "://") {
		return false
	}
	u, err := url.Parse(value)
	return err != nil || u.User != nil || u.RawQuery != "" || u.Fragment != ""
}

func (s *Service) scriptNoticeBase() scriptNoticeObject {
	result := scriptNoticeObject{}
	for name, channel := range s.options.Channels {
		if scriptNoticeEntryName(name) {
			setField(result, scriptChannelSection+"."+name, scriptNoticeChannel(channel))
		}
	}
	// Disabled configured entries may omit the selector and are omitted by the native sender's startup map.
	for name, value := range scriptNoticeRecord(s.scriptNoticeSetting(scriptChannelSection).Value) {
		path := scriptChannelSection + "." + name
		if scriptNoticeEntryName(name) && fieldValue(result, path) == nil && scriptNoticeRecord(value) != nil {
			setField(result, path, value)
		}
	}
	for name, value := range scriptNoticeRecord(s.scriptNoticeSetting("mailers").Value) {
		if name == "default" || scriptNoticeEntryName(name) {
			setField(result, "mailers."+name, value)
		}
	}
	for _, path := range []string{jobsSetting, "jobs.default", "jobs.backends"} {
		setField(result, path, s.scriptNoticeSetting(path).Value)
	}
	withDefault := func(path string, fallback any) {
		value := s.scriptNoticeSetting(path).Value
		if value == nil {
			value = fallback
		}
		setField(result, path, value)
	}
	withDefault(maxAttemptsKey, 1)
	withDefault(retryIntervalKey, 5000)
	for action, maximum := range rateDefaults {
		path := ratePrefix + action
		withDefault(path+".max", maximum)
		withDefault(path+".windowMs", 60000)
	}
	if s.scriptNoticePush() != nil {
		withDefault("push.privateKey", nil)
		withDefault("push.contact", "mailto:admin@example.com")
	}
	for _, path := range scriptAccountRefs {
		setField(result, path, s.scriptNoticeSetting(path).Value)
	}
	for _, path := range []string{"auth.email", "auth.emailVerification.sendVerificationEmail"} {
		if s.scriptNoticeSetting(path).Value != nil {
			setField(result, path, true) // The mailer contributor checks presence only.
		}
	}
	return result
}

func scriptNoticeChannel(channel Channel) scriptNoticeObject {
	entry := maps.Clone(channel.Config)
	if entry == nil {
		entry = scriptNoticeObject{}
	}
	if channel.Type != "" {
		entry["type"] = channel.Type
	}
	if !channel.Enabled || entry["enabled"] != nil {
		entry["enabled"] = channel.Enabled
	}
	return entry
}

func scriptNoticeNamedStore(data storedSettings) scriptNoticeObject {
	stored := scriptNoticeObject{}
	for name, channel := range data.Channels {
		if scriptNoticeEntryName(name) {
			entry := scriptNoticeChannel(channel)
			entry["enabled"] = channel.Enabled
			setField(stored, scriptChannelSection+"."+name, entry)
		}
	}
	for name, mailer := range data.Mailers {
		if scriptNoticeEntryName(name) && name != "default" {
			setField(stored, "mailers."+name, mailer)
		}
	}
	if data.DefaultMailer != "" {
		setField(stored, "mailers.default", data.DefaultMailer)
	}
	return scriptNoticeMerge(stored, scriptNoticeRecord(data.Values[scriptNamedSettingsKey]))
}

func (s *Service) scriptNoticeStored(data storedSettings, snapshot config.StoreSnapshot) scriptNoticeObject {
	stored := scriptNoticeNamedStore(data)
	for path, value := range data.Values {
		if scriptNoticeRuntimePath(path) {
			setField(stored, path, value)
		}
	}
	for _, path := range []string{"push.privateKey", "push.contact", "users.invitations.mailer"} {
		entry, exists := snapshot.Entries[path]
		if !exists || strings.HasPrefix(path, "push.") && s.scriptNoticePush() == nil {
			continue
		}
		if entry.Sealed && path == "push.privateKey" {
			setField(stored, path, config.Redacted)
		} else if !entry.Sealed && path != "push.privateKey" {
			var value string
			if json.Unmarshal(entry.Value, &value) == nil && value != "" {
				setField(stored, path, value)
			}
		}
	}
	return stored
}

func (s *Service) scriptNoticeEffective(base, store scriptNoticeObject) scriptNoticeObject {
	result := scriptNoticeMerge(nil, base)
	if s.scriptNoticeStoreEnabled() {
		scriptNoticeWalk(store, "", func(path string, value any) {
			setting := s.scriptNoticeSetting(path)
			if setting.Source != "env" && !setting.Locked {
				setField(result, path, value)
			}
		})
	}
	return result
}

// materializeScriptSettings lets the native delivery and mailer capabilities read named-entry patches.
// Keep the original decoded data in writers so their next unrelated update cannot rewrite the overlays.
func (s *Service) materializeScriptSettings(data storedSettings) storedSettings {
	overlays := scriptNoticeRecord(data.Values[scriptNamedSettingsKey])
	if len(overlays) == 0 || !s.scriptNoticeStoreEnabled() {
		return data
	}
	effective := s.scriptNoticeEffective(s.scriptNoticeBase(), overlays)
	data.Channels = maps.Clone(data.Channels)
	if data.Channels == nil {
		data.Channels = map[string]Channel{}
	}
	data.Mailers = maps.Clone(data.Mailers)
	if data.Mailers == nil {
		data.Mailers = map[string]map[string]any{}
	}
	for name := range scriptNoticeRecord(fieldValue(overlays, scriptChannelSection)) {
		entry := scriptNoticeRecord(fieldValue(effective, scriptChannelSection+"."+name))
		data.Channels[name] = Channel{Name: name, Type: text(entry["type"]), Enabled: entry["enabled"] != false, Config: entry}
	}
	for name := range scriptNoticeRecord(overlays["mailers"]) {
		if name == "default" {
			data.DefaultMailer = text(fieldValue(effective, "mailers.default"))
		} else {
			data.Mailers[name] = scriptNoticeRecord(fieldValue(effective, "mailers."+name))
		}
	}
	return data
}

func (s *Service) scriptNoticeKind(values scriptNoticeObject, path string) string {
	section, name, _ := scriptNoticeNamedPath(path)
	if section == "" {
		return ""
	}
	key := "type"
	if section == "mailers" {
		key = "provider"
	}
	return text(fieldValue(values, section+"."+name+"."+key))
}

func (s *Service) scriptNoticeWritable(groups []scriptNoticeGroup, effective scriptNoticeObject, path string) bool {
	if path == maxAttemptsKey || path == retryIntervalKey || path == "mailers.default" {
		return true
	}
	if key, leaf, ok := strings.Cut(strings.TrimPrefix(path, ratePrefix), "."); strings.HasPrefix(path, ratePrefix) && ok && rateDefaults[key] > 0 {
		return leaf == "max" || leaf == "windowMs"
	}
	if slices.Contains(pushRuntimeKeys, path) {
		return s.scriptNoticePush() != nil
	}
	section, name, field := scriptNoticeNamedPath(path)
	if !scriptNoticeEntryName(name) || field == "" {
		return false
	}
	for _, group := range groups {
		if group.Path != section || slices.Contains(group.Reserved, name) {
			continue
		}
		if section == scriptChannelSection && (field == "type" || field == "enabled") {
			return true
		}
		if section == "mailers" {
			for _, fields := range scriptMailerFields {
				if slices.Contains(fields, field) {
					return true
				}
			}
			return false
		}
		for _, item := range group.Variants[s.scriptNoticeKind(effective, path)].Fields {
			if item.Writable && scriptNoticeMatch(item.Path, field) {
				return true
			}
		}
	}
	return false
}

func (s *Service) scriptNoticeSnapshot(data storedSettings, snapshot config.StoreSnapshot) scriptNoticeObject {
	base, store := s.scriptNoticeBase(), s.scriptNoticeStored(data, snapshot)
	effective := s.scriptNoticeEffective(base, store)
	groups := s.scriptNoticeGroups()
	all := scriptNoticeMerge(base, store)
	items := []scriptNoticeObject{}
	layers := scriptNoticeObject{"defaults": scriptNoticeObject{}, "file": scriptNoticeObject{}, "env": scriptNoticeObject{}, "store": scriptNoticeObject{}}
	settings := scriptNoticeObject{"notification": scriptNoticeObject{"channels": scriptNoticeObject{}}}
	// The native sender also accepts deployment names containing dots. They are runtime names, not writable config paths.
	runtimeChannels := scriptNoticeRecord(fieldValue(settings, scriptChannelSection))
	for name, channel := range s.options.Channels {
		if strings.Contains(name, ".") && len(name) <= 100 && strings.TrimSpace(name) == name {
			runtimeChannels[name] = scriptNoticeObject{"type": channel.Type, "enabled": channel.Enabled}
		}
	}
	if backends := scriptNoticeRecord(fieldValue(base, "jobs.backends")); len(backends) > 0 {
		names := scriptNoticeObject{}
		for name := range backends {
			if scriptNoticeSegment(name) {
				names[name] = scriptNoticeObject{}
			}
		}
		setField(settings, "jobs.backends", names)
	}
	secrets := map[string]bool{}
	for _, source := range []scriptNoticeObject{base, store} {
		scriptNoticeWalk(source, "", func(path string, value any) {
			kind := s.scriptNoticeKind(effective, path)
			secret := s.scriptNoticeSensitive(path, s.scriptNoticeKind(source, path)) || s.scriptNoticeSensitive(path, kind) || s.scriptNoticeNestedSecret(path, kind, value)
			scriptNoticeStrings(value, func(value string) {
				if value != "" && (secret || scriptNoticeUnsafeURL(value)) {
					secrets[value] = true
				}
			})
		})
	}
	scriptNoticeWalk(all, "", func(path string, _ any) {
		setting := s.scriptNoticeSetting(path)
		deployment, saved, current := fieldValue(base, path), fieldValue(store, path), fieldValue(effective, path)
		if current == nil && saved == nil && deployment == nil {
			return
		}
		sensitive := s.scriptNoticeSensitive(path, s.scriptNoticeKind(effective, path))
		ref := path == "mailers.default" || strings.HasPrefix(path, scriptChannelSection+".") && strings.HasSuffix(path, ".mailer")
		masked := func(value any) bool {
			if value == nil || value == "" {
				return false
			}
			// A name already exposed by the named-entry list can be shown as a reference.
			name := text(value)
			if ref && name != "default" && scriptNoticeEntryName(name) && fieldValue(effective, "mailers."+name) != nil {
				return false
			}
			secret := sensitive || s.scriptNoticeNestedSecret(path, s.scriptNoticeKind(effective, path), value)
			scriptNoticeStrings(value, func(text string) { secret = secret || secrets[text] || scriptNoticeUnsafeURL(text) })
			return secret
		}
		mask := func(value any) any {
			if masked(value) {
				return config.Redacted
			}
			return value
		}
		secret := sensitive || masked(current)
		source, sourceName := setting.Source, setting.SourceName
		baseSource, baseName := "defaults", ""
		if cfg := s.options.AccountMailConfig; cfg != nil {
			baseSource, baseName = cfg.BaseSource(path)
		}
		baseValue := deployment
		if source == "env" {
			baseValue = setting.BaseValue
			setField(scriptNoticeRecord(layers["env"]), path, mask(deployment))
		}
		layer := "defaults"
		if baseSource == "deployment" {
			layer = "file"
		}
		setField(scriptNoticeRecord(layers[layer]), path, mask(baseValue))
		setField(scriptNoticeRecord(layers["store"]), path, mask(saved))
		setField(settings, path, mask(current))
		if saved != nil && s.scriptNoticeStoreEnabled() && source != "env" && !setting.Locked {
			source, sourceName = "store", ""
		}
		storeWritable := s.scriptNoticeWritable(groups, effective, path) && !setting.Locked
		editable := storeWritable && s.scriptNoticeStoreEnabled() && source != "env"
		state, reason := "default", ""
		switch {
		case setting.Locked:
			state, reason = "readonly", "locked"
		case source == "env":
			state, reason = "lockedByEnv", "env"
		case !s.scriptNoticeStoreEnabled():
			state, reason = "readonly", "storeDisabled"
		case !storeWritable:
			state, reason = "readonly", "notWritable"
		case source != "defaults":
			state = "customized"
		}
		item := scriptNoticeObject{"path": path, "type": scriptNoticeValueType(current), "source": source, "editable": editable, "storeWritable": storeWritable, "stored": saved != nil, "secret": secret, "apply": "live", "status": state}
		if current != nil {
			item["value"] = mask(current)
		}
		if baseValue != nil {
			item["baseValue"] = mask(baseValue)
			item["baseSource"] = scriptNoticeObject{"source": baseSource, "sourceName": baseName}
		}
		if saved != nil {
			item["storeValue"] = mask(saved)
		}
		if sourceName != "" {
			item["sourceName"] = sourceName
		}
		if setting.Variable != "" {
			item["variable"] = setting.Variable
		}
		if reason != "" {
			item["readonlyReason"] = reason
		}
		items = append(items, item)
	})
	if s.scriptNoticePush() != nil && fieldValue(all, "push.privateKey") == nil {
		setting := s.scriptNoticeSetting("push.privateKey")
		item := scriptNoticeObject{"path": "push.privateKey", "type": "string", "source": "defaults", "apply": "live", "status": "default", "secret": true, "stored": false, "storeWritable": !setting.Locked, "editable": !setting.Locked && s.scriptNoticeStoreEnabled()}
		if setting.Locked {
			item["status"], item["readonlyReason"] = "readonly", "locked"
		}
		items = append(items, item)
	}
	for name, entry := range scriptNoticeRecord(fieldValue(settings, scriptChannelSection)) {
		if channel := scriptNoticeRecord(entry); channel != nil {
			channel["hostChannelName"] = name
		}
	}
	storeType := "database"
	if !s.scriptNoticeStoreEnabled() {
		storeType = "none"
	}
	return scriptNoticeObject{"settings": settings, "layers": layers, "items": items, "groups": groups, "revision": snapshot.Revision, "storeType": storeType, "pushInstalled": s.scriptNoticePush() != nil}
}

func (s *Service) scriptNoticeNestedSecret(path, kind string, value any) bool {
	switch value := value.(type) {
	case []any:
		return slices.ContainsFunc(value, func(item any) bool { return s.scriptNoticeNestedSecret(path, kind, item) })
	case scriptNoticeObject:
		for key, item := range value {
			child := path + "." + key
			if s.scriptNoticeSensitive(child, kind) || s.scriptNoticeNestedSecret(child, kind, item) {
				return true
			}
		}
	}
	return false
}

func scriptNoticeStrings(value any, visit func(string)) {
	switch value := value.(type) {
	case string:
		visit(value)
	case []string:
		for _, item := range value {
			visit(item)
		}
	case []any:
		for _, item := range value {
			scriptNoticeStrings(item, visit)
		}
	case scriptNoticeObject:
		for key, item := range value {
			visit(key)
			scriptNoticeStrings(item, visit)
		}
	}
}

func scriptNoticeValueType(value any) string {
	switch value.(type) {
	case nil:
		return "null"
	case string:
		return "string"
	case bool:
		return "boolean"
	case []any, []string:
		return "array"
	case scriptNoticeObject:
		return "object"
	default:
		return "number"
	}
}

func (s *Service) scriptNoticeLoad(ctx context.Context) (storedSettings, config.StoreSnapshot, error) {
	if !s.scriptNoticeStoreEnabled() {
		return storedSettings{}, config.StoreSnapshot{Revision: "0"}, nil
	}
	snapshot, err := config.LoadStore(ctx, s.db, s.scriptNoticePaths())
	if err != nil {
		return storedSettings{}, snapshot, err
	}
	data, err := s.decodeSettings(snapshot)
	if err != nil {
		return storedSettings{}, snapshot, scriptNoticeProblem(apierror.Unavailable, "CONFIG_STORE_UNAVAILABLE", "The notification configuration store is unavailable.")
	}
	return data, snapshot, nil
}

// ScriptConfig serves the notification configuration accessor. Actor and route authorization come from the host.
func (s *Service) ScriptConfig(ctx context.Context, actor, method string, raw json.RawMessage) (any, error) {
	switch method {
	case "read":
		data, snapshot, err := s.scriptNoticeLoad(ctx)
		if err != nil {
			return nil, err
		}
		return s.scriptNoticeSnapshot(data, snapshot), nil
	case "update":
		if actor == "" {
			return nil, scriptNoticeProblem(apierror.PermissionDenied, "CONFIG_WRITE_DENIED", "Permission to configure notifications is required.")
		}
		return s.scriptNoticeUpdate(ctx, actor, raw)
	default:
		return nil, scriptNoticeInvalid()
	}
}

func (s *Service) scriptNoticeUpdate(ctx context.Context, actor string, raw json.RawMessage) (any, error) {
	if !s.scriptNoticeStoreEnabled() {
		return nil, scriptNoticeProblem(apierror.FailedPrecondition, "CONFIG_STORE_DISABLED", "The configuration store is disabled.")
	}
	var request struct {
		ExpectedRevision string               `json:"expectedRevision"`
		Changes          []scriptNoticeChange `json:"changes"`
	}
	if json.Unmarshal(raw, &request) != nil || request.ExpectedRevision == "" || request.Changes == nil {
		return nil, scriptNoticeInvalid()
	}
	proof, _ := ctx.Value(scriptNoticeSecretsKey{}).(scriptNoticeSecrets)
	groups, base := s.scriptNoticeGroups(), s.scriptNoticeBase()
	changed := []string{}
	shadowed := []scriptNoticeObject{}
	snapshot, err := config.UpdateStoreEntries(ctx, s.db, s.scriptNoticePaths(), request.ExpectedRevision, actor, func(snapshot config.StoreSnapshot) (map[string]config.StoreChange, error) {
		if snapshot.Revision != request.ExpectedRevision {
			return nil, scriptNoticeConflict(snapshot.Revision)
		}
		data, err := s.decodeSettings(snapshot)
		if err != nil {
			return nil, scriptNoticeProblem(apierror.Unavailable, "CONFIG_STORE_UNAVAILABLE", "The notification configuration store is unavailable.")
		}
		updates := map[string]config.StoreChange{}
		original := s.scriptNoticeStored(data, snapshot)
		store := scriptNoticeMerge(nil, original)
		touched := map[string]bool{}
		usedMarkers := map[string]bool{}
		var authorize func(scriptNoticeChange) error
		authorize = func(change scriptNoticeChange) error {
			path := change.Path
			if change.Op != "set" && change.Op != "unset" {
				return scriptNoticeInvalid()
			}
			for part := range strings.SplitSeq(path, ".") {
				if !scriptNoticeSegment(part) {
					return scriptNoticeInvalid()
				}
			}
			section, name, field := scriptNoticeNamedPath(path)
			if section != "" && !(section == "mailers" && name == "default" && field == "") {
				if !scriptNoticeEntryName(name) || section == scriptChannelSection && slices.Contains(groups[0].Reserved, name) {
					return scriptNoticeLocked()
				}
				root := section + "." + name
				if field == "" {
					if change.Op == "unset" {
						if fieldValue(base, root) != nil || section == scriptChannelSection && slices.Contains(groups[0].Protected, name) || s.scriptNoticeSetting(root).Locked {
							return scriptNoticeLocked()
						}
						var refusal error
						scriptNoticeWalk(scriptNoticeRecord(fieldValue(store, root)), root, func(path string, _ any) {
							setting := s.scriptNoticeSetting(path)
							if setting.Locked || setting.Source == "env" {
								refusal = scriptNoticeLocked()
							}
						})
						if refusal != nil {
							return refusal
						}
						setField(store, root, nil)
						touched[root] = true
						return nil
					}
					entry := scriptNoticeRecord(change.Value)
					if len(entry) == 0 || fieldValue(store, root) != nil || fieldValue(base, root) != nil {
						return scriptNoticeInvalid()
					}
					selector, group := "type", groups[0]
					if section == "mailers" {
						selector, group = "provider", groups[1]
					}
					if _, known := group.Variants[text(entry[selector])]; !known || s.scriptNoticeSetting(root).Locked {
						return scriptNoticeInvalid()
					}
					// Make the entry selector visible before authorizing its other leaves.
					if err := authorize(scriptNoticeChange{"set", root + "." + selector, entry[selector]}); err != nil {
						return err
					}
					var failure error
					scriptNoticeWalk(entry, root, func(path string, value any) {
						if failure == nil && path != root+"."+selector {
							failure = authorize(scriptNoticeChange{"set", path, value})
						}
					})
					return failure
				}
				touched[root] = true
			}
			effective := s.scriptNoticeEffective(base, store)
			setting := s.scriptNoticeSetting(path)
			if setting.Locked || !s.scriptNoticeWritable(groups, effective, path) {
				return scriptNoticeLocked()
			}
			if setting.Source == "env" {
				shadowed = append(shadowed, scriptNoticeObject{"path": path, "variable": setting.Variable})
			}
			value := change.Value
			if change.Op == "unset" {
				value = nil
			} else {
				if value == nil {
					return scriptNoticeInvalid()
				}
				if _, mapping := value.(scriptNoticeObject); mapping {
					return scriptNoticeInvalid()
				}
				token := text(value)
				secret := s.scriptNoticeSensitive(path, s.scriptNoticeKind(effective, path)) || scriptNoticeUnsafeURL(token)
				if secret || strings.HasPrefix(token, scriptSecretMarker) {
					marker, ok := proof.markers[token]
					if !ok || marker.path != path || usedMarkers[token] || proof.revision != "" && proof.revision != request.ExpectedRevision {
						return scriptNoticeInvalid()
					}
					usedMarkers[token] = true
					if path != "push.privateKey" && !s.keyring.Ready() {
						return scriptNoticeProblem(apierror.FailedPrecondition, "CONFIG_SECRET_REQUIRES_SEALED_STORE", "Configure a secrets key before saving notification credentials.")
					}
					value = marker.value
				}
			}
			if slices.Contains(pushRuntimeKeys, path) {
				change, err := s.scriptNoticePush().ApplyRuntimeSetting(path, value)
				if err != nil {
					return err
				}
				updates[path] = change
				return nil
			}
			setField(store, path, value)
			return nil
		}
		coreChanged := false
		for _, change := range request.Changes {
			if err := authorize(change); err != nil {
				return nil, err
			}
			if _, push := updates[change.Path]; push {
				changed = append(changed, change.Path)
			} else if !reflect.DeepEqual(fieldValue(original, change.Path), fieldValue(store, change.Path)) {
				changed = append(changed, change.Path)
				coreChanged = true
			}
		}
		if !coreChanged {
			return updates, nil
		}
		if data.Values == nil {
			data.Values = scriptNoticeObject{}
		}
		overlay := scriptNoticeMerge(nil, scriptNoticeRecord(data.Values[scriptNamedSettingsKey]))
		for root := range touched {
			section, name, _ := scriptNoticeNamedPath(root)
			if section == scriptChannelSection {
				delete(data.Channels, name)
			} else {
				delete(data.Mailers, name)
			}
			setField(overlay, root, fieldValue(store, root))
		}
		if len(overlay) > 0 {
			data.Values[scriptNamedSettingsKey] = overlay
		} else {
			delete(data.Values, scriptNamedSettingsKey)
		}
		data.DefaultMailer = text(fieldValue(store, "mailers.default"))
		for _, key := range []string{maxAttemptsKey, retryIntervalKey} {
			if value := fieldValue(store, key); value != nil {
				data.Values[key] = value
			} else {
				delete(data.Values, key)
			}
		}
		for action := range rateDefaults {
			key := ratePrefix + action
			if value := fieldValue(store, key); value != nil {
				data.Values[key] = value
			} else {
				delete(data.Values, key)
			}
		}
		materialized := s.materializeScriptSettings(data)
		for root := range touched {
			section, name, _ := scriptNoticeNamedPath(root)
			if section == scriptChannelSection {
				if channel, exists := s.channels(materialized)[name]; exists && channel.Enabled && s.validateChannel(channel, materialized) != nil {
					return nil, scriptNoticeInvalid()
				}
			} else if mailer := s.namedAccountMailer(materialized, name); mailer != nil && mailer["enabled"] != false {
				if s.options.ProviderTransport != nil {
					if validator, ok := s.options.ProviderTransport.(interface {
						ValidateConfig(string, map[string]any) error
					}); ok && validator.ValidateConfig(text(mailer["provider"]), mailer) != nil {
						return nil, scriptNoticeInvalid()
					}
				}
			}
		}
		encoded, err := s.encodeSettings(data)
		if err != nil {
			return nil, err
		}
		updates[settingsPath] = config.StoreChange{Value: encoded}
		return updates, nil
	})
	if err != nil {
		return nil, err
	}
	data, err := s.decodeSettings(snapshot)
	if err != nil {
		return nil, scriptNoticeProblem(apierror.Unavailable, "CONFIG_STORE_UNAVAILABLE", "The notification configuration store is unavailable.")
	}
	effect, hint := "now", "The running instance uses the new values."
	applied := changed
	if len(shadowed) != 0 {
		effect = "shadowed"
		names := make([]string, 0, len(shadowed))
		for _, item := range shadowed {
			name, variable := text(item["path"]), text(item["variable"])
			if variable != "" {
				name += " (environment variable " + variable + ")"
			}
			names = append(names, name)
		}
		hint = "Saved, but a higher layer keeps the value in use: " + strings.Join(names, ", ") + ". Remove that override for the stored value to apply."
		applied = make([]string, 0, len(changed))
		for _, path := range changed {
			if !slices.ContainsFunc(shadowed, func(item scriptNoticeObject) bool { return item["path"] == path }) {
				applied = append(applied, path)
			}
		}
	}
	return scriptNoticeObject{"snapshot": s.scriptNoticeSnapshot(data, snapshot), "revision": snapshot.Revision, "changed": changed, "applied": applied, "pendingRestart": []string{}, "pendingRestartAll": []string{}, "warnings": []any{}, "dryRun": false, "shadowed": shadowed, "takesEffect": effect, "hint": hint}, nil
}

// ProtectChannelSettings replaces credential fields in an authorized create or patch request.
// For a referenced mailer the marker is bound to the mailer name observed at the supplied revision.
func (s *Service) ProtectChannelSettings(ctx context.Context, name string, body []byte) (context.Context, []byte, error) {
	return s.protectScriptNoticeSettings(ctx, name, body, false)
}

// ProtectRuntimeSettings replaces credentials in an authorized runtime settings patch.
func (s *Service) ProtectRuntimeSettings(ctx context.Context, body []byte) (context.Context, []byte, error) {
	return s.protectScriptNoticeSettings(ctx, "", body, true)
}

func (s *Service) protectScriptNoticeSettings(ctx context.Context, name string, body []byte, runtime bool) (context.Context, []byte, error) {
	var request map[string]json.RawMessage
	if json.Unmarshal(body, &request) != nil || request == nil {
		return ctx, nil, scriptNoticeInvalid()
	}
	var values map[string]json.RawMessage
	if json.Unmarshal(request["values"], &values) != nil || len(values) == 0 {
		return ctx, body, nil
	}
	var revision, kind string
	_ = json.Unmarshal(request["revision"], &revision)
	_ = json.Unmarshal(request["type"], &kind)
	prefix := ""
	if !runtime && name == "" {
		_ = json.Unmarshal(request["name"], &name)
		prefix = scriptChannelSection + "." + name
		if kind == "email" {
			prefix = "mailers." + name
		}
	} else if !runtime {
		data, snapshot, err := s.scriptNoticeLoad(ctx)
		if err != nil {
			return ctx, nil, err
		}
		if revision != "" && revision != snapshot.Revision {
			return ctx, nil, scriptNoticeConflict(snapshot.Revision)
		}
		base := s.scriptNoticeBase()
		current := s.scriptNoticeEffective(base, s.scriptNoticeStored(data, snapshot))
		prefix = scriptChannelSection + "." + name
		kind = text(fieldValue(current, prefix+".type"))
		if kind == "email" {
			entry := text(fieldValue(current, prefix+".mailer"))
			if entry == "" {
				entry = text(fieldValue(current, "mailers.default"))
			}
			if entry != "" {
				prefix = "mailers." + entry
			}
		} else if kind == "" && fieldValue(current, "mailers."+name) != nil {
			prefix, kind = "mailers."+name, "email"
		}
	}
	proof := scriptNoticeSecrets{revision: revision, markers: map[string]scriptNoticeSecret{}}
	for key, raw := range values {
		path := key
		if !runtime {
			path = prefix + "." + key
		}
		sensitive := s.scriptNoticeSensitive(path, kind)
		var original string
		if err := json.Unmarshal(raw, &original); err != nil {
			if sensitive {
				return ctx, nil, scriptNoticeInvalid()
			}
			continue
		}
		if original == "" || original == config.Redacted || !sensitive && !scriptNoticeUnsafeURL(original) && !strings.HasPrefix(original, scriptSecretMarker) {
			continue
		}
		if len(utf16.Encode([]rune(original))) > 4000 {
			return ctx, nil, scriptNoticeInvalid()
		}
		value := strings.TrimFunc(original, func(r rune) bool { return r == '\ufeff' || r != '\u0085' && unicode.IsSpace(r) })
		if value == "" {
			continue
		}
		token := scriptSecretMarker + rand.Text()
		proof.markers[token] = scriptNoticeSecret{path, value}
		values[key], _ = json.Marshal(token)
	}
	if len(proof.markers) == 0 {
		return ctx, body, nil
	}
	request["values"], _ = json.Marshal(values)
	protected, err := json.Marshal(request)
	if err != nil {
		return ctx, nil, scriptNoticeInvalid()
	}
	return context.WithValue(ctx, scriptNoticeSecretsKey{}, proof), protected, nil
}
