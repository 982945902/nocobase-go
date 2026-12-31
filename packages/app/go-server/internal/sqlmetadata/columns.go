package sqlmetadata

import (
	"context"
	"database/sql"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
)

func readColumns(ctx context.Context, conn Querier, query string, args []any, table *Table) error {
	return readTableColumns(ctx, conn, query, args, tableTarget{single: table})
}

func readTableColumns(ctx context.Context, conn Querier, query string, args []any, target tableTarget) error {
	return scanRows(ctx, conn, query, args, func(rows *sql.Rows) error {
		var column Column
		var base, expression, generatedExpression sql.NullString
		var typeSchema, lengthUnit, characterSet, collation, collationSchema, comment sql.NullString
		var generated bool
		var stored *bool
		table, err := target.scan(rows, &column.ColumnName, &column.OrdinalPosition, &column.NativeType, &base,
			&column.Nullable, &expression, &column.AutoIncrement, &generated, &generatedExpression, &stored,
			&typeSchema, &column.Length, &lengthUnit, &column.MaxByteLength,
			&column.Precision, &column.Scale, &column.FractionalSecondsPrecision,
			&characterSet, &collation, &collationSchema, &comment)
		if err != nil || table == nil {
			return err
		}
		column.NativeTypeSchema, column.LengthUnit, column.CharacterSet = typeSchema.String, lengthUnit.String, characterSet.String
		column.Collation, column.CollationSchema, column.Comment = collation.String, collationSchema.String, comment.String
		column.DataType = physicalType(base.String)
		column.Unsigned = strings.HasSuffix(strings.ToLower(column.NativeType), " unsigned")
		if generated {
			// Oracle stores virtual column expressions in DATA_DEFAULT, a LONG.
			if expression.Valid && !generatedExpression.Valid {
				generatedExpression = expression
			}
			column.Generated = &GeneratedColumn{Expression: strings.TrimSpace(generatedExpression.String), Stored: stored}
			if !generatedExpression.Valid && target.single != nil {
				table.partial("columns", "GENERATED_EXPRESSION_UNAVAILABLE", "The database catalog did not expose a generated column expression.")
			}
		} else {
			column.Default = parseDefault(expression)
		}
		setNumericCapabilities(&column, base.String)
		table.Columns = append(table.Columns, column)
		return nil
	})
}

func physicalType(native string) string {
	switch strings.ToLower(strings.TrimSpace(native)) {
	case "tinyint", "smallint", "mediumint", "int", "integer", "int2", "int4", "serial", "smallserial", "year":
		return "integer"
	case "bigint", "big int", "int8", "bigserial", "unsigned big int":
		return "bigInt"
	case "char", "character", "nchar", "bpchar":
		return "char"
	case "varchar", "nvarchar", "varchar2", "nvarchar2", "character varying", "varying character", "native character":
		return "string"
	case "text", "tinytext", "mediumtext", "longtext", "ntext", "citext", "clob", "nclob", "long", "varchar(max)", "nvarchar(max)":
		return "text"
	case "bool", "boolean":
		return "boolean"
	case "number", "decimal", "numeric", "dec", "money", "smallmoney":
		return "decimal"
	case "float", "float4", "real", "binary_float":
		return "float"
	case "double", "double precision", "float8", "binary_double":
		return "double"
	case "date":
		return "date"
	case "time", "time without time zone":
		return "time"
	case "datetime", "datetime2", "smalldatetime", "timestamp", "timestamp without time zone":
		return "datetime"
	case "timestamptz", "datetimeoffset", "timestamp with time zone", "timestamp with local time zone":
		return "datetimeTz"
	case "json", "jsonb":
		return "json"
	case "binary", "varbinary", "raw", "long raw", "blob", "tinyblob", "mediumblob", "longblob", "bytea", "image", "rowversion":
		return "blob"
	case "uuid", "uniqueidentifier":
		return "uuid"
	default:
		return "native"
	}
}

func setNumericCapabilities(column *Column, base string) {
	bits := 0
	switch strings.ToLower(base) {
	case "tinyint":
		bits = 8
	case "smallint", "int2", "smallserial":
		bits = 16
	case "mediumint":
		bits = 24
	case "int", "integer", "int4", "serial":
		bits = 32
	case "bigint", "int8", "bigserial":
		bits = 64
	case "float4", "real", "binary_float":
		column.BinaryPrecision = new(24)
	case "double", "double precision", "float8", "binary_double":
		column.BinaryPrecision = new(53)
	}
	if bits > 0 {
		column.IntegerBits = &bits
	}
}

var numericLiteral = regexp.MustCompile(`^[+-]?(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+)(?:[eE][+-]?[0-9]+)?$`)
var quotedLiteral = regexp.MustCompile(`^(?:[Nn])?'((?:[^']|'')*)'$`)
var postgresLiteralCast = regexp.MustCompile(`\s*::[\w ."\[\]]+$`)

func parseDefault(expression sql.NullString) *ColumnDefault {
	if !expression.Valid {
		return nil
	}
	result := &ColumnDefault{Expression: strings.TrimSpace(expression.String)}
	if result.Expression == "" {
		return nil
	}
	literal := result.Expression
	for strings.HasPrefix(literal, "(") && strings.HasSuffix(literal, ")") {
		literal = strings.TrimSpace(literal[1 : len(literal)-1])
	}
	literal = postgresLiteralCast.ReplaceAllString(literal, "")
	if quoted := quotedLiteral.FindStringSubmatch(literal); quoted != nil {
		result.Value = strings.ReplaceAll(quoted[1], "''", "'")
	} else if numericLiteral.MatchString(literal) {
		if integer, err := strconv.ParseInt(literal, 10, 64); err == nil {
			result.Value = integer
		} else if number, err := strconv.ParseFloat(literal, 64); err == nil {
			result.Value = number
		}
	} else if strings.EqualFold(literal, "true") || strings.EqualFold(literal, "false") {
		result.Value = strings.EqualFold(literal, "true")
	} else if strings.EqualFold(literal, "null") {
		result.Value = json.RawMessage("null")
	}
	return result
}
