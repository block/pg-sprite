// This file mirrors how PostgreSQL collapses a CREATE TABLE's constraints
// that describe the same index into one (transformIndexConstraints in
// parse_utilcmd.c), so the names ImplicitRelationNames predicts are the
// indexes the server builds, not one per constraint written.

package statement

import (
	"slices"

	pganalyze "github.com/pganalyze/pg_query_go/v6"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// collapseRedundant returns the indexes the server keeps from ordered, which
// is in the order the server builds them (the PRIMARY KEY first). An index
// whose definition equals one kept before it builds nothing, and when the
// kept one states no name it takes the dropped one's stated name, as the
// server transfers it.
func collapseRedundant(ordered []indexNameChoice) []indexNameChoice {
	kept := make([]indexNameChoice, 0, len(ordered))
	for _, choice := range ordered {
		i := slices.IndexFunc(kept, choice.sameDefinition)
		if i < 0 {
			kept = append(kept, choice)
			continue
		}
		if kept[i].stated == "" {
			kept[i].stated = choice.stated
		}
	}
	return kept
}

// sameDefinition reports whether the server would build c and other as one
// index.
func (c indexNameChoice) sameDefinition(other indexNameChoice) bool {
	return proto.Equal(c.definition, other.definition)
}

// indexDefinition returns the parts of a constraint the server compares
// when it collapses two into one index: the key columns, the INCLUDE
// columns, the EXCLUDE elements and operators, the access method, the
// predicate, NULLS NOT DISTINCT, and deferrability. The constraint's kind,
// name, storage options, and tablespace are left out, as the server leaves
// them out, so a UNIQUE over the PRIMARY KEY's columns collapses into it.
// Parse locations are cleared, since the server's comparison ignores them.
func indexDefinition(con *pganalyze.Constraint, keys []*pganalyze.Node, deferral constraintDeferral) *pganalyze.Constraint {
	def := proto.Clone(&pganalyze.Constraint{
		Keys:             keys,
		Including:        con.GetIncluding(),
		Exclusions:       con.GetExclusions(),
		AccessMethod:     con.GetAccessMethod(),
		WhereClause:      con.GetWhereClause(),
		NullsNotDistinct: con.GetNullsNotDistinct(),
		Deferrable:       deferral.deferrable,
		Initdeferred:     deferral.initdeferred,
	}).(*pganalyze.Constraint)
	walkMessages(def.ProtoReflect(), func(msg protoreflect.Message) bool {
		if field := msg.Descriptor().Fields().ByName("location"); field != nil {
			msg.Clear(field)
		}
		return true
	})
	return def
}

// constraintDeferral is a constraint's DEFERRABLE and INITIALLY DEFERRED
// state.
type constraintDeferral struct {
	deferrable   bool
	initdeferred bool
}

// inlineDeferral returns the deferral the attribute clauses written after
// the column constraint at index i give it. The grammar parses an inline
// constraint's DEFERRABLE, NOT DEFERRABLE, INITIALLY DEFERRED, and
// INITIALLY IMMEDIATE as separate nodes that follow it, and INITIALLY
// DEFERRED makes the constraint deferrable too, as the server's
// transformConstraintAttrs does.
func inlineDeferral(constraints []*pganalyze.Node, i int) constraintDeferral {
	var deferral constraintDeferral
	for _, node := range constraints[i+1:] {
		switch node.GetConstraint().GetContype() {
		case pganalyze.ConstrType_CONSTR_ATTR_DEFERRABLE:
			deferral.deferrable = true
		case pganalyze.ConstrType_CONSTR_ATTR_NOT_DEFERRABLE:
			deferral.deferrable = false
		case pganalyze.ConstrType_CONSTR_ATTR_DEFERRED:
			deferral.deferrable = true
			deferral.initdeferred = true
		case pganalyze.ConstrType_CONSTR_ATTR_IMMEDIATE:
			deferral.initdeferred = false
		default:
			return deferral
		}
	}
	return deferral
}
