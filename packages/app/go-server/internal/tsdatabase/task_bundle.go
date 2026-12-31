package tsdatabase

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/evanw/esbuild/pkg/api"
)

const (
	salesPackage   = "@nocobase/app-plugin-authorization-example"
	salesSeed      = "202609220002_sales_permissions"
	salesMigration = "202609220003_nullable_order_delivery_reference"
	taskExport     = "runDatabaseTask"
)

//go:embed task-runtime.js
var taskRuntime string

func bundleSalesTasks(root string, kinds []string) ([]byte, error) {
	var imports, dispatch strings.Builder
	include := func(kind string) bool { return len(kinds) == 0 || slices.Contains(kinds, kind) }
	if include("migrations") {
		imports.WriteString(`import migration from './database/migrations/` + salesMigration + `.ts';` + "\n")
		dispatch.WriteString(`case "down": return runDown(migration);` + "\n")
	}
	if include("seeds") {
		imports.WriteString(`import seed from './database/seeds/` + salesSeed + `.ts';` + "\n")
		dispatch.WriteString(`case "seed": return runSeed(seed);` + "\n")
	}
	modules := map[string]string{
		"nocobase-tsdatabase:task": taskRuntime,
		"@nocobase/db":             `export const defineSeed = (seed) => seed; export const defineMigration = (migration) => migration;`,
		"node:crypto":              `import { callHost } from 'nocobase-tsdatabase:task'; export const randomUUID = () => callHost('uuid', {});`,
		"better-auth/crypto":       `import { callHost } from 'nocobase-tsdatabase:task'; export const hashPassword = async (password) => callHost('hashPassword', { password });`,
	}
	return bundleTasks(root, imports.String()+`import { callHost, runSeed, runDown } from 'nocobase-tsdatabase:task';
async function dispatch(task) { switch (task) { `+dispatch.String()+`default: throw new Error('Unsupported database task'); } }
export async function run(task) {
  try { await dispatch(task); }
  catch (error) {
    callHost('finish', { error: error instanceof Error ? error.message : String(error) });
    return;
  }
  callHost('finish', {});
}`, modules, nil)
}

//go:embed workflow-runtime.js
var workflowRuntime string

func workflowPrefix(packageName string) string {
	switch packageName {
	case "@nocobase/app-plugin-lifecycle-example":
		return "lifecycleExample"
	case "@nocobase/app-plugin-office-flows-example":
		return "officeFlows"
	default:
		return ""
	}
}

const workflowCrypto = `import { callHost } from 'nocobase-tsdatabase:task';
export function createHash(algorithm) {
  if (algorithm !== 'sha256') throw new Error('Unsupported database task digest');
  let text = '';
  return {
    update(value) { if (typeof value !== 'string') throw new Error('Digest input must be text'); text += value; return this; },
    digest(encoding) { if (encoding !== 'hex') throw new Error('Unsupported digest encoding'); return callHost('sha256', { text }); },
  };
}`

func bundleWorkflowTasks(root string, kinds []string) ([]byte, error) {
	var source, tasks strings.Builder
	index := 0
	for _, kind := range []string{"migrations", "seeds"} {
		if len(kinds) > 0 && !slices.Contains(kinds, kind) {
			continue
		}
		entries, err := os.ReadDir(filepath.Join(root, "database", kind))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".ts") || strings.HasSuffix(entry.Name(), ".d.ts") {
				continue
			}
			fmt.Fprintf(&source, "import task%d from %q;\n", index, "./database/"+kind+"/"+entry.Name())
			fmt.Fprintf(&tasks, "task%d,", index)
			index++
		}
	}
	bundle, err := bundleTasks(root, source.String()+`import { callHost, runWorkflow } from 'nocobase-tsdatabase:task';
const tasks = new Map([`+tasks.String()+`].map(task => [task.name, task]));
export function run({ name, mode }) { return runWorkflow(tasks.get(name), mode); }
export function info(text) { callHost('info', { text }); }`, map[string]string{
		"nocobase-tsdatabase:task": workflowRuntime,
		"@nocobase/db":             `export const defineSeed = (seed) => seed; export const defineMigration = (migration) => migration;`,
		"node:crypto":              workflowCrypto,
	}, map[string]string{"console.info": "__nocobaseWorkflowInfo"})
	if err != nil {
		return nil, err
	}
	return append(bundle, "function __nocobaseWorkflowInfo(text) { return __nocobaseDatabaseTasks.info(text); }\n"...), nil
}

func bundleTasks(root, source string, modules, defines map[string]string) ([]byte, error) {
	return bundleTaskExport(root, source, modules, defines, taskExport, "__nocobaseDatabaseTasks")
}

func bundleTaskExport(root, source string, modules, defines map[string]string, export, global string) ([]byte, error) {
	result := api.Build(api.BuildOptions{
		AbsWorkingDir: root,
		Define:        defines,
		Stdin: &api.StdinOptions{
			Contents: source, Sourcefile: filepath.Join(root, "database", "runtime.js"), ResolveDir: root,
		},
		Bundle: true, Platform: api.PlatformBrowser, Format: api.FormatIIFE,
		GlobalName: global, Target: api.ES2022,
		MinifySyntax: true, MinifyWhitespace: true, MinifyIdentifiers: true,
		Plugins: []api.Plugin{{Name: "tsdatabase-tasks", Setup: func(build api.PluginBuild) {
			build.OnResolve(api.OnResolveOptions{Filter: `.*`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				if _, ok := modules[args.Path]; !ok {
					return api.OnResolveResult{}, nil
				}
				return api.OnResolveResult{Path: args.Path, Namespace: "tsdatabase-tasks"}, nil
			})
			build.OnLoad(api.OnLoadOptions{Filter: `.*`, Namespace: "tsdatabase-tasks"}, func(args api.OnLoadArgs) (api.OnLoadResult, error) {
				source := modules[args.Path]
				return api.OnLoadResult{Contents: &source, Loader: api.LoaderJS}, nil
			})
		}}},
	})
	if len(result.Errors) != 0 {
		return nil, fmt.Errorf("bundle plugin database tasks: %s", strings.Join(api.FormatMessages(result.Errors, api.FormatMessagesOptions{Kind: api.ErrorMessage}), ""))
	}
	return append(result.OutputFiles[0].Contents, "\nexport function "+export+"(task) { return "+global+".run(task); }\n"...), nil
}

func liveTaskInput(mode string) json.RawMessage {
	data, _ := json.Marshal(mode)
	return data
}
