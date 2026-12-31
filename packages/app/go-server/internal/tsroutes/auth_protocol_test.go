package tsroutes

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestProtocolRequestIsolation(t *testing.T) {
	mux := http.NewServeMux()
	calls := 0
	mux.HandleFunc("GET /api/auth/reset-password/{token}", func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.PathValue("token") != "private-value" || r.URL.Query().Get("state") != "private-state" || r.Header.Get("Cookie") != "id=private-cookie" {
			t.Error("host lost original request")
		}
		w.WriteHeader(204)
	})
	p := AuthProtocol{Mux: mux, ClientAddress: func(r *http.Request) string { return r.RemoteAddr }}
	for _, path := range []string{"reset-password/private-value/", "unknown/private-value"} {
		r := httptest.NewRequest("GET", "https://private-origin/api/auth/"+path+"?state=private-state", strings.NewReader("private-body"))
		r.Header.Set("Cookie", "id=private-cookie")
		r.Header.Set("Authorization", "Bearer private-key")
		r = protocolRequest(r)
		input := p.request(r)
		encoded, err := json.Marshal(input)
		if err != nil || strings.Contains(string(encoded), "private-") {
			t.Fatal("private request data exposed to gateway")
		}
		if path == "unknown/private-value" {
			continue
		}
		if input.Path != "/api/auth/reset-password/{token}" {
			t.Fatal("dynamic route lost its registered template")
		}
		for _, cmd := range []string{`{}`, `{"protocol":{"method":"POST","path":"/api/auth/reset-password/{token}"}}`, `{"protocol":{"method":"GET","path":"/api/auth/ok"}}`, `{"protocol":{"method":"GET","path":"/api/auth/reset-password/{token}","audit":{"captureBody":true}}}`} {
			if err := p.dispatch(httptest.NewRecorder(), r, input, json.RawMessage(cmd)); err == nil || calls != 0 {
				t.Fatal("invalid gateway command reached protocol handler")
			}
		}
		w := httptest.NewRecorder()
		if err := p.dispatch(w, r, input, json.RawMessage(`{"protocol":{"method":"GET","path":"/api/auth/reset-password/{token}"}}`)); err != nil || w.Code != 204 || calls != 1 {
			t.Fatalf("dispatch count %d, status %d: %v", calls, w.Code, err)
		}
	}
}
