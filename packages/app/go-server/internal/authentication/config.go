package authentication

import (
	"context"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"strings"
	"time"

	"nocobase.local/server/internal/config"
)

const authSecretPurpose = "@nocobase/app-plugin-authentication/better-auth"
const secretsSalt = "nocobase/secrets/v1"

var base64Key = regexp.MustCompile(`^[A-Za-z0-9+/_-]+={0,2}$`)

func ConfiguredSessionCookie(cfg config.Config) (string, error) {
	opts := cookieOptions(cfg)
	if err := applyCookieConfig(&opts, cfg.Auth.Advanced); err != nil {
		return "", err
	}
	settings, err := newCookieSettings(opts)
	return settings.names["session_token"], err
}

func cookieOptions(cfg config.Config) Options {
	origin := cfg.App.PublicOrigin
	if origin == "" {
		origin = cfg.Auth.BaseURL
	}
	return Options{AppName: cfg.App.Name, BasePath: cfg.App.PublicBasePath, PublicOrigin: origin,
		ListenPort: cfg.Server.Port, Production: cfg.NodeEnv() == "production"}
}

// FromConfig resolves the original provider's app-scoped cookie and signing settings.
func FromConfig(cfg config.Config) (Options, error) {
	auth := cfg.Auth
	ldapPlugin, err := cfg.LDAPAuthPlugin()
	if err != nil {
		return Options{}, err
	}
	secret, err := resolveSecret(auth.Secret, auth.Secrets, cfg.SecretKeys)
	if err != nil {
		return Options{}, err
	}
	cookies := cookieOptions(cfg)
	opts := Options{
		Secret: secret, AppName: cookies.AppName, BasePath: cookies.BasePath,
		PublicOrigin: cookies.PublicOrigin, ListenPort: cookies.ListenPort,
		Production: cookies.Production, TrustedOrigins: auth.TrustedOrigins,
		PasswordDisabled:         !auth.EmailAndPassword.Enabled,
		SignUpDisabled:           auth.EmailAndPassword.DisableSignUp,
		SignUpWithoutSession:     !auth.EmailAndPassword.AutoSignIn,
		RequireEmailVerification: auth.EmailAndPassword.RequireEmailVerification,
		MinPasswordLength:        auth.EmailAndPassword.MinPasswordLength,
		MaxPasswordLength:        auth.EmailAndPassword.MaxPasswordLength,
		ExpiresIn:                time.Duration(auth.Session.ExpiresIn) * time.Second,
		DisableRefresh:           auth.Session.DisableSessionRefresh,
		DeviceAuthenticators:     auth.Authenticators,
		factorAuthenticators:     auth.Authenticators,
		factorSecrets:            factorSecretConfig(auth.Secret, auth.Secrets, cfg.SecretKeys, secret),
		LegacyAPIKeys:            legacyAPIKeyOptions(cfg),
		liveSettings: func(path string) bool {
			setting := cfg.Setting(path)
			return cfg.StoreEnabled() && !setting.Locked && setting.Variable == ""
		},
	}
	opts.clientAddress, err = NewClientAddress(auth.Advanced)
	if err != nil {
		return Options{}, err
	}
	opts.disableIPTracking, _ = mapValue(auth.Advanced, "ipAddress")["disableIpTracking"].(bool)
	password := mapValue(auth.Settings, "emailAndPassword")
	opts.PreserveSessionsOnPasswordReset = password["revokeSessionsOnPasswordReset"] == false
	opts.PasswordResetExpiresIn = configuredDuration(password["resetPasswordTokenExpiresIn"])
	opts.PasswordResetDisabled = mapValue(auth.Settings, "passwordReset")["enabled"] == false
	verification := mapValue(auth.Settings, "emailVerification")
	if value, ok := verification["sendOnSignUp"].(bool); ok {
		opts.SendVerificationOnSignUp = &value
	}
	opts.SendVerificationOnSignIn, _ = verification["sendOnSignIn"].(bool)
	opts.SignInAfterVerification, _ = verification["autoSignInAfterVerification"].(bool)
	opts.EmailVerificationExpiresIn = configuredDuration(verification["expiresIn"])
	changeEmail := mapValue(mapValue(auth.Settings, "user"), "changeEmail")
	opts.ChangeEmailEnabled, _ = changeEmail["enabled"].(bool)
	opts.UpdateUnverifiedEmail, _ = changeEmail["updateEmailWithoutVerification"].(bool)
	if raw := mapValue(auth.Settings, "session"); raw != nil {
		if _, specified := raw["updateAge"]; specified {
			age := time.Duration(auth.Session.UpdateAge) * time.Second
			opts.UpdateAge = &age
		}
		opts.DeferRefresh, _ = raw["deferSessionRefresh"].(bool)
		opts.preserveSessionInDatabase, _ = raw["preserveSessionInDatabase"].(bool)
		if value, ok := raw["freshAge"].(int); ok && value >= 0 && value <= 365*86400 {
			age := time.Duration(value) * time.Second
			opts.SessionFreshAge = &age
		}
	}
	if auth.Session.UpdateAge != 0 && opts.UpdateAge == nil {
		age := time.Duration(auth.Session.UpdateAge) * time.Second
		opts.UpdateAge = &age
	}
	opts.secondaryOnlySessions = auth.Settings != nil && !auth.Session.StoreSessionInDatabase
	for key, value := range auth.Settings {
		switch key {
		case "emailAndPassword":
			for name := range mapValue(auth.Settings, key) {
				switch name {
				case "enabled", "disableSignUp", "autoSignIn", "requireEmailVerification", "minPasswordLength", "maxPasswordLength", "revokeSessionsOnPasswordReset", "resetPasswordTokenExpiresIn":
				default:
					opts.PasswordPolicyUnsupported = true
				}
			}
		case "session":
			for name, option := range mapValue(auth.Settings, key) {
				switch name {
				case "expiresIn", "updateAge", "disableSessionRefresh", "deferSessionRefresh", "storeSessionInDatabase", "cookieCache", "freshAge", "preserveSessionInDatabase":
				case "additionalFields":
					if configured(option) {
						opts.SessionPolicyUnsupported = true
					}
				default:
					opts.SessionPolicyUnsupported = true
				}
			}
		case "plugins", "hooks", "databaseHooks":
			if plugins, ok := value.([]any); key == "plugins" && ldapPlugin && ok && len(plugins) == 1 {
				continue
			}
			if configured(value) {
				opts.PasswordPolicyUnsupported = true
				opts.SessionPolicyUnsupported = true
			}
		case "advanced", "authenticators", "baseURL", "basePath", "secret", "secrets", "trustedOrigins", "appName", "rateLimit", "account", "passwordReset", "email", "emailVerification", "socialProviders", "logger", "disabledPaths", "user":
		default:
			if configured(value) {
				opts.PasswordPolicyUnsupported = true
				opts.SessionPolicyUnsupported = true
			}
		}
	}
	switch paths := auth.Settings["disabledPaths"].(type) {
	case []string:
		opts.DisabledPaths = paths
	case []any:
		for _, path := range paths {
			if value, ok := path.(string); ok {
				opts.DisabledPaths = append(opts.DisabledPaths, value)
			}
		}
	}
	account := mapValue(auth.Settings, "account")
	opts.AllowUnlinkingAll, _ = mapValue(account, "accountLinking")["allowUnlinkingAll"].(bool)
	user := mapValue(auth.Settings, "user")
	if configured(account["storeAccountCookie"]) || configured(account["fields"]) || configured(account["modelName"]) || configured(user["additionalFields"]) {
		opts.PasswordPolicyUnsupported = true
	}
	if configured(user["fields"]) || configured(user["modelName"]) {
		opts.SessionPolicyUnsupported = true
	}
	rules := mapValue(auth.Settings, "rateLimit")
	if configured(rules["customRules"]) || configured(rules["storage"]) || configured(rules["customStorage"]) {
		opts.PasswordPolicyUnsupported = true
	}
	opts.rateLimitEnabled = opts.Production
	if raw, exists := rules["enabled"]; exists {
		value, ok := raw.(bool)
		if !ok {
			return Options{}, errors.New("auth.rateLimit.enabled must be true or false")
		}
		opts.rateLimitEnabled = value
	}
	if raw, exists := rules["window"]; exists {
		value, ok := raw.(int)
		if !ok || value < 1 || value > 86400 {
			return Options{}, errors.New("auth.rateLimit.window must be an integer between 1 and 86400")
		}
		opts.RateLimitWindow = time.Duration(value) * time.Second
	}
	if raw, exists := rules["max"]; exists {
		value, ok := raw.(int)
		if !ok || value < 1 || value > 100000 {
			return Options{}, errors.New("auth.rateLimit.max must be an integer between 1 and 100000")
		}
		opts.RateLimitMax = value
	}
	applyAuthenticators(&opts, auth.Authenticators)
	if err := applyCookieConfig(&opts, auth.Advanced); err != nil {
		return Options{}, err
	}
	return opts, nil
}

func applyAuthenticators(opts *Options, authenticators map[string]map[string]any) {
	var foundUsername, enabledUsername bool
	for _, entry := range authenticators {
		enabled := entry["enabled"] != false
		switch entry["type"] {
		case "username":
			foundUsername = true
			enabledUsername = enabledUsername || enabled
			if enabled {
				for option := range entry {
					switch option {
					case "type", "enabled", "displayUsername":
					default:
						opts.PasswordPolicyUnsupported = true
					}
				}
			}
		case "bearer":
			opts.BearerEnabled = opts.BearerEnabled || enabled
			if enabled {
				for option := range entry {
					if option != "type" && option != "enabled" {
						opts.BearerRequireSignature = true
					}
				}
			}
		case "two-factor", "api-key", "device-authorization", "social", "oidc":
			// These authenticators resolve their own policies.
		default:
			if enabled {
				opts.PasswordPolicyUnsupported = true
				opts.SessionPolicyUnsupported = true
			}
		}
	}
	opts.UsernameDisabled = foundUsername && !enabledUsername
}

func applyCookieConfig(opts *Options, advanced map[string]any) error {
	if prefix, ok := advanced["cookiePrefix"].(string); ok {
		opts.CookiePrefix = prefix
		if prefix == "" {
			opts.CookiePrefix = "better-auth"
		}
	}
	if secure, ok := advanced["useSecureCookies"].(bool); ok {
		opts.SecureCookies = &secure
	}
	if cross := mapValue(advanced, "crossSubDomainCookies"); cross["enabled"] == true {
		opts.CookieDomain, _ = cross["domain"].(string)
		if opts.CookieDomain == "" {
			origin, err := url.Parse(opts.PublicOrigin)
			if err != nil || origin.Hostname() == "" {
				return errors.New("cross-domain authentication cookies require a public origin or domain")
			}
			opts.CookieDomain = origin.Hostname()
		}
	}
	attrs := mapValue(advanced, "defaultCookieAttributes")
	opts.CookiePath, _ = attrs["path"].(string)
	if domain, ok := attrs["domain"].(string); ok {
		opts.CookieDomain = domain
	}
	for name := range attrs {
		if name != "path" && name != "domain" {
			opts.PasswordPolicyUnsupported = true
		}
	}
	if custom := mapValue(advanced, "cookies"); len(custom) != 0 {
		opts.CookieNames = make(map[string]string, len(cookieKinds))
		for _, kind := range cookieKinds {
			cookie := mapValue(custom, kind)
			if name, ok := cookie["name"].(string); ok {
				opts.CookieNames[kind] = name
			}
			if configured(cookie["attributes"]) {
				opts.PasswordPolicyUnsupported = true
				opts.SessionPolicyUnsupported = true
			}
		}
	}
	return nil
}

func configuredDuration(value any) time.Duration {
	if seconds, ok := value.(int); ok && seconds > 0 && seconds <= 365*86400 {
		return time.Duration(seconds) * time.Second
	}
	return 0
}

func mapValue(values map[string]any, key string) map[string]any {
	value, _ := values[key].(map[string]any)
	return value
}

func configured(value any) bool {
	switch value := value.(type) {
	case nil:
		return false
	case bool:
		return value
	case string:
		return value != ""
	case []any:
		return len(value) > 0
	case []string:
		return len(value) > 0
	case map[string]any:
		return len(value) > 0
	default:
		return true
	}
}

func validSecret(value string) bool {
	switch strings.TrimSpace(value) {
	case "", "replace-with-a-unique-secret", "better-auth-secret-12345678901234567890":
		return false
	default:
		return true
	}
}

func resolveSecret(legacy string, explicit []config.AuthSecret, master []config.SecretKey) (string, error) {
	if strings.TrimSpace(legacy) != "" && !validSecret(legacy) {
		return "", errors.New("invalid authentication signing secret")
	}
	versions := make(map[int]struct{})
	checkVersion := func(version int) bool {
		_, repeated := versions[version]
		versions[version] = struct{}{}
		return !repeated && version >= 0
	}
	if len(explicit) != 0 {
		for _, entry := range explicit {
			if !checkVersion(entry.Version) || !validSecret(entry.Value) {
				return "", errors.New("invalid authentication secret keyring")
			}
		}
		// Better Auth's signed session cookies use only the current signing secret.
		return explicit[0].Value, nil
	}
	if len(master) == 0 {
		if !validSecret(legacy) {
			return "", errors.New("authentication signing secret is missing")
		}
		return legacy, nil
	}
	var current []byte
	for _, entry := range master {
		key := decodeMasterKey(entry.Key)
		if !checkVersion(entry.Version) || !validSecret(entry.Key) || len(key) < 32 {
			return "", errors.New("invalid application secret keyring")
		}
		if current == nil {
			current = key
		}
	}
	key, err := hkdf.Key(sha256.New, current, []byte(secretsSalt), authSecretPurpose, 32)
	if err != nil {
		return "", errors.New("derive authentication signing secret")
	}
	return base64.RawURLEncoding.EncodeToString(key), nil
}

func decodeMasterKey(value string) []byte {
	value = strings.TrimSpace(value)
	if len(value) >= 64 {
		if decoded, err := hex.DecodeString(value); err == nil {
			return decoded
		}
	}
	if base64Key.MatchString(value) {
		normalized := strings.NewReplacer("-", "+", "_", "/").Replace(strings.TrimRight(value, "="))
		if len(normalized)%4 == 1 {
			normalized = normalized[:len(normalized)-1]
		}
		if decoded, err := base64.RawStdEncoding.DecodeString(normalized); err == nil && len(decoded) >= 32 {
			return decoded
		}
	}
	return []byte(value)
}

type loginPolicy struct {
	passwordDisabled, usernameDisabled, requireVerified, unsupported, sessionUnsupported, bearerDisabled bool
	signUpDisabled, signUpWithoutSession, resetDisabled, preserveResetSessions                           bool
	minPasswordLength, maxPasswordLength, limitMax                                                       int
	resetExpires                                                                                         time.Duration
	expiresIn, updateAge, limitWindow, freshAge                                                          time.Duration
	factor                                                                                               factorPolicy
	limitEnabled                                                                                         bool
	secondaryOnlySessions                                                                                bool
}

type requestPolicy struct {
	service *Service
	policy  loginPolicy
}

type requestPolicyKey struct{}

func (s *Service) currentPolicy(ctx context.Context, db policyQuery) (loginPolicy, error) {
	if db == s.db {
		if cached, ok := ctx.Value(requestPolicyKey{}).(*requestPolicy); ok && cached.service == s {
			return cached.policy, nil
		}
	}
	policy := loginPolicy{
		passwordDisabled: s.options.PasswordDisabled, usernameDisabled: s.options.UsernameDisabled,
		signUpDisabled: s.options.SignUpDisabled, signUpWithoutSession: s.options.SignUpWithoutSession,
		resetDisabled: s.options.PasswordResetDisabled, preserveResetSessions: s.options.PreserveSessionsOnPasswordReset,
		resetExpires:      s.options.PasswordResetExpiresIn,
		requireVerified:   s.options.RequireEmailVerification,
		minPasswordLength: s.options.MinPasswordLength, maxPasswordLength: s.options.MaxPasswordLength,
		unsupported: s.options.PasswordPolicyUnsupported, sessionUnsupported: s.options.SessionPolicyUnsupported,
		bearerDisabled: !s.options.BearerEnabled,
		expiresIn:      s.options.ExpiresIn, updateAge: s.updateAge,
		limitEnabled: s.options.rateLimitEnabled, limitWindow: s.options.RateLimitWindow, limitMax: s.options.RateLimitMax,
		freshAge: betterAuthFreshAge(s.options.SessionFreshAge), secondaryOnlySessions: s.options.secondaryOnlySessions,
	}
	var factors factorOverrides
	if !s.configStore {
		policy.sessionUnsupported = policy.sessionUnsupported || s.secondary != nil && !s.postgres && policy.secondaryOnlySessions
		policy.factor = s.factorPolicy(nil)
		return policy, nil
	}
	rows, err := db.QueryContext(ctx, `SELECT "path", CASE WHEN "sealed_value" IS NULL THEN "value" ELSE NULL END FROM "config_entries"
		WHERE "path" = 'auth' OR "path" LIKE 'auth.%'`)
	if err != nil {
		return policy, err
	}
	defer rows.Close()
	for rows.Next() {
		var path string
		var value []byte
		if err := rows.Scan(&path, &value); err != nil {
			return policy, err
		}
		if s.options.liveSettings == nil || s.options.liveSettings(path) {
			policy.apply(path, value)
			factors.add(path, value)
		}
	}
	// Without a shared cache the database remains the session store, as in Better Auth.
	policy.sessionUnsupported = policy.sessionUnsupported || s.secondary != nil && !s.postgres && policy.secondaryOnlySessions
	policy.factor = s.factorPolicy(factors)
	return policy, rows.Err()
}

func (p *loginPolicy) apply(path string, value []byte) {
	var flag bool
	var number int
	switch path {
	case "auth.emailAndPassword.enabled":
		p.passwordDisabled = !readSetting(value, &flag) || !flag
	case "auth.emailAndPassword.requireEmailVerification":
		p.requireVerified = !readSetting(value, &flag) || flag
	case "auth.emailAndPassword.minPasswordLength":
		if readSetting(value, &number) && number > 0 {
			p.minPasswordLength = number
		} else {
			p.unsupported = true
		}
	case "auth.emailAndPassword.maxPasswordLength":
		if readSetting(value, &number) && number > 0 {
			p.maxPasswordLength = number
		} else {
			p.unsupported = true
		}
	case "auth.session.storeSessionInDatabase":
		valid := readSetting(value, &flag)
		p.sessionUnsupported = p.sessionUnsupported || !valid
		p.secondaryOnlySessions = !flag
	case "auth.session.expiresIn", "auth.session.updateAge", "auth.session.freshAge":
		if !readSetting(value, &number) || number < 0 || number > int((365*24*time.Hour).Seconds()) {
			p.sessionUnsupported = true
		} else if path == "auth.session.expiresIn" && number > 0 {
			p.expiresIn = time.Duration(number) * time.Second
		} else if path == "auth.session.updateAge" {
			p.updateAge = time.Duration(number) * time.Second
		} else if path == "auth.session.freshAge" {
			p.freshAge = time.Duration(number) * time.Second
		}
	case "auth.authenticators.username.enabled":
		p.usernameDisabled = !readSetting(value, &flag) || !flag
	case "auth.authenticators.bearer.enabled":
		p.bearerDisabled = !readSetting(value, &flag) || !flag
	case "auth.rateLimit.window":
		if readSetting(value, &number) && number > 0 && number <= 86400 {
			p.limitWindow = time.Duration(number) * time.Second
		} else {
			p.unsupported = true
		}
	case "auth.rateLimit.max":
		if readSetting(value, &number) && number > 0 {
			p.limitMax = number
		} else {
			p.unsupported = true
		}
	case "auth.emailAndPassword.disableSignUp":
		p.signUpDisabled = !readSetting(value, &flag) || flag
	case "auth.emailAndPassword.autoSignIn":
		p.signUpWithoutSession = !readSetting(value, &flag) || !flag
	case "auth.passwordReset.enabled":
		p.resetDisabled = !readSetting(value, &flag) || !flag
	case "auth.emailAndPassword.revokeSessionsOnPasswordReset":
		p.preserveResetSessions = readSetting(value, &flag) && !flag
	case "auth.emailAndPassword.resetPasswordTokenExpiresIn":
		if readSetting(value, &number) && configuredDuration(number) != 0 {
			p.resetExpires = configuredDuration(number)
		} else {
			p.resetDisabled = true
		}
	case "auth.rateLimit.enabled":
		p.limitEnabled = !readSetting(value, &flag) || flag
	case "auth.session.cookieCache.enabled":
	default:
		if strings.HasPrefix(path, "auth.passwordReset.") || strings.HasPrefix(path, "auth.authenticators.") {
			return
		}
		p.unsupported = true
		p.sessionUnsupported = true
	}
}

func readSetting[T any](raw []byte, value *T) bool {
	return len(raw) != 0 && string(raw) != "null" && json.Unmarshal(raw, value) == nil
}
