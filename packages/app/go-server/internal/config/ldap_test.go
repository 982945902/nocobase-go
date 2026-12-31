package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestLDAPEnvironmentAndPublicConfigurationFollowPluginRegistration(t *testing.T) {
	root := t.TempDir()
	code := filepath.Join(root, "dist")
	if err := os.Mkdir(code, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "app.yml"), []byte(`ldap:
  enabled: false
  label: Corporate directory
  labels:
    en-US: English directory
    zh-CN: Chinese directory
    unlisted: not public
  bindPassword: fixture-yaml-secret
  tls:
    key: fixture-private-key
`), 0o600); err != nil {
		t.Fatal(err)
	}
	options := Options{Root: root, ConfigPath: "app.yml", BaseEnv: map[string]string{
		"LDAP_ENABLED": "true", "LDAP_URL": "ldaps://first.example.test, , ldaps://second.example.test",
		"LDAP_DIRECTORY_TYPE": "openldap", "LDAP_BIND_PASSWORD": "fixture-environment-secret", "LDAP_CONNECT_TIMEOUT": "8000",
	}}
	without, err := Load(options)
	if err != nil {
		t.Fatal(err)
	}
	if without.RuntimeConfig().Public["ldap"] != nil || without.Setting("ldap.enabled").Value != false {
		t.Fatal("uninstalled LDAP applied environment or published configuration")
	}
	if err := os.WriteFile(filepath.Join(code, "foundation-plugins.json"), []byte(`{"plugins":[{"packageName":"@nocobase/app-plugin-auth-ldap","server":true}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	with, err := Load(options)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(with.Setting("ldap.url").Value, []string{"ldaps://first.example.test", "ldaps://second.example.test"}) || with.Setting("ldap.connectTimeout").Value != 8000 || with.Setting("ldap.bindPassword").Value != "fixture-environment-secret" {
		t.Fatal("installed LDAP did not apply mapped environment")
	}
	published, err := json.Marshal(with.RuntimeConfig().Public["ldap"])
	if err != nil {
		t.Fatal(err)
	}
	want := `{"directoryType":"openldap","enabled":true,"label":"Corporate directory","labels":{"en-US":"English directory","zh-CN":"Chinese directory"}}`
	if string(published) != want {
		t.Fatal("public LDAP fields are incomplete or include private configuration")
	}
}

func TestLDAPEnvironmentErrorsNeverIncludeRawValues(t *testing.T) {
	for _, name := range []string{"LDAP_ENABLED", "LDAP_TIMEOUT"} {
		err := applyLDAPEnvironment(make(map[string]any), map[string]string{name: "synthetic-secret"})
		if err == nil || !strings.Contains(err.Error(), name) || strings.Contains(err.Error(), "synthetic-secret") {
			t.Fatal("missing or unsafe environment diagnostic")
		}
	}
}
