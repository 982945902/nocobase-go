package parity

import (
	"fmt"
	"net/url"
	"os"
	"reflect"
	"strings"
	"testing"
)

func TestPostgresExplorerMutationParity(t *testing.T) {
	upstream, packaged := os.Getenv("NB_EXTENSION_PG_REFERENCE_DIST"), os.Getenv("NB_EXTENSION_PG_DIST")
	if upstream == "" || packaged == "" {
		t.Skip("requires Explorer distributions")
	}
	requirePairedPlugin(t, upstream, packaged, "@nocobase/app-plugin-database-explorer")
	original, native, password, databases := postgresMutationPairWithConfig(t, nil, "")
	const base = "databaseExplorer/connections"
	run := func(app testApp, index int) record {
		t.Helper()
		get := func(label, path string, status int) record {
			t.Helper()
			return mutationRequest(t, app, label, "GET", path, nil, "", "", status)
		}
		out := record{"anonymous": get("anonymous", base, 401)}
		app.post(t, "auth/sign-in/username", record{"username": "parityroot", "password": password}, "", 200)
		info := get("connections", base, 200)
		items := info["data"].([]any)
		if len(items) != 1 {
			t.Fatal("expected one configured database")
		}
		c := items[0].(record)
		if c["databaseName"] != strings.TrimPrefix(databases[index].Path, "/") || c["dialect"] != "postgres" || c["isDefault"] != true {
			t.Fatal("unexpected database summary")
		}
		delete(c, "databaseName")
		out["summary"] = info
		path := base + "/" + url.PathEscape(mutationString(t, c, "name")) + "/collections"
		out["unknown"] = get("unknown", base+"/toString/collections", 404)
		out["empty"] = get("empty", path+"?pageSize=0", 400)
		out["invalid token"] = get("invalid token", path+"?pageToken=bad", 400)
		first := get("first page", path+"?pageSize=2&refresh=true", 200)
		out["first"] = first
		token := mutationString(t, mutationObject(t, first, "meta"), "nextPageToken")
		out["next"] = get("next page", path+"?pageSize=2&pageToken="+url.QueryEscape(token), 200)
		out["missing"] = get("missing", path+"/noSuchCollection", 404)
		out["logical"] = get("logical", path+"/user?refresh=true", 200)
		out["physical"] = get("physical", path+"/user/physicalSchema", 200)
		issue := func(resource string) string {
			grants := []any{record{"resource": record{"type": "resource", "id": resource}, "actions": []any{record{"action": "read"}}}}
			issued := mutationRequest(t, app, "issue reader", "POST", "apiKeys", record{"name": "Reader " + resource, "expiresInDays": 1, "permissions": record{"grants": grants}}, "", "", 201)
			return mutationString(t, mutationObject(t, issued, "data"), "secret")
		}
		reader := issue("databaseExplorer")
		out["key"] = mutationRequest(t, newTestApp(t, app.url), "key only", "GET", path+"/user", nil, "", reader, 200)
		out["forbidden"] = mutationRequest(t, app, "scope before validation", "GET", path+"?pageSize=0", nil, "", issue("foundation.plugins"), 403)
		out["invalid"] = mutationRequest(t, app, "invalid with cookie", "GET", path, nil, "", reader+"x", 401)
		return out
	}
	want, got := run(original, 0), run(native, 1)
	for name, expected := range want {
		if !reflect.DeepEqual(expected, got[name]) {
			explorerDiff(t, name, expected, got[name])
		}
	}
}

func explorerDiff(t *testing.T, path string, a, b any) {
	if reflect.DeepEqual(a, b) {
		return
	}
	switch x := a.(type) {
	case record:
		if y, ok := b.(record); ok {
			for k, v := range x {
				if w, found := y[k]; found {
					explorerDiff(t, path+"."+k, v, w)
				} else {
					t.Errorf("%s missing %s", path, k)
				}
			}
			for k := range y {
				if _, found := x[k]; !found {
					t.Errorf("%s extra %s", path, k)
				}
			}
			return
		}
	case []any:
		if y, ok := b.([]any); ok {
			if len(x) != len(y) {
				t.Errorf("%s lengths %d vs %d", path, len(x), len(y))
			}
			for i := range min(len(x), len(y)) {
				explorerDiff(t, fmt.Sprintf("%s[%d]", path, i), x[i], y[i])
			}
			return
		}
	}
	t.Errorf("%s differs (%T vs %T)", path, a, b)
}
