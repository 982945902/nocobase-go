package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"nocobase.local/server/internal/runner"
)

const usage = `Usage: agent-runner <command>

  register --server URL --token TOKEN [--name NAME] [--cli NAME=PATH] [--force]
  unregister --server URL | --app KEY
  config:set [--trusted] [--skills] [--checkout] [--local-repos] [--mounts] [--build-jobs]
             [--update-app KEY] [--slots NUMBER] [--name NAME] [--plugin TOOL=PATH]
  install
  update [--server URL | --app KEY]
  service install [--label LABEL] [--dry-run]
  service restart [--label LABEL]
  service uninstall [--label LABEL] [--dry-run]
  status [--json]
  start [--trusted]
  stop
  env:list [--server URL | --app KEY]
  env:set [--server URL | --app KEY] NAME [VALUE]
  env:unset [--server URL | --app KEY] NAME
  plugin-protocol
  version

Start runs in the foreground. Put the runner behind a service manager for unattended operation.
Use NOCOBASE_RUNNER_HOME and NOCOBASE_RUNNER_WORK_ROOT for separate state and workspace locations.
Trusted mode gives operator-installed plugins the privileges of the runner account.
`

const pluginHelp = `Plugin protocol 1 uses one JSON object per line on stdin and stdout.
Configure a local executable with config:set --plugin TOOL=/absolute/path. In settings.json,
plugins can also set args, version, models and passEnv (names of host variables to inherit).
The runner never takes executable paths or arguments from the application.

stdin:
  {"type":"start","version":1,"runId":"…","tool":"codex","prompt":{"system":"…","turn":"…","session":"fresh"},"inputs":[{"id":"…","text":"…"}]}
  {"type":"input","inputs":[{"id":"…","text":"…"}]}
A start may also include model, effort, policy, workDir, sessionScope, strictSession, readOnly, skillsDir and credentialFile.
The plugin starts in the primary working directory. Task files are shared across sessions and read-only runs.
To grant an existing directory, set apps.<app key>.directories in the local policy.json to {"runnerId":"<registered id>","paths":["/absolute/canonical/path"]}. Paths are exact, never cloned or cleaned. The next heartbeat advertises support, not paths.
The application CLI on PATH sets AGENT_RUN_CREDENTIALS for its own process. Credentials, mounts and temporary files are private to this run.
Enable application-provided skill files only for applications whose skills you trust.
When strictSession is set the plugin must resume prompt.resumeSessionId or report sessionUnavailable.
When outputBlocks is true, a text or thinking event may carry meta.output with a unique blockId and phase delta or end. Deltas are live previews. Send the complete content on end to save it. Omit content on end to discard the preview.
A resumed prompt may include recoveryContext. Report a confirmed session with a status event whose content is started and meta.sessionId names it. A sessionRecovery status clears the old id.
For toolQuota failures, send event.meta.quota.windows before the terminal message.
The plugin must enforce its own permissions and interpret the provided execution policy.

stdout:
  {"type":"event","event":{"type":"text","content":"…"}}
  {"type":"handled","inputIds":["…"]}
  {"type":"complete","summary":"…","sessionId":"…"}
  {"type":"fail","reason":"toolNetwork","summary":"…"}
Acknowledge an input after the tool has handled it. Send exactly one terminal message and exit.
If more input arrives during completion, a new process starts for the same run with only the new inputs and an empty prompt.turn. Resume the supplied session when present. Usage totals are per process.
Events may be text, thinking, toolUse, toolResult, permission, status, usage or error. Each line is limited to 256 KiB.
A usage event carries a cumulative meta.usage array. A complete or fail message may include a usage array that replaces the latest snapshot, not a delta. Each entry needs tool, inputTokens and outputTokens; model, cacheReadTokens, cacheWriteTokens and reasoningTokens are optional.
Report observed effort on status with the active tool and meta.execution containing effort (a name or null) and source.
meta.quota.windows reports up to 20 windows with scope (tool, model or provider), target, window, exhausted, resetsAt (UTC or null) and optional usedPercent. Set meta.quota.replacesUsage only for a full nonexhausted Codex account snapshot.
`

type assignments map[string]string

func (a assignments) String() string { return "" }
func (a assignments) Set(value string) error {
	key, path, ok := strings.Cut(value, "=")
	if !ok || key == "" || path == "" {
		return errors.New("expected NAME=PATH")
	}
	a[key] = path
	return nil
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr); errors.Is(err, runner.ErrRestart) {
		os.Exit(75)
	} else if err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "agent-runner:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out, errOut io.Writer) error {
	if len(args) == 0 || slices.Contains([]string{"help", "--help", "-h"}, args[0]) {
		_, err := io.WriteString(out, usage)
		return err
	}
	if args[0] == "version" || args[0] == "--version" {
		_, err := fmt.Fprintln(out, runner.Version)
		return err
	}
	if args[0] == "git-ssh" {
		return runner.GitSSH(ctx, args[1:], os.Stdin, out)
	}
	if len(args) >= 2 && (args[0] == "host-tool" || args[0] == "host-guard" || args[0] == "package-tool" && len(args) >= 3) {
		var err error
		if args[0] == "package-tool" {
			err = runner.PackageCommand(ctx, args[1], args[2], args[3:], os.Stdin, out, errOut)
		} else {
			err = runner.HostTool(ctx, args[0] == "host-tool", args[1], args[2:], os.Stdin, out, errOut)
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() > 0 {
			os.Exit(exit.ExitCode())
		}
		return err
	}
	if args[0] == "git-credential" && len(args) == 2 {
		return runner.GitCredentialHelper(ctx, args[1], os.Stdin, out)
	}
	if args[0] == "plugin-protocol" {
		_, err := io.WriteString(out, pluginHelp)
		return err
	}
	store, err := runner.DefaultStore()
	if err != nil {
		return err
	}
	command, commandArgs := args[0], args[1:]
	if len(commandArgs) > 0 {
		qualified := command + ":" + commandArgs[0]
		if slices.Contains([]string{"config:set", "service:run", "service:install", "service:uninstall", "service:restart", "env:list", "env:set", "env:unset"}, qualified) {
			command, commandArgs = qualified, commandArgs[1:]
		}
	}
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(errOut)
	parse := func(n int) error {
		if err := flags.Parse(commandArgs); err != nil {
			return err
		}
		if flags.NArg() != n {
			return fmt.Errorf("%s expects %d positional arguments", command, n)
		}
		return nil
	}
	switch command {
	case "register":
		var opts runner.RegisterOptions
		cli := assignments{}
		flags.StringVar(&opts.Server, "server", "", "application base URL")
		flags.StringVar(&opts.Token, "token", "", "one-time registration token")
		flags.StringVar(&opts.Name, "name", "", "runner name")
		flags.BoolVar(&opts.Force, "force", false, "replace the local registration")
		flags.Var(cli, "cli", "use a local application command (NAME=PATH); repeatable")
		if err := parse(0); err != nil {
			return err
		}
		if opts.Server == "" {
			return errors.New("--server is required")
		}
		if opts.Token == "" {
			opts.Token = os.Getenv("NOCOBASE_RUNNER_REGISTRATION_TOKEN")
		}
		opts.CLI = cli
		settings, err := store.Settings()
		if err != nil {
			return err
		}
		r, err := store.Register(ctx, settings, opts)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(out, "Registered %s as %s\n", r.Key, r.RunnerID)
		return err
	case "unregister":
		app := flags.String("app", "", "registration key")
		server := flags.String("server", "", "application base URL")
		if err := parse(0); err != nil {
			return err
		}
		if *app == "" && *server == "" {
			return errors.New("--app or --server is required")
		}
		targets, err := store.SelectRegistrations(*app, *server)
		if err != nil {
			return err
		}
		return store.Remove(targets[0].Key)
	case "config:set", "config":
		settings, err := store.Settings()
		if err != nil {
			return err
		}
		plugins := assignments{}
		flags.BoolVar(&settings.Trusted, "trusted", settings.Trusted, "enable trusted plugin execution")
		flags.BoolVar(&settings.AllowSkills, "skills", settings.AllowSkills, "allow application-provided skill bundles")
		flags.BoolVar(&settings.AllowMounts, "mounts", settings.AllowMounts, "allow application-provided mount bundles")
		flags.BoolVar(&settings.AllowCheckout, "checkout", settings.AllowCheckout, "allow repositories in run workspaces")
		flags.BoolVar(&settings.AllowLocalRepos, "local-repos", settings.AllowLocalRepos, "allow repository paths on the runner")
		flags.BoolVar(&settings.AllowBuildJobs, "build-jobs", settings.AllowBuildJobs, "allow administrator-defined build commands")
		flags.StringVar(&settings.UpdateApp, "update-app", settings.UpdateApp, "registration allowed to update the installed runner")
		flags.IntVar(&settings.Slots, "slots", settings.Slots, "maximum concurrent runs")
		flags.StringVar(&settings.Name, "name", settings.Name, "runner name")
		flags.Var(plugins, "plugin", "operator-installed tool plugin (TOOL=PATH); repeatable")
		if err := parse(0); err != nil {
			return err
		}
		if settings.Plugins == nil {
			settings.Plugins = map[string]runner.Plugin{}
		}
		for kind, path := range plugins {
			plugin := settings.Plugins[kind]
			plugin.Path = path
			settings.Plugins[kind] = plugin
		}
		return store.SaveSettings(settings)
	case "start", "service:run", "run":
		trusted := flags.Bool("trusted", false, "enable trusted plugin execution for this invocation")
		if err := parse(0); err != nil {
			return err
		}
		settings, err := store.Settings()
		if err != nil {
			return err
		}
		settings.Trusted = settings.Trusted || *trusted
		return store.Run(ctx, settings, slog.New(slog.NewTextHandler(errOut, nil)))
	case "install":
		if err := parse(0); err != nil {
			return err
		}
		binary, err := store.Install()
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(out, binary)
		return err
	case "update":
		key := flags.String("app", "", "registration key")
		server := flags.String("server", "", "application base URL")
		if err := parse(0); err != nil {
			return err
		}
		request, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		version, err := store.Update(request, *key, *server)
		if err != nil {
			return err
		}
		if version == "" {
			_, err = fmt.Fprintln(out, "Runner is up to date")
			return err
		}
		_, err = fmt.Fprintf(out, "Installed runner %s at %s\n", version, store.CurrentBinary())
		return err
	case "service:install", "service:uninstall", "service:restart":
		label := flags.String("label", "", "user service label")
		dry := flags.Bool("dry-run", false, "print the plan without changing the host")
		if err := parse(0); err != nil {
			return err
		}
		plan, err := store.ServicePlan(*label)
		if err != nil {
			return err
		}
		if *dry {
			return json.NewEncoder(out).Encode(plan)
		}
		request, cancel := context.WithTimeout(ctx, 45*time.Second)
		defer cancel()
		switch command {
		case "service:install":
			return store.InstallService(request, plan)
		case "service:uninstall":
			return store.RemoveService(request, plan)
		default:
			return store.RestartService(request, plan)
		}
	case "stop":
		if err := parse(0); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
		defer cancel()
		return store.Stop(ctx)
	case "status":
		jsonOutput := flags.Bool("json", false, "emit JSON")
		if err := parse(0); err != nil {
			return err
		}
		return status(store, out, *jsonOutput)
	case "env:list", "env:set", "env:unset":
		return envCommand(store, flags, command, commandArgs, os.Stdin, out)
	default:
		return fmt.Errorf("unknown command %q", command)
	}
}

func envCommand(store runner.Store, flags *flag.FlagSet, command string, args []string, in io.Reader, out io.Writer) error {
	app := flags.String("app", "", "registration key")
	server := flags.String("server", "", "application base URL")
	if err := flags.Parse(args); err != nil {
		return err
	}
	targets, err := store.SelectRegistrations(*app, *server)
	if err != nil {
		return err
	}
	if command == "env:list" {
		if flags.NArg() != 0 {
			return errors.New("env:list expects no positional arguments")
		}
		names := map[string]bool{}
		for _, target := range targets {
			for name := range target.Variables {
				names[name] = true
			}
		}
		keys := make([]string, 0, len(names))
		for name := range names {
			keys = append(keys, name)
		}
		slices.Sort(keys)
		for _, name := range keys {
			if _, err := fmt.Fprintln(out, name); err != nil {
				return err
			}
		}
		return nil
	}
	if flags.NArg() < 1 || flags.NArg() > 2 || (command == "env:unset" && flags.NArg() != 1) {
		return errors.New("expected NAME and, for env:set, an optional VALUE")
	}
	name := flags.Arg(0)
	var value *string
	if command == "env:set" {
		text := flags.Arg(1)
		if flags.NArg() == 1 {
			const maxVariable = 64 << 10
			data, err := io.ReadAll(io.LimitReader(in, maxVariable+1))
			if err != nil {
				return err
			}
			if len(data) > maxVariable {
				return errors.New("variable value exceeds 64 KiB")
			}
			text = string(data)
			if strings.HasSuffix(text, "\n") {
				text = strings.TrimSuffix(strings.TrimSuffix(text, "\n"), "\r")
			}
		}
		value = &text
	}
	for _, target := range targets {
		if err := store.SetVariable(target.Key, name, value); err != nil {
			return err
		}
	}
	return nil
}

func status(store runner.Store, out io.Writer, asJSON bool) error {
	pid, err := store.DaemonPID()
	if err != nil {
		return err
	}
	registrations, err := store.Registrations()
	if err != nil {
		return err
	}
	type appStatus struct {
		Key      string `json:"key"`
		Name     string `json:"name"`
		Server   string `json:"server"`
		RunnerID string `json:"runnerId"`
		Revoked  bool   `json:"revoked"`
	}
	apps := make([]appStatus, 0, len(registrations))
	for _, r := range registrations {
		apps = append(apps, appStatus{r.Key, r.App.Name, r.Server, r.RunnerID, r.Revoked != nil})
	}
	if asJSON {
		return json.NewEncoder(out).Encode(struct {
			PID     int         `json:"pid,omitempty"`
			Running bool        `json:"running"`
			Apps    []appStatus `json:"apps"`
		}{pid, pid != 0, apps})
	}
	if pid != 0 {
		_, err = fmt.Fprintf(out, "Runner running (PID %d)\n", pid)
	} else {
		_, err = fmt.Fprintln(out, "Runner stopped")
	}
	if err != nil {
		return err
	}
	for _, app := range apps {
		state := "registered"
		if app.Revoked {
			state = "revoked"
		}
		if _, err := fmt.Fprintf(out, "%s  %s  %s\n", app.Key, app.Server, state); err != nil {
			return err
		}
	}
	return nil
}
