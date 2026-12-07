package schemadiff

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/statement"
)

// EnumType is a live enum type: its schema, its name, and its labels in
// the order PostgreSQL sorts them.
type EnumType struct {
	Schema string
	Name   string
	Labels []string
}

// IntrospectEnumType reads the enum type schema.name and its labels in sort
// order. The name is resolved by explicit qualification, never through the
// search_path. A schema with no type of that name is reported with
// [CauseEnumTypeMissing], which a plan answers with [CreateEnumType]. A type
// of that name that is not an enum (a domain, a composite, a range, or a
// table's row type) is refused with [CauseEnumTypeKind], since converging it
// means replacing a type, which a plan never derives. Both are
// [*UnsupportedChangeError] values.
func IntrospectEnumType(ctx context.Context, db *pgxpool.Pool, schema, name string) (EnumType, error) {
	// INV: CO-9 — every catalog relation, function, operator, and type is
	// pg_catalog-qualified, so a planted object on the session's
	// search_path cannot change which type or labels the read describes.
	const q = `
		SELECT t.typtype OPERATOR(pg_catalog.=) 'e',
		       COALESCE(
		           (SELECT pg_catalog.array_agg(e.enumlabel::pg_catalog.text ORDER BY e.enumsortorder)
		            FROM pg_catalog.pg_enum e
		            WHERE e.enumtypid OPERATOR(pg_catalog.=) t.oid),
		           '{}'::pg_catalog.text[])
		FROM pg_catalog.pg_type t
		JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) t.typnamespace
		WHERE n.nspname OPERATOR(pg_catalog.=) $1
		  AND t.typname OPERATOR(pg_catalog.=) $2`
	qualified := schema + "." + name
	var isEnum bool
	var labels []string
	err := db.QueryRow(ctx, q, schema, name).Scan(&isEnum, &labels)
	if errors.Is(err, pgx.ErrNoRows) {
		return EnumType{}, unsupported(CauseEnumTypeMissing,
			"%w: enum type %s does not exist",
			ErrUnsupportedChange, qualified)
	}
	if err != nil {
		return EnumType{}, fmt.Errorf("introspect enum type %s: %w", qualified, err)
	}
	if !isEnum {
		return EnumType{}, unsupported(CauseEnumTypeKind,
			"%w: %s is a type that is not an enum, and a plan never replaces a type",
			ErrUnsupportedChange, qualified)
	}
	return EnumType{Schema: schema, Name: name, Labels: labels}, nil
}

// DiffEnumType derives the statements that converge the live enum type onto
// the desired one: an ALTER TYPE ... ADD VALUE for every desired label the
// type lacks, in declared order. A label that belongs after every live
// label is appended; any other is placed BEFORE the next desired label the
// type already carries, so adding several labels in one gap keeps their
// declared order. Each statement is schema-qualified, canonical, and kind
// [ChangeAddEnumValue].
//
// PostgreSQL can add an enum label but cannot drop or move one. Live labels
// the file lists in another order are refused with
// [CauseEnumValueReordered]. A live label the file no longer lists stays on
// the type: no statement touches it, and [EnumAdvisories] reports it, so a
// file that reverts a label addition still plans. A live label the file
// replaces with a new one in the same place may be a rename, which an added
// label would not perform, so it is refused with [CauseEnumValueRemoved],
// naming the ALTER TYPE ... RENAME VALUE that performs it. An empty result
// means the type carries every label the file lists.
func DiffEnumType(live EnumType, desired statement.DesiredEnumType) ([]Change, error) {
	additions, err := enumLabelAdditions(live, desired)
	if err != nil {
		return nil, err
	}
	var changes []Change
	for _, add := range additions {
		sql := "ALTER TYPE " + pgx.Identifier{live.Schema, live.Name}.Sanitize() + " ADD VALUE " + quoteLiteral(add.label)
		if add.before != "" {
			sql += " BEFORE " + quoteLiteral(add.before)
		}
		canonical, err := statement.Canonical(sql)
		if err != nil {
			return nil, fmt.Errorf("canonicalize derived statement %q: %w", sql, err)
		}
		changes = append(changes, Change{SQL: canonical, Kind: ChangeAddEnumValue})
	}
	return changes, nil
}

// enumLabelAddition is one label a live enum type lacks, with the live label
// it goes BEFORE, or empty when it goes after every label.
type enumLabelAddition struct {
	label  string
	before string
}

// enumLabelAdditions lists the labels desired adds to live, in declared
// order, each placed as DiffEnumType places it: BEFORE the next desired
// label the type already carries, or after every label when none follows.
// It refuses a file the live type cannot converge onto, as DiffEnumType
// does.
func enumLabelAdditions(live EnumType, desired statement.DesiredEnumType) ([]enumLabelAddition, error) {
	if live.Name != desired.Name() {
		return nil, fmt.Errorf("%w: live enum type %q, desired %q", ErrDifferentTypes, live.Name, desired.Name())
	}
	labels := desired.Labels()
	if err := liveLabelsKept(live, labels); err != nil {
		return nil, err
	}
	present := make(map[string]bool, len(live.Labels))
	for _, label := range live.Labels {
		present[label] = true
	}
	var additions []enumLabelAddition
	for i, label := range labels {
		if present[label] {
			continue
		}
		add := enumLabelAddition{label: label}
		if next := slices.IndexFunc(labels[i+1:], func(l string) bool { return present[l] }); next >= 0 {
			add.before = labels[i+1+next]
		}
		additions = append(additions, add)
	}
	return additions, nil
}

// EnumTypeAfter returns the enum type as live carries it once the statements
// DiffEnumType derives for desired have run: every live label where it is,
// and each label the type lacked where its ADD VALUE places it. A live label
// the file no longer lists stays on the type, so the result lists every
// label the type will hold, which can be more than the file declares. It
// refuses a file the live type cannot converge onto, as DiffEnumType does.
//
// A caller that plans a table against a type the same change adds labels to
// uses it, so the plan sees the labels the change commits first.
func EnumTypeAfter(live EnumType, desired statement.DesiredEnumType) (statement.DesiredEnumType, error) {
	additions, err := enumLabelAdditions(live, desired)
	if err != nil {
		return statement.DesiredEnumType{}, err
	}
	labels := slices.Clone(live.Labels)
	for _, add := range additions {
		at := len(labels)
		if add.before != "" {
			at = slices.Index(labels, add.before)
		}
		labels = slices.Insert(labels, at, add.label)
	}
	quoted := make([]string, len(labels))
	for i, label := range labels {
		quoted[i] = quoteLiteral(label)
	}
	sql := "CREATE TYPE " + pgx.Identifier{live.Name}.Sanitize() + " AS ENUM (" + strings.Join(quoted, ", ") + ")"
	st, err := statement.ParseOne(sql)
	if err != nil {
		return statement.DesiredEnumType{}, fmt.Errorf("parse enum type %s.%s with its added labels: %w", live.Schema, live.Name, err)
	}
	after, ok := statement.EnumTypeOf(st)
	if !ok {
		return statement.DesiredEnumType{}, fmt.Errorf("%w: derived statement %q does not declare an enum type", dbconn.ErrInvariantViolation, sql)
	}
	return after, nil
}

// CreateEnumType derives the statement that creates the desired enum type
// in schema when the schema lacks it: one CREATE TYPE ... AS ENUM listing
// the desired labels in declared order, schema-qualified, canonical, and
// kind [ChangeCreateEnumType]. A new type is used by no table yet, so
// creating it locks nothing a session already uses.
func CreateEnumType(schema string, desired statement.DesiredEnumType) ([]Change, error) {
	labels := desired.Labels()
	quoted := make([]string, len(labels))
	for i, label := range labels {
		quoted[i] = quoteLiteral(label)
	}
	sql := "CREATE TYPE " + pgx.Identifier{schema, desired.Name()}.Sanitize() + " AS ENUM (" + strings.Join(quoted, ", ") + ")"
	canonical, err := statement.Canonical(sql)
	if err != nil {
		return nil, fmt.Errorf("canonicalize derived statement %q: %w", sql, err)
	}
	return []Change{{SQL: canonical, Kind: ChangeCreateEnumType}}, nil
}

// EnumAdvisories reports each label of the live enum type that the desired
// file no longer lists, in live order, as an [AdvisoryEnumLabelKept]. It
// describes a type DiffEnumType planned: the labels the plan leaves on the
// type because PostgreSQL cannot drop them.
func EnumAdvisories(live EnumType, desired statement.DesiredEnumType) []Advisory {
	labels := desired.Labels()
	var advisories []Advisory
	for _, label := range live.Labels {
		if !slices.Contains(labels, label) {
			advisories = append(advisories, Advisory{Kind: AdvisoryEnumLabelKept, Label: label})
		}
	}
	return advisories
}

// liveLabelsKept refuses a desired label list PostgreSQL cannot converge
// the live type onto. The live labels the file still lists must keep their
// live order, since a label cannot move. A live label the file dropped is
// refused only when the file lists a new label in its place: between the
// same two kept labels, or at the same end. That is the shape of a rename,
// and adding the new label would leave the old one beside it instead.
func liveLabelsKept(live EnumType, desired []string) error {
	qualified := live.Schema + "." + live.Name
	liveKept := slices.DeleteFunc(slices.Clone(live.Labels), func(l string) bool { return !slices.Contains(desired, l) })
	desiredKept := slices.DeleteFunc(slices.Clone(desired), func(l string) bool { return !slices.Contains(live.Labels, l) })
	if !slices.Equal(desiredKept, liveKept) {
		return unsupported(CauseEnumValueReordered,
			"%w: enum type %s sorts its labels as %s, and the file lists them as %s; PostgreSQL cannot move an "+
				"enum label, so list them in the live order",
			ErrUnsupportedChange, qualified, quoteLabels(liveKept), quoteLabels(desiredKept))
	}
	removed := labelsByGap(live.Labels, desired)
	added := labelsByGap(desired, live.Labels)
	for _, gap := range slices.Sorted(maps.Keys(removed)) {
		old, replacing := removed[gap], added[gap]
		if len(replacing) == 0 {
			continue
		}
		if len(old) == 1 && len(replacing) == 1 {
			rename := "ALTER TYPE " + pgx.Identifier{live.Schema, live.Name}.Sanitize() +
				" RENAME VALUE " + quoteLiteral(old[0]) + " TO " + quoteLiteral(replacing[0])
			return unsupported(CauseEnumValueRemoved,
				"%w: enum type %s carries %s, which the file no longer lists, and the file lists %s in its place; "+
					"PostgreSQL cannot drop an enum label, so to rename it run %s on the database and plan again, "+
					"or list both labels in the file to keep %s and add %s",
				ErrUnsupportedChange, qualified, quoteLiteral(old[0]), quoteLiteral(replacing[0]),
				rename, quoteLiteral(old[0]), quoteLiteral(replacing[0]))
		}
		return unsupported(CauseEnumValueRemoved,
			"%w: enum type %s carries %s, which the file no longer lists, and the file lists %s in their place; "+
				"PostgreSQL cannot drop an enum label, so to rename them run ALTER TYPE %s RENAME VALUE for each "+
				"on the database and plan again, or list the old labels in the file beside the new ones",
			ErrUnsupportedChange, qualified, quoteLabels(old), quoteLabels(replacing),
			pgx.Identifier{live.Schema, live.Name}.Sanitize())
	}
	return nil
}

// labelsByGap groups the labels of list that other lacks by the gap they
// sit in: the number of labels both lists hold that come before them. Two
// lists that hold their shared labels in the same order number the gaps
// alike, so a label one list dropped and a label the other added sit in the
// same gap when they take the same place.
func labelsByGap(list, other []string) map[int][]string {
	gaps := make(map[int][]string)
	shared := 0
	for _, label := range list {
		if slices.Contains(other, label) {
			shared++
			continue
		}
		gaps[shared] = append(gaps[shared], label)
	}
	return gaps
}

// quoteLiteral renders s as an SQL string literal.
func quoteLiteral(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// quoteLabels renders labels as a parenthesized list of SQL string
// literals, the way CREATE TYPE ... AS ENUM lists them.
func quoteLabels(labels []string) string {
	quoted := make([]string, len(labels))
	for i, l := range labels {
		quoted[i] = quoteLiteral(l)
	}
	return "(" + strings.Join(quoted, ", ") + ")"
}
