package executor

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/block/pg-sprite/pkg/statement"
)

// The bound proofs an online ATTACH PARTITION stands on. A plain ATTACH
// scans the attached table to prove its rows fit the bound, and the parent's
// DEFAULT partition to prove none of its rows belongs to the bound, each
// under ACCESS EXCLUSIVE. PostgreSQL skips a scan when a validated CHECK on
// the table already implies the proof (predicate_implied_by), so the flow
// adds those CHECKs NOT VALID and validates them online first. This file
// renders the two CHECK expressions from the parent's partition key and the
// statement's bound. It renders them statically: probing the bound with a
// CREATE TABLE ... PARTITION OF would hold ACCESS EXCLUSIVE on the parent.
//
// The server decides the implication, so a CHECK rendered here can only
// cost a missed proof, never a wrong attach: a CHECK that does not imply the
// bound leaves the scan in place. Each form mirrors the partition constraint
// the server derives (partbounds.c, get_qual_for_range, get_qual_for_list,
// get_qual_for_hash) so the proof succeeds: an explicit IS NOT NULL per key,
// a multi-column range expanded into the server's OR arms rather than a row
// comparison, which the implication proof does not understand, and the key's
// own operator-class operators with every value cast to the key's type, or
// for a domain to its base type. The server's comparisons carry the key's
// collation, which is the column's or the expression's own unless the key
// names another with an explicit COLLATE. For such a key the server
// relabels the column or expression to its operator class's input type,
// with no length modifier, under that collation; each comparison writes the
// key the same way, as a cast under the COLLATE, and the IS NOT NULL terms,
// which take no collation, stay on the bare key. A bare COLLATE on a
// char(n) column would keep its length modifier, and the implication proof
// would not match it.

// errAttachBoundUnprovable is returned for a bound or partition key the
// derivation cannot turn into a CHECK the server would accept as proof. The
// flow refuses it before it adds anything.
var errAttachBoundUnprovable = errors.New("the partition bound cannot be proven ahead of the attach")

// attachKeyColumn is one column of the parent's partition key, rendered.
type attachKeyColumn struct {
	// expr is the key as SQL: a quoted column name, or the key expression
	// in parentheses, as PartitionKeyElem.Expression reads it.
	expr string
	// deparsedExpr is a plain key expression in parentheses as the deparser
	// renders it, when that differs from expr; "" otherwise. It names the
	// DEFAULT partition's proof a release that rendered every key
	// expression so left (attach_proof_deparsed.go).
	deparsedExpr string
	// typeSQL is the type the proofs cast the bound's values to, as
	// format_type printed it: the key's type, or for a domain its base
	// type. A value cast to a domain is a domain coercion, not a constant,
	// and the server's implication proof matches only constants.
	typeSQL string
	// keyTypeSQL is the key's own type, as format_type printed it, which
	// the attach coerces the bound's values to. It differs from typeSQL
	// only for a domain.
	keyTypeSQL string
	// collatable is whether the key's type has a collation.
	collatable bool
	// compared is the key as the comparisons write it: expr for a key that
	// compares under its column's or expression's own collation, and for a
	// key with an explicit COLLATE expr cast to its operator class's input
	// type under that collation, such as
	// `CAST("code" AS bpchar) COLLATE "pg_catalog"."C"`.
	compared string
	// orderCollate is the COLLATE clause, with a leading space, of the
	// collation the key sorts its values under, which decides the order of
	// a range bound's two sides: the key's explicit COLLATE or its column's
	// own collation. It is empty for a type with no collation.
	orderCollate string
	// relabeled is whether the key's type may differ from its operator
	// class's input type, as varchar's does from text's: true for such a
	// column, and for every expression, whose own type is not read.
	relabeled bool
	// The operator class's comparison operators, each as OPERATOR(...).
	// Unset for a hash key.
	lt, le, eq, ge, gt string
}

// attachKey is the parent's partition key, as the derivation needs it.
type attachKey struct {
	strategy statement.PartitionStrategy
	// parentLiteral is the parent's qualified name as a quoted SQL literal,
	// which a hash bound's satisfies_hash_partition names it by.
	parentLiteral string
	// parentConstraint is the parent's own partition constraint when the
	// parent is itself a partition, rendered as a bound proof is
	// (readParentConstraint): the AND of its bound and every ancestor's. It
	// is empty for a root, and for a DEFAULT partition of a root with no
	// sibling to exclude.
	parentConstraint string
	columns          []attachKeyColumn
}

// boundValue is one value of the bound, resolved against its key column.
// literal is set only for a statement.BoundValue: the value cast to its key
// column's typeSQL, as SQL.
type boundValue struct {
	kind    statement.BoundDatumKind
	literal string
}

// attachBound is the statement's bound with every value resolved.
type attachBound struct {
	// isDefault is set for a DEFAULT bound, which has no strategy or
	// values: its proof is rendered from the parent's other partitions
	// (deriveDefaultBoundCheck).
	isDefault    bool
	strategy     statement.PartitionStrategy
	lower, upper []boundValue
	// equalPrefix counts the leading range columns whose lower and upper
	// values are equal under the key's equality operator. The server states
	// each as key = value rather than as OR arms.
	equalPrefix        int
	list               []boundValue
	modulus, remainder int
}

// attachBoundCheck renders the two proofs of an attach: check, the CHECK
// expression on the attached table that implies its partition constraint,
// and defaultExclusion, the one on the DEFAULT partition that excludes the
// new bound, empty for a hash bound, whose parent has no DEFAULT partition.
// defaultExclusion is the NOT of the bound the server writes for the DEFAULT
// partition (get_proposed_default_constraint): for a range, NOT of the whole
// check, IS NOT NULL terms included, so a row with a NULL in any key column
// stays in the DEFAULT partition whatever its other columns hold; for a
// list, NOT of the listed values, which a NULL key passes unless the new
// bound lists NULL.
//
// Under a parent that is itself a partition, the server proves the new
// bound ANDed with the parent's own partition constraint, so check is that
// constraint ANDed with the bound's. The DEFAULT partition is the parent's,
// whose rows already meet the parent's constraint, and the server proves it
// against the NOT of the new bound alone, so defaultExclusion stays that.
func attachBoundCheck(key attachKey, bound attachBound) (check, defaultExclusion string, err error) {
	if bound.strategy != key.strategy {
		return "", "", fmt.Errorf("%w: the bound is a %s bound and the table is partitioned by %s",
			errAttachBoundUnprovable, bound.strategy, key.strategy)
	}
	switch key.strategy {
	case statement.PartitionByRange:
		check, defaultExclusion, err = rangeBoundCheck(key, bound)
	case statement.PartitionByList:
		check, defaultExclusion, err = listBoundCheck(key, bound)
	case statement.PartitionByHash:
		check, err = hashBoundCheck(key, bound)
	default:
		return "", "", fmt.Errorf("%w: unknown partition strategy %q", ErrInvariantViolation, key.strategy)
	}
	if err != nil {
		return "", "", err
	}
	return underParentConstraint(key, check), defaultExclusion, nil
}

// underParentConstraint is check ANDed with the parent's own partition
// constraint when the parent is itself a partition: the server proves a
// partition's constraint as its parent's ANDed with its own, at every level
// (generate_partition_qual). Under a parent that is no partition, check is
// returned as it is.
func underParentConstraint(key attachKey, check string) string {
	if key.parentConstraint == "" {
		return check
	}
	if check == noOtherPartitionsCheck {
		return "(" + key.parentConstraint + ")"
	}
	return "(" + key.parentConstraint + ") AND " + check
}

// rangeBoundCheck mirrors get_qual_for_range: IS NOT NULL on every key
// column, key = value for the equal prefix, then the lower and the upper
// bound each as OR arms over the remaining columns.
func rangeBoundCheck(key attachKey, bound attachBound) (string, string, error) {
	terms, err := rangeBoundTerms(key, bound)
	if err != nil {
		return "", "", err
	}
	all := append(notNullTerms(key.columns), terms...)
	return strings.Join(all, " AND "), negation(all), nil
}

// rangeBoundTerms is the range bound without its IS NOT NULL terms: key =
// value for the equal prefix, then the lower and the upper bound each as OR
// arms, as get_qual_for_range writes it for one partition of a DEFAULT
// partition's constraint.
func rangeBoundTerms(key attachKey, bound attachBound) ([]string, error) {
	n := len(key.columns)
	if len(bound.lower) != n || len(bound.upper) != n {
		return nil, fmt.Errorf("%w: the range bound has %d and %d values for a %d-column key",
			errAttachBoundUnprovable, len(bound.lower), len(bound.upper), n)
	}
	if err := checkRangeSide("FROM", bound.lower); err != nil {
		return nil, err
	}
	if err := checkRangeSide("TO", bound.upper); err != nil {
		return nil, err
	}
	if bound.equalPrefix < 0 || bound.equalPrefix >= n {
		return nil, fmt.Errorf("%w: the range bound's lower and upper values are equal on %d of %d columns, an empty range",
			errAttachBoundUnprovable, bound.equalPrefix, n)
	}
	var terms []string
	for i := range bound.equalPrefix {
		c := key.columns[i]
		terms = append(terms, comparison(c, c.eq, bound.lower[i]))
	}
	if lower := rangeArms(key.columns, bound.lower, bound.equalPrefix, true); lower != "" {
		terms = append(terms, lower)
	}
	if upper := rangeArms(key.columns, bound.upper, bound.equalPrefix, false); upper != "" {
		terms = append(terms, upper)
	}
	if len(terms) == 0 {
		return nil, fmt.Errorf("%w: the range bound is unbounded on both sides, so only the IS NOT NULL of its key would describe it",
			errAttachBoundUnprovable)
	}
	return terms, nil
}

// noOtherPartitionsCheck is the proof of a DEFAULT partition attached to a
// parent with no other partition. Its own partition constraint is empty, so
// under a parent that is no partition the ATTACH proves nothing and any
// validated CHECK serves.
const noOtherPartitionsCheck = "true"

// defaultBoundCheck renders the CHECK on a table attached as the DEFAULT
// partition: the NOT of every other partition's bound, as the server writes
// a DEFAULT partition's constraint (get_qual_for_range, get_qual_for_list
// with is_default). For a range key it is NOT of the key's IS NOT NULL terms
// ANDed with the OR of each partition's terms (rangeBoundTerms), so a row
// with a NULL in any key column stays. For a list key it is NOT of one list
// bound holding every partition's values, which the caller passes in the
// server's order: the key's own sort order, the array the server builds. A
// NOT of each partition's own constraint ORed together would hold the same
// rows, and the server's implication proof would not accept it. A hash
// key's parent takes no DEFAULT partition. Under a parent that is itself a
// partition, the CHECK is the parent's own constraint ANDed with that NOT
// (underParentConstraint).
func defaultBoundCheck(key attachKey, others []attachBound) (string, error) {
	check, err := defaultOwnBoundCheck(key, others)
	if err != nil {
		return "", err
	}
	return underParentConstraint(key, check), nil
}

// defaultOwnBoundCheck is defaultBoundCheck without the parent's own
// constraint.
func defaultOwnBoundCheck(key attachKey, others []attachBound) (string, error) {
	if key.strategy == statement.PartitionByHash {
		return "", fmt.Errorf("%w: a hash-partitioned table cannot have a DEFAULT partition", errAttachBoundUnprovable)
	}
	if len(others) == 0 {
		return noOtherPartitionsCheck, nil
	}
	switch key.strategy {
	case statement.PartitionByRange:
		return defaultRangeCheck(key, others)
	case statement.PartitionByList:
		var all attachBound
		all.strategy = statement.PartitionByList
		for _, o := range others {
			all.list = append(all.list, o.list...)
		}
		check, _, err := listBoundCheck(key, all)
		if err != nil {
			return "", err
		}
		return "NOT (" + check + ")", nil
	default:
		return "", fmt.Errorf("%w: unknown partition strategy %q", ErrInvariantViolation, key.strategy)
	}
}

// defaultRangeCheck is defaultBoundCheck for a range key.
func defaultRangeCheck(key attachKey, others []attachBound) (string, error) {
	parts := make([]string, 0, len(others))
	for _, o := range others {
		terms, err := rangeBoundTerms(key, o)
		if err != nil {
			return "", err
		}
		parts = append(parts, conjunction(terms))
	}
	covered := parts[0]
	if len(parts) > 1 {
		covered = "(" + strings.Join(parts, " OR ") + ")"
	}
	return negation(append(notNullTerms(key.columns), covered)), nil
}

// checkRangeSide refuses a side the server would not accept as written:
// NULL, an expression, or a value after MINVALUE or MAXVALUE.
func checkRangeSide(side string, values []boundValue) error {
	infinite := false
	for _, v := range values {
		switch v.kind {
		case statement.BoundMinValue, statement.BoundMaxValue:
			infinite = true
		case statement.BoundValue:
			if infinite {
				return fmt.Errorf("%w: the %s bound has a value after MINVALUE or MAXVALUE", errAttachBoundUnprovable, side)
			}
		default:
			return unprovableValue(v)
		}
	}
	if values[0].kind == statement.BoundMaxValue && side == "FROM" {
		return fmt.Errorf("%w: the range starts at MAXVALUE, an empty range", errAttachBoundUnprovable)
	}
	if values[0].kind == statement.BoundMinValue && side == "TO" {
		return fmt.Errorf("%w: the range ends at MINVALUE, an empty range", errAttachBoundUnprovable)
	}
	return nil
}

// rangeArms is one side of the range as the server writes it: arm k holds
// key = value on the first k remaining columns and the side's comparison on
// the next one. An arm's last comparison is inclusive (>= or <=) where the
// bound includes its edge: a lower bound on its last column or before
// MINVALUE, an upper bound before MAXVALUE. The arms stop at the first
// MINVALUE or MAXVALUE, past which the side bounds nothing.
func rangeArms(columns []attachKeyColumn, side []boundValue, start int, lower bool) string {
	var arms []string
	for last := start; last < len(columns) && side[last].kind == statement.BoundValue; last++ {
		var args []string
		for j := start; j < last; j++ {
			args = append(args, comparison(columns[j], columns[j].eq, side[j]))
		}
		args = append(args, comparison(columns[last], rangeOperator(columns, side, last, lower), side[last]))
		arms = append(arms, conjunction(args))
	}
	switch len(arms) {
	case 0:
		return ""
	case 1:
		return arms[0]
	default:
		return "(" + strings.Join(arms, " OR ") + ")"
	}
}

// rangeOperator is the comparison of an arm's last column.
func rangeOperator(columns []attachKeyColumn, side []boundValue, j int, lower bool) string {
	var next statement.BoundDatumKind
	if j+1 < len(side) {
		next = side[j+1].kind
	}
	c := columns[j]
	if lower {
		if j == len(columns)-1 || next == statement.BoundMinValue {
			return c.ge
		}
		return c.gt
	}
	if next == statement.BoundMaxValue {
		return c.le
	}
	return c.lt
}

// maxExpandedListValues is the server's MAX_SAOP_ARRAY_SIZE: the largest
// array whose elements the implication proof tests one by one.
const maxExpandedListValues = 100

// listBoundCheck mirrors get_qual_for_list: key = ANY of the listed values,
// with IS NULL OR'd in when NULL is listed and IS NOT NULL ANDed in when it
// is not.
func listBoundCheck(key attachKey, bound attachBound) (string, string, error) {
	if len(key.columns) != 1 {
		return "", "", fmt.Errorf("%w: a list partition key has %d columns", ErrInvariantViolation, len(key.columns))
	}
	c := key.columns[0]
	var literals []string
	hasNull := false
	for _, v := range bound.list {
		switch v.kind {
		case statement.BoundValue:
			literals = append(literals, v.literal)
		case statement.BoundNull:
			hasNull = true
		default:
			return "", "", unprovableValue(v)
		}
	}
	// The values stay in one array in the statement's order, the array the
	// server builds, so past the size up to which the implication proof
	// expands an array element by element it still matches it as a whole.
	// That match fails for a relabeled key: the parser coerces the CHECK's
	// array to the operator's input type, and the server's array keeps the
	// key's type.
	if c.relabeled && len(literals) > maxExpandedListValues {
		return "", "", fmt.Errorf("%w: the list bound has %d values, more than the %d the server proves one by one, and the key's type is not its operator class's input type",
			errAttachBoundUnprovable, len(literals), maxExpandedListValues)
	}
	var in string
	if len(literals) > 0 {
		in = c.compared + " " + c.eq + " ANY (ARRAY[" + strings.Join(literals, ", ") + "])"
	}
	switch {
	case hasNull && in == "":
		return c.expr + " IS NULL", "NOT (" + c.expr + " IS NULL)", nil
	case hasNull:
		predicate := "(" + c.expr + " IS NULL OR " + in + ")"
		return predicate, "NOT " + predicate, nil
	case in == "":
		return "", "", fmt.Errorf("%w: the list bound lists no value", errAttachBoundUnprovable)
	default:
		return c.expr + " IS NOT NULL AND " + in, "NOT (" + in + ")", nil
	}
}

// hashBoundCheck mirrors get_qual_for_hash: satisfies_hash_partition of the
// parent, the modulus, the remainder, and every key column. The server's
// call carries no input collation, and the parser gives a collatable
// argument one, so the two never compare equal and a collatable hash key is
// refused.
func hashBoundCheck(key attachKey, bound attachBound) (string, error) {
	if bound.modulus <= 0 || bound.remainder < 0 || bound.remainder >= bound.modulus {
		return "", fmt.Errorf("%w: hash bound MODULUS %d, REMAINDER %d", errAttachBoundUnprovable, bound.modulus, bound.remainder)
	}
	args := []string{
		"CAST(" + key.parentLiteral + " AS pg_catalog.regclass)",
		strconv.Itoa(bound.modulus),
		strconv.Itoa(bound.remainder),
	}
	for _, c := range key.columns {
		if c.collatable {
			return "", fmt.Errorf("%w: hash key %s has a collatable type, and the server's hash partition constraint never matches a CHECK over it",
				errAttachBoundUnprovable, c.expr)
		}
		args = append(args, c.expr)
	}
	return "pg_catalog.satisfies_hash_partition(" + strings.Join(args, ", ") + ")", nil
}

func notNullTerms(columns []attachKeyColumn) []string {
	terms := make([]string, 0, len(columns))
	for _, c := range columns {
		terms = append(terms, c.expr+" IS NOT NULL")
	}
	return terms
}

func comparison(c attachKeyColumn, operator string, v boundValue) string {
	return c.compared + " " + operator + " " + v.literal
}

func conjunction(args []string) string {
	if len(args) == 1 {
		return args[0]
	}
	return "(" + strings.Join(args, " AND ") + ")"
}

func negation(terms []string) string {
	return "NOT (" + strings.Join(terms, " AND ") + ")"
}

func unprovableValue(v boundValue) error {
	switch v.kind {
	case statement.BoundNull:
		return fmt.Errorf("%w: a range bound cannot hold NULL", errAttachBoundUnprovable)
	case statement.BoundExpression:
		return fmt.Errorf("%w: a bound value is an expression, not a plain constant, so its value is not fixed until the attach evaluates it", errAttachBoundUnprovable)
	case statement.BoundMinValue, statement.BoundMaxValue:
		return fmt.Errorf("%w: a list bound cannot hold MINVALUE or MAXVALUE", errAttachBoundUnprovable)
	default:
		return fmt.Errorf("%w: unknown bound value kind %d", ErrInvariantViolation, v.kind)
	}
}
