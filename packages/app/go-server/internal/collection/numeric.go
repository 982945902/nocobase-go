package collection

import (
	"database/sql/driver"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strconv"
	"strings"

	"modernc.org/sqlite"
)

func init() {
	sqlite.MustRegisterCollationUtf8("nb_decimal_order", compareDecimal)
	for _, op := range []string{"sum", "avg"} {
		sqlite.MustRegisterFunction("nb_decimal_"+op, &sqlite.FunctionImpl{
			NArgs: 1, Deterministic: true,
			MakeAggregate: func(sqlite.FunctionContext) (sqlite.AggregateFunction, error) {
				return &decimalAggregate{average: op == "avg"}, nil
			},
		})
	}
	for _, op := range []string{"increment", "decrement", "multiply", "divide"} {
		sqlite.MustRegisterFunction("nb_integer_"+op, &sqlite.FunctionImpl{
			NArgs: 2, Deterministic: true,
			Scalar: func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
				if args[0] == nil {
					return nil, nil
				}
				current, ok := args[0].(int64)
				if !ok {
					return nil, errors.New("integer arithmetic requires an INTEGER column value")
				}
				operand, ok := new(big.Int).SetString(fmt.Sprint(args[1]), 10)
				if !ok {
					return nil, errors.New("integer arithmetic requires an exact operand")
				}
				value := big.NewInt(current)
				switch op {
				case "increment":
					value.Add(value, operand)
				case "decrement":
					value.Sub(value, operand)
				case "multiply":
					value.Mul(value, operand)
				case "divide":
					if operand.Sign() == 0 {
						return nil, errors.New("integer division by zero")
					}
					value.Quo(value, operand)
				}
				if !value.IsInt64() {
					return nil, errors.New("integer arithmetic exceeds the signed 64-bit range")
				}
				return value.Int64(), nil
			},
		})
	}
}

type decimalAggregate struct {
	coefficient big.Int
	scale       int
	count       int64
	average     bool
}

var decimalPattern = regexp.MustCompile(`(?i)^([+-]?)(\d*)(?:\.(\d*))?(?:e([+-]?\d+))?$`)

func decimalParts(value driver.Value) (*big.Int, int, error) {
	if n, ok := value.(int64); ok {
		return big.NewInt(n), 0, nil
	}
	match := decimalPattern.FindStringSubmatch(fmt.Sprint(value))
	if len(match) == 0 || len(match[2])+len(match[3]) == 0 {
		return nil, 0, errors.New("invalid decimal value")
	}
	scale := len(match[3])
	if match[4] != "" {
		exponent, err := strconv.ParseInt(match[4], 10, 32)
		if err != nil {
			return nil, 0, errors.New("decimal exponent exceeds the supported range")
		}
		scale -= int(exponent)
	}
	if scale < -1000 || scale > 1000 || len(match[2])+len(match[3]) > 1000 {
		return nil, 0, errors.New("decimal exceeds the supported 1000-digit range")
	}
	coefficient, _ := new(big.Int).SetString(match[1]+match[2]+match[3], 10)
	if scale < 0 {
		shiftDecimal(coefficient, -scale)
		scale = 0
	}
	return coefficient, scale, nil
}

func compareDecimal(left, right string) int {
	l, ls, lerr := decimalParts(left)
	r, rs, rerr := decimalParts(right)
	if lerr != nil || rerr != nil {
		if lerr == nil {
			return -1
		}
		if rerr == nil {
			return 1
		}
		return strings.Compare(left, right)
	}
	shiftDecimal(l, rs-ls)
	shiftDecimal(r, ls-rs)
	return l.Cmp(r)
}

func shiftDecimal(value *big.Int, places int) {
	if places > 0 {
		value.Mul(value, new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(places)), nil))
	}
}

func decimalText(value *big.Int, scale int) string {
	if value.Sign() == 0 {
		return "0"
	}
	if scale == 0 {
		return value.String()
	}
	digits := value.String()
	sign := ""
	if value.Sign() < 0 {
		sign, digits = "-", digits[1:]
	}
	if len(digits) <= scale {
		digits = strings.Repeat("0", scale+1-len(digits)) + digits
	}
	split := len(digits) - scale
	return sign + strings.TrimRight(strings.TrimRight(digits[:split]+"."+digits[split:], "0"), ".")
}

func (a *decimalAggregate) add(value driver.Value, direction int64) error {
	if value == nil {
		return nil
	}
	coefficient, scale, err := decimalParts(value)
	if err != nil {
		return err
	}
	if scale > a.scale {
		shiftDecimal(&a.coefficient, scale-a.scale)
		a.scale = scale
	}
	shiftDecimal(coefficient, a.scale-scale)
	if direction > 0 {
		a.coefficient.Add(&a.coefficient, coefficient)
	} else {
		a.coefficient.Sub(&a.coefficient, coefficient)
	}
	a.count += direction
	return nil
}

func (a *decimalAggregate) Step(_ *sqlite.FunctionContext, args []driver.Value) error {
	return a.add(args[0], 1)
}

func (a *decimalAggregate) WindowInverse(_ *sqlite.FunctionContext, args []driver.Value) error {
	return a.add(args[0], -1)
}

func (a *decimalAggregate) WindowValue(*sqlite.FunctionContext) (driver.Value, error) {
	if a.count == 0 {
		return nil, nil
	}
	if !a.average {
		return decimalText(&a.coefficient, a.scale), nil
	}
	scale := max(a.scale, 18)
	numerator := new(big.Int).Set(&a.coefficient)
	shiftDecimal(numerator, scale-a.scale)
	count := big.NewInt(a.count)
	var quotient, remainder big.Int
	quotient.QuoRem(numerator, count, &remainder)
	remainder.Abs(&remainder).Lsh(&remainder, 1)
	if remainder.Cmp(count) >= 0 {
		quotient.Add(&quotient, big.NewInt(int64(numerator.Sign())))
	}
	return decimalText(&quotient, scale), nil
}

func (*decimalAggregate) Final(*sqlite.FunctionContext) {}
