package migrate

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/schemachange"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// stoppedRun is the copy-and-swap run a table's checkpoint row records as
// stopped short of done, read before the front door sends a statement on
// the table anywhere. The router decides a route from the table's current
// shape, and a stopped run may already have changed that shape — a run
// whose swap committed has put the statement's shape live — so a
// statement can route natively while a stopped run still holds a row, a
// shadow or the retained source, and a fence or a slot. The row, not the
// route, decides what runs next.
type stoppedRun struct {
	cp    checkpoint.Checkpoint
	found bool
	// fenced, for a run that blocked writes, says that the catalog shows
	// its write fence standing (stoppedFenceStands); a row whose table was
	// dropped and created again, or whose fence was dropped or disabled by
	// hand, has none, and the table takes writes.
	fenced bool
	// unjudged, when set, says why the table has a run this engine cannot
	// judge: its row cannot be read or is not one this engine understands,
	// and the run's shadow or retained source stands in the catalog. Such
	// a run is never resumed here and holds the table like any other.
	unjudged string
	// leftover is the standing relation that shows the unjudged run.
	leftover string
}

// Inspect hands back the row s was read from, as a
// schemachange.CheckpointReader, so the copy-and-swap preflight's resume
// measure counts what that row records rather than reading it again: the
// row of a stopped run, and checkpoint.ErrNotFound for no stopped run — no
// row, a terminal one, or one this engine could not judge, which the dry
// run refuses before its preflight. The caller has already checked that s
// was read for schema.table.
func (s stoppedRun) Inspect(context.Context, string, string) (checkpoint.Checkpoint, error) {
	if !s.found {
		return checkpoint.Checkpoint{}, checkpoint.ErrNotFound
	}
	return s.cp, nil
}

// findStoppedRun reads the checkpoint row of the resolved table
// schema.table. It takes no lock itself: read by a front door that does not
// hold the table's lock, it is a forecast, which a Runner judges again
// under the lock; [RunRowSecurity] reads it while it holds the lock. No
// table (a statement that names none), no row, no
// checkpoint store, and a terminal row are no stopped run. For a run that
// blocked writes it reads, from the catalog, whether its fence stands. A
// row the read
// cannot judge — the store refuses this role (42501), the store was shaped
// by an older engine, or the row is in another format or a phase this
// engine does not know — is a stopped run exactly when the catalog, which
// every role can read, still shows the run's shadow or retained source on
// the table: the native route reads no row and takes no lock, so nothing
// later would decide it. Any other read that fails is returned and nothing
// runs.
func findStoppedRun(ctx context.Context, pool *pgxpool.Pool, schema, table string) (stoppedRun, error) {
	if schema == "" || table == "" {
		return stoppedRun{}, nil
	}
	store, err := checkpoint.NewStore(pool, checkpoint.Options{})
	if err != nil {
		return stoppedRun{}, err
	}
	cp, err := store.Inspect(ctx, schema, table)
	switch {
	case err == nil:
		return judgedRun(ctx, pool, schema, table, cp)
	case errors.Is(err, checkpoint.ErrNotFound), errors.Is(err, checkpoint.ErrTableMissing):
		return stoppedRun{}, nil
	case errors.Is(err, checkpoint.ErrTableBehind):
		return unjudgedRun(ctx, pool, schema, table, "the checkpoint store was created by an older pg-sprite")
	case isPermissionDenied(err):
		return unjudgedRun(ctx, pool, schema, table, "this role may not read the checkpoint store")
	}
	if _, ok := errors.AsType[*checkpoint.IncompatibleError](err); ok {
		return unjudgedRun(ctx, pool, schema, table, "its checkpoint row is in a format or phase this pg-sprite does not know")
	}
	return stoppedRun{}, fmt.Errorf("look for a stopped copy-and-swap run on %s.%s: %w", schema, table, err)
}

// judgedRun is the stopped run a readable row cp of schema.table records,
// with whether the fence of a run that blocked writes stands.
func judgedRun(ctx context.Context, pool *pgxpool.Pool, schema, table string, cp checkpoint.Checkpoint) (stoppedRun, error) {
	s := stoppedRun{cp: cp, found: !cp.Phase.Terminal()}
	if !s.stoppedBlockingWrites() {
		return s, nil
	}
	fenced, err := stoppedFenceStands(ctx, pool, schema, table, cp.Phase)
	if err != nil {
		return stoppedRun{}, err
	}
	s.fenced = fenced
	return s, nil
}

// leftoverRelationSQL reports whether a relation bears the name $2 in the
// schema $1. It reads pg_class and pg_namespace by name, which every role
// may read, rather than resolving the name, which needs USAGE on the
// schema: a role that creates a table as its owner, through SET ROLE, may
// have none of its own. Every catalog name is qualified (CO-9).
const leftoverRelationSQL = `
SELECT EXISTS (
	SELECT 1
	FROM pg_catalog.pg_class c
	JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
	WHERE n.nspname OPERATOR(pg_catalog.=) $1
	  AND c.relname OPERATOR(pg_catalog.=) $2)`

// unjudgedRun looks in the catalog for the relations a copy-and-swap run
// of schema.table leaves standing until it is finished or discarded — its
// shadow before the swap, the retained source after it — and reports an
// unjudged run, for reason, when one stands. A run stopped before its
// shadow exists holds nothing a native statement could change under it.
func unjudgedRun(ctx context.Context, pool *pgxpool.Pool, schema, table, reason string) (stoppedRun, error) {
	for _, name := range []string{schemachange.ShadowName(schema, table), schemachange.OldName(schema, table)} {
		var exists bool
		if err := pool.QueryRow(ctx, leftoverRelationSQL, schema, name).Scan(&exists); err != nil {
			return stoppedRun{}, fmt.Errorf("look for a stopped copy-and-swap run's %s on %s.%s: %w", name, schema, table, err)
		}
		if exists {
			return stoppedRun{unjudged: reason, leftover: name}, nil
		}
	}
	return stoppedRun{}, nil
}

// standing reports whether a stopped run holds the table, judged or not.
func (s stoppedRun) standing() bool {
	return s.found || s.unjudged != ""
}

// stoppedBlockingWrites reports whether the stopped run blocked the
// table's writes: its row names neither a slot nor a publication, as a
// quiesced run's never does (checkpoint.BlockedWrites). Whether its write
// fence still stands is fenced.
func (s stoppedRun) stoppedBlockingWrites() bool {
	return s.found && checkpoint.BlockedWrites(s.cp.SlotName, s.cp.PublicationName)
}

// stoppedLive reports whether the stopped run streamed the table's writes
// through a replication slot: its row names both the slot and the
// publication, as a live run's always does (checkpoint.StreamedWrites).
func (s stoppedRun) stoppedLive() bool {
	return s.found && checkpoint.StreamedWrites(s.cp.SlotName, s.cp.PublicationName)
}

// isPermissionDenied reports whether err is the server refusing the read
// for want of a privilege.
func isPermissionDenied(err error) bool {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	return ok && pgErr.Code == sqlstateInsufficientPrivilege
}

// resumedBy reports whether st is the statement the stopped run records,
// compared as parsed, the way the Runner compares them when it resumes:
// the same operations on the same table, whatever the spelling. A row
// that records no statement is resumed by none, and the Runner would
// refuse it too.
func (s stoppedRun) resumedBy(st statement.Statement) bool {
	if !s.found || s.cp.Statement == "" {
		return false
	}
	return statement.SameOpsExceptTarget(s.cp.Statement, st.SQL()) == nil
}

// blocks reports whether the stopped run keeps st from running: there is
// one, st is not its statement, and no restart acknowledgement discards
// it. Under the acknowledgement st routes as it would without the row,
// and the copy-and-swap route discards the stopped run before it starts.
func (s stoppedRun) blocks(st statement.Statement, opts Options) bool {
	if !s.standing() || s.resumedBy(st) {
		return false
	}
	return opts.CopySwap.Restart == ""
}

// refuseOverStoppedRun is the check for a statement that names an index
// rather than its table — an index rename, a blocking index statement run
// under --accept-blocking, or a desired plan's index drop — once its
// owning table schema.table is known. Such a statement never resumes or
// restarts a copy-and-swap run, so a stopped run on the table refuses it,
// as it refuses any other statement.
func refuseOverStoppedRun(ctx context.Context, pool *pgxpool.Pool, st statement.Statement, schema, table string) (verdict.Verdict, bool, error) {
	stopped, err := findStoppedRun(ctx, pool, schema, table)
	if err != nil {
		return verdict.Verdict{}, false, err
	}
	if !stopped.standing() {
		return verdict.Verdict{}, false, nil
	}
	return copySwapRunStoppedVerdict(st, schema+"."+table, stopped, false), true, nil
}

// copySwapRunStoppedVerdict is the imperative door's refusal of st over
// the stopped run on table, naming the run and the remedy. restartable says
// whether st can route to copy-and-swap, so that the restart
// acknowledgement could discard the run for it; an index statement cannot.
// A run whose row is past cutover may have committed its swap, which a
// restart does not discard, so only finishing it is offered there.
func copySwapRunStoppedVerdict(st statement.Statement, table string, s stoppedRun, restartable bool) verdict.Verdict {
	v := refusedVerdict(st, copySwapRunStoppedRefusal(), stoppedRunDetail(table, s, restartable)+"; nothing was executed")
	v.Table = table
	v.WritesBlocked = s.fenced
	return v
}

// stoppedRunDetail names the stopped run on table and the ways past it,
// offering the restart only when restartable, and the restart and the
// discard only before the run's cutover, whose swap may have committed and
// which neither undoes. A run that blocked the table's writes is finished
// only by a run that blocks them too, so its statement is named with the
// acknowledgement, and the detail says whether its fence stands. The detail is
// written for the CLI operator and names CLI flags and commands, as
// copySwapStoppedRemedy's does; a library host routes on the verdict's
// cause, and its restart acknowledgement is CopySwapOptions.Restart with
// CopySwapOptions.Enabled, its discard schemachange.Runner.Discard.
func stoppedRunDetail(table string, s stoppedRun, restartable bool) string {
	if s.unjudged != "" {
		return fmt.Sprintf("a copy-and-swap run on %s left %s standing, and this pg-sprite cannot judge it: %s; "+
			"finish or discard that run with a pg-sprite and a role that can read its checkpoint row, then run this statement",
			table, s.leftover, s.unjudged)
	}
	finish := "run the stopped statement again"
	if s.stoppedBlockingWrites() {
		finish = fmt.Sprintf("run the stopped statement again with migrate --alter, --copy-and-swap, and --block-writes %s", table)
	}
	detail := fmt.Sprintf("a copy-and-swap run of %q on %s stopped in phase %s, and this statement is not the one it records; "+
		"%s to finish it, then run this one",
		s.cp.Statement, table, s.cp.Phase, finish)
	pastSwap := s.cp.Phase == checkpoint.PhaseCutover
	if restartable && !pastSwap {
		detail += fmt.Sprintf(", or, when this statement routes to copy-and-swap, run it with --copy-and-swap --restart %s, "+
			"which discards the stopped run first", table)
	}
	if !pastSwap {
		detail += fmt.Sprintf(", or abandon the stopped run without running its change with pg-sprite discard %s, then run this one", table)
	}
	if s.stoppedBlockingWrites() {
		detail += "; " + stoppedFenceClause(s.fenced, pastSwap)
	}
	return detail
}

// AdmitStoppedRun is the dry run's forecast of the check [Run] makes once
// it has routed st: a copy-and-swap run stopped on st's table schema.table
// refuses any statement but its own, with the verdict Run gives; its own
// resumes it, which [ResumesStoppedRun] reports. opts are
// the run's options: under its restart acknowledgement Run discards the
// stopped run instead, so neither refuses. A statement with no table, such
// as an ALTER TYPE ... ADD VALUE, meets no stopped run. read is the [StoppedRun] of
// schema.table. An unqualified st's verdict
// names the statement the way Run's does, qualified with schema.
func AdmitStoppedRun(st statement.Statement, read StoppedRun, opts Options) (verdict.Verdict, bool, error) {
	schema, table := read.schema, read.table
	stopped, err := read.forStatement(st)
	if err != nil {
		return verdict.Verdict{}, false, err
	}
	if !stopped.blocks(st, opts) {
		return verdict.Verdict{}, false, nil
	}
	target := st
	if st.Schema() == "" && st.Table() != "" {
		if target, err = resolveForVerdict(st, schema); err != nil {
			return verdict.Verdict{}, false, err
		}
	}
	return copySwapRunStoppedVerdict(target, schema+"."+table, stopped, true), true, nil
}

// ResumesStoppedRun is the dry run's forecast of the resume [Run] makes
// once it has routed st: when st is the statement a copy-and-swap run
// stopped on st's table schema.table records, Run hands it back to
// copy-and-swap whatever it routes to against the table's current shape,
// and ResumesStoppedRun returns the resume, with the phase the run stopped
// in, for plan.ResumeStoppedRun to mark the plan with. opts are the run's
// options: under the restart acknowledgement Run discards the stopped run
// and starts over, so there is no resume. Together with [AdmitStoppedRun]
// it answers what a stopped run does to st: refused there, resumed here,
// and routed as usual when neither. read is the [StoppedRun] of
// schema.table, the same one [AdmitStoppedRun] was given.
func ResumesStoppedRun(st statement.Statement, read StoppedRun, opts Options) (plan.Resume, bool) {
	stopped := read.run
	if !stopped.resumedBy(st) {
		return plan.Resume{}, false
	}
	if opts.CopySwap.Restart != "" {
		return plan.Resume{}, false
	}
	return plan.Resume{Phase: plan.ResumePhase(stopped.cp.Phase.String()), Mode: stopped.resumeMode(), LastSaved: stopped.cp.UpdatedAt}, true
}

// resumeMode is how the stopped run handled the table's writes, by the
// slot and publication its row names, or "" when it names one and not the
// other.
func (s stoppedRun) resumeMode() plan.ResumeMode {
	switch {
	case s.stoppedBlockingWrites():
		return plan.ResumeOffline
	case s.stoppedLive():
		return plan.ResumeLive
	default:
		return ""
	}
}

// AdmitPlanStoppedRun is the desired-state dry run's forecast of what a
// copy-and-swap run stopped on the plan's table does to the run: an empty
// plan is refused as [RunDesired] refuses it, and a plan whose first
// statement is not the stopped run's own is refused as the run refuses it
// when that statement meets the stopped run, with the statement's verdict.
// A plan whose first statement is the stopped one resumes the run and is
// not refused, unless the run blocked the table's writes: desired-state
// execution resumes only a live run, so that plan is refused as the run
// refuses the statement, with resume-mode-mismatch. A plan that creates the
// table is refused as the run's create path refuses it over a run stopped
// on a table of that name. read is the [StoppedRun] of the plan's table;
// one read for another table is an invariant violation. Call it once a
// non-empty plan is admitted, as the run reaches its first
// statement only then.
func AdmitPlanStoppedRun(report plan.Report, read StoppedRun) (DesiredResult, bool, error) {
	stopped, err := read.on(report.Schema, report.Table)
	if err != nil {
		return DesiredResult{}, false, err
	}
	if report.TableExists != nil && !*report.TableExists {
		result, refused := createOverStoppedRun(report, stopped)
		return result, refused, nil
	}
	if len(report.Statements) == 0 {
		result, refused := emptyPlanOverStoppedRun(report, stopped)
		return result, refused, nil
	}
	if !stopped.standing() {
		return DesiredResult{}, false, nil
	}
	first, err := statement.ParseOne(report.Statements[0].SQL)
	if err != nil {
		return DesiredResult{}, false, fmt.Errorf("%w: planned statement 1 is engine-generated SQL its own parser rejects: %w",
			executor.ErrInvariantViolation, err)
	}
	if stopped.blocks(first, Options{}) {
		result := DesiredResult{Plan: report, Verdicts: []verdict.Verdict{copySwapRunStoppedVerdict(first, desiredTable(report), stopped, true)}}
		return result.refused(copySwapRunStoppedRefusal(),
			committedPrefixDetail(0, len(report.Statements), "was refused at execution time")), true, nil
	}
	if !stopped.resumedBy(first) {
		return DesiredResult{}, false, nil
	}
	// Desired-state execution takes no block-writes acknowledgement, so it
	// resumes only a run that streamed the table's writes; a run that
	// blocked them is refused as resume-mode-mismatch when the run reaches
	// the statement.
	target, err := resolveAdmissionTarget(first, report.Schema, "admit the resume of a stopped copy-and-swap run")
	if err != nil {
		return DesiredResult{}, false, err
	}
	v, refused, err := refuseOtherModeRun(target, stopped, Options{})
	if err != nil {
		return DesiredResult{}, false, err
	}
	if !refused {
		return DesiredResult{}, false, nil
	}
	result := DesiredResult{Plan: report, Verdicts: []verdict.Verdict{v}}
	result, err = result.refusedAtExecution(v, 0, len(report.Statements))
	return result, true, err
}

// AdmitRowSecurityStoppedRun is the dry run's forecast of the check
// [RunRowSecurity], [RunReviewedRowSecurity], and
// [RunReviewedCreateWithRowSecurity] make for a desired file's row security
// change on schema.table, which runs in one transaction of its own, the
// table's create included: no statement of a stopped copy-and-swap run is
// among its changes, so a run stopped on the table refuses it, and nothing
// runs. The row is read without the table's lock; the run reads it again
// under the lock.
func AdmitRowSecurityStoppedRun(ctx context.Context, pool *pgxpool.Pool, schema, table string) (verdict.Verdict, bool, error) {
	stopped, err := findStoppedRun(ctx, pool, schema, table)
	if err != nil {
		return verdict.Verdict{}, false, err
	}
	if !stopped.standing() {
		return verdict.Verdict{}, false, nil
	}
	return rowSecurityStoppedRunVerdict(schema, table, stopped), true, nil
}

// rowSecurityStoppedRunVerdict is the refusal of a row security change on
// schema.table over the stopped run.
func rowSecurityStoppedRunVerdict(schema, table string, stopped stoppedRun) verdict.Verdict {
	detail := desiredRunStoppedDetail("the file's row security runs on the table in one transaction", schema, table, stopped)
	return verdict.Verdict{Table: schema + "." + table, Detail: detail}.WithRefusal(copySwapRunStoppedRefusal())
}

// refuseEmptyPlanOverStoppedRun refuses an empty desired plan for a table a
// copy-and-swap run is stopped on: the table matches only because the run
// has not changed it yet or has already swapped its shape in, and
// reporting it converged would leave the run's row and what it holds
// standing with nothing planned to finish them.
func refuseEmptyPlanOverStoppedRun(ctx context.Context, pool *pgxpool.Pool, report plan.Report) (DesiredResult, bool, error) {
	stopped, err := findStoppedRun(ctx, pool, report.Schema, report.Table)
	if err != nil {
		return DesiredResult{}, false, err
	}
	result, refused := emptyPlanOverStoppedRun(report, stopped)
	return result, refused, nil
}

// emptyPlanOverStoppedRun is refuseEmptyPlanOverStoppedRun on the run
// already read.
func emptyPlanOverStoppedRun(report plan.Report, stopped stoppedRun) (DesiredResult, bool) {
	if !stopped.standing() {
		return DesiredResult{}, false
	}
	return DesiredResult{Plan: report}.refused(copySwapRunStoppedRefusal(),
		desiredRunStoppedDetail("the live table matches the desired schema", report.Schema, report.Table, stopped)), true
}

// refuseCreateOverStoppedRun refuses a desired plan that creates its table
// while a copy-and-swap run on a table of that name is stopped: the run's
// source was dropped and its row, its shadow or retained source, and any
// slot stayed. They describe the dropped table, not the one the plan
// creates, so a table created beside them would meet that run's row on
// its first copy-and-swap run. [RunRowSecurity] refuses its own create
// over the same row.
func refuseCreateOverStoppedRun(ctx context.Context, pool *pgxpool.Pool, report plan.Report) (DesiredResult, bool, error) {
	stopped, err := findStoppedRun(ctx, pool, report.Schema, report.Table)
	if err != nil {
		return DesiredResult{}, false, err
	}
	result, refused := createOverStoppedRun(report, stopped)
	return result, refused, nil
}

// createOverStoppedRun is refuseCreateOverStoppedRun on the run already
// read.
func createOverStoppedRun(report plan.Report, stopped stoppedRun) (DesiredResult, bool) {
	if !stopped.standing() {
		return DesiredResult{}, false
	}
	return DesiredResult{Plan: report}.refused(copySwapRunStoppedRefusal(),
		createOverStoppedRunDetail(report.Schema, report.Table, stopped)), true
}

// createOverStoppedRunDetail is the refusal detail for a plan that creates
// schema.table over the stopped run, with what removes the run: its table
// is gone, so a discard takes it by the table's name.
func createOverStoppedRunDetail(schema, table string, s stoppedRun) string {
	target := schema + "." + table
	lead := fmt.Sprintf("the plan creates %s, but a copy-and-swap run of %q on a table of that name stopped in phase %s "+
		"and its checkpoint row still stands", target, s.cp.Statement, s.cp.Phase)
	if s.unjudged != "" {
		lead = fmt.Sprintf("the plan creates %s, but a copy-and-swap run on a table of that name left %s standing, "+
			"and this pg-sprite cannot judge it: %s", target, s.leftover, s.unjudged)
	}
	return fmt.Sprintf("%s; that run describes the dropped table, and a table created beside it would meet its row; %s; "+
		"then run the plan again; nothing was executed", lead, goneTableRemedy(schema, table, s))
}

// goneTableRemedy says how to remove the stopped run s on schema.table, a
// table no longer there. A discard takes it by the table's name, except a
// cutover row, whose swap no table is left to judge: its retained source
// may be the only copy of the rows, so the operator reads the catalog and
// removes the run by hand.
func goneTableRemedy(schema, table string, s stoppedRun) string {
	target := schema + "." + table
	shadow := pgx.Identifier{schema, schemachange.ShadowName(schema, table)}.Sanitize()
	old := pgx.Identifier{schema, schemachange.OldName(schema, table)}.Sanitize()
	if s.found && s.cp.Phase == checkpoint.PhaseCutover {
		return fmt.Sprintf("pg-sprite discard refuses this run, since no table is left to say whether its swap committed: "+
			"when it did, %s is the table's rows before the change, and the only copy left, so keep it (rename it out of the way) "+
			"or drop it once it is not wanted; with no run in flight, drop %s if it stands, delete the row for %s from "+
			"pgsprite.pgsprite_checkpoint, and run pg-sprite reap (Store.ReapOrphanSlots) for the run's slot, if it has one",
			old, shadow, target)
	}
	return fmt.Sprintf("run pg-sprite discard %s (Runner.DiscardGone) to drop what the run left: its row, %s, and its slot "+
		"and publication, if it has them; %s may be the last copy of the rows the run copied, so rename it first to keep them",
		target, shadow, shadow)
}

// desiredRunStoppedDetail is the declarative door's refusal detail for a
// change it runs without a statement of the stopped run — an empty plan, or
// a row security change — while a copy-and-swap run on the table is
// stopped, lead saying what the run found: desired-state execution takes no
// acknowledgement to discard the stopped run.
func desiredRunStoppedDetail(lead, schema, table string, s stoppedRun) string {
	if s.unjudged != "" {
		return lead + ", but " + stoppedRunDetail(schema+"."+table, s, false) + "; nothing was executed"
	}
	flags := "migrate --alter and --copy-and-swap"
	if s.stoppedBlockingWrites() {
		flags = fmt.Sprintf("migrate --alter, --copy-and-swap, and --block-writes %s.%s", schema, table)
	}
	discard := fmt.Sprintf(", or pg-sprite discard %s.%s to drop what it left without running it, "+
		"which also clears a run whose table was dropped since", schema, table)
	if s.cp.Phase == checkpoint.PhaseCutover {
		discard = ""
	}
	return fmt.Sprintf("%s, but a copy-and-swap run of %q on %s.%s stopped in phase %s; "+
		"run that statement again with %s to finish it%s; nothing was executed",
		lead, s.cp.Statement, schema, table, s.cp.Phase, flags, discard)
}
