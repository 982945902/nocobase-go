package tscli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestOriginalCLIExample(t *testing.T) {
	const root = "../../../../examples/app-plugin-cli-example"
	const owner = "@nocobase/app-plugin-cli-example"
	if _, err := os.Stat(filepath.Join(root, "node_modules", "@nocobase", "app-cli", "package.json")); os.IsNotExist(err) {
		t.Skip("install workspace dependencies to package the original CLI example")
	}
	filename := filepath.Join(t.TempDir(), "cli.js")
	if err := Package(t.Context(), root, owner, filename); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", "")
	topic, commands, err := Commands(t.Context(), filename)
	if err != nil || topic != "cli-example" || !slices.Equal(commands, []string{"greet"}) {
		t.Fatalf("commands = %q %v, %v", topic, commands, err)
	}

	for _, tc := range []struct {
		name   string
		args   []string
		code   int
		stdout string
		stderr string
	}{
		{name: "text", args: []string{"greet", "world"}, stdout: "Hello, world.\n"},
		{name: "boolean", args: []string{"greet", "world", "--loud"}, stdout: "HELLO, WORLD!\n"},
		{name: "json", args: []string{"greet", "world", "--loud", "--json"}, stdout: `"message": "HELLO, WORLD!"`},
		{name: "command help", args: []string{"greet", "--help"}, stdout: "Who to greet."},
		{name: "topic help", args: []string{"--help"}, stdout: "cli-example greet"},
		{name: "missing argument", args: []string{"greet"}, code: 2, stderr: "Missing required argument <target>"},
		{name: "extra argument", args: []string{"greet", "world", "extra"}, code: 2, stderr: "Too many arguments"},
		{name: "unknown flag", args: []string{"greet", "world", "--unknown"}, code: 2, stderr: "Unknown flag --unknown"},
		{name: "malformed flag json", args: []string{"greet", "world", "--loud=no", "--json"}, code: 2, stdout: `"code": "INVALID_USAGE"`},
		{name: "dev command", args: []string{"artifact", "build"}, code: 2, stderr: "not found"},
		{name: "dev command json", args: []string{"artifact", "build", "--json"}, code: 2, stdout: `"code": "INVALID_USAGE"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code, err := Run(t.Context(), filename, append([]string{topic}, tc.args...), &stdout, &stderr)
			if err != nil || code != tc.code {
				t.Fatalf("run = %d, %v; stdout %q; stderr %q", code, err, stdout.String(), stderr.String())
			}
			checkOutput(t, "stdout", stdout.String(), tc.stdout)
			checkOutput(t, "stderr", stderr.String(), tc.stderr)
			if slices.Contains(tc.args, "--json") && !json.Valid(stdout.Bytes()) {
				t.Fatalf("expected exactly one JSON document, got %q", stdout.String())
			}
		})
	}
}

func TestPackagedCommandStringFlagsAndFilesystem(t *testing.T) {
	const owner = "@nocobase/app-plugin-adapter-test"
	dependencies, err := filepath.Abs("../../../../examples/app-plugin-cli-example/node_modules")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dependencies, "@nocobase", "app-cli", "package.json")); os.IsNotExist(err) {
		t.Skip("install workspace dependencies to package the CLI fixture")
	}
	root := t.TempDir()
	if err := os.Symlink(dependencies, filepath.Join(root, "node_modules")); err != nil {
		t.Fatal(err)
	}
	manifest := `{"name":"` + owner + `","exports":{"./cli":{"import":"./entry.ts"}}}`
	if err := os.WriteFile(filepath.Join(root, "package.json"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	const source = `
import { AppCommand, CommandError, appPath, defineCliPlugin } from '@nocobase/app-cli';
import { appContextOf } from './node_modules/@nocobase/app-cli/src/context.ts';
import { Flags } from '@oclif/core';
import process from 'node:process';
class Show extends AppCommand {
  static flags = { text: Flags.string({ char: 't', required: true }), stat: Flags.boolean() };
  async run() {
    const { flags } = await this.parse(Show);
    if (flags.stat) {
      const { stat } = await import('node:fs/promises');
      await stat(flags.text);
    }
    return { text: flags.text };
  }
}
const counter = Object.freeze({ name: 'fixture.counter' });
class Scoped extends AppCommand {
  static flags = {
    config: appPath({ default: 'config.yml' }),
    fail: Flags.boolean(), cancel: Flags.boolean(), start: Flags.boolean(),
  };
  async run() {
    const { flags } = await this.parse(Scoped);
    const read = () => this.withApp(async ({ app, env }) => {
      app.registerProviders();
      if (flags.start) await app.start();
      const before = app.container.resolveIfCreated(counter);
      const service = app.container.resolve(counter);
      const incremented = service.increment(2);
      if (flags.cancel) service.cancel();
      if (flags.fail) throw new CommandError('fixture failed', { code: 'FIXTURE_FAILED' });
      return {
        root: this.rootDir, parsedPath: flags.config, configPath: app.configurationFile,
        storage: app.paths.storage('sample'), name: app.appName, base: app.publicBasePath,
        title: app.config.get('client.app.title'),
        secret: app.config.get('auth.secret') ?? null,
        connection: app.config.get('database.connections') ?? null,
        token: env.CLIFIXTURE_TOKEN ?? null,
        processToken: process.env.CLIFIXTURE_TOKEN ?? null,
        sameService: service === app.container.resolveIfCreated(counter),
        resolveIsLazy: before === undefined,
        unknownService: app.container.has({ name: 'database' }),
        configIsReadonly: Object.isFrozen(app.config.raw().client.app),
        serviceMethods: Object.keys(service),
        incremented,
      };
    });
    return { first: await read(), second: await read() };
  }
}
class LoadOnly extends AppCommand {
  async run() {
    const runtime = await appContextOf(this).loadRuntime({ prepareDatabaseDrivers: false });
    try {
      return {
        configPath: runtime.scope.configPath,
        name: runtime.routing.name,
        appCreated: runtime.app !== undefined,
      };
    } finally {
      await runtime.scope.destroy();
    }
  }
}
export default defineCliPlugin({
  packageName: '@nocobase/app-plugin-adapter-test',
  extendsTopic: 'target',
  commands: { 'query:show': Show, scoped: Scoped, 'load-only': LoadOnly },
  devCommands: { 'dev-only': Show },
  buildHooks: { beforeBuild: [{ command: ['touch', 'build-hook-ran'] }] },
});`
	entry := filepath.Join(root, "entry.ts")
	if err := os.WriteFile(entry, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	bundle := filepath.Join(root, "cli.js")
	if err := Package(t.Context(), entry, owner, bundle); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", "")
	topic, commands, err := Commands(t.Context(), bundle)
	if err != nil || topic != "target" || !slices.Equal(commands, []string{"load-only", "query:show", "scoped"}) {
		t.Fatalf("commands = %q %v, %v", topic, commands, err)
	}
	var stdout, stderr bytes.Buffer
	code, err := Run(t.Context(), bundle, []string{topic, "query", "show", "-t", "hello world", "--json"}, &stdout, &stderr)
	if err != nil || code != 0 || stderr.Len() != 0 || !json.Valid(stdout.Bytes()) || !strings.Contains(stdout.String(), `"text": "hello world"`) {
		t.Fatalf("string flag: exit %d, error %v, stdout %q, stderr %q", code, err, &stdout, &stderr)
	}
	stdout.Reset()
	code, err = RunWithRoot(t.Context(), root, bundle, []string{topic, "query", "show", "--stat", "--text", entry, "--json"}, &stdout, &stderr)
	if err != nil || code != 1 || stderr.Len() != 0 || !json.Valid(stdout.Bytes()) || !strings.Contains(stdout.String(), "cannot use stat") {
		t.Fatalf("filesystem access: exit %d, error %v, stdout %q, stderr %q", code, err, &stdout, &stderr)
	}

	deployment := t.TempDir()
	configPath := filepath.Join(deployment, "config.yml")
	if err := os.WriteFile(configPath, []byte("client:\n  app:\n    title: Fixture UI\nauth:\n  secret: fixture-config-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("APP_CONFIG_FILE", "config.yml")
	t.Setenv("APP_STORAGE_DIR", "fixture-storage")
	t.Setenv("APP_BASE_PATH", "/nested/fixture")
	t.Setenv("CLIFIXTURE_TOKEN", "fixture-process-token")

	t.Run("startup requires the deployment capability", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code, err := RunWithRoot(t.Context(), deployment, bundle, []string{topic, "scoped", "--start", "--json"}, &stdout, &stderr)
		if err != nil || code != 1 || stderr.Len() != 0 || !strings.Contains(stdout.String(), "CLI application startup is not granted") {
			t.Fatalf("unexpected generic startup result: exit %d, error %v, stdout %q, stderr %q", code, err, &stdout, &stderr)
		}
	})

	t.Run("load without app", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code, err := RunWithRoot(t.Context(), deployment, bundle, []string{topic, "load-only", "--json"}, &stdout, &stderr)
		var envelope struct {
			Result struct {
				ConfigPath string
				Name       string
				AppCreated *bool
			}
		}
		if parseErr := json.Unmarshal(stdout.Bytes(), &envelope); err != nil || code != 0 || parseErr != nil || stderr.Len() != 0 {
			t.Fatalf("load runtime: exit %d, error %v, JSON error %v, stdout %q, stderr %q", code, err, parseErr, &stdout, &stderr)
		}
		result := envelope.Result
		if result.ConfigPath != configPath || result.Name != "fixture" || result.AppCreated == nil || *result.AppCreated {
			t.Fatalf("load runtime result: %q", &stdout)
		}
	})

	for _, tc := range []struct {
		name      string
		flag      string
		code      int
		closeFail bool
	}{
		{name: "isolated success"},
		{name: "cleanup warnings", closeFail: true},
		{name: "callback error", flag: "--fail", code: 1},
		{name: "interruption", flag: "--cancel", code: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var created, closed int
			services := map[string]ServiceFactory{
				"fixture.counter": func(context.Context) (Service, error) {
					created++
					value := 0
					return Service{
						Methods: map[string]func(context.Context, json.RawMessage) (any, error){
							"increment": func(_ context.Context, args json.RawMessage) (any, error) {
								var delta [1]int
								if err := json.Unmarshal(args, &delta); err != nil {
									return nil, err
								}
								value += delta[0]
								return value, nil
							},
							"cancel": func(ctx context.Context, _ json.RawMessage) (any, error) {
								cancel()
								<-ctx.Done()
								return nil, ctx.Err()
							},
						},
						Close: func(ctx context.Context) error {
							closed++
							if tc.closeFail {
								return errors.New("fixture cleanup detail")
							}
							return ctx.Err()
						},
					}, nil
				},
			}
			args := []string{topic, "scoped", "--json"}
			parsedPath := configPath
			if tc.closeFail {
				args = append(args, "--config", "alternate.yml")
				parsedPath = filepath.Join(deployment, "alternate.yml")
			}
			if tc.flag != "" {
				args = append(args, tc.flag)
			}
			var stdout, stderr bytes.Buffer
			code, err := RunWithHost(ctx, deployment, bundle, args, &stdout, &stderr, services)
			if tc.flag == "--cancel" {
				if code != tc.code || !errors.Is(err, context.Canceled) || created != 1 || closed != 1 || stdout.Len() != 0 {
					t.Fatalf("interrupted scope: exit %d, error %v, created %d, closed %d, stdout %q", code, err, created, closed, &stdout)
				}
				return
			}
			if err != nil || code != tc.code || stderr.Len() != 0 || !json.Valid(stdout.Bytes()) {
				t.Fatalf("scoped command: exit %d, error %v, stdout %q, stderr %q", code, err, &stdout, &stderr)
			}
			if tc.flag == "--fail" {
				if created != 1 || closed != 1 || !strings.Contains(stdout.String(), `"code": "FIXTURE_FAILED"`) {
					t.Fatalf("failed scope: created %d, closed %d, output %q", created, closed, &stdout)
				}
				return
			}
			if created != 2 || closed != 2 {
				t.Fatalf("scopes: created %d, closed %d", created, closed)
			}
			var envelope struct {
				Result   map[string]map[string]any
				Warnings []string
			}
			if err := json.Unmarshal(stdout.Bytes(), &envelope); err != nil || len(envelope.Result) != 2 {
				t.Fatalf("scoped result: %v, output %q", err, &stdout)
			}
			if tc.closeFail && !slices.Equal(envelope.Warnings, []string{
				"Application cleanup failed: could not close CLI application service",
				"Application cleanup failed: could not close CLI application service",
			}) {
				t.Fatalf("cleanup warnings = %v", envelope.Warnings)
			}
			for _, run := range envelope.Result {
				for key, expected := range map[string]any{
					"root": deployment, "parsedPath": parsedPath, "configPath": configPath,
					"storage": filepath.Join(deployment, "fixture-storage", "sample"),
					"name": "fixture", "base": "/nested/fixture", "title": "Fixture UI",
					"secret": nil, "connection": nil, "token": nil, "processToken": nil, "sameService": true,
					"resolveIsLazy": true, "unknownService": false, "configIsReadonly": true, "incremented": float64(2),
				} {
					if actual, ok := run[key]; !ok || actual != expected {
						t.Errorf("%s = %v, expected %v", key, actual, expected)
					}
				}
				if methods, ok := run["serviceMethods"].([]any); !ok || !slices.Equal(methods, []any{"cancel", "increment"}) {
					t.Errorf("service methods = %v", run["serviceMethods"])
				}
			}
		})
	}
}

func checkOutput(t *testing.T, stream, value, expected string) {
	t.Helper()
	if (expected == "" && value != "") || !strings.Contains(value, expected) {
		t.Errorf("%s = %q, expected %q", stream, value, expected)
	}
}
