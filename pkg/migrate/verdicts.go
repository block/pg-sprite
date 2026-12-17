package migrate

import (
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/suggest"
	"github.com/block/pg-sprite/pkg/verdict"
)

// Gate is the statement-type gate without the catalog; for a single-index
// DROP INDEX its verdict is provisional, and the final one comes from
// [GateWithCatalog]. ALTER TABLE, CREATE INDEX, and ALTER
// INDEX ... RENAME TO proceed to classification (a blocking CREATE INDEX
// is substituted with its concurrent build, a submitted concurrent build
// is driven directly), and a bare, qualified CREATE TABLE ... PARTITION OF
// proceeds to run as the online create of a partition; the
// index-maintenance forms the executor cannot drive yet are pointed at
// their concurrent idiom, everything else is unsupported. Refused
// statements are never executed. Gate needs no database, so a caller can
// refuse before dialing — except for the statements [GateReadsCatalog]
// names, whose refusal [GateWithCatalog] completes from the catalog; [Run]
// re-checks it regardless.
func Gate(st statement.Statement) (verdict.Verdict, bool) {
	if st.FinalizesDetach() {
		// The statement cannot be reprinted faithfully, so it is refused
		// before anything reprints it; the detach it finishes is finished
		// by running the statement that started it again.
		return verdict.Verdict{
			Statement: st.SQL(),
			Detail: "pg-sprite does not run DETACH PARTITION ... FINALIZE as written; running the " +
				"DETACH PARTITION ... CONCURRENTLY statement that started the detach again finishes it, " +
				"or run this statement directly against the database",
		}.WithRefusal(verdict.CapabilityBoundary(verdict.ReasonUnsupportedStatement)), true
	}
	if st.Kind() == statement.KindCreateTable {
		if v, refused, handled := gateCreatePartition(st); handled {
			return v, refused
		}
	}
	r, refused := gateRefusal(st.Kind(), st.Concurrent(), st.IndexTarget())
	if !refused {
		return verdict.Verdict{}, false
	}
	v := verdict.Verdict{Statement: st.SQL()}.WithRefusal(r)
	switch st.Kind() {
	case statement.KindDropIndex, statement.KindReindex:
		v.Detail, v.SaferIdiom = indexAdvice(st)
	case statement.KindCreateTable:
		// The library names the concept; each front door attaches its own
		// actionable spelling (the CLI points at its diff command).
		v.Detail = "migrate changes an existing table; to converge a table onto a desired-state CREATE TABLE, " +
			"use the declarative front door — diff the desired schema against the live database"
	default:
		v.Detail = unsupportedStatementDetail(st)
	}
	return v, true
}

// unsupportedStatementDetail explains a statement the imperative front door
// does not run. A CREATE SEQUENCE the engine does not run as a plain create
// names the form or value that kept it out, so the operator knows what to
// change.
func unsupportedStatementDetail(st statement.Statement) string {
	const supported = "only ALTER TABLE, CREATE INDEX, ALTER INDEX ... RENAME TO, ALTER TYPE ... ADD VALUE, " +
		"CREATE TYPE ... AS ENUM, and plain CREATE SEQUENCE statements are supported by the imperative front door"
	if reason := st.SequenceRefusal(); reason != "" {
		return "pg-sprite runs a CREATE SEQUENCE only as a plain create, and this one is not (" + reason +
			"); drop the form or fix the value to run it here, or run it directly against the database"
	}
	return supported
}

// indexAdvice explains an index-statement refusal for the maintenance forms
// the executor does not drive (DROP INDEX, REINDEX). The already-concurrent
// forms carry no safer idiom: suggesting the statement the user submitted
// would confuse a human once and send a resubmitting automation into a loop.
func indexAdvice(st statement.Statement) (detail, saferIdiom string) {
	// Cascade comes first: PostgreSQL rejects DROP INDEX CONCURRENTLY ...
	// CASCADE, so that form is not the safe concurrent idiom.
	if st.Cascades() {
		return "DROP INDEX ... CASCADE also drops the objects that depend on the index, which can lock and change " +
			"tables other than the index's own; DROP INDEX CONCURRENTLY does not accept CASCADE — " +
			"drop each dependent object explicitly, then the index, or resubmit without CASCADE; " +
			"PostgreSQL then refuses the drop if anything depends on the index", ""
	}
	if st.Concurrent() && st.Kind() == statement.KindDropIndex && st.IndexTarget() != statement.IndexTargetSingleRelation {
		return "DROP INDEX CONCURRENTLY drops exactly one index; submit one statement per index and run each directly against the database", ""
	}
	if st.Concurrent() {
		return "this is already the safe concurrent idiom; pg-sprite does not drive this maintenance form — run it directly against the database", ""
	}
	switch st.Kind() {
	case statement.KindDropIndex:
		return "a plain DROP INDEX takes ACCESS EXCLUSIVE on the table; the concurrent drop does not", "DROP INDEX CONCURRENTLY"
	case statement.KindReindex:
		return "a plain REINDEX blocks writes; the concurrent rebuild does not", "REINDEX ... CONCURRENTLY"
	default:
		return "", ""
	}
}

// privilegeVerdict is the refusal for a connected role that lacks the access
// the routed change needs. The error already names the failed catalog check
// and the exact provisioning statement, so it is the detail verbatim. A
// refused forced attempt still records the override: the operator asked for
// the submitted form and the role could not run it.
func privilegeVerdict(st statement.Statement, privErr *preflight.PrivilegeError, forced bool) verdict.Verdict {
	return verdict.Verdict{
		Statement: st.SQL(),
		Table:     qualified(st),
		Forced:    forced,
		Detail:    privErr.Error(),
	}.WithRefusal(insufficientPrivilegesRefusal())
}

// partitionedParentVerdict refuses unsupported execution steps on a
// partitioned parent before the sequence executor runs anything.
func partitionedParentVerdict(st statement.Statement, partitionErr *preflight.UnsupportedPartitionedParentError,
	forced bool) (verdict.Verdict, error) {
	r, ok := partitionRefusal(partitionErr.Cause)
	if !ok {
		return verdict.Verdict{}, fmt.Errorf("%w: partitioned-parent refusal carries unclassified cause %q",
			executor.ErrInvariantViolation, partitionErr.Cause)
	}
	return verdict.Verdict{
		Statement: st.SQL(),
		Table:     qualified(st),
		Forced:    forced,
		Detail:    partitionErr.Error(),
	}.WithRefusal(r), nil
}

// rewriteRequiredVerdict is the refusal for a statement whose submitted
// form is not safe to run as submitted — it blocks the table, or it is a
// rename that breaks running application instances — and for which the
// planner has no safer native sequence to substitute. Running the
// submitted form would falsify the plan's own reason. The verdict carries
// the plan report's guidance, and its detail states the steps that
// guidance names, so the two surfaces give the same advice.
func rewriteRequiredVerdict(st statement.Statement, rs router.Statement) (verdict.Verdict, error) {
	guidance, err := plan.RewriteRequiredGuidance(rs)
	if err != nil {
		return verdict.Verdict{}, fmt.Errorf("derive the manual path for rewrite-required %s: %w", qualified(st), err)
	}
	cause, refusal := rewriteRequiredCause(rs)
	return verdict.Verdict{
		Statement: st.SQL(),
		Table:     qualified(st),
		Detail:    "the submitted form " + cause + " and must run as a safer sequence, but pg-sprite has none to substitute for this statement; " + manualPath(guidance),
		Guidance:  guidance,
	}.WithRefusal(refusal), nil
}

// rewriteRequiredCause names why the submitted form may not run as
// written, and classifies the refusal, from the first decision the router
// could not execute as submitted: a rename breaks the application
// instances still using the old name and is refused by design; every
// other such decision blocks the table, a sequence the planner cannot
// construct yet.
func rewriteRequiredCause(rs router.Statement) (string, verdict.Refusal) {
	for _, d := range rs.Decisions {
		if d.ExecutableAsSubmitted() {
			continue
		}
		if d.Reason == planner.ReasonAppBreakingRename {
			return "breaks every running application instance that still uses the old name", appBreakingRenameRefusal()
		}
		return "blocks the table", rewriteRequiredRefusal()
	}
	return "is not safe to run as written", rewriteRequiredRefusal()
}

// manualPath states the steps a rewrite-required statement's guidance
// names, in the wording the suggest report and dry run use, ending in the
// guidance code an operator can look up.
func manualPath(g suggest.Guidance) string {
	return suggest.ManualPath(g) + " (guidance " + string(g) + ")"
}

// backendUnavailableVerdict is the refusal for a change whose backend has no
// carrying path for it in this build. A column add the planner could not
// prove in place is routed there only because its probe met a lock another
// session held, so its detail says that and that planning again once the
// lock is released may prove it, rather than that the table is rewritten,
// and its refusal carries the typed cause an orchestrator retries on.
func backendUnavailableVerdict(st statement.Statement, rs router.Statement) verdict.Verdict {
	detail := fmt.Sprintf("the change requires the %s strategy, which does not carry this operation yet: "+
		"PostgreSQL would rewrite the table under ACCESS EXCLUSIVE for the whole operation", rs.Backend)
	refusal := backendUnavailableRefusal()
	if d, ok := firstUnprovenAddColumn(rs.Decisions); ok {
		detail = fmt.Sprintf("the planner could not prove that %s runs in place: its probe needed a lock another session held, "+
			"and it does not wait for one, so the change would need the %s strategy, which does not carry this operation yet; "+
			"plan the change again once the lock is released", d.Operation, rs.Backend)
		refusal = addColumnProbeLockedRefusal()
	}
	constrained := firstConstrainedType(rs.Decisions)
	if constrained != "" {
		detail = detail + ". " + planner.ConstrainedTypeHelp(constrained)
	}
	return verdict.Verdict{
		Statement:       st.SQL(),
		Table:           qualified(st),
		Detail:          detail,
		ConstrainedType: constrained,
	}.WithRefusal(refusal)
}

// firstConstrainedType is the domain of the first decision that adds a
// column of a domain with constraints, which is what forces the rewrite,
// and "" when no decision does.
func firstConstrainedType(decisions []planner.Decision) string {
	for _, d := range decisions {
		if d.ConstrainedType != "" {
			return d.ConstrainedType
		}
	}
	return ""
}

// firstUnprovenAddColumn returns the first column add the planner routed
// to copy-and-swap because its probe met a lock it would not wait for,
// when every operation the statement routes there is such an add: planning
// again once the lock is released can route the statement natively. A
// statement with any other copy-and-swap operation, an unproven add whose
// probe did not run among them, stays refused whatever a new plan proves,
// so it gets the usual detail.
func firstUnprovenAddColumn(decisions []planner.Decision) (planner.Decision, bool) {
	var unproven planner.Decision
	found := false
	for _, d := range decisions {
		if d.Route != planner.RouteCopyAndSwap {
			continue
		}
		if !isUnprovenAddColumn(d) {
			return planner.Decision{}, false
		}
		if !found {
			unproven, found = d, true
		}
	}
	return unproven, found
}

// isUnprovenAddColumn reports whether d adds a column the planner could
// not prove is added in place because the proof met another session's lock.
func isUnprovenAddColumn(d planner.Decision) bool {
	return d.Kind == statement.OpAddColumn && d.ProbeLocked
}

// routeRefusalVerdict is the refusal for a statement the planner refused:
// it carries the refused operations by name so the operator knows which
// part of the statement the engine does not know a safe path for.
func routeRefusalVerdict(st statement.Statement, rs router.Statement) verdict.Verdict {
	v := verdict.Verdict{
		Statement: st.SQL(),
		Table:     qualified(st),
		Detail:    "the planner knows no safe path for this statement",
	}.WithRefusal(plan.RoutedRefusal(rs.Decisions))
	d, ok := firstRefusedDecision(rs.Decisions)
	if !ok {
		return v
	}
	v.Detail, _ = refusedDecisionDetail(d)
	v.DependentViews = d.DependentViews
	v.DependentPolicies = d.DependentPolicies
	v.DependentTriggers = d.DependentTriggers
	v.DependentRules = d.DependentRules
	v.DependentPublications = d.DependentPublications
	v.DependentGeneratedColumns = d.DependentGeneratedColumns
	v.NotNullFromType = d.NotNullFromType
	if d.Reason == planner.ReasonColumnLimit {
		v.ColumnLimit = d.ColumnLimit
	}
	if d.Reason == planner.ReasonPartitionKey {
		v.PartitionKeyTables = d.PartitionKeyTables
	}
	return v
}

// firstRefusedDecision returns the first decision the planner refused, and
// false when it refused none.
func firstRefusedDecision(decisions []planner.Decision) (planner.Decision, bool) {
	for _, d := range decisions {
		if d.Route == planner.RouteRefuse {
			return d, true
		}
	}
	return planner.Decision{}, false
}

// refusedDecisionDetail states why the planner refused d and what clears
// it, and reports whether it could say more than that no safe path is
// known: for a reason with a remedy it names the objects in the way and
// the manual path.
func refusedDecisionDetail(d planner.Decision) (string, bool) {
	switch d.Reason {
	case planner.ReasonReplicaIdentity:
		return fmt.Sprintf("%s drops what the table's replica identity index keys on, "+
			"which makes UPDATE and DELETE fail while a publication publishes them. "+
			"First point REPLICA IDENTITY at a unique index the drop leaves in place (USING INDEX), at a primary key it leaves in place (DEFAULT), or at the whole row (FULL), then re-plan", d.Operation), true
	case planner.ReasonPartitionKey:
		return fmt.Sprintf("%s changes a column in the partition key of %s, and PostgreSQL never retypes or drops a partition key column. %s",
			d.Operation, strings.Join(d.PartitionKeyTables, ", "), planner.PartitionKeyHelp), true
	case planner.ReasonNotNullWithoutDefault:
		help := planner.NotNullWithoutDefaultHelp
		if d.NotNullFromType != "" {
			help = planner.NotNullFromTypeHelp(d.NotNullFromType)
		}
		return fmt.Sprintf("%s adds a NOT NULL column with no default to a table that holds rows, "+
			"and PostgreSQL refuses it because every existing row would hold NULL. %s", d.Operation, help), true
	case planner.ReasonColumnLimit:
		return fmt.Sprintf("%s adds a column to %s, and a dropped column keeps its number until the table is rebuilt. %s",
			d.Operation, planner.ColumnLimitSubject(d.ColumnLimit), planner.ColumnLimitHelp(d.ColumnLimit)), true
	case planner.ReasonTablespaceNotFound:
		return fmt.Sprintf("%s names a tablespace the server does not have, and PostgreSQL refuses it. %s",
			d.Operation, planner.TablespaceNotFoundHelp), true
	case planner.ReasonTablespaceCreateDenied:
		return fmt.Sprintf("%s names a tablespace the connected role holds no CREATE privilege on, and PostgreSQL refuses it. %s",
			d.Operation, planner.TablespaceCreateDeniedHelp), true
	case planner.ReasonCascadingDrop:
		return fmt.Sprintf("%s uses CASCADE, which also drops the objects that depend on it outside this statement's table, such as views, row-level security policies, or other tables' foreign keys. "+
			"Drop each dependent object explicitly, then resubmit without CASCADE. "+
			"PostgreSQL then refuses the drop if anything still depends on it", d.Operation), true
	}
	detail, ok := dependentDetail(d)
	if !ok {
		detail = fmt.Sprintf("the planner knows no safe path for %s", d.Operation)
	}
	if others := d.OtherDependents(); others != "" {
		detail += ". The change is also blocked by " + others + ". Deal with every blocker, then re-plan"
		ok = true
	}
	return detail, ok
}

// dependentDetail states the refusal of a decision whose reason names a
// kind of dependent object, and false for any other reason.
func dependentDetail(d planner.Decision) (string, bool) {
	switch d.Reason {
	case planner.ReasonDependentView:
		return fmt.Sprintf("%s changes a column read by %s, and PostgreSQL refuses to retype or drop a column while a view reads it. %s",
			d.Operation, d.ViewsPhrase(), d.ViewsHelp()), true
	case planner.ReasonDependentPolicy:
		return fmt.Sprintf("%s changes a column read by %s, and PostgreSQL refuses to retype or drop a column while a policy reads it. %s",
			d.Operation, planner.DependentsPhrase("policy", "policies", d.DependentPolicies), d.DependentFix.Help("policies")), true
	case planner.ReasonDependentTrigger:
		return fmt.Sprintf("%s changes a column named by %s, and PostgreSQL refuses to retype or drop a column "+
			"while a trigger's UPDATE OF list or WHEN condition names it. %s",
			d.Operation, planner.DependentsPhrase("trigger", "triggers", d.DependentTriggers), d.DependentFix.Help("triggers")), true
	case planner.ReasonDependentRule:
		return fmt.Sprintf("%s changes a column read by %s, and PostgreSQL refuses to retype or drop a column while a rule reads it. %s",
			d.Operation, planner.DependentsPhrase("rule", "rules", d.DependentRules), d.DependentFix.Help("rules")), true
	case planner.ReasonDependentPublication:
		return fmt.Sprintf("%s changes a column named by %s, and PostgreSQL refuses to retype or drop a column "+
			"while a publication's column list or row filter names it. %s",
			d.Operation, planner.DependentsPhrase("publication", "publications", d.DependentPublications), planner.PublicationHelp(d.Kind)), true
	case planner.ReasonDependentGeneratedColumn:
		return fmt.Sprintf("%s changes a column read by %s, and PostgreSQL refuses to retype or drop a column "+
			"while a generated column reads it, except that PostgreSQL 14 drops the generated column along with a dropped column. %s",
			d.Operation, planner.DependentsPhrase("generated column", "generated columns", d.DependentGeneratedColumns), planner.GeneratedColumnHelp), true
	}
	return "", false
}

// sizeGuardVerdict is the refusal for tables above the size threshold, where
// even a budget-bounded attempt would visibly stall the table. A refused
// forced attempt still records the override: the operator asked for the
// submitted form and the guard said no.
func sizeGuardVerdict(st statement.Statement, sizeErr *preflight.SizeError, forced bool) verdict.Verdict {
	return verdict.Verdict{
		Statement: st.SQL(),
		Table:     qualified(st),
		Forced:    forced,
		Detail: fmt.Sprintf("table is %d bytes on disk (heap, indexes, and TOAST), above the configured "+
			"%d-byte size threshold. pg-sprite cannot yet prove this change is instant on a table this "+
			"size; if it requires a rewrite, a cancelled attempt is not a free probe — it would hold "+
			"ACCESS EXCLUSIVE doing rewrite work for the whole budget",
			sizeErr.TotalBytes, sizeErr.LimitBytes),
	}.WithRefusal(tableTooLargeRefusal())
}

// admissionRefusalVerdict is the refusal for a statement the gate admits but
// the executor's static admission refuses before anything executes: an
// unnamed index build, IF NOT EXISTS on a concurrent build, or a substituted
// step shape the sequence executor does not drive yet (DETACH PARTITION
// CONCURRENTLY). The typed error carries the explanation.
func admissionRefusalVerdict(st statement.Statement, err error, r verdict.Refusal, forced bool) verdict.Verdict {
	return verdict.Verdict{
		Statement: st.SQL(),
		Table:     qualified(st),
		Forced:    forced,
		Detail:    fmt.Sprintf("the engine cannot run this statement safely: %v; nothing was executed", err),
	}.WithRefusal(r)
}

// budgetVerdict is the refusal for an attempt that exceeded its lock or
// statement budget and was cancelled without executing. online tailors the
// statement-budget advice: a submitted form the plan proved an online idiom
// (a concurrent build, a lone VALIDATE) needs a larger budget, not a
// different strategy, while a blind attempt that ran past its budget is
// doing rewrite work. A refused forced attempt still records the override.
func budgetVerdict(st statement.Statement, budgetErr *executor.BudgetError, forced, online bool) verdict.Verdict {
	cause := verdict.CauseNone
	switch budgetErr.Cause {
	case executor.CauseLock:
		cause = verdict.CauseLockBudget
	case executor.CauseStatement:
		cause = verdict.CauseStatementBudget
	}
	v := verdict.Verdict{
		Statement: st.SQL(),
		Table:     qualified(st),
		Forced:    forced,
	}.WithRefusal(budgetExceededRefusal().WithCause(cause))
	switch budgetErr.Cause {
	case executor.CauseLock:
		v.Attempts = budgetErr.Attempts
		if budgetErr.Attempts > 1 {
			v.Detail = fmt.Sprintf("the lock was not granted within the %s lock budget on any of %d bounded "+
				"attempts: the table is too contended for a blind attempt; nothing was executed",
				budgetErr.Budget, budgetErr.Attempts)
			break
		}
		v.Detail = fmt.Sprintf("the lock was not granted within the %s lock budget: the table is too "+
			"contended right now; nothing was executed", budgetErr.Budget)
	case executor.CauseStatement:
		if online {
			v.Detail = fmt.Sprintf("cancelled after the %s budget: the statement already is the safe online "+
				"idiom — the work needs more time, not a different strategy; retry with a larger budget for "+
				"this step class", budgetErr.Budget)
		} else {
			v.Detail = fmt.Sprintf("cancelled after the %s statement budget: the change does real rewrite work, "+
				"not an in-place catalog change, and needs a copy-and-swap rewrite that pg-sprite does not perform yet. "+
				"If it adds a constraint, ADD CONSTRAINT ... NOT VALID followed by VALIDATE CONSTRAINT avoids the long lock",
				budgetErr.Budget)
		}
	default:
		v.Detail = budgetErr.Error()
	}
	return v
}

// failureVerdict maps an operational execution failure to its failed
// verdict: the executor's stable outcome code, and for a mid-sequence
// failure the failed step and the committed prefix whose state remains.
// It is the machine-readable twin of the returned error — automation
// branches on Code and ExecutedSQL instead of parsing stderr prose. A
// single bounded attempt (the submitted form, forced or not) that fails
// before its COMMIT rolls back, so it carries no step and an empty committed
// prefix; one whose COMMIT did not return success may have landed, and the
// verdict says the outcome is unknown instead.
func failureVerdict(st statement.Statement, err error,
	rep executor.SequenceReport, forced bool) verdict.Verdict {
	v := verdict.Verdict{
		Outcome:   verdict.OutcomeFailed,
		Code:      string(executor.OutcomeCode(err)),
		Statement: st.SQL(),
		Table:     qualified(st),
		Forced:    forced,
		Detail:    "execution failed; nothing committed — a started bounded attempt rolls back",
	}
	unknown := errors.As(err, new(*executor.CommitOutcomeUnknownError))
	leftover, indexFault := indexBuildFaultDetail(err)
	published, _ := errors.AsType[*executor.PublishedColumnError](err)
	waited, _ := errors.AsType[*executor.LockWaitError](err)
	var stepErr *executor.SequenceStepError
	if !errors.As(err, &stepErr) {
		switch {
		case waited != nil:
			v.Detail = "execution failed; nothing committed — " + notAttemptedDetail(waited)
		case unknown:
			v.Detail = fmt.Sprintf("outcome unknown: the COMMIT did not return success, "+
				"so whether the change committed cannot be established from the client — inspect the catalog for %s before retrying",
				v.Table)
		case indexFault:
			v.Detail = leftover
		case published != nil:
			v.Detail = published.Reason() + "; nothing was dropped"
		}
		return v
	}
	v.FailedStep = stepErr.Step
	v.FailedStepSQL = stepErr.SQL
	for _, s := range rep.Steps {
		v.ExecutedSQL = append(v.ExecutedSQL, s.SQL)
	}
	if unknown {
		// The failed step's COMMIT may have landed, so the planner's "a retry
		// resumes from the failed step" contract cannot be assumed: the
		// committed prefix is the steps before it, and the step itself is
		// unknown until the catalog says otherwise.
		v.Detail = fmt.Sprintf("sequence step %d of %d: outcome unknown — the step's COMMIT did not return success, "+
			"so whether the step committed cannot be established from the client; "+
			"the %d earlier steps committed and remain — inspect the catalog for %s before retrying, and do not assume a retry resumes from this step",
			stepErr.Step, stepErr.Total, len(v.ExecutedSQL), v.Table)
		return v
	}
	switch {
	case waited != nil && len(v.ExecutedSQL) > 0:
		v.Detail = fmt.Sprintf("sequence step %d of %d failed; the %d committed steps' state remains — %s",
			stepErr.Step, stepErr.Total, len(v.ExecutedSQL), notAttemptedDetail(waited))
		return v
	case waited != nil:
		v.Detail = fmt.Sprintf("sequence step %d of %d failed; no earlier steps had committed — %s",
			stepErr.Step, stepErr.Total, notAttemptedDetail(waited))
		return v
	case len(v.ExecutedSQL) > 0:
		v.Detail = fmt.Sprintf("sequence step %d of %d failed; the %d committed steps' state remains — the planner sequence's partial-failure contract says how a retry resumes",
			stepErr.Step, stepErr.Total, len(v.ExecutedSQL))
	case indexFault, published != nil:
		v.Detail = fmt.Sprintf("sequence step %d of %d failed; no earlier steps had committed",
			stepErr.Step, stepErr.Total)
	default:
		v.Detail = fmt.Sprintf("sequence step %d of %d failed; no earlier steps had committed — Code names the outcome and any state the failed step itself left",
			stepErr.Step, stepErr.Total)
	}
	if indexFault {
		v.Detail += "; " + leftover
	}
	if published != nil {
		v.Detail += "; " + published.Reason()
	}
	if holderErr, ok := errors.AsType[*executor.LingeringHolderError](err); ok {
		// The step never requested its lock; the detail names the session
		// in the way, as the refusal of a step run as written does.
		v.Detail += "; " + holderErr.Error()
	}
	if errors.Is(err, executor.ErrDetachInterrupted) {
		// The step's own first transaction committed, which the generic
		// wording above denies; the error names the partition and the
		// statement that finishes it.
		v.Detail = fmt.Sprintf("sequence step %d of %d: %v", stepErr.Step, stepErr.Total, stepErr.Err)
	}
	return v
}

// notAttemptedDetail says that a step whose wait outside the lock queue
// ended on its own error never requested its lock, so no attempt of it ran
// to roll back. A desired-state create says the same (createFailureDetail).
func notAttemptedDetail(waited *executor.LockWaitError) string {
	return fmt.Sprintf("the step was not attempted: it ended while waiting outside the lock queue for its lock, so nothing was executed: %v; Code names the outcome", waited.Err)
}

// indexBuildFaultDetail says what a concurrent index build that failed on
// a permanent cause left, for the failed verdict's detail: its code is
// data-fault (the table's rows) or resource-exhausted (the server's
// resources or limits), which name the cause rather than the invalid index
// the build left under the requested name, so the detail names that index
// and how it is removed once the cause is fixed. It reports false for every
// other failure.
func indexBuildFaultDetail(err error) (string, bool) {
	invalidErr, ok := errors.AsType[*executor.InvalidIndexError](err)
	if !ok {
		return "", false
	}
	index := pgx.Identifier{invalidErr.Schema, invalidErr.Index}.Sanitize()
	switch invalidErr.Code() {
	case executor.CodeDataFault:
		return leftoverDetail(invalidErr, rowsViolateIndex("the table's rows", index), "correct the rows", index), true
	case executor.CodeResourceExhausted:
		return leftoverDetail(invalidErr, resourceExhaustedIndex(index), "free the resource or raise the limit", index), true
	default:
		return "", false
	}
}

// leftoverDetail appends to a fault clause what the failed build left under
// the index's name: its proven own leftover blocks a rerun until the fix and
// the drop, and an entry the run could not prove its own is only to be
// inspected.
func leftoverDetail(invalidErr *executor.InvalidIndexError, fault, fix, index string) string {
	if !errors.Is(invalidErr.Cleanup, executor.ErrBuildLeftInvalidIndex) {
		return fault + "; " + unprovenInvalidIndexLeftover
	}
	return fmt.Sprintf("%s; the failed build left the index behind invalid, which blocks a rerun under that name — %s, then DROP INDEX CONCURRENTLY %s and run the change again",
		fault, fix, index)
}

// resourceExhaustedIndex is the clause a resource-exhausted detail of an
// index build leads with: which index's build ran out of a server resource
// or hit a configured limit, and that every rerun fails the same way until
// an operator frees the resource or raises the limit. The server error says
// which resource.
func resourceExhaustedIndex(index string) string {
	return fmt.Sprintf("the server ran out of a resource or hit a configured limit during the concurrent build of index %s, so every rerun fails the same way until the resource is freed or the limit raised", index)
}

// rowsViolateIndex is the clause a data-fault detail of an index build leads
// with: whose rows broke which index, and that every rerun meets the same
// rows until they are corrected.
func rowsViolateIndex(rows, index string) string {
	return fmt.Sprintf("%s violate index %s, so its concurrent build failed and every rerun meets the same rows until they are corrected", rows, index)
}

// unprovenInvalidIndexLeftover is what a failed build's detail says of an invalid
// index under the build's name that the run could not prove its own.
const unprovenInvalidIndexLeftover = "an invalid index remains under that name which the run could not prove its own — inspect it before any removal, see docs/invalid-index-recovery.md"

// WithServerError records on a failed verdict the server error that
// failed it: the SQLSTATE and primary message of the first
// *pgconn.PgError in err's chain, the same text the returned error
// prints. It also records the session that held the table when err
// carries a wait outside the lock queue that ran out with a holder still
// there (lock_holder). A verdict that did not fail is returned unchanged,
// and a failure that was not a server error gets no SQLSTATE. Run and
// RunDesired apply it to their own verdicts; a caller that builds a failed
// verdict itself, such as the CLI's row-security path, applies it after
// classifying refusals.
func WithServerError(v verdict.Verdict, err error) verdict.Verdict {
	if v.Outcome != verdict.OutcomeFailed {
		return v
	}
	v.LockHolder = lockHolder(err)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return v
	}
	v.SQLState = pgErr.Code
	v.ServerError = pgErr.Message
	return v
}

// execRefusal maps an execution failure to its refusal verdict, when the
// failure belongs to the refusal contract rather than the operational-error
// exit: a static admission refusal (decided before anything executed), a
// replica identity re-check that stopped a drop before anything committed,
// a budget cancellation of a non-substituted attempt, or a non-substituted
// attempt that never requested its lock because a transaction held the table
// through the whole wait outside the lock queue. An *InvalidIndexError
// is never a refusal, even when a budget cancellation is buried inside it —
// invalid-index debris is the one outcome that needs an operator, and its
// typed error carries the recovery guidance a budget verdict would conceal.
func execRefusal(st statement.Statement, err error,
	substituted, forced, online bool) (verdict.Verdict, bool) {
	if err == nil {
		return verdict.Verdict{}, false
	}
	if r, ok := admissionRefusal(err); ok {
		return admissionRefusalVerdict(st, err, r, forced), true
	}
	if replicaIdentityRecheckRefused(err) {
		return admissionRefusalVerdict(st, err, verdict.CapabilityBoundary(verdict.ReasonUnsupportedStatement), forced), true
	}
	if _, ok := errors.AsType[*executor.InvalidIndexError](err); ok {
		return verdict.Verdict{}, false
	}
	if holderErr, ok := errors.AsType[*executor.LingeringHolderError](err); ok && !substituted {
		// The step ended before its first attempt, so nothing executed, and
		// the lock it never requested is what the lock budget bounds: the
		// refusal is the lock budget's, naming the transaction in the way.
		return verdict.Verdict{
			Statement:  st.SQL(),
			Table:      qualified(st),
			Forced:     forced,
			Detail:     holderErr.Error() + "; nothing was executed, and the statement runs unchanged once no transaction holds a conflicting lock on the table",
			LockHolder: lockHolder(err),
		}.WithRefusal(budgetExceededRefusal().WithCause(verdict.CauseLockBudget)), true
	}
	var budgetErr *executor.BudgetError
	if !substituted && errors.As(err, &budgetErr) {
		// The blind attempt of the submitted form exceeded a budget and was
		// cancelled without committing — the Phase 1 refusal contract. A
		// forced attempt is bounded by the same budgets: force overrides
		// routing, never the executor's protections.
		return budgetVerdict(st, budgetErr, forced, online), true
	}
	return verdict.Verdict{}, false
}

// replicaIdentityRecheckRefused reports whether the executor's replica
// identity re-check, read again under the table's lock, stopped a native
// drop before anything of the run committed: the drop never ran, so the
// run is refused like the same drop caught at plan time. Past a
// sequence's first step the earlier steps have committed, and the failure
// verdict reports them.
func replicaIdentityRecheckRefused(err error) bool {
	if !errors.Is(err, executor.ErrReplicaIdentityDrop) {
		return false
	}
	var stepErr *executor.SequenceStepError
	if !errors.As(err, &stepErr) {
		return true
	}
	return stepErr.Step == 1
}

// onlineIdiomPlan reports whether the plan proved every operation an online
// idiom (CONCURRENTLY, NOT VALID, VALIDATE): the submitted form already is
// the safe pattern, and running long on a large table is its purpose.
func onlineIdiomPlan(p planner.Plan) bool {
	for _, d := range p.Decisions {
		if d.Reason != planner.ReasonOnlineIdiom {
			return false
		}
	}
	return true
}

// sizeGuardApplies reports whether the size guard protects this run. It
// guards exactly the blind attempt of the submitted form: when the engine
// substituted the planner's safer sequence, or when the plan proved every
// operation an online idiom, long work on a large table is the pattern's
// purpose and the guard would refuse the very tables the pattern serves.
// When every operation is proven catalog-only, what executes cannot
// rewrite or read the table, so its size cannot make a wrong guess
// expensive and there is nothing for the guard to bound.
func sizeGuardApplies(p planner.Plan, substituted bool) bool {
	return !substituted && !onlineIdiomPlan(p) && !planner.ProvenCatalogOnly(p.Decisions)
}
