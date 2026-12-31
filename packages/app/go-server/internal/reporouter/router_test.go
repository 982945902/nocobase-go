package reporouter_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/audit"
	"nocobase.local/server/internal/collection"
	"nocobase.local/server/internal/repoinput"
	"nocobase.local/server/internal/reporouter"
)

func fixture(t *testing.T) (*sql.DB, func(string, string) (*collection.Collection, error)) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "repository.db")+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.Exec(`
CREATE TABLE __nocobase_collection_metadata (name TEXT PRIMARY KEY, document TEXT NOT NULL, revision INTEGER NOT NULL);
CREATE TABLE mutation_receipts (id TEXT PRIMARY KEY, digest TEXT NOT NULL, result TEXT, expires_at TEXT NOT NULL);
CREATE TABLE orders (id INTEGER PRIMARY KEY, tenant TEXT NOT NULL, amount INTEGER NOT NULL, rev INTEGER NOT NULL, payload TEXT);
CREATE TABLE lines (id INTEGER PRIMARY KEY, order_id INTEGER NOT NULL REFERENCES orders(id), label TEXT NOT NULL, state TEXT NOT NULL);
INSERT INTO __nocobase_collection_metadata VALUES
  ('orders','{"version":1,"name":"orders","fields":{"tenant":{"type":"string"},"payload":{"type":"json"}},"optimisticLock":{"field":"rev","strategy":"increment"},"relations":{"lines":{"type":"hasMany","target":"lines","sourceKey":"id","foreignKey":"orderId"}}}',1),
  ('lines','{"version":1,"name":"lines"}',1);`)
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := collection.Load(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	return db, func(connection, logical string) (*collection.Collection, error) {
		if connection != "" && connection != "sales" {
			return nil, fmt.Errorf("unknown connection %q", connection)
		}
		c, ok := catalog.Lookup(logical)
		if !ok {
			return nil, fmt.Errorf("unknown collection %q", logical)
		}
		return c, nil
	}
}

func register(t *testing.T, options reporouter.Options) http.Handler {
	t.Helper()
	mux := http.NewServeMux()
	if err := reporouter.Register(mux, options); err != nil {
		t.Fatal(err)
	}
	return apierror.ServeMux(mux)
}

func send(handler http.Handler, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "/api/"+path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	for name, value := range headers {
		r.Header.Set(name, value)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	return w
}

func result(t *testing.T, w *httptest.ResponseRecorder, want string) {
	t.Helper()
	if w.Code != 200 {
		t.Fatalf("unexpected status %d: %s", w.Code, w.Body.String())
	}
	var got, expected any
	for i, raw := range []string{w.Body.String(), `{"data":` + want + `}`} {
		decoder := json.NewDecoder(strings.NewReader(raw))
		decoder.UseNumber()
		if dst := []*any{&got, &expected}[i]; decoder.Decode(dst) != nil {
			t.Fatalf("invalid JSON: %s", raw)
		}
	}
	if !reflect.DeepEqual(got, expected) {
		t.Fatalf("expected %s, got %s", want, w.Body.String())
	}
}

func refusal(t *testing.T, w *httptest.ResponseRecorder, status int, reason string) {
	t.Helper()
	var envelope apierror.Body
	if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil || w.Code != status || envelope.Error.Code != status || envelope.Error.Reason != reason {
		t.Fatalf("expected %d %s, got %d %s", status, reason, w.Code, w.Body.String())
	}
}

func allActions() map[repoinput.Action]reporouter.ActionOptions {
	return map[repoinput.Action]reporouter.ActionOptions{
		repoinput.FindMany: {MaxLimit: 1}, repoinput.FindOne: {}, repoinput.Count: {}, repoinput.Exists: {},
		repoinput.Aggregate: {}, repoinput.GroupBy: {}, repoinput.CreateOne: {}, repoinput.UpdateOne: {}, repoinput.DeleteOne: {},
	}
}

func unrestricted() *reporouter.Policy {
	return &reporouter.Policy{Read: &reporouter.ReadRule{All: true}, Create: &reporouter.WriteRule{All: true}, Update: &reporouter.WriteRule{All: true}, Delete: &reporouter.WriteRule{All: true}}
}

func TestActionsAndExposure(t *testing.T) {
	_, resolve := fixture(t)
	handler := register(t, reporouter.Options{Resolve: resolve, Exposures: []reporouter.Exposure{
		{Name: "salesOrders", Collection: "orders", Connection: "sales", Actions: allActions(), Policy: unrestricted()},
		{Name: "ordersSummary", Collection: "orders", Actions: map[repoinput.Action]reporouter.ActionOptions{repoinput.Count: {}}, Policy: unrestricted()},
	}})
	post := func(action, body string) *httptest.ResponseRecorder {
		return send(handler, "POST", "salesOrders/"+action, body, nil)
	}
	result(t, post("createOne", `{"values":{"id":1,"tenant":"west","amount":9007199254740991}}`), `{"record":{"id":1,"tenant":"west","amount":9007199254740991,"rev":1,"payload":null},"createdTargets":[],"version":1}`)
	result(t, post("createOne", `{"values":{"id":2,"tenant":"east","amount":7},"select":{"kind":"select","version":1,"root":{"kind":"selection","fields":["id"]}}}`), `{"record":{"id":2},"createdTargets":[],"version":1}`)
	result(t, post("findMany", `{"select":{"kind":"select","version":1,"root":{"kind":"selection","fields":["id"]}}}`), `[{"id":1}]`)
	result(t, post("findOne", `{"filter":{"id":99}}`), `null`)
	result(t, post("count", `{}`), `2`)
	result(t, post("exists", `{"filter":{"id":1}}`), `true`)
	result(t, post("aggregate", `{"aggregate":{"kind":"aggregate","version":1,"items":[{"kind":"sum","field":"amount","alias":"sum"}]}}`), `{"sum":"9007199254740998"}`)
	result(t, post("groupBy", `{"by":["tenant"],"aggregate":{"kind":"aggregate","version":1,"items":[{"kind":"count","alias":"count"}]},"sort":{"kind":"sort","version":1,"items":[{"kind":"field","path":["tenant"],"direction":"asc"}]}}`), `[{"tenant":"east","count":1},{"tenant":"west","count":1}]`)
	result(t, post("updateOne", `{"filter":{"id":2},"values":{"amount":8},"ifVersion":1}`), `{"record":{"id":2,"tenant":"east","amount":8,"rev":2,"payload":null},"createdTargets":[],"version":2}`)
	refusal(t, post("updateOne", `{"filter":{"id":2},"values":{"amount":9},"ifVersion":1}`), 409, "VERSION_CONFLICT")
	result(t, post("deleteOne", `{"filter":{"id":2},"ifVersion":2,"select":{"kind":"select","version":1,"root":{"kind":"selection","fields":["id"]}}}`), `{"deleted":true,"record":{"id":2}}`)
	refusal(t, post("deleteOne", `{"filter":{"id":2}}`), 404, "RECORD_NOT_FOUND")
	refusal(t, post("findMany", `{"limit":2}`), 400, "INVALID_PAGINATION")
	refusal(t, post("count", `{"policy":{"read":true}}`), 400, "UNSUPPORTED_REPOSITORY_OPTION")
	refusal(t, post("count", `{"filter":{`), 400, "INVALID_JSON")
	refusal(t, post("count", strings.Repeat(" ", 1<<20)+`{}`), 413, "BODY_TOO_LARGE")
	refusal(t, send(handler, "POST", "salesOrders/count", `{}`, map[string]string{"Content-Type": "text/plain"}), 415, "UNSUPPORTED_MEDIA_TYPE")
	refusal(t, send(handler, "POST", "orders/count", `{}`, nil), 404, "ROUTE_NOT_FOUND")
	refusal(t, send(handler, "POST", "ordersSummary/findMany", `{}`, nil), 404, "ROUTE_NOT_FOUND")
	refusal(t, send(handler, "GET", "salesOrders/count", `{}`, nil), 405, "HTTP_405")
}

func TestNDJSONPreflightAndMidstreamFailure(t *testing.T) {
	db, resolve := fixture(t)
	if _, err := db.Exec(`INSERT INTO orders VALUES (1,'west',4,1,'{}'),(2,'west',5,1,'not JSON')`); err != nil {
		t.Fatal(err)
	}
	actions := allActions()
	actions[repoinput.FindMany] = reporouter.ActionOptions{}
	handler := register(t, reporouter.Options{Resolve: resolve, Exposures: []reporouter.Exposure{{Name: "orders", Actions: actions, Policy: unrestricted()}}})
	post := func(body string) *httptest.ResponseRecorder {
		return send(handler, "POST", "orders/findMany", body, map[string]string{"Accept": "application/json, Application/X-NDJSON; charset=utf-8"})
	}
	w := post(`{"limit":1}`)
	if w.Code != 200 || !w.Flushed || w.Header().Get("Content-Type") != "application/x-ndjson; charset=utf-8" || w.Header().Get("Vary") != "Accept" || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("unexpected stream headers: %d %v", w.Code, w.Header())
	}
	if got, want := w.Body.String(), "{\"type\":\"record\",\"data\":{\"amount\":4,\"id\":1,\"payload\":{},\"rev\":1,\"tenant\":\"west\"}}\n{\"type\":\"end\"}\n"; got != want {
		t.Fatalf("unexpected frames: %s", got)
	}
	if w := post(`{"limit":0}`); w.Body.String() != "{\"type\":\"end\"}\n" {
		t.Fatalf("empty stream: %s", w.Body.String())
	}
	refusal(t, post(`{"filter":{"unknown":1}}`), 400, "FIELD_NOT_FOUND")
	refusal(t, post(`{"filter":{"id":2}}`), 500, "INTERNAL_ERROR")
	w = post(`{}`)
	frames := strings.Split(strings.TrimSuffix(w.Body.String(), "\n"), "\n")
	if w.Code != 200 || len(frames) != 2 || !strings.Contains(frames[0], `"type":"record"`) || !strings.Contains(frames[1], `"type":"error"`) || !strings.Contains(frames[1], `"reason":"INTERNAL_ERROR"`) {
		t.Fatalf("unexpected midstream response: %d %s", w.Code, w.Body.String())
	}
}

func TestPolicyScopesAndConstraints(t *testing.T) {
	db, resolve := fixture(t)
	_, err := db.Exec(`INSERT INTO orders VALUES (1,'west',4,1,NULL),(2,'east',5,1,NULL);
INSERT INTO lines VALUES (10,1,'visible','active'),(11,1,'hidden','inactive');`)
	if err != nil {
		t.Fatal(err)
	}
	scope := repoinput.Object{"tenant": "west"}
	policy := reporouter.Policy{
		Read: &reporouter.ReadRule{Scope: scope, Fields: []string{"id", "amount"}, Relations: map[string]*reporouter.ReadRule{
			"lines": {Scope: repoinput.Object{"state": "active"}, Fields: []string{"label"}},
		}},
		Create: &reporouter.WriteRule{Scope: scope, Defaults: repoinput.Object{"tenant": "west"}, Shape: reporouter.WriteShape{Fields: []string{"id", "amount"}}},
		Update: &reporouter.WriteRule{Scope: scope, Shape: reporouter.WriteShape{Fields: []string{"amount", "tenant"}}},
	}
	options := reporouter.Options{Resolve: resolve, Exposures: []reporouter.Exposure{{Name: "orders", Actions: allActions(), Policy: &policy}}}
	options.Wrap = func(target reporouter.Target, next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			patch := reporouter.Policy{}
			switch r.Header.Get("Scope") {
			case "narrow":
				patch.Read = &reporouter.ReadRule{Scope: repoinput.Object{"amount": 9}}
			case "mismatch":
				target := target
				target.Connection = "other"
				next.ServeHTTP(w, r.WithContext(reporouter.WithConstraint(r.Context(), reporouter.Constraint{Target: target, Policy: patch})))
				return
			default:
				next.ServeHTTP(w, r)
				return
			}
			next.ServeHTTP(w, r.WithContext(reporouter.WithConstraint(r.Context(), reporouter.Constraint{Target: target, Policy: patch})))
		})
	}
	handler := register(t, options)
	// Static policies and action maps are detached at registration.
	scope["tenant"] = "east"
	policy.Read.Fields[0] = "tenant"
	post := func(action, body string) *httptest.ResponseRecorder {
		return send(handler, "POST", "orders/"+action, body, nil)
	}
	result(t, post("findMany", `{}`), `[{"id":1,"amount":4}]`)
	result(t, post("findMany", `{"select":{"kind":"select","version":1,"root":{"kind":"selection","includes":[{"kind":"include","relation":"lines","select":{"kind":"selection"}}]}}}`), `[{"id":1,"amount":4,"lines":[{"label":"visible"}]}]`)
	result(t, post("exists", `{"filter":{"kind":"filter","version":1,"root":{"kind":"group","logic":"and","items":[{"kind":"relation","path":["lines"],"quantifier":"some","filter":{"kind":"group","logic":"and","items":[{"kind":"condition","path":["label"],"operator":"$eq","value":"hidden"}]}}]}}}`), `false`)
	refusal(t, post("count", `{"filter":{"tenant":"west"}}`), 403, "FIELD_READ_FORBIDDEN")
	refusal(t, post("updateOne", `{"filter":{"id":2},"values":{"amount":6}}`), 404, "RECORD_NOT_FOUND")
	refusal(t, post("updateOne", `{"filter":{"id":1},"values":{"tenant":"east"}}`), 403, "SCOPE_VIOLATION")
	result(t, post("findOne", `{"filter":{"id":1}}`), `{"id":1,"amount":4}`)
	refusal(t, post("createOne", `{"values":{"id":3,"tenant":"east","amount":9}}`), 403, "FIELD_WRITE_FORBIDDEN")
	result(t, post("createOne", `{"values":{"id":3,"amount":9}}`), `{"record":{"id":3,"amount":9},"version":1,"createdTargets":[]}`)
	refusal(t, post("deleteOne", `{"filter":{"id":1}}`), 403, "WRITE_FORBIDDEN")
	result(t, send(handler, "POST", "orders/findMany", `{}`, map[string]string{"Scope": "narrow"}), `[{"id":3,"amount":9}]`)
	refusal(t, send(handler, "POST", "orders/count", `{}`, map[string]string{"Scope": "mismatch"}), 403, "AUTHORIZATION_TARGET_MISMATCH")
}

func TestRelationMutationPolicyAndCreatedTargets(t *testing.T) {
	db, resolve := fixture(t)
	policy := unrestricted()
	lineScope := repoinput.Object{"state": "active"}
	policy.Create = &reporouter.WriteRule{Shape: reporouter.WriteShape{
		Fields: []string{"id", "tenant", "amount"},
		Relations: map[string]reporouter.RelationWriteRule{"lines": {
			Scope: lineScope, Operations: map[string]reporouter.RelationWriteOperation{
				"create": {Create: &reporouter.WriteShape{Fields: []string{"id", "label", "state"}}},
			},
		}},
	}}
	policy.Update = &reporouter.WriteRule{Shape: reporouter.WriteShape{
		Relations: map[string]reporouter.RelationWriteRule{"lines": {
			Scope: lineScope, Operations: map[string]reporouter.RelationWriteOperation{
				"update": {Update: &reporouter.WriteShape{Fields: []string{"label", "state"}}},
			},
		}},
	}}
	handler := register(t, reporouter.Options{Resolve: resolve, Exposures: []reporouter.Exposure{{Name: "orders", Actions: allActions(), Policy: policy}}})
	post := func(action, body string) *httptest.ResponseRecorder {
		return send(handler, "POST", "orders/"+action, body, nil)
	}
	refusal(t, post("createOne", `{"values":{"id":1,"tenant":"west","amount":4,"lines":{"create":{"id":10,"label":"one","state":"inactive"}}}}`), 403, "SCOPE_VIOLATION")
	result(t, post("count", `{}`), `0`)
	result(t, post("createOne", `{"values":{"id":1,"tenant":"west","amount":4,"lines":{"create":{"kind":"relationCreate","version":1,"clientKey":"line1","values":{"id":10,"label":"one","state":"active"}}}}}`), `{"record":{"id":1,"tenant":"west","amount":4,"rev":1,"payload":null},"createdTargets":[{"clientKey":"line1","collection":"lines","unique":{"kind":"unique","fields":["id"],"values":{"id":10}}}],"version":1}`)
	refusal(t, post("updateOne", `{"filter":{"id":1},"values":{"lines":{"update":{"filter":{"id":10},"values":{"state":"inactive"}}}}}`), 403, "SCOPE_VIOLATION")
	refusal(t, post("updateOne", `{"filter":{"id":1},"values":{"lines":{"update":{"filter":{"id":10},"values":{"orderId":2}}}}}`), 403, "FIELD_WRITE_FORBIDDEN")
	refusal(t, post("updateOne", `{"filter":{"id":1},"values":{"lines":{"delete":{"filter":{"id":10}}}}}`), 403, "RELATION_WRITE_FORBIDDEN")
	var state string
	if err := db.QueryRow(`SELECT state FROM lines WHERE id=10`).Scan(&state); err != nil || state != "active" {
		t.Fatalf("relation write escaped policy: %q, %v", state, err)
	}
}

func TestRegisterValidatesBeforeMounting(t *testing.T) {
	_, resolve := fixture(t)
	mux := http.NewServeMux()
	exposures := []reporouter.Exposure{{Name: "orders", Actions: allActions(), Policy: unrestricted()}, {Name: "missingPolicy", Collection: "orders", Actions: allActions()}}
	if err := reporouter.Register(mux, reporouter.Options{Resolve: resolve, Exposures: exposures}); err == nil {
		t.Fatal("accepted an exposure without a policy")
	}
	refusal(t, send(apierror.ServeMux(mux), "POST", "orders/count", `{}`, nil), 404, "ROUTE_NOT_FOUND")
}

func TestRepositoryAuditRecordsLocatorWithoutBody(t *testing.T) {
	_, resolve := fixture(t)
	var events []audit.Event
	service := audit.New(nil)
	t.Cleanup(service.Close)
	if err := service.RegisterDriver(audit.Driver{Name: "test", CreateTransport: func(map[string]any, audit.TransportContext) (audit.Receiver, error) {
		return audit.ReceiverFunc(func(_ context.Context, event audit.Event) error {
			events = append(events, event)
			return nil
		}), nil
	}}); err != nil {
		t.Fatal(err)
	}
	if err := service.Start(audit.Config{AutoDetect: true, CaptureBody: new(true), Transports: map[string]audit.Destination{"test": {Driver: "test"}}}, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	handler := service.Middleware(register(t, reporouter.Options{Resolve: resolve, Exposures: []reporouter.Exposure{
		{Name: "sales", Collection: "orders", Actions: allActions(), Policy: unrestricted()},
	}}), audit.RequestOptions{})
	for _, input := range []struct{ path, body string }{
		{"sales/createOne", `{"values":{"id":11,"tenant":"private","amount":1}}`},
		{"sales/count", `{}`},
	} {
		response := send(handler, "POST", input.path, input.body, nil)
		if response.Code != http.StatusOK {
			t.Fatalf("%s: %s", input.path, response.Body.String())
		}
	}
	if len(events) != 1 {
		t.Fatalf("got %d audit events, want one", len(events))
	}
	event := events[0]
	if event.Action != "sales:createOne" || event.Request != nil || event.Response != nil || len(event.Targets) != 1 {
		t.Fatalf("unexpected audit event: %+v", event)
	}
	target := event.Targets[0]
	if target.Collection != "orders" || audit.RecordKey(target.Key, "id") != json.Number("11") {
		t.Fatalf("incorrect locator: %+v", target)
	}
}

func TestPrincipalAndMutationReceipts(t *testing.T) {
	db, resolve := fixture(t)
	var observed []string
	handler := register(t, reporouter.Options{
		Wrap: func(_ reporouter.Target, next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ctx := reporouter.WithMutationObserver(r.Context(), func(locator json.RawMessage) {
					observed = append(observed, string(locator))
				})
				next.ServeHTTP(w, r.WithContext(ctx))
			})
		},
		Resolve: resolve, Principal: func(r *http.Request) (any, error) {
			if tenant := r.Header.Get("Tenant"); tenant != "" {
				return tenant, nil
			}
			return (*string)(nil), nil
		},
		Idempotency: &reporouter.Idempotency{Required: true, Principal: func(r *http.Request) (string, error) { return r.Header.Get("Principal"), nil }},
		Exposures: []reporouter.Exposure{{Name: "orders", Actions: allActions(), PolicyFor: func(_ context.Context, principal any) (reporouter.ResolvedPolicy, error) {
			policy := unrestricted()
			policy.Read.Scope = repoinput.Object{"tenant": principal}
			return reporouter.ResolvedPolicy{Policy: *policy}, nil
		}}},
	})
	key := fmt.Sprintf("%d.92d17fe8-342a-4129-84e8-2a97869d9c0c", time.Now().UnixMilli())
	body := `{"values":{"id":1,"tenant":"west","amount":9007199254740991}}`
	headers := map[string]string{"Tenant": "west", "Principal": "app:operator"}
	refusal(t, send(handler, "POST", "orders/count", `{}`, nil), 403, "PRINCIPAL_REQUIRED")
	refusal(t, send(handler, "POST", "orders/createOne", body, headers), 400, "OPERATION_KEY_REQUIRED")
	headers["Idempotency-Key"] = key
	first := send(handler, "POST", "orders/createOne", body, headers)
	second := send(handler, "POST", "orders/createOne", body, headers)
	if first.Code != 200 || second.Code != 200 || first.Body.String() != second.Body.String() || first.Header().Get("Idempotency-Replayed") != "false" || second.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatalf("unexpected receipt responses: %d %s; %d %s", first.Code, first.Body.String(), second.Code, second.Body.String())
	}
	refusal(t, send(handler, "POST", "orders/createOne", `{"values":{"id":99,"tenant":"west","amount":1}}`, headers), 409, "OPERATION_CONFLICT")
	headers["Tenant"] = "east"
	refusal(t, send(handler, "POST", "orders/createOne", body, headers), 403, "REPLAY_FORBIDDEN")
	headers["Tenant"] = "west"
	if _, err := db.Exec(`UPDATE orders SET tenant='east' WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	refusal(t, send(handler, "POST", "orders/createOne", body, headers), 403, "REPLAY_FORBIDDEN")
	if want := []string{`{"id":1}`, `{"id":1}`}; !reflect.DeepEqual(observed, want) {
		t.Fatalf("expected only the first write and authorized replay to expose their identity, got %v", observed)
	}
}
