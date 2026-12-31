package application

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"

	"nocobase.local/server/internal/config"
)

func TestPostgresPluginLocales(t *testing.T) {
	languages, err := filepath.Abs("../../../../plugins/app-plugin-api-keys/server/locales/index.ts")
	if err != nil {
		t.Fatal(err)
	}
	root, env := stageThirdPartyPlugins(t, func(owner, slug string) string {
		if slug == "observer" {
			return `
import { Hono } from 'hono';
import { defineServerPlugin } from '@nocobase/app-server/plugins';
import { defineApiRoutes, describeRoute } from '@nocobase/app-server/router';
import { getRequestLocale, getRequestTranslator } from '@nocobase/i18n/server';
export default defineServerPlugin({ packageName: '` + owner + `', baseDir: import.meta.dirname,
  routes: [defineApiRoutes(() => {
    const router = new Hono();
    router.use('/observer', async (c, next) => {
      const translate = getRequestTranslator(c, '@local/app-plugin-reminder');
      c.set('observed', {
        locale: getRequestLocale(c), key: translate('reminders.unnamedKey'),
        expiry: translate('reminders.expiry.title', { name: 'demo' }),
        fallback: translate('appTitle'), native: getRequestTranslator(c, '@local/native')('greeting'),
      });
      await next();
    });
    router.get('/observer', describeRoute({ security: [] }), c => c.json(c.get('observed')));
    return router;
  })],
});`
		}
		return `
import { Hono } from 'hono';
import { defineServerPlugin } from '@nocobase/app-server/plugins';
import { defineApiRoutes, describeRoute, ApiError } from '@nocobase/app-server/router';
import { i18nToken } from '@nocobase/app-server/i18n';
import { getRequestLocale, getRequestTranslator } from '@nocobase/i18n/server';
import { ServiceProvider } from '@nocobase/service-provider';
const owner = '` + owner + `';
let boot;
class Reminder extends ServiceProvider {
  name = owner;
  async boot() {
    const i18n = this.app.container.resolve(i18nToken);
    await i18n.ensureLocaleLoaded('ja-JP');
    boot = i18n.getFixedT(owner, 'ja-JP')('reminders.unnamedKey');
  }
}
export default defineServerPlugin({ packageName: owner, baseDir: import.meta.dirname,
  requiredConfigSections: ['auth'], serviceProviders: [Reminder],
  locales: () => import(` + strconv.Quote(languages) + `),
  routes: [defineApiRoutes(app => {
    const router = new Hono();
    router.use('/reminder/*', async (c, next) => {
      c.set('translate', getRequestTranslator(c, owner));
      await next();
    });
    router.get('/reminder/:name', describeRoute({ security: [] }), c => {
      const locale = getRequestLocale(c);
      const t = c.get('translate');
      const message = t('reminders.expiry.title', { name: c.req.param('name') });
      if (c.req.query('fail')) throw new ApiError({status:'INVALID_ARGUMENT',reason:'INVALID_KEY',domain:'example',message:'Invalid key',localizedMessage:{locale,message}});
      const values = app.config.raw();
      if (values.database || values.secrets || values.auth?.secret || values.auth?.secrets || values.app?.private || values.client?.app?.token) throw Error('private settings exposed');
      values.client.app.title = 'changed';
      return c.json({locale, message, boot, title:app.config.get('client.app.title'), base:app.config.get('app.publicBasePath')});
    });
    return router;
  })],
});`
	}, "observer", "reminder")
	const catalog = `{"application":"@local/app","namespaces":[
		{"name":"@local/app","locales":["en-US","zh-CN"],"resources":{
			"en-US":{"appTitle":"Console"},
			"zh-CN":{"appTitle":"控制台","overrides":{"@local/app-plugin-reminder":{"reminders":{"unnamedKey":"应用密钥"}}}}
		}},
		{"name":"@local/native","locales":["en-US"],"resources":{"en-US":{"greeting":"Welcome"}}}
	]}`
	if err := os.WriteFile(filepath.Join(root, "dist/runtime/server-locales.json"), []byte(catalog), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "config.json"), []byte(`{"client":{"app":{"title":"Read only","token":"hidden"}},"app":{"private":"hidden"},"i18n":{"defaultLocale":"en-US"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.Options{Root: root, BaseEnv: env})
	if err != nil {
		t.Fatal(err)
	}
	if err := Provision(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	app, err := Start(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := app.Close(); err != nil {
			t.Error(err)
		}
	}()
	lookup := func(cookies pluginSession, header, locale, message string, problem bool) {
		t.Helper()
		path := "http://localhost:13000/main/api/reminder/demo"
		if problem {
			path += "?fail=1"
		}
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set("Accept-Language", header)
		for _, cookie := range cookies {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		app.ServeHTTP(w, r)
		var result struct {
			Locale, Message, Boot, Title, Base string
			Error                              struct {
				Reason, Message  string
				LocalizedMessage struct{ Locale, Message string }
			}
		}
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatalf("invalid response, status %d", w.Code)
		}
		if problem {
			localized := result.Error.LocalizedMessage
			if w.Code != 400 || result.Error.Reason != "INVALID_KEY" || result.Error.Message != "Invalid key" || localized.Locale != locale || localized.Message != message {
				t.Fatalf("unexpected localized error, status %d reason %q locale %q", w.Code, result.Error.Reason, localized.Locale)
			}
			return
		}
		if w.Code != 200 || result.Locale != locale || result.Message != message || result.Boot != "API キー" || result.Title != "Read only" || result.Base != "/main" {
			t.Fatalf("unexpected translation, status %d locale %q text %q boot %q title %q base %q", w.Code, result.Locale, result.Message, result.Boot, result.Title, result.Base)
		}
	}
	const zh = "API 密钥“demo”即将过期"
	lookup(nil, "en;q=0.2,zh-CN;q=0.9", "zh-CN", zh, false)
	lookup(nil, "ja", "ja-JP", "API キー「demo」の有効期限が近づいています", false)
	lookup(nil, "de-DE", "en-US", "The API key “demo” expires soon", false)
	request := pluginRequests(t, &app)
	admin := request(nil, "POST", "auth/sign-in/username", `{"username":"testroot","password":"`+env["INITIAL_ADMIN_PASSWORD"]+`"}`, 200, nil)
	pref := request(admin, "PUT", "i18n/locale", `{"locale":"zh-CN"}`, 200, nil)
	for _, cookie := range admin {
		updated := false
		for _, current := range pref {
			if current.Name == cookie.Name {
				updated = true
				break
			}
		}
		if !updated {
			pref = append(pref, cookie)
		}
	}
	request(pref, "GET", "authorization/permissions", "", 200, nil)
	type observed struct{ Locale, Key, Expiry, Fallback, Native string }
	var observer observed
	request(pref, "GET", "observer", "", 200, &observer)
	chinese := observed{"zh-CN", "应用密钥", zh, "控制台", "Welcome"}
	if observer != chinese {
		t.Fatalf("translations at middleware without provider: %+v", observer)
	}
	var concurrent sync.WaitGroup
	for _, expected := range []observed{chinese, {"ja-JP", "API キー", "API キー「demo」の有効期限が近づいています", "Console", "Welcome"}} {
		concurrent.Go(func() {
			r := httptest.NewRequest("GET", "http://localhost:13000/main/api/observer", nil)
			r.Header.Set("Accept-Language", expected.Locale)
			w := httptest.NewRecorder()
			app.ServeHTTP(w, r)
			var got observed
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || got != expected {
				t.Errorf("concurrent %s translation, HTTP %d: %+v", expected.Locale, w.Code, got)
			}
		})
	}
	concurrent.Wait()
	lookup(pref, "ja-JP", "zh-CN", zh, false)
	lookup(pref, "en-US", "zh-CN", zh, true)
	lookup(nil, "en-US", "en-US", "The API key “demo” expires soon", false)
}
