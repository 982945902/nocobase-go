package apidocs

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

const emptyCheckCatalog = `{"commands":[]}`

func TestCheckOperationMetadata(t *testing.T) {
	body := []byte(`{"openapi":"3.1.0","info":{"title":"Projects"},"security":[{"runToken":[]}],"paths":{
		"/api/z-plugin":{"post":{"operationId":"duplicate"}},
		"/api/projects/{id}":{
			"get":{"operationId":"  ","summary":" ","tags":[],"x-agent-read-opt-out":" "},
			"post":{"operationId":"duplicate","summary":"Save project","tags":["Projects"],"security":[{"runToken":[]}]},
			"put":{"operationId":"replace","summary":"Replace project","tags":["Projects"],"security":[{"runToken":[]}],"x-cli":{"identities":["person","run"],"requiresAny":["projects/save"]}},
			"patch":{"operationId":"edit","summary":"Edit project","tags":["Projects"],"security":[{"runToken":[]}],"x-cli":{"identities":["person"]}}
		},
		"/api/read":{"get":{"operationId":"read","summary":"Read","tags":["Projects"],"x-agent-read-opt-out":"Browser only"}},
		"/api/override":{"get":{"operationId":"override","tags":["Projects"]}},
		"/api/reference":{"get":{"operationId":"cliGetReference","summary":"Read reference","tags":["Projects"],"security":[{"runToken":[]}]}},
		"/api/manifest":{"get":{"operationId":"cliGetManifest","summary":"Read manifest","tags":["Projects"],"security":[{"runToken":[]}]}}
	}}`)
	owned := map[string]bool{
		"GET /api/projects/{id}": true, "POST /api/projects/{id}": true,
		"PUT /api/projects/{id}": true, "PATCH /api/projects/{id}": true,
		"GET /api/read": true, "GET /api/override": false,
		"GET /api/reference": true, "GET /api/manifest": true,
	}
	problems, err := Check(body, []byte(emptyCheckCatalog), false, owned)
	assertCheckMessages(t, problems, err, []string{
		"GET /api/projects/{id}: must declare runToken or an explicit agent read opt-out.",
		"GET /api/projects/{id}: is documented without tags, summary, operationId.",
		"POST /api/projects/{id}: accepts a run token but declares no business action.",
		"POST /api/projects/{id}: operationId duplicate is already used by POST /api/z-plugin.",
		"GET /api/override: is documented without summary.",
	})
	problems, err = Check(body, []byte(emptyCheckCatalog), false, map[string]bool{})
	assertCheckMessages(t, problems, err, []string{})
	problems, err = Check(body, []byte(emptyCheckCatalog), true, owned)
	assertCheckMessages(t, problems, err, []string{
		"GET /api/projects/{id}: must declare runToken or an explicit agent read opt-out.",
		"POST /api/z-plugin: is documented without tags, summary.",
		"GET /api/projects/{id}: is documented without tags, summary, operationId.",
		"POST /api/projects/{id}: accepts a run token but declares no business action.",
		"POST /api/projects/{id}: operationId duplicate is already used by POST /api/z-plugin.",
		"GET /api/override: is documented without summary.",
	})
}

func TestCheckWithInventory(t *testing.T) {
	body := []byte(`{"openapi":"3.1.0","info":{"title":"Example"},"paths":{
		"/api/own/{id}":{"get":{"operationId":"getOwnId","summary":"Get item","tags":["App"],"security":[{"runToken":[]}],"x-cli":{"action":"items/read"}}},
		"/api/plugin/generated":{"get":{"operationId":"getPluginGenerated","summary":"Get item","tags":["Plugin"]}},
		"/api/allowed":{"get":{"operationId":"allowed","summary":"Get item","tags":["App"]}},
		"/api/framework":{"post":{"operationId":"generatedByFramework","summary":"List items","tags":["Framework"]}},
		"/api/renamed":{"post":{"operationId":"pluginCreateItem","summary":"Create item","tags":["Plugin"]}}
	}}`)
	var inventory RouteInventory
	if err := json.Unmarshal([]byte(`{
		"routes":[
			{"method":"GET","path":"/api/raw/:id?","openApiPath":"/api/raw/{id}","declared":false},
			{"method":"POST","path":"/api/forwarded","openApiPath":"/api/forwarded","declared":false,"reason":"Declared outside the forwarded path /api/dispatch, which the dispatcher never forwards to this router."},
			{"method":"GET","path":"/api/plugin/private","openApiPath":"/api/plugin/private","declared":false},
			{"method":"GET","path":"/api/hidden/:name","openApiPath":"/api/hidden/{name}","declared":true,"hidden":true},
			{"method":"GET","path":"/api/own/:id","openApiPath":"/api/own/{id}","declared":true},
			{"method":"GET","path":"/api/plugin/generated","openApiPath":"/api/plugin/generated","declared":true,"operationId":" "},
			{"method":"GET","path":"/api/allowed","openApiPath":"/api/allowed","declared":true,"operationId":"allowed"},
			{"method":"POST","path":"/api/renamed","openApiPath":"/api/renamed","declared":true,"operationId":"createItem"}
		],
		"agentReads":[
			{"path":"/api/raw/:id?","declared":false},
			{"path":"/api/hidden/:name","declared":true,"optOut":" \ufeff "},
			{"path":"/api/own/:id","declared":true},
			{"path":"/api/allowed","declared":true,"runToken":true},
			{"path":"/api/hidden-opt-out","declared":true,"optOut":"Browser only"}
		]
	}`), &inventory); err != nil {
		t.Fatal(err)
	}
	owned := map[string]bool{
		"GET /api/raw/{id}": true, "POST /api/forwarded": false,
		"GET /api/hidden/{name}": true, "GET /api/own/{id}": true, "GET /api/allowed": true,
	}
	want := []string{
		"GET /api/raw/:id?: declares neither describeRoute({...}) nor describeRoute({ hide: true }).",
		"POST /api/forwarded: Declared outside the forwarded path /api/dispatch, which the dispatcher never forwards to this router.",
		"GET /api/hidden/:name: must declare runToken or an explicit agent read opt-out.",
		"GET /api/own/:id: must declare runToken or an explicit agent read opt-out.",
		"GET /api/own/{id}: is documented without operationId.",
	}
	problems, err := CheckWithInventory(body, []byte(emptyCheckCatalog), false, owned, &inventory)
	assertCheckMessages(t, problems, err, want)
	if !strings.Contains(problems[0].Fix, "Add describeRoute") || !strings.Contains(problems[1].Fix, "apiDocs.addApiRouter") {
		t.Fatalf("unexpected remedies: %+v", problems[:2])
	}
	problems, err = CheckWithInventory(body, []byte(emptyCheckCatalog), true, owned, &inventory)
	assertCheckMessages(t, problems, err, []string{
		want[0], want[1],
		"GET /api/plugin/private: declares neither describeRoute({...}) nor describeRoute({ hide: true }).",
		want[2], want[3], want[4],
		"GET /api/plugin/generated: is documented without operationId.",
	})
	problems, err = CheckWithInventory(body, []byte(emptyCheckCatalog), false, owned, nil)
	assertCheckMessages(t, problems, err, []string{
		"GET /api/allowed: must declare runToken or an explicit agent read opt-out.",
	})
}

func TestCheckCLIGroups(t *testing.T) {
	body := []byte(`{"openapi":"3.1.0","info":{"title":"Shop"},"paths":{
		"/api/orders/{id}/cancel":{"post":{"operationId":"cancel","summary":"Cancel order","tags":["Shop"],"x-cli":{"command":"order cancel"}}},
		"/api/orders/{id}":{"get":{"operationId":"get","summary":"Get order","tags":["Shop"],"x-cli":{"command":" -- !! "}}},
		"/api/orders/findMany":{"post":{"operationId":"repo","summary":"List records","tags":["Shop"],"x-cli":{"command":"repository list"}}},
		"/api/catalog":{"get":{"operationId":"catalog","summary":"List catalog","tags":["Shop"]}},
		"/api/hidden":{"get":{"operationId":"hidden","summary":"List hidden","tags":["Shop"],"x-cli":false}}
	}}`)
	cli := []byte(`{"commands":[{"id":"order:cancel","operationId":"cancel"},{"id":"shop:orders:get","operationId":"get"},{"id":"repository:list","operationId":"repo"},{"id":"shop:catalog:list","operationId":"catalog"},{"id":"order:get","operationId":"another"}]}`)
	problems, err := Check(body, cli, false, map[string]bool{"GET /api/orders/{id}": false})
	assertCheckMessages(t, problems, err, []string{
		"GET /api/orders/{id}: the other Shop routes name their CLI commands under `order`, but this one names none, so the CLI and MCP derive `shop orders get` from the tag and list it as a separate `shop` group.",
	})
	for _, want := range []string{"command: 'order get'", "`order get` is already another route's command", "...cliRoute(false)"} {
		if !strings.Contains(problems[0].Fix, want) {
			t.Errorf("fix %q lacks %q", problems[0].Fix, want)
		}
	}
}

func TestCheckSchemaScope(t *testing.T) {
	body := []byte(`{"openapi":"3.1.0","info":{"title":"Projects"},"paths":{
		"/api/projects/{id}":{
			"parameters":[{"$ref":"#/components/parameters/Id"}],
			"get":{"operationId":"get","summary":"Get project","tags":["Projects"],"security":[{"runToken":[]}],"x-cli":{"action":"projects/read"},"responses":{"200":{"$ref":"#/components/schemas/__schema1"},"201":{"$ref":"other.json#/External"}}},
			"post":{"operationId":"post","summary":"Create project","tags":["Projects"],"responses":{"201":{"$ref":"#/components/schemas/MissingSibling"}}}
		}
	},"components":{"parameters":{"Id":{"$ref":"#/components/parameters/MissingParam"}},"schemas":{
		"__schema1":{"allOf":[{"$ref":"#/components/schemas/a~1b~0c"},{"$ref":"#/components/schemas/__schema1/allOf/0"},{"$ref":"#/components/schemas/AllowedNull"}]},
		"a/b~c":{"$ref":"#/components/schemas/__schema1"},
		"AllowedNull":null,
		"__schema2":{"properties":{"a/b~c":{"$ref":"#"}}}
	}}}`)
	problems, err := Check(body, []byte(emptyCheckCatalog), false, map[string]bool{"GET /api/projects/{id}": true})
	assertCheckMessages(t, problems, err, []string{
		"schema: #/components/parameters/Id refers to #/components/parameters/MissingParam, which does not exist in the document.",
		"schema: components/schemas/__schema1 is a name generated by the schema converter, not a declared one.",
		"schema: components/schemas/a/b~c is not a valid OpenAPI component name.",
	})
	problems, err = Check(body, []byte(emptyCheckCatalog), true, map[string]bool{})
	assertCheckMessages(t, problems, err, []string{
		"schema: components/schemas/__schema1 is a name generated by the schema converter, not a declared one.",
		"schema: components/schemas/a/b~c is not a valid OpenAPI component name.",
		"schema: components/schemas/__schema2 is a name generated by the schema converter, not a declared one.",
		"schema: #/paths/~1api~1projects~1{id}/post/responses/201 refers to #/components/schemas/MissingSibling, which does not exist in the document.",
		"schema: #/components/parameters/Id refers to #/components/parameters/MissingParam, which does not exist in the document.",
		"schema: #/components/schemas/__schema2/properties/a~1b~0c refers to #, which does not exist in the document.",
	})
	problems, err = Check(body, []byte(emptyCheckCatalog), false)
	assertCheckMessages(t, problems, err, []string{
		"schema: #/components/parameters/Id refers to #/components/parameters/MissingParam, which does not exist in the document.",
		"schema: components/schemas/__schema1 is a name generated by the schema converter, not a declared one.",
		"schema: components/schemas/a/b~c is not a valid OpenAPI component name.",
		"schema: #/paths/~1api~1projects~1{id}/post/responses/201 refers to #/components/schemas/MissingSibling, which does not exist in the document.",
	})
}

func TestCheckDecodeErrors(t *testing.T) {
	valid := `{"openapi":"3.1.0","info":{"title":"Shop"}}`
	for _, test := range []struct{ name, body, cli, want string }{
		{"malformed document", `{"openapi":`, emptyCheckCatalog, "decode OpenAPI document"},
		{"trailing document", valid + ` {}`, emptyCheckCatalog, "unexpected trailing JSON"},
		{"unsupported version", `{"openapi":"2.0"}`, emptyCheckCatalog, "expected an OpenAPI 3 document"},
		{"malformed manifest", valid, `{"commands":true}`, "decode agents CLI catalog"},
		{"missing commands", valid, `{}`, "missing its commands array"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := Check([]byte(test.body), []byte(test.cli), false)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want %q", err, test.want)
			}
		})
	}
}

func assertCheckMessages(t *testing.T, problems []Problem, err error, want []string) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	messages := make([]string, 0, len(problems))
	for _, problem := range problems {
		if problem.Fix == "" {
			t.Errorf("empty fix for %q", problem.Message)
		}
		messages = append(messages, problem.Message)
	}
	if !reflect.DeepEqual(messages, want) {
		t.Fatalf("messages = %q\n    want = %q", messages, want)
	}
}
