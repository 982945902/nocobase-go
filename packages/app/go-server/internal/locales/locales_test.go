package locales_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"nocobase.local/server/internal/moe"
	"nocobase.local/server/internal/tsroutes"
)

func localeRoutes(t *testing.T, declared []string, fallback string) *http.ServeMux {
	t.Helper()
	p, err := tsroutes.Prepare(t.Context(), tsroutes.Options{Entry: "../../../../plugins/app-plugin-i18n/server/index.ts", Compiler: moe.Compiler{}, Locales: declared, Config: map[string]any{"i18n": map[string]any{"defaultLocale": fallback}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := p.Shutdown(context.WithoutCancel(t.Context())); err != nil {
			t.Error(err)
		}
	})
	if err := p.Boot(t.Context()); err != nil {
		t.Fatal(err)
	}
	api := http.NewServeMux()
	if err := p.Register(api, nil); err != nil {
		t.Fatal(err)
	}
	if err := p.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := p.Ready(t.Context()); err != nil {
		t.Fatal(err)
	}
	if paths := p.OpenAPI().Paths; len(paths) != 1 || paths["/api/i18n/locales"]["get"] == nil {
		t.Fatal("unexpected public locale operations")
	}
	return api
}

func TestExtraLocale(t *testing.T) {
	h := localeRoutes(t, []string{"zh-CN", "zh-CN"}, "ar")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/api/i18n/locales", nil))
	var response struct {
		Data struct {
			DefaultLocale string
			Locales       []struct{ Locale, Label, Direction string }
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	rows := response.Data.Locales
	if response.Data.DefaultLocale != "ar" || len(rows) != 2 || rows[0].Label != "简体中文" || rows[1].Locale != "ar" || rows[1].Direction != "rtl" {
		t.Error(w.Body.String())
	}
}
