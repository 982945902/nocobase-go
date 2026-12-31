package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"nocobase.local/server/internal/backup"
	"nocobase.local/server/internal/foundation"
	"nocobase.local/server/internal/serverplugins"
)

func TestDeploymentCommands(t *testing.T) {
	ctx := t.Context()
	root, workspace := t.TempDir(), t.TempDir()
	const name = "@nocobase/app-plugin-cli-example"
	plugin, err := filepath.Abs("../../examples/app-plugin-cli-example")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "dist")
	link := filepath.Join(workspace, "node_modules", name)
	for _, path := range []string{dir, filepath.Dir(link)} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(plugin, link); err != nil {
		t.Fatal(err)
	}
	catalog := func(entries string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, foundation.CatalogFilename), []byte(`{"plugins":[`+entries+`]}`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const registration = `{"packageName":"` + name + `","cli":true}`
	catalog(registration + `,{"packageName":"@nocobase/app-plugin-agents","cli":true},{"packageName":"@nocobase/app-plugin-approvals","cli":true},{"packageName":"@nocobase/app-plugin-demo-mode","cli":true}`)
	if err := serverplugins.Package(ctx, workspace, dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", "")
	var stdout, stderr bytes.Buffer
	run := func(want int, args ...string) {
		t.Helper()
		stdout.Reset()
		stderr.Reset()
		code, err := applicationCommand(ctx, root, args, &stdout, &stderr)
		if err != nil || code != want {
			t.Fatalf("%s returned %d, want %d: %v %s", args[0], code, want, err, stderr.String())
		}
	}
	run(0, "cli-example", "greet", "Case", "--loud", "--json")
	var result struct {
		OK      bool
		Command string
		Result  struct{ Message, Target string }
	}
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil || !result.OK || result.Command != "cli-example greet" || result.Result.Message != "HELLO, CASE!" || result.Result.Target != "Case" || stderr.Len() != 0 {
		t.Fatalf("unexpected command result %q %v", stdout.String(), err)
	}
	metadata := `{"catalog":{"topics":[{"name":"cli-example","source":"plugin","package":"` + name + `"}],"commands":[{"id":"info","source":"builtin"},{"id":"cli-example greet","source":"plugin","package":"` + name + `"}]}}`
	if err := os.WriteFile(filepath.Join(dir, "runtime", "management.json"), []byte(metadata), 0600); err != nil {
		t.Fatal(err)
	}
	run(0, "commands", "--json")
	if !strings.Contains(stdout.String(), `"id":"cli-example greet"`) {
		t.Fatal("registered command missing from catalog")
	}
	t.Setenv("NOCOBASE_SKIP_CLI_BUILD", "")
	run(0, "agents", "build-cli", "--json")
	if !strings.Contains(stdout.String(), `"skippedReason":"no-manifest"`) {
		t.Fatalf("unexpected build result: %s", stdout.String())
	}
	run(2, "agents", "build-cli", "--out")
	run(0, "agents", "runner-token", "--help")
	if !strings.Contains(stdout.String(), "--owner") {
		t.Fatal("runner registration help is unavailable")
	}
	run(2, "approvals", "check", "--offline", "--json")
	if !strings.Contains(stdout.String(), `"INVALID_USAGE"`) {
		t.Fatal("offline check accepted a missing directory")
	}
	run(0, "demo-mode", "data", "clear", "--dry-run", "--json")
	var preview struct {
		Status string
		Result struct {
			Operation string
			DryRun    bool
		}
	}
	if err := json.Unmarshal(stdout.Bytes(), &preview); err != nil || preview.Status != "success-noop" || preview.Result.Operation != "clear" || !preview.Result.DryRun {
		t.Fatalf("unexpected demo data plan %q %v", stdout.String(), err)
	}
	run(2, "cli-example", "artifact", "build")
	catalog(registration + "," + registration)
	if _, err := serverplugins.ResolveCommand(ctx, dir, []string{"cli-example", "greet"}); err == nil || !strings.Contains(err.Error(), "duplicate CLI command") {
		t.Fatalf("conflicting command accepted: %v", err)
	}
	catalog(`{"packageName":"` + name + `","cli":false}`)
	run(0, "commands", "--json")
	if strings.Contains(stdout.String(), "cli-example") || !strings.Contains(stdout.String(), `"id":"info"`) {
		t.Fatal("unexpected command catalog after revocation")
	}
	run(2, "cli-example", "greet", "Case")
	run(2, "approvals", "check", "--help")
	run(2, "demo-mode", "data", "status", "--dry-run")
	run(2, "agents", "build-cli", "--json")
	run(2, "agents", "runner-token", "--help")
	if stdout.Len() != 0 {
		t.Fatal("unregistered command executed")
	}
}

func TestDeploymentApplicationCommands(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	source := filepath.Join(t.TempDir(), "application")
	dist := filepath.Join(root, "dist")
	dependencies, err := filepath.Abs("../../examples/app-plugin-cli-example/node_modules")
	if err != nil {
		t.Fatal(err)
	}
	write := func(name, contents string) {
		t.Helper()
		path := filepath.Join(source, "cli", "commands", name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("orders/reports/index.ts", `
import { AppCommand } from '@nocobase/app-cli';
import { Args, Flags } from '@oclif/core';
import process from 'node:process';
import { label } from '../lib/label.js';
export default class Report extends AppCommand {
  static summary = 'Report an order.';
  static args = { id: Args.string({ required: true, description: 'Order identifier.' }) };
  static flags = { format: Flags.string({ char: 'f', options: ['short', 'full'], default: 'short' }) };
  async run() {
    const { args, flags } = await this.parse(Report);
    return { label: label(args.id), format: flags.format, processEnvIsolated: process.env.APP_COMMAND_TEST_MARKER === undefined };
  }
}`)
	write("orders/lib/label.ts", `export const label = (id: string) => 'Order ' + id;`)
	write("orders.ts", `
import { AppCommand } from '@nocobase/app-cli';
export default class Orders extends AppCommand {
  static summary = 'List orders.';
  async run() { return { orders: [] }; }
}`)
	write("private.ts", `
import { AppCommand } from '@nocobase/app-cli';
export default class Private extends AppCommand {
  static hidden = true;
  async run() { return { hidden: true }; }
}`)
	for _, ignored := range []string{"_helpers/bad.ts", ".cache/bad.ts", "_missing.ts", "types.d.ts", "wrong.js"} {
		write(ignored, "this is intentionally invalid syntax!")
	}
	if err := os.Symlink(dependencies, filepath.Join(source, "node_modules")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(source, "cli", "commands", "orders.ts"), filepath.Join(source, "cli", "commands", "linked.ts")); err != nil {
		t.Fatal(err)
	}
	if err := serverplugins.PackageApplicationCommands(ctx, source, dist, ".ts"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(source, source+"-unavailable"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", "")
	t.Setenv("NOCOBASE_CONTENT_TYPE", "")
	t.Setenv("APP_COMMAND_TEST_MARKER", "host environment")
	registered, err := serverplugins.RegisteredCommands(ctx, dist)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"app:orders", "app:orders:reports:index", "app:private"} {
		if registered[id].Owner != serverplugins.ApplicationCLI {
			t.Errorf("application command %q was not registered", id)
		}
	}
	if len(registered) != 3 {
		t.Fatalf("unexpected registrations: %v", registered)
	}
	metadata := `{"catalog":{"topics":[{"name":"app","source":"app"}],"commands":[{"id":"app orders reports index","source":"app"},{"id":"app missing","source":"app"},{"id":"app orders","source":"plugin","package":"@local/unrelated"}]}}`
	if err := os.WriteFile(filepath.Join(dist, "runtime", "management.json"), []byte(metadata), 0600); err != nil {
		t.Fatal(err)
	}
	catalog, _, err := deploymentCommands(ctx, dist, false)
	if err != nil || len(catalog.Topics) != 1 || len(catalog.Commands) != 1 || !strings.Contains(string(catalog.Commands[0]), "app orders reports index") {
		t.Fatalf("application command ownership: %v %v", catalog, err)
	}

	for _, tc := range []struct {
		name, output, errorOutput string
		args                      []string
		code                      int
	}{
		{name: "topic", args: []string{"app", "--help"}, output: "app orders reports index  Report an order."},
		{name: "nested topic", args: []string{"app", "orders", "reports", "--help"}, output: "nocobase app orders reports COMMAND"},
		{name: "command help", args: []string{"app", "orders", "reports", "index", "-h"}, output: "Order identifier."},
		{name: "longest path", args: []string{"app", "orders", "reports", "index", "A17", "-f", "full", "--json"}, output: `"format": "full"`},
		{name: "colon path", args: []string{"app:orders:reports:index", "A17", "--json"}, output: `"label": "Order A17"`},
		{name: "flag delimiter", args: []string{"app", "orders", "reports", "index", "--json", "--", "--help"}, output: `"label": "Order --help"`},
		{name: "parent command", args: []string{"app", "orders", "--json"}, output: `"orders": []`},
		{name: "hidden command", args: []string{"app", "private", "--json"}, output: `"hidden": true`},
		{name: "invalid flag", args: []string{"app", "orders", "reports", "index", "A17", "--format", "other", "--json"}, code: 2, output: `"code": "INVALID_USAGE"`},
		{name: "missing argument", args: []string{"app", "orders", "reports", "index"}, code: 2, errorOutput: "Missing required argument <id>"},
		{name: "unknown command", args: []string{"app", "missing", "--json"}, code: 2, output: `"message": "Command \"app missing\" not found."`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code, err := applicationCommand(ctx, root, tc.args, &stdout, &stderr)
			if err != nil || code != tc.code || !strings.Contains(stdout.String(), tc.output) || !strings.Contains(stderr.String(), tc.errorOutput) {
				t.Fatalf("exit %d, error %v, stdout %q, stderr %q", code, err, &stdout, &stderr)
			}
			if tc.errorOutput == "" && stderr.Len() != 0 {
				t.Fatalf("unexpected stderr %q", &stderr)
			}
			if slices.Contains(tc.args, "--json") && !json.Valid(stdout.Bytes()) {
				t.Fatalf("expected one JSON document, got %q", &stdout)
			}
			if tc.name == "topic" && strings.Contains(stdout.String(), "app private") {
				t.Fatalf("hidden command shown in help: %q", &stdout)
			}
			if tc.name == "longest path" && !strings.Contains(stdout.String(), `"processEnvIsolated": true`) {
				t.Fatalf("command can read the host environment: %q", &stdout)
			}
		})
	}

	var stdout, stderr bytes.Buffer
	code, err := applicationCommand(ctx, t.TempDir(), []string{"app", "missing", "--json"}, &stdout, &stderr)
	if code != 2 || err != nil || !json.Valid(stdout.Bytes()) || !strings.Contains(stdout.String(), `"code":"INVALID_USAGE"`) || stderr.Len() != 0 {
		t.Fatalf("missing application bundle: exit %d, error %v, stdout %q, stderr %q", code, err, &stdout, &stderr)
	}
}

func TestPackageApplicationCommandValidation(t *testing.T) {
	root, deployed := t.TempDir(), t.TempDir()
	dist := filepath.Join(deployed, "dist")
	ctx := t.Context()
	if err := serverplugins.PackageApplicationCommands(ctx, root, dist, ".js"); err != nil {
		t.Fatal(err)
	}
	dependencies, err := filepath.Abs("../../examples/app-plugin-cli-example/node_modules")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dependencies, filepath.Join(root, "node_modules")); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "cli", "commands")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(dir, "bad.js")
	if err := os.WriteFile(bad, []byte(`export const named = 1;`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := serverplugins.PackageApplicationCommands(ctx, root, dist, ".js"); err == nil || !strings.Contains(err.Error(), "cli/commands/bad.js must default-export an oclif Command class") {
		t.Fatalf("invalid built command accepted: %v", err)
	}
	if err := os.WriteFile(bad, []byte(`import { Command } from '@oclif/core';
export default class Built extends Command { async run() { this.log('built command'); } }`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := serverplugins.PackageApplicationCommands(ctx, root, dist, ".js"); err != nil {
		t.Fatal(err)
	}
	registered, err := serverplugins.RegisteredCommands(ctx, dist)
	if err != nil || registered["app:bad"].Owner != serverplugins.ApplicationCLI {
		t.Fatalf("built command registration = %v, %v", registered, err)
	}
	var stdout, stderr bytes.Buffer
	t.Setenv("PATH", "")
	t.Setenv("NOCOBASE_CONTENT_TYPE", "")
	code, err := applicationCommand(ctx, deployed, []string{"app", "bad"}, &stdout, &stderr)
	if code != 0 || err != nil || stdout.String() != "built command\n" || stderr.Len() != 0 {
		t.Fatalf("built command: exit %d, error %v, stdout %q, stderr %q", code, err, &stdout, &stderr)
	}
}

func TestDeploymentTSCommandAppLifecyclePostgres(t *testing.T) {
	host, user := os.Getenv("NB_DATABASE_TEST_PG_HOST"), os.Getenv("NB_DATABASE_TEST_PG_USERNAME")
	if host == "" || user == "" {
		t.Skip("requires a private PostgreSQL cluster with CREATE DATABASE permission")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	admin, err := sql.Open("pgx", "host="+host+" user="+user+" dbname=postgres sslmode=disable")
	if err != nil {
		t.Fatal("open PostgreSQL maintenance connection")
	}
	defer admin.Close()
	name := "nb_tscli_" + strings.ToLower(rand.Text())
	if _, err := admin.ExecContext(ctx, "CREATE DATABASE "+name+" TEMPLATE template0"); err != nil {
		t.Fatal("create isolated PostgreSQL database")
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(cleanup, "DROP DATABASE "+name); err != nil {
			t.Error("drop isolated PostgreSQL database")
		}
	}()
	target, err := sql.Open("pgx", "host="+host+" user="+user+" dbname="+name+" sslmode=disable")
	if err != nil {
		t.Fatal("open isolated PostgreSQL connection")
	}
	defer target.Close()
	root, workspace := t.TempDir(), t.TempDir()
	const owner = "@nocobase/app-plugin-lifecycle"
	plugin := filepath.Join(workspace, "node_modules", owner)
	dist := filepath.Join(root, "dist")
	storage := filepath.Join(root, "storage")
	write := func(path string, data []byte) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(dist, "package.json"), []byte(`{"nocobase":{"buildTarget":{"platform":"linux"}}}`))
	write(filepath.Join(dist, foundation.CatalogFilename), []byte(`{"packageManager":"pnpm","plugins":[{"packageName":"`+owner+`","cli":true}]}`))
	write(filepath.Join(dist, "client", "index.html"), []byte("<html><head></head><body></body></html>"))
	for asset, source := range map[string]string{

		"agents-access.ts": "../../plugins/app-plugin-agents/shared/access.ts",
	} {
		data, err := os.ReadFile(source)
		if err != nil {
			t.Fatal(err)
		}
		write(filepath.Join(dist, "runtime", asset), data)
	}
	write(filepath.Join(plugin, "package.json"), []byte(`{"name":"`+owner+`","exports":{"./cli":"./entry.ts"}}`))
	dependencies, err := filepath.Abs("../../examples/app-plugin-cli-example/node_modules")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dependencies, filepath.Join(plugin, "node_modules")); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(plugin, "entry.ts"), []byte(`
import { AppCommand, CommandError, defineCliPlugin } from '@nocobase/app-cli';
import { Flags } from '@oclif/core';
import process from 'node:process';
class Check extends AppCommand {
  static flags = { start: Flags.boolean(), fail: Flags.boolean(), abandon: Flags.boolean() };
  async run() {
    const { flags } = await this.parse(Check);
    return this.withApp(async ({ app, env }) => {
      if (flags.start) await Promise.all([app.start(), app.start()]);
      else app.registerProviders();
      if (flags.fail) throw new CommandError('fixture callback failed', { code: 'FIXTURE_FAILED' });
      if (flags.abandon) await new Promise(() => {});
      return {
        credentialsHidden: app.config.get('auth.secret') === undefined &&
          app.config.get('database.connections') === undefined &&
          env.AUTH_SECRET === undefined && process.env.AUTH_SECRET === undefined,
      };
    });
  }
}
export default defineCliPlugin({ packageName: '`+owner+`', topic: 'lifecycle', commands: { check: Check } });`))
	if err := serverplugins.Package(ctx, workspace, dist); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	for key, value := range map[string]string{
		"APP_STORAGE_DIR": storage, "APP_SERVER_HOST": "127.0.0.1", "APP_SERVER_PORT": port,
		"DB_DIALECT": "postgres", "DB_DATABASE": name, "DB_HOST": host, "DB_USERNAME": user,
		"DB_PORT": "5432", "DB_SSL": "false", "NODE_ENV": "test",
		"INITIAL_ADMIN_PASSWORD": rand.Text(), "AUTH_SECRET": rand.Text() + rand.Text(),
	} {
		t.Setenv(key, value)
	}
	assertInstalled := func(want bool) {
		t.Helper()
		var installed bool
		if err := target.QueryRowContext(ctx, "SELECT to_regclass('public.__nocobase_migrations') IS NOT NULL").Scan(&installed); err != nil || installed != want {
			t.Fatalf("PostgreSQL installation state = %v, want %v (query succeeded: %v)", installed, want, err == nil)
		}
	}
	assertClosed := func() {
		t.Helper()
		check, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		defer cancel()
		release, err := backup.EnterStoppedApplication(check, storage)
		if err != nil {
			t.Fatal("application retained its running storage lock")
		}
		if err := release(); err != nil {
			t.Fatal(err)
		}
	}
	run := func(wantCode int, wantOutput string, flags ...string) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		code, err := pluginCommand(ctx, root, append([]string{"lifecycle", "check", "--json"}, flags...), &stdout, &stderr)
		var envelope struct{ Warnings []string }
		parseErr := json.Unmarshal(stdout.Bytes(), &envelope)
		if err != nil || code != wantCode || stderr.Len() != 0 || parseErr != nil || len(envelope.Warnings) != 0 || !strings.Contains(stdout.String(), wantOutput) {
			t.Fatalf("lifecycle %v: exit %d, error %v, stdout %q, stderr %q", flags, code, err, &stdout, &stderr)
		}
	}
	run(0, `"credentialsHidden": true`)
	assertInstalled(false)
	run(0, `"credentialsHidden": true`, "--start")
	assertInstalled(true)
	assertClosed()
	run(1, `"code": "FIXTURE_FAILED"`, "--start", "--fail")
	assertClosed()
	var stdout, stderr bytes.Buffer
	code, err := pluginCommand(ctx, root, []string{"lifecycle", "check", "--start", "--abandon"}, &stdout, &stderr)
	if code != 1 || err == nil || !strings.Contains(err.Error(), "CLI command did not settle") {
		t.Fatalf("unsettled lifecycle command: exit %d, error %v", code, err)
	}
	assertClosed()
	if err := os.Remove(filepath.Join(dist, "runtime", "agents-access.ts")); err != nil {
		t.Fatal(err)
	}
	run(1, "could not start the deployment application", "--start")
	assertClosed()
}
