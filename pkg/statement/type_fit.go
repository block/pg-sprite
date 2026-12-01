package statement

import (
	"fmt"
	"strconv"
	"strings"
)

// StepTypeFit reads the bound a type change puts on the existing values of
// table's column. liveType is the column's type as format_type prints it,
// which a plan decision for the change carries as live_type. It reports a
// type-fit rule for an ALTER COLUMN TYPE with no USING clause that converts
// the column to a type some of its live values may not hold:
//
//   - varchar(n) or char(n) from text, varchar, or char: PostgreSQL drops
//     the trailing spaces past n and refuses any other excess, so a value
//     fits when it is at most n characters without its trailing spaces;
//   - numeric(p, s) from numeric or an integer type: PostgreSQL rounds each
//     value to s places and refuses one whose absolute value is then
//     10^(p-s) or more, so NaN fits and an infinity does not;
//   - smallint or integer from a wider integer type: a value fits when it
//     is in the new type's range.
//
// The finder lists at most limit rows whose value does not fit. It reports
// false for every other step: a new type that holds every live value, an
// array, a user type, a conversion between other families, or a USING
// clause, whose expression decides the conversion itself. It returns an
// error for SQL that is not one statement.
func StepTypeFit(table RowTable, sql, liveType string, limit int) (RowCheck, bool, error) {
	if limit <= 0 {
		return RowCheck{}, false, fmt.Errorf("type fit limit %d is not positive", limit)
	}
	ops, err := ParseOps(sql)
	if err != nil {
		return RowCheck{}, false, fmt.Errorf("read type change %q: %w", sql, err)
	}
	if len(ops) != 1 {
		return RowCheck{}, false, nil
	}
	op := ops[0]
	if op.Kind != OpAlterColumnType || op.HasUsing || op.NewTypeArray || op.NewTypeSchema != "" {
		return RowCheck{}, false, nil
	}
	live, ok := parseLiveType(liveType)
	if !ok {
		return RowCheck{}, false, nil
	}
	f := finder{schema: table.Schema, table: qualifiedTable(table.Schema, table.Table), partitioned: table.Partitioned, limit: limit}
	column := QuoteIdent(op.Column)
	var spelled, breaks string
	switch target := (liveShape{name: op.NewType, mods: op.NewTypeMods}); {
	case target.isBoundedString():
		n := target.mods[0]
		if !live.isString() || (live.isBoundedString() && live.mods[0] <= n) {
			return RowCheck{}, false, nil
		}
		spelled = fmt.Sprintf("%s(%d)", target.sqlName(), n)
		breaks = fmt.Sprintf("length(rtrim(CAST(%s AS text), ' ')) > %d", column, n)
	case target.name == "numeric" && len(target.mods) > 0:
		precision, scale := target.mods[0], int32(0)
		if len(target.mods) > 1 {
			scale = target.mods[1]
		}
		digits := precision - scale
		if !numericMayOverflow(live, digits, scale) {
			return RowCheck{}, false, nil
		}
		spelled = fmt.Sprintf("numeric(%d, %d)", precision, scale)
		// PostgreSQL rounds half away from zero, so a value rounds to
		// 10^digits or more at scale places exactly when its absolute value
		// is at least 10^digits less half a unit in the last place. The
		// finder compares against that bound rather than rounding, since
		// rounding the widest unbounded value overflows numeric itself.
		breaks = fmt.Sprintf("abs(CAST(%s AS numeric)) >= 1e%d - 5e%d", column, digits, -(scale + 1))
		if live.name == "numeric" {
			breaks = fmt.Sprintf("%s <> 'NaN' AND %s", column, breaks)
		}
	case target.isInteger():
		to, _ := integerTypeOf(target.name)
		from, ok := integerTypeOf(live.name)
		if !ok || from.digits <= to.digits {
			return RowCheck{}, false, nil
		}
		spelled = to.name
		breaks = fmt.Sprintf("%s NOT BETWEEN %s AND %s", column, to.min, to.max)
	default:
		return RowCheck{}, false, nil
	}
	return RowCheck{
		Rule:   RowRuleTypeFit,
		Column: op.Column,
		Type:   spelled,
		Finder: f.render(fmt.Sprintf("SELECT * FROM %s WHERE %s LIMIT %d", f.rows(op.Only), breaks, limit)),
	}, true, nil
}

// numericMayOverflow reports whether a live value can round to 10^digits or
// more at scale places. An unbounded numeric can hold any value. A bounded
// one has precision minus scale integer digits, and rounding to fewer places
// can carry it into one more. An integer type has as many digits as its
// largest value, which no rounding carries into one more, since none of
// those values is all nines.
func numericMayOverflow(live liveShape, digits, scale int32) bool {
	if live.name == "numeric" {
		if len(live.mods) == 0 {
			return true
		}
		liveScale := int32(0)
		if len(live.mods) > 1 {
			liveScale = live.mods[1]
		}
		liveDigits := live.mods[0] - liveScale
		return liveDigits > digits || (liveScale > scale && liveDigits >= digits)
	}
	if from, ok := integerTypeOf(live.name); ok && len(live.mods) == 0 {
		return from.digits > digits
	}
	return false
}

// integerType is one of PostgreSQL's integer types: how it is spelled, how
// many decimal digits its largest value has, and its range.
type integerType struct {
	name     string
	digits   int32
	min, max string
}

// integerTypeOf is the integer type with catalog name name, if there is one.
func integerTypeOf(name string) (integerType, bool) {
	switch name {
	case "int2":
		return integerType{name: "smallint", digits: 5, min: "-32768", max: "32767"}, true
	case "int4":
		return integerType{name: "integer", digits: 10, min: "-2147483648", max: "2147483647"}, true
	case "int8":
		return integerType{name: "bigint", digits: 19, min: "-9223372036854775808", max: "9223372036854775807"}, true
	}
	return integerType{}, false
}

// liveShape is a scalar built-in type by its catalog name and modifiers.
type liveShape struct {
	name string
	mods []int32
}

// isString reports text, varchar, or char of any length.
func (s liveShape) isString() bool {
	return s.name == "text" || s.name == "varchar" || s.name == "bpchar"
}

// isInteger reports smallint, integer, or bigint.
func (s liveShape) isInteger() bool {
	_, ok := integerTypeOf(s.name)
	return ok && len(s.mods) == 0
}

// isBoundedString reports varchar(n) or char(n).
func (s liveShape) isBoundedString() bool {
	return (s.name == "varchar" || s.name == "bpchar") && len(s.mods) == 1
}

// sqlName spells a string type's name the way a schema file does.
func (s liveShape) sqlName() string {
	if s.name == "bpchar" {
		return "char"
	}
	return s.name
}

// catalogName maps format_type's spelling of the built-ins StepTypeFit
// reads onto their catalog names. A name format_type prints in another form,
// quoted or schema-qualified, names a user type and maps to nothing.
func catalogName(formatted string) (string, bool) {
	switch formatted {
	case "text", "numeric":
		return formatted, true
	case "character varying":
		return "varchar", true
	case "character":
		return "bpchar", true
	case "smallint":
		return "int2", true
	case "integer":
		return "int4", true
	case "bigint":
		return "int8", true
	}
	return "", false
}

// parseLiveType reads a format_type rendering of a scalar built-in StepTypeFit
// knows: "character varying(32)", "numeric(12,2)", "integer". It reports false
// for an array, a user type, and any other type.
func parseLiveType(s string) (liveShape, bool) {
	s = strings.TrimSpace(s)
	if strings.HasSuffix(s, "[]") {
		return liveShape{}, false
	}
	name, rest, hasMods := strings.Cut(s, "(")
	catalog, known := catalogName(name)
	if !known {
		return liveShape{}, false
	}
	shape := liveShape{name: catalog}
	if !hasMods {
		return shape, true
	}
	mods, suffix, closed := strings.Cut(rest, ")")
	if !closed || suffix != "" {
		return liveShape{}, false
	}
	for part := range strings.SplitSeq(mods, ",") {
		n, err := strconv.ParseInt(strings.TrimSpace(part), 10, 32)
		if err != nil {
			return liveShape{}, false
		}
		shape.mods = append(shape.mods, int32(n))
	}
	return shape, true
}
