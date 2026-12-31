package parity

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"testing"
)

const signInOwner = "@local/app-plugin-directory-buttons"
const signInFixture = `
import { Hono } from 'hono';
import { ServiceProvider } from '@nocobase/service-provider';
import { defineServerPlugin } from '@nocobase/app-server/plugins';
import { defineApiRoutes } from '@nocobase/app-server/router';
import { authenticationToken } from '@nocobase/app-plugin-authentication';
import { signInMethodsToken } from '@nocobase/app-plugin-authentication/server';
let disabled = false, remove, first, second;
class Directory extends ServiceProvider {
  name = 'directory-buttons';
  boot() {
    const methods = this.app.container.resolve(signInMethodsToken);
    first = methods.hideProvider('github');
    second = methods.hideProvider('github');
    const text = (key, defaultValue) => ({ns:'directory',key,defaultValue});
    const method = {id:'employee',title:text('title','Staff directory'),description:text('description','Company login'),
      signInEntry:true,entryTitle:text('entry','Staff'),detailsPath:'/settings/directory',config:'directory.enabled',
      describe() { return disabled ? {status:'notConfigured'} : {status:'enabled',configPath:'auth.plugins',
        entryLabel:{label:'Staff',labels:{'zh-CN':'员工'}}}; }};
    remove = methods.add(method);
    for (const id of ['employee','password']) {
      let rejected = false;
      try { methods.add({...method,id}); } catch (e) { rejected = e.message === 'Sign-in method "'+id+'" is already registered.'; }
      if (!rejected) throw Error('duplicate sign-in method accepted');
    }
  }
  shutdown() { remove?.(); first?.(); second?.(); }
}
export default defineServerPlugin({packageName:'` + signInOwner + `',baseDir:import.meta.dirname,serviceProviders:[Directory],
  routes:[defineApiRoutes(({container})=> {
    const router = new Hono();
    router.use('/directory/*',container.resolve(authenticationToken).required());
    router.post('/directory/toggle',async c=>{
      const {action} = await c.req.json();
      if (action === 'off') { disabled = true; first(); first(); }
      if (action === 'release') { remove(); second(); }
      return c.json({changed:true});
    });
    return router;
  })],
});`

func TestPostgresSignInMutationParity(t *testing.T) {
	upstream, packaged := os.Getenv("NB_EXTENSION_PG_REFERENCE_DIST"), os.Getenv("NB_EXTENSION_PG_DIST")
	if upstream == "" || packaged == "" || os.Getenv("NB_DATABASE_TEST_PG_HOST") == "" {
		t.Skip("requires stock applications and isolated PostgreSQL")
	}
	requirePairedPlugin(t, upstream, packaged, "@nocobase/app-plugin-authentication")
	fixtures := []providerFixture{{signInOwner, signInFixture}}
	t.Setenv("NB_EXTENSION_PG_DIST", packageProviderFixtures(t, packaged, fixtures))
	t.Setenv("NB_EXTENSION_PG_REFERENCE_DIST", originalProviderFixtures(t, upstream, fixtures...))
	id, secret := rand.Text(), rand.Text()
	auth := record{"socialProviders": record{"github": record{"clientId": id, "clientSecret": secret}}}
	grants := record{signInOwner: record{"methods": []string{"employee"}, "hiddenProviders": []string{"github"}}}
	original, native, password, _ := postgresPairSettings(t, record{"auth": auth}, record{"auth": auth, "pluginSignInGrants": grants}, "")
	read := func(t *testing.T, app testApp) record {
		t.Helper()
		get := func(path string) record {
			t.Helper()
			response := mutationRequest(t, app, path, "GET", path, nil, "", "", 200)
			encoded, err := json.Marshal(response)
			if err != nil || bytes.Contains(encoded, []byte(secret)) || bytes.Contains(encoded, []byte(id)) {
				t.Fatal("authentication discovery exposed a private provider value")
			}
			return response
		}
		results := record{"anonymous entries": get("authentication/signIn")}
		capabilities := func(step string, enabled bool) {
			t.Helper()
			data := mutationObject(t, get("authentication/capabilities"), "data")
			if len(data) != 3 || data["passwordSignInAvailable"] != enabled || data["passwordResetAvailable"] != false || data["trustDeviceDays"] == nil {
				t.Fatalf("%s: unexpected public capabilities", step)
			}
			results[step] = data
		}
		capabilities("initial policy", true)
		mutationRequest(t, app, "anonymous", "GET", "authentication/providers", nil, "", "", 401)
		app.post(t, "auth/sign-in/username", record{"username": "parityroot", "password": password}, "", 200)
		for _, step := range []string{"initial", "off", "release"} {
			if step != "initial" {
				app.post(t, "directory/toggle", record{"action": step}, "", 200)
			}
			providers := get("authentication/providers")
			buttons := get("authentication/signIn")
			settings := mutationObject(t, get("authentication/settings"), "data")
			if step != "release" {
				path := "authentication/settings"
				setPassword := func(enabled bool, expected int) record {
					t.Helper()
					revision := mutationString(t, mutationObject(t, settings, "configuration"), "revision")
					return mutationRequest(t, app, "password fallback", "PATCH", path, record{"revision": revision, "passwordSignIn": enabled}, operationKey(), "", expected)
				}
				if step == "initial" {
					setPassword(false, 200)
					capabilities("disabled policy", false)
					settings = mutationObject(t, get(path), "data")
					setPassword(true, 200)
					capabilities("restored policy", true)
				} else if mutationObject(t, setPassword(false, 400), "error")["reason"] != "AUTHENTICATION_LAST_SIGN_IN_METHOD" {
					t.Fatal("disabled extension allowed password lockout")
				}
			}
			methods := settings["methods"].([]any)
			var ids []string
			var employee, social record
			for _, raw := range methods {
				method := raw.(record)
				name := method["id"].(string)
				ids = append(ids, name)
				switch name {
				case "employee":
					employee = method
				case "social":
					social = method
				}
			}
			if step != "release" {
				if len(providers["data"].([]any)) != 0 || len(social["providers"].([]any)) != 0 || slices.Index(ids, "employee") != slices.Index(ids, "sso")-1 {
					t.Fatalf("%s: provider count %d, social count %d, method order %v", step, len(providers["data"].([]any)), len(social["providers"].([]any)), ids)
				}
				if step == "initial" && (employee["status"] != "enabled" || employee["entryLabel"] == nil) || step == "off" && (employee["status"] != "notConfigured" || employee["entryLabel"] != nil) {
					t.Fatalf("%s: stale method state", step)
				}
			} else if employee != nil || !reflect.DeepEqual(social["providers"], []any{"github"}) || len(providers["data"].([]any)) != 1 {
				t.Fatalf("release did not restore provider visibility, provider count %d", len(providers["data"].([]any)))
			}
			results[step+" method"], results[step+" providers"], results[step+" public"], results[step+" social"] = employee, providers, buttons, social
		}
		return results
	}
	var want, got record
	if t.Run("original", func(t *testing.T) { want = read(t, original) }) && t.Run("native", func(t *testing.T) { got = read(t, native) }) {
		for step, expected := range want {
			if !reflect.DeepEqual(expected, got[step]) {
				var fields []string
				for field, value := range expected.(record) {
					if !reflect.DeepEqual(value, got[step].(record)[field]) {
						fields = append(fields, field)
					}
				}
				t.Errorf("%s differs from original, fields %v", step, fields)
			}
		}
	}
}
