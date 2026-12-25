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
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
)

// ExecuteCreateWithRowSecurity creates the verified-absent table, its
// indexes, and its complete row security in one transaction. No other
// session can see the table before the transaction commits, so a table whose
// policies are still missing is never visible: an API that exposes new
// tables to clients, or a role with default privileges on the schema, finds
// either no table or the table with its row security in force.
//
// The proofs follow ExecuteCreate: at proves the name was free and cr that
// the session can create in its schema, both minted on this pool just
// before the call. Every table and index statement is qualified into the
// proof's schema, re-parsed, and admitted by shape and target, and the names
// it claims are probed free, before the transaction begins. The row security
// is built in a rolled-back scratch schema first, then rendered from that
// catalog and run with a pg_catalog-only search_path, as in
// ExecuteRowSecurity. Before committing, the transaction reads the new table
// back: it must own every first-choice name it claimed, belong to the
// creation role, and match the desired table and row security exactly. Any
// failure before the commit rolls everything back, including a name an
// occupant took after the probe, which a stepwise create could only report
// after its table committed. A failed commit is a
// *RowSecurityOutcomeUnknownError.
//
// b.StatementTimeout bounds each statement and the whole attempt. No retries
// occur. The caller needs CREATE on the database for the scratch schema.
func ExecuteCreateWithRowSecurity(ctx context.Context, pool *pgxpool.Pool, at preflight.AbsentTarget, cr preflight.CreationRole, desired statement.DesiredWithRowSecurity, b Budget) (RowSecurityReport, error) {
	return runCreateWithRowSecurity(ctx, pool, at, cr, desired, b, createRun{})
}

// PreviewCreateWithRowSecurity runs everything ExecuteCreateWithRowSecurity
// runs, including the readback that proves the table and its row security
// converge, and then rolls back. The statements are the ones execution would
// run. Nothing is visible to other sessions at any point. The target DDL
// does run, so what a rollback does not undo survives the preview, such as
// a sequence an event trigger on that DDL advances.
func PreviewCreateWithRowSecurity(ctx context.Context, pool *pgxpool.Pool, at preflight.AbsentTarget, cr preflight.CreationRole, desired statement.DesiredWithRowSecurity, b Budget) (RowSecurityPlan, error) {
	report, err := runCreateWithRowSecurity(ctx, pool, at, cr, desired, b, createRun{preview: true})
	if err != nil {
		return RowSecurityPlan{}, err
	}
	return report.plan(), nil
}

// ExecuteDesiredRowSecurity converges a desired file that declares row
// security, whether or not its table exists. It mints the absence and
// creation-access proofs itself, inside the attempt, so b.StatementTimeout
// bounds the probes as well as the change. An existing table converges as
// ExecuteRowSecurity converges it. An absent table is created as
// ExecuteCreateWithRowSecurity creates it, owned by createOwner when that is
// non-empty. A standalone type at the table's name is a create collision.
// It reads no copy-and-swap checkpoint row: a host goes through
// migrate.RunRowSecurity, which checks for a stopped copy-and-swap run under
// the table's lock.
func ExecuteDesiredRowSecurity(ctx context.Context, pool *pgxpool.Pool, schema, createOwner string, desired statement.DesiredWithRowSecurity, b Budget) (RowSecurityReport, error) {
	if err := b.validate(); err != nil {
		return RowSecurityReport{}, err
	}
	if desired.Table() == "" || schema == "" {
		return RowSecurityReport{}, fmt.Errorf("%w: %w", ErrRowSecurityRefused, statement.ErrRowSecurityDeclaration)
	}
	// INV: RS-3 — the routing probes share the attempt's one deadline.
	attempt, cancel := context.WithTimeout(ctx, b.StatementTimeout)
	defer cancel()
	report, err := executeDesiredRowSecurity(attempt, pool, schema, createOwner, desired, b)
	return report, rowSecurityError(ctx, attempt, err, b)
}

func executeDesiredRowSecurity(attempt context.Context, pool *pgxpool.Pool, schema, createOwner string, desired statement.DesiredWithRowSecurity, b Budget) (RowSecurityReport, error) {
	at, cr, err := createWithRowSecurityProofs(attempt, pool, schema, createOwner, desired)
	if errors.Is(err, preflight.ErrRelationExists) {
		return executeRowSecurity(attempt, pool, schema, desired, b, rowSecurityExecute, nil)
	}
	if err != nil {
		return RowSecurityReport{}, err
	}
	return createWithRowSecurity(attempt, pool, at, cr, desired, b, createRun{})
}

// ExecuteReviewedCreateWithRowSecurity creates an absent table with its row
// security as ExecuteDesiredRowSecurity creates one, and runs only what
// reviewed lists. The complete ordered sequence the create would run, its
// table and index statements and then its row security, is compared with
// reviewed before any target DDL, including order and duplicates, and any
// difference refuses with ErrRowSecurityPlanChanged. A table at the name
// refuses the same way: the reviewed create no longer describes the change,
// and the table is never converged in its place. One created at the name
// after the comparison refuses as a create collision. The supplied SQL is
// compared, never executed directly. createOwner is not part of the compared
// sequence, so the caller passes the owner its preview used: the owner
// bypasses the table's policies unless they are forced. It reads no
// copy-and-swap checkpoint row: a host goes through
// migrate.RunReviewedCreateWithRowSecurity, which checks for a stopped
// copy-and-swap run under the table's lock.
func ExecuteReviewedCreateWithRowSecurity(ctx context.Context, pool *pgxpool.Pool, schema, createOwner string, desired statement.DesiredWithRowSecurity, reviewed []string, b Budget) (RowSecurityReport, error) {
	if err := b.validate(); err != nil {
		return RowSecurityReport{}, err
	}
	if desired.Table() == "" || schema == "" {
		return RowSecurityReport{}, fmt.Errorf("%w: %w", ErrRowSecurityRefused, statement.ErrRowSecurityDeclaration)
	}
	// INV: RS-3 — the routing probes share the attempt's one deadline.
	attempt, cancel := context.WithTimeout(ctx, b.StatementTimeout)
	defer cancel()
	report, err := executeReviewedCreate(attempt, pool, schema, createOwner, desired, slices.Clone(reviewed), b)
	return report, rowSecurityError(ctx, attempt, err, b)
}

func executeReviewedCreate(attempt context.Context, pool *pgxpool.Pool, schema, createOwner string, desired statement.DesiredWithRowSecurity, reviewed []string, b Budget) (RowSecurityReport, error) {
	at, cr, err := createWithRowSecurityProofs(attempt, pool, schema, createOwner, desired)
	if errors.Is(err, preflight.ErrRelationExists) {
		return RowSecurityReport{}, fmt.Errorf("review the create of %s: the table now exists: %w: %w",
			qualifiedName(schema, desired.Table()), ErrRowSecurityPlanChanged, err)
	}
	if err != nil {
		return RowSecurityReport{}, err
	}
	return createWithRowSecurity(attempt, pool, at, cr, desired, b, createRun{reviewed: reviewed, bound: true})
}

// PreviewDesiredCreateWithRowSecurity mints the same proofs as
// ExecuteDesiredRowSecurity for an absent table and previews its create,
// under one deadline. A table at the name returns an error wrapping
// preflight.ErrRelationExists, and the caller previews the existing table
// instead.
func PreviewDesiredCreateWithRowSecurity(ctx context.Context, pool *pgxpool.Pool, schema, createOwner string, desired statement.DesiredWithRowSecurity, b Budget) (RowSecurityPlan, error) {
	if err := b.validate(); err != nil {
		return RowSecurityPlan{}, err
	}
	if desired.Table() == "" || schema == "" {
		return RowSecurityPlan{}, fmt.Errorf("%w: %w", ErrRowSecurityRefused, statement.ErrRowSecurityDeclaration)
	}
	// INV: RS-3 — the routing probes share the attempt's one deadline.
	attempt, cancel := context.WithTimeout(ctx, b.StatementTimeout)
	defer cancel()
	report, err := previewDesiredCreate(attempt, pool, schema, createOwner, desired, b)
	if err := rowSecurityError(ctx, attempt, err, b); err != nil {
		return RowSecurityPlan{}, err
	}
	return report.plan(), nil
}

func previewDesiredCreate(attempt context.Context, pool *pgxpool.Pool, schema, createOwner string, desired statement.DesiredWithRowSecurity, b Budget) (RowSecurityReport, error) {
	at, cr, err := createWithRowSecurityProofs(attempt, pool, schema, createOwner, desired)
	if err != nil {
		return RowSecurityReport{}, err
	}
	return createWithRowSecurity(attempt, pool, at, cr, desired, b, createRun{preview: true})
}

// createWithRowSecurityProofs mints the absence and creation-access proofs
// for the desired table. A table at the name returns an error wrapping
// preflight.ErrRelationExists; a standalone type there is a create
// collision.
func createWithRowSecurityProofs(ctx context.Context, pool *pgxpool.Pool, schema, createOwner string, desired statement.DesiredWithRowSecurity) (preflight.AbsentTarget, preflight.CreationRole, error) {
	at, err := preflight.CheckTableAbsent(ctx, pool, schema, desired.Table())
	if errors.Is(err, preflight.ErrRelationExists) {
		return preflight.AbsentTarget{}, preflight.CreationRole{}, err
	}
	if errors.Is(err, preflight.ErrTypeExists) {
		return preflight.AbsentTarget{}, preflight.CreationRole{}, fmt.Errorf("%w: %w", ErrCreateCollision, err)
	}
	if err != nil {
		return preflight.AbsentTarget{}, preflight.CreationRole{}, fmt.Errorf("check whether %s.%s exists: %w", schema, desired.Table(), err)
	}
	cr, err := preflight.CheckCreatePrivilegesAs(ctx, pool, at.Schema(), createOwner)
	if err != nil {
		return preflight.AbsentTarget{}, preflight.CreationRole{}, fmt.Errorf("verify creation access in schema %s: %w", at.Schema(), err)
	}
	return at, cr, nil
}

// createRun says how a create with row security ends: committed, rolled back
// as a preview, or, when bound, run only if its statements are reviewed.
type createRun struct {
	preview  bool
	bound    bool
	reviewed []string
}

func runCreateWithRowSecurity(ctx context.Context, pool *pgxpool.Pool, at preflight.AbsentTarget, cr preflight.CreationRole, desired statement.DesiredWithRowSecurity, b Budget, run createRun) (RowSecurityReport, error) {
	if err := b.validate(); err != nil {
		return RowSecurityReport{}, err
	}
	// INV: RS-3 — the whole attempt has one deadline, the name probe included.
	attempt, cancel := context.WithTimeout(ctx, b.StatementTimeout)
	defer cancel()
	report, err := createWithRowSecurity(attempt, pool, at, cr, desired, b, run)
	return report, rowSecurityError(ctx, attempt, err, b)
}

// createWithRowSecurity checks the proofs, admits the create, probes its
// names, and runs the transaction, all under the caller's attempt deadline.
func createWithRowSecurity(ctx context.Context, pool *pgxpool.Pool, at preflight.AbsentTarget, cr preflight.CreationRole, desired statement.DesiredWithRowSecurity, b Budget, run createRun) (RowSecurityReport, error) {
	// INV: ST-7 — the proofs are re-verified at the point of use, as in
	// ExecuteCreate.
	if at.Schema() == "" || at.Table() == "" {
		return RowSecurityReport{}, fmt.Errorf("%w: ST-7: absence proof carries no verified target", ErrInvariantViolation)
	}
	if cr.Schema() != at.Schema() {
		return RowSecurityReport{}, fmt.Errorf("%w: ST-7: creation privileges were verified in %q but absence in %q",
			ErrInvariantViolation, cr.Schema(), at.Schema())
	}
	definition := desired.TableDefinition()
	if desired.Table() == "" || definition.Table() == "" {
		return RowSecurityReport{}, fmt.Errorf("%w: ST-7: desired row security carries no admitted CREATE TABLE", ErrInvariantViolation)
	}
	if desired.Table() != at.Table() || definition.Table() != at.Table() {
		return RowSecurityReport{}, fmt.Errorf("%w: ST-7: desired row security targets %q but absence was verified for %q",
			ErrInvariantViolation, desired.Table(), at.Table())
	}
	admitted, err := admitCreateSteps(at, definition)
	if err != nil {
		return RowSecurityReport{}, err
	}
	var claimed []string
	for _, step := range admitted {
		claimed = append(claimed, step.claims...)
	}
	claimed = slices.DeleteFunc(claimed, func(name string) bool { return name == at.Table() })
	// INV: ST-8 — the CREATE TABLE is the first admitted step, so its claims
	// are the names the new table itself must own.
	ownedClaims := slices.DeleteFunc(slices.Clone(admitted[0].claims), func(name string) bool { return name == at.Table() })
	err = preflight.CheckNamesAbsent(ctx, pool, at, claimed)
	if preflight.IsNameOccupied(err) {
		return RowSecurityReport{}, fmt.Errorf("%w: the desired file claims a name the catalog already holds: %w",
			ErrCreateCollision, err)
	}
	if err != nil {
		return RowSecurityReport{}, fmt.Errorf("verify claimed names are absent in %s: %w", at.Schema(), err)
	}
	if err := awaitReferencedWriters(ctx, pool, at.Schema(), admitted); err != nil {
		return RowSecurityReport{}, err
	}
	return executeCreateWithRowSecurity(ctx, pool, at, cr, desired, admitted, ownedClaims, b, run)
}

// awaitReferencedWriters waits outside the lock queue for the long-lived
// writers of every live table the admitted steps' foreign keys reference,
// and returns a *LingeringHolderError when one still holds its lock. The wait
// takes at most DefaultHolderWait and at most half of what is left of the
// attempt's deadline, so a writer that outlasts it is named before the
// deadline ends the attempt and the create keeps time to run. A preview waits
// too, since it runs the same statements before it rolls back.
func awaitReferencedWriters(ctx context.Context, pool *pgxpool.Pool, schema string, admitted []createStep) error {
	// INV: LK-2 — a foreign key to a live table takes SHARE ROW EXCLUSIVE on
	// it and holds it until the transaction ends, so the create waits out
	// that table's long-lived writers before it requests the lock, as
	// ExecuteCreate does, rather than queue new writers behind its request.
	var referenced []lockedTable
	for _, step := range admitted {
		var err error
		referenced, err = withReferencedTables(step.statement, schema, referenced)
		if err != nil {
			return err
		}
	}
	if len(referenced) == 0 {
		return nil
	}
	limit := DefaultHolderWait
	if deadline, ok := ctx.Deadline(); ok {
		limit = min(limit, time.Until(deadline)/2)
	}
	if err := awaitLockQueue(ctx, pool, referenced, limit, systemHolderWaitClock(), trackerHolderWaitReport(nil)); err != nil {
		return fmt.Errorf("wait for the tables %s.%s references: %w", schema, admitted[0].statement.Table(), err)
	}
	return nil
}

func executeCreateWithRowSecurity(ctx context.Context, pool *pgxpool.Pool, at preflight.AbsentTarget, cr preflight.CreationRole, desired statement.DesiredWithRowSecurity, admitted []createStep, ownedClaims []string, b Budget, run createRun) (RowSecurityReport, error) {
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return RowSecurityReport{}, fmt.Errorf("begin create with row security: %w", err)
	}
	defer func() {
		// INV: LK-2 — bounded, so a stalled network cannot hold the caller
		// past its stop.
		_ = dbconn.RollbackBounded(ctx, tx)
	}()
	settings := "SET LOCAL lock_timeout = " + strconv.FormatInt(b.LockTimeout.Milliseconds(), 10) + "; SET LOCAL statement_timeout = " + strconv.FormatInt(b.StatementTimeout.Milliseconds(), 10)
	if _, err := tx.Exec(ctx, settings); err != nil {
		return RowSecurityReport{}, fmt.Errorf("set create with row security budgets: %w", err)
	}
	// INV: LK-2 — a commit that would wait for a missing synchronous
	// standby is refused before the lock: no server timeout ends the commit's
	// wait, a cancel ends it only once the commit already stands, and the
	// lock would block the table's reads meanwhile.
	if err := RefuseCommitWaitingOnMissingStandby(ctx, tx); err != nil {
		return RowSecurityReport{}, err
	}
	schema, table := at.Schema(), at.Table()
	target := pgx.Identifier{schema, table}.Sanitize()
	if err := checkScratchPrivilege(ctx, tx, schema, target); err != nil {
		return RowSecurityReport{}, err
	}
	// The scratch build runs as the session role and rolls back before the
	// target table exists.
	wanted, err := schemadiff.IntrospectDesiredWithRowSecurityTx(ctx, tx, schema, desired)
	if err != nil {
		return RowSecurityReport{}, fmt.Errorf("inspect desired row security for %s: %w", target, classifyRowSecurityDesiredError(err))
	}
	// A table shape the row security path does not support is refused
	// before any target DDL, as it is for an existing table.
	if _, err := rowSecurityTableShape(wanted); err != nil {
		return RowSecurityReport{}, fmt.Errorf("admit the desired table %s: %w: %w", target, ErrRowSecurityRefused, err)
	}
	// The row security is rendered from the scratch catalog alone, so the
	// complete sequence is known before any target DDL runs.
	security, err := schemadiff.RenderRowSecurity(schema, wanted)
	if err != nil {
		return RowSecurityReport{}, fmt.Errorf("render row security for %s: %w: %w", target, ErrRowSecurityRefused, err)
	}
	// INV: RS-5 — a reviewed create compares the complete ordered sequence
	// before target DDL.
	if run.bound {
		planned := make([]string, 0, len(admitted)+len(security))
		for _, step := range admitted {
			planned = append(planned, step.statement.SQL())
		}
		planned = append(planned, security...)
		if !slices.Equal(run.reviewed, planned) {
			return RowSecurityReport{}, fmt.Errorf("review the create of %s: %w", target, ErrRowSecurityPlanChanged)
		}
	}
	if _, err := tx.Exec(ctx, dbconn.LocalSearchPath(AttemptSearchPath(schema, desired.ExtensionSchemas())...)); err != nil {
		return RowSecurityReport{}, fmt.Errorf("set create search path for %s: %w", target, err)
	}
	if cr.SetsRole() {
		if _, err := tx.Exec(ctx, "SET LOCAL ROLE "+pgx.Identifier{cr.Owner()}.Sanitize()); err != nil {
			return RowSecurityReport{}, fmt.Errorf("set create owner role %s: %w", cr.Owner(), err)
		}
	}
	report := RowSecurityReport{Schema: schema, Table: table, Statements: []string{}, ExtensionSchemas: desired.ExtensionSchemas()}
	for _, step := range admitted {
		// A table created at the name after the comparison above fails here,
		// and refuses as a collision.
		if _, err := tx.Exec(ctx, step.statement.SQL()); err != nil {
			return RowSecurityReport{}, fmt.Errorf("create %s: %w", target, asCreateCollision(err))
		}
		report.Statements = append(report.Statements, step.statement.SQL())
	}
	if err := schemadiff.ConfirmExtensionMembers(ctx, tx, schema, table, desired.ExtensionSchemas()); err != nil {
		return RowSecurityReport{}, fmt.Errorf("create %s: %w", target, err)
	}
	if err := verifyUncommittedNames(ctx, tx, at, ownedClaims); err != nil {
		return RowSecurityReport{}, err
	}
	// INV: RS-4 — helpers are explicitly qualified; no target-schema function
	// may shadow a built-in while replaying policy expressions.
	if _, err := tx.Exec(ctx, dbconn.LocalSearchPath("pg_catalog")); err != nil {
		return RowSecurityReport{}, fmt.Errorf("set row security search path for %s: %w", target, err)
	}
	for _, sql := range security {
		if _, err := tx.Exec(ctx, sql); err != nil {
			return RowSecurityReport{}, fmt.Errorf("apply row security on %s: %w", target, err)
		}
		report.Statements = append(report.Statements, sql)
	}
	// INV: ST-9 — the table commits owned by the creation role. The owner is
	// read after every statement has run, so a change made by an event
	// trigger on any of them is caught. The executor never repairs ownership.
	owner, err := readTableOwner(ctx, tx, at)
	if err != nil {
		return RowSecurityReport{}, fmt.Errorf("read the owner of %s before commit: %w", target, err)
	}
	if owner != cr.Owner() {
		return RowSecurityReport{}, fmt.Errorf("%w: ST-9: %s would be owned by %s, not %s; nothing was committed",
			ErrInvariantViolation, target, owner, cr.Owner())
	}
	// INV: RS-6 — the table and its row security are verified together and
	// commit together.
	actual, err := schemadiff.IntrospectTx(ctx, tx, schema, table)
	if err != nil {
		return RowSecurityReport{}, fmt.Errorf("verify created table %s: %w", target, err)
	}
	if err := admitRowSecurityTable(schema, actual, wanted); err != nil {
		return RowSecurityReport{}, fmt.Errorf("%w: RS-6: created table differs from the desired table: %w", ErrInvariantViolation, err)
	}
	if _, err := schemadiff.DiffWithRowSecurity(schema, actual, wanted); err != nil {
		return RowSecurityReport{}, fmt.Errorf("%w: RS-6: row security did not converge: %w", ErrInvariantViolation, err)
	}
	if run.preview {
		if err := dbconn.RollbackBounded(ctx, tx); err != nil {
			return RowSecurityReport{}, fmt.Errorf("roll back the create with row security preview for %s: %w", target, err)
		}
		return report, nil
	}
	if err := tx.Commit(ctx); err != nil {
		return RowSecurityReport{}, &RowSecurityOutcomeUnknownError{Err: err}
	}
	report.TableCreated = true
	return report, nil
}

// verifyUncommittedNames proves the table created in tx owns every
// first-choice name its CREATE TABLE claimed. A missing name means an
// occupant took it after the probe and the server chose another; the caller
// rolls back, so the collision leaves nothing behind.
func verifyUncommittedNames(ctx context.Context, tx pgx.Tx, at preflight.AbsentTarget, claimed []string) error {
	if len(claimed) == 0 {
		return nil
	}
	target := qualifiedName(at.Schema(), at.Table())
	owned, err := preflight.LookupOwnedRelationNames(ctx, tx, at.Schema(), at.Table())
	if err != nil {
		return fmt.Errorf("read the relation names %s owns before commit: %w", target, err)
	}
	missing, unclaimed := ownedNameMismatch(claimed, owned)
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %s would own %s instead of %s; nothing was committed",
		ErrCreateCollision, target, quotedList(unclaimed), quotedList(missing))
}
