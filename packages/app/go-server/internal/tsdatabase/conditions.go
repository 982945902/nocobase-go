package tsdatabase

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"nocobase.local/server/internal/collectioncli"
	"nocobase.local/server/internal/migration"
	"nocobase.local/server/internal/script"
)

const conditionExport = "runMigrationCondition"

func bundleConditions(root string, files map[string]string) ([]byte, error) {
	var source strings.Builder
	source.WriteString("const tasks = new Map();\n")
	for i, name := range slices.Sorted(maps.Keys(files)) {
		file := files[name]
		if !filepath.IsAbs(file) && (filepath.Dir(file) != "database/migrations" || filepath.Base(file) == "..") {
			return nil, fmt.Errorf("invalid conditional migration file %q", file)
		}
		fmt.Fprintf(&source, "import task%d from %q; tasks.set(%q,task%d);\n", i, file, name, i)
	}
	source.WriteString(`
function call(method, collection, index) {
  const reply = __nocobaseHost(method, {collection, index});
  if (reply.error !== undefined) throw new Error(reply.error);
  return reply.value ?? undefined;
}
async function dispatch({name, up}) {
  const migration = tasks.get(name);
  const builder = {
    async getCollection(collection) { return call('getCollection', collection); },
    async hasCollection(collection) { return call('getCollection', collection) !== undefined; },
  };
  if (up) builder.dropIndex = async (collection, index) => call('dropIndex', collection, index);
  const context = {builder, connection: {dialect: 'postgres'}};
  if (up) { await migration.up(context); return true; }
  const result = await migration.shouldRun(context);
  if (typeof result !== 'boolean') throw new Error('shouldRun must return a boolean');
  return result;
}
export function run(input) {
  const result = {};
  dispatch(input).then(value => result.value = value, error => result.error = String(error?.message ?? error));
  return result;
}`)
	return bundleTaskExport(root, source.String(), map[string]string{
		"@nocobase/db": `export const defineMigration = definition => definition;`,
	}, nil, conditionExport, "__nocobaseMigrationConditions")
}

func runCondition(ctx context.Context, conn migration.Conn, factory script.HostInstantiator, name, target string) (bool, error) {
	var schema string
	if err := conn.QueryRowContext(ctx, `SELECT pg_catalog.current_schema()`).Scan(&schema); err != nil {
		return false, err
	}
	host := func(ctx context.Context, method string, data json.RawMessage) (json.RawMessage, error) {
		var request struct{ Collection, Index string }
		if err := json.Unmarshal(data, &request); err != nil {
			return nil, err
		}
		switch method {
		case "getCollection":
		case "dropIndex":
			if target == "" || request.Collection != target || request.Index == "" {
				return nil, errors.New("index operation outside the captured migration")
			}
		default:
			return nil, fmt.Errorf("unsupported migration operation %q", method)
		}
		definition, err := collectioncli.PostgresDefinition(ctx, conn, schema, request.Collection)
		if err != nil {
			return nil, err
		}
		if method == "getCollection" {
			return json.Marshal(definition)
		}
		indexes, _ := definition["indexes"].([]map[string]any)
		for _, index := range indexes {
			if index["name"] == request.Index {
				_, err := conn.ExecContext(ctx, `DROP INDEX `+pgx.Identifier{schema, request.Index}.Sanitize())
				return json.RawMessage(`null`), err
			}
		}
		return nil, fmt.Errorf("index %q does not belong to collection %q", request.Index, target)
	}
	instance, err := factory.InstantiateWithHost(ctx, host)
	if err != nil {
		return false, err
	}
	defer instance.Close()
	input, err := json.Marshal(map[string]any{"name": name, "up": target != ""})
	if err != nil {
		return false, err
	}
	data, err := instance.Invoke(script.Maintenance(ctx), input)
	if err != nil {
		return false, err
	}
	var result struct {
		Value *bool
		Error *string
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return false, err
	}
	if result.Error != nil {
		return false, errors.New(*result.Error)
	}
	if result.Value == nil {
		return false, errors.New("migration callback did not settle")
	}
	return *result.Value, nil
}
