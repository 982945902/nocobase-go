package backup

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"nocobase.local/server/internal/backup/lease"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/drive"
	"nocobase.local/server/internal/jobs"
	"nocobase.local/server/internal/queue"
	"nocobase.local/server/internal/secrets"
	"nocobase.local/server/internal/serverplugins"
	"nocobase.local/server/internal/stockdb"
	"nocobase.local/server/internal/stockdb/snapshot"
	"nocobase.local/server/internal/stockmysql"
	"nocobase.local/server/internal/stockpg"
)

type appBackupConfig struct {
	Disks       map[string]struct{ ExcludePaths []string }
	Connections map[string]struct {
		TLS *struct{ Mode, CAFile string }
	}
	FileReferences []struct {
		Connection string
		FileReferenceSource
	}
	Tools Tools
}

// AppTarget resolves the release identity, configured storage, and runtime guards.
// Tenant mode limits the default PostgreSQL connection to its configured schema.
func AppTarget(cfg config.Config, tenant bool) (Target, error) {
	return appTarget(cfg, tenant, false)
}

// AppFilesTarget resolves Drive configuration without preparing database connections.
func AppFilesTarget(cfg config.Config, tenant bool) (Target, error) {
	return appTarget(cfg, tenant, true)
}

func appTarget(cfg config.Config, tenant, filesOnly bool) (Target, error) {
	var prefs appBackupConfig
	if value := cfg.Setting("backup").Value; value != nil {
		data, err := json.Marshal(value)
		if err != nil {
			return Target{}, err
		}
		if err = json.Unmarshal(data, &prefs); err != nil {
			return Target{}, failure("BACKUP_INVALID_TARGET", "Invalid application backup settings.", err)
		}
	}
	pub, _ := cfg.RuntimeConfig().Public["app"].(map[string]any)
	version, _ := pub["version"].(string)
	if version == "" {
		return Target{}, problem("BACKUP_APP_VERSION_MISSING", "The application package manifest must declare its version.")
	}
	t := Target{AppName: cfg.App.Name, AppVersion: version, Tools: prefs.Tools}
	for _, executable := range []*string{&t.Tools.PgDump, &t.Tools.PgRestore, &t.Tools.Psql, &t.Tools.MysqlDump, &t.Tools.Mysql, &t.Tools.MariadbDump, &t.Tools.Mariadb} {
		if strings.ContainsAny(*executable, `/\`) && !filepath.IsAbs(*executable) {
			*executable = filepath.Join(cfg.Paths.Root, *executable)
		}
	}
	var conn []Connection
	if !filesOnly {
		var err error
		conn, err = appConnections(cfg, prefs, tenant)
		if err != nil {
			return Target{}, err
		}
		t.Connections = conn
	}
	keys, err := secrets.Fingerprint(cfg.SecretKeys, "nocobase/backup/fingerprint")
	if err != nil {
		return Target{}, err
	}
	for _, key := range cfg.SecretKeys {
		t.KeyFingerprints = append(t.KeyFingerprints, Fingerprint{Version: strconv.Itoa(key.Version), Fingerprint: keys[key.Version]})
	}
	t.SkipPaths = protectedAppPaths(cfg)
	if filesOnly {
		for _, definition := range cfg.Database.Connections {
			if definition["dialect"] != "sqlite" {
				continue
			}
			file, _ := definition["database"].(string)
			if file == "" {
				file, _ = definition["filename"].(string)
			}
			if file != "" && file != ":memory:" {
				file = databaseFile(cfg.Paths.Storage, file)
				for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
					t.SkipPaths = append(t.SkipPaths, file+suffix)
				}
			}
		}
	}
	jobDirs, err := jobs.PersistencePaths(cfg)
	if err != nil {
		return Target{}, err
	}
	queueDirs, err := queue.PersistencePaths(cfg.Setting("queue").Value, queue.Defaults{AppName: cfg.App.Name, StoragePath: filepath.Join(cfg.Paths.Storage, "queue"), NodeEnv: cfg.NodeEnv()})
	if err != nil {
		return Target{}, err
	}
	t.SkipPaths = append(t.SkipPaths, jobDirs...)
	t.SkipPaths = append(t.SkipPaths, queueDirs...)
	if err = applyDrive(&t, drive.New(cfg, nil), prefs); err != nil {
		return Target{}, err
	}
	var listener func(context.Context) bool
	if !tenant {
		listener = runningListener(cfg.Server.Host, cfg.Server.Port, cfg.App.Name, cfg.App.PublicBasePath)
	}
	t.WithStoppedApp = func(ctx context.Context, operation func() error) error {
		return guardStopped(ctx, cfg.Paths.Storage, listener, conn, operation)
	}
	t.withStoppedFiles = func(ctx context.Context, operation func() error) error {
		return guardStopped(ctx, cfg.Paths.Storage, listener, nil, operation)
	}
	t.WithRunningApp = func(ctx context.Context, operation func() error) error {
		release, err := EnterRunningApplication(ctx, cfg.Paths.Storage)
		if err != nil {
			return err
		}
		defer release()
		return operation()
	}
	if filesOnly {
		return t, nil
	}
	t.Refresh = func(ctx context.Context, target *Target) error {
		if cfg.StoreEnabled() && cfg.Database.Name != "none" {
			if cfg.Database.Dialect == "sqlite" {
				if cfg.Database.Filename == ":memory:" {
					return nil
				}
				if _, err := os.Stat(cfg.Database.Filename); errors.Is(err, os.ErrNotExist) {
					return nil
				} else if err != nil {
					return err
				}
			}
			var db *sql.DB
			var err error
			main := slices.IndexFunc(conn, func(c Connection) bool { return c.Name == cfg.Database.Name })
			if main >= 0 && conn[main].Dialect == "mysql" {
				db, err = mysqlDB(conn[main])
				if err != nil {
					return err
				}
				defer db.Close()
			} else {
				manager, err := database.NewManager(cfg.Database, cfg.Paths.Storage)
				if err != nil {
					return err
				}
				defer manager.Close()
				db, err = manager.Open(ctx, "")
				if err != nil {
					return err
				}
			}
			service := drive.New(cfg, db)
			if err := service.Initialize(ctx); err != nil {
				return err
			}
			return applyDrive(target, service, prefs)
		}
		return nil
	}
	return t, nil
}

func applyDrive(target *Target, service *drive.Service, prefs appBackupConfig) error {
	views, err := service.BackupDisks()
	if err != nil {
		return err
	}
	disks := make([]Disk, 0, len(views))
	seen := make(map[string]bool)
	for _, d := range views {
		if d.Driver == "custom" {
			return problem("BACKUP_DISK_METADATA_REQUIRED", "Drive disk %q needs a declarative storage configuration.", d.Name)
		}
		if _, ok := prefs.Disks[d.Name]; ok && d.Driver != "fs" {
			return problem("BACKUP_INVALID_TARGET", "Drive disk %q is not a filesystem disk.", d.Name)
		}
		disks = append(disks, Disk{Name: d.Name, Driver: d.Driver, Root: d.Root, Bucket: d.Bucket, ExcludePaths: prefs.Disks[d.Name].ExcludePaths})
		seen[d.Name] = true
	}
	for name := range prefs.Disks {
		if !seen[name] {
			return problem("BACKUP_INVALID_TARGET", "Unknown configured backup disk %q.", name)
		}
	}
	target.Disks = disks
	target.WithDeferredDeletes = deferDriveDeletes(disks)
	target.RemoteFileExists = func(ctx context.Context, ref FileReference) (bool, error) {
		if !seen[ref.Disk] {
			return true, nil
		}
		disk, err := service.Use(ref.Disk)
		if err != nil {
			return false, err
		}
		return disk.Exists(ctx, ref.Key)
	}
	return nil
}

func deferDriveDeletes(disks []Disk) func(context.Context, []string, func() error, func(string) string) error {
	return func(ctx context.Context, selected []string, operation func() error, _ func(string) string) error {
		roots := make(map[string]bool)
		for _, disk := range disks {
			if disk.Driver == "fs" {
				root, err := canonical(disk.Root)
				if err != nil {
					return err
				}
				roots[root] = false
			}
		}
		for _, name := range selected {
			for _, disk := range disks {
				if disk.Name != name {
					continue
				}
				root, err := canonical(disk.Root)
				if err != nil {
					return err
				}
				for other := range roots {
					_, contains := relativeBelow(root, other)
					_, nested := relativeBelow(other, root)
					if contains || nested {
						roots[other] = true
					}
				}
			}
		}
		for _, root := range sortedKeys(roots) {
			if !roots[root] {
				continue
			}
			info, err := os.Stat(root)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			if !info.IsDir() {
				return problem("BACKUP_INVALID_TARGET", "A filesystem disk root is not a directory.")
			}
			release, err := lease.Wait(ctx, lease.DeletionPath(root), false)
			if err != nil {
				return err
			}
			defer release()
		}
		return operation()
	}
}

func appConnections(cfg config.Config, prefs appBackupConfig, tenant bool) ([]Connection, error) {
	if cfg.Database.Name == "none" {
		return nil, nil
	}
	var list []Connection
	definitions := cfg.Database.Connections
	for _, name := range sortedKeys(definitions) {
		definition := definitions[name]
		var options struct {
			Dialect, Filename, Host, Database, Username, Password, SchemaManagement, SocketPath string
			Port                                                                                int
			Schema, SSL                                                                         any
			DriverOptions                                                                       map[string]any
		}
		data, err := json.Marshal(definition)
		if err != nil {
			return nil, err
		}
		if err = json.Unmarshal(data, &options); err != nil {
			return nil, failure("BACKUP_INVALID_TARGET", "Invalid backup database options.", err)
		}
		c := Connection{Name: name, Dialect: options.Dialect, Host: options.Host, Database: options.Database, Username: options.Username, Password: options.Password, Port: options.Port, SchemaManagement: options.SchemaManagement}
		if c.Dialect == "sqlite" {
			file := options.Database
			if file == "" {
				file = options.Filename
			}
			if file != "" {
				c.Filename = databaseFile(cfg.Paths.Storage, file)
			}
			c.MigrationCatalog = migrationCatalog(stockdb.MigrationCatalog)
		}
		if c.Dialect == "postgres" {
			c.MigrationSchema = firstSchema(options.Schema)
			if tenant && name == cfg.Database.Name {
				c.Schema = c.MigrationSchema
			}
			if name == cfg.Database.Name {
				c.MigrationCatalog = func(ctx context.Context) ([]Migration, error) {
					return postgresAppMigrations(ctx, cfg, c)
				}
			}
		}
		if c.Dialect == "mysql" || c.Dialect == "mariadb" {
			// The archive uses one dialect and records the actual server flavor separately.
			c.Dialect, c.SocketPath = "mysql", options.SocketPath
			retrieval := options.DriverOptions["allowPublicKeyRetrieval"]
			c.AllowPublicKeyRetrieval = retrieval == true || retrieval == "true"
			c.MigrationCatalog = migrationCatalog(stockmysql.MigrationCatalog)
		}
		if c.Dialect == "postgres" || c.Dialect == "mysql" {
			tls := prefs.Connections[name].TLS
			if tls != nil {
				c.TLSMode, c.TLSCAFile = tls.Mode, tls.CAFile
				if c.TLSMode != "require" && c.TLSMode != "verify-full" {
					return nil, problem("BACKUP_INVALID_TARGET", "Invalid backup TLS mode for database %q.", name)
				}
				if c.TLSCAFile != "" && !filepath.IsAbs(c.TLSCAFile) {
					c.TLSCAFile = filepath.Join(cfg.Paths.Root, c.TLSCAFile)
				}
			} else if ssl, ok := options.SSL.(map[string]any); ok {
				for key := range ssl {
					if key != "rejectUnauthorized" {
						return nil, problem("BACKUP_TLS_CONFIG_REQUIRED", "Set backup connection TLS options for database %q.", name)
					}
				}
				c.TLSMode = "verify-full"
				if ssl["rejectUnauthorized"] == false {
					c.TLSMode = "require"
				}
			} else if options.SSL == true {
				c.TLSMode = "verify-full"
			}
		}
		for _, ref := range prefs.FileReferences {
			connection := ref.Connection
			if connection == "" {
				connection = cfg.Database.Name
			}
			if name != connection {
				continue
			}
			if ref.Table == "" || ref.KeyColumn == "" || (ref.Disk == "") == (ref.DiskColumn == "") {
				return nil, problem("BACKUP_INVALID_TARGET", "Invalid file reference settings for database %q.", name)
			}
			c.FileReferences = append(c.FileReferences, ref.FileReferenceSource)
		}
		list = append(list, c)
	}
	return list, nil
}

func firstSchema(value any) string {
	switch v := value.(type) {
	case string:
		if v != "" {
			return v
		}
	case []any:
		if len(v) > 0 {
			if s, ok := v[0].(string); ok && s != "" {
				return s
			}
		}
	}
	return "public"
}

func postgresAppMigrations(ctx context.Context, cfg config.Config, c Connection) ([]Migration, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	stock, err := stockpg.MigrationCatalog()
	if err != nil {
		return nil, err
	}
	profile := snapshot.Profile{Organization: cfg.HasPlugin("organization")}
	stock = profile.Migrations(stock)
	db, err := postgresDB(c)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	custom, err := serverplugins.Tasks(cfg.Paths.Code, db)
	if err != nil {
		return nil, err
	}
	native := serverplugins.NativeMigrations(cfg)
	catalog := make([]Migration, 0, len(stock)+len(native)+len(custom.Migrations))
	for _, m := range stock {
		catalog = append(catalog, Migration{PackageName: m.Package, Name: m.Name, Checksum: m.Checksum})
	}
	for _, m := range native {
		catalog = append(catalog, Migration{PackageName: m.PackageName, Name: m.Name, Checksum: m.Checksum})
	}
	for _, m := range custom.Migrations {
		catalog = append(catalog, Migration{PackageName: m.PackageName, Name: m.Name, Checksum: m.Checksum})
	}
	return catalog, nil
}

func migrationCatalog(load func() ([]snapshot.Migration, error)) func(context.Context) ([]Migration, error) {
	return func(ctx context.Context) ([]Migration, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		catalog, err := load()
		if err != nil {
			return nil, err
		}
		result := make([]Migration, 0, len(catalog))
		for _, m := range catalog {
			result = append(result, Migration{PackageName: m.Package, Name: m.Name, Checksum: m.Checksum})
		}
		return result, nil
	}
}

func protectedAppPaths(cfg config.Config) []string {
	var paths []string
	for _, root := range []string{cfg.Paths.Root, cfg.Paths.Config} {
		if root == "" {
			continue
		}
		for _, name := range []string{".env", ".env.local", ".env.production", ".env.production.local", ".env.development", ".env.development.local", ".env.test", ".env.test.local", "config.yml", "config.yaml", "config.json", "config.toml"} {
			paths = append(paths, filepath.Join(root, name))
		}
	}
	if cfg.ConfigFile != "" {
		paths = append(paths, cfg.ConfigFile)
	}
	for _, name := range []string{"jobs", "queue", "sessions", "logs", "snowflake", "deployment/hosts", ".dev-server.lock"} {
		paths = append(paths, filepath.Join(cfg.Paths.Storage, name))
	}
	return paths
}
