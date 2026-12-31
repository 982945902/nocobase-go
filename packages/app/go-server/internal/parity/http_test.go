package parity

import (
	"bytes"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"
)

var runtimeConfig = regexp.MustCompile(`(?s)<script[^>]*id="nocobase-runtime-config"[^>]*>(.*?)</script>`)

func TestStandalone(t *testing.T) {
	original, candidate := os.Getenv("NOCOBASE_REFERENCE_URL"), os.Getenv("NOCOBASE_GO_URL")
	if original == "" || candidate == "" {
		t.Skip("requires independent standalone deployments of the default template")
	}
	client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, path := range []string{"/", "/main", "/main/", "/main/admin/users", "/main/assets/favicon.svg", "/main/manifest.webmanifest", "/main/push-worker.js", "/main/ws", "/main/api/healthz", "/main/api/missing", "/main/api/i18n/locales", "/main/api/auth/get-session", "/main/api/auth/ok", "/main/api/authentication/signIn", "/main/api/authentication/capabilities", "/main/api/authorization/permissions", "/main/api/swagger", "/main/api/swagger/docs"} {
		t.Run(path, func(t *testing.T) {
			type result struct {
				Status                                 int
				MediaType, RequestID, Upgrade, NoSniff string
				Body                                   any
			}
			fetch := func(origin string) result {
				req, err := http.NewRequestWithContext(t.Context(), "GET", strings.TrimRight(origin, "/")+path, nil)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("X-Request-Id", "parity-standalone")
				req.Header.Set("Accept", "text/html,application/json,*/*")
				resp, err := client.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				body, err := io.ReadAll(resp.Body)
				if err != nil {
					t.Fatal(err)
				}
				typ, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
				if err != nil {
					t.Fatal(err)
				}
				var value any = body
				if typ == "text/html" {
					match := runtimeConfig.FindSubmatch(body)
					if match == nil {
						t.Fatal("HTML missing browser runtime configuration")
					}
					var config any
					if err = json.Unmarshal(match[1], &config); err != nil {
						t.Fatal(err)
					}
					value = []any{config, bytes.Replace(body, match[0], nil, 1)}
				} else if typ == "application/json" || strings.HasSuffix(typ, "+json") {
					if err = json.Unmarshal(body, &value); err != nil {
						t.Fatal(err)
					}
				}
				return result{resp.StatusCode, typ, resp.Header.Get("X-Request-Id"), resp.Header.Get("Upgrade"), resp.Header.Get("X-Content-Type-Options"), value}
			}
			want, got := fetch(original), fetch(candidate)
			if !reflect.DeepEqual(want.Body, got.Body) {
				t.Errorf("%s response body differs from reference", path)
			}
			want.Body = nil
			got.Body = nil
			if want != got {
				t.Errorf("want %+v, got %+v", want, got)
			}
		})
	}
}
