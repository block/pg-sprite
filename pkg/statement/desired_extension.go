package statement

import (
	"errors"
	"fmt"
	"slices"

	pganalyze "github.com/pganalyze/pg_query_go/v6"
	pgquery "github.com/wasilibs/go-pgquery"
)

// ErrExtensionAlone is returned for a statement in a desired extension file
// other than its one CREATE EXTENSION: the file declares one extension, and
// a table, a type, or a second extension belongs in a file of its own. The
// parser returns it inside an [*ExtensionFileError], which names the refused
// statement.
var ErrExtensionAlone = errors.New("a desired extension file holds exactly one CREATE EXTENSION and nothing else")

// ExtensionFileError is [ErrExtensionAlone] for one statement of a desired
// extension file.
type ExtensionFileError struct {
	// SQL is the refused statement as [DisallowedStatementError.SQL]
	// names it.
	SQL string
	// Object is the object the statement declares, which belongs in a
	// desired file of its own.
	Object DeclaredObject
}

func (e *ExtensionFileError) Error() string {
	return fmt.Sprintf("%v: %s", ErrExtensionAlone, e.SQL)
}

// Unwrap returns [ErrExtensionAlone].
func (e *ExtensionFileError) Unwrap() error { return ErrExtensionAlone }

// DesiredExtension proves a desired-state schema file declares exactly one
// extension: a single CREATE EXTENSION, with or without IF NOT EXISTS, whose
// options are at most SCHEMA and VERSION. Only [ParseDesiredFile] produces a
// non-zero value.
//
// The file declares that the extension is installed, and, when it names
// them, in which schema and at which version. IF NOT EXISTS declares the
// same thing as the plain form, since an extension's presence and those two
// attributes are all a plan compares. A plan creates the extension when the
// database lacks it and otherwise requires the live extension to hold the
// declared schema and version. It never updates, moves, or drops a live
// extension.
type DesiredExtension struct {
	spec      ExtensionSpec
	statement Statement
}

// Name returns the extension's name.
func (d DesiredExtension) Name() string { return d.spec.Name }

// Spec returns what the file declares: the name, and the schema and
// version when the file names them.
func (d DesiredExtension) Spec() ExtensionSpec { return d.spec }

// Statements returns the file's one CREATE EXTENSION in the deparser's
// canonical form, IF NOT EXISTS kept as the file wrote it. The slice is a
// copy.
func (d DesiredExtension) Statements() []Statement { return []Statement{d.statement} }

// declaresExtension reports whether a parsed file selects the extension
// front door: some statement is a CREATE EXTENSION and none is a CREATE
// TABLE or a CREATE TYPE ... AS ENUM. A table or enum type file that also
// holds an extension stays that file, so its refusal names the CREATE
// EXTENSION.
func declaresExtension(tree *pganalyze.ParseResult) bool {
	return slices.ContainsFunc(tree.GetStmts(), func(raw *pganalyze.RawStmt) bool {
		return raw.GetStmt().GetCreateExtensionStmt() != nil
	}) && !slices.ContainsFunc(tree.GetStmts(), func(raw *pganalyze.RawStmt) bool {
		return raw.GetStmt().GetCreateStmt() != nil || raw.GetStmt().GetCreateEnumStmt() != nil
	})
}

// parseDesiredExtensionTree admits tree, the parse of a source file that
// declares an extension: the file's only statement is one CREATE EXTENSION
// in a form [createdExtension] accepts.
func parseDesiredExtensionTree(source *desiredSource, tree *pganalyze.ParseResult) (DesiredExtension, error) {
	var desired DesiredExtension
	refused := newRefusalCollector(source)
	declared := false
	for i, raw := range tree.GetStmts() {
		node := raw.GetStmt()
		create := node.GetCreateExtensionStmt()
		if create == nil || declared {
			if err := refused.refuse(i, raw, extensionFileExtraRefusal(source, raw)); err != nil {
				return DesiredExtension{}, err
			}
			continue
		}
		declared = true
		spec, ifNotExists, err := createdExtension(create)
		if err != nil {
			if err := refused.refuse(i, raw, err); err != nil {
				return DesiredExtension{}, err
			}
			continue
		}
		sql, err := deparseOne(node)
		if err != nil {
			return DesiredExtension{}, fmt.Errorf("statement %d: %w", i+1, err)
		}
		if err := confirmCanonicalExtension(sql, spec, ifNotExists); err != nil {
			return DesiredExtension{}, fmt.Errorf("statement %d: %w", i+1, err)
		}
		st, err := ParseOne(sql)
		if err != nil {
			return DesiredExtension{}, fmt.Errorf("statement %d: classify %s: %w", i+1, sql, err)
		}
		desired = DesiredExtension{spec: spec, statement: st}
	}
	if err := refused.err(); err != nil {
		return DesiredExtension{}, err
	}
	return desired, nil
}

// confirmCanonicalExtension parses sql, the canonical form of a file's
// CREATE EXTENSION, and refuses unless it declares the same extension, with
// the same IF NOT EXISTS, as the file does.
func confirmCanonicalExtension(sql string, spec ExtensionSpec, ifNotExists bool) error {
	tree, err := pgquery.Parse(sql)
	if err != nil {
		return fmt.Errorf("parse the canonical form %s: %w", sql, err)
	}
	stmts := tree.GetStmts()
	if len(stmts) != 1 || stmts[0].GetStmt().GetCreateExtensionStmt() == nil {
		return fmt.Errorf("the canonical form %s is not one CREATE EXTENSION", sql)
	}
	again, againIfNotExists, err := createdExtension(stmts[0].GetStmt().GetCreateExtensionStmt())
	if err != nil {
		return fmt.Errorf("the canonical form %s: %w", sql, err)
	}
	if again != spec || againIfNotExists != ifNotExists {
		return fmt.Errorf("the canonical form %s does not declare the extension the file does", sql)
	}
	return nil
}

// extensionFileExtraRefusal returns the refusal for raw, a statement of an
// extension file other than its one CREATE EXTENSION. A statement another
// desired file holds is told it belongs in a file of its own; any other is
// refused as a table file refuses it.
func extensionFileExtraRefusal(source *desiredSource, raw *pganalyze.RawStmt) error {
	if !heldByADesiredFile(raw.GetStmt()) {
		return disallowedStatement(source, raw)
	}
	sql, _, err := refusedStatement(source, raw)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrExtensionAlone, err)
	}
	return &ExtensionFileError{SQL: sql, Object: declaredObject(raw.GetStmt())}
}
