package executor

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/progress"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
)

// CreateSetType is a new enum type in a create set: the proof that its name
// was free and the CREATE TYPE ... AS ENUM that creates it.
type CreateSetType struct {
	Absent    preflight.AbsentType
	Statement statement.Statement
}

// CreateSetTable is a new table in a create set: the proof that its name was
// free and the desired file that declares it.
type CreateSetTable struct {
	Absent  preflight.AbsentTarget
	Desired statement.DesiredSchema
}

// CreateSetAlter is a change a create set makes to a table the target
// already holds: the proof that the table passed preflight and the
// ALTER TABLE that adds columns of the set's enum types to it.
type CreateSetAlter struct {
	Table     preflight.PreflightedTable
	Statement statement.Statement
}

// CreateSet is every new enum type and table one change creates in one
// schema, and the columns of those types the change adds to tables the
// target already holds. Role proves the session can create in that schema;
// every proof in the set must be minted for the same schema.
type CreateSet struct {
	Role   preflight.CreationRole
	Types  []CreateSetType
	Tables []CreateSetTable
	Alters []CreateSetAlter
}

// CreateSetReport lists the statements a committed create set ran, in the
// order it ran them: the enum types, then each table's statements, with the
// tables ordered so each is created after the tables its foreign keys
// reference, then the changes to live tables.
type CreateSetReport struct {
	Statements []string
}

// CreateSetStepError reports the statement a create set failed at. The set
// runs in one transaction, so nothing it ran before the failure committed.
type CreateSetStepError struct {
	// Step is the failed statement's 1-based position in run order.
	Step int
	// Total is the number of statements the set was admitted with.
	Total int
	// SQL is the failed statement.
	SQL string
	// Err is the statement's underlying failure.
	Err error
}

// Error names the failed statement and says that nothing committed, since
// "what already happened" is the first triage question a failure raises.
func (e *CreateSetStepError) Error() string {
	return fmt.Sprintf("create set statement %d of %d failed; nothing was committed: %v", e.Step, e.Total, e.Err)
}

// Unwrap exposes the statement's failure for errors.Is and errors.As.
func (e *CreateSetStepError) Unwrap() error { return e.Err }

// ErrEmptyCreateSet is returned for a create set with no type and no table.
var ErrEmptyCreateSet = errors.New("the create set creates nothing")

// ErrCreateSetPlanChanged is returned by a reviewed create set whose
// statements, in the order the set would run them, differ from the reviewed
// ones.
var ErrCreateSetPlanChanged = errors.New("create set SQL differs from the reviewed plan")

// ErrCreateSetAlter is returned for a create set whose change to a live table
// is not one it can run in the set's transaction: a statement other than an
// ALTER TABLE in the set's schema that only adds columns, with no IF NOT
// EXISTS, constraint, generated value, or default that is not a constant, and
// no NOT NULL without a default, each of which the server proves, before the
// set runs, to add on the catalog alone. The changes to each table must add
// at least one column of a type the set creates. Anything more would scan or
// rewrite the table, or build an index, while the set holds its lock, and
// belongs in a step of its own. An IF NOT EXISTS would leave a column already
// there in place, whatever its type. A set that creates no type alters
// nothing.
var ErrCreateSetAlter = errors.New("a create set alters a live table only to add plain columns of the types it creates")

// ErrCreateSetRowTypeColumn is returned for a create set where a column is
// declared with the row type of another table of the set. Which type the
// column gets would depend on the order the tables run in: before that table
// exists the name can resolve to another type on the search path.
var ErrCreateSetRowTypeColumn = errors.New("a column of the create set has the row type of another table of the set")

// ExecuteCreateSet creates every enum type and table in set, and adds the
// set's columns to live tables, in one transaction, so the change either
// makes all of them or none. A failure
// anywhere, including a name an occupant took after the probe, rolls the
// whole set back, and a fresh plan sees the schema as it was.
//
// Each proof is checked as ExecuteEnumTypeCreate and ExecuteCreate check
// theirs, and every table statement is qualified into the schema, re-parsed
// and admitted by shape before the transaction begins. The names the set
// claims are probed free first, and a name two members claim refuses the
// set. The types run first, then the tables, each after every table of the
// set its foreign keys reference, whether a reference is unqualified or names
// the set's schema; a cycle among them refuses the set. A foreign key to a
// live table takes SHARE ROW EXCLUSIVE on that table and holds it until the
// commit, so the tables that reference live tables, and those that depend on
// them, run after every other table, and each attempt first waits out the
// live tables' long-lived writers, as a stepwise create does. The changes to
// live tables run last, as the session's own role rather than the creation
// role, each bound to its table's preflight proof and admitted as
// ErrCreateSetAlter describes. Adding a column takes ACCESS EXCLUSIVE, so
// each attempt also waits out those tables' long-lived readers and writers.
//
// Once every statement has run, the transaction reads every new object back:
// each type is an enum with the file's labels, each table owns every
// first-choice name it claimed and reaches only extension objects in an
// extension schema, and every object belongs to the creation role. Reading
// back after the last statement catches a change an event trigger fired by
// any of the set's statements made to any of its objects. b.LockTimeout and
// b.StatementTimeout bound each statement; a lock timeout retries the whole
// set under retry. A failed commit is a *CommitOutcomeUnknownError.
func ExecuteCreateSet(ctx context.Context, pool *pgxpool.Pool, set CreateSet, b Budget, retry RetryPolicy) (CreateSetReport, error) {
	return executeCreateSet(ctx, pool, set, b, retry, nil, createSetRun{})
}

// ExecuteCreateSetWithProgress is ExecuteCreateSet reporting each statement
// to tracker as it runs.
func ExecuteCreateSetWithProgress(ctx context.Context, pool *pgxpool.Pool, set CreateSet, b Budget, retry RetryPolicy, tracker *progress.Tracker) (CreateSetReport, error) {
	return executeCreateSetWithProgress(ctx, pool, set, b, retry, tracker, createSetRun{})
}

// PreviewCreateSet runs everything ExecuteCreateSet runs, including the
// readback that proves every object was created as declared, and then rolls
// back. The report lists the statements in the order execution would run
// them, which is the sequence ExecuteReviewedCreateSet compares. Nothing is
// visible to other sessions at any point. The set's DDL does run, so what a
// rollback does not undo survives the preview, such as a sequence an event
// trigger on that DDL advances, and the set's locks on live tables are taken
// and held until the rollback.
func PreviewCreateSet(ctx context.Context, pool *pgxpool.Pool, set CreateSet, b Budget, retry RetryPolicy) (CreateSetReport, error) {
	return executeCreateSet(ctx, pool, set, b, retry, nil, createSetRun{preview: true})
}

// ExecuteReviewedCreateSet creates set as ExecuteCreateSet does, and runs
// only what reviewed lists. The complete ordered sequence the set would run
// is compared with reviewed before any DDL, including order and duplicates,
// and any difference refuses with ErrCreateSetPlanChanged. The supplied SQL
// is compared, never executed directly.
func ExecuteReviewedCreateSet(ctx context.Context, pool *pgxpool.Pool, set CreateSet, reviewed []string, b Budget, retry RetryPolicy) (CreateSetReport, error) {
	return executeCreateSet(ctx, pool, set, b, retry, nil, createSetRun{bound: true, reviewed: slices.Clone(reviewed)})
}

// ExecuteReviewedCreateSetWithProgress is ExecuteReviewedCreateSet reporting
// each statement to tracker as it runs.
func ExecuteReviewedCreateSetWithProgress(ctx context.Context, pool *pgxpool.Pool, set CreateSet, reviewed []string, b Budget, retry RetryPolicy, tracker *progress.Tracker) (CreateSetReport, error) {
	return executeCreateSetWithProgress(ctx, pool, set, b, retry, tracker, createSetRun{bound: true, reviewed: slices.Clone(reviewed)})
}

// CreateSetPlan is what a create set runs, read from its statements alone.
type CreateSetPlan struct {
	// Statements is every statement the set runs, in run order.
	Statements []string
	// Tables names the set's tables in the order they run.
	Tables []string
}

// PlanCreateSet returns what a create set of types and tables in schema
// runs, in the order ExecuteCreateSet runs it, without reading a database:
// the types in the order given, then each table's statements, with the
// tables ordered as execution orders them. It refuses what execution refuses
// from the statements alone before any DDL runs: a type or a table created
// twice, two members claiming one name, a desired file a create does not
// admit, and a column with the row type of another table of the set. A
// planner shows this sequence for review and passes it to
// ExecuteReviewedCreateSet, so the reviewed order is the order the set runs.
func PlanCreateSet(schema string, types []statement.Statement, tables []statement.DesiredSchema) (CreateSetPlan, error) {
	return PlanCreateSetWithAlters(schema, types, tables, nil)
}

// PlanCreateSetWithAlters is PlanCreateSet for a set that also adds columns
// of its types to live tables: alters run after every table, in the order
// given, and each is admitted as ErrCreateSetAlter describes.
func PlanCreateSetWithAlters(schema string, types []statement.Statement, tables []statement.DesiredSchema, alters []statement.Statement) (CreateSetPlan, error) {
	if schema == "" {
		return CreateSetPlan{}, errors.New("plan a create set: no schema")
	}
	if len(types) == 0 && len(tables) == 0 {
		return CreateSetPlan{}, ErrEmptyCreateSet
	}
	names, err := checkPlannedCreateSetTypes(schema, types)
	if err != nil {
		return CreateSetPlan{}, err
	}
	runs, err := orderCreateSetTables(schema, tables)
	if err != nil {
		return CreateSetPlan{}, err
	}
	if err := refuseDuplicateCreateSetNames(names, runs); err != nil {
		return CreateSetPlan{}, err
	}
	if err := refuseCreateSetRowTypeColumns(schema, runs); err != nil {
		return CreateSetPlan{}, err
	}
	if err := admitCreateSetAlterStatements(schema, names, runs, alters); err != nil {
		return CreateSetPlan{}, err
	}
	plan := CreateSetPlan{Statements: createSetStatements(types, runs, alters)}
	for _, run := range runs {
		plan.Tables = append(plan.Tables, run.desired.Table())
	}
	return plan, nil
}

func executeCreateSetWithProgress(ctx context.Context, pool *pgxpool.Pool, set CreateSet, b Budget, retry RetryPolicy, tracker *progress.Tracker, run createSetRun) (rep CreateSetReport, err error) {
	if tracker == nil {
		return rep, fmt.Errorf("%w: progress tracker is required", ErrInvariantViolation)
	}
	tracker.Start(createSetStatementCount(set), progress.OperationAdmitting)
	defer func() { tracker.Finish(err) }()
	return executeCreateSet(ctx, pool, set, b, retry, tracker, run)
}

// createSetRun selects how a create set ends: committed, rolled back as a
// preview, or, when bound, run only if its statements are reviewed.
type createSetRun struct {
	preview  bool
	bound    bool
	reviewed []string
}

// createSetStatementCount is how many statements set runs: one per type and
// every statement of each table's desired file.
func createSetStatementCount(set CreateSet) int {
	total := len(set.Types) + len(set.Alters)
	for _, table := range set.Tables {
		total += len(table.Desired.Statements())
	}
	return total
}

// createSetTableRun is one admitted table of a create set.
type createSetTableRun struct {
	absent      preflight.AbsentTarget
	desired     statement.DesiredSchema
	steps       []statement.Statement
	claims      []string
	ownedClaims []string
	// live lists the tables outside the set its foreign keys reference.
	live []lockedTable
}

func executeCreateSet(ctx context.Context, pool *pgxpool.Pool, set CreateSet, b Budget, retry RetryPolicy, tracker *progress.Tracker, run createSetRun) (CreateSetReport, error) {
	var rep CreateSetReport
	if err := b.validate(); err != nil {
		return rep, err
	}
	if err := retry.validate(); err != nil {
		return rep, err
	}
	if len(set.Types) == 0 && len(set.Tables) == 0 {
		return rep, ErrEmptyCreateSet
	}
	schema := set.Role.Schema()
	// INV: ST-7 — the proofs are re-verified at the point of use: zero
	// values are forgeable by any package, and every proof must name the
	// schema the creation role was verified in.
	if schema == "" {
		return rep, fmt.Errorf("%w: ST-7: creation-privilege proof carries no verified schema", ErrInvariantViolation)
	}
	if err := checkCreateSetTypes(schema, set.Types); err != nil {
		return rep, err
	}
	tables, err := admitCreateSetTables(schema, set.Tables)
	if err != nil {
		return rep, err
	}
	if err := refuseDuplicateCreateSetNames(createSetTypeNames(set.Types), tables); err != nil {
		return rep, err
	}
	if err := refuseCreateSetRowTypeColumns(schema, tables); err != nil {
		return rep, err
	}
	alters, err := admitCreateSetAlters(schema, createSetTypeNames(set.Types), tables, set.Alters)
	if err != nil {
		return rep, err
	}
	// A reviewed set compares the complete ordered sequence before any DDL.
	if run.bound {
		if planned := createSetStatements(createSetTypeStatements(set.Types), tables, alters); !slices.Equal(run.reviewed, planned) {
			return rep, fmt.Errorf("review the create set for %s: %w", createSetName(schema, set.Types, tables), ErrCreateSetPlanChanged)
		}
	}
	if err := proveCreateSetAlters(ctx, pool, set.Types, alters); err != nil {
		return rep, err
	}
	// Every deterministic relation name the set claims is proved free before
	// the transaction begins, so an occupied name refuses the set with
	// nothing run. CheckTableAbsent already covers each table's own name.
	for _, table := range tables {
		claimed := slices.DeleteFunc(slices.Clone(table.claims), func(name string) bool { return name == table.absent.Table() })
		err := preflight.CheckNamesAbsent(ctx, pool, table.absent, claimed)
		if preflight.IsNameOccupied(err) {
			return rep, fmt.Errorf("%w: the desired file for %s claims a name the catalog already holds: %w",
				ErrCreateCollision, qualifiedName(schema, table.absent.Table()), err)
		}
		if err != nil {
			return rep, fmt.Errorf("verify the names %s claims are absent: %w", qualifiedName(schema, table.absent.Table()), err)
		}
	}
	referenced := createSetLiveReferences(tables, alters)
	total := len(set.Types) + len(alters)
	for _, table := range tables {
		total += len(table.steps)
	}
	err = executeWithLockRetryObserved(ctx, retry, func(ctx context.Context) error {
		// INV: LK-2 — a foreign key to a live table takes SHARE ROW EXCLUSIVE
		// on it, so every attempt waits out that table's long-lived writers
		// before it requests the lock: a writer that arrived during an
		// attempt that timed out is waited out again. A reference to a table
		// of the set locks nothing another session holds.
		if err := awaitLockQueue(ctx, pool, referenced, retry.HolderWait, systemHolderWaitClock(), trackerHolderWaitReport(tracker)); err != nil {
			return fmt.Errorf("wait for the tables the create set references: %w", err)
		}
		statements, err := runCreateSet(ctx, pool, set.Role, set.Types, tables, alters, total, b, tracker, run.preview)
		if err != nil {
			return err
		}
		rep.Statements = statements
		return nil
	}, sleepContext, func(attempt int) {
		if tracker != nil {
			tracker.SetAttempt(attempt)
		}
	})
	if err != nil {
		return CreateSetReport{}, err
	}
	return rep, nil
}

// checkCreateSetTypes verifies each type's proof and statement, as
// ExecuteEnumTypeCreate does, and that no two members create the same type.
func checkCreateSetTypes(schema string, types []CreateSetType) error {
	seen := make(map[string]bool, len(types))
	for _, typ := range types {
		at, st := typ.Absent, typ.Statement
		if at.Schema() == "" || at.Name() == "" {
			return fmt.Errorf("%w: ST-7: type absence proof carries no verified target", ErrInvariantViolation)
		}
		if at.Schema() != schema {
			return fmt.Errorf("%w: ST-7: creation privileges were verified in %q but absence of type %q in %q",
				ErrInvariantViolation, schema, at.Name(), at.Schema())
		}
		if st.Kind() != statement.KindCreateEnumType {
			return fmt.Errorf("%w: a create set's type runs CREATE TYPE ... AS ENUM, got %s", ErrInvariantViolation, st.Kind())
		}
		ref := st.EnumType()
		if ref.Name != at.Name() || (ref.Schema != "" && ref.Schema != at.Schema()) {
			return fmt.Errorf("%w: ST-7: the statement creates %s, but absence was verified for %s.%s",
				ErrInvariantViolation, typeNameText(ref), at.Schema(), at.Name())
		}
		if seen[at.Name()] {
			return fmt.Errorf("%w: type %s is created twice", ErrDuplicateCreateName, qualifiedName(schema, at.Name()))
		}
		seen[at.Name()] = true
	}
	return nil
}

// checkPlannedCreateSetTypes checks each planned type's statement as
// checkCreateSetTypes does, without a proof, and returns the types' names in
// order.
func checkPlannedCreateSetTypes(schema string, types []statement.Statement) ([]string, error) {
	names := make([]string, 0, len(types))
	for _, st := range types {
		if st.Kind() != statement.KindCreateEnumType {
			return nil, fmt.Errorf("a create set's type runs CREATE TYPE ... AS ENUM, got %s", st.Kind())
		}
		ref := st.EnumType()
		if ref.Schema != "" && ref.Schema != schema {
			return nil, fmt.Errorf("%w: the create set in schema %q creates type %s in another schema", ErrInvariantViolation, schema, typeNameText(ref))
		}
		if slices.Contains(names, ref.Name) {
			return nil, fmt.Errorf("%w: type %s is created twice", ErrDuplicateCreateName, qualifiedName(schema, ref.Name))
		}
		names = append(names, ref.Name)
	}
	return names, nil
}

// admitCreateSetTables verifies each table's proofs, admits its statements,
// and orders the tables so each comes after the tables of the set its
// foreign keys reference, with the tables that reference live tables, and
// those that depend on them, after the rest.
func admitCreateSetTables(schema string, members []CreateSetTable) ([]createSetTableRun, error) {
	absent := make(map[string]preflight.AbsentTarget, len(members))
	desired := make([]statement.DesiredSchema, 0, len(members))
	for _, member := range members {
		at, ds := member.Absent, member.Desired
		if at.Schema() == "" || at.Table() == "" {
			return nil, fmt.Errorf("%w: ST-7: absence proof carries no verified target", ErrInvariantViolation)
		}
		if at.Schema() != schema {
			return nil, fmt.Errorf("%w: ST-7: creation privileges were verified in %q but absence of table %q in %q",
				ErrInvariantViolation, schema, at.Table(), at.Schema())
		}
		if ds.Table() == "" {
			return nil, fmt.Errorf("%w: ST-7: desired schema carries no admitted CREATE TABLE", ErrInvariantViolation)
		}
		if ds.Table() != at.Table() {
			return nil, fmt.Errorf("%w: ST-7: desired schema targets %q but absence was verified for %q",
				ErrInvariantViolation, ds.Table(), at.Table())
		}
		absent[ds.Table()] = at
		desired = append(desired, ds)
	}
	runs, err := orderCreateSetTables(schema, desired)
	if err != nil {
		return nil, err
	}
	for i := range runs {
		runs[i].absent = absent[runs[i].desired.Table()]
	}
	return runs, nil
}

// orderCreateSetTables admits each table's statements and orders the tables
// as admitCreateSetTables does. It reads only the desired files, so planning
// and execution order a set the same way.
func orderCreateSetTables(schema string, desired []statement.DesiredSchema) ([]createSetTableRun, error) {
	seen := make(map[string]bool, len(desired))
	for _, ds := range desired {
		if ds.Table() == "" {
			return nil, fmt.Errorf("%w: desired schema carries no admitted CREATE TABLE", ErrInvariantViolation)
		}
		if seen[ds.Table()] {
			return nil, fmt.Errorf("%w: table %s is created twice", ErrDuplicateCreateName, qualifiedName(schema, ds.Table()))
		}
		seen[ds.Table()] = true
	}
	ordered, err := statement.ForeignKeyOrderIn(schema, desired)
	if err != nil {
		return nil, fmt.Errorf("order the create set's tables by their foreign keys: %w", err)
	}
	runs := make([]createSetTableRun, 0, len(ordered))
	for _, ds := range ordered {
		admitted, err := admitCreateStepsIn(schema, ds)
		if err != nil {
			return nil, fmt.Errorf("admit the desired file for %s: %w", qualifiedName(schema, ds.Table()), err)
		}
		run := createSetTableRun{desired: ds}
		for _, step := range admitted {
			run.steps = append(run.steps, step.statement)
			run.claims = append(run.claims, step.claims...)
		}
		// ST-8 puts the CREATE TABLE first: its claims other than the table
		// name are the first-choice constraint-index and sequence names the
		// new table must own.
		run.ownedClaims = slices.DeleteFunc(slices.Clone(admitted[0].claims), func(name string) bool { return name == ds.Table() })
		runs = append(runs, run)
	}
	inSet := func(ref lockedTable) bool {
		return ref.schema == schema && slices.ContainsFunc(runs, func(t createSetTableRun) bool { return t.desired.Table() == ref.table })
	}
	for i := range runs {
		for _, step := range runs[i].steps {
			var err error
			runs[i].live, err = withReferencedTables(step, schema, runs[i].live)
			if err != nil {
				return nil, err
			}
		}
		runs[i].live = slices.DeleteFunc(runs[i].live, inSet)
	}
	return deferLiveReferences(schema, runs), nil
}

// deferLiveReferences reorders runs, already in foreign key order, so the
// tables that hold a lock on a live table run after every table that does
// not need to follow one. A table that references a live table takes SHARE
// ROW EXCLUSIVE on it and holds it until the commit, so every statement run
// after it lengthens the wait of the live table's writers. Those tables, and
// the tables that reference them directly or through others, keep their
// foreign key order after the rest, which keep theirs: the tables before
// them reference none of them, so the order stays valid.
func deferLiveReferences(schema string, runs []createSetTableRun) []createSetTableRun {
	follows := make(map[string]bool, len(runs))
	for _, run := range runs {
		// runs is in foreign key order, so every table run references has
		// already been marked.
		follows[run.desired.Table()] = len(run.live) > 0 ||
			slices.ContainsFunc(run.desired.ReferencedTablesIn(schema), func(ref string) bool { return follows[ref] })
	}
	ordered := make([]createSetTableRun, 0, len(runs))
	for _, late := range []bool{false, true} {
		for _, run := range runs {
			if follows[run.desired.Table()] == late {
				ordered = append(ordered, run)
			}
		}
	}
	return ordered
}

// createSetName names a set by its first table, or by its first type when it
// creates no table.
func createSetName(schema string, types []CreateSetType, tables []createSetTableRun) string {
	if len(tables) > 0 {
		return qualifiedName(schema, tables[0].desired.Table())
	}
	return qualifiedName(schema, types[0].Absent.Name())
}

// createSetStatements is every statement the set runs, in run order.
func createSetStatements(types []statement.Statement, tables []createSetTableRun, alters []statement.Statement) []string {
	var planned []string
	for _, typ := range types {
		planned = append(planned, typ.SQL())
	}
	for _, table := range tables {
		for _, step := range table.steps {
			planned = append(planned, step.SQL())
		}
	}
	for _, alter := range alters {
		planned = append(planned, alter.SQL())
	}
	return planned
}

// admitCreateSetAlters checks each change the set makes to a live table
// against the table's preflight proof and admits it as ErrCreateSetAlter
// describes, returning the statements in run order.
func admitCreateSetAlters(schema string, types []string, tables []createSetTableRun, alters []CreateSetAlter) ([]statement.Statement, error) {
	admitted := make([]statement.Statement, 0, len(alters))
	for _, alter := range alters {
		pt, st := alter.Table, alter.Statement
		// INV: ST-7 — the statement runs only against the table its
		// preflight proof verified, in the schema the creation role was
		// verified in; a zero proof names no schema and is refused.
		if pt.Schema() != schema || st.Schema() != pt.Schema() || st.Table() != pt.Table() {
			return nil, fmt.Errorf("%w: ST-7: statement targets %q but preflight verified %q",
				ErrInvariantViolation, qualifiedName(st.Schema(), st.Table()), qualifiedName(pt.Schema(), pt.Table()))
		}
		admitted = append(admitted, st)
	}
	if err := admitCreateSetAlterStatements(schema, types, tables, admitted); err != nil {
		return nil, err
	}
	return admitted, nil
}

// admitCreateSetAlterStatements checks each of alters as admitCreateSetAlter
// does, and that the changes to each live table, taken together, add at
// least one column of one of types. A table's changes can arrive as one
// ALTER TABLE per column, so a plain column added beside a column of a new
// type is judged with the table's other changes rather than alone.
func admitCreateSetAlterStatements(schema string, types []string, tables []createSetTableRun, alters []statement.Statement) error {
	var order []string
	usesSetType := make(map[string]bool)
	for _, st := range alters {
		uses, err := admitCreateSetAlter(schema, types, tables, st)
		if err != nil {
			return err
		}
		if _, seen := usesSetType[st.Table()]; !seen {
			order = append(order, st.Table())
		}
		usesSetType[st.Table()] = usesSetType[st.Table()] || uses
	}
	for _, table := range order {
		if !usesSetType[table] {
			return fmt.Errorf("%w: the changes to %s add no column of a type the set creates", ErrCreateSetAlter, qualifiedName(schema, table))
		}
	}
	return nil
}

// admitCreateSetAlter checks that st is a change a create set can make to a
// live table in schema, as ErrCreateSetAlter describes: an ALTER TABLE that
// only adds plain columns. It reports whether one of them is of one of types.
func admitCreateSetAlter(schema string, types []string, tables []createSetTableRun, st statement.Statement) (bool, error) {
	target := qualifiedName(st.Schema(), st.Table())
	if st.Kind() != statement.KindAlterTable || st.Table() == "" {
		return false, fmt.Errorf("%w: %q is not an ALTER TABLE", ErrCreateSetAlter, st.SQL())
	}
	if st.Schema() != schema {
		return false, fmt.Errorf("%w: %q alters %s, outside the set's schema %q", ErrCreateSetAlter, st.SQL(), target, schema)
	}
	for _, table := range tables {
		if table.desired.Table() == st.Table() {
			return false, fmt.Errorf("%w: %q alters %s, which the set creates", ErrCreateSetAlter, st.SQL(), target)
		}
	}
	ops, err := statement.ParseOps(st.SQL())
	if err != nil {
		return false, fmt.Errorf("read the change %q makes to %s: %w", st.SQL(), target, err)
	}
	usesSetType := false
	for _, op := range ops {
		if op.Kind != statement.OpAddColumn {
			return false, fmt.Errorf("%w: %q does more than add columns to %s", ErrCreateSetAlter, st.SQL(), target)
		}
		switch {
		case op.IfNotExists:
			return false, fmt.Errorf("%w: %q adds the column %q only if it is missing, which would leave a column of another type in place", ErrCreateSetAlter, st.SQL(), op.Column)
		case op.GeneratedStored:
			return false, fmt.Errorf("%w: %q adds the generated column %q", ErrCreateSetAlter, st.SQL(), op.Column)
		case len(op.InlineConstraints) > 0:
			return false, fmt.Errorf("%w: %q adds the column %q with a constraint", ErrCreateSetAlter, st.SQL(), op.Column)
		case op.Default == statement.DefaultExpression:
			return false, fmt.Errorf("%w: %q adds the column %q with a default that is not a constant", ErrCreateSetAlter, st.SQL(), op.Column)
		case op.DeclaresNotNull && op.Default == statement.DefaultNone:
			return false, fmt.Errorf("%w: %q adds the NOT NULL column %q with no default", ErrCreateSetAlter, st.SQL(), op.Column)
		}
		if (op.NewTypeSchema == "" || op.NewTypeSchema == schema) && slices.Contains(types, op.NewType) {
			usesSetType = true
		}
	}
	return usesSetType, nil
}

// proveCreateSetAlters asks the server what adding each column of alters
// costs, before the set runs, and refuses the set unless every column is
// proven to add on the catalog alone (statement.AddColumnInPlace). The
// syntax admitCreateSetAlter reads cannot tell: a column's type alone can
// rewrite the table, as a domain with a constraint does, or run code a
// user defined. The probes create the set's types beside the probe table,
// so a column of one of them is proven as the set will add it.
func proveCreateSetAlters(ctx context.Context, pool *pgxpool.Pool, types []CreateSetType, alters []statement.Statement) error {
	if len(alters) == 0 {
		return nil
	}
	enums := make([]statement.DesiredEnumType, 0, len(types))
	for _, typ := range types {
		enum, ok := statement.EnumTypeOf(typ.Statement)
		if !ok {
			return fmt.Errorf("%w: a create set's type runs CREATE TYPE ... AS ENUM, got %s", ErrInvariantViolation, typ.Statement.Kind())
		}
		enums = append(enums, enum)
	}
	for _, st := range alters {
		target := qualifiedName(st.Schema(), st.Table())
		proofs, err := preflight.AddColumnRewrites(ctx, pool, st.Schema(), st.Table(), st.SQL(), enums...)
		if err != nil {
			return fmt.Errorf("prove what %q costs %s: %w", st.SQL(), target, err)
		}
		ops, err := statement.ParseOps(st.SQL())
		if err != nil {
			return fmt.Errorf("read the change %q makes to %s: %w", st.SQL(), target, err)
		}
		for _, op := range ops {
			if proof := proofs[op.Column]; proof != statement.AddColumnInPlace {
				return fmt.Errorf("%w: %q adds the column %q, which %s", ErrCreateSetAlter, st.SQL(), op.Column, createSetAlterCost(proof, target))
			}
		}
	}
	return nil
}

// createSetAlterCost says why a column the server did not prove adds on
// the catalog alone cannot be added under the set's lock.
func createSetAlterCost(proof statement.AddColumnProof, target string) string {
	switch proof {
	case statement.AddColumnTypeRewrites:
		return "has a type that rewrites " + target
	case statement.AddColumnDefaultRewrites:
		return "has a default that rewrites " + target
	case statement.AddColumnInPlaceScans:
		return "makes the server scan " + target + " to check its NOT NULL"
	case statement.AddColumnInPlaceRunsUserCode:
		return "runs code a user defined to fill " + target
	case statement.AddColumnDefaultNotProbed:
		return "has a default that calls something able to read data, which the proof does not evaluate, so whether it rewrites " + target + " is not proven"
	case statement.AddColumnUnproven:
		return "could not be proven to add on the catalog alone, because another session held a lock the proof needed; run the change again"
	default:
		return "was not proven to add on the catalog alone"
	}
}

// createSetTypeNames lists the names of a set's types, in order.
func createSetTypeNames(types []CreateSetType) []string {
	names := make([]string, 0, len(types))
	for _, typ := range types {
		names = append(names, typ.Absent.Name())
	}
	return names
}

// createSetTypeStatements lists the statements of a set's types, in order.
func createSetTypeStatements(types []CreateSetType) []statement.Statement {
	statements := make([]statement.Statement, 0, len(types))
	for _, typ := range types {
		statements = append(statements, typ.Statement)
	}
	return statements
}

// refuseDuplicateCreateSetNames refuses a set where two members claim one
// name: two tables claiming one index name, or an enum type named after a
// table of the set, whose row type takes the table's name. Each table's own
// file was already checked on its own.
func refuseDuplicateCreateSetNames(types []string, tables []createSetTableRun) error {
	claimant := make(map[string]string)
	claim := func(name, by string) error {
		if other, taken := claimant[name]; taken && other != by {
			return fmt.Errorf("%w: %q is claimed by both %s and %s", ErrDuplicateCreateName, name, other, by)
		}
		claimant[name] = by
		return nil
	}
	for _, table := range tables {
		by := "table " + strconv.Quote(table.desired.Table())
		if err := claim(table.desired.Table(), by); err != nil {
			return err
		}
		for _, name := range table.claims {
			if err := claim(name, by); err != nil {
				return err
			}
		}
	}
	for _, typ := range types {
		for _, table := range tables {
			if table.desired.Table() == typ {
				return fmt.Errorf("%w: enum type %q has the name of table %q, whose row type takes it",
					ErrDuplicateCreateName, typ, table.desired.Table())
			}
		}
	}
	return nil
}

// refuseCreateSetRowTypeColumns refuses a set where a column is declared with
// a table of the set as its type, unqualified or qualified with the set's
// schema. Such a column is bound when its own table runs, so the type it gets
// would follow the run order rather than the files.
func refuseCreateSetRowTypeColumns(schema string, tables []createSetTableRun) error {
	for _, table := range tables {
		for _, typ := range table.desired.ColumnTypes() {
			if typ.Schema != "" && typ.Schema != schema {
				continue
			}
			for _, other := range tables {
				if other.desired.Table() == typ.Name {
					return fmt.Errorf("%w: table %q has a column of type %q",
						ErrCreateSetRowTypeColumn, table.desired.Table(), typ.Name)
				}
			}
		}
	}
	return nil
}

// createSetLiveReferences lists, once each, the tables outside the set that
// the set's foreign keys reference.
func createSetLiveReferences(tables []createSetTableRun, alters []statement.Statement) []lockedTable {
	var referenced []lockedTable
	for _, table := range tables {
		for _, ref := range table.live {
			if !slices.ContainsFunc(referenced, func(t lockedTable) bool { return t.schema == ref.schema && t.table == ref.table }) {
				referenced = append(referenced, ref)
			}
		}
	}
	// Adding a column takes ACCESS EXCLUSIVE on the table and its
	// descendants, which conflicts with every read and write, so an altered
	// table's entry replaces the writers-only entry a foreign key gave it.
	for _, alter := range alters {
		altered := lockedTable{schema: alter.Schema(), table: alter.Table(), descendants: true, modes: readAndWriteLockModes()}
		i := slices.IndexFunc(referenced, func(t lockedTable) bool { return t.schema == altered.schema && t.table == altered.table })
		if i < 0 {
			referenced = append(referenced, altered)
			continue
		}
		referenced[i] = altered
	}
	return referenced
}

// runCreateSet is one attempt: it runs the set in one transaction, verifies
// every new object, and commits, or rolls back for a preview. It returns the
// statements it ran in order.
func runCreateSet(ctx context.Context, pool *pgxpool.Pool, cr preflight.CreationRole, types []CreateSetType, tables []createSetTableRun, alters []statement.Statement, total int, b Budget, tracker *progress.Tracker, preview bool) ([]string, error) {
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return nil, fmt.Errorf("begin create set: %w", err)
	}
	defer func() {
		// Redundant safety closer: after a successful Commit this returns
		// the guaranteed ErrTxClosed, and on a failure path the server
		// aborts the transaction with its session either way.
		// INV: LK-2 — bounded, so a stalled network cannot hold the caller
		// past its stop.
		_ = dbconn.RollbackBounded(ctx, tx)
	}()
	// INV: LK-2 — budgets are applied inside this transaction regardless of
	// the session defaults. SET LOCAL cannot use bind parameters.
	settings := "SET LOCAL lock_timeout = " + strconv.FormatInt(b.LockTimeout.Milliseconds(), 10) +
		"; SET LOCAL statement_timeout = " + strconv.FormatInt(b.StatementTimeout.Milliseconds(), 10)
	if _, err := tx.Exec(ctx, settings); err != nil {
		return nil, fmt.Errorf("set create set budgets: %w", err)
	}
	// INV: LK-2 — a commit that would wait for a missing synchronous standby
	// is refused before any lock: no server timeout ends the commit's wait.
	if err := RefuseCommitWaitingOnMissingStandby(ctx, tx); err != nil {
		return nil, err
	}
	if cr.SetsRole() {
		if _, err := tx.Exec(ctx, "SET LOCAL ROLE "+pgx.Identifier{cr.Owner()}.Sanitize()); err != nil {
			return nil, fmt.Errorf("set create owner role %s: %w", cr.Owner(), err)
		}
	}
	schema := cr.Schema()
	ran := make([]string, 0, total)
	run := func(st statement.Statement) error {
		step := len(ran) + 1
		if tracker != nil {
			tracker.StartStep(step, progress.OperationBrief, st.SQL())
		}
		if _, err := tx.Exec(ctx, st.SQL()); err != nil {
			if budgetErr := asBudgetError(err, b); budgetErr != nil {
				return budgetErr
			}
			return &CreateSetStepError{Step: step, Total: total, SQL: st.SQL(), Err: asCreateCollision(err)}
		}
		ran = append(ran, st.SQL())
		return nil
	}
	if len(types) > 0 {
		// Each type lands in the schema and nowhere else, as
		// ExecuteEnumTypeCreate pins it.
		if _, err := tx.Exec(ctx, dbconn.LocalSearchPath(schema)); err != nil {
			return nil, fmt.Errorf("set create set type search path: %w", err)
		}
	}
	for _, typ := range types {
		if err := run(typ.Statement); err != nil {
			return nil, err
		}
	}
	for _, table := range tables {
		// The table's statements resolve names as the plan's scratch build
		// did: the schema, public, then its extension schemas.
		if _, err := tx.Exec(ctx, dbconn.LocalSearchPath(AttemptSearchPath(schema, table.desired.ExtensionSchemas())...)); err != nil {
			return nil, fmt.Errorf("set create search path for %s: %w", qualifiedName(schema, table.absent.Table()), err)
		}
		for _, step := range table.steps {
			if err := run(step); err != nil {
				return nil, err
			}
		}
	}
	if len(alters) > 0 {
		// A live table is altered as the session's own role, as a native
		// step alters it: the creation role owns what the set creates, not
		// the tables the target already holds.
		if cr.SetsRole() {
			if _, err := tx.Exec(ctx, "SET LOCAL ROLE NONE"); err != nil {
				return nil, fmt.Errorf("reset the role to alter the create set's live tables: %w", err)
			}
		}
		// The statements resolve names as a native attempt does: the
		// schema, then public.
		if _, err := tx.Exec(ctx, dbconn.LocalSearchPath(AttemptSearchPath(schema, nil)...)); err != nil {
			return nil, fmt.Errorf("set the search path to alter the create set's live tables: %w", err)
		}
	}
	for _, alter := range alters {
		if err := run(alter); err != nil {
			return nil, err
		}
	}
	// Every object is read back after the set's last statement, so a change
	// an event trigger fired by any statement made to any object is caught.
	for i, typ := range types {
		// INV: ST-9 — the type is an enum with the file's labels, created by
		// this transaction and owned by the creation role.
		if err := confirmEnumTypeCreated(ctx, tx, typ.Absent, typ.Statement.CreatedEnumLabels(), cr.Owner()); err != nil {
			return nil, &CreateSetStepError{Step: i + 1, Total: total, SQL: typ.Statement.SQL(), Err: err}
		}
	}
	for _, table := range tables {
		target := qualifiedName(schema, table.absent.Table())
		if err := schemadiff.ConfirmExtensionMembers(ctx, tx, schema, table.absent.Table(), table.desired.ExtensionSchemas()); err != nil {
			return nil, fmt.Errorf("create %s: %w", target, err)
		}
		if err := verifyUncommittedNames(ctx, tx, table.absent, table.ownedClaims); err != nil {
			return nil, err
		}
		// INV: ST-9 — the table commits owned by the creation role. The
		// executor never repairs ownership.
		owner, err := readTableOwner(ctx, tx, table.absent)
		if err != nil {
			return nil, fmt.Errorf("read the owner of %s before commit: %w", target, err)
		}
		if owner != cr.Owner() {
			return nil, fmt.Errorf("%w: ST-9: %s would be owned by %s, not %s; nothing was committed",
				ErrInvariantViolation, target, owner, cr.Owner())
		}
	}
	if preview {
		if err := dbconn.RollbackBounded(ctx, tx); err != nil {
			return nil, fmt.Errorf("roll back the create set preview: %w", err)
		}
		return ran, nil
	}
	if err := tx.Commit(ctx); err != nil {
		// INV: LK-4 — a COMMIT that did not return success may still have
		// landed, so the outcome is typed unknown, never rolled back.
		return nil, &CommitOutcomeUnknownError{Err: fmt.Errorf("commit create set: %w", err)}
	}
	return ran, nil
}
