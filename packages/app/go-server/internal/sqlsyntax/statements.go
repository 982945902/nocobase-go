package sqlsyntax

import (
	"errors"
	"fmt"
)

// Page holds fragments for placement after SELECT (and DISTINCT), and after ORDER BY.
type Page struct {
	Prefix Fragment
	Suffix Fragment
}

// Pagination compiles row limits and offsets; nil omits the corresponding bound.
func (d Dialect) Pagination(limit, offset *int64, ordered bool) (Page, error) {
	if limit != nil && *limit < 0 || offset != nil && *offset < 0 {
		return Page{}, errors.New("limit and offset must be non-negative")
	}
	var page Page
	if limit == nil && offset == nil {
		return page, nil
	}
	switch d {
	case SQLServer:
		if offset == nil {
			page.Prefix = Join("", Raw("TOP ("), Bind(*limit), Raw(") "))
			return page, nil
		}
		if !ordered {
			return Page{}, errors.New("SQL Server OFFSET requires ORDER BY")
		}
		// SQL Server requires a strictly positive FETCH count. TOP (0) plus
		// OFFSET is invalid, and paginating an empty result can omit OFFSET.
		if limit != nil && *limit == 0 {
			page.Prefix = Raw("TOP (0) ")
			return page, nil
		}
		fallthrough
	case Oracle:
		if offset != nil {
			page.Suffix = Join("", Raw(" OFFSET "), Bind(*offset), Raw(" ROWS"))
		}
		if limit != nil {
			page.Suffix = Join("", page.Suffix, Raw(" FETCH NEXT "), Bind(*limit), Raw(" ROWS ONLY"))
		}
	default:
		if limit != nil {
			page.Suffix = Join("", Raw(" LIMIT "), Bind(*limit))
		} else if d == SQLite {
			page.Suffix = Raw(" LIMIT -1")
		} else if d == MySQL {
			page.Suffix = Raw(" LIMIT 18446744073709551615")
		}
		if offset != nil {
			page.Suffix = Join("", page.Suffix, Raw(" OFFSET "), Bind(*offset))
		}
	}
	return page, nil
}

// DML identifies the operation for which returned columns are requested.
type DML string

const (
	Insert DML = "INSERT"
	Update DML = "UPDATE"
	Delete DML = "DELETE"
)

// ReturnMode tells the executor how to get the returned row.
type ReturnMode uint8

const (
	ReturnRows   ReturnMode = iota // Read a result set from Query.
	ReturnInto                     // Execute with Oracle output bind arguments.
	ReturnReload                   // Execute without a returning clause and reload by identity.
)

func (d Dialect) ReturningMode() ReturnMode {
	switch d {
	case Oracle:
		return ReturnInto
	case MySQL:
		return ReturnReload
	default:
		return ReturnRows
	}
}

// DMLReturn holds the fragments at the dialect's returning clause locations.
// Insert places Output after the target column list, update after SET, and
// delete after the target. Suffix goes at the end of the statement.
type DMLReturn struct {
	Output Fragment
	Suffix Fragment
}

// Returning compiles physical column names in the specified result order.
// Oracle callers must supply one driver output argument (such as sql.Out)
// per column, in the same order. Other dialects do not take output arguments.
func (d Dialect) Returning(op DML, columns []string, outputs ...any) (DMLReturn, error) {
	if op != Insert && op != Update && op != Delete {
		return DMLReturn{}, fmt.Errorf("unknown DML operation %q", op)
	}
	mode := d.ReturningMode()
	if mode == ReturnInto && len(outputs) != len(columns) {
		return DMLReturn{}, errors.New("Oracle RETURNING requires one output bind per column")
	}
	if mode != ReturnInto && len(outputs) != 0 {
		return DMLReturn{}, errors.New("output binds require Oracle RETURNING")
	}
	if len(columns) == 0 || mode == ReturnReload {
		return DMLReturn{}, nil
	}
	selected := make([]Fragment, len(columns))
	for i, column := range columns {
		quoted, err := d.Identifier(column)
		if err != nil {
			return DMLReturn{}, err
		}
		if d == SQLServer {
			prefix := "inserted."
			if op == Delete {
				prefix = "deleted."
			}
			quoted = Join("", Raw(prefix), quoted)
		}
		selected[i] = quoted
	}
	list := Join(", ", selected...)
	if d == SQLServer {
		return DMLReturn{Output: Join("", Raw(" OUTPUT "), list)}, nil
	}
	clause := Join("", Raw(" RETURNING "), list)
	if mode == ReturnInto {
		binds := make([]Fragment, len(outputs))
		for i, output := range outputs {
			binds[i] = Bind(output)
		}
		clause = Join("", clause, Raw(" INTO "), Join(", ", binds...))
	}
	return DMLReturn{Suffix: clause}, nil
}
