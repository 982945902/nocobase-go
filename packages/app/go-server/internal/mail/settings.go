package mail

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/mailtransport"
)

const providerRoot = "mail.providers."

var providerNamePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,63}$`)
var webhookSecretPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{32,128}$`)

var runtimeDefaults = obj{"automaticSyncIntervalMs": 300000, "syncBatchSize": 100, "logRetentionDays": 90, "oauthCallbackUrl": "/mail/oauth/callback", "oauthReturnUrl": "/mailboxes/accounts", "pushEnabled": true, "pushWebhookUrl": nil, "pushWebhookSecret": nil, "gmailPushServiceAccount": nil, "jobs": nil}

// Provider listing follows registration order. The settings selector offers the
// same types in the order declared by the configuration editor.
var registeredProviderTypes = [...]string{"gmail", "microsoft", "imap-smtp"}
var editableProviderTypes = [...]string{"imap-smtp", "gmail", "microsoft"}

var editableProviderFields = map[string][]string{
	"gmail": {
		"title", "enabled", "clientId", "clientSecret", "scopes", "pushTopicName", "pushLabelIds",
		"quota.projectId", "quota.unitsPerUserPerMinute", "quota.unitsPerProjectPerMinute",
		"authorizationEndpoint", "tokenEndpoint", "apiBaseUrl",
	},
	"microsoft": {"title", "enabled", "clientId", "clientSecret", "tenant", "scopes", "authorityBaseUrl", "graphBaseUrl"},
	"imap-smtp": {
		"title", "enabled", "imap.host", "imap.port", "imap.secure", "imap.rejectUnauthorized",
		"smtp.host", "smtp.port", "smtp.secure", "smtp.rejectUnauthorized", "sentCopyMode",
		"sentFolder", "trashFolder", "draftsFolder", "password",
	},
}

func providerLabel(t string) string {
	return map[string]string{"gmail": "Gmail", "microsoft": "Microsoft 365", "imap-smtp": "IMAP / SMTP"}[t]
}

func (s *service) registeredProvider(typ string) (mailtransport.Provider, bool) {
	if providerLabel(typ) != "" {
		return mailtransport.Provider{}, false
	}
	return s.MailProviders.Lookup(typ)
}

func providerView(name, typ string, entry obj) obj {
	imap := typ == "imap-smtp"
	connection := "oauth"
	if imap {
		connection = "credentials"
	}
	v := obj{"name": name, "type": typ, "label": providerLabel(typ), "configured": entry != nil, "connection": connection, "capabilities": obj{
		"receive": true, "send": true, "incrementalSync": true, "pushNotifications": !imap, "folders": true, "labels": typ == "gmail", "drafts": !imap, "moveMessage": true, "aliases": !imap, "downloadOriginal": true,
	}}
	if title := strings.TrimSpace(text(entry["title"])); title != "" {
		v["title"] = title
	}
	return v
}

func (s *service) mergedProviders(ctx context.Context) (map[string]obj, error) {
	return s.loadProviders(ctx, nil)
}

func (s *service) loadProviders(ctx context.Context, order *[]string) (map[string]obj, error) {
	return s.loadProvidersFrom(ctx, s.sql, order)
}

func (s *service) loadProvidersFrom(ctx context.Context, conn reader, order *[]string) (map[string]obj, error) {
	providers := map[string]obj{}
	for name, value := range object(s.Config.Setting("mail.providers").Value) {
		if entry := object(value); entry != nil {
			copy := obj{}
			mergeObject(copy, entry)
			providers[name] = copy
		}
	}
	if order != nil {
		known := make(map[string]bool, len(providers))
		for _, name := range s.Config.MailProviderOrder() {
			if providers[name] != nil && !known[name] {
				*order = append(*order, name)
				known[name] = true
			}
		}
		first := len(*order)
		for name := range providers {
			if !known[name] {
				*order = append(*order, name)
			}
		}
		slices.Sort((*order)[first:])
	}
	if !s.Config.StoreEnabled() {
		return providers, nil
	}
	query := `SELECT path,value,sealed_value FROM config_entries WHERE path LIKE 'mail.providers.%' ORDER BY path`
	if database.IsOracle(s.DB) {
		query = `SELECT "path","value","sealed_value" FROM "config_entries" WHERE "path" LIKE 'mail.providers.%' ORDER BY "path"`
	}
	rows, err := readRows(ctx, conn, query)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		key := text(row["path"])
		name, leaf, _ := strings.Cut(strings.TrimPrefix(key, providerRoot), ".")
		if !providerNamePattern.MatchString(name) {
			continue
		}
		value, err := s.settingValue(key, row)
		if err != nil {
			return nil, err
		}
		if providers[name] == nil {
			providers[name] = obj{}
			if order != nil {
				*order = append(*order, name)
			}
		}
		if leaf == "" {
			mergeObject(providers[name], object(value))
			continue
		}
		if s.Config.Setting(key).Source == "env" {
			continue
		}
		current := providers[name]
		parts := strings.Split(leaf, ".")
		for _, part := range parts[:len(parts)-1] {
			next := object(current[part])
			if next == nil {
				next = obj{}
				current[part] = next
			}
			current = next
		}
		current[parts[len(parts)-1]] = value
	}
	return providers, nil
}
func mergeObject(dest, src obj) {
	for k, v := range src {
		if srcMap := object(v); srcMap != nil {
			m := object(dest[k])
			if m == nil {
				m = obj{}
				dest[k] = m
			}
			mergeObject(m, srcMap)
		} else {
			dest[k] = v
		}
	}
}
func (s *service) settingValue(path string, row obj) (any, error) {
	// SQLite's JSON affinity returns stored numbers as SQL numeric types.
	if numeric := row["value"]; row["sealed_value"] == nil {
		switch numeric.(type) {
		case int64, float64:
			return numeric, nil
		}
	}
	data := text(row["value"])
	if row["sealed_value"] != nil {
		v, err := s.storeKeys.Open(text(row["sealed_value"]), path)
		if err != nil {
			return nil, err
		}
		data = v
	}
	if data == "" {
		return nil, nil
	}
	var value any
	if err := json.Unmarshal([]byte(data), &value); err != nil {
		return nil, err
	}
	return value, nil
}
func (s *service) provider(ctx context.Context, typ, name string) (obj, error) {
	providers, err := s.mergedProviders(ctx)
	if err != nil {
		return nil, err
	}
	p := providers[name]
	_, registered := s.registeredProvider(typ)
	if p == nil || p["type"] != typ || p["enabled"] == false || (!registered && providerLabel(typ) == "") {
		return nil, refusal(apierror.InvalidArgument, "MAIL_PROVIDER_UNAVAILABLE", "The mail provider is not configured or enabled.")
	}
	return p, nil
}
func (s *service) transport(entry obj) (*mailtransport.Client, error) {
	return s.transportWithCredentials(entry, s.credentials, s.replaceOAuthCredential)
}

func (s *service) transportWithCredentials(entry obj, resolve mailtransport.CredentialResolver, store func(context.Context, mailtransport.Account, mailtransport.Credential, mailtransport.Credential) error) (*mailtransport.Client, error) {
	if provider, ok := s.registeredProvider(text(entry["type"])); ok {
		return mailtransport.NewProviderClient(provider, resolve), nil
	}
	var config mailtransport.Config
	if err := json.Unmarshal([]byte(encode(entry)), &config); err != nil {
		return nil, invalid("provider", "Invalid mail provider settings.")
	}
	if err := json.Unmarshal([]byte(encode(entry)), &config.OAuth); err != nil {
		return nil, invalid("provider", "Invalid mail provider settings.")
	}
	config.OAuth.TenantID = firstNonblank(text(entry["tenant"]), config.OAuth.TenantID)
	config.OAuth.StoreCredential = store
	// Transport policy is deployment-only, even when users can edit providers.
	config.AllowPlaintext = boolean(s.Config.Setting("mail.allowPlaintext").Value)
	_ = json.Unmarshal([]byte(encode(s.Config.Setting("mail.allowedPrivateHosts").Value)), &config.AllowedPrivateHosts)
	client, err := mailtransport.New(config, resolve)
	if err != nil {
		return nil, refusal(apierror.InvalidArgument, "MAIL_PROVIDER_UNAVAILABLE", "The mail provider settings are invalid.")
	}
	return client, nil
}
func (s *service) accountTransport(ctx context.Context, account obj) (*mailtransport.Client, error) {
	p, err := s.provider(ctx, text(account["provider_type"]), text(account["provider_name"]))
	if err != nil {
		return nil, err
	}
	return s.transport(p)
}
func (s *service) replaceOAuthCredential(ctx context.Context, a mailtransport.Account, previous, next mailtransport.Credential) error {
	row, err := readOne(ctx, s.sql, `SELECT c.value FROM mail_credentials c JOIN mail_accounts a ON a.credential_reference=c.reference WHERE a.id=? AND c.reference=? AND c.purpose='account' AND a.status='active'`, a.ID, a.CredentialReference)
	if err != nil {
		return err
	}
	if row == nil {
		return mailtransport.ErrCredentials
	}
	current := text(row["value"])
	var decoded mailtransport.Credential
	if err := s.decodeCredential(current, a.CredentialReference, "account", &decoded); err != nil {
		return err
	}
	if decoded.AccessToken != previous.AccessToken || decoded.RefreshToken != previous.RefreshToken {
		return mailtransport.ErrCredentials
	}
	value := encode(next)
	if s.keys.Ready() {
		sealed, err := s.keys.Seal(value, a.CredentialReference, "account")
		if err != nil {
			return err
		}
		value = sealed
	}
	var expiry any
	if !next.ExpiresAt.IsZero() {
		expiry = next.ExpiresAt
	}
	matches := `value=?`
	var previousValue any = current
	if s.oracle {
		matches = `DBMS_LOB.COMPARE(value,?)=0`
		previousValue = oracleClob(current)
	}
	result, err := s.sql.ExecContext(ctx, `UPDATE mail_credentials SET value=?,expires_at=?,updated_at=? WHERE reference=? AND `+matches+` AND EXISTS (SELECT 1 FROM mail_accounts a WHERE a.id=? AND a.credential_reference=mail_credentials.reference AND a.status='active')`, value, expiry, now(), a.CredentialReference, previousValue, a.ID)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return mailtransport.ErrCredentials
	}
	return nil
}

func (s *service) listProviders(r request) error {
	var names []string
	providers, err := s.loadProviders(r.Context(), &names)
	if err != nil {
		return err
	}
	return r.list(s.providerList(providers, names, false))
}

func (s *service) providerList(providers map[string]obj, names []string, adminView bool) []obj {
	custom := s.MailProviders.List()
	out := make([]obj, 0, len(names)+len(registeredProviderTypes)+len(custom))
	known := map[string]bool{}
	for _, name := range names {
		entry := providers[name]
		typ := text(entry["type"])
		known[typ] = true
		if entry["enabled"] == false && !adminView {
			continue
		}
		if providerLabel(typ) != "" {
			out = append(out, providerView(name, typ, entry))
		} else if provider, ok := s.registeredProvider(typ); ok {
			out = append(out, registeredProviderView(name, provider, entry))
		}
	}
	for _, typ := range registeredProviderTypes {
		if !known[typ] {
			out = append(out, providerView(typ, typ, nil))
		}
	}
	for _, provider := range custom {
		if !known[provider.Type] && providerLabel(provider.Type) == "" {
			out = append(out, registeredProviderView(provider.Type, provider, nil))
		}
	}
	return out
}

func registeredProviderView(name string, provider mailtransport.Provider, entry obj) obj {
	v := obj{"name": name, "type": provider.Type, "label": provider.Label, "configured": entry != nil, "connection": "credentials", "capabilities": provider.Capabilities}
	if title := strings.TrimSpace(text(entry["title"])); title != "" {
		v["title"] = title
	}
	return v
}
func (s *service) runtimeSettings(ctx context.Context) (map[string]obj, error) {
	saved := map[string]obj{}
	if s.Config.StoreEnabled() {
		keys := make([]any, 0, len(runtimeDefaults))
		for key := range runtimeDefaults {
			keys = append(keys, "mail."+key)
		}
		params := placeholders(len(keys))
		query := `SELECT path,value,sealed_value FROM config_entries WHERE path IN (` + params + `)`
		if database.IsOracle(s.DB) {
			query = `SELECT "path","value","sealed_value" FROM "config_entries" WHERE "path" IN (` + params + `)`
		}
		rows, err := readRows(ctx, s.sql, query, keys...)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			saved[text(row["path"])] = row
		}
	}
	result := make(map[string]obj, len(runtimeDefaults))
	for key, defaultValue := range runtimeDefaults {
		path := "mail." + key
		setting := s.Config.Setting(path)
		v := obj{"value": defaultValue, "source": "default"}
		if setting.Value != nil {
			v["value"] = setting.Value
			switch setting.Source {
			case "env":
				v["source"], v["variable"] = "environment", setting.Variable
			case "deployment":
				v["source"] = "config"
			default:
				if !reflect.DeepEqual(setting.Value, defaultValue) {
					v["source"] = "code"
				}
			}
		}
		if row := saved[path]; row != nil && setting.Source != "env" {
			value, err := s.settingValue(path, row)
			if err != nil {
				return nil, err
			}
			v["value"], v["source"] = value, "store"
		}
		if s.Config.StoreEnabled() && !setting.Locked && slices.Contains(strings.Fields("automaticSyncIntervalMs syncBatchSize logRetentionDays oauthReturnUrl pushEnabled pushWebhookUrl pushWebhookSecret"), key) {
			v["editable"] = true
		}
		result[key] = v
	}
	return result, nil
}
func (s *service) runtimeInterval(ctx context.Context) (int, error) {
	values, err := s.runtimeSettings(ctx)
	if err != nil {
		return 0, err
	}
	return syncIntervalMinutes(values["automaticSyncIntervalMs"]["value"]), nil
}

func syncIntervalMinutes(value any) int {
	ms := number(value)
	if ms <= 60000 {
		return 1
	}
	return 1 + (ms-1)/60000
}

func (s *service) overview(r request) error {
	var names []string
	providers, err := s.loadProviders(r.Context(), &names)
	if err != nil {
		return err
	}
	list := s.providerList(providers, names, true)
	counts, err := readRows(r.Context(), s.sql, `SELECT provider_type,provider_name,status,COUNT(*) AS count FROM mail_accounts GROUP BY provider_type,provider_name,status`)
	if err != nil {
		return err
	}
	totals := map[string]int{"total": 0, "reauthorizationRequired": 0, "suspended": 0, "removing": 0}
	for _, row := range counts {
		n := number(row["count"])
		totals["total"] += n
		if status := text(row["status"]); status == "reauthorizationRequired" || status == "suspended" || status == "removing" {
			totals[status] += n
		}
	}
	for _, view := range list {
		name, typ := text(view["name"]), text(view["type"])
		var entry obj
		source := "code"
		if view["configured"] == true {
			entry = providers[name]
			source = "config"
		}
		view["source"], view["enabled"] = source, entry["enabled"] != false
		count, attention := 0, 0
		for _, row := range counts {
			if text(row["provider_name"]) == name && text(row["provider_type"]) == typ {
				n := number(row["count"])
				count += n
				if text(row["status"]) == "reauthorizationRequired" {
					attention += n
				}
			}
		}
		view["accountCount"], view["attentionCount"] = count, attention
		view["settings"] = providerSettings(entry)
		if entry != nil {
			s.addProviderEditability(view, name, typ)
		}
		delete(view, "configured")
	}
	runtime, err := s.runtimeView(r.Request)
	if err != nil {
		return err
	}
	result := obj{"providers": list, "accounts": totals, "runtime": runtime}
	rev := ""
	if s.Config.StoreEnabled() {
		snapshot, err := config.LoadStore(r.Context(), s.DB, nil)
		if err != nil {
			return err
		}
		rev = snapshot.Revision
	}
	result["configuration"] = obj{"revision": rev, "storeEnabled": s.Config.StoreEnabled(), "canManage": r.acl.Can(r.Context(), authorization.ActionAccess(configure, "manage"))}
	types := []obj{}
	if s.Config.StoreEnabled() && !s.Config.Setting("mail.providers").Locked {
		for _, t := range editableProviderTypes {
			types = append(types, obj{"type": t, "label": providerLabel(t)})
		}
	}
	result["providerTypes"] = types
	return r.data(200, result)
}
func (s *service) addProviderEditability(view obj, name, typ string) {
	path := providerRoot + name
	if !providerNamePattern.MatchString(name) || !s.Config.StoreEnabled() || s.Config.Setting(path).Locked || s.Config.Setting(path+".type").Locked {
		return
	}
	fields := editableProviderFields[typ]
	var readonly []string
	for _, field := range fields {
		setting := s.Config.Setting(path + "." + field)
		if setting.Locked || setting.Source == "env" {
			readonly = append(readonly, field)
		}
	}
	if s.Config.Setting(path).Value == nil && len(readonly) == 0 {
		view["deletable"] = true
	}
	if len(readonly) < len(fields) {
		view["editable"] = true
		if len(readonly) > 0 {
			view["readonlyFields"] = readonly
		}
	}
}

func providerSettings(entry obj) obj {
	secrets := obj{}
	v := obj{"secrets": secrets}
	if entry == nil {
		return v
	}
	for _, key := range []string{"clientSecret", "password", "apiKey", "secret"} {
		value, present := entry[key]
		if present || key == "clientSecret" && (entry["type"] == "gmail" || entry["type"] == "microsoft") {
			secrets[key] = providerText(value) != ""
		}
	}
	for _, key := range []string{"clientId", "tenant", "sentCopyMode", "sentFolder", "pushTopicName"} {
		if value := providerText(entry[key]); value != "" {
			v[key] = value
		}
	}
	for _, key := range []string{"imap", "smtp"} {
		if value := object(entry[key]); value != nil {
			server := obj{}
			if host := providerText(value["host"]); host != "" {
				server["host"] = host
			}
			if port := providerNumber(value["port"]); port != nil {
				server["port"] = port
			}
			for _, field := range []string{"secure", "rejectUnauthorized"} {
				if flag, ok := value[field].(bool); ok {
					server[field] = flag
				}
			}
			if len(server) > 0 {
				v[key] = server
			}
		}
	}
	if quota := object(entry["quota"]); quota != nil {
		summary := obj{}
		if project := providerText(quota["projectId"]); project != "" {
			summary["projectId"] = project
		}
		for _, field := range []string{"unitsPerUserPerMinute", "unitsPerProjectPerMinute"} {
			if value := providerNumber(quota[field]); value != nil {
				summary[field] = value
			}
		}
		if len(summary) > 0 {
			v["quota"] = summary
		}
	}
	return v
}

func providerText(value any) string {
	if value, ok := value.(string); ok && strings.TrimSpace(value) != "" {
		return value
	}
	return ""
}

func providerNumber(value any) any {
	switch n := value.(type) {
	case int, int64, uint64:
		return n
	case float64:
		if !math.IsNaN(n) && !math.IsInf(n, 0) {
			return n
		}
	}
	return nil
}
func (s *service) runtimeView(r *http.Request) (map[string]obj, error) {
	values, err := s.runtimeSettings(r.Context())
	if err != nil {
		return nil, err
	}
	interval := values["automaticSyncIntervalMs"]
	interval["value"] = syncIntervalMinutes(interval["value"])
	values["automaticSyncIntervalMinutes"] = interval
	delete(values, "automaticSyncIntervalMs")
	callback := s.callbackURL(r, text(values["oauthCallbackUrl"]["value"]))
	values["oauthCallbackUrl"]["value"] = callback.String()
	values["oauthReturnUrl"]["value"] = s.appURL(firstNonblank(text(values["oauthReturnUrl"]["value"]), "/mailboxes/accounts"))
	webhook := values["pushWebhookUrl"]
	webhook["value"] = nullable(strings.TrimSpace(text(webhook["value"])))
	secret := values["pushWebhookSecret"]
	secret["value"] = strings.TrimSpace(text(secret["value"])) != ""
	values["pushWebhookSecretConfigured"] = secret
	delete(values, "pushWebhookSecret")
	verifier := values["gmailPushServiceAccount"]
	verifier["value"] = strings.TrimSpace(text(verifier["value"])) != "" && providerText(s.Config.Setting("mail.gmailPushAudience").Value) != ""
	values["gmailPushTokenVerified"] = verifier
	delete(values, "gmailPushServiceAccount")
	values["credentialVault"] = obj{"value": "builtin", "source": "default"}
	return values, nil
}

func configFailure(reason, message string) error {
	return apierror.New(apierror.Options{Status: apierror.InvalidArgument, Domain: "config", Reason: reason, Message: message})
}
func (s *service) checkWritable(path string) error {
	if !s.Config.StoreEnabled() {
		return configFailure("CONFIG_STORE_DISABLED", "The configuration store is disabled.")
	}
	if s.Config.Setting(path).Locked {
		return configFailure("CONFIG_PATH_NOT_WRITABLE", "This configuration setting is locked.")
	}
	return nil
}
func settingsEffect(paths []string, s *service) obj {
	shadowed := []obj{}
	for _, path := range paths {
		setting := s.Config.Setting(path)
		if setting.Source == "env" {
			shadowed = append(shadowed, obj{"path": path, "variable": setting.Variable})
		}
	}
	effect, hint := "now", "The running instance uses the new values. Other instances apply them when notified, or at their next poll."
	if len(shadowed) > 0 {
		names := make([]string, len(shadowed))
		for i, entry := range shadowed {
			source := "the environment"
			switch variable := text(entry["variable"]); variable {
			case "hostedPolicy":
				source = "the Host logging policy"
			case "runtimeOverride":
				source = "a runtime replacement"
			case "":
			default:
				source = "environment variable " + variable
			}
			names[i] = text(entry["path"]) + " (" + source + ")"
		}
		effect, hint = "shadowed", "Saved, but a higher layer keeps the value in use: " + strings.Join(names, ", ") + ". Remove that override for the stored value to apply."
	}
	return obj{"takesEffect": effect, "hint": hint, "shadowed": shadowed}
}
func (s *service) changeRuntime(r request) error {
	if err := s.checkWritable("mail"); err != nil {
		return err
	}
	var input obj
	if err := r.body(&input); err != nil {
		return err
	}
	revision := text(input["revision"])
	if revision == "" {
		return invalid("revision", "A configuration revision is required.")
	}
	delete(input, "revision")
	changes := map[string]config.StoreChange{}
	paths := make([]string, 0, len(input))
	for field, value := range input {
		key := field
		switch field {
		case "automaticSyncIntervalMinutes", "syncBatchSize", "logRetentionDays":
			lo, hi := 1, 200
			if field == "automaticSyncIntervalMinutes" {
				key = "automaticSyncIntervalMs"
				hi = 10080
			}
			if field == "logRetentionDays" {
				lo, hi = 0, 3650
			}
			if value != nil {
				n, ok := value.(float64)
				if !ok || n != float64(int(n)) || n < float64(lo) || n > float64(hi) {
					return configFailure("CONFIG_INVALID", "Invalid numeric setting.")
				}
				if key != field {
					value = int(n) * 60000
				}
			}
		case "pushEnabled":
			if _, ok := value.(bool); value != nil && !ok {
				return configFailure("CONFIG_INVALID", "Expected a boolean.")
			}
		case "oauthReturnUrl", "pushWebhookUrl":
			if value != nil {
				u, err := url.Parse(text(value))
				if err != nil || u.Fragment != "" || u.User != nil || len(text(value)) > 2048 || field == "pushWebhookUrl" && (u.Scheme != "https" || u.Host == "") || field == "oauthReturnUrl" && !validAppURL(u) {
					return configFailure("CONFIG_INVALID", "Invalid mail URL.")
				}
			}
		case "pushWebhookSecret":
			if !webhookSecretPattern.MatchString(text(value)) {
				return configFailure("CONFIG_INVALID", "Invalid webhook secret.")
			}
		default:
			return invalid(field, "Unknown mail runtime setting.")
		}
		path := "mail." + key
		if err := s.checkWritable(path); err != nil {
			return err
		}
		var change config.StoreChange
		if value != nil {
			if field == "pushWebhookSecret" {
				if !s.storeKeys.Ready() {
					return configFailure("CONFIG_SECRET_REQUIRES_SEALED_STORE", "A secrets key is required.")
				}
				sealed, err := s.storeKeys.Seal(encode(value), path)
				if err != nil {
					return err
				}
				change.SealedValue = sealed
			} else {
				change.Value = json.RawMessage(encode(value))
			}
		}
		paths = append(paths, path)
		changes[path] = change
	}
	if _, err := config.UpdateStoreEntries(r.Context(), s.DB, paths, revision, r.actor, func(config.StoreSnapshot) (map[string]config.StoreChange, error) { return changes, nil }); err != nil {
		return err
	}
	values, err := s.runtimeView(r.Request)
	if err != nil {
		return err
	}
	out := settingsEffect(paths, s)
	for k, v := range values {
		out[k] = v
	}
	return r.data(200, out)
}

func (s *service) changeProvider(r request) error {
	if err := s.checkWritable("mail.providers"); err != nil {
		return err
	}
	name, revision := r.PathValue("providerName"), r.URL.Query().Get("revision")
	create, remove := r.Method == "POST", r.Method == "DELETE"
	var in obj
	if !remove {
		if err := r.body(&in); err != nil {
			return err
		}
		revision = text(in["revision"])
		delete(in, "revision")
	}
	if revision == "" {
		return invalid("revision", "A configuration revision is required.")
	}
	if create {
		name = text(in["name"])
		delete(in, "name")
		if name == "" {
			name = "provider-" + newID()[:8]
		}
	}
	if !providerNamePattern.MatchString(name) {
		return invalid("name", "Invalid mail provider name.")
	}
	path := providerRoot + name
	if err := s.checkWritable(path); err != nil {
		return err
	}
	providers, err := s.mergedProviders(r.Context())
	if err != nil {
		return err
	}
	old := providers[name]
	if create && old != nil {
		return refusal(apierror.Aborted, "MAIL_PROVIDER_NAME_TAKEN", "Another mail provider already has this name.")
	}
	if !create && old == nil {
		return refusal(apierror.NotFoundStatus, "MAIL_PROVIDER_NOT_FOUND", "The mail provider was not found.")
	}
	if remove {
		if s.Config.Setting(path).Value != nil {
			return configFailure("CONFIG_PATH_NOT_WRITABLE", "A deployment provider can only be disabled.")
		}
		used, err := readOne(r.Context(), s.sql, `SELECT id FROM mail_accounts WHERE provider_name=? AND provider_type=? LIMIT 1`, name, old["type"])
		if err != nil {
			return err
		}
		if used != nil {
			return refusal(apierror.Aborted, "MAIL_PROVIDER_IN_USE", "This mail provider still has accounts.")
		}
		paths := []string{path}
		query := `SELECT path FROM config_entries WHERE path LIKE ?`
		if database.IsOracle(s.DB) {
			query = `SELECT "path" FROM "config_entries" WHERE "path" LIKE ?`
		}
		rows, err := readRows(r.Context(), s.sql, query, path+".%")
		if err != nil {
			return err
		}
		changes := map[string]config.StoreChange{path: {}}
		for _, row := range rows {
			k := text(row["path"])
			if strings.HasPrefix(k, path+".") {
				paths = append(paths, k)
				changes[k] = config.StoreChange{}
			}
		}
		if _, err := config.UpdateStoreEntries(r.Context(), s.DB, paths, revision, r.actor, func(config.StoreSnapshot) (map[string]config.StoreChange, error) { return changes, nil }); err != nil {
			return err
		}
		return r.empty()
	}
	merged := obj{}
	mergeObject(merged, old)
	mergeObject(merged, in)
	typ := text(merged["type"])
	customProvider, custom := s.registeredProvider(typ)
	if providerLabel(typ) == "" && (create || !custom) {
		return configFailure("CONFIG_INVALID", "Unknown mail provider type.")
	}
	if title, ok := in["title"]; ok {
		value := strings.TrimSpace(text(title))
		if value == "" || len(value) > 64 {
			return configFailure("CONFIG_INVALID", "Invalid mail provider title.")
		}
		in["title"], merged["title"] = value, value
	}
	label := firstNonblank(text(merged["title"]), name)
	for k, v := range providers {
		if k != name && strings.EqualFold(firstNonblank(text(v["title"]), k), label) {
			return refusal(apierror.Aborted, "MAIL_PROVIDER_NAME_TAKEN", "Another mail provider already has this name.")
		}
	}
	allowed := strings.Fields("title enabled clientId clientSecret tenant pushTopicName quota imap smtp sentCopyMode sentFolder")
	if custom {
		allowed = []string{"title", "enabled"}
	}
	if create {
		allowed = append(allowed, "type")
	}
	for key, value := range in {
		if !slices.Contains(allowed, key) {
			return invalid(key, "Unknown mail provider setting.")
		}
		if err := s.checkWritable(path + "." + key); err != nil {
			return err
		}
		if key == "enabled" {
			if _, ok := value.(bool); !ok {
				return configFailure("CONFIG_INVALID", "Expected an enabled boolean.")
			}
		}
	}
	if !custom {
		if typ != "imap-smtp" && (text(merged["clientId"]) == "" || text(merged["clientSecret"]) == "") {
			return configFailure("CONFIG_INVALID", "OAuth client ID and secret are required.")
		}
		if _, err := s.transport(merged); err != nil {
			return configFailure("CONFIG_INVALID", "Invalid mail provider settings.")
		}
	}
	paths := make([]string, 0, len(in))
	changes := map[string]config.StoreChange{}
	if create {
		changes[path] = config.StoreChange{Value: json.RawMessage(encode(obj{"type": typ}))}
		paths = append(paths, path)
	}
	for key, value := range in {
		if key == "type" {
			continue
		}
		leaf := path + "." + key
		paths = append(paths, leaf)
		change := config.StoreChange{}
		if value != nil {
			if key == "clientSecret" {
				if !s.storeKeys.Ready() {
					return configFailure("CONFIG_SECRET_REQUIRES_SEALED_STORE", "A secrets key is required.")
				}
				v, err := s.storeKeys.Seal(encode(value), leaf)
				if err != nil {
					return err
				}
				change.SealedValue = v
			} else {
				change.Value = json.RawMessage(encode(value))
			}
		}
		changes[leaf] = change
	}
	if _, err := config.UpdateStoreEntries(r.Context(), s.DB, paths, revision, r.actor, func(config.StoreSnapshot) (map[string]config.StoreChange, error) { return changes, nil }); err != nil {
		return err
	}
	effective, err := s.mergedProviders(r.Context())
	if err != nil {
		return err
	}
	p := effective[name]
	var v obj
	if custom {
		v = registeredProviderView(name, customProvider, p)
	} else {
		v = providerView(name, typ, p)
	}
	delete(v, "configured")
	v["enabled"], v["source"], v["settings"] = p["enabled"] != false, "config", providerSettings(p)
	s.addProviderEditability(v, name, typ)
	count, err := readOne(r.Context(), s.sql, `SELECT COUNT(*) AS n, COUNT(CASE WHEN status='reauthorizationRequired' THEN 1 END) AS attention FROM mail_accounts WHERE provider_name=? AND provider_type=?`, name, typ)
	if err != nil {
		return err
	}
	v["accountCount"], v["attentionCount"] = count["n"], count["attention"]
	for k, value := range settingsEffect(paths, s) {
		v[k] = value
	}
	status := 200
	if create {
		status = 201
	}
	return r.data(status, v)
}
