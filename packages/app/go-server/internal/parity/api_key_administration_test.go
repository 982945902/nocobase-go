package parity

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestPostgresAPIKeyAdministrationParity(t *testing.T) {
	original, candidate, password, dbs := postgresMutationPairWithConfig(t, nil, "")
	var want, got record
	a := t.Run("original", func(t *testing.T) { want = exerciseKeyAdministration(t, original, password, nil) })
	b := t.Run("moe", func(t *testing.T) {
		db, err := sql.Open("pgx", dbs[1].String())
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		got = exerciseKeyAdministration(t, candidate, password, db)
	})
	if a && b && !reflect.DeepEqual(want, got) {
		for step, expected := range want {
			if !reflect.DeepEqual(expected, got[step]) {
				explorerDiff(t, step, expected, got[step])
			}
		}
		t.Fatal("API key administration responses differ")
	}
}

func exerciseKeyAdministration(t *testing.T, admin testApp, password string, db *sql.DB) record {
	mutationRequest(t, admin, "sign in", "POST", "auth/sign-in/username", record{"username": "parityroot", "password": password}, "", "", 200)
	plain := newTestApp(t, admin.url)
	results := record{}
	var secrets []string
	request := func(step, method, path string, input record, status int) record {
		t.Helper()
		body := mutationRequest(t, admin, step, method, path, input, "", "", status)
		if status == 204 {
			return nil
		}
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(step)
		}
		for _, key := range secrets {
			if bytes.Contains(raw, []byte(key)) {
				t.Fatalf("%s leaked a credential", step)
			}
		}
		if status != 201 && !(method == "POST" && strings.HasSuffix(path, "/rotate")) && bytes.Contains(raw, []byte(`"secret":`)) {
			t.Fatalf("%s exposed secret field", step)
		}
		return body
	}
	read := func(step, path string) record { t.Helper(); return request(step, http.MethodGet, path, nil, 200) }
	data := func(r record) record { t.Helper(); return mutationObject(t, r, "data") }
	for _, p := range []string{"objects/catalog", "scopeObjects/catalog", "missing/catalog"} {
		results[p] = request(p, "GET", "apiKeys/"+p, nil, 404)
	}
	results["invalidName"] = request("invalidName", "POST", "apiKeys", record{"name": strings.Repeat("n", 101), "expiresInDays": 7, "scope": nil}, 400)
	results["invalidExpiry"] = request("invalid expiry", "POST", "apiKeys", record{"name": "bad expiry", "expiresInDays": 366, "scope": nil}, 400)
	results["invalidScope"] = request("invalid scope", "POST", "apiKeys", record{"name": "ambiguous", "expiresInDays": 4, "permissions": nil, "scope": nil}, 400)
	results["scopeOptions"] = read("scopeOptions", "apiKeys/scopeOptions")
	results["grantable"] = read("grantable", "apiKeys/grantable")
	results["rules"] = read("rules", "apiKeys/rules")
	revision := func(r record) string { return mutationString(t, mutationObject(t, r, "configuration"), "revision") }
	old := revision(data(mutationObject(t, results, "rules")))
	patch := func(rev string, r record, status int) record {
		t.Helper()
		r["revision"] = rev
		return request("save rules", "PATCH", "apiKeys/rules", r, status)
	}
	saved := patch(old, record{"idleDisableDays": 8}, 200)
	rules := mutationObject(t, data(saved), "rules")
	if rules["idleDisableDays"] != float64(8) || revision(rules) == old {
		t.Fatal("stored rules did not advance")
	}
	results["saved"] = saved
	results["conflict"] = patch(old, record{"idleDisableDays": 10}, 409)
	if !reflect.DeepEqual(rules, data(read("reread rules", "apiKeys/rules"))) {
		t.Fatal("stale change replaced current rules")
	}
	results["restore"] = patch(revision(rules), record{"restore": []string{"idleDisableDays"}}, 200)
	requested := record{"grants": []any{record{"resource": record{"type": "resource", "id": "users"}, "actions": []any{record{"action": "view"}}}}}
	permissions := record{"grants": []any{record{"resource": record{"type": "resource", "id": "users"}, "actions": []any{record{"action": "view", "policy": record{"type": "composite", "scopes": record{"user": "allRecords"}}}}}}}
	check := func(step, secret string, status int) {
		t.Helper()
		mutationRequest(t, plain, step, "GET", "users?q=parityroot", nil, "", secret, status)
	}
	for _, base := range []string{"apiKeys", "systemApiKeys"} {
		system := base == "systemApiKeys"
		name := "reader-" + base
		issue := func(step, path string, input record, status int) (record, string) {
			t.Helper()
			out := data(request(step, "POST", path, input, status))
			secret := mutationString(t, out, "secret")
			secrets = append(secrets, secret)
			key := mutationObject(t, out, "key")
			start := mutationString(t, key, "start")
			if !strings.HasPrefix(secret, start) || len(start) >= len(secret) {
				t.Fatal("invalid display prefix")
			}
			return key, secret
		}
		key, secret := issue("create "+base, base, record{"name": name, "expiresInDays": 10, "permissions": requested}, 201)
		id := mutationString(t, key, "id")
		target := id
		if system {
			target = mutationString(t, key, "identityId")
		}
		path := base + "/" + url.PathEscape(target)
		validate := func(step string, view record) {
			t.Helper()
			if view["id"] != id || view["name"] != name || view["enabled"] != true || !reflect.DeepEqual(view["permissions"], permissions) {
				explorerDiff(t, step+".permissions", permissions, view["permissions"])
				t.Fatalf("unexpected %s public view", step)
			}
			if system && view["identityId"] != target {
				t.Fatal("identity changed")
			}
		}
		validate("create", key)
		created, err := time.Parse(time.RFC3339Nano, mutationString(t, key, "createdAt"))
		expires, expErr := time.Parse(time.RFC3339Nano, mutationString(t, key, "expiresAt"))
		if err != nil || expErr != nil || expires.Sub(created) < 239*time.Hour || expires.Sub(created) > 241*time.Hour {
			t.Fatal("incorrect credential lifetime")
		}
		validate("detail", data(read("detail "+base, path)))
		list := func(label, route string) record {
			t.Helper()
			page := read(label, route)
			items, ok := page["data"].([]any)
			meta := mutationObject(t, page, "meta")
			if !ok || len(items) != 1 || meta["total"] != float64(1) {
				t.Fatalf("wrong %s page", label)
			}
			validate(label, items[0].(record))
			return meta
		}
		if !system {
			results["personalMeta"] = list("personal", base)
			results["membersMeta"] = list("members", base+"/members?keyId="+url.QueryEscape(id)+"&q=reader&page=1&pageSize=2")
			if db != nil {
				tx, err := db.BeginTx(t.Context(), nil)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				if _, err := tx.ExecContext(t.Context(), `LOCK TABLE "__nocobase_collection_metadata" IN ACCESS EXCLUSIVE MODE`); err != nil {
					t.Fatal(err)
				}
				released := make(chan error, 1)
				time.AfterFunc(1250*time.Millisecond, func() { released <- tx.Rollback() })
				started := time.Now()
				results["catalog"] = read("waiting catalog", path+"/catalog")
				if time.Since(started) < time.Second {
					t.Fatal("catalog did not wait for metadata")
				}
				if err := <-released; err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(results["catalog"], read("catalog after release", path+"/catalog")) {
					t.Fatal("catalog changed after releasing metadata lock")
				}
			} else {
				results["catalog"] = read("catalog", path+"/catalog")
			}
			results["scopeRecords"] = read("scope records", base+"/scopeRecords?resource=users&action=view&scope=user&id=missing")
		} else {
			results["systemMeta"] = list("system", base+"?managed=false&keyId="+url.QueryEscape(id))
		}
		check("use issued", secret, 200)
		mutationRequest(t, plain, "deny rotation", "POST", path+"/rotate", nil, "", secret, 403)
		rotated, next := issue("rotate "+base, path+"/rotate", nil, 200)
		validate("rotate", rotated)
		check("retired", secret, 401)
		check("new", next, 200)
		if !system {
			request("member revoke", "DELETE", base+"/members/"+url.PathEscape(id), nil, 204)
			check("revoked", next, 401)
			continue
		}
		name = "renamed"
		validate("update", data(request("update", "PATCH", path, record{"name": name}, 200)))
		if data(request("disable", "POST", path+"/disable", nil, 200))["enabled"] != false {
			t.Fatal("system key not disabled")
		}
		check("disabled", next, 401)
		validate("enabled", data(request("enable", "POST", path+"/enable", nil, 200)))
		check("re-enabled", next, 200)
		permissions = record{"grants": []any{}}
		validate("narrowed", data(request("permissions", "PUT", path+"/permissions", record{"permissions": permissions}, 200)))
		check("permission removed", next, 403)
		events := read("events", path+"/events")
		var actions []string
		for _, v := range events["data"].([]any) {
			event := v.(record)
			actions = append(actions, mutationString(t, event, "action"))
			mutationString(t, event, "id")
			mutationString(t, mutationObject(t, event, "actor"), "id")
			if _, err := time.Parse(time.RFC3339Nano, mutationString(t, event, "createdAt")); err != nil {
				t.Fatal("event time")
			}
		}
		if strings.Join(actions, ",") != "permissions,enable,disable,update,rotate,create" {
			t.Fatalf("unexpected system event order %v", actions)
		}
		results["eventMeta"] = events["meta"]
		request("remove system", "DELETE", path, nil, 204)
		check("removed", next, 401)
	}
	return results
}
