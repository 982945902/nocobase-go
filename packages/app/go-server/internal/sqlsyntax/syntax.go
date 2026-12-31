// Package sqlsyntax composes portable SQL with explicit identifiers and bound values.
package sqlsyntax

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Dialect selects the SQL syntax and database/sql parameter convention.
type Dialect uint8

const (
	SQLite Dialect = iota
	PostgreSQL
	MySQL
	SQLServer
	Oracle
)

// Parse resolves an application dialect name. MariaDB uses the MySQL dialect.
func Parse(name string) (Dialect, error) {
	switch strings.ToLower(name) {
	case "sqlite", "sqlite3":
		return SQLite, nil
	case "postgres", "postgresql", "pg", "pgx":
		return PostgreSQL, nil
	case "mysql", "mysql2", "mariadb":
		return MySQL, nil
	case "mssql", "sqlserver":
		return SQLServer, nil
	case "oracle", "oracledb":
		return Oracle, nil
	default:
		return SQLite, fmt.Errorf("unknown SQL dialect %q", name)
	}
}

// String returns the dialect name used by the database adapters.
func (d Dialect) String() string {
	switch d {
	case SQLite:
		return "sqlite"
	case PostgreSQL:
		return "postgres"
	case MySQL:
		return "mysql"
	case SQLServer:
		return "mssql"
	case Oracle:
		return "oracle"
	default:
		return strconv.Itoa(int(d))
	}
}

// Fragment is a reusable piece of SQL. Its zero value is empty.
type Fragment struct {
	render func(*compiler)
}

// Empty reports whether the fragment contributes any SQL.
func (f Fragment) Empty() bool { return f.render == nil }

// Raw contributes trusted SQL syntax verbatim. Use Identifier and Bind for data.
func Raw(text string) Fragment {
	if text == "" {
		return Fragment{}
	}
	return Fragment{func(c *compiler) { c.text.WriteString(text) }}
}

// Bind contributes a parameter whose position is determined during compilation.
func Bind(value any) Fragment {
	return Fragment{func(c *compiler) {
		c.args = append(c.args, value)
		switch c.dialect {
		case PostgreSQL:
			c.numbered("$")
		case SQLServer:
			c.numbered("@p")
		case Oracle:
			c.numbered(":")
		default:
			c.text.WriteByte('?')
		}
	}}
}

// Join concatenates nonempty fragments, inserting sep between them.
func Join(sep string, parts ...Fragment) Fragment {
	var first Fragment
	for i, part := range parts {
		if part.Empty() {
			continue
		}
		if first.Empty() {
			first = part
			continue
		}
		rest := append([]Fragment(nil), parts[i:]...)
		return Fragment{func(c *compiler) {
			first.render(c)
			for _, item := range rest {
				if !item.Empty() {
					c.text.WriteString(sep)
					item.render(c)
				}
			}
		}}
	}
	return first
}

// Wrap encloses a fragment in parentheses.
func Wrap(f Fragment) Fragment { return Join("", Raw("("), f, Raw(")")) }

type compiler struct {
	dialect Dialect
	text    strings.Builder
	args    []any
}

func (c *compiler) numbered(prefix string) {
	c.text.WriteString(prefix)
	var digits [20]byte
	c.text.Write(strconv.AppendInt(digits[:0], int64(len(c.args)), 10))
}

// Compile renders a complete statement and its arguments in textual order.
// Literal question marks in Raw fragments are left intact.
func (d Dialect) Compile(f Fragment) (string, []any) {
	c := compiler{dialect: d}
	if !f.Empty() {
		f.render(&c)
	}
	return c.text.String(), c.args
}

// Identifier quotes each component of a name independently. A dot within one
// component belongs to that name. Pass schema and table as separate components.
func (d Dialect) Identifier(parts ...string) (Fragment, error) {
	if len(parts) == 0 {
		return Fragment{}, fmt.Errorf("an identifier requires at least one component")
	}
	open, close := `"`, `"`
	switch d {
	case MySQL:
		open, close = "`", "`"
	case SQLServer:
		open, close = "[", "]"
	}
	var text strings.Builder
	for i, part := range parts {
		if part == "" || !utf8.ValidString(part) || strings.ContainsRune(part, 0) || d == Oracle && strings.Contains(part, close) {
			return Fragment{}, fmt.Errorf("invalid SQL identifier component %q", part)
		}
		if i > 0 {
			text.WriteByte('.')
		}
		text.WriteString(open)
		text.WriteString(strings.ReplaceAll(part, close, close+close))
		text.WriteString(close)
	}
	return Raw(text.String()), nil
}

func call(name string, args ...Fragment) Fragment {
	return Join("", Raw(name), Wrap(Join(", ", args...)))
}
