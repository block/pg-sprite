package migrate

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/diffplan"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
)

// Facts is one introspection pass over the statement's target table. Both
// [Run] and a dry-run plan classify from one Facts value, so execution and
// its plan describe the same live state.
type Facts struct {
	// Classifier feeds [planner.Classify]. Statements without a single
	// table target (index drops, REINDEX) and missing tables classify
	// with zero facts — a strictly more conservative plan.
	Classifier planner.Facts

	// Target carries the preflight facts (partitioning, server major)
	// for plan-time partition checks; zero whenever Classifier is.
	Target preflight.TargetFacts

	// Schema is the schema the facts describe: the statement's
	// qualification, or the schema an unqualified table resolves to on the
	// session search_path, the one Run resolves it to. An unqualified table
	// the search_path does not show is looked up in public, and reported
	// missing; a statement without a single table target carries its own
	// qualification.
	Schema string

	// Table is the table the facts describe: the statement's target, or,
	// for an ALTER INDEX ... RENAME TO, which names no table, the table
	// that owns the renamed index; empty for a statement without a single
	// table target.
	Table string

	// TableExists mirrors the introspection outcome for a plan report:
	// true when the table was found, false when it was looked up and
	// missing, nil when the statement has no single table target to
	// introspect.
	TableExists *bool
}

// LiveFacts introspects the statement's target table for classifier facts.
// For an ALTER TABLE that retypes or drops a column it reads which views
// and policies depend on each column (preflight.ReadColumnDependents), the
// session time zone (preflight.SessionTimeZone), and which columns an
// index or a foreign key reads (preflight.KeyedColumns), a partitioned
// index reads (preflight.PartitionedIndexes), or a CHECK reads
// (preflight.CheckedColumns), and
// for one that adds columns, has the server prove whether each one
// rewrites the table (preflight.AddColumnRewrites), and for each of those
// with no DEFAULT of its own whether it is NOT NULL, as spelled or through
// its domain or an inline PRIMARY KEY, and the table holds a row it would
// be NULL in (preflight.NullFilledColumns), and which columns it adds once
// the table has no column number left (preflight.ReadColumnNumbers). For one that adds an unnamed CHECK or
// FOREIGN KEY, or a column with an inline CHECK, it also reads the constraint names the schema already uses,
// so the safer sequence names the constraint as the server would. For
// every table it reads the logical replication subscriptions that write
// it (preflight.ReadSubscriptions). For one that adds columns it also
// reads the publications that would send them and the replication slots
// that may read those (preflight.ReadTablePublishing). For an ALTER TABLE
// it has the server prove whether each default it sets and each CHECK it
// adds refers to anything a user defined (preflight.ProveExpressions), and
// for one that sets NOT NULL it reads which columns a validated CHECK
// (column IS NOT NULL) already covers (preflight.ValidatedNotNullColumns),
// which are already NOT NULL (preflight.NotNullColumns), and which carry the
// helper CHECK an earlier run of the online sequence left (notNullHelpers).
// For one that sets the tablespace of a partitioned parent it reads whether
// the tablespace exists and the role may name it
// (preflight.ReadTablespaceUse).
func LiveFacts(ctx context.Context, pool *pgxpool.Pool,
	st statement.Statement) (Facts, error) {
	if st.Kind() == statement.KindRenameIndex {
		return renamedIndexFacts(ctx, pool, st)
	}
	if st.Kind() == statement.KindAddEnumValue {
		return enumTypeFacts(ctx, pool, st)
	}
	if st.Kind() == statement.KindCreateEnumType {
		// A type that does not exist yet has no live facts to read.
		return Facts{Schema: st.EnumType().Schema}, nil
	}
	if st.Kind() == statement.KindCreateExtension {
		// Nor does an extension that is not installed yet.
		return Facts{Schema: st.Extension().Schema}, nil
	}
	if st.Kind() == statement.KindCreateSequence {
		// Nor does a sequence that does not exist yet.
		return Facts{Schema: st.Sequence().Schema}, nil
	}
	if st.Table() == "" {
		return Facts{Schema: st.Schema()}, nil
	}
	schema, err := factsSchema(ctx, pool, st)
	if err != nil {
		return Facts{}, err
	}
	live, err := schemadiff.Introspect(ctx, pool, schema, st.Table())
	switch {
	case errors.Is(err, schemadiff.ErrTableNotFound):
		exists := false
		return Facts{Schema: schema, Table: st.Table(), TableExists: &exists}, nil
	case err != nil:
		return Facts{}, err
	}
	targetFacts, err := preflight.LookupTargetFacts(ctx, pool, schema, st.Table())
	if err != nil {
		return Facts{}, err
	}
	classifier := planner.FactsFrom(live)
	if classifier.Subscriptions, err = preflight.ReadSubscriptions(ctx, pool, schema, st.Table()); err != nil {
		return Facts{}, err
	}
	adds, err := addsColumn(st)
	if err != nil {
		return Facts{}, err
	}
	changes, err := retypesOrDropsColumn(st)
	if err != nil {
		return Facts{}, err
	}
	if changes {
		deps, err := preflight.ReadColumnDependents(ctx, pool, schema, st.Table())
		if err != nil {
			return Facts{}, err
		}
		classifier.DependentViews, classifier.DropDependentViews, classifier.OwnDependentViews = deps.Views.Tree, deps.Views.Drop, deps.Views.Own
		classifier.MaterializedViews = deps.MaterializedViews
		classifier.ViewReaders = deps.ViewReaders
		classifier.DependentPolicies, classifier.DropDependentPolicies, classifier.OwnDependentPolicies = deps.Policies.Tree, deps.Policies.Drop, deps.Policies.Own
		classifier.DependentTriggers = planner.ColumnDependents(deps.Triggers)
		classifier.DependentRules = planner.ColumnDependents(deps.Rules)
		classifier.TriggerReads = planner.ColumnDependents(deps.TriggerReads)
		classifier.UncheckedTriggers = planner.ColumnDependents(deps.UncheckedTriggers)
		classifier.DependentPublications = planner.ColumnDependents(deps.Publications)
		classifier.DependentGeneratedColumns = planner.ColumnDependents(deps.GeneratedColumns)
		classifier.GeneratedColumnCopies = planner.ColumnDependents(deps.GeneratedColumnCopies)
		classifier.PartitionKeys = planner.ColumnDependents(deps.PartitionKeys)
		if classifier.SessionTimeZone, err = preflight.SessionTimeZone(ctx, pool); err != nil {
			return Facts{}, err
		}
		if classifier.KeyedColumns, err = preflight.KeyedColumns(ctx, pool, schema, st.Table()); err != nil {
			return Facts{}, err
		}
		if classifier.PartitionedIndexes, err = preflight.PartitionedIndexes(ctx, pool, schema, st.Table()); err != nil {
			return Facts{}, err
		}
		if classifier.CheckedColumns, err = preflight.CheckedColumns(ctx, pool, schema, st.Table()); err != nil {
			return Facts{}, err
		}
	}
	if st.Kind() == statement.KindAlterTable {
		proof, err := preflight.ProveExpressions(ctx, pool, schema, st.Table(), st.SQL())
		if err != nil {
			return Facts{}, err
		}
		classifier.DefaultsRunNoUserCode, classifier.ChecksRunNoUserCode = proof.DefaultsRunNoUserCode, proof.ChecksRunNoUserCode
	}
	setsNotNull, err := hasOp(st, statement.OpSetNotNull)
	if err != nil {
		return Facts{}, err
	}
	if setsNotNull {
		if classifier.ValidatedNotNull, err = preflight.ValidatedNotNullColumns(ctx, pool, schema, st.Table()); err != nil {
			return Facts{}, err
		}
		if classifier.NotNullColumns, err = preflight.NotNullColumns(ctx, pool, schema, st.Table()); err != nil {
			return Facts{}, err
		}
		if classifier.NotNullHelpers, err = notNullHelpers(ctx, pool, schema, st); err != nil {
			return Facts{}, err
		}
	}
	if adds {
		if classifier.AddColumnProofs, err = preflight.AddColumnRewrites(ctx, pool, schema, st.Table(), st.SQL()); err != nil {
			return Facts{}, err
		}
		if classifier.Publishing, err = preflight.ReadTablePublishing(ctx, pool, schema, st.Table()); err != nil {
			return Facts{}, err
		}
	}
	candidates, err := nullFillCandidates(st, classifier.ColumnTypes)
	if err != nil {
		return Facts{}, err
	}
	if classifier.NullFilledColumns, err = preflight.NullFilledColumns(ctx, pool, schema, st.Table(), st.SQL(), candidates); err != nil {
		return Facts{}, err
	}
	if adds {
		numbers, err := preflight.ReadColumnNumbers(ctx, pool, schema, st.Table())
		if err != nil {
			return Facts{}, err
		}
		classifier.ColumnNumbers = numbers
		ops, err := statement.ParseOps(st.SQL())
		if err != nil {
			return Facts{}, fmt.Errorf("read the operations of %q: %w", st.SQL(), err)
		}
		classifier.ColumnLimitReached, _ = planner.ColumnsPastLimit(ops, classifier.ColumnTypes, numbers.Left)
	}
	if classifier.Storage == planner.StoragePartitionedParent {
		if classifier.Tablespaces, err = parentTablespaces(ctx, pool, st); err != nil {
			return Facts{}, err
		}
	}
	names, err := addsUnnamedValidatableConstraint(st)
	if err != nil {
		return Facts{}, err
	}
	if names {
		if classifier.ConstraintNames, err = preflight.SchemaConstraintNames(ctx, pool, schema); err != nil {
			return Facts{}, err
		}
	}
	exists := true
	return Facts{
		Schema:      schema,
		Table:       st.Table(),
		Classifier:  classifier,
		Target:      targetFacts,
		TableExists: &exists,
	}, nil
}

// factsSchema is the schema LiveFacts reads st's table in: its
// qualification, or where the session search_path resolves the unqualified
// name, so a dry-run reads the table Run would act on. A name the
// search_path does not show falls back to ResolvedSchema, where the table
// is then reported missing.
func factsSchema(ctx context.Context, pool *pgxpool.Pool, st statement.Statement) (string, error) {
	if st.Schema() != "" {
		return st.Schema(), nil
	}
	// INV: CO-9 — every function, operator, and relation is
	// pg_catalog-qualified, so a planted overload on the session's
	// search_path cannot resolve the name to another relation's schema.
	// to_regclass itself resolves the bare name on that path, as Run's
	// resolveTarget does.
	const q = `
		SELECT n.nspname
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
		WHERE c.oid OPERATOR(pg_catalog.=) pg_catalog.to_regclass(pg_catalog.quote_ident($1))`
	var schema string
	err := pool.QueryRow(ctx, q, st.Table()).Scan(&schema)
	if errors.Is(err, pgx.ErrNoRows) {
		return ResolvedSchema(st), nil
	}
	if err != nil {
		return "", fmt.Errorf("resolve %s against search_path: %w", st.Table(), err)
	}
	return schema, nil
}

// ResolvedSchema is the schema the engine plans against: the statement's
// qualification, or public — the default the engine introspects — when a
// table-targeted statement leaves it unqualified. A report carries the
// resolved name, never the submitted one: a stored plan must not depend on
// the reader's search_path to say which table it describes.
func ResolvedSchema(st statement.Statement) string {
	if st.Schema() == "" && st.Table() != "" {
		return "public"
	}
	return st.Schema()
}

// addsColumn reports whether st is an ALTER TABLE with an ADD COLUMN, the
// only statement whose classification the server's rewrite proof decides.
func addsColumn(st statement.Statement) (bool, error) {
	if st.Kind() != statement.KindAlterTable {
		return false, nil
	}
	ops, err := statement.ParseOps(st.SQL())
	if err != nil {
		return false, fmt.Errorf("read the operations of %q: %w", st.SQL(), err)
	}
	return slices.ContainsFunc(ops, func(op statement.Op) bool { return op.Kind == statement.OpAddColumn }), nil
}

// hasOp reports whether st is an ALTER TABLE with an operation of kind.
func hasOp(st statement.Statement, kind statement.OpKind) (bool, error) {
	if st.Kind() != statement.KindAlterTable {
		return false, nil
	}
	ops, err := statement.ParseOps(st.SQL())
	if err != nil {
		return false, fmt.Errorf("read the operations of %q: %w", st.SQL(), err)
	}
	return slices.ContainsFunc(ops, func(op statement.Op) bool { return op.Kind == kind }), nil
}

// notNullHelpers names the columns st sets NOT NULL whose helper CHECK an
// earlier run of the online sequence left on schema.st's table
// (diffplan.LeftoverNotNullHelpers), so the planner resumes that sequence at
// the helper instead of adding it again or calling the column done.
func notNullHelpers(ctx context.Context, pool *pgxpool.Pool, schema string, st statement.Statement) (map[string]bool, error) {
	left, err := diffplan.LeftoverNotNullHelpers(ctx, pool, schema, st.Table())
	if err != nil {
		return nil, err
	}
	if len(left) == 0 {
		return nil, nil
	}
	ops, err := statement.ParseOps(st.SQL())
	if err != nil {
		return nil, fmt.Errorf("read the operations of %q: %w", st.SQL(), err)
	}
	helpers := make(map[string]bool)
	for _, op := range ops {
		if op.Kind != statement.OpSetNotNull {
			continue
		}
		name := planner.NotNullHelperName(st.Table(), op.Column)
		if slices.ContainsFunc(left, func(h schemadiff.DroppedObject) bool { return h.Name == name }) {
			helpers[op.Column] = true
		}
	}
	return helpers, nil
}

// nullFillCandidates names the columns an ALTER TABLE st adds with no
// DEFAULT of their own, given the table's live columns
// (planner.NullFillCandidates).
func nullFillCandidates(st statement.Statement, columns map[string]string) ([]string, error) {
	if st.Kind() != statement.KindAlterTable {
		return nil, nil
	}
	ops, err := statement.ParseOps(st.SQL())
	if err != nil {
		return nil, fmt.Errorf("read the operations of %q: %w", st.SQL(), err)
	}
	return planner.NullFillCandidates(ops, columns), nil
}

// retypesOrDropsColumn reports whether st is an ALTER TABLE that changes a
// column's type or drops a column, the two changes a view or policy
// reading the column blocks.
func retypesOrDropsColumn(st statement.Statement) (bool, error) {
	if st.Kind() != statement.KindAlterTable {
		return false, nil
	}
	ops, err := statement.ParseOps(st.SQL())
	if err != nil {
		return false, fmt.Errorf("read the operations of %q: %w", st.SQL(), err)
	}
	return slices.ContainsFunc(ops, func(op statement.Op) bool {
		return op.Kind == statement.OpAlterColumnType || op.Kind == statement.OpDropColumn
	}), nil
}

// parentTablespaces reads, for an ALTER TABLE of a partitioned parent,
// whether the connected role may name each tablespace a SET TABLESPACE in it
// names (preflight.ReadTablespaceUse); nil when it sets none.
func parentTablespaces(ctx context.Context, pool *pgxpool.Pool, st statement.Statement) (map[string]preflight.TablespaceUse, error) {
	if st.Kind() != statement.KindAlterTable {
		return nil, nil
	}
	ops, err := statement.ParseOps(st.SQL())
	if err != nil {
		return nil, fmt.Errorf("read the operations of %q: %w", st.SQL(), err)
	}
	var uses map[string]preflight.TablespaceUse
	for _, op := range ops {
		if op.Kind != statement.OpSetTablespace {
			continue
		}
		use, err := preflight.ReadTablespaceUse(ctx, pool, op.Name)
		if err != nil {
			return nil, err
		}
		if uses == nil {
			uses = make(map[string]preflight.TablespaceUse)
		}
		uses[op.Name] = use
	}
	return uses, nil
}

// addsUnnamedValidatableConstraint reports whether st is an ALTER TABLE
// adding a CHECK or FOREIGN KEY it does not name, or adding a column with
// an inline CHECK, which the safer sequence names when the statement does
// not. The operation does not carry an inline check's name, so a named one
// reads the names too.
func addsUnnamedValidatableConstraint(st statement.Statement) (bool, error) {
	if st.Kind() != statement.KindAlterTable {
		return false, nil
	}
	ops, err := statement.ParseOps(st.SQL())
	if err != nil {
		return false, fmt.Errorf("read the operations of %q: %w", st.SQL(), err)
	}
	return slices.ContainsFunc(ops, func(op statement.Op) bool {
		if op.Kind == statement.OpAddColumn {
			return slices.Contains(op.InlineConstraints, statement.ConstraintCheck)
		}
		validatable := op.Constraint == statement.ConstraintCheck || op.Constraint == statement.ConstraintForeignKey
		return op.Kind == statement.OpAddConstraint && validatable && op.Name == ""
	}), nil
}
