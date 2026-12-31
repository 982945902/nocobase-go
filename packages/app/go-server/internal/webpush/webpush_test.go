package webpush

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMountedWebPushResources(t *testing.T) {
	mux := http.NewServeMux()
	title := " \ufeffOps & Support\t"
	Register(mux, "/crm/main/", func() string { return title })

	request := func(method, resource, contentType string) string {
		t.Helper()
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, httptest.NewRequest(method, "/crm/main/"+resource+"?v=1", nil))
		if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-cache" ||
			response.Header().Get("Content-Type") != contentType+"; charset=utf-8" {
			t.Fatalf("%s %s returned %d with headers %v", method, resource, response.Code, response.Header())
		}
		return response.Body.String()
	}

	readManifest := func() manifest {
		t.Helper()
		body := request(http.MethodGet, "manifest.webmanifest", "application/manifest+json")
		var data manifest
		if err := json.Unmarshal([]byte(body), &data); err != nil {
			t.Fatal(err)
		}
		return data
	}
	wantManifest := manifest{
		ID: "/crm/main/", Name: "Ops & Support", ShortName: "Ops & Support", StartURL: "/crm/main/", Scope: "/crm/main/",
		Display: "standalone", ThemeColor: "#002ad1",
		Icons: [1]manifestIcon{{Src: "/crm/main/assets/favicon.svg", Sizes: "any", Type: "image/svg+xml"}},
	}
	if got := readManifest(); got != wantManifest {
		t.Fatalf("manifest = %+v, want %+v", got, wantManifest)
	}
	title = " \n"
	if got := readManifest(); got.Name != "NocoBase" || got.ShortName != "NocoBase" {
		t.Fatalf("manifest did not pick up the blank title: %+v", got)
	}

	worker := request(http.MethodGet, "push-worker.js", "application/javascript")
	if !strings.HasPrefix(worker, "const options = {\"title\":\"Notification\",\"api\":\"/crm/main/api\"};\n") {
		t.Fatal("worker subscription renewal API is outside the mounted path")
	}
	if body := request(http.MethodHead, "push-worker.js", "application/javascript"); body != "" {
		t.Fatal("HEAD returned a worker body")
	}
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/push-worker.js", nil))
	if response.Code != http.StatusNotFound {
		t.Fatalf("unmounted worker returned %d", response.Code)
	}
}
