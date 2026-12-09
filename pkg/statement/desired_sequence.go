package statement

import (
	"errors"
	"fmt"
	"slices"

	pganalyze "github.com/pganalyze/pg_query_go/v6"
)

// ErrSequenceAlone is returned for a statement in a desired sequence file
// other than its one CREATE SEQUENCE: the file declares one sequence, and a
// table, a type, or a second sequence belongs in a file of its own. The
// parser returns it inside a [*SequenceFileError], which names the refused
// statement.
var ErrSequenceAlone = errors.New("a desired sequence file holds exactly one CREATE SEQUENCE and nothing else")

// SequenceFileError is [ErrSequenceAlone] for one statement of a desired
// sequence file.
type SequenceFileError struct {
	// SQL is the refused statement as [DisallowedStatementError.SQL]
	// names it.
	SQL string
	// Object is the object the statement declares, which belongs in a
	// desired file of its own.
	Object DeclaredObject
}

func (e *SequenceFileError) Error() string {
	return fmt.Sprintf("%v: %s", ErrSequenceAlone, e.SQL)
}

// Unwrap returns [ErrSequenceAlone].
func (e *SequenceFileError) Unwrap() error { return ErrSequenceAlone }

// DesiredSequence proves a desired-state schema file declares exactly one
// sequence: a single unqualified CREATE SEQUENCE whose options are the ones
// a plain sequence takes (AS, START, INCREMENT, MINVALUE, MAXVALUE, CACHE,
// and CYCLE) with values PostgreSQL accepts. Only [ParseDesiredFile]
// produces a non-zero value.
//
// A plan creates the sequence when the schema lacks it and otherwise
// requires the live sequence to hold the declared parameters. It never
// alters a live sequence, so it never moves the value the sequence hands out
// next.
type DesiredSequence struct {
	name      string
	params    SequenceParams
	statement Statement
}

// Name returns the unqualified name of the sequence.
func (d DesiredSequence) Name() string { return d.name }

// Params returns the declared parameters, with PostgreSQL's defaults filled
// in for the options the file leaves out.
func (d DesiredSequence) Params() SequenceParams { return d.params }

// Statements returns the file's one CREATE SEQUENCE in the deparser's
// canonical form. The slice is a copy.
func (d DesiredSequence) Statements() []Statement { return []Statement{d.statement} }

// SequenceOf returns the sequence st declares, for a caller holding a
// CREATE SEQUENCE statement rather than the file it came from. It reports
// false for any other statement, and for a qualified name, since a desired
// sequence is unqualified.
func SequenceOf(st Statement) (DesiredSequence, bool) {
	if st.Kind() != KindCreateSequence || st.Sequence().Schema != "" {
		return DesiredSequence{}, false
	}
	return DesiredSequence{name: st.Sequence().Name, params: st.CreatedSequence(), statement: st}, true
}

// declaresSequence reports whether a parsed file selects the sequence front
// door: some statement is a CREATE SEQUENCE and none is a CREATE TABLE or a
// CREATE TYPE ... AS ENUM. A table or enum type file that also holds a
// sequence stays that file, so its refusal names the CREATE SEQUENCE.
func declaresSequence(tree *pganalyze.ParseResult) bool {
	return slices.ContainsFunc(tree.GetStmts(), func(raw *pganalyze.RawStmt) bool {
		return raw.GetStmt().GetCreateSeqStmt() != nil
	}) && !slices.ContainsFunc(tree.GetStmts(), func(raw *pganalyze.RawStmt) bool {
		return raw.GetStmt().GetCreateStmt() != nil || raw.GetStmt().GetCreateEnumStmt() != nil
	})
}

// parseDesiredSequenceTree admits tree, the parse of a source file that
// declares a sequence: the file's only statement is one unqualified CREATE
// SEQUENCE in a form [createdSequence] accepts.
func parseDesiredSequenceTree(source *desiredSource, tree *pganalyze.ParseResult) (DesiredSequence, error) {
	var desired DesiredSequence
	refused := newRefusalCollector(source)
	declared := false
	for i, raw := range tree.GetStmts() {
		node := raw.GetStmt()
		create := node.GetCreateSeqStmt()
		if create == nil || declared {
			if err := refused.refuse(i, raw, sequenceFileExtraRefusal(source, raw)); err != nil {
				return DesiredSequence{}, err
			}
			continue
		}
		declared = true
		name, params, err := createdSequence(create)
		if err == nil && name.Schema != "" {
			err = fmt.Errorf("%w: %s.%s", ErrQualifiedName, name.Schema, name.Name)
		}
		if err != nil {
			if err := refused.refuse(i, raw, err); err != nil {
				return DesiredSequence{}, err
			}
			continue
		}
		sql, err := deparseOne(node)
		if err != nil {
			return DesiredSequence{}, fmt.Errorf("statement %d: %w", i+1, err)
		}
		st, err := ParseOne(sql)
		if err != nil {
			return DesiredSequence{}, fmt.Errorf("statement %d: classify %s: %w", i+1, sql, err)
		}
		if st.Kind() != KindCreateSequence || st.CreatedSequence() != params {
			return DesiredSequence{}, fmt.Errorf("statement %d: the canonical form %s does not declare the sequence the file does", i+1, sql)
		}
		desired = DesiredSequence{name: name.Name, params: params, statement: st}
	}
	if err := refused.err(); err != nil {
		return DesiredSequence{}, err
	}
	return desired, nil
}

// sequenceFileExtraRefusal returns the refusal for raw, a statement of a
// sequence file other than its one CREATE SEQUENCE. A statement another
// desired file holds is told it belongs in a file of its own; any other,
// including a CREATE SEQUENCE the sequence file would refuse, is refused as a
// table file refuses it.
func sequenceFileExtraRefusal(source *desiredSource, raw *pganalyze.RawStmt) error {
	if !heldByADesiredFile(raw.GetStmt()) {
		return disallowedStatement(source, raw)
	}
	sql, _, err := refusedStatement(source, raw)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrSequenceAlone, err)
	}
	return &SequenceFileError{SQL: sql, Object: declaredObject(raw.GetStmt())}
}
