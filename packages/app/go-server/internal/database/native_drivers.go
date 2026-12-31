package database

import (
	"context"
	"database/sql/driver"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Both native drivers use the connection to check arguments. go-ora also
// checks them on prepared statements, where database/sql prefers that checker.
type nativeDriverConn interface {
	driver.Conn
	driver.ConnPrepareContext
	driver.ConnBeginTx
	driver.SessionResetter
	driver.Pinger
	driver.NamedValueChecker
}

type nativeConn struct {
	nativeDriverConn
	oracle bool
}

func (c nativeConn) IsValid() bool {
	v, ok := c.nativeDriverConn.(driver.Validator)
	return !ok || v.IsValid()
}

func (c nativeConn) CheckNamedValue(arg *driver.NamedValue) error {
	return checkTime(arg, c.nativeDriverConn)
}

func (c nativeConn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

func (c nativeConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	query, binds := nativeBinds(query, c.oracle)
	stmt, err := c.nativeDriverConn.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	if len(binds.names) == 0 && !c.oracle {
		return stmt, nil
	}
	return nativeStmt{Stmt: stmt, conn: c, binds: binds}, nil
}

// go-mssqldb intentionally has no direct query or exec methods. Leave those
// operations on its usual database/sql prepare path.
type oracleConn struct{ nativeConn }

func (c oracleConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	query, binds := nativeBinds(query, true)
	if err := binds.apply(args, true); err != nil {
		return nil, err
	}
	return c.nativeDriverConn.(driver.ExecerContext).ExecContext(ctx, query, args)
}

func (c oracleConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	query, binds := nativeBinds(query, true)
	if err := binds.apply(args, true); err != nil {
		return nil, err
	}
	return c.nativeDriverConn.(driver.QueryerContext).QueryContext(ctx, query, args)
}

type nativeStmt struct {
	driver.Stmt
	conn  nativeConn
	binds nativeBindPlan
}

func (s nativeStmt) CheckNamedValue(arg *driver.NamedValue) error {
	if checker, ok := s.Stmt.(driver.NamedValueChecker); ok {
		return checkTime(arg, checker)
	}
	return s.conn.CheckNamedValue(arg)
}

func (s nativeStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	if err := s.binds.apply(args, s.conn.oracle); err != nil {
		return nil, err
	}
	return s.Stmt.(driver.StmtExecContext).ExecContext(ctx, args)
}

func (s nativeStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	if err := s.binds.apply(args, s.conn.oracle); err != nil {
		return nil, err
	}
	return s.Stmt.(driver.StmtQueryContext).QueryContext(ctx, args)
}

type nativeBindPlan struct {
	names    []string
	reserved map[string]struct{}
}

func (b nativeBindPlan) apply(args []driver.NamedValue, oracle bool) error {
	if len(b.names) == 0 {
		return nil
	}
	unnamed := 0
	for _, arg := range args {
		if arg.Name == "" {
			unnamed++
		}
	}
	// go-ora binds unnamed arguments in SQL occurrence order, irrespective
	// of the names in the text. With named arguments it uses named matching.
	if unnamed == len(args) && (oracle || len(b.reserved) == 0 && len(args) == len(b.names)) {
		return nil
	}
	if !oracle && unnamed > len(b.names) && len(b.reserved) > 0 {
		// An unnamed SQL Server argument can also target an existing native
		// @pN at the argument's ordinal. Keep those arguments in place unless
		// the corresponding bind has already been supplied by name.
		var named map[string]struct{}
		if unnamed != len(args) {
			named = make(map[string]struct{}, len(args)-unnamed)
			for _, arg := range args {
				if arg.Name != "" {
					named[strings.ToLower(arg.Name)] = struct{}{}
				}
			}
		}
		for i := range args {
			if args[i].Name != "" {
				continue
			}
			name := "p" + strconv.Itoa(args[i].Ordinal)
			_, reserved := b.reserved[name]
			_, supplied := named[name]
			if reserved && !supplied {
				args[i].Name = name
				unnamed--
			}
		}
	}
	if unnamed != len(b.names) {
		return fmt.Errorf("SQL has %d question-mark placeholders, got %d positional arguments", len(b.names), unnamed)
	}
	next := 0
	for i := range args {
		if args[i].Name == "" {
			args[i].Name = b.names[next]
			next++
		}
	}
	return nil
}

func nativeBinds(query string, oracle bool) (string, nativeBindPlan) {
	var plan nativeBindPlan
	if !strings.Contains(query, "?") {
		return query, plan
	}
	prefix, marker := "p", byte('@')
	if oracle {
		prefix, marker = "", ':'
	}
	var positions []int
	for i := 0; i < len(query); {
		if end := nativeQuotedEnd(query, i, oracle); end != i {
			i = end
			continue
		}
		switch query[i] {
		case '?':
			positions = append(positions, i)
		case marker:
			start := i + 1
			i = start
			for i < len(query) && (nativeIdentifierByte(query[i]) || !oracle && query[i] == '@') {
				i++
			}
			name := query[start:i]
			if !oracle && len(name) > 1 && (name[0] == 'p' || name[0] == 'P') {
				name = "p" + name[1:]
			}
			if strings.HasPrefix(name, prefix) && nativeBindNumber(name[len(prefix):]) {
				if plan.reserved == nil {
					plan.reserved = make(map[string]struct{})
				}
				plan.reserved[name] = struct{}{}
			}
			continue
		}
		i++
	}
	if len(positions) == 0 {
		return query, nativeBindPlan{}
	}

	var out strings.Builder
	out.Grow(len(query) + len(positions)*(len(prefix)+1))
	plan.names = make([]string, 0, len(positions))
	last, n := 0, 0
	for _, pos := range positions {
		for {
			n++
			name := prefix + strconv.Itoa(n)
			if _, exists := plan.reserved[name]; !exists {
				out.WriteString(query[last:pos])
				out.WriteByte(marker)
				out.WriteString(name)
				plan.names = append(plan.names, name)
				break
			}
		}
		last = pos + 1
	}
	out.WriteString(query[last:])
	return out.String(), plan
}

func nativeBindNumber(s string) bool {
	if len(s) == 0 || s[0] < '1' || s[0] > '9' {
		return false
	}
	for i := 1; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func nativeIdentifierByte(ch byte) bool {
	return ch >= utf8.RuneSelf || ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' ||
		ch >= '0' && ch <= '9' || ch == '_' || ch == '$' || ch == '#'
}

func nativeQuotedEnd(query string, i int, oracle bool) int {
	if strings.HasPrefix(query[i:], "--") {
		if n := strings.IndexAny(query[i+2:], "\r\n"); n >= 0 {
			return i + 2 + n
		}
		return len(query)
	}
	if strings.HasPrefix(query[i:], "/*") {
		depth := 1
		for j := i + 2; j+1 < len(query); j++ {
			switch query[j : j+2] {
			case "/*":
				if !oracle {
					depth++
					j++
				}
			case "*/":
				depth--
				if depth == 0 {
					return j + 2
				}
				j++
			}
		}
		return len(query)
	}
	quote := query[i]
	if oracle && (i == 0 || !nativeIdentifierByte(query[i-1])) {
		start := i
		if quote == 'n' || quote == 'N' {
			start++
		}
		if start+2 < len(query) && (query[start] == 'q' || query[start] == 'Q') && query[start+1] == '\'' {
			delimiter, size := utf8.DecodeRuneInString(query[start+2:])
			switch delimiter {
			case '[':
				delimiter = ']'
			case '(':
				delimiter = ')'
			case '{':
				delimiter = '}'
			case '<':
				delimiter = '>'
			}
			end := string(delimiter) + "'"
			from := start + 2 + size
			if n := strings.Index(query[from:], end); n >= 0 {
				return from + n + len(end)
			}
			return len(query)
		}
	}
	if !oracle && quote == '[' {
		quote = ']'
	} else if quote != '\'' && quote != '"' {
		return i
	}
	for j := i + 1; j < len(query); j++ {
		if query[j] == quote {
			if j+1 == len(query) || query[j+1] != quote {
				return j + 1
			}
			j++
		}
	}
	return len(query)
}
