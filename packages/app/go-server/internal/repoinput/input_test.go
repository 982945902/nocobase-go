package repoinput

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func testCollection() *Collection {
	children := &Collection{Name: "tasks", Primary: []string{"id"}, Fields: map[string]Field{
		"id": {Type: "integer"}, "score": {Type: "decimal"}, "title": {Type: "string"},
	}}
	return &Collection{Name: "projects", Primary: []string{"id"}, OptimisticLock: true, Fields: map[string]Field{
		"id": {Type: "bigInt"}, "name": {Type: "string"}, "active": {Type: "boolean"}, "kind": {Type: "string"},
		"rating": {Type: "decimal", Nullable: true}, "json": {Type: "json"}, "created": {Type: "datetimeTz"},
		"tasks":   {Relation: &Relation{Target: children, Many: true}},
		"manager": {Relation: &Relation{Target: children, Required: true}},
	}}
}

func decode(t *testing.T, action Action, body string, collection *Collection, context Object) (Request, error) {
	t.Helper()
	return DecodeRequest(action, "Application/JSON; charset=UTF-8", strings.NewReader(body), 0, collection, context)
}

func TestStandardRepositoryActions(t *testing.T) {
	const aggregate = `"aggregate":{"kind":"aggregate","version":1,"items":[{"kind":"count","alias":"total"}]}`
	const sortedByID = `"sort":{"kind":"sort","version":1,"items":[{"kind":"field","path":["id"],"direction":"desc"}]}`
	cases := map[Action]string{
		FindMany: `{"filter":{"active":false},` + sortedByID + `,"cursor":{"id":"9007199254740995"},"direction":"backward","distinct":["id"]}`,
		FindOne:  `{"filter":{"id":"9007199254740995"},"select":{"kind":"select","version":1,"root":{"kind":"selection","fields":[]}}}`,
		Count:    `{}`, Exists: `{"filter":{"kind":"filter"}}`,
		Aggregate: `{` + aggregate + `}`, GroupBy: `{"by":["name"],` + aggregate + `,"having":{"total":2}}`,
		CreateOne: `{"values":{}}`, UpdateOne: `{"filter":{"id":"9007199254740995"},"values":{"rating":{"increment":"9007199254740995.123"}},"ifVersion":"2"}`,
		DeleteOne: `{"filter":{"id":"9007199254740995"}}`,
	}
	for action, body := range cases {
		t.Run(string(action), func(t *testing.T) {
			input, err := decode(t, action, body, testCollection(), nil)
			if err != nil {
				t.Fatal(err)
			}
			switch action {
			case FindMany:
				item := object(object(input.Filter["root"])["items"].([]any)[0])
				if input.Limit == nil || *input.Limit != 100 || input.Cursor["id"] != "9007199254740995" || item["operator"] != "$isFalsy" || input.Direction != "backward" || !reflect.DeepEqual(input.Distinct, []string{"id"}) {
					t.Fatalf("invalid read contract: %+v", input)
				}
			case FindOne:
				if fields := object(input.Select["root"])["fields"].([]any); len(fields) != 0 {
					t.Fatalf("explicit empty projection lost: %v", fields)
				}
			case Count:
				if input.Filter != nil {
					t.Fatal("an omitted filter acquired a condition")
				}
			case Exists:
				item := object(object(input.Filter["root"])["items"].([]any)[0])
				if item["value"] != "filter" {
					t.Fatalf("AST marker field lost: %+v", item)
				}
			case GroupBy:
				item := object(object(input.Having["root"])["items"].([]any)[0])
				if item["value"] != json.Number("2") || !reflect.DeepEqual(object(sortItems(input.Sort)[0])["path"], []string{"name"}) {
					t.Fatalf("invalid grouped result contract: %+v", input)
				}
			case UpdateOne:
				if !input.HasVersion || input.IfVersion != "2" || input.Mutation.Atomic["rating"].Value != "9007199254740995.123" {
					t.Fatalf("invalid mutation contract: %+v", input)
				}
			}
		})
	}
}

func TestHTTPEnvelopeErrorPrecedence(t *testing.T) {
	cases := []struct {
		action                             Action
		contentType, body, reason, message string
		http                               int
	}{
		{FindMany, "text/plain", `{`, "UNSUPPORTED_MEDIA_TYPE", "Repository requests require application/json.", 415},
		{FindMany, "application/json", `{} {}`, "INVALID_JSON", "Request body must contain valid JSON.", 400},
		{FindMany, "application/json", `[1,]`, "INVALID_JSON", "Request body must contain valid JSON.", 400},
		{FindMany, "application/json", `[]`, "INVALID_REPOSITORY_INPUT", "Request body must be an object.", 400},
		{Count, "application/json", `{"z":null,"a":null,"filter":null}`, "UNSUPPORTED_REPOSITORY_OPTION", "Unsupported Repository option: z.", 400},
		{Count, "application/json", `{"cursor":{},"idempotencyKey":null}`, "UNSUPPORTED_REPOSITORY_OPTION", "idempotencyKey is not supported by this adapter.", 400},
		{Count, "application/json", `{"filter":null}`, "INVALID_REPOSITORY_INPUT", "filter must be an object.", 400},
		{UpdateOne, "application/json", `{}`, "INVALID_REPOSITORY_INPUT", "filter is required.", 400},
		{GroupBy, "application/json", `{"by":[""],"aggregate":{}}`, "INVALID_REPOSITORY_INPUT", "by must be a non-empty array of field names.", 400},
		{FindMany, "application/json", `{"limit":9007199254740992}`, "INVALID_PAGINATION", "limit must be an integer between 0 and 3.", 400},
		{FindMany, "application/json", `{"limit":null}`, "INVALID_PAGINATION", "limit must be an integer between 0 and 3.", 400},
	}
	for _, tc := range cases {
		t.Run(string(tc.action)+tc.body, func(t *testing.T) {
			_, err := Decode(tc.action, tc.contentType, strings.NewReader(tc.body), 3)
			var e *InputError
			if !errors.As(err, &e) {
				t.Fatalf("error = %v, want *InputError", err)
			}
			status, reason, domain, http := e.APIErrorFields()
			if status != "INVALID_ARGUMENT" || reason != tc.reason || domain != "app" || http != tc.http || e.Error() != tc.message {
				t.Fatalf("wrong error: %+v", e)
			}
		})
	}
	input, err := Decode(FindMany, "application/json", strings.NewReader(`{"limit":4,"limit":0}`), 3)
	if err != nil || input["limit"] != int64(0) {
		t.Fatalf("explicit limit zero or last duplicate value lost: %v, %v", input, err)
	}
}

func TestRepositoryValidationErrors(t *testing.T) {
	cases := []struct {
		action     Action
		body, code string
		path       []any
	}{
		{Count, `{"filter":{}}`, "INVALID_FILTER", []any{"filter"}},
		{Count, `{"filter":{"kind":"filter","version":2,"root":{}}}`, "INVALID_FILTER", nil},
		{Count, `{"filter":{"kind":"filter","version":1,"collection":"tasks","root":{"kind":"group","logic":"and","items":[]}}}`, "INVALID_FILTER", []any{"collection"}},
		{DeleteOne, `{"filter":{"kind":"filter","version":1,"root":{"kind":"group","logic":"and","items":[]}}}`, "INVALID_FILTER", []any{"filter"}},
		{FindOne, `{"filter":{"unknown":1}}`, "FIELD_NOT_FOUND", []any{"filter", "unknown"}},
		{FindOne, `{"filter":{"id":1},"select":{"kind":"select","version":1,"root":{"kind":"selection","fields":["id","id"]}}}`, "INVALID_SELECT", []any{"root", "fields", 1}},
		{FindMany, `{"offset":-1}`, "INVALID_PAGINATION", []any{"offset"}},
		{FindMany, `{"direction":"backward"}`, "INVALID_PAGINATION", []any{"direction"}},
		{FindMany, `{"cursor":{"id":1}}`, "INVALID_PAGINATION", []any{"sort"}},
		{FindMany, `{"cursor":{"id":1},"sort":{"kind":"sort","version":1,"items":[{"kind":"field","path":["rating"],"direction":"asc"}]}}`, "INVALID_PAGINATION", []any{"sort", 0}},
		{FindMany, `{"distinct":["id","id"]}`, "INVALID_DISTINCT", []any{"distinct", 1}},
		{FindMany, `{"sort":{"kind":"sort","version":1,"items":[{"kind":"aggregate","relation":["tasks"],"aggregate":"count","field":"id","direction":"asc"}]}}`, "INVALID_SORT", []any{"items", 0, "field"}},
		{Aggregate, `{"aggregate":{"kind":"aggregate","version":1,"items":[{"kind":"sum","alias":"total","field":"name"}]}}`, "FIELD_CAPABILITY_NOT_SUPPORTED", []any{"aggregate", "items", 0, "field"}},
		{GroupBy, `{"by":["id"],"aggregate":{"kind":"aggregate","version":1,"items":[{"kind":"count","alias":"id"}]}}`, "INVALID_GROUP_BY", []any{"aggregate", "items", 0, "alias"}},
		{UpdateOne, `{"filter":{"id":1},"values":{"rating":{"divide":"0.0"}}}`, "INVALID_MUTATION", []any{"values", "rating"}},
		{CreateOne, `{"values":{"manager":{"disconnect":true}}}`, "RELATION_ACTION_NOT_ALLOWED", []any{"values", "manager"}},
		{UpdateOne, `{"filter":{"id":1},"values":{"manager":{"disconnect":true}}}`, "RELATION_ACTION_NOT_ALLOWED", []any{"values", "manager", "disconnect"}},
		{UpdateOne, `{"filter":{"id":1},"values":{"tasks":{"delete":true}}}`, "INVALID_FILTER", []any{"values", "tasks", "delete", 0, "filter"}},
		{CreateOne, `{"values":{"tasks":{"connect":{"title":"not an identity"}}}}`, "INVALID_UNIQUE_SELECTOR", []any{"values", "tasks", "connect", 0, "by"}},
		{CreateOne, `{"values":{"created":"2025-02-29T01:00:00Z"}}`, "INVALID_MUTATION", []any{"values", "created"}},
	}
	for _, tc := range cases {
		t.Run(string(tc.action)+tc.body, func(t *testing.T) {
			_, err := decode(t, tc.action, tc.body, testCollection(), nil)
			var e *RepositoryError
			if !errors.As(err, &e) {
				t.Fatalf("error = %v, want *RepositoryError", err)
			}
			status, code, path, _ := e.RepositoryErrorFields()
			if status != "INVALID_ARGUMENT" || code != tc.code || !reflect.DeepEqual(path, tc.path) {
				t.Fatalf("got %s %s %v, want %s %v", status, code, path, tc.code, tc.path)
			}
		})
	}
}

func TestNestedRepositoryInputs(t *testing.T) {
	input, err := decode(t, FindMany, `{
		"filter":{"kind":"filter","version":1,"root":{"kind":"group","logic":"and","items":[
			{"kind":"condition","path":["manager","title"],"operator":"$eq","value":{"kind":"variable","path":"$user.title"}},
			{"kind":"condition","path":["json"],"operator":"$jsonHasEvery","jsonPath":["values",0],"value":[1,false]}
		]}},
		"select":{"kind":"select","version":1,"root":{"kind":"selection","includes":[{
			"kind":"include","relation":"tasks","select":{"kind":"selection"},"filter":{"title":"submitted"},"limit":2,
			"result":{"kind":"combine","branches":{"total":{"select":{"kind":"selection"},"filter":{"id":7},"result":{"kind":"count"}}}}
		}]}}
	}`, testCollection(), Object{"user": Object{"title": "staff"}})
	if err != nil {
		t.Fatal(err)
	}
	items := object(input.Filter["root"])["items"].([]any)
	relation := object(items[0])
	if relation["quantifier"] != "exists" || object(object(relation["filter"])["items"].([]any)[0])["value"] != "staff" {
		t.Fatalf("direct relation or variable lost: %v", relation)
	}
	include := object(object(input.Select["root"])["includes"].([]any)[0])
	branch := object(object(object(include["result"])["branches"])["total"])
	if branch["limit"] != int64(2) || len(object(object(branch["filter"])["root"])["items"].([]any)) != 2 {
		t.Fatalf("combine inheritance lost: %v", branch)
	}

	mutation, err := decode(t, UpdateOne, `{
		"filter":{"id":"9007199254740995"},"values":{
			"json":{"increment":"literal JSON data"},"created":"2024-02-29 01:00:00.4+02:00",
			"tasks":{"create":{"kind":"relationCreate","version":1,"clientKey":"new","values":{"id":1,"title":{"kind":"variable","path":"$user.title"}}},
				"upsert":{"filter":{"id":2},"create":{"id":2},"update":{"score":{"increment":"1.25"}}}}
		}
	}`, testCollection(), Object{"user": Object{"title": "staff"}})
	if err != nil {
		t.Fatal(err)
	}
	if mutation.Mutation.Values["created"] != "2024-02-28T23:00:00.400Z" || object(mutation.Mutation.Values["json"])["increment"] != "literal JSON data" {
		t.Fatalf("scalar values changed: %+v", mutation.Mutation.Values)
	}
	tasks := mutation.Mutation.Relations["tasks"]
	create, upsert := tasks.Operations["create"][0], tasks.Operations["upsert"][0]
	if tasks.Action != "patch" || create.ClientKey != "new" || create.Create.Values["title"] != "staff" || upsert.By["id"] != json.Number("2") || upsert.Update.Atomic["score"].Value != "1.25" {
		t.Fatalf("invalid relation mutation: %+v", tasks)
	}
}

func TestRelationThroughAndCombineDiagnostics(t *testing.T) {
	collection := testCollection()
	tasks := collection.Fields["tasks"].Relation
	tasks.Through = &Collection{Name: "projectTasks", Primary: []string{"id"}, Fields: map[string]Field{
		"id": {Type: "integer"}, "taskID": {Type: "integer"}, "label": {Type: "string"},
	}}
	tasks.ThroughKeys = []string{"taskID"}
	input, err := decode(t, CreateOne, `{"values":{"tasks":{"connect":{"where":{"id":7},"through":{"label":"owner"}}}}}`, collection, nil)
	if err != nil {
		t.Fatal(err)
	}
	target := input.Mutation.Relations["tasks"].Operations["connect"][0]
	if target.By["id"] != json.Number("7") || target.Through["label"] != "owner" {
		t.Fatalf("invalid through target: %+v", target)
	}
	_, err = decode(t, CreateOne, `{"values":{"tasks":{"connect":{"where":{"id":7},"through":{"taskID":8}}}}}`, collection, nil)
	var e *RepositoryError
	if !errors.As(err, &e) || e.Code != "INVALID_MUTATION" || e.Field != "taskID" || !reflect.DeepEqual(e.Path, []any{"values", "tasks", "connect", 0, "through", "taskID"}) {
		t.Fatalf("invalid through error: %#v", err)
	}
	_, err = decode(t, FindMany, `{"select":{"kind":"select","version":1,"root":{"kind":"selection","includes":[{"kind":"include","relation":"tasks","select":{"kind":"selection"},"result":{"kind":"combine","branches":{"broken":null}}}]}}}`, collection, nil)
	if !errors.As(err, &e) || e.Code != "INVALID_SELECT" || e.Collection != "projects" || e.Relation != "tasks" || !reflect.DeepEqual(e.Path, []any{"result", "branches", "broken"}) {
		t.Fatalf("invalid combine error: %#v", err)
	}
}

func TestErrorStatusesAndMissingVariable(t *testing.T) {
	_, err := decode(t, Count, `{"filter":{"kind":"filter","version":1,"root":{"kind":"group","logic":"and","items":[{"kind":"condition","path":["id"],"operator":"$eq","value":{"kind":"variable","path":"$private.id"}}]}}}`, testCollection(), nil)
	var e *RepositoryError
	if !errors.As(err, &e) {
		t.Fatalf("error = %v", err)
	}
	status, code, path, details := e.RepositoryErrorFields()
	if status != "INVALID_ARGUMENT" || code != "VARIABLE_NOT_FOUND" || !reflect.DeepEqual(path, []any{"root", "items", 0, "value"}) || details["variable"] != "$private.id" {
		t.Fatalf("wrong variable error: %+v", e)
	}
	for code, want := range map[string]string{"INVALID_POLICY": "INTERNAL", "VERSION_CONFLICT": "ABORTED", "WRITE_FORBIDDEN": "PERMISSION_DENIED", "RECORD_NOT_FOUND": "NOT_FOUND", "RELATION_TARGET_NOT_FOUND": "INVALID_ARGUMENT"} {
		if got := (&RepositoryError{Code: code}).Status(); got != want {
			t.Errorf("%s status = %s, want %s", code, got, want)
		}
	}
}
