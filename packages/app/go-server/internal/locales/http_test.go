package locales_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"testing"

	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/locales"
	"nocobase.local/server/internal/session"
)

func TestLocalePreferenceAndNegotiation(t *testing.T) {
	cfg := config.Config{App: config.App{PublicBasePath: "/main"}}
	manager, err := session.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	declared := []string{"zh-CN", "zh-TW", "ja-JP"}
	fallback := func(context.Context) (string, error) { return "ja-JP", nil }
	api := localeRoutes(t, declared, "ja-JP")
	api.HandleFunc("GET /api/locale-test", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, locales.FromContext(r.Context()))
	})
	server := httptest.NewServer(http.StripPrefix("/main", manager.Middleware(locales.Middleware(declared, fallback)(api))))
	defer server.Close()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := server.Client()
	client.Jar = jar

	request := func(method, endpoint, header, body string) (int, []byte, []*http.Cookie) {
		t.Helper()
		r, err := http.NewRequestWithContext(t.Context(), method, server.URL+"/main/api/"+endpoint, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Accept-Language", header)
		r.Header.Set("Content-Type", "application/json")
		response, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		payload, err := io.ReadAll(response.Body)
		if err != nil {
			t.Fatal(err)
		}
		return response.StatusCode, payload, response.Cookies()
	}
	checkLocale := func(header, expected string) {
		t.Helper()
		status, body, cookies := request("GET", "locale-test", header, "")
		if status != 200 || string(body) != expected || len(cookies) != 0 {
			t.Fatalf("GET language = %q, status %d, cookies %v", body, status, cookies)
		}
	}
	checkLocale("zh-CN;q=0, zh-Hant-HK;q=0.7, fr-FR;q=0.9", "zh-TW")
	checkLocale("*;q=1, fr-FR", "ja-JP")

	status, body, cookies := request("PUT", "i18n/locale", "", `{"locale":" zh-CN "}`)
	if status != 200 || string(body) != `{"data":{"locale":"zh-CN","requestedLocale":"zh-CN","fallback":false}}` {
		t.Fatalf("PUT locale returned %d %s", status, body)
	}
	if len(cookies) != 1 || cookies[0].Name != "nocobase_session_%2Fmain" || cookies[0].Path != "/main" || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteLaxMode || cookies[0].MaxAge != 7200 {
		t.Fatalf("unexpected app cookie attributes: %v", cookies)
	}
	other, err := http.NewRequestWithContext(t.Context(), "GET", server.URL+"/main/api/locale-test", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := http.DefaultClient.Do(other)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(res.Body)
	res.Body.Close()
	if err != nil || string(data) != "ja-JP" {
		t.Fatal("locale leaked to another session")
	}
	checkLocale("ja-JP", "zh-CN")

	status, body, _ = request("PUT", "i18n/locale", "", `{"locale":"fr-FR"}`)
	if status != 200 || string(body) != `{"data":{"locale":"en-US","requestedLocale":"fr-FR","fallback":true}}` {
		t.Fatalf("PUT unsupported locale returned %d %s", status, body)
	}
	checkLocale("zh-CN", "en-US")

	status, body, _ = request("PUT", "i18n/locale", "", `{"locale":" ","extra":true}`)
	var errorBody struct {
		Error struct {
			Reason          string
			FieldViolations []struct{ Field, Reason string }
		}
	}
	if err := json.Unmarshal(body, &errorBody); err != nil || status != 400 || errorBody.Error.Reason != "INVALID_INPUT" || len(errorBody.Error.FieldViolations) != 2 || errorBody.Error.FieldViolations[0].Reason != "too_small" || errorBody.Error.FieldViolations[1].Reason != "unrecognized_keys" {
		t.Fatalf("PUT invalid locale returned %d %s", status, body)
	}
}
