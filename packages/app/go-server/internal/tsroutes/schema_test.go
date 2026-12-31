package tsroutes

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"nocobase.local/server/internal/moe"
)

func TestRecursiveRouteSchemas(t *testing.T) {
	entry := writeRouteFixture(t, `
import { defineServerPlugin } from '@nocobase/app-server/plugins';
import { apiValidator, dataResponse, defineApiRoutes, describeRoute, resolver } from '@nocobase/app-server/router';
import { Hono } from 'hono';
import { z } from 'zod';

const tree = z.object({
  label: z.string().describe('枝🌿'),
  get children() { return z.array(tree); },
});
const list = z.object({
  size: z.number(),
  get next() { return z.optional(list); },
});
const named = z.json().meta({ ref: 'Payload', description: 'Shared JSON' });
const collision = z.object({
  first: z.string().meta({ ref: 'Shared' }),
  second: z.number().meta({ ref: 'Shared', description: 'Inline number' }),
});
export default defineServerPlugin({ baseDir: import.meta.dirname, packageName: '@test/recursive', routes: [defineApiRoutes(() => {
  const router = new Hono();
  for (const [path, schema] of Object.entries({
    tree, nested: z.object({ list, tree }), reordered: z.object({ tree, list }),
    json: z.json(), named: named.describe('Use-specific description'), collision,
    shapes: z.object({ date: z.date(), strict: z.strictObject({ code: z.string() }) }),
  })) {
    router.get('/' + path, describeRoute({ responses: { 200: dataResponse(schema) } }), c => c.json({}));
  }
  router.post('/recursive-input', describeRoute({ responses: { 200: dataResponse(resolver(z.json())) } }),
    apiValidator('json', z.json()), c => c.json(c.req.valid('json')));
  return router;
})] });
`)
	staged := filepath.Join(t.TempDir(), "staged.js")
	if err := Package(entry, staged); err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{entry, staged} {
		t.Run(filepath.Base(source), func(t *testing.T) {
			prepared, err := Prepare(t.Context(), Options{Entry: source, Compiler: moe.Compiler{}})
			if err != nil {
				t.Fatal(err)
			}
			checkRecursiveRouteSchemas(t, prepared.OpenAPI())
		})
	}
}

func checkRecursiveRouteSchemas(t *testing.T, doc Contribution) {
	t.Helper()
	const prefix = "#/components/schemas/"
	type schema struct {
		Ref         string            `json:"$ref"`
		Description string            `json:"description"`
		Type        string            `json:"type"`
		Format      string            `json:"format"`
		Properties  map[string]schema `json:"properties"`
		Items       *schema           `json:"items"`
		Additional  json.RawMessage   `json:"additionalProperties"`
	}
	type media struct {
		Content map[string]struct {
			Schema schema `json:"schema"`
		} `json:"content"`
	}
	decode := func(data json.RawMessage, dest any) {
		t.Helper()
		if err := json.Unmarshal(data, dest); err != nil {
			t.Fatalf("decode OpenAPI fragment %q: %v", data, err)
		}
	}
	response := func(path string) schema {
		t.Helper()
		var operation struct {
			Responses map[string]media `json:"responses"`
		}
		decode(doc.Paths["/api/"+path]["get"], &operation)
		return operation.Responses["200"].Content["application/json"].Schema.Properties["data"]
	}
	component := func(ref string) schema {
		t.Helper()
		if !strings.HasPrefix(ref, prefix) {
			t.Fatalf("expected component reference, got %q", ref)
		}
		var value schema
		decode(doc.Schemas[strings.TrimPrefix(ref, prefix)], &value)
		return value
	}

	tree := response("tree")
	treeDefinition := component(tree.Ref)
	children := treeDefinition.Properties["children"]
	if children.Items == nil || children.Items.Ref != tree.Ref || treeDefinition.Additional != nil {
		t.Fatalf("anonymous root lost its recursive child or closed its output: %+v", treeDefinition)
	}
	treeRaw := doc.Schemas[strings.TrimPrefix(tree.Ref, prefix)]
	canonical := bytes.ReplaceAll(treeRaw, []byte(tree.Ref), []byte("#"))
	hash := sha256.Sum256(canonical)
	if want := fmt.Sprintf("%sRecursive%x", prefix, hash[:4]); tree.Ref != want {
		t.Fatalf("anonymous root reference = %q, want %q", tree.Ref, want)
	}
	nested, reordered := response("nested"), response("reordered")
	list := nested.Properties["list"]
	if nested.Properties["tree"].Ref != tree.Ref || reordered.Properties["tree"].Ref != tree.Ref ||
		list.Ref == tree.Ref || reordered.Properties["list"].Ref != list.Ref || component(list.Ref).Properties["next"].Ref != list.Ref {
		t.Fatalf("generated definitions did not keep stable, resolvable names: %+v / %+v", nested, reordered)
	}
	if got := response("json").Ref; got != prefix+"JsonValue" {
		t.Fatalf("JSON value reference = %q", got)
	}
	var input struct {
		RequestBody media `json:"requestBody"`
	}
	decode(doc.Paths["/api/recursive-input"]["post"], &input)
	if got := input.RequestBody.Content["application/json"].Schema.Ref; got != prefix+"JsonValue" {
		t.Fatalf("JSON input reference = %q", got)
	}
	named := response("named")
	if named.Ref != prefix+"Payload" || named.Description != "Use-specific description" || component(named.Ref).Description != "Shared JSON" {
		t.Fatalf("named alias lost its metadata: %+v, component %s", named, doc.Schemas["Payload"])
	}
	if raw := doc.Schemas["Payload"]; !bytes.Contains(raw, []byte(`"$ref":"`+named.Ref+`"`)) || !bytes.Contains(raw, []byte(`"anyOf"`)) {
		t.Fatalf("named alias did not inherit the recursive definition: %s", raw)
	}
	collision := response("collision")
	if first, second := collision.Properties["first"], collision.Properties["second"]; first.Ref != prefix+"Shared" ||
		component(first.Ref).Type != "string" || second.Ref != "" || second.Type != "number" || second.Description != "Inline number" {
		t.Fatalf("second metadata claim shadowed the shared component: %+v", collision)
	}
	shapes := response("shapes")
	if date, strict := shapes.Properties["date"], shapes.Properties["strict"]; date.Type != "string" || date.Format != "date-time" || string(strict.Additional) != "false" {
		t.Fatalf("date or strict object lost its output constraints: %+v", shapes)
	}
	for name, raw := range doc.Schemas {
		if strings.HasPrefix(name, "__schema") || bytes.Contains(raw, []byte(`"$ref":"#/$defs/`)) || bytes.Contains(raw, []byte(`"$ref":"#"`)) {
			t.Fatalf("local reference leaked into component %s: %s", name, raw)
		}
	}
}
