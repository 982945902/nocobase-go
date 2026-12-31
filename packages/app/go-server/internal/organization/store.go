package organization

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"github.com/sijms/go-ora/v2/network"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/migration"
)

type Department struct {
	ID       string  `json:"id"`
	Name     string  `json:"name"`
	ParentID *string `json:"parentId"`
	Sort     int     `json:"sort"`
	Status   string  `json:"status"`
}

type position struct {
	id, department, name, status string
	head, standard               bool
}
type assignment struct {
	id, user, position, start, created string
	primary                            bool
}
type memberFlags struct {
	Main bool `json:"isMain"`
	Head bool `json:"isHead"`
}
type UserDepartment struct {
	ID   string   `json:"id"`
	Name string   `json:"name"`
	Path []string `json:"path"`
	memberFlags
}

type directory struct {
	departments  map[string]Department
	children     map[string][]string
	positions    map[string]position
	byDepartment map[string][]position
	byUser       map[string][]*assignment
	byPosition   map[string][]*assignment
}

func walkRows(ctx context.Context, conn migration.Conn, query string, read func(*sql.Rows) error, args ...any) error {
	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err = read(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

func loadDepartments(ctx context.Context, conn migration.Conn) (*directory, error) {
	d := &directory{departments: map[string]Department{}, children: map[string][]string{}}
	err := walkRows(ctx, conn, `SELECT "id","name","parent_id","sort","status" FROM "organization_departments" ORDER BY "id"`, func(rows *sql.Rows) error {
		var dep Department
		if err := rows.Scan(&dep.ID, &dep.Name, &dep.ParentID, &dep.Sort, &dep.Status); err != nil {
			return err
		}
		d.departments[dep.ID] = dep
		parent := parentKey(dep.ParentID)
		d.children[parent] = append(d.children[parent], dep.ID)
		return nil
	})
	return d, err
}

func loadDirectory(ctx context.Context, conn migration.Conn) (*directory, error) {
	d, err := loadDepartments(ctx, conn)
	if err != nil {
		return nil, err
	}
	d.positions = map[string]position{}
	d.byDepartment = map[string][]position{}
	d.byUser = map[string][]*assignment{}
	d.byPosition = map[string][]*assignment{}
	err = walkRows(ctx, conn, `SELECT "id","department_id","name","status","is_head","is_default" FROM "organization_positions" ORDER BY "sort","id"`, func(rows *sql.Rows) error {
		var pos position
		if err := rows.Scan(&pos.id, &pos.department, &pos.name, &pos.status, &pos.head, &pos.standard); err != nil {
			return err
		}
		d.positions[pos.id] = pos
		d.byDepartment[pos.department] = append(d.byDepartment[pos.department], pos)
		return nil
	})
	if err != nil {
		return nil, err
	}
	err = walkRows(ctx, conn, `SELECT "id","user_id","position_id","start_date","created_at","is_primary" FROM "organization_assignments" WHERE "status"='active' ORDER BY "start_date","created_at","id"`, func(rows *sql.Rows) error {
		row := new(assignment)
		var started, created any
		if err := rows.Scan(&row.id, &row.user, &row.position, &started, &created, &row.primary); err != nil {
			return err
		}
		row.start, row.created = orderedDate(started), orderedDate(created)
		d.track(row)
		return nil
	})
	return d, err
}

const timestampFormat = "2006-01-02T15:04:05.000Z"

func orderedDate(value any) string {
	switch v := value.(type) {
	case time.Time:
		return v.UTC().Format(timestampFormat)
	case int64:
		return time.UnixMilli(v).UTC().Format(timestampFormat)
	case string:
		return v
	case []byte:
		return string(v)
	}
	return ""
}

func (d *directory) track(row *assignment) {
	d.byUser[row.user] = append(d.byUser[row.user], row)
	d.byPosition[row.position] = append(d.byPosition[row.position], row)
}

func parentKey(parent *string) string {
	if parent == nil {
		return ""
	}
	return *parent
}

func (d *directory) department(id string, active bool) (Department, error) {
	dep, ok := d.departments[id]
	if !ok || (active && dep.Status != "active") {
		message := "Department not found."
		if ok {
			message = "Active department not found."
		}
		return Department{}, failure(apierror.NotFoundStatus, "DEPARTMENT_NOT_FOUND", message)
	}
	return dep, nil
}

func (d *directory) ancestors(id string, visit func(Department)) {
	seen := map[string]bool{}
	for id != "" && !seen[id] {
		dep, ok := d.departments[id]
		if !ok {
			return
		}
		seen[id] = true
		visit(dep)
		id = parentKey(dep.ParentID)
	}
}

func (d *directory) path(id string) []string {
	path := []string{}
	d.ancestors(id, func(dep Department) { path = append(path, dep.Name) })
	slices.Reverse(path)
	return path
}

func (d *directory) descendants(roots []string, activeOnly bool) []string {
	ids := slices.Clone(roots)
	seen := map[string]bool{}
	for _, id := range roots {
		seen[id] = true
	}
	// The queue grows as children are discovered.
	for i := 0; i < len(ids); i++ {
		for _, id := range d.children[ids[i]] {
			if seen[id] || (activeOnly && d.departments[id].Status != "active") {
				continue
			}
			seen[id] = true
			ids = append(ids, id)
		}
	}
	return ids
}

func departmentOrder(a, b Department) int {
	if a.Sort != b.Sort {
		if a.Sort < b.Sort {
			return -1
		}
		return 1
	}
	if order := compareNames(a.Name, b.Name); order != 0 {
		return order
	}
	return strings.Compare(a.ID, b.ID)
}

func (d *directory) sortedDepartments() []Department {
	out := slices.Collect(maps.Values(d.departments))
	slices.SortFunc(out, departmentOrder)
	return out
}

func (d *directory) membershipFlags(user string) map[string]memberFlags {
	flags := map[string]memberFlags{}
	for _, row := range d.byUser[user] {
		pos := d.positions[row.position]
		if pos.status != "active" || d.departments[pos.department].Status != "active" {
			continue
		}
		current := flags[pos.department]
		current.Main = current.Main || row.primary
		current.Head = current.Head || pos.head
		flags[pos.department] = current
	}
	return flags
}

func (d *directory) memberships(user string) []UserDepartment {
	out := []UserDepartment{}
	for id, flags := range d.membershipFlags(user) {
		out = append(out, UserDepartment{ID: id, Name: d.departments[id].Name, Path: d.path(id), memberFlags: flags})
	}
	slices.SortFunc(out, func(a, b UserDepartment) int {
		if a.Main != b.Main {
			if a.Main {
				return -1
			}
			return 1
		}
		return departmentOrder(d.departments[a.ID], d.departments[b.ID])
	})
	return out
}

func (d *directory) subjects(user string) []string {
	seen := map[string]bool{}
	for id := range d.membershipFlags(user) {
		for id != "" && !seen[id] {
			dep := d.departments[id]
			if dep.Status != "active" {
				break
			}
			seen[id] = true
			id = parentKey(dep.ParentID)
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

func (d *directory) primary(user string) string {
	for _, row := range d.byUser[user] {
		pos := d.positions[row.position]
		if row.primary && pos.status == "active" && d.departments[pos.department].Status == "active" {
			return pos.department
		}
	}
	return ""
}

func (d *directory) assignmentsIn(department, user string) []*assignment {
	var rows []*assignment
	for _, row := range d.byUser[user] {
		if d.positions[row.position].department == department {
			rows = append(rows, row)
		}
	}
	return rows
}

func (d *directory) head(id string) string {
	for _, pos := range d.byDepartment[id] {
		if pos.head && pos.status == "active" {
			if rows := d.byPosition[pos.id]; len(rows) > 0 {
				return rows[0].user
			}
			break
		}
	}
	return ""
}

func (d *directory) members(departments []string) map[string]memberFlags {
	out := map[string]memberFlags{}
	for _, id := range departments {
		if d.departments[id].Status != "active" {
			continue
		}
		for _, pos := range d.byDepartment[id] {
			if pos.status != "active" {
				continue
			}
			for _, row := range d.byPosition[pos.id] {
				flags := out[row.user]
				flags.Main = flags.Main || row.primary
				flags.Head = flags.Head || pos.head
				out[row.user] = flags
			}
		}
	}
	return out
}

func failure(status apierror.Status, reason, message string) error {
	return apierror.New(apierror.Options{Status: status, Domain: "organization", Reason: reason, Message: message})
}

type sqlDialect int

const (
	sqliteDialect sqlDialect = iota
	postgresDialect
	mysqlDialect
	oracleDialect
)

func databaseDialect(db *sql.DB) sqlDialect {
	if database.IsOracle(db) {
		return oracleDialect
	}
	if database.IsMySQL(db) {
		return mysqlDialect
	}
	if database.IsPostgres(db) {
		return postgresDialect
	}
	return sqliteDialect
}

// Transaction hooks receive a connection without the application's database handle.
func connectionDialect(ctx context.Context, conn migration.Conn) (sqlDialect, error) {
	if db, ok := conn.(*sql.DB); ok {
		return databaseDialect(db), nil
	}
	if dialect, ok := conn.(interface{ IsOracle() bool }); ok && dialect.IsOracle() {
		return oracleDialect, nil
	}
	if dialect, ok := conn.(interface{ IsMySQL() bool }); ok && dialect.IsMySQL() {
		return mysqlDialect, nil
	}
	var oracle int
	var flag, instant any
	if err := conn.QueryRowContext(ctx, `SELECT CASE WHEN '' IS NULL THEN 1 ELSE 0 END, TRUE, CURRENT_TIMESTAMP`).Scan(&oracle, &flag, &instant); err != nil {
		// Oracle releases without a SQL boolean type or optional FROM require a different probe.
		var coded *network.OracleError
		if errors.As(err, &coded) && (coded.ErrCode == 904 || coded.ErrCode == 923) {
			return oracleDialect, nil
		}
		return sqliteDialect, err
	}
	if oracle == 1 {
		return oracleDialect, nil
	}
	if _, ok := flag.(bool); ok {
		return postgresDialect, nil
	}
	if _, ok := instant.(time.Time); ok {
		return mysqlDialect, nil
	}
	return sqliteDialect, nil
}

func lockOrganization(ctx context.Context, tx migration.Conn, dialect sqlDialect) error {
	var err error
	switch dialect {
	case postgresDialect:
		var previous string
		if err = tx.QueryRowContext(ctx, `SELECT current_setting('lock_timeout')`).Scan(&previous); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `SELECT set_config('lock_timeout','5s',true)`); err != nil {
			return err
		}
		var id int
		err = tx.QueryRowContext(ctx, `SELECT "id" FROM "organization_write_lock" WHERE "id"=1 FOR UPDATE`).Scan(&id)
		if err == nil {
			_, err = tx.ExecContext(ctx, `SELECT set_config('lock_timeout',?,true)`, previous)
		}
	case mysqlDialect:
		var id int
		err = tx.QueryRowContext(ctx, `SELECT "id" FROM "organization_write_lock" WHERE "id"=1 FOR UPDATE`).Scan(&id)
	case oracleDialect:
		var id int
		err = tx.QueryRowContext(ctx, `SELECT "id" FROM "organization_write_lock" WHERE "id"=1 FOR UPDATE WAIT 5`).Scan(&id)
	default:
		var result sql.Result
		result, err = tx.ExecContext(ctx, `UPDATE "organization_write_lock" SET "id"=1 WHERE "id"=1`)
		if err == nil {
			err = expectOne(result, "organization lock")
		}
	}
	var sqlite interface{ Code() int }
	var pg interface{ SQLState() string }
	var mysqlErr *mysql.MySQLError
	var oracleErr *network.OracleError
	if (errors.As(err, &sqlite) && sqlite.Code()&255 == 5) || (errors.As(err, &pg) && pg.SQLState() == "55P03") ||
		(errors.As(err, &mysqlErr) && (mysqlErr.Number == 1205 || mysqlErr.Number == 1213)) ||
		(errors.As(err, &oracleErr) && (oracleErr.ErrCode == 54 || oracleErr.ErrCode == 30006)) {
		return failure(apierror.Aborted, "ORGANIZATION_BUSY", "The organization is busy. Retry the change.")
	}
	return err
}

func expectOne(result sql.Result, row string) error {
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return fmt.Errorf("%s row missing", row)
	}
	return nil
}

func bumpRevision(ctx context.Context, conn migration.Conn) error {
	result, err := conn.ExecContext(ctx, `UPDATE "organization_revision" SET "revision"=? WHERE "id"=1`, uuid.NewString())
	if err != nil {
		return err
	}
	return expectOne(result, "organization revision")
}

func readDirectory(ctx context.Context, db *sql.DB, fn func(*sql.Tx, *directory) error) error {
	dialect := databaseDialect(db)
	opts := sql.TxOptions{ReadOnly: true}
	switch dialect {
	case oracleDialect:
		opts = sql.TxOptions{}
	case postgresDialect, mysqlDialect:
		opts.Isolation = sql.LevelRepeatableRead
	}
	tx, err := db.BeginTx(ctx, &opts)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if dialect == oracleDialect {
		// READ ONLY can return ORA-01466 immediately after installing the tables.
		if _, err := tx.ExecContext(ctx, `SET TRANSACTION ISOLATION LEVEL SERIALIZABLE`); err != nil {
			return err
		}
	}
	d, err := loadDirectory(ctx, tx)
	if err != nil {
		return err
	}
	if err = fn(tx, d); err != nil {
		return err
	}
	return tx.Commit()
}
