package migration

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
)

const (
	executed         = "executed"
	skipped          = "skipped"
	checksumMismatch = "checksum-mismatch"
	missingSource    = "missing-source"
)

type ledger struct {
	table    string
	lock     string
	seed     bool
	postgres bool
	mysql    bool
	oracle   bool
	mssql    bool
}

func identifier(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func (l ledger) identifier(name string) string {
	if l.mysql {
		return "`" + strings.ReplaceAll(name, "`", "``") + "`"
	}
	if l.mssql {
		return "[" + strings.ReplaceAll(name, "]", "]]") + "]"
	}
	return identifier(name)
}

func (l ledger) column(name string) string {
	if l.oracle || l.mssql {
		return l.identifier(name)
	}
	return name
}

func mysqlError(err error, number uint16) bool {
	var coded *mysql.MySQLError
	return errors.As(err, &coded) && coded.Number == number
}

func (l ledger) tableEngine() string {
	if l.mysql {
		return " ENGINE=InnoDB"
	}
	return ""
}

func (l ledger) tableExists(ctx context.Context, conn Conn, name string) (bool, error) {
	query := `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type = 'table' AND name = ? COLLATE NOCASE)`
	if l.postgres {
		query = `SELECT EXISTS(SELECT 1 FROM pg_catalog.pg_class WHERE oid = pg_catalog.to_regclass(?) AND relkind IN ('r', 'p'))`
		name = l.identifier(name)
	} else if l.mysql {
		query = `SELECT EXISTS(SELECT 1 FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ? AND table_type = 'BASE TABLE')`
	} else if l.oracle {
		query = `SELECT COUNT(*) FROM all_tables WHERE owner = SYS_CONTEXT('USERENV', 'CURRENT_SCHEMA') AND table_name = ?`
	} else if l.mssql {
		query = `SELECT COUNT(*) FROM sys.tables WHERE object_id = OBJECT_ID(?, 'U')`
		name = l.identifier(name)
	}
	var exists bool
	err := conn.QueryRowContext(ctx, query, name).Scan(&exists)
	return exists, err
}

func (l ledger) hasColumn(ctx context.Context, conn Conn, table, column string) (bool, error) {
	query := `SELECT EXISTS(SELECT 1 FROM pragma_table_info(?) WHERE name = ? COLLATE NOCASE)`
	if l.postgres {
		query = `SELECT EXISTS(SELECT 1 FROM pg_catalog.pg_attribute WHERE attrelid = pg_catalog.to_regclass(?) AND attname = ? AND attnum > 0 AND NOT attisdropped)`
		table = l.identifier(table)
	} else if l.mysql {
		query = `SELECT EXISTS(SELECT 1 FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = ? AND column_name = ?)`
	} else if l.oracle {
		query = `SELECT COUNT(*) FROM all_tab_columns WHERE owner = SYS_CONTEXT('USERENV', 'CURRENT_SCHEMA') AND table_name = ? AND column_name = ?`
	} else if l.mssql {
		query = `SELECT COUNT(*) FROM sys.columns WHERE object_id = OBJECT_ID(?, 'U') AND name = ?`
		table = l.identifier(table)
	}
	var exists bool
	err := conn.QueryRowContext(ctx, query, table, column).Scan(&exists)
	return exists, err
}

func (l ledger) dateType() string {
	if l.postgres {
		return "timestamptz"
	}
	if l.oracle {
		return "timestamp with local time zone"
	}
	if l.mssql {
		return "datetime2"
	}
	return "datetime"
}

func (l ledger) dateColumn(column string) string {
	if l.oracle {
		return `TO_CHAR(SYS_EXTRACT_UTC(CAST(` + l.column(column) + ` AS TIMESTAMP WITH TIME ZONE)), 'YYYY-MM-DD"T"HH24:MI:SS.FF6"Z"')`
	}
	if l.postgres || l.mysql || l.mssql {
		return l.column(column)
	}
	// SQLite's unary + disables the driver's DATETIME conversion.
	return "+" + column
}

func (l ledger) timestamp(at time.Time) any {
	if l.postgres {
		return at.UTC()
	}
	if l.mysql {
		// DATETIME is timezone-free. Persist UTC independently of the client location.
		return at.UTC().Format("2006-01-02 15:04:05")
	}
	return at.UnixMilli()
}

func (l ledger) ensure(ctx context.Context, conn Conn) error {
	if l.oracle || l.mssql {
		return l.ensureNative(ctx, conn)
	}
	table := l.identifier(l.table)
	batch, status := `batch integer NOT NULL,`, ""
	if l.seed {
		batch, status = "", `, status varchar(16)`
	}
	exists, err := l.tableExists(ctx, conn, l.table)
	if err != nil {
		return err
	}
	if !exists {
		id := `integer PRIMARY KEY AUTOINCREMENT`
		nameConstraint := `UNIQUE`
		if l.postgres {
			id = `serial PRIMARY KEY`
			if name := l.table + "_name_unique"; len(name) <= 63 {
				nameConstraint = `CONSTRAINT ` + identifier(name) + ` UNIQUE`
			}
		} else if l.mysql {
			id = `integer unsigned NOT NULL AUTO_INCREMENT PRIMARY KEY`
		}
		_, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS `+table+` (
			id `+id+`,
			package_name varchar(191) NOT NULL,
			name varchar(191) NOT NULL `+nameConstraint+`,
			`+batch+`
			checksum varchar(128) NOT NULL,
			executed_at `+l.dateType()+` NOT NULL,
			duration_ms integer`+status+`)`+l.tableEngine())
		return err
	}
	present, err := l.hasColumn(ctx, conn, l.table, "package_name")
	if err != nil {
		return err
	}
	if !present {
		if _, err := conn.ExecContext(ctx, `ALTER TABLE `+table+` ADD COLUMN package_name varchar(191) NOT NULL DEFAULT 'app'`); err != nil {
			return err
		}
	}
	if l.seed {
		present, err = l.hasColumn(ctx, conn, l.table, "status")
		if err != nil {
			return err
		}
		if !present {
			_, err = conn.ExecContext(ctx, `ALTER TABLE `+table+` ADD COLUMN status varchar(16)`)
		}
	}
	return err
}

func (l ledger) read(ctx context.Context, conn Conn) ([]HistoryRecord, error) {
	history := []HistoryRecord{}
	exists, err := l.tableExists(ctx, conn, l.table)
	if err != nil || !exists {
		return history, err
	}
	withPackage, err := l.hasColumn(ctx, conn, l.table, "package_name")
	if err != nil {
		return nil, err
	}
	var withStatus bool
	if l.seed {
		withStatus, err = l.hasColumn(ctx, conn, l.table, "status")
		if err != nil {
			return nil, err
		}
	}
	rows, err := conn.QueryContext(ctx, l.historySelect(withPackage, withStatus)+` ORDER BY `+l.column("id"))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var record HistoryRecord
		if err := scanHistory(rows, &record); err != nil {
			return nil, err
		}
		history = append(history, record)
	}
	return history, rows.Err()
}

func (l ledger) historySelect(withPackage, withStatus bool) string {
	c := l.column
	pkg := c("package_name")
	if !withPackage {
		pkg = `'app'`
	}
	batch, status := c("batch"), `''`
	if l.oracle {
		// Oracle treats an empty string as NULL, which cannot scan into string.
		status = `CAST(NULL AS VARCHAR2(1))`
	}
	if l.seed {
		batch, status = `0`, `'executed'`
		if withStatus {
			status = `CASE ` + c("status") + ` WHEN 'skipped' THEN 'skipped' ELSE 'executed' END`
		}
	}
	columns := []string{c("id"), pkg, c("name"), batch, c("checksum"), l.dateColumn("executed_at"), c("duration_ms"), status}
	return `SELECT ` + strings.Join(columns, ", ") + ` FROM ` + l.identifier(l.table)
}

func scanHistory(rows *sql.Rows, record *HistoryRecord, prefix ...any) error {
	var status sql.NullString
	err := rows.Scan(append(prefix, &record.ID, &record.PackageName, &record.Name, &record.Batch, &record.Checksum, &record.ExecutedAt, &record.DurationMs, &status)...)
	record.Status = status.String
	return err
}

func (l ledger) record(ctx context.Context, conn Conn, task Source, batch int, previous *HistoryRecord, started time.Time) error {
	clock := l.nativeClock()
	var recordedAt []any
	if clock == "" {
		clock = "?"
		recordedAt = append(recordedAt, l.timestamp(time.Now()))
	}
	recordedAt = append(recordedAt, time.Since(started).Milliseconds())
	table := l.identifier(l.table)
	c := l.column
	if previous != nil {
		args := append(append([]any{task.Checksum}, recordedAt...), previous.ID)
		result, err := conn.ExecContext(ctx, `UPDATE `+table+` SET `+c("checksum")+` = ?, `+c("executed_at")+` = `+clock+`, `+c("duration_ms")+` = ?, `+c("status")+` = 'executed' WHERE `+c("id")+` = ? AND `+c("status")+` = 'skipped'`, args...)
		return requireChanged(result, err, task.Name)
	}
	if l.seed {
		columns := []string{c("package_name"), c("name"), c("checksum"), c("executed_at"), c("duration_ms"), c("status")}
		args := append([]any{task.PackageName, task.Name, task.Checksum}, recordedAt...)
		_, err := conn.ExecContext(ctx, `INSERT INTO `+table+` (`+strings.Join(columns, ", ")+`) VALUES (?, ?, ?, `+clock+`, ?, 'executed')`, args...)
		return err
	}
	columns := []string{c("package_name"), c("name"), c("batch"), c("checksum"), c("executed_at"), c("duration_ms")}
	args := append([]any{task.PackageName, task.Name, batch, task.Checksum}, recordedAt...)
	_, err := conn.ExecContext(ctx, `INSERT INTO `+table+` (`+strings.Join(columns, ", ")+`) VALUES (?, ?, ?, ?, `+clock+`, ?)`, args...)
	return err
}

func (l ledger) remove(ctx context.Context, conn Conn, record HistoryRecord) error {
	result, err := conn.ExecContext(ctx, `DELETE FROM `+l.identifier(l.table)+` WHERE `+l.column("id")+` = ? AND `+l.column("name")+` = ?`, record.ID, record.Name)
	return requireChanged(result, err, record.Name)
}

func (l ledger) updateChecksums(ctx context.Context, conn Conn, updates []Warning) error {
	c := l.column
	for _, update := range updates {
		result, err := conn.ExecContext(ctx, `UPDATE `+l.identifier(l.table)+` SET `+c("checksum")+` = ? WHERE `+c("package_name")+` = ? AND `+c("name")+` = ? AND `+c("checksum")+` = ?`, update.SourceChecksum, update.PackageName, update.Name, update.RecordedChecksum)
		if err := requireChanged(result, err, update.Name); err != nil {
			return err
		}
	}
	return nil
}

func requireChanged(result sql.Result, err error, name string) error {
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err == nil && count != 1 {
		return fmt.Errorf("database task history changed while updating %q", name)
	}
	return err
}

func checksumChanges(sources map[string]Source, history []HistoryRecord) (mismatches []Warning, upgrades []Warning) {
	mismatches = []Warning{}
	for _, record := range history {
		task, found := sources[record.Name]
		if !found || record.Status == skipped || task.Checksum == record.Checksum {
			continue
		}
		change := Warning{
			Kind: checksumMismatch, PackageName: record.PackageName, Name: record.Name,
			RecordedChecksum: record.Checksum, SourceChecksum: task.Checksum,
		}
		if task.LegacyChecksum != "" && task.LegacyChecksum == record.Checksum && task.PackageName == record.PackageName {
			upgrades = append(upgrades, change)
		} else {
			mismatches = append(mismatches, change)
		}
	}
	return mismatches, upgrades
}

func mismatchError(kind string, warning Warning) error {
	return fmt.Errorf("executed %s %q checksum changed (package %q): recorded %s, source %s; run nocobase db repair after confirming the change", kind, warning.Name, warning.PackageName, warning.RecordedChecksum, warning.SourceChecksum)
}

func (r *Runner) History(ctx context.Context) ([]HistoryRecord, error) {
	return r.migrationLedger.read(ctx, r.db)
}

func (r *Runner) SeedHistory(ctx context.Context) ([]HistoryRecord, error) {
	return r.seedLedger.read(ctx, r.db)
}
