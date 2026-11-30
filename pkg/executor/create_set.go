package executor

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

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

// CreateSet is every new enum type and table one change creates in one
// schema. Role proves the session can create in that schema; every proof in
// the set must be minted for the same schema.
type CreateSet struct {
	Role   preflight.CreationRole
	Types  []CreateSetType
	Tables []CreateSetTable
}

// CreateSetReport lists the statements a committed create set ran, in the
// order it ran them: the enum types, then each table's statements, with the
// tables ordered so each is created after the tables its foreign keys
// reference.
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

// ExecuteCreateSet creates every enum type and table in set in one
// transaction, so the change either creates all of them or none. A failure
// anywhere, including a name an occupant took after the probe, rolls the
// whole set back, and a fresh plan sees the schema as it was.
//
// Each proof is checked as ExecuteEnumTypeCreate and ExecuteCreate check
// theirs, and every table statement is qualified into the schema, re-parsed
// and admitted by shape before the transaction begins. The names the set
// claims are probed free first, and a name two members claim refuses the
// set. The types run first, then the tables, each after every table of the
// set its foreign keys reference; a cycle among them refuses the set. A
// foreign key to a live table takes SHARE ROW EXCLUSIVE on that table, so
// the set first waits out that table's long-lived writers, as a stepwise
// create does, and holds the lock until the commit.
//
// Before committing, the transaction reads every new object back: each type
// is an enum with the file's labels, each table owns every first-choice name
// it claimed and reaches only extension objects in an extension schema, and
// every object belongs to the creation role. b.LockTimeout and
// b.StatementTimeout bound each statement; a lock timeout retries the whole
// set under retry. A failed commit is a *CommitOutcomeUnknownError.
func ExecuteCreateSet(ctx context.Context, pool *pgxpool.Pool, set CreateSet, b Budget, retry RetryPolicy) (CreateSetReport, error) {
	return executeCreateSet(ctx, pool, set, b, retry, nil)
}

// ExecuteCreateSetWithProgress is ExecuteCreateSet reporting each statement
// to tracker as it runs.
func ExecuteCreateSetWithProgress(ctx context.Context, pool *pgxpool.Pool, set CreateSet, b Budget, retry RetryPolicy, tracker *progress.Tracker) (rep CreateSetReport, err error) {
	if tracker == nil {
		return rep, fmt.Errorf("%w: progress tracker is required", ErrInvariantViolation)
	}
	tracker.Start(createSetStatementCount(set), progress.OperationAdmitting)
	defer func() { tracker.Finish(err) }()
	return executeCreateSet(ctx, pool, set, b, retry, tracker)
}

// createSetStatementCount is how many statements set runs: one per type and
// every statement of each table's desired file.
func createSetStatementCount(set CreateSet) int {
	total := len(set.Types)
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
}

func executeCreateSet(ctx context.Context, pool *pgxpool.Pool, set CreateSet, b Budget, retry RetryPolicy, tracker *progress.Tracker) (CreateSetReport, error) {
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
	if err := refuseDuplicateCreateSetNames(set.Types, tables); err != nil {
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
	// INV: LK-2 — a foreign key to a live table takes SHARE ROW EXCLUSIVE
	// on it, so the set waits out that table's long-lived writers before it
	// requests the lock. A reference to a table of the set locks nothing
	// another session holds.
	referenced, err := createSetLiveReferences(schema, tables)
	if err != nil {
		return rep, err
	}
	if err := awaitLockQueue(ctx, pool, referenced, retry.HolderWait, systemHolderWaitClock(), trackerHolderWaitReport(tracker)); err != nil {
		return rep, fmt.Errorf("wait for the tables the create set references: %w", err)
	}
	total := len(set.Types)
	for _, table := range tables {
		total += len(table.steps)
	}
	err = executeWithLockRetryObserved(ctx, retry, func(ctx context.Context) error {
		statements, err := runCreateSet(ctx, pool, set.Role, set.Types, tables, total, b, tracker)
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

// admitCreateSetTables verifies each table's proofs, admits its statements,
// and orders the tables so each comes after the tables of the set its
// foreign keys reference.
func admitCreateSetTables(schema string, members []CreateSetTable) ([]createSetTableRun, error) {
	byTable := make(map[string]CreateSetTable, len(members))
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
		if _, dup := byTable[ds.Table()]; dup {
			return nil, fmt.Errorf("%w: table %s is created twice", ErrDuplicateCreateName, qualifiedName(schema, ds.Table()))
		}
		byTable[ds.Table()] = member
		desired = append(desired, ds)
	}
	ordered, err := statement.ForeignKeyOrder(desired)
	if err != nil {
		return nil, fmt.Errorf("order the create set's tables by their foreign keys: %w", err)
	}
	runs := make([]createSetTableRun, 0, len(ordered))
	for _, ds := range ordered {
		member := byTable[ds.Table()]
		admitted, err := admitCreateSteps(member.Absent, ds)
		if err != nil {
			return nil, fmt.Errorf("admit the desired file for %s: %w", qualifiedName(schema, ds.Table()), err)
		}
		run := createSetTableRun{absent: member.Absent, desired: ds}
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
	return runs, nil
}

// refuseDuplicateCreateSetNames refuses a set where two members claim one
// name: two tables claiming one index name, or an enum type named after a
// table of the set, whose row type takes the table's name. Each table's own
// file was already checked on its own.
func refuseDuplicateCreateSetNames(types []CreateSetType, tables []createSetTableRun) error {
	claimant := make(map[string]string)
	claim := func(name, by string) error {
		if other, taken := claimant[name]; taken && other != by {
			return fmt.Errorf("%w: %q is claimed by both %s and %s", ErrDuplicateCreateName, name, other, by)
		}
		claimant[name] = by
		return nil
	}
	for _, table := range tables {
		by := "table " + strconv.Quote(table.absent.Table())
		if err := claim(table.absent.Table(), by); err != nil {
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
			if table.absent.Table() == typ.Absent.Name() {
				return fmt.Errorf("%w: enum type %q has the name of table %q, whose row type takes it",
					ErrDuplicateCreateName, typ.Absent.Name(), table.absent.Table())
			}
		}
	}
	return nil
}

// createSetLiveReferences lists the tables outside the set that the set's
// foreign keys reference.
func createSetLiveReferences(schema string, tables []createSetTableRun) ([]lockedTable, error) {
	inSet := func(ref lockedTable) bool {
		return ref.schema == schema && slices.ContainsFunc(tables, func(t createSetTableRun) bool { return t.absent.Table() == ref.table })
	}
	var referenced []lockedTable
	for _, table := range tables {
		for _, step := range table.steps {
			var err error
			referenced, err = withReferencedTables(step, schema, referenced)
			if err != nil {
				return nil, err
			}
		}
	}
	return slices.DeleteFunc(referenced, inSet), nil
}

// runCreateSet is one attempt: it runs the set in one transaction, verifies
// every new object, and commits. It returns the statements it ran in order.
func runCreateSet(ctx context.Context, pool *pgxpool.Pool, cr preflight.CreationRole, types []CreateSetType, tables []createSetTableRun, total int, b Budget, tracker *progress.Tracker) ([]string, error) {
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return nil, fmt.Errorf("begin create set: %w", err)
	}
	defer func() {
		// Redundant safety closer: after a successful Commit this returns
		// the guaranteed ErrTxClosed, and on a failure path the server
		// aborts the transaction with its session either way.
		cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer stop()
		_ = tx.Rollback(cleanup)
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
		// INV: ST-9 — the type is an enum with the file's labels, created by
		// this transaction and owned by the creation role.
		if err := confirmEnumTypeCreated(ctx, tx, typ.Absent, typ.Statement.CreatedEnumLabels(), cr.Owner()); err != nil {
			return nil, &CreateSetStepError{Step: len(ran), Total: total, SQL: typ.Statement.SQL(), Err: err}
		}
	}
	for _, table := range tables {
		target := qualifiedName(schema, table.absent.Table())
		// The table's statements resolve names as the plan's scratch build
		// did: the schema, public, then its extension schemas.
		if _, err := tx.Exec(ctx, dbconn.LocalSearchPath(AttemptSearchPath(schema, table.desired.ExtensionSchemas())...)); err != nil {
			return nil, fmt.Errorf("set create search path for %s: %w", target, err)
		}
		for _, step := range table.steps {
			if err := run(step); err != nil {
				return nil, err
			}
		}
		if err := schemadiff.ConfirmExtensionMembers(ctx, tx, schema, table.absent.Table(), table.desired.ExtensionSchemas()); err != nil {
			return nil, fmt.Errorf("create %s: %w", target, err)
		}
		if err := verifyUncommittedNames(ctx, tx, table.absent, table.ownedClaims); err != nil {
			return nil, err
		}
		// INV: ST-9 — the table commits owned by the creation role. The owner
		// is read after its statements ran, so a change an event trigger made
		// is caught. The executor never repairs ownership.
		owner, err := readTableOwner(ctx, tx, table.absent)
		if err != nil {
			return nil, fmt.Errorf("read the owner of %s before commit: %w", target, err)
		}
		if owner != cr.Owner() {
			return nil, fmt.Errorf("%w: ST-9: %s would be owned by %s, not %s; nothing was committed",
				ErrInvariantViolation, target, owner, cr.Owner())
		}
	}
	if err := tx.Commit(ctx); err != nil {
		// INV: LK-4 — a COMMIT that did not return success may still have
		// landed, so the outcome is typed unknown, never rolled back.
		return nil, &CommitOutcomeUnknownError{Err: fmt.Errorf("commit create set: %w", err)}
	}
	return ran, nil
}
