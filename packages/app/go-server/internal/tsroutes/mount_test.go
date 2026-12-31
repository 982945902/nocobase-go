package tsroutes

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/moe"
)

func TestHonoMountedRequests(t *testing.T) {
	entry := writeRouteFixture(t, `
import { Hono } from 'hono';
import { defineServerPlugin } from '@nocobase/app-server/plugins';
import { defineApiRoutes, defineRootRoutes } from '@nocobase/app-server/router';
import { authenticationToken } from '@nocobase/app-plugin-authentication';
export default defineServerPlugin({ baseDir: import.meta.dirname, packageName: '@test/mount', routes: [
  defineApiRoutes(({container}) => {
    const router = new Hono();
    router.onError((error, c) => {
      if (error.options) throw error;
      return c.text(error.message, 422);
    });
    router.use('/bridge/*', container.resolve(authenticationToken).required());
    router.use('/bridge/*', async (c, next) => { await next(); c.res.headers.set('x-seen', String(c.res.status)); });
    router.get('/bridge/early', c => c.text('first'));
    router.mount('/bridge', async (request, user, extra) => {
      if (globalThis.fetch || globalThis.process || globalThis.require) throw Error('unsafe host');
      let loaded;
      try { loaded = require(request.headers.get('x-module')); } catch {}
      if (loaded) throw Error('unexpected host module');
      for (const name of ['authorization', 'proxy-authorization', 'cookie', 'x-api-key']) if (request.headers.has(name)) throw Error('private');
      const url = new URL(request.url);
      if (url.pathname.endsWith('/invalid')) throw Error('invalid input');
      if (url.pathname.endsWith('/pass') || url.pathname.endsWith('/missing')) return;
      if (request.method === 'PATCH') return new Response(await request.arrayBuffer(), {status: 202});
      return Response.json({path:url.pathname, query:url.searchParams.getAll('q'), user, extra, method:request.method}, {status:201});
    }, c => [c.var.auth.user.id, c.req.header('x-visible')]);
    router.post('/bridge/pass', async c => c.text((await c.req.json()).mark));
    router.mount('/same', request => new Response(request.url), {replaceRequest:false});
    router.mount('/replace', (request, option) => new Response(request.url + option), {
      replaceRequest: r => new Request(new URL('/other', r.url), r), optionHandler: () => '-ok',
    });
    router.all('/verbs/*', c => new Response(c.req.method));
    router.get('/files/*', c => c.text(c.req.path));
    const child = new Hono();
    child.post('/item/:id', async c => c.json({ id: c.req.param('id'), message: await c.req.text() }));
    router.mount('/child', child.fetch, {replaceRequest: req => new Request(req.url.replace('/api/child/', '/'), req)});
    router.post('/cached', async c => {
      const first = await c.req.text();
      const second = await c.req.json();
      const bytes = await c.req.bytes();
      return c.json([c.req.raw.bodyUsed, first, second.x, bytes.length, (await c.req.arrayBuffer()).byteLength]);
    });
    router.post('/binary', async c => {
      const a = await c.req.bytes();
      const b = new Uint8Array(await c.req.arrayBuffer());
      return c.json([a[1], b[1], c.req.raw.bodyUsed]);
    });
    router.all('/any/*', async (c, next) => c.req.path.endsWith('/pass') ? next() : c.text(c.req.routePath));
    router.use('/nested/*', async (c, next) => {
      c.set('before', c.req.routePath);
      await next();
      c.res.headers.set('x-seen', c.req.routePath);
    });
    router.mount('/nested', async (req, ctx) => {
      if (req.url.endsWith('/outer')) return new Response('outer');
      ctx.set('mounted', ctx.req.routePath);
    }, {replaceRequest:false, optionHandler: c => c});
    router.mount('/nested/inner', (req, path) => new Response(path), c => c.req.routePath);
    router.post('/nested/item/:id', c => c.json([c.get('before'), c.get('mounted'), c.req.routePath]));
    router.get('/gone', c => c.notFound());
    router.get('/cookies', c => {
      const headers = new Headers();
      headers.append('set-cookie', 'a=1; HttpOnly');
      headers.append('set-cookie', 'b=2; Secure');
      return new Response('cookies', { headers });
    });
    router.get('/bad', () => new Response('bad', {headers:{'Transfer-Encoding':'chunked'}}));
    return router;
  }),
  defineRootRoutes(() => new Hono().mount('/raw', req => new Response(new URL(req.url).pathname))),
] });`)
	api, root := http.NewServeMux(), http.NewServeMux()
	err := Register(t.Context(), api, root, Options{Entry: entry, Compiler: moe.Compiler{}, AuthenticateUser: func(r *http.Request) (string, error) {
		if r.Header.Get("Authorization") != "Bearer sample" {
			return "", apierror.NewHTTP(401, "sign in")
		}
		return "reader", nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		method, path, body string
		status             int
		want, seen         string
	}{
		{"GET", "/api/bridge", "", 401, "", ""},
		{"GET", "/api/bridge/early", "", 200, "first", "200"},
		{"GET", "/api/bridge", "", 201, `{"path":"/idge","query":[],"user":"reader","extra":"safe","method":"GET"}`, "201"},
		{"GET", "/api/bridge/", "", 201, `{"path":"/idge/","query":[],"user":"reader","extra":"safe","method":"GET"}`, "201"},
		{"POST", "/api/bridge/item%20a?q=1&q=2", "", 201, `{"path":"/idge/item%20a","query":["1","2"],"user":"reader","extra":"safe","method":"POST"}`, "201"},
		{"PATCH", "/api/bridge/data", "\x00\xff\x03", 202, "\x00\xff\x03", "202"},
		{"HEAD", "/api/bridge/any", "", 201, "", "201"},
		{"POST", "/api/bridge/pass", `{"mark":"later"}`, 200, "later", "200"},
		{"GET", "/api/bridge/invalid", "", 422, "invalid input", ""},
		{"GET", "/api/bridge/missing", "", 404, "", ""},
		{"GET", "/api/bridged", "", 404, "", ""},
		{"GET", "/api/same?q=z", "", 200, "http://example.com/api/same?q=z", ""},
		{"GET", "/api/replace", "", 200, "http://example.com/other-ok", ""},
		{"POST", "/api/child/item/4", "checked", 200, `{"id":"4","message":"checked"}`, ""},
		{"POST", "/api/cached", `{"x":2}`, 200, `[true,"{\"x\":2}",2,7,7]`, ""},
		{"POST", "/api/binary", "\x00\xff\x03", 200, `[255,255,true]`, ""},
		{"DELETE", "/api/verbs/1", "", 200, "DELETE", ""},
		{"GET", "/api/files", "", 200, "/api/files", ""},
		{"GET", "/api/files/a/b", "", 200, "/api/files/a/b", ""},
		{"GET", "/api/any", "", 200, "/api/any/*", ""},
		{"POST", "/api/any/pass", "", 404, "", ""},
		{"POST", "/api/nested/item/x", "", 200, `["/api/nested/*","/api/nested/*","/api/nested/item/:id"]`, "/api/nested/item/:id"},
		{"GET", "/api/nested/outer", "", 200, "outer", "/api/nested/*"},
		{"GET", "/api/nested/inner/file", "", 200, "/api/nested/inner/*", "/api/nested/inner/*"},
		{"GET", "/api/gone", "", 404, "", ""},
		{"GET", "/api/cookies", "", 200, "cookies", ""},
		{"GET", "/api/bad", "", 500, "", ""},
		{"GET", "/raw", "", 200, "/", ""},
		{"GET", "/raw/a/b", "", 200, "/a/b", ""},
	} {
		mux := api
		if strings.HasPrefix(tc.path, "/raw") {
			mux = root
		}
		r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		if tc.status != 401 {
			r.Header.Set("Authorization", "Bearer sample")
		}
		r.Header.Set("Proxy-Authorization", "sample")
		r.Header.Set("Cookie", "sid=sample")
		r.Header.Set("X-API-Key", "sample")
		r.Header.Set("X-Visible", "safe")
		r.Header.Set("X-Module", "node:fs")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if tc.path == "/api/cookies" && strings.Join(w.Header().Values("Set-Cookie"), "|") != "a=1; HttpOnly|b=2; Secure" {
			t.Errorf("separate cookie headers lost: %v", w.Header().Values("Set-Cookie"))
		}
		if w.Code != tc.status || ((tc.status < 400 || tc.want != "") && w.Body.String() != tc.want) || w.Header().Get("X-Seen") != tc.seen {
			t.Errorf("%s %s: got %d %q %q", tc.method, tc.path, w.Code, w.Body.String(), w.Header().Get("X-Seen"))
		}
	}
}

func TestMountRejectsUnscopedEndpoints(t *testing.T) {
	for _, route := range []string{
		`defineApiRoutes(() => new Hono().all('*', () => new Response('all')))`,
		`defineRootRoutes(() => new Hono().mount('/', () => new Response('root')))`,
		`defineApiRoutes(() => new Hono().get('/:plugin/*', () => new Response('all')))`,
		`defineRootRoutes(() => new Hono().get('/:plugin/admin', () => new Response('admin')))`,
		`defineRootRoutes(() => new Hono().get('/api/*', () => new Response('api')))`,
	} {
		entry := writeRouteFixture(t, `
import { Hono } from 'hono';
import { defineServerPlugin } from '@nocobase/app-server/plugins';
import { defineApiRoutes, defineRootRoutes } from '@nocobase/app-server/router';
export default defineServerPlugin({ baseDir: import.meta.dirname, packageName: '@test/unscoped', routes: [`+route+`] });`)
		_, err := Prepare(t.Context(), Options{Entry: entry, Compiler: moe.Compiler{}})
		if err == nil || !strings.Contains(err.Error(), "prefix") {
			t.Errorf("%s: %v", route, err)
		}
	}
}

func TestMountRejectsPartialAndLateAuthentication(t *testing.T) {
	for _, setup := range []string{
		`r.use('/public/secret/*', auth); r.mount('/public', handler);`,
		`r.use('/public', auth); r.mount('/public', handler);`,
		`r.mount('/public', handler); r.use('/public/*', auth);`,
		`r.use('/public/:id', auth); r.get('/public/*', handler);`,
	} {
		entry := writeRouteFixture(t, `
import { Hono } from 'hono';
import { defineServerPlugin } from '@nocobase/app-server/plugins';
import { defineApiRoutes } from '@nocobase/app-server/router';
import { authenticationToken } from '@nocobase/app-plugin-authentication';
export default defineServerPlugin({ baseDir: import.meta.dirname, packageName: '@test/partial', routes: [
  defineApiRoutes(({ container }) => {
    const r = new Hono(), auth = container.resolve(authenticationToken).required(), handler = () => new Response('unsafe');
    `+setup+` return r;
  }),
] });`)
		_, err := Prepare(t.Context(), Options{Entry: entry, Compiler: moe.Compiler{}, Authenticate: func(*http.Request) error { return nil }})
		if err == nil || !strings.Contains(err.Error(), "authentication middleware must precede") {
			t.Errorf("%s: %v", setup, err)
		}
	}
}
