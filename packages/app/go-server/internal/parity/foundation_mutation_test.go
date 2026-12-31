package parity

import (
	"os"
	"reflect"
	"strings"
	"testing"
)

func TestPostgresFoundationCatalogParity(t *testing.T) {
	upstream, packaged := os.Getenv("NB_EXTENSION_PG_REFERENCE_DIST"), os.Getenv("NB_EXTENSION_PG_DIST")
	if upstream == "" || packaged == "" {
		t.Skip("requires the original and native Foundation distributions")
	}
	requirePairedPlugin(t, upstream, packaged, "@nocobase/app-plugin-foundation")
	original, native, password := postgresMutationPair(t)
	const path = "foundation/plugins"
	for _, app := range []testApp{original, native} {
		mutationRequest(t, app, "unauthenticated", "GET", path+"?client=", nil, "", "", 401)
		app.post(t, "auth/sign-in/username", record{"username": "parityroot", "password": password}, "", 200)
		issue := func(resource, action string) string {
			t.Helper()
			grants := []any{record{"resource": record{"type": "resource", "id": resource}, "actions": []any{record{"action": action}}}}
			issued := mutationRequest(t, app, "issue "+resource+" reader", "POST", "apiKeys", record{
				"name": "Catalog " + resource, "expiresInDays": 1, "permissions": record{"grants": grants},
			}, "", "", 201)
			return mutationString(t, mutationObject(t, issued, "data"), "secret")
		}
		reader := issue("foundation.plugins", "read")
		used := mutationRequest(t, newTestApp(t, app.url), "key only", "GET", path, nil, "", reader, 200)
		if !reflect.DeepEqual(used, mutationRequest(t, app, "session", "GET", path, nil, "", "", 200)) {
			t.Fatal("authorized key returned a different catalog")
		}
		mutationRequest(t, app, "wrong scope with session", "GET", path+"?client=", nil, "", issue("databaseExplorer", "read"), 403)
		mutationRequest(t, app, "invalid key with session", "GET", path, nil, "", reader+"x", 401)
	}
	for _, tc := range []struct {
		name, query string
		status      int
	}{
		{"default registration", "", 200},
		{"explicit registrations", "?client=%40nocobase%2Fapp-plugin-foundation&client=%40example%2Fapp-plugin-unknown", 200},
		{"unknown field", "?unknown=true", 400},
		{"empty registration", "?client=", 400},
		{"package limit", "?client=" + strings.Repeat("a", 214), 200},
		{"package overflow", "?client=" + strings.Repeat("a", 215), 400},
		{"client limit", "?" + strings.Repeat("client=a&", 500), 200},
		{"client overflow", "?" + strings.Repeat("client=a&", 501), 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			read := func(app testApp) record {
				return mutationRequest(t, app, tc.name, "GET", path+tc.query, nil, "", "", tc.status)
			}
			want, got := read(original), read(native)
			if !reflect.DeepEqual(want, got) {
				if tc.status == 200 {
					expected, _ := want["data"].([]any)
					actual, _ := got["data"].([]any)
					for i := range min(len(expected), len(actual)) {
						if !reflect.DeepEqual(expected[i], actual[i]) {
							t.Fatalf("catalog entry %d differs", i)
						}
					}
					t.Fatalf("catalog metadata or size differs (%d vs %d)", len(expected), len(actual))
				}
				t.Fatal("validation error differs from reference")
			}
		})
	}
}
