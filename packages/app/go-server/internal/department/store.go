package department

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"nocobase.local/server/internal/database"
)

type dbConnection interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// The database manager handles placeholders. These replacements cover the
// query expressions that differ across engines.
var postgresSQL = strings.NewReplacer("json_each(?)", "jsonb_array_elements_text(CAST(? AS jsonb))")
var mysqlSQL = strings.NewReplacer(
	"json_each(?)", `(SELECT CAST(value AS BINARY) AS value FROM JSON_TABLE(?, '$[*]' COLUMNS (value VARCHAR(64) PATH '$')) items) directory_ids`,
	"IS NOT DISTINCT FROM", "<=>",
)

var oracleSQL = strings.NewReplacer(
	"json_each(?)", `JSON_TABLE(?, '$[*]' COLUMNS (value VARCHAR2(64) PATH '$'))`,
	" IS TRUE", " = 1",
	"=FALSE", "=0",
	"(NOT ? OR", "(? = 0 OR",
	"(? OR", "(? = 1 OR",
	`u."department_id" IS NOT DISTINCT FROM ?`, `DECODE(u."department_id", ?, 1, 0) = 1`,
	"LIMIT 20001", "FETCH FIRST 20001 ROWS ONLY",
	`NULLIF(?,'')`, "?",
)

type dialectDB struct {
	dbConnection
	syntax *strings.Replacer
	oracle bool
}

func (c dialectDB) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return c.dbConnection.ExecContext(ctx, c.syntax.Replace(query), args...)
}

func (c dialectDB) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return c.dbConnection.QueryContext(ctx, c.syntax.Replace(query), args...)
}

func (c dialectDB) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return c.dbConnection.QueryRowContext(ctx, c.syntax.Replace(query), args...)
}

func dialectConnection(db *sql.DB, conn dbConnection) dbConnection {
	switch {
	case database.IsPostgres(db):
		return dialectDB{dbConnection: conn, syntax: postgresSQL}
	case database.IsMySQL(db):
		return dialectDB{dbConnection: conn, syntax: mysqlSQL}
	case database.IsOracle(db):
		return dialectDB{dbConnection: conn, syntax: oracleSQL, oracle: true}
	default:
		return conn
	}
}

func oracleDirectory(db dbConnection) bool {
	conn, ok := db.(dialectDB)
	return ok && conn.oracle
}

func directoryPage(db dbConnection, args []any, size, offset int) (string, []any) {
	if oracleDirectory(db) {
		return ` OFFSET ? ROWS FETCH NEXT ? ROWS ONLY`, append(args, offset, size)
	}
	return ` LIMIT ? OFFSET ?`, append(args, size, offset)
}

func encodeIDs(ids []string) string {
	if len(ids) == 0 {
		return "[]"
	}
	encoded, _ := json.Marshal(ids)
	return string(encoded)
}

type node struct {
	ID, Name                        string
	Parent                          *string
	Sort                            int
	Deleted, Disposition, Recipient *string
}

type hierarchy struct {
	order []string
	nodes map[string]node
}

func (h hierarchy) active(id string) bool {
	n, ok := h.nodes[id]
	return ok && n.Deleted == nil
}

func (h hierarchy) ancestors(id string) ([]string, error) {
	seen := map[string]bool{id: true}
	var path []string
	for parent := h.nodes[id].Parent; parent != nil; parent = h.nodes[*parent].Parent {
		key := *parent
		if !h.active(key) || seen[key] {
			return nil, failure("DEPARTMENT_PARENT_INVALID", nil)
		}
		seen[key] = true
		path = append(path, key)
	}
	slices.Reverse(path)
	return path, nil
}

func (h hierarchy) path(id string, historical bool) (string, error) {
	if h.nodes[id].ID == "" {
		return "", nil
	}
	if !historical {
		ids, err := h.ancestors(id)
		if err != nil {
			return "", err
		}
		names := make([]string, 0, len(ids)+1)
		for _, key := range ids {
			names = append(names, h.nodes[key].Name)
		}
		return strings.Join(append(names, h.nodes[id].Name), "/"), nil
	}
	var names []string
	seen := make(map[string]bool)
	for n := h.nodes[id]; n.ID != "" && !seen[n.ID]; n = h.nodes[value(n.Parent)] {
		seen[n.ID] = true
		names = append(names, n.Name)
	}
	slices.Reverse(names)
	return strings.Join(names, "/"), nil
}

const hierarchyColumns = `SELECT "id", "name", "parent_id", "sort", "deleted_at", "records_disposition", "records_transferred_to_id" FROM "departments"`

func loadHierarchy(ctx context.Context, db dbConnection) (hierarchy, error) {
	return readHierarchy(ctx, db, hierarchyColumns, nil)
}

func readHierarchy(ctx context.Context, db dbConnection, query string, args []any) (hierarchy, error) {
	h := hierarchy{nodes: make(map[string]node)}
	err := selectRows(ctx, db, query, args, func(rows *sql.Rows) error {
		var n node
		if err := rows.Scan(&n.ID, &n.Name, &n.Parent, &n.Sort, &n.Deleted, &n.Disposition, &n.Recipient); err != nil {
			return err
		}
		h.nodes[n.ID] = n
		h.order = append(h.order, n.ID)
		return nil
	})
	return h, err
}

type person struct {
	Person
	Department *string `json:"-"`
}

const personColumns = `u."id", u."name", u."username", CASE WHEN u."disabled_at" IS NOT NULL THEN 1 ELSE 0 END, u."department_id"`
const activePeople = ` FROM "user" u WHERE u."kind" = 'person' AND u."deleted_at" IS NULL`

func readPeople(ctx context.Context, db dbConnection, where string, args ...any) ([]person, error) {
	people := []person{}
	err := selectRows(ctx, db, `SELECT `+personColumns+activePeople+where, args, func(rows *sql.Rows) error {
		var p person
		var username sql.NullString
		if err := rows.Scan(&p.ID, &p.Name, &username, &p.Disabled, &p.Department); err != nil {
			return err
		}
		p.Username = username.String
		people = append(people, p)
		return nil
	})
	return people, err
}

type assignment struct {
	ID           string  `json:"id"`
	DepartmentID string  `json:"departmentId"`
	JobTitleID   *string `json:"jobTitleId"`
	Primary      bool    `json:"isPrimary"`
	Leader       bool    `json:"isLeader"`
	UserID       string  `json:"-"`
	Started      string  `json:"-"`
}

func readAssignments(ctx context.Context, db dbConnection, where string, args ...any) ([]assignment, error) {
	var list []assignment
	err := selectRows(ctx, db, `SELECT "id", "user_id", "department_id", "job_title_id", "is_primary", "is_leader", "started_at" FROM "department_assignments" WHERE "ended_at" IS NULL`+where, args, func(rows *sql.Rows) error {
		var a assignment
		if err := rows.Scan(&a.ID, &a.UserID, &a.DepartmentID, &a.JobTitleID, &a.Primary, &a.Leader, &a.Started); err != nil {
			return err
		}
		list = append(list, a)
		return nil
	})
	return list, err
}

func assignmentsByUser(rows []assignment) map[string][]assignment {
	byUser := make(map[string][]assignment)
	for _, a := range rows {
		byUser[a.UserID] = append(byUser[a.UserID], a)
	}
	return byUser
}

func membersVersion(rows []assignment) string {
	ids := make([]string, 0, len(rows))
	for _, a := range rows {
		ids = append(ids, a.ID)
	}
	slices.Sort(ids)
	hash := sha256.Sum256([]byte(strings.Join(ids, ",")))
	return hex.EncodeToString(hash[:8])
}

type jobTitle struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
}

func readTitles(ctx context.Context, db dbConnection) (map[string]jobTitle, error) {
	titles := make(map[string]jobTitle)
	err := selectRows(ctx, db, `SELECT "id", "name", "enabled" FROM "department_job_titles"`, nil, func(rows *sql.Rows) error {
		var title jobTitle
		if err := rows.Scan(&title.ID, &title.Name, &title.Enabled); err != nil {
			return err
		}
		titles[title.ID] = title
		return nil
	})
	return titles, err
}

func selectRows(ctx context.Context, db dbConnection, query string, args []any, scan func(*sql.Rows) error) error {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

func value(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func sameID(a, b *string) bool { return value(a) == value(b) }

func timestamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }
