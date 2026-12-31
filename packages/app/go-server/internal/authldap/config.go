// Package authldap implements directory sign-in and administrative diagnostics.
package authldap

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/go-ldap/ldap/v3"
	"github.com/youmark/pkcs8"
	"nocobase.local/server/internal/config"
)

const matchingRule = "1.2.840.113556.1.4.1941"

var locales = []string{"en-US", "zh-CN", "zh-TW", "ja-JP", "es-ES", "pt-BR", "fr-FR", "de-DE", "vi-VN", "id-ID", "ko-KR", "ru-RU"}
var providerPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,63}$`)
var attributePattern = regexp.MustCompile(`^(?:[A-Za-z][A-Za-z0-9-]*|[0-9]+(?:\.[0-9]+)+)$`)
var placeholderPattern = regexp.MustCompile(`\{\{\s*([^{}]+?)\s*\}\}`)

type searchSettings struct {
	Base   string `json:"base"`
	Filter string `json:"filter"`
	Scope  string `json:"scope"`
}

type attributeSettings struct {
	ID       string  `json:"id"`
	Username string  `json:"username"`
	Email    string  `json:"email"`
	Name     string  `json:"name"`
	Phone    *string `json:"phone"`
}

type userSettings struct {
	AutoCreate            bool     `json:"autoCreate"`
	LinkExistingBy        []string `json:"linkExistingBy"`
	SyncName              bool     `json:"syncName"`
	SyncEmail             bool     `json:"syncEmail"`
	DefaultPermissionSets []string `json:"defaultPermissionSets"`
}

type groupMapping struct {
	Group          string   `json:"group"`
	PermissionSets []string `json:"permissionSets"`
}

type groupSettings struct {
	Mode         string         `json:"mode"`
	Attribute    string         `json:"attribute"`
	Nested       bool           `json:"nested"`
	SearchBase   *string        `json:"searchBase"`
	SearchFilter string         `json:"searchFilter"`
	MatchByName  bool           `json:"matchByName"`
	Mappings     []groupMapping `json:"mappings"`
}

type ldapSettings struct {
	Enabled                          bool
	Label                            string
	Labels                           map[string]string
	DirectoryType, ProviderID        string
	URL                              json.RawMessage
	StartTLS, AllowInsecureTransport bool
	TLS                              struct {
		CA, ServerName, Cert, Key, Passphrase string
		RejectUnauthorized                    bool
	}
	ConnectTimeout, Timeout, Deadline int
	BindDN, BindPassword              string
	UserSearch                        searchSettings
	UserDNTemplate                    string
	Attributes                        attributeSettings
	Users                             userSettings
	Groups                            groupSettings
	endpoints                         []*url.URL
	urls                              []string
	tlsConfig                         *tls.Config
}

type issue struct {
	Level   string         `json:"level"`
	Path    string         `json:"path"`
	Code    string         `json:"code"`
	Params  map[string]any `json:"params"`
	Message string         `json:"message"`
}

func configSettings(cfg config.Config, probe bool) (ldapSettings, []issue) {
	value := cfg.Setting("ldap").Value
	fields, _ := value.(map[string]any)
	directory, _ := fields["directoryType"].(string)
	s := ldapSettings{
		DirectoryType: "activeDirectory", ProviderID: "ldap",
		ConnectTimeout: 5000, Timeout: 10000, Deadline: 20000,
		Attributes: attributeSettings{"objectGUID", "sAMAccountName", "mail", "displayName", new("telephoneNumber")},
		UserSearch: searchSettings{Filter: "(&(objectCategory=person)(objectClass=user)(|(sAMAccountName={{username}})(userPrincipalName={{username}})))", Scope: "sub"},
		Users:      userSettings{AutoCreate: true, SyncName: true, LinkExistingBy: []string{}, DefaultPermissionSets: []string{}},
		Groups:     groupSettings{Mode: "memberOf", Attribute: "memberOf", SearchFilter: "(&(objectClass=group)(member={{dn}}))", Mappings: []groupMapping{}},
		urls:       []string{},
	}
	s.TLS.RejectUnauthorized = true
	if directory == "openldap" {
		s.DirectoryType = directory
		s.Attributes = attributeSettings{"entryUUID", "uid", "mail", "cn", new("telephoneNumber")}
		s.UserSearch.Filter = "(&(objectClass=inetOrgPerson)(uid={{username}}))"
		s.Groups.Mode = "search"
		s.Groups.SearchFilter = "(&(objectClass=groupOfNames)(member={{dn}}))"
	}
	defaults := s
	issues := []issue{}
	add := func(path, code, message string, params map[string]any) {
		if params == nil {
			params = map[string]any{}
		}
		issues = append(issues, issue{"error", path, code, params, message})
	}
	if value != nil {
		raw, err := json.Marshal(value)
		if err != nil || json.Unmarshal(raw, &s) != nil {
			add("", "INVALID_CONFIGURATION", "must contain valid LDAP settings.", nil)
		}
	}
	s.Label = strings.TrimSpace(s.Label)
	for locale, label := range s.Labels {
		if !slices.Contains(locales, locale) || strings.TrimSpace(label) == "" {
			add("labels", "LABEL", "must map supported locales to non-empty text.", map[string]any{"locales": strings.Join(locales, ", ")})
			break
		}
	}
	s.ProviderID = strings.TrimSpace(s.ProviderID)
	if !providerPattern.MatchString(s.ProviderID) {
		add("providerId", "PROVIDER_ID", "must start with a lower-case letter and hold only lower-case letters, digits and hyphens (at most 64).", nil)
	}
	if other := reservedProvider(cfg, s.ProviderID); other != "" {
		add("providerId", "PROVIDER_ID_RESERVED", "is already the account provider id of another sign-in method.", map[string]any{"method": other})
	}
	for _, choice := range []struct {
		path, value string
		allowed     []string
	}{
		{"directoryType", s.DirectoryType, []string{"activeDirectory", "openldap"}},
		{"userSearch.scope", s.UserSearch.Scope, []string{"sub", "one"}},
		{"groups.mode", s.Groups.Mode, []string{"memberOf", "search", "none"}},
	} {
		if !slices.Contains(choice.allowed, choice.value) {
			add(choice.path, "ONE_OF", "must be one of: "+strings.Join(choice.allowed, ", ")+".", map[string]any{"values": strings.Join(choice.allowed, ", ")})
		}
	}
	for _, timer := range []struct {
		path            string
		value, min, max int
	}{{"connectTimeout", s.ConnectTimeout, 100, 120000}, {"timeout", s.Timeout, 100, 120000}, {"deadline", s.Deadline, 1000, 300000}} {
		if timer.value < timer.min || timer.value > timer.max {
			add(timer.path, "NUMBER_RANGE", fmt.Sprintf("must be a whole number from %d to %d.", timer.min, timer.max), map[string]any{"min": timer.min, "max": timer.max})
		}
	}
	for _, attr := range []struct {
		path     string
		value    *string
		fallback string
	}{
		{"attributes.id", &s.Attributes.ID, defaults.Attributes.ID}, {"attributes.username", &s.Attributes.Username, defaults.Attributes.Username},
		{"attributes.email", &s.Attributes.Email, defaults.Attributes.Email}, {"attributes.name", &s.Attributes.Name, defaults.Attributes.Name},
		{"attributes.phone", s.Attributes.Phone, ""}, {"groups.attribute", &s.Groups.Attribute, defaults.Groups.Attribute},
	} {
		if attr.value == nil {
			continue
		}
		*attr.value = strings.TrimSpace(*attr.value)
		if *attr.value == "" {
			*attr.value = attr.fallback
		}
		if *attr.value != "" && !attributePattern.MatchString(*attr.value) {
			add(attr.path, "ATTRIBUTE_NAME", "must be an attribute name.", nil)
		}
	}
	if s.Attributes.Phone != nil && *s.Attributes.Phone == "" {
		s.Attributes.Phone = nil
	}
	switch strings.ToLower(s.Attributes.ID) {
	case "objectguid":
		s.Attributes.ID = "objectGUID"
	case "entryuuid":
		s.Attributes.ID = "entryUUID"
	default:
		add("attributes.id", "IDENTIFIER_UNSUPPORTED", "must be objectGUID or entryUUID.", nil)
	}
	s.UserSearch.Filter = defaultText(s.UserSearch.Filter, defaults.UserSearch.Filter)
	s.Groups.SearchFilter = defaultText(s.Groups.SearchFilter, defaults.Groups.SearchFilter)
	s.UserSearch.Base = trimDN(s.UserSearch.Base)
	s.BindDN, s.UserDNTemplate = trimDN(s.BindDN), trimDN(s.UserDNTemplate)
	if s.Groups.SearchBase != nil {
		s.Groups.SearchBase = nullable(trimDN(*s.Groups.SearchBase))
	}
	validateTemplate := func(path, template string, dn bool, allowed ...string) {
		found := false
		for _, match := range placeholderPattern.FindAllStringSubmatch(template, -1) {
			if slices.Contains(allowed, match[1]) {
				found = true
			} else {
				add(path, "PLACEHOLDER_UNKNOWN", "uses an unknown placeholder.", map[string]any{"name": match[1], "allowed": "{{" + strings.Join(allowed, "}}, {{") + "}}"})
			}
		}
		if !found {
			add(path, "PLACEHOLDER_MISSING", "must include a user placeholder.", map[string]any{"placeholders": "{{" + strings.Join(allowed, "}} or {{") + "}}"})
		}
		if dn {
			if !validDN(render(template, "test", "")) {
				add(path, "INVALID_DN", "must be an LDAP distinguished name.", nil)
			}
		} else if _, err := ldap.CompileFilter(render(template, "test", "cn=test")); err != nil {
			add(path, "FILTER_SHAPE", "must be one parenthesized LDAP filter.", nil)
		}
	}
	validateTemplate("userSearch.filter", s.UserSearch.Filter, false, "username")
	validateTemplate("groups.searchFilter", s.Groups.SearchFilter, false, "dn", "username")
	if s.UserDNTemplate != "" {
		validateTemplate("userDnTemplate", s.UserDNTemplate, true, "username")
	}
	s.Users.LinkExistingBy = unique(s.Users.LinkExistingBy)
	for _, name := range s.Users.LinkExistingBy {
		if name != "username" && name != "email" {
			add("users.linkExistingBy", "LINK_ATTRIBUTES", "must be a list of username and email.", nil)
			break
		}
	}
	s.Users.DefaultPermissionSets = unique(s.Users.DefaultPermissionSets)
	for _, key := range s.Users.DefaultPermissionSets {
		if strings.TrimSpace(key) == "" {
			add("users.defaultPermissionSets", "PERMISSION_SETS", "must be a list of permission set keys.", nil)
			break
		}
	}
	if s.Groups.Mappings == nil {
		s.Groups.Mappings = []groupMapping{}
	}
	for i := range s.Groups.Mappings {
		mapping := &s.Groups.Mappings[i]
		if strings.TrimSpace(mapping.Group) == "" || mapping.PermissionSets == nil || slices.ContainsFunc(mapping.PermissionSets, func(key string) bool { return strings.TrimSpace(key) == "" }) {
			add("groups.mappings", "MAPPINGS", "must be a list of { group, permissionSets }.", nil)
		}
		mapping.PermissionSets = unique(mapping.PermissionSets)
		if strings.Contains(mapping.Group, "=") {
			if _, _, valid := groupDN(mapping.Group); !valid {
				add("groups.mappings", "MAPPING_INVALID_DN", "entry is not a valid DN.", map[string]any{"index": i + 1})
			}
		} else if !s.Groups.MatchByName {
			add("groups.mappings", "MAPPING_NOT_DN", "write the group’s full DN, or turn on groups.matchByName.", map[string]any{"index": i + 1})
		}
	}
	var urls []string
	if len(s.URL) > 0 && string(s.URL) != "null" {
		var single string
		if json.Unmarshal(s.URL, &single) == nil {
			urls = []string{single}
		} else if json.Unmarshal(s.URL, &urls) != nil {
			add("url", "URL_LIST", "must be a URL or a list of URLs.", nil)
		}
	}
	if len(urls) > 10 {
		add("url", "URL_TOO_MANY", "lists more than 10 servers.", map[string]any{"max": 10})
	}
	for i, text := range urls {
		if strings.TrimSpace(text) == "" {
			continue
		}
		ep := ldapURL(text)
		if ep == nil {
			add("url", "URL_INVALID", "must be an ldap:// or ldaps:// URL made of a host and an optional port.", map[string]any{"index": i + 1})
			s.urls = append(s.urls, fmt.Sprintf("(invalid URL #%d)", i+1))
			continue
		}
		s.urls = append(s.urls, ep.String())
		s.endpoints = append(s.endpoints, ep)
		if s.StartTLS && ep.Scheme == "ldaps" {
			add("startTls", "STARTTLS_WITH_LDAPS", "applies to ldap:// URLs only; an ldaps:// URL is already encrypted.", nil)
		}
		if (s.Enabled || probe) && ep.Scheme == "ldap" && !s.StartTLS {
			add("url", "URL_INSECURE", "requires ldaps:// or StartTLS to protect directory credentials.", map[string]any{"index": i + 1})
		}
	}
	if s.Enabled || probe {
		if len(s.urls) == 0 {
			add("url", "REQUIRED", "is required while LDAP is enabled.", nil)
		}
		if s.UserDNTemplate == "" && s.UserSearch.Base == "" {
			add("userSearch.base", "SEARCH_BASE_REQUIRED", "is required while LDAP is enabled, unless userDnTemplate is set.", nil)
		}
		if s.BindDN != "" && s.BindPassword == "" {
			add("bindPassword", "BIND_PASSWORD_REQUIRED", "is required with bindDn; set LDAP_BIND_PASSWORD.", nil)
		}
		if !s.TLS.RejectUnauthorized {
			add("tls.rejectUnauthorized", "CERTIFICATE_UNCHECKED", "must be true to verify the directory certificate.", nil)
		}
		if s.Groups.Nested && s.DirectoryType != "activeDirectory" {
			add("groups.nested", "NESTED_NEEDS_AD", "needs Active Directory; other directories have no transitive membership rule.", nil)
		}
		if len(issues) == 0 {
			var path, code, message string
			s.tlsConfig, path, code, message = tlsOptions(s)
			if code != "" {
				add(path, code, message, nil)
			}
		}
	}
	if s.Groups.MatchByName && len(s.Groups.Mappings) > 0 {
		issues = append(issues, issue{"warning", "groups.matchByName", "MATCH_BY_NAME", map[string]any{}, "matches every group of that name. Prefer full DNs."})
	}
	return s, issues
}

func reservedProvider(cfg config.Config, provider string) string {
	if provider == "credential" {
		return "emailAndPassword"
	}
	for name, entry := range cfg.Auth.Authenticators {
		if entry["type"] == "oidc" && provider == name || entry["type"] == "social" && entry["provider"] == provider {
			return "authenticators." + name
		}
	}
	if cfg.Setting("auth.socialProviders."+provider).Value != nil {
		return "socialProviders." + provider
	}
	if plugins, ok := cfg.Setting("auth.plugins").Value.([]any); ok {
		for _, plugin := range plugins {
			entry, _ := plugin.(map[string]any)
			for _, key := range []string{"providers", "defaultSSO", "config"} {
				options, _ := entry["options"].(map[string]any)
				for _, list := range []any{entry[key], options[key]} {
					items, _ := list.([]any)
					for _, item := range items {
						declared, _ := item.(map[string]any)
						if declared["providerId"] == provider {
							return "auth.plugins"
						}
					}
				}
			}
		}
	}
	return ""
}

func ldapURL(value string) *url.URL {
	ep, err := url.Parse(strings.TrimSpace(value))
	if err != nil || ep.Scheme != "ldap" && ep.Scheme != "ldaps" || ep.Hostname() == "" || strings.Contains(ep.Hostname(), "%") || ep.User != nil || ep.Path != "" && ep.Path != "/" || ep.RawQuery != "" || ep.ForceQuery || strings.Contains(value, "#") || strings.HasSuffix(ep.Host, ":") {
		return nil
	}
	if port := ep.Port(); port != "" {
		if number, err := strconv.Atoi(port); err != nil || number < 1 || number > 65535 {
			return nil
		}
	}
	ep.Path, ep.RawPath = "", ""
	return ep
}

func tlsOptions(s ldapSettings) (*tls.Config, string, string, string) {
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: strings.TrimSpace(s.TLS.ServerName)}
	if s.TLS.CA != "" {
		ca, err := pemBytes(s.TLS.CA)
		roots := x509.NewCertPool()
		if err != nil || !roots.AppendCertsFromPEM(ca) {
			return nil, "tls.ca", "CA_UNREADABLE", "is neither CA PEM text nor a readable CA file."
		}
		tlsConfig.RootCAs = roots
	}
	if s.TLS.Key == "" && s.TLS.Passphrase != "" {
		return nil, "tls.passphrase", "CLIENT_PASSPHRASE_WITHOUT_KEY", "is set, but tls.key is not."
	}
	if (s.TLS.Cert == "") != (s.TLS.Key == "") {
		return nil, "tls.cert", "CLIENT_CERT_PAIR", "needs both tls.cert and tls.key."
	}
	if s.TLS.Cert != "" {
		cert, err := pemBytes(s.TLS.Cert)
		if block, _ := pem.Decode(cert); err != nil || block == nil || block.Type != "CERTIFICATE" {
			return nil, "tls.cert", "CLIENT_CERT_UNREADABLE", "must hold a readable client certificate."
		}
		key, err := pemBytes(s.TLS.Key)
		block, _ := pem.Decode(key)
		if err != nil || block == nil {
			return nil, "tls.key", "CLIENT_KEY_UNREADABLE", "must hold a readable client private key."
		}
		if block.Type == "ENCRYPTED PRIVATE KEY" {
			parsed, err := pkcs8.ParsePKCS8PrivateKey(block.Bytes, []byte(s.TLS.Passphrase))
			if err != nil {
				return nil, "tls.key", "CLIENT_KEY_UNREADABLE", "must hold a readable client private key."
			}
			encoded, err := x509.MarshalPKCS8PrivateKey(parsed)
			if err != nil {
				return nil, "tls.key", "CLIENT_KEY_UNREADABLE", "must hold a readable client private key."
			}
			key = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: encoded})
		} else if x509.IsEncryptedPEMBlock(block) {
			decoded, err := x509.DecryptPEMBlock(block, []byte(s.TLS.Passphrase))
			if err != nil {
				return nil, "tls.key", "CLIENT_KEY_UNREADABLE", "must hold a readable client private key."
			}
			key = pem.EncodeToMemory(&pem.Block{Type: block.Type, Bytes: decoded})
		}
		pair, err := tls.X509KeyPair(cert, key)
		if err != nil {
			if strings.Contains(err.Error(), "does not match") || strings.Contains(err.Error(), "does not implement") {
				return nil, "tls.key", "CLIENT_KEY_MISMATCH", "is not the private key of the certificate in tls.cert."
			}
			return nil, "tls.key", "CLIENT_KEY_UNREADABLE", "must hold a readable client private key."
		}
		tlsConfig.Certificates = []tls.Certificate{pair}
	}
	return tlsConfig, "", "", ""
}

func pemBytes(value string) ([]byte, error) {
	value = strings.TrimSpace(value)
	if strings.Contains(value, "-----BEGIN ") {
		return []byte(value), nil
	}
	return os.ReadFile(value)
}

func trimDN(value string) string {
	value = strings.TrimLeft(value, " \t\r\n")
	for len(value) > 0 && strings.ContainsRune(" \t\r\n", rune(value[len(value)-1])) {
		escapes := 0
		for i := len(value) - 2; i >= 0 && value[i] == '\\'; i-- {
			escapes++
		}
		if escapes%2 != 0 {
			break
		}
		value = value[:len(value)-1]
	}
	return value
}

func validDN(value string) bool {
	dn, err := ldap.ParseDN(value)
	return err == nil && len(dn.RDNs) > 0
}

func defaultText(value, fallback string) string {
	if value = strings.TrimSpace(value); value != "" {
		return value
	}
	return fallback
}

func nullable(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

func unique(values []string) []string {
	result := make([]string, 0, len(values))
	seen := make(map[string]bool, len(values))
	for _, value := range values {
		if !seen[value] {
			result = append(result, value)
			seen[value] = true
		}
	}
	return result
}

func render(template, username, dn string) string {
	return placeholderPattern.ReplaceAllStringFunc(template, func(token string) string {
		switch strings.TrimSpace(token[2 : len(token)-2]) {
		case "username":
			return username
		case "dn":
			return dn
		default:
			return token
		}
	})
}

func firstError(issues []issue) *issue {
	for index := range issues {
		if issues[index].Level == "error" {
			return &issues[index]
		}
	}
	return nil
}

func endpointEnabled(cfg config.Config) bool {
	switch paths := cfg.Auth.Settings["disabledPaths"].(type) {
	case []any:
		return !slices.Contains(paths, any("/sign-in/ldap"))
	case []string:
		return !slices.Contains(paths, "/sign-in/ldap")
	}
	return true
}

func signInDetails(cfg config.Config) (enabled bool, label string, labels map[string]string) {
	installed, _ := cfg.LDAPAuthPlugin()
	enabled = cfg.Setting("ldap.enabled").Value == true && installed && endpointEnabled(cfg)
	label, _ = cfg.Setting("ldap.label").Value.(string)
	for _, locale := range locales {
		if text, ok := cfg.Setting("ldap.labels." + locale).Value.(string); ok && strings.TrimSpace(text) != "" {
			if labels == nil {
				labels = make(map[string]string)
			}
			labels[locale] = strings.TrimSpace(text)
		}
	}
	return enabled, strings.TrimSpace(label), labels
}

// SignInMethod returns the configured LDAP form for the authentication registry.
func SignInMethod(_ context.Context, _ *sql.DB, cfg config.Config, locale string) (map[string]any, error) {
	enabled, fallback, labels := signInDetails(cfg)
	if !enabled {
		return nil, nil
	}
	label := labels[locale]
	language, _, _ := strings.Cut(locale, "-")
	if label == "" && language != "zh" && language != "" {
		for _, key := range locales {
			lang, _, _ := strings.Cut(key, "-")
			if lang == language {
				label = labels[key]
				if label != "" {
					break
				}
			}
		}
	}
	label = defaultText(label, defaultText(fallback, defaultText(labels["en-US"], "LDAP")))
	return map[string]any{"name": "ldap", "type": "ldap", "label": label, "mode": "form"}, nil
}
