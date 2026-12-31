package migration

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sijms/go-ora/v2/network"
)

type oracleHistoryShape struct {
	exists, withPackage, withStatus bool
}

func (r *Runner) oracleHistoryShapes(ctx context.Context) ([2]oracleHistoryShape, error) {
	var shapes [2]oracleHistoryShape
	rows, err := r.db.QueryContext(ctx, `SELECT t.table_name,
		COUNT(CASE WHEN c.column_name = 'package_name' THEN 1 END),
		COUNT(CASE WHEN c.column_name = 'status' THEN 1 END)
		FROM all_tables t LEFT JOIN all_tab_columns c ON c.owner = t.owner AND c.table_name = t.table_name
			AND c.column_name IN ('package_name', 'status')
		WHERE t.owner = SYS_CONTEXT('USERENV', 'CURRENT_SCHEMA') AND t.table_name IN (?, ?)
		GROUP BY t.table_name`, r.migrationLedger.table, r.seedLedger.table)
	if err != nil {
		return shapes, err
	}
	defer rows.Close()
	for rows.Next() {
		var table string
		shape := oracleHistoryShape{exists: true}
		if err := rows.Scan(&table, &shape.withPackage, &shape.withStatus); err != nil {
			return shapes, err
		}
		index := 0
		if table == r.seedLedger.table {
			index = 1
		}
		shapes[index] = shape
	}
	return shapes, rows.Err()
}

// Oracle gives one statement a consistent SCN across both tables. A read-only
// transaction can raise ORA-01466 when a ledger has just been altered.
func (r *Runner) readOraclePlanHistories(ctx context.Context) ([]HistoryRecord, []HistoryRecord, error) {
	shapes, err := r.oracleHistoryShapes(ctx)
	if err != nil {
		return nil, nil, err
	}
	for range 3 {
		history, queryErr := r.queryOraclePlanHistories(ctx, shapes)
		if queryErr != nil && !oracleError(queryErr, 904) && !oracleError(queryErr, 942) && !oracleError(queryErr, 1466) {
			return nil, nil, queryErr
		}
		current, err := r.oracleHistoryShapes(ctx)
		if err != nil {
			return nil, nil, err
		}
		if shapes == current {
			return history[0], history[1], queryErr
		}
		shapes = current
	}
	return nil, nil, fmt.Errorf("Oracle task history schema changed during preview")
}

func (r *Runner) queryOraclePlanHistories(ctx context.Context, shapes [2]oracleHistoryShape) ([2][]HistoryRecord, error) {
	var history [2][]HistoryRecord
	var queries []string
	for index, l := range [2]ledger{r.migrationLedger, r.seedLedger} {
		if shape := shapes[index]; shape.exists {
			query := fmt.Sprintf(`SELECT %d, h.* FROM (%s) h`, index, l.historySelect(shape.withPackage, shape.withStatus))
			queries = append(queries, query)
		}
	}
	if len(queries) == 0 {
		return history, nil
	}
	rows, err := r.db.QueryContext(ctx, strings.Join(queries, ` UNION ALL `)+` ORDER BY 1, 2`)
	if err != nil {
		return history, err
	}
	defer rows.Close()
	for rows.Next() {
		var index int
		var record HistoryRecord
		if err := scanHistory(rows, &record, &index); err != nil {
			return history, err
		}
		history[index] = append(history[index], record)
	}
	return history, rows.Err()
}

func oracleError(err error, number int) bool {
	var coded *network.OracleError
	return errors.As(err, &coded) && coded.ErrCode == number
}

func mssqlError(err error, number int32) bool {
	var coded interface{ SQLErrorNumber() int32 }
	return errors.As(err, &coded) && coded.SQLErrorNumber() == number
}

func (l ledger) nativeClock() string {
	if l.oracle {
		return "SYSTIMESTAMP"
	}
	if l.mssql {
		return "SYSUTCDATETIME()"
	}
	return ""
}

func (l ledger) implicitDDL() bool {
	return l.mysql || l.oracle
}

func nativeLockBusy(err error) bool {
	return oracleError(err, 54) || oracleError(err, 60) || oracleError(err, 30006) ||
		mssqlError(err, 1205) || mssqlError(err, 1222)
}

func (l lease) acquireNative(ctx context.Context, holder *string) error {
	state, err := l.readLockRow(ctx, l.db, false)
	if err != nil {
		return err
	}
	c, table, clock := l.column, l.identifier(l.lock), l.nativeClock()
	columns := []string{c("id"), c("locked_by"), c("locked_at"), c("heartbeat_at")}
	if state == nil {
		_, err = l.db.ExecContext(ctx, `INSERT INTO `+table+` (`+strings.Join(columns, ", ")+`) VALUES (1, ?, `+clock+`, `+clock+`)`, l.owner)
		if oracleError(err, 1) || mssqlError(err, 2627) || mssqlError(err, 2601) {
			return errLockHeld
		}
		return err
	}
	*holder = state.LockedBy
	if !state.Expired {
		return errLockHeld
	}
	cutoff := `SYSTIMESTAMP + NUMTODSINTERVAL(?, 'SECOND')`
	if l.mssql {
		cutoff = `DATEADD(second, ?, SYSUTCDATETIME())`
	}
	result, err := l.db.ExecContext(ctx, `UPDATE `+table+` SET `+c("locked_by")+` = ?, `+
		c("locked_at")+` = `+clock+`, `+c("heartbeat_at")+` = `+clock+` WHERE `+c("id")+` = 1 AND `+
		c("locked_by")+` = ? AND COALESCE(`+c("heartbeat_at")+`, `+c("locked_at")+`) < `+cutoff,
		l.owner, state.LockedBy, -int(leaseExpiry/time.Second))
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err == nil && count == 0 {
		return errLockHeld
	}
	return err
}

func (l lease) createNativeLock(ctx context.Context, conn Conn) error {
	c, table, date := l.column, l.identifier(l.lock), l.dateType()
	constraint := l.lock + "_pkey"
	if l.oracle {
		constraint = oracleObjectName(l.lock, "pkey")
	}
	key := `PRIMARY KEY (` + c("id") + `)`
	if utf8.RuneCountInString(constraint) <= 128 {
		key = `CONSTRAINT ` + l.identifier(constraint) + ` ` + key
	}
	_, err := conn.ExecContext(ctx, `CREATE TABLE `+table+` (`+c("id")+` integer NOT NULL, `+
		c("locked_by")+` `+l.stringType()+`(191) NOT NULL, `+c("locked_at")+` `+date+` NOT NULL, `+
		c("heartbeat_at")+` `+date+` NULL, `+key+`)`)
	if oracleError(err, 955) || mssqlError(err, 2714) {
		exists, readErr := l.tableExists(ctx, conn, l.lock)
		if readErr != nil {
			return readErr
		}
		if exists {
			return l.addNativeColumn(ctx, conn, l.lock, "heartbeat_at", date+" NULL")
		}
	}
	return err
}

func (l ledger) stringType() string {
	if l.oracle {
		return "varchar2"
	}
	return "nvarchar"
}

func (l ledger) ensureNative(ctx context.Context, conn Conn) error {
	c, table := l.column, l.identifier(l.table)
	text := l.stringType()
	exists, err := l.tableExists(ctx, conn, l.table)
	if err != nil {
		return err
	}
	if !exists {
		id := `integer NOT NULL PRIMARY KEY`
		unique := `, CONSTRAINT ` + l.identifier(oracleObjectName(l.table, "name_unique")) + ` UNIQUE (` + c("name") + `)`
		if l.mssql {
			id, unique = `int IDENTITY(1,1) NOT NULL PRIMARY KEY`, ""
		}
		batch, status := `, `+c("batch")+` integer NOT NULL`, ""
		if l.seed {
			batch, status = "", `, `+c("status")+` `+text+`(16) NULL`
		}
		_, err = conn.ExecContext(ctx, `CREATE TABLE `+table+` (`+c("id")+` `+id+`, `+
			c("package_name")+` `+text+`(191) NOT NULL, `+c("name")+` `+text+`(191) NOT NULL`+batch+`, `+
			c("checksum")+` `+text+`(128) NOT NULL, `+c("executed_at")+` `+l.dateType()+` NOT NULL, `+
			c("duration_ms")+` integer NULL`+status+unique+`)`)
		if err != nil {
			return err
		}
		if l.mssql {
			index := l.table + "_name_unique"
			if utf8.RuneCountInString(index) > 128 {
				// An index name is local to its table in SQL Server.
				index = "name_unique"
			}
			_, err = conn.ExecContext(ctx, `CREATE UNIQUE INDEX `+l.identifier(index)+` ON `+table+` (`+c("name")+`) WHERE `+c("name")+` IS NOT NULL`)
			return err
		}
	}
	if l.oracle {
		if err := l.ensureOracleSequence(ctx, conn); err != nil {
			return err
		}
	}
	if !exists {
		return nil
	}
	pkg := text + `(191) DEFAULT 'app' NOT NULL`
	if l.mssql {
		constraint := l.table + "_package_name_default"
		pkg = text + `(191) NOT NULL DEFAULT 'app'`
		if utf8.RuneCountInString(constraint) <= 128 {
			pkg = text + `(191) NOT NULL CONSTRAINT ` + l.identifier(constraint) + ` DEFAULT 'app'`
		}
	}
	if err := l.addNativeColumn(ctx, conn, l.table, "package_name", pkg); err != nil {
		return err
	}
	if l.seed {
		return l.addNativeColumn(ctx, conn, l.table, "status", text+`(16) NULL`)
	}
	return nil
}

func (l ledger) addNativeColumn(ctx context.Context, conn Conn, table, column, definition string) error {
	present, err := l.hasColumn(ctx, conn, table, column)
	if err != nil || present {
		return err
	}
	_, err = conn.ExecContext(ctx, `ALTER TABLE `+l.identifier(table)+` ADD `+l.column(column)+` `+definition)
	if oracleError(err, 1430) || mssqlError(err, 2705) {
		present, readErr := l.hasColumn(ctx, conn, table, column)
		if readErr != nil || present {
			return readErr
		}
	}
	return err
}

func oracleObjectName(table, suffix string) string {
	name := strings.ToLower(strings.NewReplacer(".", "_", "-", "_").Replace(table) + "_" + suffix)
	if len(name) <= 128 {
		return name
	}
	// Knex hashes generated Oracle object names when they exceed the limit.
	digest := sha1.Sum([]byte(name))
	return base64.RawStdEncoding.EncodeToString(digest[:])
}

func (l ledger) ensureOracleSequence(ctx context.Context, conn Conn) error {
	trigger := oracleObjectName(l.table, "autoinc_trg")
	var generated int
	err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM all_tab_columns
		WHERE owner = SYS_CONTEXT('USERENV', 'CURRENT_SCHEMA') AND table_name = ? AND column_name = 'id'
		AND (identity_column = 'YES' OR default_length > 0 OR EXISTS (
			SELECT 1 FROM all_triggers t WHERE t.owner = SYS_CONTEXT('USERENV', 'CURRENT_SCHEMA')
			AND t.table_owner = t.owner AND t.table_name = all_tab_columns.table_name AND t.trigger_name = ?))`, l.table, trigger).Scan(&generated)
	if err != nil || generated != 0 {
		return err
	}
	sequence := oracleObjectName(l.table, "seq")
	var exists bool
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM all_sequences WHERE sequence_owner = SYS_CONTEXT('USERENV', 'CURRENT_SCHEMA') AND sequence_name = ?`, sequence).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		if _, err := conn.ExecContext(ctx, `CREATE SEQUENCE `+l.identifier(sequence)); err != nil {
			return err
		}
	}
	// The stock trigger skips IDs assigned manually while loading history.
	table := l.identifier(l.table)
	_, err = conn.ExecContext(ctx, `CREATE OR REPLACE TRIGGER `+l.identifier(trigger)+`
		BEFORE INSERT ON `+table+` FOR EACH ROW
		DECLARE present NUMBER := 1;
		BEGIN
			IF :NEW."id" IS NULL THEN
				WHILE present >= 1 LOOP
					SELECT `+l.identifier(sequence)+`.NEXTVAL INTO :NEW."id" FROM dual;
					SELECT COUNT(*) INTO present FROM `+table+` WHERE "id" = :NEW."id";
				END LOOP;
			END IF;
		END;`)
	return err
}
