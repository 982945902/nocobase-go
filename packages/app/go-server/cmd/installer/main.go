package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"nocobase.local/server/internal/installer"
)

var version = "development"

const usage = `app-installer install DIRECTORY (--archive FILE | --app PACKAGE) [--no-start] [--service-manager native|pm2]
app-installer upgrade --dir DIRECTORY [--archive FILE | --to VERSION] [--backup-done] --yes
app-installer rollback --dir DIRECTORY [--to RELEASE] [--no-restore] --yes
app-installer status --dir DIRECTORY
app-installer start|stop|restart --dir DIRECTORY
app-installer pack --root DEPLOYMENT --out FILE [--version VERSION] [--built-at RFC3339]
app-installer bundle --out FILE
app-installer deploy --ssh HOST --dir DIRECTORY --archive FILE [--yes]

Use COMMAND --help for command flags. Use --json for a single machine-readable result.`

type list []string

func (l *list) String() string     { return strings.Join(*l, ",") }
func (l *list) Set(s string) error { *l = append(*l, s); return nil }

type envelope struct {
	OK       bool             `json:"ok"`
	Command  string           `json:"command"`
	Status   string           `json:"status"`
	Result   any              `json:"result,omitempty"`
	Error    *installer.Error `json:"error,omitempty"`
	Warnings []string         `json:"warnings"`
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	args := os.Args[1:]
	remoteEntry := len(args) > 0 && args[0] == "remote-entry"
	if remoteEntry {
		request, err := installer.ReadRemoteRequest(ctx, os.Stdin)
		if err != nil {
			os.Exit(report(os.Stdout, os.Stderr, "remote-entry", true, nil, err))
		}
		args = request.Args
	}
	os.Exit(run(ctx, args, os.Stdin, os.Stdout, os.Stderr, remoteEntry))
}
func report(out, stderr io.Writer, command string, jsonMode bool, result any, err error) int {
	response := envelope{OK: err == nil, Command: command, Status: "success", Result: result, Warnings: []string{}}
	code := 0
	if err != nil {
		code = 1
		response.Result = nil
		response.Status = "error"
		if errors.As(err, &response.Error) {
			code = response.Error.Exit
		} else {
			response.Error = &installer.Error{Code: "UNEXPECTED", Message: err.Error()}
		}
	} else if r, ok := result.(installer.Result); ok {
		if jsonMode {
			response.Result = operationResult(r)
		}
		if r.Warnings != nil {
			response.Warnings = r.Warnings
		}
		if r.NoChange {
			response.Status = "success-noop"
		}
	}
	switch {
	case jsonMode:
		if e := json.NewEncoder(out).Encode(response); e != nil {
			return 1
		}
	case err != nil:
		fmt.Fprintln(stderr, "Error:", err)
	default:
		switch r := result.(type) {
		case installer.Result:
			fmt.Fprintf(out, "%s %s (%s)\n%s\n", r.State.AppName, r.Current.Version, r.Current.ID, r.Endpoints.URL)
			fmt.Fprintf(out, "Health: %t\n", r.Healthy)
			if command == "status" {
				for _, release := range r.Releases {
					fmt.Fprintf(out, "  %s: %d bytes (present: %t, compatible: %t)\n", release.ID, release.Bytes, release.Present, release.Compatible)
				}
			}
			for _, warning := range r.Warnings {
				fmt.Fprintln(stderr, "Warning:", warning)
			}
		case string:
			fmt.Fprintln(out, r)
		default:
			_ = json.NewEncoder(out).Encode(result)
		}
	}
	return code
}
func operationResult(r installer.Result) map[string]any {
	out := map[string]any{
		"directory": r.Root, "appName": r.State.AppName, "name": r.State.Name,
		"version": r.Current.Version, "builtAt": r.Current.BuiltAt, "current": r.Current.ID,
		"currentRelease": r.Current, "endpoints": r.Endpoints, "basePath": r.Endpoints.BasePath,
		"source": r.State.Source, "dialect": r.State.Dialect, "serviceManager": r.State.ServiceManager,
	}
	switch r.Action {
	case "install":
		out["releaseId"], out["release"] = r.Current.ID, filepath.Join(r.Root, "releases", r.Current.ID, "app")
		out["configFile"], out["storageDir"] = filepath.Join(r.Root, "config.yml"), filepath.Join(r.Root, "storage")
		out["url"], out["healthUrl"], out["started"], out["initialAdmin"] = r.Endpoints.URL, r.Endpoints.HealthURL, r.Healthy, r.InitialAdmin
		out["nextCommands"] = r.NextCommands
	case "upgrade":
		out["upgraded"] = !r.NoChange
		if !r.NoChange {
			out["from"], out["to"], out["fromVersion"], out["toVersion"] = r.From.ID, r.Current.ID, r.From.Version, r.Current.Version
			out["reused"], out["migrations"], out["checksumRepairs"], out["backup"] = r.Reused, r.Migrations, r.ChecksumRepairs, r.Backup
			out["pruned"] = append([]string{}, r.Pruned...)
		}
	case "rollback":
		out["rolledBack"], out["databaseRestored"] = !r.NoChange, r.DatabaseRestored
		out["backup"], out["recovered"] = nil, nil
		if !r.NoChange {
			out["from"], out["to"] = r.From.ID, r.Current.ID
		}
		if r.Backup != "" {
			out["backup"] = r.Backup
		}
		if r.Recovered != "" {
			out["recovered"] = r.Recovered
		}
	case "start", "stop", "restart":
		out["process"], out["managed"] = r.Process, r.State.Managed
		out["health"] = map[string]any{"url": r.Endpoints.HealthURL, "ok": r.Healthy}
	case "status":
		out["registry"], out["currentLink"], out["process"], out["pending"] = r.State.Registry, r.CurrentLink, r.Process, r.State.Pending
		out["backups"] = append([]string{}, r.Backups...)
		out["health"] = map[string]any{"url": r.Endpoints.HealthURL, "ok": r.Healthy}
		releases := make([]map[string]any, 0, len(r.Releases))
		for _, release := range r.Releases {
			releases = append(releases, map[string]any{"id": release.ID, "version": release.Version, "current": release.ID == r.Current.ID,
				"builtAt": release.BuiltAt, "installedAt": release.InstalledAt, "buildTarget": release.Target,
				"sizeBytes": release.Bytes, "present": release.Present, "compatible": release.Compatible})
		}
		out["releases"] = releases
	}
	return out
}

func invalid(text string) error {
	return &installer.Error{Code: "INVALID_USAGE", Message: text, Exit: 2}
}

func run(ctx context.Context, args []string, in io.Reader, out, stderr io.Writer, remoteEntry bool) int {
	if len(args) == 0 {
		fmt.Fprintln(out, usage)
		return 0
	}
	command := args[0]
	raw := args[1:]
	jsonMode := false
	for _, arg := range raw {
		if arg == "--json" || arg == "--json=true" {
			jsonMode = true
		}
	}
	requestedCommand := command
	done := func(result any, err error) int { return report(out, stderr, requestedCommand, jsonMode, result, err) }
	switch command {
	case "help", "--help", "-h":
		if jsonMode {
			return done(map[string]string{"help": usage}, nil)
		}
		return done(usage, nil)
	case "--version":
		if jsonMode {
			return done(map[string]string{"version": version}, nil)
		}
		return done(version, nil)
	case "install", "upgrade", "rollback", "status", "deploy", "start", "stop", "restart", "launch", "supervise", "pack", "bundle":
	default:
		return done(nil, invalid("unknown command "+command))
	}
	f := flag.NewFlagSet(command, flag.ContinueOnError)
	f.SetOutput(io.Discard)
	f.BoolVar(&jsonMode, "json", jsonMode, "write a JSON result")
	var install installer.InstallOptions
	var upgrade installer.UpgradeOptions
	var rollback installer.RollbackOptions
	var ssh installer.SSHOptions
	var dir, archive, to, outfile, root, packVersion, builtAt string
	var yes bool
	var healthSeconds, sshSeconds int
	var sets, secrets list
	operational := command == "install" || command == "upgrade" || command == "rollback" || command == "status" || command == "deploy" || command == "start" || command == "stop" || command == "restart"
	if operational || command == "launch" || command == "supervise" {
		f.StringVar(&dir, "dir", "", "installation directory")
	}
	if operational {
		f.StringVar(&ssh.Host, "ssh", "", "SSH host or alias")
		f.IntVar(&ssh.Port, "ssh-port", 0, "SSH port")
		f.StringVar(&ssh.Identity, "ssh-identity", "", "local SSH identity file")
		f.StringVar(&ssh.Config, "ssh-config", "", "local SSH configuration file")
		f.StringVar(&ssh.Executable, "ssh-installer", "", "local installer binary built for the remote OS/architecture")
		f.IntVar(&sshSeconds, "ssh-timeout", 1800, "SSH operation timeout in seconds")
	}
	if command == "install" || command == "deploy" || command == "upgrade" {
		f.StringVar(&archive, "archive", "", "local Go deployment archive")
	}
	if command == "install" || command == "deploy" {
		f.StringVar(&install.App, "app", "", "published package name, optionally @tag or @version")
		f.StringVar(&install.Registry, "registry", "", "npm package registry")
		f.StringVar(&install.Name, "name", "", "service name")
		f.StringVar(&install.ServiceManager, "service-manager", installer.NativeManager, "service manager (native or pm2)")
		f.StringVar(&install.Origin, "origin", "", "public HTTP(S) origin")
		f.StringVar(&install.BasePath, "base-path", "/main", "application mount path")
		f.StringVar(&install.Host, "host", "127.0.0.1", "listen address")
		f.IntVar(&install.Port, "port", 13000, "listen port")
		f.StringVar(&install.Dialect, "dialect", "sqlite", "primary database dialect")
		f.Var(&sets, "set", "set a configuration key to a YAML scalar; repeatable")
		f.Var(&secrets, "set-from-env", "set a configuration key from an environment variable; repeatable")
		f.BoolVar(&install.NoStart, "no-start", false, "provision the application without starting the service")
	}
	if command == "upgrade" || command == "rollback" || command == "deploy" {
		f.StringVar(&to, "to", "", "target release, version, or published dist-tag")
		f.BoolVar(&yes, "yes", false, "approve downtime and the proposed backup or restore")
	}
	if command == "upgrade" || command == "deploy" {
		f.IntVar(&upgrade.Keep, "keep", 3, "number of releases to keep")
		f.BoolVar(&upgrade.BackupDone, "backup-done", false, "acknowledge external database backups")
		f.BoolVar(&upgrade.Rebuild, "rebuild", false, "obtain the published archive for the installed version again")
		f.StringVar(&upgrade.RepairChecksums, "repair-checksums", "", "approve the exact checksum repair token returned by preflight")
	}
	if command == "rollback" {
		f.BoolVar(&rollback.NoRestore, "no-restore", false, "skip SQLite database restoration")
	}
	waitForHealth := operational && command != "status" && command != "stop"
	if waitForHealth {
		f.IntVar(&healthSeconds, "health-timeout", 180, "seconds to wait for health")
	}
	if command == "pack" || command == "bundle" {
		f.StringVar(&outfile, "out", "", "output tar.gz file")
	}
	if command == "pack" {
		f.StringVar(&root, "root", ".", "staged deployment directory")
		f.StringVar(&packVersion, "version", "", "override app version in archive")
		f.StringVar(&builtAt, "built-at", "", "override RFC3339 build timestamp")
	}
	ordered, positionals, err := reorderFlags(f, raw)
	if err == nil {
		err = f.Parse(ordered)
	}
	if errors.Is(err, flag.ErrHelp) {
		var b strings.Builder
		fmt.Fprintln(&b, usage)
		f.SetOutput(&b)
		f.PrintDefaults()
		if jsonMode {
			return done(map[string]string{"help": b.String()}, nil)
		}
		return done(strings.TrimSuffix(b.String(), "\n"), nil)
	}
	if err != nil {
		return done(nil, invalid(err.Error()))
	}
	if len(positionals) == 1 && command == "install" && dir == "" {
		dir = positionals[0]
	} else if len(positionals) > 0 {
		return done(nil, invalid("unexpected positional argument"))
	}
	if operational && (sshSeconds < 1 || sshSeconds > 86400 || waitForHealth && (healthSeconds < 1 || healthSeconds > 86400)) {
		return done(nil, invalid("timeouts must be between 1 and 86400 seconds"))
	}
	if (command == "install" || command == "deploy") && (install.Port < 1 || install.Port > 65535) {
		return done(nil, invalid("port must be between 1 and 65535"))
	}
	if command == "deploy" && !remoteEntry && ssh.Host == "" {
		return done(nil, invalid("deploy requires --ssh"))
	}
	if ssh.Host != "" {
		if remoteEntry || install.App != "" || upgrade.Rebuild || command == "deploy" && archive == "" {
			return done(nil, invalid("SSH deployments require a local Go archive"))
		}
		if dir == "" || !filepath.IsAbs(dir) {
			return done(nil, invalid("SSH requires an absolute --dir"))
		}
		request := installer.RemoteRequest{Args: []string{command, "--dir", dir, "--json"}, Env: map[string]string{}}
		f.Visit(func(opt *flag.Flag) {
			switch opt.Name {
			case "ssh", "ssh-port", "ssh-identity", "ssh-config", "ssh-installer", "ssh-timeout", "dir", "json", "archive", "set", "set-from-env":
				return
			}
			request.Args = append(request.Args, "--"+opt.Name+"="+opt.Value.String())
		})
		for _, pair := range sets {
			request.Args = append(request.Args, "--set", pair)
		}
		for j, pair := range secrets {
			key, variable, ok := strings.Cut(pair, "=")
			value, exists := os.LookupEnv(variable)
			if !ok || !exists {
				return done(nil, invalid("--set-from-env requires a set environment variable"))
			}
			remoteKey := "NOCOBASE_INSTALLER_SECRET_" + strconv.Itoa(j)
			request.Env[remoteKey] = value
			request.Args = append(request.Args, "--set-from-env", key+"="+remoteKey)
		}
		ssh.Timeout = time.Duration(sshSeconds) * time.Second
		response, code, err := installer.Remote(ctx, ssh, request, dir, archive)
		if err != nil {
			return done(nil, err)
		}
		_, err = out.Write(response)
		if err != nil {
			return 1
		}
		return code
	}
	if command == "deploy" {
		_, err := os.Stat(filepath.Join(dir, "installer.json"))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			command = "install"
		case err != nil:
			return done(nil, err)
		default:
			var installOnly string
			f.Visit(func(opt *flag.Flag) {
				switch opt.Name {
				case "app", "registry", "name", "service-manager", "origin", "base-path", "host", "port", "dialect", "set", "set-from-env", "no-start":
					installOnly = opt.Name
				}
			})
			if installOnly != "" {
				return done(nil, invalid("--"+installOnly+" applies only to a new installation"))
			}
			command = "upgrade"
		}
	}
	return local(ctx, command, dir, archive, to, outfile, root, packVersion, builtAt, yes, jsonMode, healthSeconds, sets, secrets, install, upgrade, rollback, in, stderr, done)
}

func local(ctx context.Context, cmd, dir, archive, to, outfile, root, version, builtAt string, yes, jsonMode bool, health int, sets, secrets []string, install installer.InstallOptions, upgrade installer.UpgradeOptions, rollback installer.RollbackOptions, in io.Reader, stderr io.Writer, done func(any, error) int) int {
	ops := installer.Installer{}
	confirm := func(prompt string) bool {
		if yes {
			return true
		}
		if jsonMode {
			return false
		}
		file, ok := in.(*os.File)
		if !ok {
			return false
		}
		info, err := file.Stat()
		if err != nil || info.Mode()&os.ModeCharDevice == 0 {
			return false
		}
		fmt.Fprint(stderr, prompt, " [y/N] ")
		text, _ := bufio.NewReader(in).ReadString('\n')
		return strings.EqualFold(strings.TrimSpace(text), "y") || strings.EqualFold(strings.TrimSpace(text), "yes")
	}
	timeout := time.Duration(health) * time.Second
	switch cmd {
	case "launch":
		return done(nil, installer.Launch(dir))
	case "supervise":
		return done(nil, installer.Supervise(ctx, dir))
	case "start", "stop", "restart":
		r, err := ops.SetService(ctx, dir, cmd, timeout)
		return done(r, err)
	case "pack", "bundle":
		if outfile == "" {
			return done(nil, invalid("--out is required"))
		}
		when := time.Now().UTC()
		if builtAt != "" {
			var err error
			when, err = time.Parse(time.RFC3339Nano, builtAt)
			if err != nil {
				return done(nil, invalid("--built-at must be an RFC3339 date"))
			}
		}
		var err error
		if cmd == "pack" {
			err = installer.Pack(ctx, root, outfile, version, when)
		} else {
			err = installer.Bundle(ctx, outfile, "")
		}
		return done(map[string]string{"archive": outfile}, err)
	}
	switch cmd {
	case "install":
		install.Dir, install.Archive, install.Set, install.SetFromEnv, install.HealthTimeout = dir, archive, sets, secrets, timeout
		r, err := ops.Install(ctx, install)
		return done(r, err)
	case "upgrade":
		upgrade.Dir, upgrade.Archive, upgrade.To, upgrade.HealthTimeout, upgrade.Confirm = dir, archive, to, timeout, confirm
		r, err := ops.Upgrade(ctx, upgrade)
		return done(r, err)
	case "rollback":
		rollback.Dir, rollback.To, rollback.HealthTimeout, rollback.Confirm = dir, to, timeout, confirm
		r, err := ops.Rollback(ctx, rollback)
		return done(r, err)
	default:
		r, err := ops.Status(ctx, dir)
		return done(r, err)
	}
}
func reorderFlags(f *flag.FlagSet, args []string) (ordered, positionals []string, err error) {
	for i := 0; i < len(args); i++ {
		value := args[i]
		if value == "--" {
			positionals = append(positionals, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(value, "-") || value == "-" {
			positionals = append(positionals, value)
			continue
		}
		ordered = append(ordered, value)
		name, _, assigned := strings.Cut(strings.TrimLeft(value, "-"), "=")
		if name == "help" || name == "h" {
			continue
		}
		opt := f.Lookup(name)
		if opt == nil {
			return nil, nil, fmt.Errorf("unknown flag %s", value)
		}
		if b, ok := opt.Value.(interface{ IsBoolFlag() bool }); assigned || ok && b.IsBoolFlag() {
			continue
		}
		i++
		if i == len(args) {
			return nil, nil, fmt.Errorf("missing value for --%s", name)
		}
		ordered = append(ordered, args[i])
	}
	return ordered, positionals, nil
}
