package authsettings

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"nocobase.local/server/internal/apierror"
)

const passwordPath = "auth.emailAndPassword."
const sessionPath = "auth.session."
const resetPath = "auth.passwordReset."
const ratePath = "auth.rateLimit."
const invitationsPath = "users.invitations.mailer"

type settingSpec struct {
	path     string
	fallback any
	min, max int
}

// Keep field violations in the same order as the API schema.
var settingFields = []struct {
	name string
	settingSpec
}{
	{"passwordSignIn", settingSpec{path: passwordPath + "enabled", fallback: true}},
	{"selfSignUp", settingSpec{path: passwordPath + "disableSignUp", fallback: false}},
	{"autoSignIn", settingSpec{path: passwordPath + "autoSignIn", fallback: true}},
	{"requireEmailVerification", settingSpec{path: passwordPath + "requireEmailVerification", fallback: false}},
	{"minPasswordLength", settingSpec{passwordPath + "minPasswordLength", 8, 1, 256}},
	{"maxPasswordLength", settingSpec{passwordPath + "maxPasswordLength", 128, 1, 256}},
	{"passwordResetEnabled", settingSpec{path: resetPath + "enabled"}},
	{"passwordResetMailer", settingSpec{path: resetPath + "mailer"}},
	{"invitationMailer", settingSpec{path: invitationsPath}},
	{"sessionExpiresIn", settingSpec{sessionPath + "expiresIn", 604800, 300, 31536000}},
	{"sessionUpdateAge", settingSpec{sessionPath + "updateAge", 86400, 0, 31536000}},
	{"storeSessionInDatabase", settingSpec{path: sessionPath + "storeSessionInDatabase", fallback: true}},
	{"cookieCache", settingSpec{path: sessionPath + "cookieCache.enabled", fallback: false}},
	{"rateLimitEnabled", settingSpec{path: ratePath + "enabled", fallback: false}},
	{"rateLimitWindow", settingSpec{ratePath + "window", 10, 1, 86400}},
	{"rateLimitMax", settingSpec{ratePath + "max", 100, 1, 100000}},
}

var settingSpecs = func() map[string]settingSpec {
	specs := make(map[string]settingSpec, len(settingFields))
	for _, field := range settingFields {
		specs[field.name] = field.settingSpec
	}
	return specs
}()

func (s *service) setting(state snapshot, name string) any {
	spec := settingSpecs[name]
	fallback := spec.fallback
	if name == "rateLimitEnabled" {
		fallback = s.cfg.NodeEnv() == "production"
	}
	value := s.effective(state, spec.path, fallback)
	if name == "selfSignUp" {
		return !flag(value, false)
	}
	return value
}

func (s *service) settingView(state snapshot, name string) map[string]any {
	spec := settingSpecs[name]
	config := s.configured(spec.path)
	view := map[string]any{"value": s.setting(state, name), "origin": s.origin(state, spec.path)}
	if s.cfg.StoreEnabled() && !config.Locked {
		view["editable"] = config.Source != "env"
	}
	return view
}

func (s *service) getSettings(w http.ResponseWriter, r *http.Request, _ string, canConfigure bool) error {
	state, err := s.load(r.Context())
	if err != nil {
		return err
	}
	result, err := s.settings(r.Context(), state, canConfigure)
	if err != nil {
		return err
	}
	return dataResponse(w, 200, result)
}

type SettingsWrite struct {
	service             *service
	state               snapshot
	input, values       map[string]any
	shadowed, unchanged []map[string]string
	otherSignIn         bool
}

func (s *service) prepareSettings(w http.ResponseWriter, r *http.Request) (*SettingsWrite, error) {
	input, err := decode(w, r)
	if err != nil {
		return nil, err
	}
	if err := validateSettingsPatch(input); err != nil {
		return nil, err
	}
	if err := s.checkStore(); err != nil {
		return nil, err
	}
	state, err := s.load(r.Context())
	if err != nil {
		return nil, err
	}
	var available bool
	if input["passwordSignIn"] == false && s.setting(state, "passwordSignIn") == true {
		available, err = s.otherSignIn(r.Context(), state, localeOf(r))
		if err != nil {
			return nil, err
		}
		if !available {
			return nil, lastMethod(r)
		}
	}

	values, shadowed, unchangedShadows := s.planSettingsPatch(state, input)
	next := draft(state, values)
	if err := s.validateSettingsChange(r.Context(), state, next, input, values); err != nil {
		return nil, err
	}
	return &SettingsWrite{service: s, state: state, input: input, values: values, shadowed: shadowed, unchanged: unchangedShadows, otherSignIn: available}, nil
}

func (s *service) patchSettings(w http.ResponseWriter, r *http.Request, actor string, _ bool) error {
	write, err := s.prepareSettings(w, r)
	if err != nil {
		return err
	}
	next, err := s.change(r.Context(), write.state, write.input["revision"].(string), actor, write.values)
	if err != nil {
		return err
	}
	view, err := s.settings(r.Context(), next, true)
	if err != nil {
		return err
	}
	return dataResponse(w, 200, map[string]any{"settings": view, "change": write.change(write.unchanged)})
}

type settingsChange struct {
	TakesEffect string              `json:"takesEffect"`
	Hint        string              `json:"hint"`
	Shadowed    []map[string]string `json:"shadowed"`
}

func (w *SettingsWrite) change(unchangedShadows []map[string]string) settingsChange {
	shadowed := w.shadowed
	takesEffect, hint := "now", "The running instance uses the new values. Other instances apply them when notified, or at their next poll."
	if len(w.values) == 0 {
		hint = "Nothing changed."
	}
	shadowed = append(shadowed, unchangedShadows...)
	if len(shadowed) > 0 {
		names := make([]string, len(shadowed))
		for i, entry := range shadowed {
			variable := entry["variable"]
			if len(unchangedShadows) == 0 {
				variable = "environment variable " + variable
			}
			names[i] = entry["path"] + " (" + variable + ")"
		}
		takesEffect, hint = "shadowed", "Saved, but a higher layer keeps the value in use: "+strings.Join(names, ", ")+". Remove that override for the stored value to apply."
		if len(unchangedShadows) > 0 {
			hint = "A higher layer keeps the value in use: " + strings.Join(names, ", ") + ". Remove that override to change it."
		}
	}
	return settingsChange{takesEffect, hint, shadowed}
}

func validateSettingsPatch(input map[string]any) error {
	var issues []apierror.InputIssue
	add := func(name, code, message string) {
		issues = append(issues, apierror.InputIssue{Path: []any{name}, Code: code, Message: message})
	}
	if value, exists := input["revision"]; valueType(value, exists) != "string" {
		add("revision", "invalid_type", "Invalid input: expected string, received "+valueType(value, exists))
	}
	for _, field := range settingFields {
		value, exists := input[field.name]
		if !exists {
			continue
		}
		received := valueType(value, true)
		switch {
		case field.name == "passwordResetMailer" || field.name == "invitationMailer":
			if value != nil && received != "string" {
				add(field.name, "invalid_type", "Invalid input: expected string, received "+received)
			} else if value == "" {
				add(field.name, "too_small", "Too small: expected string to have >=1 characters")
			}
		case field.max > 0:
			if received != "number" {
				add(field.name, "invalid_type", "Invalid input: expected number, received "+received)
			} else if n, valid := number(value); !valid {
				add(field.name, "invalid_type", "Invalid input: expected int, received number")
			} else if n < field.min {
				add(field.name, "too_small", fmt.Sprintf("Too small: expected number to be >=%d", field.min))
			} else if n > field.max {
				add(field.name, "too_big", fmt.Sprintf("Too big: expected number to be <=%d", field.max))
			}
		default:
			if received != "boolean" {
				add(field.name, "invalid_type", "Invalid input: expected boolean, received "+received)
			}
		}
	}
	var unknown []string
	for name := range input {
		if _, known := settingSpecs[name]; !known && name != "revision" {
			unknown = append(unknown, strconv.Quote(name))
		}
	}
	if len(unknown) > 0 {
		slices.Sort(unknown)
		label := "Unrecognized key: "
		if len(unknown) > 1 {
			label = "Unrecognized keys: "
		}
		issues = append(issues, apierror.InputIssue{Code: "unrecognized_keys", Message: label + strings.Join(unknown, ", ")})
	}
	if len(issues) > 0 {
		return apierror.InvalidInput(issues)
	}
	return nil
}

func valueType(value any, present bool) string {
	switch value.(type) {
	case nil:
		if !present {
			return "undefined"
		}
		return "null"
	case bool:
		return "boolean"
	case string:
		return "string"
	case float64:
		return "number"
	case []any:
		return "array"
	default:
		return "object"
	}
}

func sameSettingValue(value, other any) bool {
	if n, ok := number(value); ok {
		m, ok := number(other)
		return ok && m == n
	}
	return value == other
}

func (s *service) planSettingsPatch(state snapshot, input map[string]any) (map[string]any, []map[string]string, []map[string]string) {
	values := make(map[string]any, len(input)-1)
	shadowed := []map[string]string{}
	var unchangedShadows []map[string]string
	for _, field := range settingFields {
		value, exists := input[field.name]
		if !exists {
			continue
		}
		if field.name == "selfSignUp" {
			value = !value.(bool)
		}
		path := field.path
		configured := s.configured(path)
		current := s.effective(state, path, nil)
		stored, exists := state.entries[path]
		if value == nil || sameSettingValue(value, configured.BaseValue) {
			if exists {
				values[path] = nil
				if configured.Variable != "" {
					shadowed = append(shadowed, map[string]string{"path": path, "variable": configured.Variable})
				}
			} else if configured.Variable != "" && !sameSettingValue(value, current) {
				unchangedShadows = append(unchangedShadows, map[string]string{"path": path, "variable": configured.Variable})
			}
			continue
		}
		if sameSettingValue(value, current) && (!exists || sameSettingValue(value, stored.value())) {
			continue
		}
		values[path] = value
		if configured.Variable != "" {
			shadowed = append(shadowed, map[string]string{"path": path, "variable": configured.Variable})
		}
	}
	return values, shadowed, unchangedShadows
}

func invalidSettings(paths []map[string]string) error {
	return apierror.New(apierror.Options{
		Status: apierror.InvalidArgument, Reason: "CONFIG_INVALID", Domain: "config",
		Message: "The changed configuration does not pass its validation.",
		Metadata: map[string]any{
			"paths": paths, "hint": "Correct the listed paths and submit the changes again with dryRun first.",
		},
	})
}

func invalidSettingPath(path, message string) map[string]string {
	return map[string]string{"path": path, "reason": "invalid", "message": message}
}

func (s *service) validateSettingsChange(ctx context.Context, state, next snapshot, input map[string]any, values map[string]any) error {
	defaultMailer, mailers, err := s.mailSettings(ctx)
	if err != nil {
		return err
	}
	resetSender := func(state snapshot) (bool, error) {
		sender := s.sender(state, false, false, defaultMailer)
		if sender["kind"] == "mailer" {
			return mailers[text(sender["mailer"])] != "", nil
		}
		if _, changesMailer := input["passwordResetMailer"]; !changesMailer && s.hooks.MailSenderAvailable != nil {
			return s.hooks.MailSenderAvailable(ctx)
		}
		return sender["kind"] != "none", nil
	}
	if input["passwordResetEnabled"] == true {
		selected := state
		if mailer, supplied := input["passwordResetMailer"]; supplied {
			selected = draft(state, map[string]any{resetPath + "mailer": mailer})
		}
		available, err := resetSender(selected)
		if err != nil {
			return err
		}
		if !available {
			return invalidSettings([]map[string]string{invalidSettingPath(resetPath+"enabled", "needs a mail sender: add an email channel on System settings › Notifications.")})
		}
	}
	if len(values) == 0 {
		return nil
	}
	var locked []map[string]string
	var lockHints []string
	for _, field := range settingFields {
		if _, changed := values[field.path]; changed && s.configured(field.path).Locked {
			locked = append(locked, map[string]string{"path": field.path, "reason": "locked", "readonlyReason": "locked"})
			lockHints = append(lockHints, "Path "+field.path+" is not writable in the runtime store (locked).")
		}
	}
	if len(locked) > 0 {
		return apierror.New(apierror.Options{
			Status: apierror.InvalidArgument, Reason: "CONFIG_PATH_NOT_WRITABLE", Domain: "config",
			Message: "One or more configuration paths are read-only.",
			Metadata: map[string]any{
				"paths": locked, "hint": strings.Join(lockHints, " ") + " To edit config.yml, use nocobase config set --target file.",
			},
		})
	}
	var issues []map[string]string
	checkMailer := func(path string) {
		if value := s.effective(next, path, nil); value != nil {
			name := valueString(value)
			var reason string
			if name == "" || name != strings.TrimSpace(name) || name == "default" {
				reason = "Must reference a named mailer."
			} else if mailers[name] == "" {
				reason = "Referenced mailer is missing or disabled."
			}
			if reason != "" {
				issues = append(issues, invalidSettingPath(path, path+": "+reason))
			}
		}
	}
	checkMailer(resetPath + "mailer")
	if count(s.setting(next, "minPasswordLength"), 8) > count(s.setting(next, "maxPasswordLength"), 128) {
		issues = append(issues, invalidSettingPath(passwordPath+"minPasswordLength", "must not be greater than emailAndPassword.maxPasswordLength."))
	}
	if _, stored := next.entries[passwordPath+"requireEmailVerification"]; stored && s.setting(next, "requireEmailVerification") == true {
		available, err := resetSender(next)
		if err != nil {
			return err
		}
		if !available || s.cfg.App.PublicOrigin == "" {
			issues = append(issues, invalidSettingPath(passwordPath+"requireEmailVerification", "needs a mail sender: add an email channel on System settings › Notifications, or set emailVerification.sendVerificationEmail in code."))
		}
	}
	if age := s.effective(next, sessionPath+"updateAge", nil); age != nil && count(age, 0) > count(s.setting(next, "sessionExpiresIn"), 604800) {
		issues = append(issues, invalidSettingPath(sessionPath+"updateAge", "must not be greater than session.expiresIn."))
	}
	checkMailer(invitationsPath)
	if len(issues) > 0 {
		return invalidSettings(issues)
	}
	return nil
}

func (s *service) appOrigin() string {
	if s.cfg.App.PublicOrigin != "" {
		return strings.TrimRight(s.cfg.App.PublicOrigin, "/")
	}
	return strings.TrimRight(s.cfg.Auth.BaseURL, "/")
}
func (s *service) authPath() string {
	return strings.TrimRight(s.cfg.App.PublicBasePath, "/") + "/api/auth"
}
func (s *service) callback(id string) string { return s.appOrigin() + s.authPath() + "/callback/" + id }

func (s *service) settings(ctx context.Context, snap snapshot, canConfigure bool) (map[string]any, error) {
	return s.settingsView(ctx, snap, canConfigure, false)
}

func (s *service) settingsView(ctx context.Context, snap snapshot, canConfigure, script bool) (map[string]any, error) {
	view := func(name string) map[string]any { return s.settingView(snap, name) }
	origin := func(path string) map[string]any { return s.origin(snap, path) }
	typeValue := func(path string, v any) map[string]any { return map[string]any{"value": v, "origin": origin(path)} }
	password := flag(s.setting(snap, "passwordSignIn"), true)
	defaultMailer, configured, err := s.mailSettings(ctx)
	if err != nil {
		return nil, err
	}
	current := s.sender(snap, false, false, defaultMailer)
	senderConfigured := current["kind"] != "none"
	if s.hooks.MailSenderAvailable != nil {
		if senderConfigured, err = s.hooks.MailSenderAvailable(ctx); err != nil {
			return nil, err
		}
		if senderConfigured && current["kind"] == "none" {
			current["kind"] = "legacyChannel"
		}
	}
	publicOrigin := s.appOrigin()
	reset := password && senderConfigured && publicOrigin != "" && s.setting(snap, "passwordResetEnabled") != false
	advanced := record(s.cfg.Auth.Advanced["defaultCookieAttributes"])
	secure := strings.HasPrefix(publicOrigin, "https://")
	secure = flag(s.cfg.Auth.Advanced["useSecureCookies"], secure)
	secure = flag(advanced["secure"], secure)
	sameSite := text(advanced["sameSite"])
	if sameSite == "" {
		sameSite = "lax"
	}
	var blocked any
	var disabled, services int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(CASE WHEN "kind"='person' AND "disabled_at" IS NOT NULL THEN 1 END), COUNT(CASE WHEN "kind"='service' THEN 1 END) FROM "user" WHERE "deleted_at" IS NULL`).Scan(&disabled, &services); err == nil {
		blocked = map[string]int{"disabledUsers": disabled, "serviceAccounts": services}
	}
	signingKind, signingPath, legacy := "authSecret", "auth.secret", true
	var currentVersion any
	versions := []int{}
	if len(s.cfg.Auth.Secrets) > 0 {
		signingKind, signingPath, legacy = "authSecrets", "auth.secrets", s.cfg.Auth.Secret != ""
		currentVersion = s.cfg.Auth.Secrets[0].Version
		for _, key := range s.cfg.Auth.Secrets {
			versions = append(versions, key.Version)
		}
	} else if len(s.cfg.SecretKeys) > 0 {
		signingKind, signingPath = "secretsKeys", "secrets.keys"
		legacy = s.cfg.Auth.Secret != ""
		currentVersion = s.cfg.SecretKeys[0].Version
		for _, key := range s.cfg.SecretKeys {
			versions = append(versions, key.Version)
		}
	}
	if script {
		data, err := s.settingsMethods(ctx, snap)
		if err != nil {
			return nil, err
		}
		values := make(map[string]any, len(settingFields))
		for _, f := range settingFields {
			values[f.path] = view(f.name)
		}
		mailers := make(map[string]any, len(configured)+1)
		mailers["default"] = defaultMailer
		for name, provider := range configured {
			mailers[name] = map[string]string{"provider": provider}
		}
		data["values"] = values
		data["configuration"] = s.configuration(snap, false)
		data["publicOrigin"] = publicOrigin
		data["authBasePath"] = s.authPath()
		data["diagnosis"] = map[string]any{"available": reset, "passwordSignIn": password, "sender": senderConfigured, "publicOrigin": publicOrigin != "", "customSender": false}
		data["resetSender"] = current
		data["fallbackSender"] = s.sender(snap, false, true, defaultMailer)
		data["invitations"] = map[string]any{"mailer": s.setting(snap, "invitationMailer"), "sender": s.sender(snap, true, false, defaultMailer), "fallback": s.sender(snap, true, true, defaultMailer)}
		data["mailers"] = mailers
		data["blockedAccounts"] = blocked
		data["signingKeys"] = map[string]any{"kind": signingKind, "origin": origin(signingPath), "versions": versions, "currentVersion": currentVersion, "legacySecret": legacy}
		data["cookie"] = map[string]any{"secure": secure, "sameSite": sameSite, "httpOnly": flag(advanced["httpOnly"], true)}
		data["secondaryStorage"] = s.hooks.ExternalAuth != nil && s.hooks.ExternalAuth.SecondaryStorage() != nil
		data["encryptOAuthTokens"] = flag(s.effective(snap, "auth.account.encryptOAuthTokens", true), true)
		return data, nil
	}
	selfSignUp := flag(s.setting(snap, "selfSignUp"), true)
	autoSignIn := flag(s.setting(snap, "autoSignIn"), true)
	verify := flag(s.setting(snap, "requireEmailVerification"), false)
	issues := []map[string]string{}
	if password && !reset {
		issues = append(issues, map[string]string{"code": "passwordResetUnavailable", "path": resetPath + "enabled"})
	}
	if publicOrigin == "" {
		issues = append(issues, map[string]string{"code": "publicOriginMissing", "path": "app.publicOrigin"})
	}
	if selfSignUp && !autoSignIn && !verify {
		issues = append(issues, map[string]string{"code": "registrationFeedback", "path": passwordPath + "autoSignIn"})
	}
	var baseURL, originValue any
	if publicOrigin != "" {
		baseURL = publicOrigin + s.authPath()
		originValue = publicOrigin
	}
	senderPath := "mailers.default"
	if current["kind"] == "inline" {
		senderPath = "auth.email"
	} else if s.setting(snap, "passwordResetMailer") != nil {
		senderPath = resetPath + "mailer"
	}
	current["configured"], current["origin"] = senderConfigured, origin(senderPath)
	storage := view("storeSessionInDatabase")
	if storage["value"] == false && s.hooks.ExternalAuth != nil && s.hooks.ExternalAuth.SecondaryStorage() != nil {
		storage["value"] = "cache"
	} else {
		storage["value"] = "database"
	}
	methods, username, err := s.methods(ctx, snap, password)
	if err != nil {
		return nil, err
	}
	mailers := []map[string]any{}
	for _, name := range slices.Sorted(maps.Keys(configured)) {
		mailers = append(mailers, map[string]any{"name": name, "provider": configured[name], "isDefault": name == defaultMailer})
	}
	return map[string]any{
		"configuration": s.configuration(snap, canConfigure), "issues": issues,
		"app":     map[string]any{"publicOrigin": typeValue("app.publicOrigin", originValue), "authBasePath": s.authPath(), "authBaseUrl": baseURL},
		"methods": methods, "signInPage": map[string]bool{"password": password, "signUp": password && selfSignUp, "forgotPassword": reset},
		"registration":  map[string]any{"selfSignUp": view("selfSignUp"), "autoSignIn": view("autoSignIn"), "requireEmailVerification": view("requireEmailVerification"), "verificationSender": senderConfigured && publicOrigin != "", "invitations": map[string]any{"mailer": view("invitationMailer"), "sender": s.sender(snap, true, false, defaultMailer), "fallback": s.sender(snap, true, true, defaultMailer)}},
		"password":      map[string]any{"enabled": view("passwordSignIn"), "minLength": view("minPasswordLength"), "maxLength": view("maxPasswordLength"), "username": username},
		"passwordReset": map[string]any{"available": reset, "passwordSignIn": password, "enabled": view("passwordResetEnabled"), "mailer": view("passwordResetMailer"), "mailers": mailers, "fallback": s.sender(snap, false, true, defaultMailer), "customSender": false, "sender": current, "publicOrigin": publicOrigin != ""},
		"session":       map[string]any{"expiresIn": view("sessionExpiresIn"), "updateAge": view("sessionUpdateAge"), "storage": storage, "cookieCache": view("cookieCache"), "cookie": map[string]any{"secure": secure, "sameSite": strings.ToLower(sameSite), "httpOnly": flag(advanced["httpOnly"], true), "origin": origin("auth.advanced.defaultCookieAttributes")}},
		"security":      map[string]any{"signingKeys": map[string]any{"kind": signingKind, "origin": origin(signingPath), "versions": versions, "currentVersion": currentVersion, "legacySecret": legacy}, "encryptOAuthTokens": typeValue("auth.account.encryptOAuthTokens", flag(s.effective(snap, "auth.account.encryptOAuthTokens", true), true)), "rateLimit": map[string]any{"enabled": view("rateLimitEnabled"), "window": view("rateLimitWindow"), "max": view("rateLimitMax")}, "blockedAccounts": blocked},
	}, nil
}

func (s *service) mailSettings(ctx context.Context) (string, map[string]string, error) {
	if s.hooks.MailSettings != nil {
		return s.hooks.MailSettings(ctx)
	}
	mailers := map[string]string{}
	for name, value := range record(s.cfg.Setting("mailers").Value) {
		if provider := text(record(value)["provider"]); provider != "" {
			mailers[name] = provider
		}
	}
	return text(s.cfg.Setting("mailers.default").Value), mailers, nil
}

func (s *service) sender(snap snapshot, invite, fallback bool, defaultMailer string) map[string]any {
	name, channel := "passwordResetMailer", "auth.passwordReset.emailChannel"
	if invite {
		name, channel = "invitationMailer", "users.invitations.emailChannel"
	}
	mailer := text(s.setting(snap, name))
	if fallback {
		mailer = ""
	}
	if mailer == "" && !invite {
		if inline := record(s.effective(snap, "auth.email", nil)); len(inline) > 0 {
			return map[string]any{"kind": "inline", "provider": text(inline["provider"])}
		}
	}
	legacy := text(s.cfg.Setting(channel).Value)
	if mailer == "" && legacy == "" {
		mailer = defaultMailer
	}
	if mailer != "" {
		return map[string]any{"kind": "mailer", "mailer": mailer}
	}
	if legacy == "" {
		legacy = "system-email"
	}
	if value := record(s.cfg.Setting("notification.channels." + legacy).Value); len(value) > 0 && value["enabled"] != false {
		return map[string]any{"kind": "legacyChannel"}
	}
	return map[string]any{"kind": "none"}
}
