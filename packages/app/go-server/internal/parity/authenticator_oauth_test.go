package parity

import (
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"reflect"
	"strings"
	"testing"
)

const oauthTypeFixture = `
import { ServiceProvider } from '@nocobase/service-provider';
import { genericOAuth } from 'better-auth/plugins';
import { defineServerPlugin } from '@nocobase/app-server/plugins';
import { authenticatorTypesToken,defineAuthenticatorVariant } from '@nocobase/app-plugin-authentication/server';
const origin = 'IDP_ORIGIN';
class Office extends ServiceProvider {
 name='office';
 boot() {
  this.release = this.app.container.resolve(authenticatorTypesToken).register({
   type:'office',label:{ns:'@nocobase/app-plugin-authentication',key:'authenticators.types.oidc',defaultValue:'Single sign-on (OIDC)'},identityFields:['clientId'],
   build({clientId,clientSecret,fallback},{name}) {
    const provider = (providerId,title) => ({providerId,name:title,clientId,clientSecret,authorizationUrl:origin+'/authorize',tokenUrl:origin+'/token',userInfoUrl:origin+'/profile',pkce:true,scopes:['openid','profile','email']});
    return {oauth:provider(name,'Office'),plugins:[genericOAuth({config:[provider(name+'-partners','Partners')]})],publicSignIn:{provider:name,countsAsFallbackSignIn:fallback}};
   }
  });
 }
 shutdown(){this.release?.()}
}
export default defineServerPlugin({packageName:'` + authenticatorOwner + `',baseDir:import.meta.dirname,serviceProviders:[Office],
 configVariants:[defineAuthenticatorVariant({type:'office',fields:{clientId:{type:'string',writable:true,required:true},clientSecret:{type:'string',writable:true,required:true,secret:true},fallback:{type:'boolean',writable:true}}})]});`

func TestPostgresAuthenticatorOAuthParity(t *testing.T) {
	upstream, packaged := os.Getenv("NB_EXTENSION_PG_REFERENCE_DIST"), os.Getenv("NB_EXTENSION_PG_DIST")
	if upstream == "" || packaged == "" || os.Getenv("NB_DATABASE_TEST_PG_HOST") == "" {
		t.Skip("requires stock and isolated PostgreSQL")
	}
	requirePairedPlugin(t, upstream, packaged, "@nocobase/app-plugin-authentication")
	secret, access := rand.Text(), rand.Text()
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/token":
			client, key, ok := r.BasicAuth()
			if !ok {
				client, key = r.FormValue("client_id"), r.FormValue("client_secret")
			}
			if client != "office-client" || key != secret || r.FormValue("code") != "local-code" || r.FormValue("code_verifier") == "" {
				t.Error("invalid client, code, or verifier at local token exchange")
				w.WriteHeader(400)
				return
			}
			json.NewEncoder(w).Encode(record{"access_token": access, "token_type": "Bearer", "expires_in": 3600, "scope": "openid profile email"})
		case "/profile":
			if r.Header.Get("Authorization") != "Bearer "+access {
				t.Error("invalid local user info authorization")
				w.WriteHeader(401)
				return
			}
			json.NewEncoder(w).Encode(record{"sub": "staff-1", "id": "staff-1", "email": "staff@example.test", "email_verified": true, "name": "Staff"})
		default:
			t.Error("unexpected local provider path")
			w.WriteHeader(404)
		}
	}))
	defer idp.Close()
	fixtures := []providerFixture{{authenticatorOwner, strings.ReplaceAll(oauthTypeFixture, "IDP_ORIGIN", idp.URL)}}
	reference := originalProviderFixtures(t, upstream, fixtures...)
	dist := packageProviderFixtures(t, packaged, fixtures)
	captureProviderVariants(t, reference, dist)
	t.Setenv("NB_EXTENSION_PG_REFERENCE_DIST", reference)
	t.Setenv("NB_EXTENSION_PG_DIST", dist)
	grant := record{"kind": "oidc", "type": "office", "entry": "staff", "authorizationUrl": idp.URL + "/authorize", "tokenUrl": idp.URL + "/token", "userInfoUrl": idp.URL + "/profile"}
	grants := record{authenticatorOwner: record{"authenticatorTypes": record{"office": []string{}}, "oauthProviders": record{"staff": grant, "staff-partners": grant}}}
	keys := record{"keys": []record{{"version": 1, "key": rand.Text() + rand.Text()}}}
	front := []*httptest.Server{httptest.NewUnstartedServer(nil), httptest.NewUnstartedServer(nil)}
	settings := func(i int) record {
		return record{"secrets": keys, "app": record{"publicOrigin": "http://" + front[i].Listener.Addr().String()}}
	}
	nativeSettings := settings(1)
	nativeSettings["pluginSignInGrants"] = grants
	original, native, password, _ := postgresPairSettings(t, settings(0), nativeSettings, "")
	exercise := func(t *testing.T, i int, backend testApp) record {
		target, err := url.Parse(backend.url)
		if err != nil {
			t.Fatal(err)
		}
		front[i].Config.Handler = httputil.NewSingleHostReverseProxy(target)
		front[i].Start()
		defer front[i].Close()
		app := newTestApp(t, front[i].URL)
		app.post(t, "auth/sign-in/username", record{"username": "parityroot", "password": password}, "", 200)
		get := func(path string) record {
			t.Helper()
			return mutationRequest(t, app, path, "GET", path, nil, "", "", 200)
		}
		root := mutationString(t, mutationObject(t, get("auth/get-session"), "user"), "id")
		const base = "authentication/settings"
		revision := func() string {
			return mutationString(t, mutationObject(t, mutationObject(t, get(base), "data"), "configuration"), "revision")
		}
		method := func(enabled bool, status int) record {
			t.Helper()
			return mutationRequest(t, app, "change password availability", "PATCH", base, record{"revision": revision(), "passwordSignIn": enabled}, operationKey(), "", status)
		}
		update := func(key string, value any, status int) record {
			t.Helper()
			return mutationRequest(t, app, "update provider", "PATCH", base+"/authenticators/staff", record{"revision": revision(), key: value}, operationKey(), "", status)
		}
		mutationRequest(t, app, "create office authenticator", "POST", base+"/authenticators", record{"revision": revision(), "name": "staff", "type": "office", "values": record{"clientId": "office-client", "clientSecret": secret, "fallback": false}}, operationKey(), "", 201)
		results := record{"providers": get("authentication/providers"), "public": get("authentication/signIn")}
		data, _ := json.Marshal(results)
		if strings.Contains(string(data), secret) {
			t.Fatal("private credential in public view")
		}
		if len(results["providers"].(record)["data"].([]any)) != 2 || len(results["public"].(record)["data"].([]any)) != 1 {
			t.Fatal("expected two providers and one public entry")
		}
		for _, locale := range []string{"en-US", "zh-CN", "ja-JP"} {
			for _, endpoint := range []string{"providers", "signIn"} {
				req, err := http.NewRequestWithContext(t.Context(), "GET", app.url+"/main/api/authentication/"+endpoint, nil)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Accept-Language", locale)
				res, err := app.client.Do(req)
				if err != nil {
					t.Fatal("localized discovery failed")
				}
				var view record
				err = json.NewDecoder(res.Body).Decode(&view)
				res.Body.Close()
				if err != nil || res.StatusCode != 200 {
					t.Fatalf("%s %s: HTTP %d", locale, endpoint, res.StatusCode)
				}
				rows, _ := view["data"].([]any)
				if len(rows) == 0 {
					t.Fatal("missing localized provider")
				}
				if locale == "zh-CN" && rows[0].(record)["label"] != "单点登录（OIDC）" {
					t.Fatalf("%s missing Chinese provider label", endpoint)
				}
				results[locale+"/"+endpoint] = view
			}
		}
		if mutationObject(t, method(false, 400), "error")["reason"] != "AUTHENTICATION_LAST_SIGN_IN_METHOD" {
			t.Fatal("non-fallback method accepted")
		}
		update("values", record{"fallback": true}, 200)
		method(false, 200)
		if mutationObject(t, update("enabled", false, 400), "error")["reason"] != "AUTHENTICATION_LAST_SIGN_IN_METHOD" {
			t.Fatal("last provider was disabled")
		}
		method(true, 200)
		roundTrip := func(client testApp, path string) {
			t.Helper()
			callback := "/done?tab=links#staff"
			if path == "sign-in/social" {
				callback = "/main" + callback
			}
			start := client.post(t, "auth/"+path, record{"provider": "staff", "callbackURL": callback, "errorCallbackURL": "/failed", "disableRedirect": true}, "", 200)
			u, err := url.Parse(mutationString(t, start, "url"))
			if err != nil || u.Scheme+"://"+u.Host != idp.URL || u.Path != "/authorize" || u.Query().Get("state") == "" || u.Query().Get("code_challenge") == "" {
				t.Fatal("invalid local OAuth authorization redirect")
			}
			res, err := client.client.Get(client.url + "/main/api/auth/callback/staff?code=local-code&state=" + url.QueryEscape(u.Query().Get("state")))
			if err != nil {
				t.Fatal("OAuth callback transport failure")
			}
			res.Body.Close()
			dest, err := res.Location()
			if err != nil || res.StatusCode != 302 || dest.String() != client.url+"/main/done?tab=links#staff" {
				reason := "invalid-location"
				if err == nil {
					reason = dest.Query().Get("error")
					if len(reason) > 64 || strings.Trim(reason, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ_-") != "" {
						reason = "unknown"
					}
				}
				t.Fatalf("%s callback failed: HTTP %d (%s)", path, res.StatusCode, reason)
			}
			user := mutationObject(t, mutationRequest(t, client, "linked session", "GET", "auth/get-session", nil, "", "", 200), "user")
			if user["id"] != root {
				t.Fatal("provider did not resolve the linked user")
			}
		}
		roundTrip(app, "link-social")
		visitor := newTestApp(t, app.url)
		roundTrip(visitor, "sign-in/social")
		if mutationObject(t, update("values", record{"clientId": "changed"}, 400), "error")["reason"] != "AUTHENTICATION_IDENTITY_CHANGE_CONFIRM_REQUIRED" {
			t.Fatal("linked identity changed without confirmation")
		}
		update("enabled", false, 200)
		if len(get("authentication/providers")["data"].([]any)) != 0 || len(get("authentication/signIn")["data"].([]any)) != 0 {
			t.Fatal("provider remained active")
		}
		return results
	}
	var want, got record
	a := t.Run("original", func(t *testing.T) { want = exercise(t, 0, original) })
	b := t.Run("native", func(t *testing.T) { got = exercise(t, 1, native) })
	if a && b {
		for key, value := range want {
			if !reflect.DeepEqual(value, got[key]) {
				t.Errorf("%s discovery differs", key)
			}
		}
	}
}
