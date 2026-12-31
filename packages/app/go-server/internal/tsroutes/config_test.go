package tsroutes

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"nocobase.local/server/internal/moe"
)

func TestPluginConfigSnapshot(t *testing.T) {
	const source = `
import { Hono } from 'hono';
import { defineServerPlugin } from '@nocobase/app-server/plugins';
import { defineConfigVariant } from '@nocobase/app-server/config';
import { defineApiRoutes, describeRoute } from '@nocobase/app-server/router';
const variant = defineConfigVariant({ section: 'mail', group: 'mailers.*', variant:'local', fields:{label:{type:'string'}}, aliases:{name:'label'} });
export default defineServerPlugin({ packageName:'@example/reader', baseDir: import.meta.dirname,
  requiredConfigSections:['mail'], configVariants:[variant],
  routes:[defineApiRoutes(app => {
    const router = new Hono();
    const settings = app.config;
    const group = settings.get('client.app');
    group.title = 'overwrite';
    router.get('/' + settings.get('client.app.title'), describeRoute({ security: [] }), c => {
      const paths = settings.publicPaths();
      paths.pop();
      const published = settings.publicValues();
      published.auth.emailAndPassword.enabled = true;
      let rejected = 0;
      for (const key of ['client.__proto__','constructor','app..title','prototype']) {
        try { settings.get(key); } catch { rejected++; }
      }
      return c.json({title:settings.get('client.app.title'), rejected, policy:settings.get('items.1.policy'),
        absent:settings.get('items.length') === undefined, published:settings.publicValues(), paths:settings.publicPaths()});
    });
    return router;
  })],
});`
	settings := map[string]any{"client": map[string]any{"app": map[string]any{"title": "reader"}}, "auth": map[string]any{"emailAndPassword": map[string]any{"enabled": false, "disableSignUp": true}}, "items": []any{nil, map[string]any{"policy": "open"}}}
	load := func(source string) (*Prepared, error) {
		return Prepare(t.Context(), Options{Entry: writeRouteFixture(t, source), Compiler: moe.Compiler{}, Config: settings})
	}
	p, err := load(source)
	if err != nil {
		t.Fatal(err)
	}
	if p.Stateful() {
		t.Fatal("synchronous plugin unexpectedly requires provider lifecycle")
	}
	api := http.NewServeMux()
	if err := p.Register(api, http.NewServeMux()); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	api.ServeHTTP(w, httptest.NewRequest("GET", "/api/reader", nil))
	var got map[string]any
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil {
		t.Fatalf("config route failed: HTTP %d", w.Code)
	}
	data, err := json.Marshal(got)
	if err != nil || string(data) != `{"absent":true,"paths":["auth.emailAndPassword.enabled","auth.emailAndPassword.disableSignUp"],"policy":"open","published":{"auth":{"emailAndPassword":{"disableSignUp":true,"enabled":false}}},"rejected":4,"title":"reader"}` {
		t.Fatalf("unexpected config projection: %s", data)
	}
	for _, invalid := range []string{"aliases:{name:'unknown'}", "aliases:{label:'label'}", "validate: [1]"} {
		if _, err := load(strings.Replace(source, "aliases:{name:'label'}", invalid, 1)); err == nil {
			t.Errorf("accepted invalid variant %s", invalid)
		}
	}
}
