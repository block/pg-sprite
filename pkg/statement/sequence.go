package statement

import (
	"errors"
	"fmt"
	"math"
	"strconv"

	pganalyze "github.com/pganalyze/pg_query_go/v6"
)

// SequenceParams are the parameters a sequence holds, as PostgreSQL stores
// them in pg_sequence once a CREATE SEQUENCE has filled in every default:
// the data type, the start value, the bounds, the increment, the cache size,
// and whether the sequence cycles. Two sequences with equal SequenceParams
// hand out the same values in the same order from the same start.
type SequenceParams struct {
	// DataType is smallint, integer, or bigint.
	DataType  string
	Start     int64
	Min       int64
	Max       int64
	Increment int64
	Cache     int64
	Cycle     bool
}

// ErrSequenceOption means a CREATE SEQUENCE is not one the engine runs as a
// plain sequence create: it carries a form or option the create does not
// take, such as IF NOT EXISTS or OWNED BY, or a value PostgreSQL would
// refuse, such as a start value outside the bounds.
var ErrSequenceOption = errors.New("unsupported sequence option")

// sequenceBounds is a data type a sequence may have, with its bounds.
type sequenceBounds struct {
	name     string
	min, max int64
}

// sequenceTypeOf returns the sequence data type the parser names typ, and
// false for a type a sequence cannot have.
func sequenceTypeOf(typ string) (sequenceBounds, bool) {
	switch typ {
	case "int2":
		return sequenceBounds{"smallint", math.MinInt16, math.MaxInt16}, true
	case "int4":
		return sequenceBounds{"integer", math.MinInt32, math.MaxInt32}, true
	case "int8":
		return sequenceBounds{"bigint", math.MinInt64, math.MaxInt64}, true
	default:
		return sequenceBounds{}, false
	}
}

// Sequence returns the sequence a CREATE SEQUENCE creates, as the statement
// named it; the zero value for every other statement.
func (s Statement) Sequence() TableName { return s.sequence }

// CreatedSequence returns the parameters a CREATE SEQUENCE gives the
// sequence, with PostgreSQL's defaults filled in; the zero value for every
// other statement.
func (s Statement) CreatedSequence() SequenceParams { return s.sequenceParams }

// SequenceRefusal returns why a CREATE SEQUENCE is catalog work rather than
// a plain sequence create, such as "IF NOT EXISTS"; empty for every other
// statement.
func (s Statement) SequenceRefusal() string { return s.sequenceReason }

// createdSequence reads the sequence and the parameters a CREATE SEQUENCE
// creates. It fails with ErrSequenceOption, saying why, for a statement the
// engine does not run as a plain sequence create: a temporary or unlogged
// sequence, IF NOT EXISTS, a name that also spells the database, an option
// other than AS, START, INCREMENT, MINVALUE, MAXVALUE, CACHE, and CYCLE,
// such as OWNED BY, or a value PostgreSQL would refuse. Those stay catalog
// work.
func createdSequence(create *pganalyze.CreateSeqStmt) (TableName, SequenceParams, error) {
	rel := create.GetSequence()
	switch {
	case rel.GetCatalogname() != "":
		return TableName{}, SequenceParams{}, fmt.Errorf("%w: the sequence's name also names the database", ErrSequenceOption)
	case rel.GetRelpersistence() == "t":
		return TableName{}, SequenceParams{}, fmt.Errorf("%w: a temporary sequence lasts only as long as the session", ErrSequenceOption)
	case rel.GetRelpersistence() == "u":
		return TableName{}, SequenceParams{}, fmt.Errorf("%w: UNLOGGED", ErrSequenceOption)
	case create.GetIfNotExists():
		return TableName{}, SequenceParams{}, fmt.Errorf("%w: IF NOT EXISTS", ErrSequenceOption)
	}
	params, err := sequenceParams(create.GetOptions())
	if err != nil {
		return TableName{}, SequenceParams{}, err
	}
	return TableName{Schema: rel.GetSchemaname(), Name: rel.GetRelname()}, params, nil
}

// sequenceParams fills in the parameters options leave out the way
// PostgreSQL's CREATE SEQUENCE does, and refuses a combination it would
// refuse.
func sequenceParams(options []*pganalyze.Node) (SequenceParams, error) {
	typ := "int8"
	var start, minValue, maxValue *int64
	increment, cache := int64(1), int64(1)
	cycle := false
	seen := map[string]bool{}
	for _, node := range options {
		def := node.GetDefElem()
		name := def.GetDefname()
		if seen[name] {
			return SequenceParams{}, fmt.Errorf("%w: %s is given more than once", ErrSequenceOption, name)
		}
		seen[name] = true
		switch name {
		case "as":
			t, err := sequenceType(def.GetArg().GetTypeName())
			if err != nil {
				return SequenceParams{}, err
			}
			typ = t
		case "start", "minvalue", "maxvalue", "increment", "cache":
			if def.GetArg() == nil {
				// NO MINVALUE and NO MAXVALUE mean the default.
				continue
			}
			v, err := sequenceNumber(name, def.GetArg())
			if err != nil {
				return SequenceParams{}, err
			}
			switch name {
			case "start":
				start = &v
			case "minvalue":
				minValue = &v
			case "maxvalue":
				maxValue = &v
			case "increment":
				increment = v
			case "cache":
				cache = v
			}
		case "cycle":
			cycle = def.GetArg().GetBoolean().GetBoolval()
		default:
			return SequenceParams{}, fmt.Errorf("%w: %s", ErrSequenceOption, sequenceOptionName(name))
		}
	}
	bounds, ok := sequenceTypeOf(typ)
	if !ok {
		return SequenceParams{}, fmt.Errorf("%w: AS must name smallint, integer, or bigint", ErrSequenceOption)
	}
	if increment == 0 {
		return SequenceParams{}, fmt.Errorf("%w: INCREMENT must not be zero", ErrSequenceOption)
	}
	p := SequenceParams{DataType: bounds.name, Increment: increment, Cache: cache, Cycle: cycle}
	switch {
	case maxValue != nil:
		p.Max = *maxValue
	case increment > 0:
		p.Max = bounds.max
	default:
		p.Max = -1
	}
	switch {
	case minValue != nil:
		p.Min = *minValue
	case increment > 0:
		p.Min = 1
	default:
		p.Min = bounds.min
	}
	switch {
	case start != nil:
		p.Start = *start
	case increment > 0:
		p.Start = p.Min
	default:
		p.Start = p.Max
	}
	switch {
	case p.Max < bounds.min || p.Max > bounds.max:
		return SequenceParams{}, fmt.Errorf("%w: MAXVALUE %d is out of range for %s", ErrSequenceOption, p.Max, bounds.name)
	case p.Min < bounds.min || p.Min > bounds.max:
		return SequenceParams{}, fmt.Errorf("%w: MINVALUE %d is out of range for %s", ErrSequenceOption, p.Min, bounds.name)
	case p.Min >= p.Max:
		return SequenceParams{}, fmt.Errorf("%w: MINVALUE %d must be less than MAXVALUE %d", ErrSequenceOption, p.Min, p.Max)
	case p.Start < p.Min || p.Start > p.Max:
		return SequenceParams{}, fmt.Errorf("%w: START %d must be between MINVALUE %d and MAXVALUE %d", ErrSequenceOption, p.Start, p.Min, p.Max)
	case p.Cache < 1:
		return SequenceParams{}, fmt.Errorf("%w: CACHE %d must be at least 1", ErrSequenceOption, p.Cache)
	}
	return p, nil
}

// sequenceType reads the data type an AS clause names, in either spelling
// the grammar gives it: smallint, integer, and bigint come back as
// pg_catalog.int2, int4, and int8, and int2, int4, and int8 as themselves.
func sequenceType(t *pganalyze.TypeName) (string, error) {
	names := t.GetNames()
	if len(names) == 0 || len(names) > 2 || t.GetArrayBounds() != nil || t.GetTypmods() != nil {
		return "", fmt.Errorf("%w: AS must name smallint, integer, or bigint", ErrSequenceOption)
	}
	if len(names) == 2 && names[0].GetString_().GetSval() != "pg_catalog" {
		return "", fmt.Errorf("%w: AS must name smallint, integer, or bigint", ErrSequenceOption)
	}
	name := names[len(names)-1].GetString_().GetSval()
	if _, ok := sequenceTypeOf(name); !ok {
		return "", fmt.Errorf("%w: AS must name smallint, integer, or bigint", ErrSequenceOption)
	}
	return name, nil
}

// sequenceNumber reads the whole number an option gives. The scanner hands
// a number too large for a 32-bit integer over as a float's text, so a
// bigint start value arrives as one.
func sequenceNumber(option string, arg *pganalyze.Node) (int64, error) {
	switch {
	case arg.GetInteger() != nil:
		return int64(arg.GetInteger().GetIval()), nil
	case arg.GetFloat() != nil:
		v, err := strconv.ParseInt(arg.GetFloat().GetFval(), 10, 64)
		if err != nil {
			return 0, fmt.Errorf("%w: %s %s is not a bigint", ErrSequenceOption, sequenceOptionName(option), arg.GetFloat().GetFval())
		}
		return v, nil
	default:
		return 0, fmt.Errorf("%w: %s must be a number", ErrSequenceOption, sequenceOptionName(option))
	}
}

// sequenceOptionName spells an option as a CREATE SEQUENCE writes it.
func sequenceOptionName(defname string) string {
	switch defname {
	case "owned_by":
		return "OWNED BY"
	case "sequence_name":
		return "SEQUENCE NAME"
	case "restart":
		return "RESTART"
	case "logged":
		return "LOGGED"
	case "unlogged":
		return "UNLOGGED"
	case "start":
		return "START"
	case "minvalue":
		return "MINVALUE"
	case "maxvalue":
		return "MAXVALUE"
	case "increment":
		return "INCREMENT"
	case "cache":
		return "CACHE"
	default:
		return defname
	}
}
