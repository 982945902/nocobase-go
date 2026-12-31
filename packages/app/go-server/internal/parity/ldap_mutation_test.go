package parity

import (
	"bytes"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"nocobase.local/server/internal/testldap"
)

func TestPostgresLDAPMutationParity(t *testing.T) {
	upstream, packaged := os.Getenv("NB_EXTENSION_PG_REFERENCE_DIST"), os.Getenv("NB_EXTENSION_PG_DIST")
	if upstream == "" || packaged == "" {
		t.Skip("requires the original and native LDAP distributions")
	}
	requirePairedPlugin(t, upstream, packaged, "@nocobase/app-plugin-auth-ldap")
	bindPassword := rand.Text()
	original, native, password, _ := postgresMutationPairWithConfig(t, record{"ldap": record{
		"directoryType": "openldap", "label": "Office directory", "bindDn": "cn=reader,dc=example,dc=test",
		"bindPassword": bindPassword, "users": record{"defaultPermissionSets": []string{"absent-ldap-set"}},
	}}, "")
	exercise := func(app testApp) record {
		t.Helper()
		const settings = "authLdap/settings"
		const probe = "authLdap/connection/test"
		get := func(path string, status int) record {
			return mutationRequest(t, app, path, "GET", path, nil, "", "", status)
		}
		out := record{"anonymous": get(settings, 401)}
		app.post(t, "auth/sign-in/username", record{"username": "parityroot", "password": password}, "", 200)
		view := mutationObject(t, get(settings, 200), "data")
		if view["bindPasswordConfigured"] != true || view["endpointInstalled"] != false || view["directoryType"] != "openldap" {
			t.Fatal("LDAP settings lost a credential flag or endpoint state")
		}
		out["view"] = view
		for _, method := range mutationObject(t, get("authentication/settings", 200), "data")["methods"].([]any) {
			if m := method.(record); m["id"] == "ldap" {
				if out["method"] != nil || m["status"] != "notConfigured" {
					t.Fatal("duplicate or incorrectly enabled LDAP sign-in descriptor")
				}
				out["method"] = m
			}
		}
		if out["method"] == nil {
			t.Fatal("missing LDAP sign-in descriptor")
		}
		out["invalid"] = mutationRequest(t, app, "invalid input", "POST", probe, record{"username": 1}, "", "", 400)
		for range 5 {
			result := mutationObject(t, mutationRequest(t, app, "unconfigured probe", "POST", probe, record{}, "", "", 200), "data")
			if result["ok"] != false || result["url"] != nil || len(result["stages"].([]any)) == 0 {
				t.Fatal("unconfigured directory did not report configuration failures")
			}
			out["probe"] = result
		}
		req, err := http.NewRequestWithContext(t.Context(), "POST", app.url+"/main/api/"+probe, strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", app.url)
		req.Header.Set("X-Request-Id", mutationRequestID)
		res, err := app.client.Do(req)
		if err != nil {
			t.Fatal("connection test request failed")
		}
		defer res.Body.Close()
		var limited record
		if res.StatusCode != 429 || res.Header.Get("Retry-After") != "60" || json.NewDecoder(res.Body).Decode(&limited) != nil || mutationObject(t, limited, "error")["reason"] != "AUTH_LDAP_CONNECTION_TEST_LIMITED" {
			t.Fatalf("seventh LDAP test: expected 429 with retry window, got %d", res.StatusCode)
		}
		out["limited"] = limited
		if raw, err := json.Marshal(out); err != nil || bytes.Contains(raw, []byte(bindPassword)) {
			t.Fatal("LDAP responses exposed the directory credential")
		}
		return out
	}
	compareLDAPResponses(t, "LDAP", exercise(original), exercise(native))
}

func compareLDAPResponses(t *testing.T, path string, want, got any) {
	t.Helper()
	if reflect.DeepEqual(want, got) {
		return
	}
	if a, ok := want.(record); ok {
		if b, ok := got.(record); ok && len(a) == len(b) {
			for key, value := range a {
				if other, exists := b[key]; exists {
					compareLDAPResponses(t, path+"."+key, value, other)
				} else {
					t.Errorf("%s missing field %s", path, key)
				}
			}
			return
		}
	}
	if strings.HasSuffix(path, ".reason") || strings.HasSuffix(path, ".domain") {
		t.Errorf("%s: want %v, got %v", path, want, got)
	} else {
		t.Errorf("%s differs from reference (%T vs %T)", path, want, got)
	}
}

func TestPostgresLDAPDirectoryParity(t *testing.T) {
	upstream, packaged := os.Getenv("NB_EXTENSION_PG_REFERENCE_DIST"), os.Getenv("NB_EXTENSION_PG_DIST")
	if upstream == "" || packaged == "" {
		t.Skip("requires packaged LDAP applications")
	}
	requirePairedPlugin(t, upstream, packaged, "@nocobase/app-plugin-auth-ldap")
	copyDir := originalProviderFixtures(t, upstream)
	path := filepath.Join(copyDir, "server", "config", "auth.js")
	source, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	const declaration = "const auth = defineAuthConfig({"
	if bytes.Count(source, []byte(declaration)) != 1 {
		t.Fatal("unexpected reference authentication factory")
	}
	const withLDAP = `import { ldap } from '@nocobase/app-plugin-auth-ldap/server';
const withLDAP = config => defineAuthConfig({ ...config, defaults: runtime => ({ ...config.defaults, plugins: [ldap(runtime)] }) });
const auth = withLDAP({`
	if err := os.WriteFile(path, bytes.Replace(source, []byte(declaration), []byte(withLDAP), 1), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NB_EXTENSION_PG_REFERENCE_DIST", copyDir)
	endpoint, ca, _, _ := testldap.Start(t, false, false)
	settings := record{"enabled": true, "directoryType": "openldap", "url": endpoint, "label": "Local directory", "tls": record{"ca": ca},
		"bindDn": testldap.BindDN, "bindPassword": testldap.BindPassword, "userSearch": record{"base": testldap.Base},
		"groups": record{"mode": "memberOf", "mappings": []record{{"group": testldap.Group, "permissionSets": []string{"ldap_review"}}}}}
	original, native, password, dbs := postgresPairSettings(t, record{"ldap": settings}, record{"ldap": settings, "auth": record{"plugins": []record{{"id": "ldap"}}}}, "")
	exercise := func(t *testing.T, app testApp, index int) record {
		t.Helper()
		db, err := sql.Open("pgx", dbs[index].String())
		if err != nil {
			t.Fatal("cannot open test database")
		}
		defer db.Close()
		app.post(t, "auth/sign-in/username", record{"username": "parityroot", "password": password}, "", 200)
		mutationRequest(t, app, "create directory role", "POST", "authorization/permissionSets", record{
			"key": "ldap_review", "title": "Review", "grants": []any{},
		}, operationKey(), "", 201)
		call := func(method, path string, input record, status int) record {
			return mutationRequest(t, app, path, method, path, input, "", "", status)
		}
		view := mutationObject(t, call("GET", "authLdap/settings", nil, 200), "data")
		if view["endpointInstalled"] != true || view["enabled"] != true || mutationObject(t, view, "tls")["caConfigured"] != true {
			t.Fatal("LDAP endpoint or CA unavailable")
		}
		probe := mutationObject(t, call("POST", "authLdap/connection/test", record{"username": "alice"}, 200), "data")
		if probe["ok"] != true || !reflect.DeepEqual(probe["groups"], []any{record{"dn": testldap.Group, "permissionSets": []any{"ldap_review"}}}) {
			t.Fatal("LDAP directory probe did not resolve the assigned group")
		}
		app = newTestApp(t, app.url)
		refusal := call("POST", "auth/sign-in/ldap", record{"username": "alice", "password": rand.Text()}, 401)
		if refusal["code"] != "INVALID_USERNAME_OR_PASSWORD" {
			t.Fatal("directory refusal exposed a distinct error")
		}
		signed := call("POST", "auth/sign-in/ldap", record{"username": "alice", "password": testldap.UserPassword}, 200)
		user := mutationObject(t, signed, "user")
		id := mutationString(t, user, "id")
		if signed["token"] != nil || user["username"] != "alice" || user["email"] != "alice@example.test" {
			t.Fatal("unexpected LDAP sign-in projection")
		}
		if mutationObject(t, call("GET", "auth/get-session", nil, 200), "user")["id"] != id {
			t.Fatal("directory login did not establish a normal session")
		}
		var linked bool
		if err := db.QueryRowContext(t.Context(), `SELECT EXISTS(SELECT 1 FROM account a JOIN authorization_permission_set_assignments p ON a.user_id=p.subject_id WHERE a.user_id=$1 AND a.provider_id='ldap' AND a.account_id=$2 AND p.permission_set_key='ldap_review' AND p.subject_type='user')`, id, testldap.UUID).Scan(&linked); err != nil || !linked {
			t.Fatal("missing linked LDAP account or group assignment")
		}
		result := record{"settings": view, "probe": probe, "refusal": refusal, "read denial": call("GET", "authLdap/settings", nil, 403), "probe denial": call("POST", "authLdap/connection/test", record{"username": 1}, 403)}
		raw, err := json.Marshal(result)
		if err != nil || bytes.Contains(raw, []byte(testldap.BindPassword)) || bytes.Contains(raw, []byte(ca)) {
			t.Fatal("directory material in public response")
		}
		return result
	}
	var reference, candidate record
	t.Run("original", func(t *testing.T) { reference = exercise(t, original, 0) })
	t.Run("go", func(t *testing.T) { candidate = exercise(t, native, 1) })
	if !t.Failed() {
		compareLDAPResponses(t, "LDAP", reference, candidate)
	}
}
