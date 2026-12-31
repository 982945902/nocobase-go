package application

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"

	"nocobase.local/server/internal/backup"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/migration"
	"nocobase.local/server/internal/serverplugins"
	"nocobase.local/server/internal/stockdb"
	"nocobase.local/server/internal/stockdb/snapshot"
	"nocobase.local/server/internal/stockmysql"
	"nocobase.local/server/internal/stockoracle"
	"nocobase.local/server/internal/stockpg"
	"nocobase.local/server/internal/stockseeds"
)

// PreviewUpgrade evaluates the target release's sources against its configured database history.
func PreviewUpgrade(ctx context.Context, cfg config.Config) (result migration.Preview, err error) {
	runner, stock, close, err := maintenanceRunner(ctx, cfg, true)
	if err != nil {
		return result, err
	}
	defer func() { err = errors.Join(err, close()) }()
	return runner.Preview(ctx, stock)
}

// RepairUpgrade updates only the exact checksum changes approved during upgrade preflight.
func RepairUpgrade(ctx context.Context, cfg config.Config, approved []migration.Change) (err error) {
	release, err := backup.EnterRunningApplication(ctx, cfg.Paths.Storage)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, release()) }()
	runner, stock, close, err := maintenanceRunner(ctx, cfg, false)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, close()) }()
	return runner.RepairApproved(ctx, stock, approved)
}

func maintenanceRunner(ctx context.Context, cfg config.Config, preview bool) (*migration.Runner, []migration.Source, func() error, error) {
	var catalog []snapshot.Migration
	var err error
	switch cfg.Database.Dialect {
	case "sqlite":
		catalog, err = stockdb.MigrationCatalog()
	case "postgres":
		catalog, err = stockpg.MigrationCatalog()
	case "mysql", "mariadb":
		catalog, err = stockmysql.MigrationCatalog()
	case "oracle":
		catalog, err = stockoracle.MigrationCatalog()
	default:
		return nil, nil, nil, fmt.Errorf("unsupported primary database dialect %q", cfg.Database.Dialect)
	}
	if err != nil {
		return nil, nil, nil, err
	}
	profile := snapshot.Profile{Organization: cfg.HasPlugin("organization")}
	catalog = profile.Migrations(catalog)
	stock := make([]migration.Source, 0, len(catalog))
	for _, m := range catalog {
		stock = append(stock, migration.Source{PackageName: m.Package, Name: m.Name, Checksum: m.Checksum})
	}
	var db *sql.DB
	var close func() error
	if preview && cfg.Database.Dialect == "sqlite" {
		name := cfg.Database.Filename
		dsn := ":memory:"
		if name != ":memory:" {
			if name == "" {
				return nil, nil, nil, fmt.Errorf("SQLite filename is required")
			}
			if _, err = os.Stat(name); err == nil {
				dsn = (&url.URL{Scheme: "file", Path: name, RawQuery: "mode=ro&_pragma=busy_timeout(5000)"}).String()
			} else if !errors.Is(err, fs.ErrNotExist) {
				return nil, nil, nil, err
			}
		}
		db, err = sql.Open("sqlite", dsn)
		if err != nil {
			return nil, nil, nil, err
		}
		close = db.Close
	} else {
		if !preview && cfg.Database.Dialect == "sqlite" {
			if _, err = os.Stat(cfg.Database.Filename); err != nil {
				return nil, nil, nil, err
			}
		}
		manager, err := database.NewManager(cfg.Database, cfg.Paths.Storage)
		if err != nil {
			return nil, nil, nil, err
		}
		db, err = manager.Open(ctx, "")
		if err != nil {
			return nil, nil, nil, errors.Join(err, manager.Close())
		}
		close = manager.Close
	}
	tasks := serverplugins.NativeMigrations(cfg)
	custom, err := serverplugins.Tasks(cfg.Paths.Code, db)
	if err != nil {
		return nil, nil, nil, errors.Join(err, close())
	}
	runner, err := migration.New(db, migration.Options{Migrations: append(tasks, custom.Migrations...), Seeds: append(stockseeds.Seeds(cfg), custom.Seeds...), OnChecksumMismatch: migration.Error, OnMissingSource: migration.Error})
	if err != nil {
		return nil, nil, nil, errors.Join(err, close())
	}
	return runner, stock, close, nil
}
