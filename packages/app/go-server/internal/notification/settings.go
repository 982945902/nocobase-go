package notification

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/locales"
)

var channelName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,99}$`)

func configuration(r request, revision string) map[string]any {
	allowed := r.permissions.Require(r.Context(), authorization.ActionAccess("notification", "configure")) == nil
	return map[string]any{"revision": revision, "storeEnabled": true, "canConfigure": allowed, "channelsWritable": allowed}
}

func settingsChange(w http.ResponseWriter, status int, err error) error {
	if err != nil {
		return err
	}
	return respond(w, status, map[string]any{"takesEffect": "now", "shadowed": []any{}}, nil)
}

func (s *Service) LoadChannelLabels(application string, resources func(string) map[string]json.RawMessage) error {
	namespaces := map[string]bool{ProvidersPlugin: true, InboxPlugin: true}
	for _, name := range s.registry.allTypes() {
		if label, ok := s.registry.metadata(name)["typeLabel"].(localizedText); ok {
			namespaces[label.Namespace] = true
		}
	}
	s.labels = make(map[string]map[string]map[string]any)
	for namespace := range namespaces {
		byLocale := make(map[string]map[string]any)
		for locale, raw := range resources(namespace) {
			var values map[string]any
			if err := json.Unmarshal(raw, &values); err != nil {
				return fmt.Errorf("load %s translations for %s: %w", namespace, locale, err)
			}
			byLocale[locale] = values
		}
		s.labels[namespace] = byLocale
	}
	for locale, raw := range resources(application) {
		var values struct{ Overrides map[string]map[string]any }
		if err := json.Unmarshal(raw, &values); err != nil {
			return fmt.Errorf("load application translations for %s: %w", locale, err)
		}
		for namespace, overlay := range values.Overrides {
			if byLocale := s.labels[namespace]; byLocale != nil {
				if byLocale[locale] == nil {
					byLocale[locale] = overlay
				} else {
					mergeChannelLabels(byLocale[locale], overlay)
				}
			}
		}
	}
	return nil
}

func mergeChannelLabels(dst, src map[string]any) {
	for key, value := range src {
		target, _ := dst[key].(map[string]any)
		nested, _ := value.(map[string]any)
		if target != nil && nested != nil {
			mergeChannelLabels(target, nested)
		} else {
			dst[key] = value
		}
	}
}

func (s *Service) channelText(ctx context.Context, label localizedText) string {
	for _, locale := range []string{locales.FromContext(ctx), locales.DefaultFromContext(ctx), s.options.DefaultLocale} {
		var value any = s.labels[label.Namespace][locale]
		for part := range strings.SplitSeq(label.Key, ".") {
			obj, _ := value.(map[string]any)
			value = obj[part]
		}
		if translated, ok := value.(string); ok {
			return translated
		}
	}
	return label.DefaultValue
}

func (s *Service) fieldView(ctx context.Context, field map[string]any) map[string]any {
	view := maps.Clone(field)
	for _, key := range []string{"label", "description", "unit"} {
		if v, ok := field[key].(map[string]any); ok {
			view[key] = s.channelText(ctx, localizedText{text(v["ns"]), text(v["key"]), text(v["defaultValue"])})
		}
	}
	if options, ok := field["options"].([]any); ok {
		items := make([]map[string]any, len(options))
		for i, option := range options {
			items[i] = s.fieldView(ctx, option.(map[string]any))
		}
		view["options"] = items
	}
	return view
}

func (s *Service) channelMetadata(ctx context.Context, name string) map[string]any {
	meta := s.registry.metadata(name)
	if label, ok := meta["typeLabel"].(localizedText); ok {
		meta["typeLabel"] = s.channelText(ctx, label)
	}
	return meta
}

func (s *Service) listChannelsRoute(w http.ResponseWriter, r request) error {
	settings, rev, err := s.settings(r.Context())
	if err != nil {
		return err
	}
	settingsView := configuration(r, rev)
	channels := s.channels(settings)
	rows, err := s.db.QueryContext(r.Context(), `SELECT "channel_name","status",COUNT(*),MAX("updated_at") FROM "notification_deliveries" WHERE "created_at">=? GROUP BY "channel_name","status"`, s.dbTime(time.Now().Add(-24*time.Hour)))
	if err != nil {
		return err
	}
	defer rows.Close()
	stats := make(map[string]map[string]any)
	for rows.Next() {
		var name, status string
		var latest dbTimestamp
		var count int
		if err = rows.Scan(&name, &status, &count, &latest); err != nil {
			return err
		}
		item := stats[name]
		if item == nil {
			item = emptyStats()
			stats[name] = item
		}
		key := outcome(status)
		if key == "retrying" {
			key = "pending"
		}
		if previous, ok := item[key].(int); ok {
			item[key] = previous + count
		}
		if key == "failed" && string(latest) > text(item["lastFailedAt"]) {
			item["lastFailedAt"] = string(latest)
		}
	}
	if err = rows.Err(); err != nil {
		return err
	}
	types := make([]map[string]any, 0)
	registered := s.registry.allTypes()
	// The Web Push plugin registers before the inbox and provider plugins.
	if index := slices.Index(registered, "web-push"); index > 0 {
		copy(registered[1:index+1], registered[:index])
		registered[0] = "web-push"
	}
	for _, name := range registered {
		meta := s.channelMetadata(r.Context(), name)
		if fields, ok := meta["fields"].([]map[string]any); ok && meta["contributor"] == ProvidersPlugin {
			views := make([]map[string]any, len(fields))
			for i, field := range fields {
				views[i] = s.fieldView(r.Context(), field)
			}
			meta["fields"] = views
		}
		delete(meta, "reachesUsers")
		delete(meta, "contributor")
		types = append(types, meta)
	}
	mailers := s.accountMailerProviders(settings)
	var invitationMailer string
	if len(mailers) != 0 {
		name, mailer, err := s.invitationEmailSelection(r.Context(), settings)
		if err != nil {
			return err
		}
		if mailer {
			invitationMailer = name
		}
	}
	views := make([]map[string]any, 0, len(channels))
	for _, name := range slices.Sorted(maps.Keys(channels)) {
		c := channels[name]
		meta := s.channelMetadata(r.Context(), c.Type)
		tr := s.registry.transport(c.Type)
		_, reaches := tr.(userResolver)
		reaches = reaches || meta["reachesUsers"] == true
		summary := []map[string]any{}
		if provider, ok := tr.(interface {
			SummaryContext(context.Context, string, map[string]any) ([]map[string]any, error)
		}); ok {
			entries, err := provider.SummaryContext(r.Context(), c.Type, c.Config)
			if err != nil {
				return err
			}
			summary = append(summary, entries...)
		}
		if meta["contributor"] == ProvidersPlugin {
			input := s.options.ProviderTransport.SummaryInput(c.Type, c.Config)
			entries, err := s.providers.ChannelSummary(r.Context(), input)
			if err != nil {
				return err
			}
			for _, entry := range entries {
				summary = append(summary, s.fieldView(r.Context(), entry))
			}
		}
		family, typeID := s.registry.family(c.Type), c.Type
		if tr == nil {
			family, typeID = "unknown", "unknown"
		}
		issues := []map[string]any{}
		started := c.Enabled && tr != nil
		if c.Enabled {
			switch {
			case tr == nil:
				issues = append(issues, channelIssue("No installed plugin provides this channel type. Install the plugin that provides it, or correct the type in config.yml.", true))
			case s.validateChannel(c, settings) != nil:
				started = false
				issues = append(issues, channelIssue("The channel could not start with its configuration. Check its settings in config.yml and the server log.", true))
			case c.Type == "sms" && s.providers != nil:
				diagnostics, err := s.providers.DiagnoseSMS(r.Context(), s.registry.smsDirectory() != nil, notificationTemplates(c))
				if err != nil {
					return err
				}
				for _, d := range diagnostics {
					issues = append(issues, channelIssue(s.channelText(r.Context(), d.Message), d.BlocksTest))
				}
			case c.Type == "web-push":
				issues = pushChannelIssues(summary)
			case c.Type == "dingtalk-webhook" && text(c.Config["secret"]) == "":
				issues = append(issues, channelIssue("No signing secret is set. A DingTalk robot with signing turned on rejects every message without it: set secret to the robot's signing secret, or protect the robot with keywords or an IP allowlist instead.", false))
			case family == "email" && s.options.AccountMailConfig != nil && s.options.AccountMailConfig.App.PublicOrigin == "":
				issues = append(issues, channelIssue("Set app.publicOrigin or APP_PUBLIC_ORIGIN to include links to this app in emails.", false))
			}
		}
		counts := stats[name]
		if counts == nil {
			counts = emptyStats()
		}
		cfg := s.channelConfigView(settings, c, meta, settingsView["canConfigure"] == true)
		if entry := text(cfg["entry"]); entry != "" {
			cfg["usedBy"] = s.mailerUsers(settings, channels, entry, name, invitationMailer)
		}
		blocksTest := slices.ContainsFunc(issues, func(issue map[string]any) bool { return issue["blocksTest"] == true })
		item := map[string]any{"name": name, "type": typeID, "channelType": family, "enabled": c.Enabled, "summary": summary, "issues": issues, "testable": started && (reaches || family == "im") && !blocksTest, "reachesUsers": started && reaches, "last24h": counts, "config": cfg}
		for _, key := range []string{"typeLabel", "contributor"} {
			if value, ok := meta[key]; ok {
				item[key] = value
			}
		}
		views = append(views, item)
	}
	if s.registry.transport("email") != nil {
		meta := s.channelMetadata(r.Context(), "email")
		for _, name := range keys(mailers) {
			if _, exists := channels[name]; exists || s.mailerAttached(settings, channels, name) {
				continue
			}
			entry := s.namedAccountMailer(settings, name)
			row := Channel{Name: name, Type: "email", Enabled: entry["enabled"] != false, Config: map[string]any{"mailer": name, "enabled": entry["enabled"] != false}}
			cfg := s.channelConfigView(settings, row, meta, settingsView["canConfigure"] == true && channelName.MatchString(name))
			cfg["entryOnly"], cfg["deletable"] = true, false
			views = append(views, map[string]any{"name": name, "type": "email", "channelType": "email", "typeLabel": meta["typeLabel"], "enabled": row.Enabled, "summary": []any{}, "issues": []any{}, "testable": false, "reachesUsers": false, "last24h": emptyStats(), "config": cfg})
		}
	}
	attempts, interval, retryConfigured := s.retrySettings(settings)
	delivery := map[string]any{"retry": map[string]any{"maxAttempts": attempts, "intervalMs": interval, "configured": retryConfigured}}
	if name, configured := s.configuredJobsName(); configured {
		delivery["jobs"] = name
	}
	return respond(w, 200, views, map[string]any{"total": len(views), "configuration": settingsView, "delivery": delivery, "channelTypes": types})
}

func (s *Service) emailConfigEntry(data storedSettings, c Channel) string {
	if name := text(c.Config["mailer"]); name != "" {
		return name
	}
	return s.defaultAccountMailer(data)
}

func (s *Service) mailerAttached(data storedSettings, channels map[string]Channel, name string) bool {
	for _, channel := range channels {
		if channel.Type == "email" && s.emailConfigEntry(data, channel) == name {
			return true
		}
	}
	return false
}

func (s *Service) mailerUsers(data storedSettings, channels map[string]Channel, entry, current, invitationMailer string) []string {
	users := []string{}
	if cfg := s.options.AccountMailConfig; cfg != nil {
		reset := cfg.Setting("auth.passwordReset.mailer").Value
		defaultReset := reset == nil && s.defaultAccountMailer(data) == entry && cfg.Setting("auth.email").Value == nil && cfg.Setting("auth.passwordReset.emailChannel").Value == nil
		if reset == entry || (defaultReset && cfg.Setting("auth.passwordReset.enabled").Value == true) {
			users = append(users, "Password reset")
		}
		if (reset == entry || defaultReset) && cfg.Setting("auth.emailAndPassword.requireEmailVerification").Value == true {
			users = append(users, "Email verification")
		}
	}
	if invitationMailer == entry {
		users = append(users, "User invitations")
	}
	for _, name := range keys(channels) {
		c := channels[name]
		if name != current && c.Type == "email" && s.emailConfigEntry(data, c) == entry {
			users = append(users, "Notification channel "+name)
		}
	}
	return users
}

func (s *Service) channelConfigView(data storedSettings, c Channel, meta map[string]any, canConfigure bool) map[string]any {
	_, fixed := s.options.Channels[c.Name]
	_, stored := data.Channels[c.Name]
	path := "notification.channels." + c.Name
	source := "config"
	if s.options.AccountMailConfig != nil && s.options.AccountMailConfig.Setting(path).Source == "defaults" {
		source = "code"
	}
	if stored {
		source = "store"
	}
	values, secrets := map[string]any{}, map[string]bool{}
	if stored || c.Config["enabled"] != nil {
		values["enabled"] = c.Enabled
	}
	definitions, hasFields := meta["fields"].([]map[string]any)
	cfg := map[string]any{"values": values, "secrets": secrets, "environment": map[string]string{}, "pendingRestart": false, "pendingRemoval": false}
	readonly := []string{}
	raw := c.Config
	if c.Type == "email" {
		entry := s.emailConfigEntry(data, c)
		path = "mailers." + entry
		raw = s.namedAccountMailer(data, entry)
		source = "code"
		if entry != "" {
			cfg["entry"] = entry
			isDefault := s.defaultAccountMailer(data) == entry
			cfg["isDefault"], values["default"] = isDefault, isDefault
			if isDefault {
				readonly = append(readonly, "default")
			}
			if account := s.options.AccountMailConfig; account != nil && account.Setting(path).Source == "deployment" {
				source = "config"
			}
			if data.Mailers[entry] != nil {
				source = "store"
			}
		}
	}
	for _, field := range definitions {
		key := text(field["key"])
		value := fieldValue(raw, key)
		if s.options.AccountMailConfig != nil {
			setting := s.options.AccountMailConfig.Setting(path + "." + key)
			if setting.Variable != "" {
				cfg["environment"].(map[string]string)[key] = setting.Variable
			}
			if setting.Locked || setting.Variable != "" {
				readonly = append(readonly, key)
			}
		}
		if field["input"] == "secret" {
			secrets[key] = text(value) != ""
		} else if value != nil {
			values[key] = value
		}
	}
	store := s.options.AccountMailConfig == nil || s.options.AccountMailConfig.StoreEnabled()
	locked := s.options.AccountMailConfig != nil && (s.options.AccountMailConfig.Setting(path).Locked || s.options.AccountMailConfig.Setting("notification.channels."+c.Name).Locked)
	editable := canConfigure && store && hasFields && !locked && (c.Type != "email" || raw != nil)
	cfg["editable"], cfg["deletable"], cfg["source"] = editable, editable && !fixed, source
	cfg["readonlyFields"] = readonly
	if !editable {
		reason := "notWritable"
		if !store {
			reason = "storeDisabled"
		} else if locked {
			reason = "locked"
		}
		cfg["readonlyReason"] = reason
	}
	if fixed && stored {
		cfg["overridden"] = true
	}
	return cfg
}

func channelIssue(message string, blocksTest bool) map[string]any {
	return map[string]any{"message": message, "blocksTest": blocksTest}
}

func pushChannelIssues(summary []map[string]any) []map[string]any {
	issues := []map[string]any{}
	add := func(message, field string, blocksTest bool) {
		issue := channelIssue(message, blocksTest)
		issue["link"] = map[string]string{"tab": "runtime", "field": field, "text": "Runtime settings › Browser push"}
		issues = append(issues, issue)
	}
	for _, item := range summary {
		switch item["label"] {
		case "VAPID private key":
			if item["status"] == "unset" {
				add("No VAPID private key is set, so nothing is pushed. Generate one under {{link}}, or set WEB_PUSH_PRIVATE_KEY and restart.", "push.privateKey", true)
			}
		case "Contact":
			contact := text(item["value"])
			var host string
			if strings.HasPrefix(contact, "mailto:") {
				_, host, _ = strings.Cut(contact, "@")
			} else if parsed, err := url.Parse(contact); err == nil {
				host = parsed.Hostname()
			}
			if exampleContact.MatchString(host) {
				add("The push contact still names example.com. Under {{link}}, set a mailto: address or https:// URL you monitor.", "push.contact", false)
			}
		}
	}
	return issues
}

var exampleContact = regexp.MustCompile(`(?i)(^|\.)example\.(com|org|net)$`)

func emptyStats() map[string]any {
	return map[string]any{"pending": 0, "failed": 0, "accepted": 0, "unknown": 0}
}

func fields(meta map[string]any) map[string]map[string]any {
	result := map[string]map[string]any{}
	list, _ := meta["fields"].([]map[string]any)
	for _, field := range list {
		result[text(field["key"])] = field
	}
	return result
}

func fieldValue(config map[string]any, key string) any {
	for {
		head, tail, more := strings.Cut(key, ".")
		value := config[head]
		if !more {
			return value
		}
		config, _ = value.(map[string]any)
		key = tail
	}
}

func setField(config map[string]any, key string, value any) {
	head, tail, more := strings.Cut(key, ".")
	if !more {
		if value == nil {
			delete(config, head)
		} else {
			config[head] = value
		}
		return
	}
	nested, _ := config[head].(map[string]any)
	if nested == nil && value == nil {
		return
	}
	nested = maps.Clone(nested)
	if nested == nil {
		nested = map[string]any{}
	}
	setField(nested, tail, value)
	if len(nested) == 0 {
		delete(config, head)
	} else {
		config[head] = nested
	}
}

func applyFields(previous map[string]any, definitions map[string]map[string]any, patch map[string]any, create bool) (map[string]any, error) {
	result := maps.Clone(previous)
	if result == nil {
		result = map[string]any{}
	}
	for key, value := range patch {
		field := definitions[key]
		if field == nil || field["input"] == "readonly" {
			return nil, problem(apierror.InvalidArgument, "INVALID_CHANNEL_CONFIGURATION", "Unknown notification channel setting: "+key)
		}
		inputType := text(field["input"])
		if value == nil && !create {
			setField(result, key, nil)
			continue
		}
		valid := false
		switch v := value.(type) {
		case string:
			valid = len(v) <= 4000 && (inputType == "text" || inputType == "secret" || inputType == "select")
		case bool:
			valid = inputType == "switch"
		case float64:
			valid = inputType == "number"
		}
		if !valid {
			return nil, problem(apierror.InvalidArgument, "INVALID_CHANNEL_CONFIGURATION", "Invalid value for notification channel setting: "+key)
		}
		if inputType == "secret" && (value == "" || value == "••••••") {
			continue
		}
		setField(result, key, value)
	}
	return result, nil
}

func (s *Service) validateChannel(c Channel, data storedSettings) error {
	tr := s.registry.transport(c.Type)
	if tr == nil {
		return fmt.Errorf("Notification channel type %q is unavailable.", c.Type)
	}
	if validator, ok := tr.(interface {
		ValidateConfig(string, map[string]any) error
	}); ok {
		if err := validator.ValidateConfig(c.Type, c.Config); err != nil {
			return err
		}
		if c.Type == "email" {
			cfg := s.namedAccountMailer(data, s.emailConfigEntry(data, c))
			if cfg == nil {
				return fmt.Errorf("Email channel mailer is not available.")
			}
			return validator.ValidateConfig(text(cfg["provider"]), cfg)
		}
	}
	return nil
}

func (s *Service) saveChannel(data *storedSettings, c Channel, patch map[string]any, create bool) error {
	definitions := fields(s.registry.metadata(c.Type))
	existing := c.Config
	entry := s.emailConfigEntry(*data, c)
	if c.Type == "email" {
		if create || entry == "" {
			entry = c.Name
		}
		existing = s.namedAccountMailer(*data, entry)
	}
	settings, err := applyFields(existing, definitions, patch, create)
	if err != nil {
		return err
	}
	if !s.keyring.Ready() && (c.Type != "email" || create || len(patch) > 0) {
		for key, definition := range definitions {
			if definition["input"] == "secret" && text(fieldValue(settings, key)) != "" {
				return problem(apierror.FailedPrecondition, "NOTIFICATION_SECRET_STORE_UNAVAILABLE", "Configure a secrets key before saving channel credentials.")
			}
		}
	}
	if c.Type == "email" && (create || len(patch) > 0) {
		provider := text(settings["provider"])
		if provider != "smtp" && provider != "resend" {
			return problem(apierror.InvalidArgument, "INVALID_CHANNEL_CONFIGURATION", "Choose a sending service for this mailer.")
		}
		usesDefault := !create && text(c.Config["mailer"]) == "" && s.defaultAccountMailer(*data) == entry
		useDefault, _ := settings["default"].(bool)
		delete(settings, "default")
		if useDefault {
			data.DefaultMailer = entry
		} else if patch["default"] == false && data.DefaultMailer == entry {
			data.DefaultMailer = ""
		}
		if data.Mailers == nil {
			data.Mailers = map[string]map[string]any{}
		}
		data.Mailers[entry] = settings
		c.Config = maps.Clone(c.Config)
		if c.Config == nil {
			c.Config = map[string]any{}
		}
		if !usesDefault {
			c.Config["mailer"] = entry
		}
	} else if c.Type != "email" {
		c.Config = settings
	}
	if err = s.validateChannel(c, *data); err != nil {
		return problem(apierror.InvalidArgument, "INVALID_CHANNEL_CONFIGURATION", err.Error())
	}
	data.Channels[c.Name] = c
	return nil
}

func (s *Service) createChannelRoute(w http.ResponseWriter, r request) error {
	var body struct {
		Name    string
		Type    string
		Enabled *bool
		Values  map[string]any
	}
	if err := input(w, r, &body); err != nil {
		return err
	}
	tr := s.registry.transport(body.Type)
	if !channelName.MatchString(body.Name) || body.Values == nil || tr == nil || s.registry.metadata(body.Type)["addable"] != true {
		return problem(apierror.InvalidArgument, "INVALID_CHANNEL_CONFIGURATION", "Specify a valid channel name, supported type, and settings.")
	}
	_, rev, err := s.settings(r.Context())
	if err != nil {
		return err
	}
	err = s.updateSettings(r.Context(), rev, r.userID, func(data *storedSettings) error {
		if _, exists := s.channels(*data)[body.Name]; exists {
			return problem(apierror.AlreadyExists, "NOTIFICATION_CHANNEL_EXISTS", "This notification channel already exists.")
		}
		c := Channel{Name: body.Name, Type: body.Type, Enabled: body.Enabled == nil || *body.Enabled}
		return s.saveChannel(data, c, body.Values, true)
	})
	return settingsChange(w, 201, err)
}

func (s *Service) updateChannelRoute(w http.ResponseWriter, r request) error {
	var body struct {
		Revision string
		Enabled  *bool
		Values   map[string]any
		Restore  bool
	}
	if err := input(w, r, &body); err != nil {
		return err
	}
	if body.Revision == "" || (body.Restore && (body.Enabled != nil || body.Values != nil)) {
		return problem(apierror.InvalidArgument, "INVALID_CHANNEL_CONFIGURATION", "Provide a revision and either changes or a restore request.")
	}
	name := r.PathValue("name")
	err := s.updateSettings(r.Context(), body.Revision, r.userID, func(data *storedSettings) error {
		channels := s.channels(*data)
		c, ok := channels[name]
		if !ok {
			entry := s.namedAccountMailer(*data, name)
			if body.Restore || !channelName.MatchString(name) || entry == nil || s.mailerAttached(*data, channels, name) {
				return missingChannel()
			}
			c = Channel{Name: name, Type: "email", Enabled: entry["enabled"] != false, Config: map[string]any{"mailer": name}}
		}
		if c.Type == "in-app" || s.registry.transport(c.Type) == nil {
			return problem(apierror.FailedPrecondition, "NOTIFICATION_CHANNEL_NOT_WRITABLE", "This notification channel cannot be edited.")
		}
		if body.Restore {
			if _, fixed := s.options.Channels[name]; !fixed {
				return problem(apierror.FailedPrecondition, "NOTIFICATION_CHANNEL_NOT_WRITABLE", "This channel has no deployment settings to restore.")
			}
			removeChannel(data, name)
			return nil
		}
		if body.Enabled != nil {
			c.Enabled = *body.Enabled
		}
		return s.saveChannel(data, c, body.Values, false)
	})
	return settingsChange(w, 200, err)
}

func removeChannel(data *storedSettings, name string) {
	c := data.Channels[name]
	entry := text(c.Config["mailer"])
	delete(data.Channels, name)
	if c.Type != "email" || entry == "" {
		return
	}
	for _, other := range data.Channels {
		if other.Type == "email" && text(other.Config["mailer"]) == entry {
			return
		}
	}
	delete(data.Mailers, entry)
	if data.DefaultMailer == entry {
		data.DefaultMailer = ""
	}
}

func (s *Service) deleteChannelRoute(w http.ResponseWriter, r request) error {
	revision := r.URL.Query().Get("revision")
	if revision == "" {
		return problem(apierror.InvalidArgument, "INVALID_CHANNEL_CONFIGURATION", "A revision is required.")
	}
	name := r.PathValue("name")
	err := s.updateSettings(r.Context(), revision, r.userID, func(data *storedSettings) error {
		if _, fixed := s.options.Channels[name]; fixed {
			return problem(apierror.FailedPrecondition, "NOTIFICATION_CHANNEL_NOT_WRITABLE", "This deployment channel cannot be deleted.")
		}
		if _, exists := data.Channels[name]; !exists {
			return missingChannel()
		}
		removeChannel(data, name)
		return nil
	})
	return settingsChange(w, 200, err)
}

// RequireEnabledChannel validates a named channel for a plugin-owned transient send.
func (s *Service) RequireEnabledChannel(ctx context.Context, name, typeID string) error {
	settings, _, err := s.settings(ctx)
	if err != nil {
		return err
	}
	channels := s.channels(settings)
	if name == "" {
		for _, key := range keys(channels) {
			c := channels[key]
			if c.Enabled && c.Type == typeID {
				return s.validateChannel(c, settings)
			}
		}
		return missingChannel()
	}
	c, ok := channels[name]
	if !ok || !c.Enabled || c.Type != typeID {
		return missingChannel()
	}
	return s.validateChannel(c, settings)
}

func (s *Service) compose(ctx context.Context, c Channel, content map[string]any, recipient any) (map[string]any, error) {
	if c.Type == "sms" && s.providers != nil {
		return s.providers.ComposeSMS(ctx, text(content["title"]), text(content["body"]), recipient)
	}
	transport := s.registry.transport(c.Type)
	if composer, ok := transport.(interface {
		ComposeContext(context.Context, map[string]any, any) (map[string]any, error)
	}); ok {
		return composer.ComposeContext(ctx, content, recipient)
	}
	if composer, ok := transport.(interface {
		Compose(string, map[string]any, any) map[string]any
	}); ok {
		return composer.Compose(c.Type, content, recipient), nil
	}
	return content, nil
}

func missingChannel() error {
	return problem(apierror.NotFoundStatus, "NOTIFICATION_CHANNEL_NOT_FOUND", "The notification channel was not found.")
}

type userResolver interface {
	ResolveUser(context.Context, string) ([]any, error)
}

func (s *Service) resolvesUsers(c Channel) bool {
	_, ok := s.registry.transport(c.Type).(userResolver)
	return ok || s.registry.family(c.Type) == "email" || c.Type == "sms" && s.providers != nil
}

func notificationTemplates(c Channel) map[string]bool {
	templates, _ := c.Config["templates"].(map[string]any)
	if _, ok := templates["notification"]; ok {
		return map[string]bool{"notification": true}
	}
	return map[string]bool{}
}

func (s *Service) resolveSMS(ctx context.Context, c Channel, ids []string) (map[string][]any, error) {
	directory := s.registry.smsDirectory()
	if directory == nil {
		return nil, nil
	}
	return directory(ctx, ids, notificationTemplates(c))
}

func (s *Service) recipients(ctx context.Context, c Channel, userID string) ([]any, error) {
	if c.Type == "sms" && s.providers != nil {
		rows, err := s.resolveSMS(ctx, c, []string{userID})
		return rows[userID], err
	}
	if resolver, ok := s.registry.transport(c.Type).(userResolver); ok {
		return resolver.ResolveUser(ctx, userID)
	}
	if s.registry.family(c.Type) == "email" {
		email, err := s.email(ctx, userID)
		if err != nil {
			return nil, err
		}
		if email != "" {
			return []any{map[string]any{"address": email}}, nil
		}
	}
	return nil, nil
}

func (s *Service) testChannelRoute(w http.ResponseWriter, r request) error {
	var body struct{ Title, Body string }
	if err := input(w, r, &body); err != nil {
		return err
	}
	if strings.TrimSpace(body.Title) == "" || strings.TrimSpace(body.Body) == "" || len(body.Title) > 2000 || len(body.Body) > 16000 {
		return problem(apierror.InvalidArgument, "INVALID_INPUT", "A test notification requires a title and body.")
	}
	if err := s.allow(w, r, "channelTest"); err != nil {
		return err
	}
	settings, _, err := s.settings(r.Context())
	if err != nil {
		return err
	}
	name := r.PathValue("name")
	c, ok := s.channels(settings)[name]
	if !ok || !c.Enabled {
		return missingChannel()
	}
	if err = s.validateChannel(c, settings); err != nil {
		return problem(apierror.FailedPrecondition, "NOTIFICATION_CHANNEL_TEST_UNSUPPORTED", err.Error())
	}
	family := s.registry.family(c.Type)
	var recipients []any
	switch {
	case s.resolvesUsers(c):
		recipients, err = s.recipients(r.Context(), c, r.userID)
		if err != nil {
			return err
		}
	case family == "im":
		recipients = []any{map[string]any{"webhook": true}}
	default:
		return problem(apierror.FailedPrecondition, "NOTIFICATION_CHANNEL_TEST_UNSUPPORTED", "This channel cannot send a test to your account.")
	}
	if len(recipients) == 0 {
		return problem(apierror.FailedPrecondition, "NOTIFICATION_CHANNEL_NO_RECIPIENT", "This channel has no recipient for your account.")
	}
	targets := make([]target, 0, len(recipients))
	message := map[string]any{"title": body.Title, "body": body.Body}
	for _, recipient := range recipients {
		composed, err := s.compose(r.Context(), c, message, recipient)
		if err != nil {
			return err
		}
		targets = append(targets, target{c, recipient, composed})
	}
	sent, err := s.dispatch(r.Context(), Dispatch{Kind: "notification.test", SourceType: "notification.test", SourceID: name}, targets)
	if err != nil {
		return err
	}
	return respond(w, 200, sent, nil)
}

func (s *Service) ResolveMailer(ctx context.Context, name string) (map[string]any, error) {
	data, _, err := s.settings(ctx)
	if err != nil {
		return nil, err
	}
	if name == "" {
		name = data.DefaultMailer
	}
	return data.Mailers[name], nil
}
