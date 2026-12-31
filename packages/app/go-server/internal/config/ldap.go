package config

import (
	"errors"
	"strings"
)

// LDAPAuthPlugin reports the native LDAP endpoint declared by application code's
// deployment configuration. The database configuration store cannot install it.
// The Go equivalent of ldap(runtime) is an auth.plugins entry containing only id: ldap.
func (c Config) LDAPAuthPlugin() (bool, error) {
	plugins, _ := c.Setting("auth.plugins").Value.([]any)
	installed := false
	for _, plugin := range plugins {
		entry, _ := plugin.(map[string]any)
		if entry["id"] != "ldap" {
			continue
		}
		if len(entry) != 1 || !c.HasPlugin("auth-ldap") {
			return false, errors.New("auth.plugins: LDAP requires the auth-ldap server plugin and an entry containing only id: ldap")
		}
		if installed {
			return false, errors.New("auth.plugins: LDAP must be installed once")
		}
		installed = true
	}
	return installed, nil
}

var ldapEnvironment = []variable{
	{"LDAP_ENABLED", "ldap.enabled", 'b'},
	{"LDAP_DIRECTORY_TYPE", "ldap.directoryType", 's'},
	{"LDAP_URL", "ldap.url", 'l'},
	{"LDAP_START_TLS", "ldap.startTls", 'b'},
	{"LDAP_ALLOW_INSECURE_TRANSPORT", "ldap.allowInsecureTransport", 'b'},
	{"LDAP_TLS_CA", "ldap.tls.ca", 's'},
	{"LDAP_TLS_CERT", "ldap.tls.cert", 's'},
	{"LDAP_TLS_KEY", "ldap.tls.key", 's'},
	{"LDAP_TLS_PASSPHRASE", "ldap.tls.passphrase", 's'},
	{"LDAP_TLS_REJECT_UNAUTHORIZED", "ldap.tls.rejectUnauthorized", 'b'},
	{"LDAP_CONNECT_TIMEOUT", "ldap.connectTimeout", 'i'},
	{"LDAP_TIMEOUT", "ldap.timeout", 'i'},
	{"LDAP_BIND_DN", "ldap.bindDn", 's'},
	{"LDAP_BIND_PASSWORD", "ldap.bindPassword", 's'},
	{"LDAP_USER_SEARCH_BASE", "ldap.userSearch.base", 's'},
	{"LDAP_USER_SEARCH_FILTER", "ldap.userSearch.filter", 's'},
	{"LDAP_AUTO_CREATE_USERS", "ldap.users.autoCreate", 'b'},
}

func applyLDAPEnvironment(values map[string]any, env map[string]string) error {
	return applyVariables(values, env, ldapEnvironment)
}

func publicLDAP(values map[string]any) map[string]any {
	public := make(map[string]any)
	if enabled, ok := at(values, "ldap.enabled").(bool); ok {
		public["enabled"] = enabled
	}
	ldap := record(values["ldap"])
	copyStrings(public, ldap, "label", "directoryType")
	for _, locale := range []string{"en-US", "zh-CN", "zh-TW", "ja-JP", "es-ES", "pt-BR", "fr-FR", "de-DE", "vi-VN", "id-ID", "ko-KR", "ru-RU"} {
		path := "labels." + locale
		if label, ok := at(ldap, path).(string); ok && strings.TrimSpace(label) != "" {
			set(public, path, label)
		}
	}
	return public
}
