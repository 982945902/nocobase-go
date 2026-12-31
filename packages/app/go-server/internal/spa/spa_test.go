package spa

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const indexFixture = `<!doctype html><html lang="en-US"><head>
<title>Default</title>
<link rel="apple-touch-icon" data-rel="icon" href="./touch.png">
<link rel="shortcut icon" href="./assets/favicon.ico">
<link rel=icon href=./favicon.ico>
<link rel="manifest" href="./manifest.webmanifest">
<link rel="stylesheet" href="./assets/style.css">
<meta property="og:image" content="./assets/share.png">
<meta name="twitter:image" content="./assets/share.png">
<script data-id="nocobase-runtime-config">/* keep */</script>
<script id='nocobase-runtime-config' type="application/json">{"old":true}</script>
<script type='module' src='./assets/index.js'></script>
</head><body><a href="../outside">Outside</a><a href="./settings">Settings</a><img src="/absolute/icon.png"></body></html>`

func fixture(t *testing.T, index string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range map[string]string{
		"index.html":                      index,
		"assets/index.js":                 `console.log("asset");`,
		"assets/hello world.WASM":         "wasm",
		"assets/extensionless":            "bytes",
		"runtime-modules/shared/react.js": "export const useState = 1;",
		"favicon.svg":                     "<svg/>",
		"manifest.webmanifest":            "{}",
		"api/internal.js":                 "reserved",
		".vite/manifest.json":             "hidden",
	} {
		file := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func request(h http.Handler, method, target string, headers map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "https://example.test"+target, nil)
	for name, value := range headers {
		r.Header.Set(name, value)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestMountedPage(t *testing.T) {
	danger := "</script><script>alert(1)</script>&\u2028\u2029" + `\u003c`
	config := map[string]any{
		"app": map[string]any{
			"basePath":     "/crm/team",
			"publicOrigin": "https://apps.example.test/",
			"title":        " Acme <$& $'> ",
			"favicon":      "/api/config/appearance/assets/a.svg",
			"logo": map[string]string{
				"mark":  "//evil.example.test/a.png",
				"light": "/assets/mark.png?v=1&size=2",
			},
		},
		"api":    map[string]any{"baseURL": "/crm/team/api"},
		"i18n":   map[string]any{"defaultLocale": "ja-JP"},
		"danger": danger,
	}
	public := map[string]any{"i18n": map[string]string{"defaultLocale": "zh-Hant-TW"}, "app": map[string]string{"version": "0.1.2"}}
	h, err := New(fixture(t, indexFixture), " /crm/team/ ", config, public)
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"/crm/team", "/crm/team/", "/crm/team/admin/users/42?tab=profile", "/crm/team/index.html", "/crm/team/reports.html"} {
		w := request(h, http.MethodGet, target, map[string]string{"Accept": "text/html", "If-None-Match": `"old"`, "If-Modified-Since": "Sun, 27 Dec 2026 12:00:00 GMT"})
		if w.Code != 200 || w.Header().Get("Content-Type") != "text/html; charset=utf-8" || w.Header().Get("Cache-Control") != "no-cache" || w.Header().Get("Last-Modified") != "" {
			t.Fatalf("%s: got %d %v", target, w.Code, w.Header())
		}
		body := w.Body.String()
		for _, want := range []string{
			`<html lang="zh-Hant-TW">`,
			`<title>Acme &lt;$&amp; $'&gt;</title>`,
			`<link rel="icon" href="https://apps.example.test/crm/team/api/config/appearance/assets/a.svg" />`,
			`<link rel="apple-touch-icon" data-rel="icon" href="/crm/team/touch.png">`,
			`<link rel="manifest" href="/crm/team/manifest.webmanifest">`,
			`<meta property="og:image" content="https://apps.example.test/crm/team/assets/mark.png?v=1&amp;size=2">`,
			`<meta name="twitter:image" content="https://apps.example.test/crm/team/assets/mark.png?v=1&amp;size=2">`,
			`<script data-id="nocobase-runtime-config">/* keep */</script>`,
			`<script type='module' src='/crm/team/assets/index.js'>`,
			`<a href="../outside">`, `<a href="/crm/team/settings">`, `src="/absolute/icon.png"`,
			`\u003C/script\u003E`, `\u0026\u2028\u2029`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("%s: missing %s", target, want)
			}
		}
		for _, unwanted := range []string{`{"old":true}`, `<script>alert(1)`, `rel="shortcut icon"`, `href=./favicon.ico`, `window.`} {
			if strings.Contains(body, unwanted) {
				t.Errorf("%s: contains %s", target, unwanted)
			}
		}
		const opener = `<script id="nocobase-runtime-config" type="application/json">`
		start := strings.Index(body, opener)
		if start < 0 || strings.Count(body, opener) != 1 || start >= strings.Index(body, "<script type='module'") {
			t.Fatalf("%s: invalid runtime config position: %s", target, body)
		}
		raw, _, _ := strings.Cut(body[start+len(opener):], "</script>")
		var payload runtimeConfig
		if err := json.Unmarshal([]byte(raw), &payload); err != nil {
			t.Fatal(err)
		}
		if payload.Version != 1 || payload.Config["danger"] != danger || section(payload.Config, "api")["baseURL"] != "/crm/team/api" || payload.Public == nil || section(*payload.Public, "app")["version"] != "0.1.2" {
			t.Fatalf("unexpected runtime payload: %s", raw)
		}
	}
	w := request(h, http.MethodHead, "/crm/team/admin/users", nil)
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-cache" || w.Body.Len() != 0 {
		t.Fatalf("HEAD: got %d %v %q", w.Code, w.Header(), w.Body)
	}
}

func TestRootMount(t *testing.T) {
	dir := fixture(t, `<html lang="en-US"><head lang="en"><script>const marker = "</head>";</script></head><img src="./favicon.svg"></html>`)
	config := map[string]any{
		"app":  map[string]string{"favicon": "/favicon.svg"},
		"i18n": map[string]string{"defaultLocale": `zh-CN" onload="alert(1)`},
	}
	h, err := New(dir, "/", config, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"/", "/nested/admin/users"} {
		w := request(h, http.MethodGet, name, nil)
		body := w.Body.String()
		if w.Code != 200 || !strings.Contains(body, `<img src="/favicon.svg">`) || !strings.Contains(body, "<head lang=\"en\">\n"+`<link rel="icon" href="/favicon.svg" /><script>`) || !strings.Contains(body, `<html lang="en-US">`) || !strings.Contains(body, `</html>`+"\n"+`<script id="nocobase-runtime-config"`) || strings.Contains(body, `"public"`) {
			t.Fatalf("%s: got %d %s", name, w.Code, body)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte(`<html>new build</html>`), 0o644); err != nil {
		t.Fatal(err)
	}
	if w := request(h, http.MethodGet, "/", nil); !strings.Contains(w.Body.String(), "new build") {
		t.Fatalf("updated index: got %s", w.Body)
	}
	h, err = New(dir, "", nil, map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if w := request(h, http.MethodGet, "/", nil); !strings.Contains(w.Body.String(), `{"version":1,"config":{},"public":{}}`) {
		t.Fatalf("empty runtime config: got %s", w.Body)
	}
}

func TestAssets(t *testing.T) {
	h, err := New(fixture(t, indexFixture), "/crm", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, asset := range []struct {
		name, contentType, cache, body string
	}{
		{"assets/index.js", "text/javascript; charset=utf-8", "public, max-age=31536000, immutable", `console.log("asset");`},
		{"assets/hello%20world.WASM", "application/wasm", "public, max-age=31536000, immutable", "wasm"},
		{"assets/extensionless", "application/octet-stream", "public, max-age=31536000, immutable", "bytes"},
		{"runtime-modules/shared/react.js", "text/javascript; charset=utf-8", "no-cache", "export const useState = 1;"},
		{"favicon.svg", "image/svg+xml", "no-cache", "<svg/>"},
		{"manifest.webmanifest", "application/manifest+json", "no-cache", "{}"},
	} {
		t.Run(asset.name, func(t *testing.T) {
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				w := request(h, method, "/crm/"+asset.name+"?v=1", map[string]string{"Sec-Fetch-Dest": "script"})
				if w.Code != 200 || w.Header().Get("Content-Type") != asset.contentType || w.Header().Get("Cache-Control") != asset.cache || w.Header().Get("Content-Length") != strconv.Itoa(len(asset.body)) {
					t.Fatalf("%s: got %d %v", method, w.Code, w.Header())
				}
				if _, err := http.ParseTime(w.Header().Get("Last-Modified")); err != nil {
					t.Fatal(err)
				}
				wantBody := asset.body
				if method == http.MethodHead {
					wantBody = ""
				}
				if w.Body.String() != wantBody {
					t.Fatalf("%s: got body %q, want %q", method, w.Body.String(), wantBody)
				}
			}
		})
	}
	w := request(h, http.MethodPost, "/crm/assets/index.js", nil)
	if w.Code != 405 || w.Header().Get("Allow") != "GET, HEAD" || w.Body.String() != `{"error":"Method not allowed"}` {
		t.Fatalf("asset POST: got %d %v %s", w.Code, w.Header(), w.Body)
	}
}

func TestFallbackExclusions(t *testing.T) {
	dir := fixture(t, indexFixture)
	outside := filepath.Join(t.TempDir(), "outside.js")
	if err := os.WriteFile(outside, []byte("private"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "assets", "outside.js")); err != nil {
		t.Fatal(err)
	}
	h, err := New(dir, "/crm", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{
		"/crmv2", "/", "/admin", "/crm/api", "/crm/api/internal.js", "/crm/ws", "/crm/assets", "/crm/assets/", "/crm/assets/missing.js",
		"/crm/runtime-modules", "/crm/runtime-modules/shared/missing.js", "/crm/favicon.ico", "/crm/src/style.css",
		"/crm/@vite/client", "/crm/@react-refresh", "/crm/@id/virtual:client", "/crm/@fs/source/module", "/crm/.vite/manifest.json",
		"/crm/index.html?html-proxy&index=0.js", "/crm/index.html?import", "/crm/index.html?raw", "/crm/index.html?%72aw=%zz", "/crm/module?url",
		"/crm/module?worker", "/crm/module?sharedworker", "/crm/assets/outside.js", "/crm/assets/../index.html",
		"/crm/assets/%2e%2e/index.html", "/crm/assets%2Findex.js", "/crm/assets/%5c..%5cindex.html", "/crm/assets/%00index.js",
		"/crm//assets/index.js", "/crm/assets/index.js/",
	} {
		t.Run(target, func(t *testing.T) {
			w := request(h, http.MethodGet, target, nil)
			if w.Code != 404 || w.Body.String() != `{"error":"Not found"}` {
				t.Fatalf("got %d %q", w.Code, w.Body.String())
			}
		})
	}
	for _, header := range []map[string]string{{"Accept": "application/json"}, {"Sec-Fetch-Dest": "script"}, {"Sec-Fetch-Dest": "style"}} {
		w := request(h, http.MethodGet, "/crm/extensionless", header)
		if w.Code != 404 {
			t.Fatalf("%v: got %d", header, w.Code)
		}
	}
	if w := request(h, http.MethodPost, "/crm/action", nil); w.Code != 404 {
		t.Fatalf("page POST: got %d", w.Code)
	}
	if w := request(h, http.MethodHead, "/crm/assets/missing.js", nil); w.Code != 404 || w.Body.Len() != 0 {
		t.Fatalf("missing asset HEAD: got %d %q", w.Code, w.Body.String())
	}
	if w := request(h, http.MethodGet, "/crm/api-tools", map[string]string{"Accept": "*/*", "Sec-Fetch-Dest": "iframe"}); w.Code != 200 {
		t.Fatalf("path adjacent to reserved prefix: got %d", w.Code)
	}
}

func TestNewErrors(t *testing.T) {
	dir := fixture(t, indexFixture)
	for _, base := range []string{"/a/../b", "/a//b", `/a\b`, "/a?b", "/a#b", "/a%2Fb"} {
		if _, err := New(dir, base, nil, nil); err == nil {
			t.Errorf("accepted invalid base path %q", base)
		}
	}
	if _, err := New(t.TempDir(), "/", nil, nil); err == nil {
		t.Error("accepted missing index")
	}
	if _, err := New(dir, "/", map[string]any{"unsupported": func() {}}, nil); err == nil {
		t.Error("accepted non-JSON runtime config")
	}
	outside := t.TempDir()
	if err := os.Symlink(filepath.Join(dir, "index.html"), filepath.Join(outside, "index.html")); err != nil {
		t.Fatal(err)
	}
	if _, err := New(outside, "/", nil, nil); err == nil {
		t.Error("accepted index symlink outside the client directory")
	}
}
