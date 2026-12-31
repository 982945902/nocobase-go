package installer

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/migration"
)

// Installer operates on an installation root.
type Installer struct {
	Executable string
	PM2Binary  string
}

type InstallOptions struct {
	Dir, Archive, App, Registry, Name, Origin, BasePath, Host, Dialect string
	ServiceManager                                                     string
	Port                                                               int
	NoStart                                                            bool
	Set, SetFromEnv                                                    []string
	HealthTimeout                                                      time.Duration
}
type UpgradeOptions struct {
	Dir, Archive, To    string
	RepairChecksums     string
	BackupDone, Rebuild bool
	Keep                int
	HealthTimeout       time.Duration
	Confirm             func(string) bool
}
type RollbackOptions struct {
	Dir, To       string
	NoRestore     bool
	HealthTimeout time.Duration
	Confirm       func(string) bool
}
type Result struct {
	Root             string          `json:"root"`
	State            State           `json:"state"`
	Current          Release         `json:"current"`
	Endpoints        Endpoints       `json:"endpoints"`
	Healthy          bool            `json:"healthy"`
	Process          *Process        `json:"process,omitempty"`
	Releases         []ReleaseStatus `json:"releases,omitempty"`
	NoChange         bool            `json:"noChange,omitempty"`
	DatabaseRestored bool            `json:"databaseRestored,omitempty"`
	Migrations       int             `json:"migrations,omitempty"`
	ChecksumRepairs  int             `json:"checksumRepairs,omitempty"`
	InitialAdmin     *Admin          `json:"initialAdmin,omitempty"`
	Warnings         []string        `json:"warnings,omitempty"`
	Action           string          `json:"-"`
	From             Release         `json:"-"`
	Reused           bool            `json:"-"`
	Recovered        string          `json:"-"`
	Backups          []string        `json:"-"`
	Pruned           []string        `json:"-"`
	Backup           string          `json:"-"`
	CurrentLink      string          `json:"-"`
	NextCommands     []string        `json:"-"`
}
type ReleaseStatus struct {
	Release
	Bytes      int64 `json:"bytes"`
	Present    bool  `json:"present"`
	Compatible bool  `json:"compatible"`
}
type Admin struct {
	Username        string `json:"username"`
	Email           string `json:"email"`
	DefaultPassword bool   `json:"defaultPassword"`
}

var dialects = []string{"sqlite", "postgres", "mysql", "mariadb"}

func operationLayout(root string) (layout, error) {
	if root == "" {
		root = "."
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return layout{}, err
	}
	if strings.ContainsAny(abs, "\r\n") {
		return layout{}, failure("INVALID_USAGE", 2, "installation path contains a line break")
	}
	return layout{abs}, nil
}

func configure(l layout, r Release, o InstallOptions) (Endpoints, map[string]string, error) {
	host, port, base, dialect := o.Host, o.Port, o.BasePath, o.Dialect
	if host == "" {
		host = "127.0.0.1"
	}
	if port == 0 {
		port = 13000
	}
	if base == "" {
		base = "/main"
	}
	if dialect == "" {
		dialect = "sqlite"
	}
	if !slices.Contains(dialects, dialect) {
		return Endpoints{}, nil, failure("DIALECT_UNSUPPORTED", 2, "Go runtime supports primary database dialects %s", strings.Join(dialects, ", "))
	}
	origin := o.Origin
	if origin == "" {
		publicHost := host
		switch host {
		case "0.0.0.0":
			publicHost = "127.0.0.1"
		case "::":
			publicHost = "::1"
		}
		origin = "http://" + net.JoinHostPort(publicHost, strconv.Itoa(port))
	}
	env := map[string]string{"APP_BASE_PATH": base, "APP_CONFIG_FILE": l.path("config.yml"), "APP_STORAGE_DIR": l.path("storage"), "APP_PUBLIC_ORIGIN": origin, "APP_SERVER_HOST": host, "APP_SERVER_PORT": strconv.Itoa(port), "NOCOBASE_STRICT_STARTUP": "true", "NODE_ENV": "production"}
	ep, err := endpoints(env)
	if err != nil {
		return ep, nil, err
	}
	if err = checkMount(r, ep.BasePath, ep.BasePath); err != nil {
		return ep, nil, err
	}
	values := make(map[string]any)
	data, err := os.ReadFile(filepath.Join(l.release(r.ID), "config.example.yml"))
	if err == nil {
		err = yaml.Unmarshal(data, &values)
	} else if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	if err != nil {
		return ep, nil, fail("CONFIG_INIT_FAILED", 2, err)
	}
	if values == nil {
		values = make(map[string]any)
	}
	if err = setConfig(values, "database.connections.main.dialect", dialect); err != nil {
		return ep, nil, err
	}
	for _, pair := range o.Set {
		key, raw, ok := strings.Cut(pair, "=")
		if !ok {
			return ep, nil, failure("INVALID_USAGE", 2, "--set expects key=value")
		}
		var value any
		if err = yaml.Unmarshal([]byte(raw), &value); err != nil {
			return ep, nil, failure("CONFIG_INIT_FAILED", 2, "invalid YAML scalar for %s", key)
		}
		switch value.(type) {
		case []any, map[string]any:
			return ep, nil, failure("CONFIG_INIT_FAILED", 2, "--set value for %s must be a YAML scalar", key)
		}
		if err = setConfig(values, key, value); err != nil {
			return ep, nil, err
		}
	}
	for _, pair := range o.SetFromEnv {
		key, variable, ok := strings.Cut(pair, "=")
		if !ok || !envName.MatchString(variable) {
			return ep, nil, failure("INVALID_USAGE", 2, "--set-from-env expects key=VARIABLE")
		}
		value, exists := os.LookupEnv(variable)
		if !exists {
			return ep, nil, failure("ENV_MISSING", 2, "environment variable %s is not set", variable)
		}
		if err = setConfig(values, key, value); err != nil {
			return ep, nil, err
		}
	}
	data, err = yaml.Marshal(values)
	if err != nil {
		return ep, nil, err
	}
	if err = writeAtomic(l.path("config.yml"), data, 0600); err != nil {
		return ep, nil, err
	}
	env["APP_BASE_PATH"], env["APP_PUBLIC_ORIGIN"] = ep.BasePath, ep.Origin
	keys := make([]string, 0, len(env))
	for key := range env {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	var b strings.Builder
	b.WriteString("# Read by the launcher on each start.\n")
	for _, key := range keys {
		fmt.Fprintf(&b, "%s=%s\n", key, strconv.Quote(env[key]))
	}
	if err = writeAtomic(l.path("app.env"), []byte(b.String()), 0600); err != nil {
		return ep, nil, err
	}
	return ep, env, nil
}
func setConfig(values map[string]any, key string, value any) error {
	parts := strings.Split(key, ".")
	for _, part := range parts {
		if part == "" || strings.ContainsAny(part, "\n\r\t ") {
			return failure("INVALID_USAGE", 2, "invalid configuration key %q", key)
		}
	}
	for _, part := range parts[:len(parts)-1] {
		next, ok := values[part].(map[string]any)
		if !ok {
			if values[part] != nil {
				return failure("CONFIG_INIT_FAILED", 2, "cannot set %s through scalar %s", key, part)
			}
			next = make(map[string]any)
			values[part] = next
		}
		values = next
	}
	values[parts[len(parts)-1]] = value
	return nil
}

func (i Installer) Install(ctx context.Context, o InstallOptions) (Result, error) {
	l, err := operationLayout(o.Dir)
	if err != nil {
		return Result{}, err
	}
	if o.Dir == "" {
		return Result{}, failure("INVALID_USAGE", 2, "install requires a target directory")
	}
	if err = os.MkdirAll(l.root, 0755); err != nil {
		return Result{}, err
	}
	releaseLock, err := acquire(l)
	if err != nil {
		return Result{}, err
	}
	defer releaseLock()
	entries, err := os.ReadDir(l.root)
	if err != nil {
		return Result{}, err
	}
	for _, e := range entries {
		if e.Name() != ".installer.lock" {
			return Result{}, failure("TARGET_NOT_EMPTY", 2, "target %s is not empty", l.root)
		}
	}
	name := o.Name
	if name == "" {
		name = "nocobase-" + serviceNameSeparator.ReplaceAllString(filepath.Base(l.root), "-")
	}
	if !serviceName.MatchString(name) || isDigits(name) || name == "all" {
		return Result{}, failure("INVALID_USAGE", 2, "invalid service name %q", name)
	}
	if (o.Archive == "") == (o.App == "") {
		return Result{}, failure("INVALID_USAGE", 2, "choose exactly one of --archive or --app")
	}
	manager := o.ServiceManager
	if manager == "" {
		manager = NativeManager
		if i.PM2Binary != "" {
			manager = PM2Manager
		}
	}
	if manager != NativeManager && manager != PM2Manager {
		return Result{}, failure("INVALID_USAGE", 2, "unknown service manager %q", manager)
	}
	p := i.manager(manager)
	if pm, ok := p.(pm2); ok && !o.NoStart {
		if err = pm.check(ctx, l); err != nil {
			return Result{}, err
		}
		if proc, e := pm.describe(ctx, l, name); e != nil {
			return Result{}, e
		} else if proc != nil {
			return Result{}, failure("PM2_NAME_TAKEN", 2, "PM2 already has a process named %q", name)
		}
	}
	committed := false
	defer func() {
		if !committed {
			for _, item := range []string{"releases", "backups", "logs", "storage", "current", "app.env", "config.yml", "launcher", "ecosystem.config.cjs", ".native"} {
				_ = os.RemoveAll(l.path(item))
			}
		}
	}()
	for _, item := range []string{"releases", "backups", "logs", "storage"} {
		if err = os.Mkdir(l.path(item), 0755); err != nil {
			return Result{}, err
		}
	}
	src := Source{Kind: "archive"}
	if o.App != "" {
		src.Kind, src.Package = "app", o.App
	}
	registry := registryURL(o.Registry)
	r, app, _, err := prepare(ctx, l, o.Archive, o.App, registry)
	if err != nil {
		return Result{}, err
	}
	if src.Kind == "app" {
		src.Package = app
	}
	ep, env, err := configure(l, r, o)
	if err != nil {
		return Result{}, err
	}
	if err = portFree(ep); err != nil {
		return Result{}, err
	}
	cfg, err := config.Load(config.Options{Root: l.release(r.ID), Env: env})
	if err != nil {
		return Result{}, fail("CONFIG_CHECK_FAILED", 2, err)
	}
	if !slices.Contains(dialects, cfg.Database.Dialect) {
		return Result{}, failure("DIALECT_UNSUPPORTED", 2, "unsupported configured primary dialect %q", cfg.Database.Dialect)
	}
	if err = releaseCommand(ctx, l, r.ID, env, "--check"); err != nil {
		return Result{}, fail("CONFIG_CHECK_FAILED", 2, err)
	}
	if err = writeService(l, name, i.Executable, manager); err != nil {
		return Result{}, err
	}
	if err = releaseCommand(ctx, l, r.ID, env, "--provision"); err != nil {
		var running *stopUnconfirmed
		if errors.As(err, &running) {
			committed = true
			return Result{}, failure("COMMAND_STOP_UNCONFIRMED", 1, "%v; installation files retained in %s", err, l.root)
		}
		return Result{}, fail("PROVISION_FAILED", 1, err)
	}
	if err = switchCurrent(l, r.ID); err != nil {
		return Result{}, err
	}
	s := State{SchemaVersion: 1, AppName: app, Source: src, Registry: registry, Dialect: cfg.Database.Dialect, Name: name, BasePath: ep.BasePath, Current: r.ID, Managed: !o.NoStart, ServiceManager: manager, Releases: []Release{r}, History: []History{{Action: "install", To: r.ID, Outcome: "completed", At: time.Now().UTC()}}}
	if err = saveState(l, s); err != nil {
		return Result{}, err
	}
	committed = true
	if !o.NoStart {
		if err = p.start(ctx, l, name, ep, o.HealthTimeout); err != nil {
			return Result{}, fail("START_FAILED", 1, err)
		}
	}
	result := baseResult(l, s, ep)
	result.Action = "install"
	result.Healthy = !o.NoStart
	result.InitialAdmin = &Admin{Username: cfg.InitialAdmin.Username, Email: cfg.InitialAdmin.Email, DefaultPassword: cfg.InitialAdmin.Password == "admin123"}
	if o.NoStart {
		start := "app-installer start --dir " + shell(l.root)
		result.NextCommands = []string{start}
		result.Warnings = []string{"To start the application, run " + start + "."}
	}
	if manager == PM2Manager {
		result.NextCommands = append(result.NextCommands, "pm2 startup")
	}
	return result, nil
}

func prepare(ctx context.Context, l layout, archive, app, registry string) (Release, string, bool, error) {
	stage, err := os.MkdirTemp(l.path("releases"), ".staging-")
	if err != nil {
		return Release{}, "", false, err
	}
	defer os.RemoveAll(stage)
	root := filepath.Join(stage, "app")
	if err = os.Mkdir(root, 0755); err != nil {
		return Release{}, "", false, err
	}
	var expect string
	if app != "" {
		archive, expect, err = downloadApp(ctx, app, registry, stage)
		if err != nil {
			return Release{}, "", false, err
		}
	}
	f, err := os.Open(archive)
	if err != nil {
		return Release{}, "", false, fail("ARCHIVE_INVALID", 2, err)
	}
	defer f.Close()
	if err = extract(ctx, f, root, app != ""); err != nil {
		return Release{}, "", false, fail("UNPACK_FAILED", 2, err)
	}
	if app != "" {
		if err = os.Remove(archive); err != nil {
			return Release{}, "", false, err
		}
	}
	m, id, err := readManifest(root)
	if err != nil {
		return Release{}, "", false, err
	}
	if expect != "" && m.Name+"@"+m.Version != expect {
		return Release{}, "", false, failure("ARCHIVE_INVALID", 2, "registry package did not match its deployment manifest")
	}
	if err = checkBinary(filepath.Join(root, binary), m.NocoBase.BuildTarget); err != nil {
		return Release{}, "", false, err
	}
	digest, err := releaseDigest(ctx, root)
	if err != nil {
		return Release{}, "", false, err
	}
	builtAt, _ := time.Parse(time.RFC3339Nano, m.NocoBase.BuiltAt)
	r := Release{ID: id, Version: m.Version, BuiltAt: builtAt, InstalledAt: time.Now().UTC(), Target: m.NocoBase.BuildTarget, Relocatable: m.NocoBase.Relocatable, BasePath: m.NocoBase.BasePath, ArchiveDigest: hex.EncodeToString(digest)}
	dest := filepath.Dir(l.release(id))
	if info, e := os.Lstat(dest); e == nil {
		if !info.IsDir() {
			return Release{}, "", false, failure("RELEASE_COLLISION", 2, "release path %s is not a directory", dest)
		}
		old, e := releaseDigest(ctx, l.release(id))
		if e != nil {
			return Release{}, "", false, e
		}
		if !slices.Equal(old, digest) {
			return Release{}, "", false, failure("RELEASE_COLLISION", 2, "release %s already exists with different contents", id)
		}
		return r, m.Name, false, nil
	} else if !errors.Is(e, fs.ErrNotExist) {
		return Release{}, "", false, e
	}
	if err = os.Rename(stage, dest); err != nil {
		return Release{}, "", false, err
	}
	return r, m.Name, true, nil
}
func checkMount(r Release, current, initial string) error {
	if r.Relocatable {
		return nil
	}
	fixed := r.BasePath
	if fixed == "" {
		fixed = initial
	}
	if fixed != current {
		return failure("BASE_PATH_MISMATCH", 2, "release %s is fixed to %s, and app.env mounts at %s", r.ID, fixed, current)
	}
	return nil
}
func checkRelease(l layout, r Release, app string) error {
	m, id, err := readManifest(l.release(r.ID))
	if err != nil {
		return err
	}
	if id != r.ID || m.Name != app {
		return failure("ARCHIVE_INVALID", 2, "release directory does not match recorded identity")
	}
	return checkBinary(filepath.Join(l.release(r.ID), binary), m.NocoBase.BuildTarget)
}
func baseResult(l layout, s State, ep Endpoints) Result {
	r, _ := s.find(s.Current)
	return Result{Root: l.root, State: s, Current: r, Endpoints: ep}
}

type upgradeRecoveryDetails struct {
	From             string            `json:"from"`
	To               string            `json:"to"`
	State            State             `json:"state"`
	Plan             migration.Preview `json:"plan"`
	Migrations       int               `json:"migrations"`
	ChecksumRepairs  int               `json:"checksumRepairs"`
	Backup           string            `json:"backup"`
	DatabaseRestored bool              `json:"databaseRestored"`
}

func (i Installer) Upgrade(ctx context.Context, o UpgradeOptions) (Result, error) {
	l, err := operationLayout(o.Dir)
	if err != nil {
		return Result{}, err
	}
	if _, err = os.Stat(l.path("installer.json")); errors.Is(err, fs.ErrNotExist) {
		return Result{}, failure("NOT_INSTALLED", 2, "%s has no installer.json", l.root)
	} else if err != nil {
		return Result{}, err
	}
	unlock, err := acquire(l)
	if err != nil {
		return Result{}, err
	}
	defer unlock()
	s, env, ep, err := load(l)
	if err != nil {
		return Result{}, err
	}
	if s.Pending != nil {
		return Result{}, failure("OPERATION_PENDING", 2, "an interrupted %s requires rollback first", s.Pending.Action)
	}
	if err = verifyCurrent(l, s.Current); err != nil {
		return Result{}, err
	}
	current, _ := s.find(s.Current)
	if o.Keep == 0 {
		o.Keep = 3
	}
	if o.Keep < 2 {
		return Result{}, failure("INVALID_USAGE", 2, "--keep must be at least 2")
	}
	source := ""
	if s.Source.Kind == "app" && o.Archive == "" {
		ref := o.To
		if o.Rebuild {
			if ref != "" {
				return Result{}, failure("INVALID_USAGE", 2, "--rebuild and --to are mutually exclusive")
			}
			ref = current.Version
		}
		if ref == "" {
			ref = "latest"
		}
		source = s.Source.Package + "@" + ref
	} else if o.Archive == "" || o.To != "" || o.Rebuild {
		return Result{}, failure("INVALID_USAGE", 2, "archive upgrades require --archive; --to and --rebuild select published releases")
	}
	r, app, created, err := prepare(ctx, l, o.Archive, source, s.Registry)
	if err != nil {
		return Result{}, err
	}
	retained := false
	defer func() {
		if created && !retained {
			_ = os.RemoveAll(filepath.Dir(l.release(r.ID)))
		}
	}()
	if app != s.AppName {
		return Result{}, failure("APP_MISMATCH", 2, "archive contains %s; expected %s", app, s.AppName)
	}
	if compareVersion(r.Version, current.Version) < 0 {
		return Result{}, failure("VERSION_DOWNGRADE", 2, "use rollback to return to an older release")
	}
	if err = checkMount(r, ep.BasePath, s.BasePath); err != nil {
		return Result{}, err
	}
	if id := r.ID; id == s.Current {
		result := baseResult(l, s, ep)
		result.Action = "upgrade"
		result.NoChange = true
		result.Healthy = healthy(ctx, ep)
		return result, nil
	}
	if err = releaseCommand(ctx, l, r.ID, env, "--check"); err != nil {
		return Result{}, fail("CONFIG_CHECK_FAILED", 2, err)
	}
	db, err := inventory(l, s.Current, env)
	if err != nil {
		return Result{}, err
	}
	newDB, err := inventory(l, r.ID, env)
	if err != nil {
		return Result{}, err
	}
	db = mergeInventory(db, newDB)
	plan, err := previewRelease(ctx, l, r.ID, env)
	if err != nil {
		return Result{}, err
	}
	if err = checkApproval(l, s, r, plan, o.RepairChecksums); err != nil {
		return Result{}, err
	}
	if len(db.External) > 0 && !o.BackupDone {
		return Result{}, failure("BACKUP_REQUIRED", 2, "back up external database connections %s and pass --backup-done", strings.Join(db.External, ", "))
	}
	p := i.manager(s.ServiceManager)
	managed, err := isManaged(ctx, p, l, s)
	if err != nil {
		return Result{}, err
	}
	if o.Confirm == nil || !o.Confirm(fmt.Sprintf("Upgrade %s from %s to %s? %d database tasks and %d checksum repairs are pending.", s.AppName, s.Current, r.ID, plan.Pending, len(plan.Changes))) {
		return Result{}, failure("CONFIRMATION_REQUIRED", 2, "approve upgrade with --yes")
	}
	prior, recorded := s.find(r.ID)
	if recorded {
		r = prior
	} else {
		s.Releases = append(s.Releases, r)
	}
	s.Pending = &Pending{Action: "upgrade", From: s.Current, To: r.ID, StartedAt: time.Now().UTC(), Restart: managed}
	if len(plan.Changes)+plan.AutomaticRepairs > 0 {
		s.SchemaVersion = 2
	}
	if err = saveState(l, s); err != nil {
		return Result{}, err
	}
	retained = true
	attempt := upgradeRecoveryDetails{From: current.ID, To: r.ID, Plan: plan}
	apply := func() error {
		if managed {
			if err := p.stop(ctx, l, s.Name); err != nil {
				return err
			}
		}
		if err := portFree(ep); err != nil {
			return err
		}
		ref, err := snapshot(ctx, l, s.Current, r.ID, db)
		if err != nil {
			return err
		}
		attempt.Backup = ref
		s.Pending.Backup = ref
		if err = saveState(l, s); err != nil {
			return err
		}
		before, err := previewRelease(ctx, l, r.ID, env)
		if err != nil {
			return err
		}
		if !sameRepairPlan(plan, before) {
			return fmt.Errorf("checksum repair plan changed after preflight")
		}
		s.Pending.Switched = true
		if err = saveState(l, s); err != nil {
			return err
		}
		if err = switchCurrent(l, r.ID); err != nil {
			return err
		}
		attempt.Plan = before
		if len(before.Changes) > 0 {
			attempt.ChecksumRepairs = len(before.Changes)
			if err = repairRelease(ctx, l, r.ID, env, before); err != nil {
				return err
			}
		}
		attempt.Migrations = before.Pending
		attempt.ChecksumRepairs += before.AutomaticRepairs
		if err = releaseCommand(ctx, l, r.ID, env, "--provision"); err != nil {
			return err
		}
		after, err := previewRelease(ctx, l, r.ID, env)
		if err != nil {
			return err
		}
		if len(after.Changes) > 0 {
			return fmt.Errorf("database checksum changes remain after provisioning")
		}
		if managed {
			if err = p.start(ctx, l, s.Name, ep, o.HealthTimeout); err != nil {
				return err
			}
		}
		completed := s
		completed.Current, completed.Pending, completed.Managed = r.ID, nil, managed
		completed.History = append(completed.History, History{Action: "upgrade", From: s.Current, To: r.ID, At: time.Now().UTC(), Outcome: "completed", Migrations: max(0, before.Pending-after.Pending), ChecksumRepairs: len(before.Changes) + max(0, before.AutomaticRepairs-after.AutomaticRepairs), Backup: ref})
		if err = saveState(l, completed); err != nil {
			return err
		}
		s = completed
		return nil
	}
	if err = apply(); err != nil {
		var running *stopUnconfirmed
		if errors.As(err, &running) {
			return Result{}, failure("COMMAND_STOP_UNCONFIRMED", 4, "%v; recovery remains pending", err)
		}
		recovery, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeoutOrDefault(o.HealthTimeout)+time.Minute)
		defer cancel()
		discardRelease := created && !recorded
		restored, recoveryErr := recoverUpgrade(recovery, p, l, &s, ep, o.HealthTimeout, attempt, discardRelease)
		attempt.State, attempt.DatabaseRestored = s, restored
		if recoveryErr != nil {
			return Result{}, &Error{Code: "UPGRADE_RECOVERY_FAILED", Exit: 4, Details: attempt, Message: fmt.Sprintf("upgrade failed: %v; recovery remains pending: %v", err, recoveryErr)}
		}
		retained = !discardRelease
		message := fmt.Sprintf("upgrade failed and the previous release was restored: %v", err)
		if len(db.External) > 0 && attempt.Migrations+attempt.ChecksumRepairs > 0 {
			message += fmt.Sprintf("; external database connections %s may have been migrated or repaired; these were not restored. Restore them from your backup", strings.Join(db.External, ", "))
		}
		return Result{}, &Error{Code: "UPGRADE_ROLLED_BACK", Exit: 3, Details: attempt, Message: message}
	}
	beforePrune := s.Releases
	warning := prune(l, &s, o.Keep, current.ID)
	result := baseResult(l, s, ep)
	result.Action, result.From, result.Reused = "upgrade", current, !created
	for _, release := range beforePrune {
		if _, retained := s.find(release.ID); !retained {
			result.Pruned = append(result.Pruned, release.ID)
		}
	}
	done := s.History[len(s.History)-1]
	result.Backup = done.Backup
	result.Healthy, result.Migrations, result.ChecksumRepairs = managed, done.Migrations, done.ChecksumRepairs
	if warning != nil {
		result.Warnings = append(result.Warnings, warning.Error())
	}
	return result, nil
}

func load(l layout) (State, map[string]string, Endpoints, error) {
	s, err := readState(l)
	if err != nil {
		return s, nil, Endpoints{}, err
	}
	env, err := readEnv(l)
	if err != nil {
		return s, nil, Endpoints{}, err
	}
	if err = validateLayoutEnv(l, env); err != nil {
		return s, nil, Endpoints{}, err
	}
	ep, err := endpoints(env)
	return s, env, ep, err
}
func mergeInventory(a, b databaseInventory) databaseInventory {
	a.SQLite = append(a.SQLite, b.SQLite...)
	slices.Sort(a.SQLite)
	a.SQLite = slices.Compact(a.SQLite)
	a.External = append(a.External, b.External...)
	slices.Sort(a.External)
	a.External = slices.Compact(a.External)
	return a
}
func timeoutOrDefault(timeout time.Duration) time.Duration {
	if timeout <= 0 {
		return 180 * time.Second
	}
	return timeout
}
func isManaged(ctx context.Context, p serviceManager, l layout, s State) (bool, error) {
	proc, err := p.owned(ctx, l, s.Name)
	if s.Managed || err != nil || proc == nil {
		return s.Managed, err
	}
	if s.ServiceManager == PM2Manager {
		return proc.Status != "stopped", nil
	}
	return proc.Status == "online" || proc.Status == "starting", nil
}
func recoverUpgrade(ctx context.Context, p serviceManager, l layout, s *State, ep Endpoints, timeout time.Duration, attempt upgradeRecoveryDetails, discardRelease bool) (bool, error) {
	pending := s.Pending
	if pending.Restart {
		if err := p.stop(ctx, l, s.Name); err != nil {
			return false, err
		}
	}
	if err := portFree(ep); err != nil {
		return false, err
	}
	restored := false
	if pending.Switched {
		var err error
		restored, err = restore(ctx, l, pending.Backup)
		if err != nil {
			return restored, err
		}
	}
	if err := switchCurrent(l, pending.From); err != nil {
		return restored, err
	}
	if pending.Restart {
		if err := p.start(ctx, l, s.Name, ep, timeout); err != nil {
			return restored, err
		}
	}
	completed := *s
	completed.Current, completed.Pending, completed.Managed = pending.From, nil, pending.Restart
	if discardRelease {
		completed.Releases = completed.Releases[:len(completed.Releases)-1]
	}
	completed.History = append(completed.History, History{
		Action: "upgrade", From: pending.From, To: pending.To, At: time.Now().UTC(), Outcome: "rolled-back",
		Migrations: attempt.Migrations, ChecksumRepairs: attempt.ChecksumRepairs, Backup: pending.Backup, DatabaseRestored: restored,
	})
	if err := saveState(l, completed); err != nil {
		return restored, err
	}
	*s = completed
	return restored, nil
}
func prune(l layout, s *State, keep int, previous string) error {
	if len(s.Releases) <= keep {
		return nil
	}
	ordered := slices.Clone(s.Releases)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].InstalledAt.After(ordered[j].InstalledAt) })
	retained := map[string]bool{s.Current: true, previous: true}
	for _, r := range ordered {
		if len(retained) >= keep {
			break
		}
		retained[r.ID] = true
	}
	next := *s
	next.Releases = nil
	for _, r := range s.Releases {
		if retained[r.ID] {
			next.Releases = append(next.Releases, r)
		}
	}
	if err := saveState(l, next); err != nil {
		return fmt.Errorf("could not update release retention: %w", err)
	}
	var err error
	for _, r := range s.Releases {
		if !retained[r.ID] {
			err = errors.Join(err, os.RemoveAll(filepath.Dir(l.release(r.ID))))
		}
	}
	*s = next
	return err
}

func (i Installer) Rollback(ctx context.Context, o RollbackOptions) (Result, error) {
	l, err := operationLayout(o.Dir)
	if err != nil {
		return Result{}, err
	}
	if _, err = os.Stat(l.path("installer.json")); errors.Is(err, fs.ErrNotExist) {
		return Result{}, failure("NOT_INSTALLED", 2, "%s has no installer.json", l.root)
	} else if err != nil {
		return Result{}, err
	}
	unlock, err := acquire(l)
	if err != nil {
		return Result{}, err
	}
	defer unlock()
	s, env, ep, err := load(l)
	if err != nil {
		return Result{}, err
	}
	var target, restoreFrom, recovered string
	from := s.Current
	if s.Pending != nil {
		recovered = s.Pending.Action
		if s.Pending.Action == "upgrade" {
			target = s.Pending.From
			if s.Pending.Switched && !o.NoRestore {
				restoreFrom = s.Pending.Backup
			}
		} else {
			target, restoreFrom, from = s.Pending.To, s.Pending.RestoreFrom, s.Pending.From
		}
		if o.To != "" && o.To != target {
			return Result{}, failure("OPERATION_PENDING", 2, "pending operation must recover to %s", target)
		}
	} else {
		if err = verifyCurrent(l, s.Current); err != nil {
			return Result{}, err
		}
		if o.To != "" {
			r, ok := s.resolve(o.To)
			if !ok {
				return Result{}, failure("RELEASE_NOT_FOUND", 2, "no retained release named %q", o.To)
			}
			target = r.ID
		}
		for j := len(s.History) - 1; j >= 0; j-- {
			h := s.History[j]
			if h.Action == "upgrade" && h.Outcome != "rolled-back" && h.To == s.Current && (target == "" || target == h.From) {
				target = h.From
				if h.Migrations > 0 || h.ChecksumRepairs > 0 {
					restoreFrom = h.Backup
				}
				break
			}
		}
	}
	if o.NoRestore {
		restoreFrom = ""
	}
	if target == "" {
		return Result{}, failure("NO_ROLLBACK_TARGET", 2, "no previous upgrade release found; use --to to select a retained release")
	}
	r, ok := s.find(target)
	if !ok {
		return Result{}, failure("RELEASE_NOT_FOUND", 2, "release %s is no longer retained", target)
	}
	if target == s.Current && s.Pending == nil {
		result := baseResult(l, s, ep)
		result.Action = "rollback"
		result.NoChange = true
		return result, nil
	}
	if err = checkRelease(l, r, s.AppName); err != nil {
		return Result{}, err
	}
	if err = checkMount(r, ep.BasePath, s.BasePath); err != nil {
		return Result{}, err
	}
	if err = releaseCommand(ctx, l, r.ID, env, "--check"); err != nil {
		return Result{}, fail("CONFIG_CHECK_FAILED", 2, err)
	}
	p := i.manager(s.ServiceManager)
	managed, err := isManaged(ctx, p, l, s)
	if err != nil {
		return Result{}, err
	}
	if s.Pending != nil {
		managed = managed || s.Pending.Restart
	}
	prompt := fmt.Sprintf("Roll back %s to %s?", s.AppName, target)
	if restoreFrom != "" {
		prompt += " Restoring SQLite backups discards database writes since the upgrade."
	}
	if o.Confirm == nil || !o.Confirm(prompt) {
		return Result{}, failure("CONFIRMATION_REQUIRED", 2, "%s Approve with --yes.", prompt)
	}
	s.Pending = &Pending{Action: "rollback", From: from, To: target, RestoreFrom: restoreFrom, StartedAt: time.Now().UTC(), Restart: managed}
	if err = saveState(l, s); err != nil {
		return Result{}, err
	}
	restored := false
	perform := func() error {
		if managed {
			if err := p.stop(ctx, l, s.Name); err != nil {
				return err
			}
		}
		if err := portFree(ep); err != nil {
			return err
		}
		if restoreFrom != "" {
			var err error
			restored, err = restore(ctx, l, restoreFrom)
			if err != nil {
				return err
			}
		}
		if err := switchCurrent(l, target); err != nil {
			return err
		}
		if managed {
			if err := p.start(ctx, l, s.Name, ep, o.HealthTimeout); err != nil {
				return err
			}
		}
		s.Current, s.Pending, s.Managed = target, nil, managed
		s.History = append(s.History, History{Action: "rollback", From: from, To: target, At: time.Now().UTC(), Outcome: "completed", Backup: restoreFrom, DatabaseRestored: restored})
		return saveState(l, s)
	}
	if err = perform(); err != nil {
		return Result{}, failure("ROLLBACK_FAILED", 4, "rollback remains pending: %v", err)
	}
	result := baseResult(l, s, ep)
	result.Action, result.Backup, result.Recovered = "rollback", restoreFrom, recovered
	result.From, _ = s.find(from)
	result.Healthy, result.DatabaseRestored = managed, restored
	if db, e := inventory(l, target, env); e == nil && len(db.External) > 0 {
		result.Warnings = append(result.Warnings, "External databases must be restored from your own backup if the rollback requires it.")
	}
	return result, nil
}

// SetService starts, stops, or restarts the configured service for a provisioned installation.
func (i Installer) SetService(ctx context.Context, root, action string, timeout time.Duration) (Result, error) {
	l, err := operationLayout(root)
	if err != nil {
		return Result{}, err
	}
	if _, err = os.Stat(l.path("installer.json")); errors.Is(err, fs.ErrNotExist) {
		return Result{}, failure("NOT_INSTALLED", 2, "%s has no installer.json", l.root)
	} else if err != nil {
		return Result{}, err
	}
	unlock, err := acquire(l)
	if err != nil {
		return Result{}, err
	}
	defer unlock()
	s, _, ep, err := load(l)
	if err != nil {
		return Result{}, err
	}
	p := i.manager(s.ServiceManager)
	switch action {
	case "stop":
		if err = p.stop(ctx, l, s.Name); err != nil {
			return Result{}, fail("STOP_FAILED", 1, err)
		}
		s.Managed = false
	case "start", "restart":
		if s.Pending != nil {
			return Result{}, failure("OPERATION_PENDING", 2, "an interrupted %s requires rollback first", s.Pending.Action)
		}
		if err = verifyCurrent(l, s.Current); err != nil {
			return Result{}, err
		}
		if pm, ok := p.(pm2); ok {
			if err = pm.check(ctx, l); err != nil {
				return Result{}, err
			}
		}
		proc, err := p.owned(ctx, l, s.Name)
		if err != nil {
			return Result{}, err
		}
		if action == "restart" || proc == nil || proc.Status != "online" || !healthy(ctx, ep) {
			if err = p.stop(ctx, l, s.Name); err != nil {
				return Result{}, fail("STOP_FAILED", 1, err)
			}
			if err = p.start(ctx, l, s.Name, ep, timeout); err != nil {
				return Result{}, fail("START_FAILED", 1, err)
			}
		}
		s.Managed = true
	default:
		return Result{}, failure("INVALID_USAGE", 2, "unknown service action %q", action)
	}
	if err = saveState(l, s); err != nil {
		return Result{}, err
	}
	result := baseResult(l, s, ep)
	result.Action, result.Healthy = action, s.Managed
	result.Process, err = p.owned(ctx, l, s.Name)
	return result, err
}

func (i Installer) Status(ctx context.Context, root string) (Result, error) {
	l, err := operationLayout(root)
	if err != nil {
		return Result{}, err
	}
	s, _, ep, err := load(l)
	if err != nil {
		return Result{}, err
	}
	result := baseResult(l, s, ep)
	result.Action = "status"
	result.Healthy = healthy(ctx, ep)
	result.Process, err = i.manager(s.ServiceManager).owned(ctx, l, s.Name)
	if err != nil {
		result.Warnings = append(result.Warnings, fmt.Sprintf("%s process state is unavailable: %v", s.ServiceManager, err))
	}
	result.CurrentLink, _ = os.Readlink(l.path("current"))
	if entries, err := os.ReadDir(l.path("backups")); err == nil {
		for _, entry := range entries {
			if entry.IsDir() && !strings.HasPrefix(entry.Name(), ".") {
				result.Backups = append(result.Backups, entry.Name())
			}
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		result.Warnings = append(result.Warnings, fmt.Sprintf("backup list is unavailable: %v", err))
	}
	if s.Pending != nil {
		result.Warnings = append(result.Warnings, "Interrupted "+s.Pending.Action+" requires rollback.")
	}
	if err = verifyCurrent(l, s.Current); err != nil {
		result.Warnings = append(result.Warnings, err.Error())
	}
	for _, r := range s.Releases {
		rs := ReleaseStatus{Release: r}
		err := filepath.WalkDir(l.release(r.ID), func(_ string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.Type().IsRegular() {
				info, err := d.Info()
				if err != nil {
					return err
				}
				rs.Bytes += info.Size()
			}
			return nil
		})
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return Result{}, err
		}
		rs.Present, rs.Compatible = err == nil, checkRelease(l, r, s.AppName) == nil
		result.Releases = append(result.Releases, rs)
	}
	return result, nil
}
