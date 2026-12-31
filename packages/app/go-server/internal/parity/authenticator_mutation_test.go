package parity

import (
	"bytes"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"

	"nocobase.local/server/internal/tsdatabase"
)

const authenticatorOwner = "@local/app-plugin-badge"
const authenticatorFixture = `
import { Hono } from 'hono';
import { createAuthEndpoint } from 'better-auth/api';
import { ServiceProvider } from '@nocobase/service-provider';
import { defineApiRoutes } from '@nocobase/app-server/router';
import { defineServerPlugin } from '@nocobase/app-server/plugins';
import { authenticationToken, authenticatorTypesToken, defineAuthenticatorVariant } from '@nocobase/app-plugin-authentication/server';
const text = defaultValue => ({ns:'badge',key:defaultValue,defaultValue});
let release;
class Badge extends ServiceProvider {
  name = 'badge';
  boot() {
    this.app.container.resolve(authenticationToken);
    const types = this.app.container.resolve(authenticatorTypesToken);
    const definition = {
      type:'badge', label:text('Badge'), identityFields:['region'],
      fields:[{path:'region',type:'string',label:text('Region'),validate:value=>value==='invalid'?text('Invalid region'):null}],
      build(entry,{name}) {
        if (entry.refused) return {plugins:[{id:'badge', get middlewares(){throw Error('Refused plugin');}}]};
        const badge = createAuthEndpoint('/badge/ping',{method:'GET'},async ctx=>ctx.json({name,region:entry.region,limit:entry.limit}));
        return {plugins:[{id:'badge',endpoints:{badge}}]};
      },
      callbackHints(entry,{name}) {return [{label:text('Callback'),value:'/badge/'+name}]},
      async test(entry) {return entry.region==='offline'?{ok:false,code:'OFFLINE',message:'Not available'}:{ok:true}}
    };
    release = types.register(definition);
    let rejected = false;
    try { types.register(definition); } catch {rejected = true;}
    if (!rejected || types.get('badge') !== definition || !types.list().includes(definition)) throw Error('Invalid registration');
  }
  shutdown() {release?.()}
}
export default defineServerPlugin({packageName:'` + authenticatorOwner + `',baseDir:import.meta.dirname,serviceProviders:[Badge],
  configVariants:[defineAuthenticatorVariant({type:'badge',fields:{region:{type:'string',writable:true},limit:{type:'number',writable:true},refused:{type:'boolean',writable:true},signing:{type:'string',secret:true,writable:true}},
    validate(entry,ctx){if(entry.limit===999)ctx.error('limit','Reserved limit')}})],
  routes:[defineApiRoutes(({container})=>{
    const router=new Hono();router.use('/badge/*',container.resolve(authenticationToken).required());
    router.post('/badge/release',c=>{release();release();return c.json({released:true})});return router;
  })]});`

func captureProviderVariants(t *testing.T, original, packaged string) {
	t.Helper()
	if os.Getenv("NOCOBASE_TS_DATABASE_POSTGRES_DSN") == "" {
		t.Fatal("PostgreSQL inspection is required")
	}
	dir := t.TempDir()
	runtime := filepath.Join(dir, "runtime")
	if err := os.Mkdir(runtime, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(packaged, "runtime/plugins"), filepath.Join(runtime, "plugins")); err != nil {
		t.Fatal(err)
	}
	var code []byte
	for _, file := range []string{"inspection.mjs", "management.mjs"} {
		data, err := os.ReadFile(filepath.Join("../../cmd/package-default", file))
		if err != nil {
			t.Fatal(err)
		}
		code = append(append(code, data...), '\n')
	}
	cmd := exec.CommandContext(t.Context(), "node", "--input-type=module", "-e", string(code), dir)
	cmd.Dir = original
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "TMPDIR=" + os.TempDir(), "CI=true", "NOCOBASE_DEV_ISOLATED=true"}
	if _, err := tsdatabase.Capture(t.Context(), cmd); err != nil {
		t.Fatal("authenticator metadata extraction failed", err)
	}
	if err := os.Rename(filepath.Join(runtime, "config-variants.json"), filepath.Join(packaged, "runtime/config-variants.json")); err != nil {
		t.Fatal(err)
	}
}

func TestPostgresAuthenticatorMutationParity(t *testing.T) {
	upstream, packaged := os.Getenv("NB_EXTENSION_PG_REFERENCE_DIST"), os.Getenv("NB_EXTENSION_PG_DIST")
	if upstream == "" || packaged == "" || os.Getenv("NB_DATABASE_TEST_PG_HOST") == "" {
		t.Skip("requires stock and isolated PostgreSQL")
	}
	requirePairedPlugin(t, upstream, packaged, "@nocobase/app-plugin-authentication")
	fixtures := []providerFixture{{authenticatorOwner, authenticatorFixture}}
	reference := originalProviderFixtures(t, upstream, fixtures...)
	dist := packageProviderFixtures(t, packaged, fixtures)
	captureProviderVariants(t, reference, dist)
	t.Setenv("NB_EXTENSION_PG_REFERENCE_DIST", reference)
	t.Setenv("NB_EXTENSION_PG_DIST", dist)
	grants := record{authenticatorOwner: record{"authenticatorTypes": record{"badge": []string{"/badge/ping"}}}}
	keys := record{"keys": []record{{"version": 1, "key": rand.Text() + rand.Text()}}}
	original, native, password, dbs := postgresPairSettings(t, record{"secrets": keys}, record{"secrets": keys, "pluginSignInGrants": grants}, "")
	secret := rand.Text()
	exercise := func(t *testing.T, app testApp, dsn url.URL) record {
		const base = "authentication/settings/authenticators"
		result := record{}
		ping := func(expected int, region string) {
			t.Helper()
			req, err := http.NewRequestWithContext(t.Context(), "GET", app.url+"/main/api/auth/badge/ping", nil)
			if err != nil {
				t.Fatal(err)
			}
			res, err := app.client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			if res.StatusCode != expected {
				t.Fatalf("badge endpoint HTTP %d want %d", res.StatusCode, expected)
			}
			if expected == 200 {
				var got record
				if json.NewDecoder(res.Body).Decode(&got) != nil || !reflect.DeepEqual(got, record{"name": "staff", "region": region, "limit": float64(500)}) {
					t.Fatal("wrong active authenticator response")
				}
			}
		}
		ping(404, "")
		app.post(t, "auth/sign-in/username", record{"username": "parityroot", "password": password}, "", 200)
		read := func(step string) string {
			t.Helper()
			list := mutationRequest(t, app, step, "GET", base, nil, "", "", 200)
			encoded, _ := json.Marshal(list)
			if bytes.Contains(encoded, []byte(secret)) {
				t.Fatal("authenticator list disclosed secret")
			}
			meta := mutationObject(t, list, "meta")
			for _, raw := range meta["authenticatorTypes"].([]any) {
				if raw.(record)["type"] == "badge" {
					result[step+" type"] = raw
				}
			}
			for _, raw := range list["data"].([]any) {
				if raw.(record)["name"] == "staff" {
					result[step+" entry"] = raw
				}
			}
			return mutationString(t, mutationObject(t, meta, "configuration"), "revision")
		}
		rev := read("initial")
		if result["initial type"] == nil {
			t.Fatal("missing authenticator type")
		}
		mutationRequest(t, app, "create", "POST", base, record{"revision": rev, "name": "staff", "type": "badge", "values": record{"region": "east", "limit": 500, "signing": secret}}, operationKey(), "", 201)
		ping(200, "east")
		rev = read("created")
		if result["created entry"] == nil || result["created entry"].(record)["secrets"].(record)["signing"] != true {
			t.Fatal("missing stored credential marker")
		}
		db, err := sql.Open("pgx", dsn.String())
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var sealed bool
		if err := db.QueryRowContext(t.Context(), `SELECT sealed_value IS NOT NULL AND value IS NULL FROM config_entries WHERE path='auth.authenticators.staff.signing'`).Scan(&sealed); err != nil || !sealed {
			t.Fatal("authenticator secret not sealed")
		}
		for _, tc := range []struct {
			name   string
			values record
		}{{"refused", record{"refused": true}}, {"validation", record{"region": "invalid"}}, {"reserved", record{"limit": 999}}} {
			mutationRequest(t, app, tc.name, "PATCH", base+"/staff", record{"revision": rev, "values": tc.values}, operationKey(), "", 400)
			if read(tc.name) != rev {
				t.Fatal("rejected settings advanced revision")
			}
			ping(200, "east")
		}
		for _, region := range []string{"offline", "west"} {
			outcome := mutationObject(t, app.post(t, base+"/staff/test", record{"values": record{"region": region}}, operationKey(), 200), "data")
			if outcome["ok"] != (region == "west") {
				t.Fatal("wrong registered test result")
			}
			result["test "+region] = outcome
		}
		for attempt := 3; attempt <= 10; attempt++ {
			outcome := mutationObject(t, app.post(t, base+"/staff/test", record{"values": record{"region": "west", "signing": "[redacted]"}}, operationKey(), 200), "data")
			if outcome["ok"] != true {
				t.Fatalf("connection test %d did not succeed", attempt)
			}
		}
		req, err := http.NewRequestWithContext(t.Context(), "POST", app.url+"/main/api/"+base+"/other/test", bytes.NewBufferString("{}"))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", app.url)
		req.Header.Set("X-Request-Id", mutationRequestID)
		res, err := app.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var limited record
		err = json.NewDecoder(res.Body).Decode(&limited)
		res.Body.Close()
		if err != nil || res.StatusCode != 429 || res.Header.Get("Retry-After") != "60" {
			t.Fatalf("test 11: HTTP %d retry %q", res.StatusCode, res.Header.Get("Retry-After"))
		}
		problem := mutationObject(t, limited, "error")
		if problem["reason"] != "AUTHENTICATION_AUTHENTICATOR_TEST_LIMITED" || problem["requestId"] != mutationRequestID || res.Header.Get("X-Request-Id") != mutationRequestID {
			t.Fatal("wrong connection test refusal")
		}
		result["rate limited"] = problem
		if read("after probes") != rev {
			t.Fatal("connection tests changed the saved settings")
		}
		ping(200, "east")
		mutationRequest(t, app, "disable", "PATCH", base+"/staff", record{"revision": rev, "enabled": false}, operationKey(), "", 200)
		ping(404, "")
		rev = read("disabled")
		mutationRequest(t, app, "enable", "PATCH", base+"/staff", record{"revision": rev, "enabled": true, "values": record{"region": "west"}}, operationKey(), "", 200)
		ping(200, "west")
		rev = read("enabled")
		for _, keep := range []string{"", "[redacted]"} {
			mutationRequest(t, app, "keep credential", "PATCH", base+"/staff", record{"revision": rev, "values": record{"signing": keep, "region": "west"}}, operationKey(), "", 200)
			if read("unchanged") != rev || result["unchanged entry"].(record)["secrets"].(record)["signing"] != true {
				t.Fatal("masked credential unexpectedly changed")
			}
		}
		mutationRequest(t, app, "stale deletion", "DELETE", base+"/staff?revision=stale", nil, operationKey(), "", 409)
		ping(200, "west")
		result["removed"] = mutationObject(t, mutationRequest(t, app, "remove", "DELETE", base+"/staff?revision="+url.QueryEscape(rev), nil, operationKey(), "", 200), "data")
		ping(404, "")
		if next := read("deleted"); next == rev || result["deleted entry"] != nil {
			t.Fatal("authenticator was not removed")
		} else {
			rev = next
		}
		var remaining int
		if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM config_entries WHERE path LIKE 'auth.authenticators.staff.%'").Scan(&remaining); err != nil || remaining != 0 {
			t.Fatal("removed authenticator left stored values")
		}
		mutationRequest(t, app, "recreate", "POST", base, record{"revision": rev, "name": "staff", "type": "badge", "values": record{"region": "west", "limit": 500, "signing": secret}}, operationKey(), "", 201)
		ping(200, "west")
		app.post(t, "badge/release", record{}, "", 200)
		ping(404, "")
		rev = read("released")
		entry, ok := result["released entry"].(record)
		if !ok || result["released type"] != nil || entry["status"] != "error" || entry["testable"] != false || entry["secrets"].(record)["signing"] != true || entry["values"].(record)["region"] != "west" || len(entry["callbackHints"].([]any)) != 0 {
			t.Fatal("released type lost its configuration or kept active callbacks")
		}
		mutationRequest(t, app, "disable unavailable", "PATCH", base+"/staff", record{"revision": rev, "enabled": false}, operationKey(), "", 200)
		rev = read("disabled unavailable")
		if result["disabled unavailable entry"].(record)["status"] != "disabled" {
			t.Fatal("missing type overrode disabled status")
		}
		result["removed unavailable"] = mutationObject(t, mutationRequest(t, app, "delete unavailable", "DELETE", base+"/staff?revision="+url.QueryEscape(rev), nil, operationKey(), "", 200), "data")
		if read("cleared") == rev || result["cleared entry"] != nil {
			t.Fatal("released authenticator still present")
		}
		if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM config_entries WHERE path LIKE 'auth.authenticators.staff.%'").Scan(&remaining); err != nil || remaining != 0 {
			t.Fatal("released authenticator left stored values")
		}
		ping(404, "")
		return result
	}
	var want, got record
	a := t.Run("original", func(t *testing.T) { want = exercise(t, original, dbs[0]) })
	b := t.Run("native", func(t *testing.T) { got = exercise(t, native, dbs[1]) })
	if a && b {
		for k, v := range want {
			if !reflect.DeepEqual(v, got[k]) {
				var fields []string
				for field, value := range v.(record) {
					if !reflect.DeepEqual(value, got[k].(record)[field]) {
						fields = append(fields, field)
					}
				}
				t.Errorf("%s differs: %v", k, fields)
			}
		}
	}
}
