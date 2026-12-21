package cli

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/suggest"
	"github.com/block/pg-sprite/pkg/verdict"
)

// suggestReportURL is where a rewrite-required refusal's typed guidance
// codes are documented; the docs section links it alongside the diagnostic
// code anchors.
const suggestReportURL = "https://github.com/block/pg-sprite/blob/main/docs/suggest-report.md"

// dryRunTextWidth is the column diagnostic prose wraps at, indent included.
// SQL, URLs, and the plan summary are never wrapped: a statement must stay
// greppable as one line.
const dryRunTextWidth = 74

// writeDryRunText renders the routed dry-run plan in the compiler-diagnostic
// grammar, one labeled entry per finding: the label (severity[code]:) on its
// own line, the content indented beneath it, a blank line between entries.
// The typed reason is the rule code, each code gets a doc anchor, and the
// report closes with a plan summary. Display only — the JSON report is the
// machine contract. The codes are the same typed values the JSON report
// carries, so the prose cross-references automation and
// docs/postgres-online-ddl-reference.md#dry-run-diagnostic-codes.
func writeDryRunText(out io.Writer, pal palette, report plan.Report) error {
	return writeDryRunTextWithCopySwapFlags(out, pal, report, copySwapRunFlags{})
}

// writeDryRunTextWithCopySwapFlags is writeDryRunText for a dry run that
// took copy-and-swap flags: flags is the policy it took, which a plan that
// runs a statement through copy-and-swap names.
func writeDryRunTextWithCopySwapFlags(out io.Writer, pal palette, report plan.Report, flags copySwapRunFlags) error {
	w := &stickyWriter{out: out, pal: pal}
	if report.CommentsRemoved {
		w.diag("note", "", "the submitted statement's comments were removed before it was planned; this is the plan, and the fingerprint, of the statement without them")
	}
	steps, refused := 0, 0
	for i, ps := range report.Statements {
		s, r := writeStatementDiagnostics(w, i+1, ps, "pg-sprite", "", copySwapPreflightRan)
		steps += s
		refused += r
	}
	writeRetypeIgnoredFlags(w, report, flags)
	writeAdvisoryDiagnostics(w, report.Advisories)
	if tableMissing(report) {
		w.diag("error", "table-not-found",
			fmt.Sprintf("the target table %s.%s does not exist — classification fell back to zero facts (the conservative worst case), and running without --dry-run would fail", report.Schema, report.Table))
		w.entry("docs:")
		w.printf("  %s#table-not-found\n", onlineDDLReferenceURL)
	}
	if routesCopySwap(report) && !tableMissing(report) {
		writeCopySwapRunFlags(w, report, flags)
	}
	w.entry("plan:")
	w.printf("  %s — %s, %s to run, %d refused\n", targetText(report),
		countNoun(len(report.Statements), "statement"), countNoun(steps, "step"), refused)
	w.entry("dry-run:")
	w.printf("  nothing was executed\n")
	if refused == 0 && steps > 0 && !tableMissing(report) {
		// The dry run took every flag the run takes, a copy-and-swap's
		// included, so the run is this command line without --dry-run.
		w.entry("apply:")
		w.printf("  re-run without --dry-run\n")
	}
	return w.err
}

// routesCopySwap reports whether the plan runs a statement through the
// copy-and-swap backend.
func routesCopySwap(report plan.Report) bool {
	return slices.ContainsFunc(report.Statements, func(ps plan.Statement) bool {
		return ps.Disposition == router.DispositionExecute && ps.Backend == router.BackendCopyAndSwap
	})
}

// writeDependentHelp writes the manual path for each kind of dependent
// that blocks d. The diagnostic above names only the kind d's reason
// names, so each other kind is introduced by name.
func writeDependentHelp(w *stickyWriter, d planner.Decision) {
	help := func(reason planner.Reason, singular, plural string, names []string, text string) {
		if len(names) == 0 {
			return
		}
		if d.Reason != reason {
			text = "The change is also blocked by " + planner.DependentsPhrase(singular, plural, names) + ". " + text
		}
		w.diag("help", "", text)
	}
	if len(d.DependentViews) > 0 {
		text := d.ViewsHelp()
		if d.Reason != planner.ReasonDependentView {
			text = "The change is also blocked by " + d.ViewsPhrase() + ". " + text
		}
		w.diag("help", "", text)
	}
	help(planner.ReasonDependentPolicy, "policy", "policies", d.DependentPolicies, d.DependentFix.Help("policies"))
	help(planner.ReasonDependentTrigger, "trigger", "triggers", d.DependentTriggers, d.DependentFix.Help("triggers"))
	help(planner.ReasonDependentRule, "rule", "rules", d.DependentRules, d.DependentFix.Help("rules"))
	help(planner.ReasonDependentPublication, "publication", "publications", d.DependentPublications, planner.PublicationHelp(d.Kind))
	help(planner.ReasonDependentGeneratedColumn, "generated column", "generated columns", d.DependentGeneratedColumns, planner.GeneratedColumnHelp)
}

// writeTriggerReads warns of each trigger whose function reads the column
// d changes, which PostgreSQL lets the change break, and notes each whose
// function cannot be checked.
func writeTriggerReads(w *stickyWriter, d planner.Decision) {
	for _, trigger := range d.TriggerReads {
		w.diag("warning", "", fmt.Sprintf("%s — trigger %s reads the column, and PostgreSQL does not stop the change; change the trigger function first, or the trigger fails on every row it fires on", d.Operation, trigger))
	}
	for _, trigger := range d.UncheckedTriggers {
		w.diag("note", "", fmt.Sprintf("trigger %s may read the column; check its function before the change", trigger))
	}
}

// writeSubscriptions warns of the logical replication subscriptions whose
// replication into the table d stops, and notes those whose replication a
// row the publisher sends later can stall. PostgreSQL lets both changes
// run; the subscriber fails only when the publisher's next change arrives.
func writeSubscriptions(w *stickyWriter, d planner.Decision) {
	if len(d.StopsSubscriptions) > 0 {
		w.diag("warning", "", fmt.Sprintf("%s — replication into this table from %s stops on the first change the publisher sends that the table can no longer take; %s",
			d.Operation, planner.DependentsPhrase("subscription", "subscriptions", d.StopsSubscriptions), planner.SubscriptionHelp(d.Kind)))
	}
	if len(d.MayStallSubscriptions) > 0 {
		w.diag("note", "", fmt.Sprintf("%s — replication into this table from %s stops at the first row the publisher sends that breaks the new rule; %s",
			d.Operation, planner.DependentsPhrase("subscription", "subscriptions", d.MayStallSubscriptions), planner.MayStallSubscriptionHelp))
	}
}

// copySwapPreflightRead is what a report's reader knows of the
// copy-and-swap route's preflight for one statement the route runs.
type copySwapPreflightRead int

const (
	// copySwapPreflightNotRun: the report ran no preflight, as diff runs
	// none.
	copySwapPreflightNotRun copySwapPreflightRead = iota
	// copySwapPreflightRan: the dry run ran it under the command's flags
	// against the table as the statement finds it.
	copySwapPreflightRan
	// copySwapPreflightAtRunTime: the dry run ran it under the command's
	// flags against the live table, as the run's admission does, but
	// statements planned before this one change the table first, so the
	// run's reading when it reaches this statement is one only the run can
	// make.
	copySwapPreflightAtRunTime
)

// writeStatementDiagnostics renders one plan statement's labeled entries —
// the statement itself, its refusal, its classifications, guidance, the
// substitution notes, and the docs anchors — and returns the execution
// steps it contributes and how many refusal codes it raised (at most one).
// runner names what executes the plan in the substitution note: the dry-run
// report speaks as the invocation itself ("pg-sprite" — re-run without
// --dry-run), while the diff report never executes and routes execution
// through the migrate front door ("pg-sprite migrate"). desiredTable and
// preflight are as writeExecutionNotes takes them.
func writeStatementDiagnostics(w *stickyWriter, n int, ps plan.Statement, runner, desiredTable string, preflight copySwapPreflightRead) (steps, refused int) {
	w.entry(fmt.Sprintf("statement %d:", n))
	// A server older than PostgreSQL 17 cannot run SET EXPRESSION, so the
	// plan shows the drop and re-add that state the change there.
	w.printf("  %s;\n", refusedStatementSQL(ps))
	codes := writeRefusal(w, ps)
	refused = len(codes) // at most one refusal code per statement
	// Every not-null-without-default column of a statement shares one
	// manual path, printed once after the first of them, except a column
	// whose type makes it NOT NULL, whose path names that type.
	notNullHelped := false
	columnLimitHelped := false
	decisions := ps.Decisions
	if ps.Resumes != nil {
		// The decisions classify the table's current shape, which the run
		// does not route: it resumes the stopped copy-and-swap run, and the
		// resume note below says so.
		decisions = nil
	}
	for _, d := range decisions {
		w.diag(decisionSeverity(ps, d), string(d.Reason),
			fmt.Sprintf("%s — %s", d.Operation, decisionImpactText(ps, d)))
		codes = appendCode(codes, string(d.Reason))
		if d.ReadsInTimeZone != "" {
			w.diag("note", "", fmt.Sprintf("%s converts each stored value in the session time zone %s", d.Operation, d.ReadsInTimeZone))
		}
		writeDependentHelp(w, d)
		writeTriggerReads(w, d)
		writeSubscriptions(w, d)
		if len(d.PartitionKeyTables) > 0 {
			w.diag("help", "", planner.PartitionKeyHelp)
		}
		if d.ConstrainedType != "" {
			w.diag("help", "", planner.ConstrainedTypeHelp(d.ConstrainedType))
		}
		writePublishing(w, d)
		switch {
		case d.Reason != planner.ReasonNotNullWithoutDefault:
		case d.NotNullFromType != "":
			w.diag("help", "", planner.NotNullFromTypeHelp(d.NotNullFromType))
		case !notNullHelped:
			notNullHelped = true
			w.diag("help", "", planner.NotNullWithoutDefaultHelp)
		}
		if d.Reason == planner.ReasonColumnLimit && !columnLimitHelped {
			columnLimitHelped = true
			w.diag("help", "", planner.ColumnLimitHelp(d.ColumnLimit))
		}
		if d.Reason == planner.ReasonTablespaceNotFound {
			w.diag("help", "", planner.TablespaceNotFoundHelp)
		}
		if d.Reason == planner.ReasonTablespaceCreateDenied {
			w.diag("help", "", planner.TablespaceCreateDeniedHelp)
		}
	}
	if ps.Destructive {
		w.diag("warning", "destructive", "this change discards live data or structure")
		codes = appendCode(codes, "destructive")
		for _, note := range keeperNotes(ps) {
			w.diag("note", "", note)
		}
	}
	if unverifiedDecision(ps) {
		w.diag("note", "", "the table was not introspected, so this is the conservative classification; with live facts the same change may classify as cheaper")
	}
	if ps.Guidance != "" {
		// The manual path trails the findings that explain it —
		// compiler style, where help: follows the diagnosis. help is
		// reserved for steps the user runs; a sequence pg-sprite runs
		// itself is a note.
		w.diag("help", string(ps.Guidance), suggest.ManualPath(ps.Guidance))
	}
	if ps.Disposition == router.DispositionExecute {
		steps = writeExecutionNotes(w, ps, runner, desiredTable, preflight)
	}
	if len(codes) > 0 {
		w.entry("docs:")
		for _, c := range codes {
			w.printf("  %s#%s\n", onlineDDLReferenceURL, c)
		}
		if ps.Guidance != "" {
			w.printf("  %s#%s\n", suggestReportURL, ps.Guidance)
		}
	}
	return steps, refused
}

// keeperNotes names the index, key or constraint that keeps what a dropped
// index or constraint gave the table: the uniqueness it enforced, the
// lookups it answered, or the rule it checked. That object is in place before the drop runs,
// either live already or built earlier in the plan. Each name is quoted the
// way PostgreSQL quotes it, so it can be copied into SQL.
func keeperNotes(ps plan.Statement) []string {
	const inPlace = ", and is in place before this drop runs"
	if ps.RuleKeptBy != "" {
		return []string{statement.QuoteIdent(ps.RuleKeptBy) + " checks every row against the same rule" + inPlace}
	}
	unique, lookups := ps.UniquenessKeptBy, ps.LookupsKeptBy
	if unique != "" {
		unique = statement.QuoteIdent(unique)
	}
	if lookups != "" {
		lookups = statement.QuoteIdent(lookups)
	}
	switch {
	case unique != "" && unique == lookups:
		return []string{unique + " keeps the same uniqueness and answers the same lookups" + inPlace}
	case unique != "" && lookups != "":
		return []string{
			unique + " keeps the same uniqueness" + inPlace,
			lookups + " answers the same lookups" + inPlace,
		}
	case unique != "":
		return []string{unique + " keeps the same uniqueness" + inPlace}
	case lookups != "":
		return []string{lookups + " answers the same lookups" + inPlace}
	}
	return nil
}

// tableMissing reports whether the plan's target table was introspected
// and found absent. Unset means not introspected (no single table target),
// which is not a missing table.
func tableMissing(report plan.Report) bool {
	return report.TableExists != nil && !*report.TableExists
}

// writeRefusal emits the leading error diagnostic for a statement execution
// would not run, and returns its rule code; an executable statement emits
// nothing. The refusal leads the statement's diagnostics — compiler style:
// the blocking finding first, its context as notes after.
func writeRefusal(w *stickyWriter, ps plan.Statement) []string {
	switch ps.Disposition {
	case router.DispositionExecute:
		return nil
	case router.DispositionRewriteRequired:
		w.diag("error", "rewrite-required", rewriteRequiredRefusalText(ps))
		return []string{"rewrite-required"}
	case router.DispositionUnavailable:
		w.diag("error", "backend-unavailable", fmt.Sprintf("refused — needs the %s backend (an online shadow-table copy with a cutover), which does not carry this operation yet", ps.Backend))
		return []string{"backend-unavailable"}
	case router.DispositionRefuse:
		reason := ps.Reason
		if reason == verdict.ReasonNone {
			// A planner-level refusal carries no target-fact reason;
			// report the same typed token the run path's refusal verdict
			// uses so both front doors name the refusal identically.
			reason = verdict.ReasonUnsupportedStatement
		}
		w.diag("error", string(reason), "refused — "+refuseText(ps, reason))
		writeRefusalClass(w, ps)
		return []string{string(reason)}
	}
	// An unrecognized disposition is outside this build's contract: refuse
	// loudly rather than guessing what execution would do. No docs entry —
	// a code this build does not know has no anchor to link.
	w.diag("error", "unknown-disposition", fmt.Sprintf("refused — unrecognized disposition %q; treat the statement as not executable", ps.Disposition))
	return nil
}

// rewriteRequiredRefusalText names why a rewrite-required statement will
// not run as written, from the first decision the router could not execute
// as submitted: a rename breaks the application instances still using the
// old name; every other such decision blocks the table and has no online
// replacement the planner could construct.
func rewriteRequiredRefusalText(ps plan.Statement) string {
	for _, d := range ps.Decisions {
		if d.ExecutableAsSubmitted() {
			continue
		}
		if d.Reason == planner.ReasonAppBreakingRename {
			return "refused — breaks every running application instance that still uses the old name the moment it commits; roll the rename out as separate steps the application can follow, or run it as written with --force naming the table, which stays under the --max-table-size guard"
		}
		break
	}
	return "refused — blocks as written and no online replacement could be constructed; rewrite the change as separate online steps and dry-run each one"
}

// writeResumeNote renders the note of a statement that resumes the
// copy-and-swap run stopped on its table, in place of the copy-and-swap
// build the statement would otherwise start.
func writeResumeNote(w *stickyWriter, runner string, resume plan.Resume) {
	w.diag("note", "", runner+" will resume the copy-and-swap run of this statement stopped in phase "+string(resume.Phase)+
		": it carries on from that phase with what the run left standing, whatever the statement routes to against the table's current shape")
}

// writeExecutionNotes renders how an executable statement will run and
// returns the execution steps it contributes. The native backend runs the
// listed SQL — the safer sequence when one was substituted, otherwise the
// statement as written — one step per command. The copy-and-swap backend
// runs no literal SQL the plan can list: the whole shadow-table change is
// one step, and the note tells the operator what that step does and
// whether this preview ran the route's preflight.
//
// desiredTable is the table a desired-state plan converges, or "" for an
// imperative statement. An imperative dry run takes the run's copy-and-swap
// flags and runs the route's preflight under them, so its note says so. For
// a desired-state plan, preflight says what the report knows of the
// preflight: diff runs none, so its note names what the run needs; a
// desired-state dry run runs it once against the live table, as the run's
// admission does, so its note says so, and for a statement the plan changes
// the table before, that the run checks it again at execution time.
// Desired-state execution rejects --block-writes, so a desired plan's note
// points offline mode at migrate --alter instead.
func writeExecutionNotes(w *stickyWriter, ps plan.Statement, runner, desiredTable string, preflight copySwapPreflightRead) int {
	if ps.Backend == router.BackendCopyAndSwap {
		if desiredTable == "" {
			// The imperative dry run ran the route's preflight under the
			// run's own flags, which its copy-and-swap entry names.
			if ps.Resumes != nil {
				writeResumeNote(w, runner, *ps.Resumes)
			} else {
				w.diag("note", "", runner+" will run it as a copy-and-swap: build a shadow table with the change applied, copy the rows into it, verify, then swap the two under a brief lock")
			}
			w.diag("note", "", "this dry run ran the route's preflight under this command's flags — privileges, the table's shape, logical decoding for a live run, free disk — and wrote nothing; the run reads it again before anything executes")
			return 1
		}
		offline := "offline mode, which blocks the table's writes until the swap, runs one statement at a time with pg-sprite migrate --alter --block-writes " + desiredTable
		if preflight != copySwapPreflightNotRun {
			if ps.Resumes != nil {
				writeResumeNote(w, runner, *ps.Resumes)
			} else {
				w.diag("note", "", runner+" will run it as a copy-and-swap: build a shadow table with the change applied, copy the rows into it while streaming live writes, verify, then swap the two under a brief lock ("+offline+")")
			}
			ran := "this dry run ran the route's preflight under this command's flags against the live table — privileges, the table's shape, logical decoding, free disk — as the run does before any planned statement executes, and wrote nothing"
			if preflight == copySwapPreflightAtRunTime {
				w.diag("note", "", ran+"; the statements planned before this one change the table first, so the run checks this statement's preflight again at execution time, against the table they leave, which this dry run cannot read, and refuses it there with those statements already committed when it fails")
				return 1
			}
			w.diag("note", "", ran+"; the run reads it again before this statement executes")
			return 1
		}
		if ps.Resumes != nil {
			writeResumeNote(w, runner, *ps.Resumes)
		} else {
			w.diag("note", "", runner+" will run it as a copy-and-swap: build a shadow table with the change applied, copy the rows into it while streaming live writes, verify, then swap the two under a brief lock (needs --copy-and-swap to open the preview route, --free-disk, and logical decoding on the server; "+offline+")")
		}
		w.diag("note", "", "the route's preflight — free disk, logical decoding, triggers, dependent views, publication membership — is not part of this dry run; the run reads it before anything executes and refuses with nothing run when it fails")
		return 1
	}
	if ps.Execution == planner.ExecutionPartitionedIndexBuild {
		w.diag("note", "", runner+" will build the index partition by partition instead of running the statement: create the parent's index with ON ONLY, build each partition's index concurrently and attach it, and the parent's index turns valid with the last attach")
		w.diag("note", "", "the partitions are listed when the run starts, each step commits on its own, and an interrupted run is resumed by running the same statement again")
		return 1
	}
	if ps.Execution == planner.ExecutionUnfinishedPartitionedIndexDrop {
		w.diag("note", "", "the index is an unfinished partitioned index build's invalid leftover: "+runner+" will drop it only under the table's advisory lock, which a running partitioned build holds, and once no index build runs on the table or any partition")
		w.diag("note", "", "the drop is the plain DROP INDEX in one brief transaction under --lock-timeout and --statement-timeout, holding ACCESS EXCLUSIVE on the table and every partition for the catalog change only, and it removes every partition index attached under the leftover")
		return 1
	}
	if ps.Execution == planner.ExecutionPartitionedKeyBuild {
		w.diag("note", "", runner+" will add the constraint partition by partition instead of running the statement: build each partition's unique index concurrently and give it the constraint with ADD CONSTRAINT ... USING INDEX, then run the parent's ADD CONSTRAINT, which adopts them in one brief transaction that builds nothing")
		w.diag("note", "", "the partitions are listed when the run starts, each step commits on its own, and an interrupted run is resumed by running the same statement again")
		return 1
	}
	if ps.Execution == planner.ExecutionPartitionedForeignKeyBuild {
		w.diag("note", "", runner+" will add the foreign key partition by partition instead of running the statement: give each partition the foreign key NOT VALID and validate it while writes continue, then run the parent's ADD CONSTRAINT, which adopts them in one brief transaction that validates nothing and holds ACCESS EXCLUSIVE on the referenced table")
		w.diag("note", "", "the partitions are listed when the run starts, each step commits on its own, and an interrupted run is resumed by running the same statement again")
		return 1
	}
	if ps.Execution == planner.ExecutionOnlineAttach {
		w.diag("note", "", runner+" will attach the table online instead of running the statement: give it a validated CHECK proving the bound, the parent's CHECKs and NOT NULLs, the parent's indexes built concurrently, and validated foreign keys while writes continue, then run the ATTACH, which scans and builds nothing in one brief transaction")
		if ps.AcceptsDefaultWriteWindow {
			w.diag("warning", "default-write-window", "--accept-default-write-window accepts the write window on the table's DEFAULT partition: from when "+runner+" adds the CHECK that excludes the new partition's bound until the attach commits, writes the DEFAULT partition receives inside that bound fail with SQLSTATE 23514 (check_violation); a run killed after adding that CHECK left it, so the window may already be open now")
		}
		w.diag("note", "", "each step commits on its own, and an interrupted run is resumed by running the same statement again")
		return 1
	}
	if ps.Execution == planner.ExecutionPartitionedRetype {
		w.diag("note", "", runner+" will retype the column online instead of running the statement, so no partition's index is rebuilt under the tree-wide lock: build a copy of each partition's index that reads the column concurrently while writes continue, then retype the column and attach the copies in place of the partitioned indexes, under their names, in one brief transaction that builds no index")
		w.diag("note", "", "this dry run read none of the run's own checks: the table and privilege preflight, the connection the index builds dial, and the shape of each partition's index; the run reads them when it starts, and refuses with nothing built an index whose shape it cannot carry, such as a partition's index with its own storage parameters")
		w.diag("note", "", "a run that stops before its swap commits, including on a shape that appears while the copies build, leaves the column and the indexes unchanged and keeps the copies it built, which running the same statement again reuses; when the swap's COMMIT or the table's lock is lost, its outcome is unknown, so inspect the column's type and the indexes before running it again")
		return 1
	}
	if ps.Execution == planner.ExecutionOnlineCreatePartition {
		w.diag("note", "", runner+" will create the partition online instead of running the statement, so the parent's exclusive lock above is never taken: create the table standalone with the parent's columns, which reads the parent without blocking its reads or writes, then attach it online: give it the parent's indexes built concurrently and validated foreign keys while writes continue, and run the ATTACH, which takes SHARE UPDATE EXCLUSIVE on the parent, leaving its reads and writes running, and scans and builds nothing in one brief transaction")
		w.diag("note", "", "each step commits on its own, and an interrupted run is resumed by running the same statement again")
		return 1
	}
	if substituted(ps) {
		w.diag("note", "", runner+" will run a safer online sequence instead:")
		for n, sql := range ps.ExecSQL {
			w.printf("  %d. %s;\n", n+1, sql)
		}
		if len(ps.ExecSQL) > 1 {
			w.diag("note", "", "each step commits on its own — not transactionally equivalent, and the sequence must not run inside a transaction block")
		} else {
			w.diag("note", "", "the substituted statement commits on its own and must not run inside a transaction block")
		}
	} else {
		w.diag("note", "", "runs as written")
	}
	return len(ps.ExecSQL)
}

// writeRefusalClass emits the refusal's typed class and owner as a note, so
// a human reading the text renderer sees the same routing the JSON report
// carries: whether to wait for a capability, hand the statement to its owner,
// use a safer idiom, fix the environment, or report a bug. A statement the
// plan report leaves unclassified emits nothing rather than a blank class.
func writeRefusalClass(w *stickyWriter, ps plan.Statement) {
	if ps.Class == "" {
		return
	}
	msg := "refusal class: " + string(ps.Class)
	if ps.Owner != "" {
		msg += "; owner: " + string(ps.Owner)
	}
	w.diag("note", "", msg)
}

// decisionSeverity maps one operation's classification to its diagnostic
// severity: note when the submitted form is safe to run, warning when an
// executable statement's submitted form is unsafe as written, and note on
// a refused statement — an app-breaking rename among them — where the
// leading error diagnostic already carries the severity.
func decisionSeverity(ps plan.Statement, d planner.Decision) string {
	if ps.Disposition != router.DispositionExecute {
		return "note"
	}
	if d.Reason == planner.ReasonSaferIdiom {
		return "warning"
	}
	return "note"
}

// appendCode appends a rule code if it is not already present, preserving
// first-seen order so docs lines match diagnostic order.
func appendCode(codes []string, code string) []string {
	if slices.Contains(codes, code) {
		return codes
	}
	return append(codes, code)
}

// writeDocs emits the docs: entry linking each collected reference URL,
// one per line in first-seen order; no entry when nothing was collected.
func writeDocs(w *stickyWriter, urls []string) {
	if len(urls) == 0 {
		return
	}
	w.entry("docs:")
	for _, u := range urls {
		w.printf("  %s\n", u)
	}
}

// unverifiedDecision reports whether any decision was taken without the
// live facts needed to prove a cheaper route.
func unverifiedDecision(ps plan.Statement) bool {
	for _, d := range ps.Decisions {
		if d.Unverified {
			return true
		}
	}
	return false
}

// countNoun renders a count with its singular or plural noun.
func countNoun(n int, noun string) string {
	if n == 1 {
		return fmt.Sprintf("1 %s", noun)
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// targetText names what the plan was derived against: the resolved table
// when the statement has one, and the server version the rules ran under.
func targetText(report plan.Report) string {
	var b strings.Builder
	switch {
	case report.Table != "":
		fmt.Fprintf(&b, "%s.%s", report.Schema, report.Table)
	case report.Type != "":
		fmt.Fprintf(&b, "enum type %s.%s", report.Schema, report.Type)
	case report.Extension != "":
		fmt.Fprintf(&b, "extension %s", report.Extension)
	case report.Sequence != "":
		fmt.Fprintf(&b, "sequence %s.%s", report.Schema, report.Sequence)
	default:
		b.WriteString("no single table target")
	}
	if report.ServerVersion != "" {
		fmt.Fprintf(&b, " (PostgreSQL %s)", displayVersion(report.ServerVersion))
	}
	return b.String()
}

// displayVersion trims a server_version banner ("16.14 (Debian …)") to the
// bare version number for the summary line; the JSON report carries the
// full banner.
func displayVersion(v string) string {
	bare, _, _ := strings.Cut(v, " ")
	return bare
}

// substituted reports whether execution would run something other than the
// submitted statement itself.
func substituted(ps plan.Statement) bool {
	return len(ps.ExecSQL) > 0 && (len(ps.ExecSQL) != 1 || ps.ExecSQL[0] != ps.SQL)
}

// decisionImpactText is impactText for one decision of ps, naming what the
// decision's own facts let it name: a column-limit decision names the table
// at the limit and how many numbers are left. A retype that ps runs as the
// online partitioned retype says what the statement as written would do and
// that the run does not do it, since the note below describes what it does.
func decisionImpactText(ps plan.Statement, d planner.Decision) string {
	if d.Reason == planner.ReasonColumnLimit && d.ColumnLimit != nil {
		return "adds a column to " + planner.ColumnLimitSubject(d.ColumnLimit) +
			"; a dropped column keeps its number until the table is rebuilt"
	}
	if d.Reason == planner.ReasonTypeRewrite && ps.Execution == planner.ExecutionPartitionedRetype {
		return "run as written, the column's new type rebuilds every partition's index on the column under an exclusive lock that blocks reads and writes; pg-sprite retypes it online instead"
	}
	return impactText(d.Reason)
}

// writeRetypeIgnoredFlags notes, for a plan that runs a statement as the
// online partitioned retype and none through copy-and-swap, the
// copy-and-swap flags the dry run took that the run does not use: the
// retype builds no shadow table and lets writes continue, so --block-writes
// does not fence them.
func writeRetypeIgnoredFlags(w *stickyWriter, report plan.Report, flags copySwapRunFlags) {
	retypes := slices.ContainsFunc(report.Statements, func(ps plan.Statement) bool {
		return ps.Disposition == router.DispositionExecute && ps.Execution == planner.ExecutionPartitionedRetype
	})
	if !retypes || routesCopySwap(report) {
		return
	}
	var ignored []string
	if flags.blockWrites != "" {
		ignored = append(ignored, "--block-writes")
	}
	if flags.freeDisk != 0 {
		ignored = append(ignored, "--free-disk")
	}
	if flags.slotLagCeiling != 0 {
		ignored = append(ignored, "--slot-lag-ceiling")
	}
	if flags.keepOld {
		ignored = append(ignored, "--keep-old")
	}
	if flags.restart != "" {
		ignored = append(ignored, "--restart")
	}
	if len(ignored) == 0 {
		return
	}
	w.diag("note", "", "the online partitioned retype does not use "+strings.Join(ignored, ", ")+
		", which apply to a copy-and-swap: it builds no shadow table, and writes to the table continue while it builds the index copies")
}

// impactText renders what running an operation's submitted form does to
// the table, keyed by the planner's typed reason. An unknown reason renders
// as itself: the typed value is the contract, the prose is display only.
// The wording claims only what holds for every operation the reason covers;
// per-operation lock detail lives in docs/postgres-online-ddl-reference.md.
func impactText(r planner.Reason) string {
	switch r {
	case planner.ReasonMetadataOnly:
		return "a brief catalog-only change; takes a short exclusive lock but does not scan or rewrite the table"
	case planner.ReasonOnlineIdiom:
		return "already the safe online form; does not block the table while it runs"
	case planner.ReasonFastDefault:
		return "the catalog stores the default (fast default); no table scan or rewrite"
	case planner.ReasonBinaryCoercible:
		return "PostgreSQL relabels the type in place; no table rewrite"
	case planner.ReasonSaferIdiom:
		return "holds a blocking lock on the table for the whole operation — writes (and for some forms reads) wait until it finishes"
	case planner.ReasonAppBreakingRename:
		return "the rename itself is a brief catalog change, but every query still using the old name fails the moment it commits"
	case planner.ReasonVolatileDefault:
		return "a default computed for every row forces a full table rewrite under an exclusive lock that blocks reads and writes"
	case planner.ReasonGeneratedStored:
		return "computing the stored column forces a full table rewrite under an exclusive lock that blocks reads and writes"
	case planner.ReasonTypeRewrite:
		return "the column's new type forces a full table rewrite, or a rebuild of every index on the column (every partition's, on a partitioned table), under an exclusive lock that blocks reads and writes"
	case planner.ReasonRelocation:
		return "physically moves the table's storage: rewrite-scale I/O under an exclusive lock that blocks reads and writes"
	case planner.ReasonNoOnlineForm:
		return "blocks as written, and PostgreSQL has no online form of it on this table"
	case planner.ReasonPartitionParentLock:
		return "takes a brief exclusive lock on the partitioned parent, briefly blocking access to every partition"
	case planner.ReasonReplicaIdentity:
		return "drops what the table's replica identity keys on; UPDATE and DELETE on the table fail while a publication publishes them"
	case planner.ReasonDependentView:
		return "changes a column a view reads; PostgreSQL refuses this until the view is dropped or redefined"
	case planner.ReasonDependentPolicy:
		return "changes a column a row-level security policy reads; PostgreSQL refuses this until the policy is dropped"
	case planner.ReasonDependentTrigger:
		return "changes a column a trigger's UPDATE OF list or WHEN condition names; PostgreSQL refuses this until the trigger is dropped"
	case planner.ReasonDependentRule:
		return "changes a column a rewrite rule reads; PostgreSQL refuses this until the rule is dropped"
	case planner.ReasonDependentPublication:
		return "changes a column a publication's column list or row filter names; PostgreSQL refuses this until the publication stops naming it"
	case planner.ReasonDependentGeneratedColumn:
		return "changes a column a generated column reads; PostgreSQL refuses this until the generated column is dropped, except that PostgreSQL 14 drops the generated column along with a dropped column"
	case planner.ReasonPartitionKey:
		return "changes a partition key column; PostgreSQL never retypes or drops one"
	case planner.ReasonNotNullWithoutDefault:
		return "adds a NOT NULL column with no default to a table that holds rows; PostgreSQL refuses this because every existing row would hold NULL"
	case planner.ReasonColumnLimit:
		return "adds a column to a table that has used all of PostgreSQL's column numbers; a dropped column keeps its number until the table is rebuilt"
	case planner.ReasonTablespaceNotFound:
		return "names a tablespace the server does not have; PostgreSQL refuses this"
	case planner.ReasonTablespaceCreateDenied:
		return "names a tablespace the connected role holds no CREATE privilege on; PostgreSQL refuses this"
	case planner.ReasonCascadingDrop:
		return "CASCADE also drops the views, row-level security policies, and other tables' foreign keys that depend on it; drop those explicitly and resubmit without CASCADE"
	case planner.ReasonUnsupportedOperation:
		return "pg-sprite does not recognize this operation and will not run it"
	}
	return string(r)
}

// verdictText renders the target-fact refusal cause a dry run can carry.
// An unknown reason renders as itself: the typed value is the contract,
// the prose is display only.
func verdictText(r verdict.Reason) string {
	switch r {
	case verdict.ReasonUnsupportedPartitionedParent:
		return "the target is a partitioned table and this operation is not supported on partitioned parents"
	case verdict.ReasonDeclarativeForeignKey:
		return "desired-state apply does not drop this foreign key. " +
			"If the file changes it under the same name on a partitioned table, the drop would leave writes checked against no key until the new one is added, so declare the changed key under a new name; " +
			"if the plan also retypes a column, or drops one beside an added column that may rewrite the table, it would drop this key before adding the new one, so apply the column change on its own first, then the foreign key change; " +
			"if a desired file cannot declare it, since it references another schema or its own table through a standalone unique index, run the statement with pg-sprite migrate --alter to remove it"
	case verdict.ReasonForeignKeyRefused:
		return "this run refuses foreign keys (--refuse-foreign-keys), and this statement adds one. Remove the foreign key from the desired file"
	default:
		return string(r)
	}
}

// foreignKeyRefusalText names the one remedy for a refused foreign-key drop
// when the refusal's cause says which kind of drop it is, and every remedy when
// it does not, as for a report from an older version that carries no cause.
func foreignKeyRefusalText(cause verdict.Cause) string {
	switch cause {
	case verdict.CauseChangedForeignKey:
		return "desired-state apply does not drop this foreign key: the file changes it under the same name on a partitioned table, " +
			"which would leave writes checked against no key until the new one is added, so declare the changed key under a new name"
	case verdict.CauseColumnFirstForeignKey:
		return "desired-state apply does not drop this foreign key: the plan changes a column too, so it would drop this key before adding the new one, " +
			"and writes in between would be checked against no key. Apply the column change on its own first, then the foreign key change"
	case verdict.CauseUndeclarableForeignKey:
		return "desired-state apply does not drop this foreign key: a desired file cannot declare it, since it references another schema or its own table through a standalone unique index, " +
			"so to remove it, run the statement with pg-sprite migrate --alter"
	default:
		return verdictText(verdict.ReasonDeclarativeForeignKey)
	}
}

// refuseText renders a refusal's cause. A planner-level refusal
// (unsupported-statement) names the refused operation when the decisions
// carry one, mirroring the run path's refusal verdict detail; target-fact
// refusals render their verdictText.
func refuseText(ps plan.Statement, r verdict.Reason) string {
	if r == verdict.ReasonUnsupportedPartitionedParent && ps.Kind == schemadiff.ChangeDropIndex &&
		ps.Execution == planner.ExecutionBlockingIndexDrop {
		return "PostgreSQL has no concurrent drop for an index of a partitioned table; the drop is this plain DROP INDEX, " +
			"which takes ACCESS EXCLUSIVE on the parent, every partition, and every partition's index — a run takes it " +
			"only with --expect-fingerprint, --allow-destructive and --accept-blocking naming the table, and an explicit " +
			"--statement-timeout longer than --lock-timeout"
	}
	if r == verdict.ReasonUnsupportedPartitionedParent && ps.Kind == schemadiff.ChangeDropIndex {
		return "PostgreSQL has no concurrent drop for an index of a partitioned table; the drop is this plain DROP INDEX, " +
			"which takes ACCESS EXCLUSIVE on the parent, every partition, and every partition's index — run it with " +
			"pg-sprite migrate --alter, --accept-blocking, and --allow-destructive naming the table"
	}
	if r == verdict.ReasonDeclarativeForeignKey {
		return foreignKeyRefusalText(ps.RefusalCause)
	}
	if r != verdict.ReasonUnsupportedStatement && !routeRefused(ps, r) {
		return verdictText(r)
	}
	if ps.Kind == schemadiff.ChangeSetGeneratedExpression {
		return "changing a stored generated column's expression recomputes every row under an exclusive lock " +
			"that blocks reads and writes; there is no online path for it, so this change is shown for review only. " +
			"SET EXPRESSION needs PostgreSQL 17 or later; before that, the only path is to drop and re-add the column, " +
			"which also drops its indexes"
	}
	d, ok := firstRefusal(ps)
	if !ok {
		return "the planner knows no safe path for this statement"
	}
	if d.Reason == planner.ReasonDependentView {
		return d.Operation + " changes a column read by " + d.ViewsPhrase() +
			", and PostgreSQL refuses to retype or drop a column while a view reads it"
	}
	if d.Reason == planner.ReasonDependentPolicy {
		return d.Operation + " changes a column read by " + planner.DependentsPhrase("policy", "policies", d.DependentPolicies) +
			", and PostgreSQL refuses to retype or drop a column while a policy reads it"
	}
	if d.Reason == planner.ReasonDependentTrigger {
		return d.Operation + " changes a column named by " + planner.DependentsPhrase("trigger", "triggers", d.DependentTriggers) +
			", and PostgreSQL refuses to retype or drop a column while a trigger's UPDATE OF list or WHEN condition names it"
	}
	if d.Reason == planner.ReasonDependentRule {
		return d.Operation + " changes a column read by " + planner.DependentsPhrase("rule", "rules", d.DependentRules) +
			", and PostgreSQL refuses to retype or drop a column while a rule reads it"
	}
	if d.Reason == planner.ReasonDependentPublication {
		return d.Operation + " changes a column named by " + planner.DependentsPhrase("publication", "publications", d.DependentPublications) +
			", and PostgreSQL refuses to retype or drop a column while a publication's column list or row filter names it"
	}
	if d.Reason == planner.ReasonDependentGeneratedColumn {
		return d.Operation + " changes a column read by " +
			planner.DependentsPhrase("generated column", "generated columns", d.DependentGeneratedColumns) +
			", and PostgreSQL refuses to retype or drop a column while a generated column reads it, except that PostgreSQL 14 drops the generated column along with a dropped column"
	}
	if d.Reason == planner.ReasonPartitionKey {
		return d.Operation + " changes a column in the partition key of " + strings.Join(d.PartitionKeyTables, ", ") +
			", and PostgreSQL never retypes or drops a partition key column"
	}
	if d.Reason == planner.ReasonNotNullWithoutDefault {
		return d.Operation + " adds a NOT NULL column with no default to a table that holds rows, " +
			"and PostgreSQL refuses it because every existing row would hold NULL"
	}
	if d.Reason == planner.ReasonColumnLimit {
		return d.Operation + " adds a column to " + planner.ColumnLimitSubject(d.ColumnLimit) +
			", and a dropped column keeps its number until the table is rebuilt"
	}
	if d.Reason == planner.ReasonTablespaceNotFound {
		return d.Operation + " names a tablespace the server does not have, and PostgreSQL refuses it"
	}
	if d.Reason == planner.ReasonTablespaceCreateDenied {
		return d.Operation + " names a tablespace the connected role holds no CREATE privilege on, and PostgreSQL refuses it"
	}
	return "the planner knows no safe path for " + d.Operation
}

// routeRefused reports whether r is the reason of the refusal the planner's
// refused operations are keyed on (plan.RoutedRefusal), so that
// operation's decision explains it, as it does for insufficient-privileges
// on a tablespace the role may not name.
func routeRefused(ps plan.Statement, r verdict.Reason) bool {
	return plan.FirstRefusedReason(ps.Decisions) != "" && plan.RoutedRefusal(ps.Decisions).Reason() == r
}

// firstRefusal returns the first decision the planner refused — the same
// decision the run path's refusal verdict explains in its detail.
func firstRefusal(ps plan.Statement) (planner.Decision, bool) {
	for _, d := range ps.Decisions {
		if d.Route == planner.RouteRefuse {
			return d, true
		}
	}
	return planner.Decision{}, false
}

// stickyWriter accumulates the first write error so the renderer reads as
// layout, not error plumbing. Its palette styles the entry labels; the
// zero palette renders plain text.
type stickyWriter struct {
	out     io.Writer
	pal     palette
	err     error
	started bool
}

func (w *stickyWriter) printf(format string, args ...any) {
	if w.err != nil {
		return
	}
	if _, err := fmt.Fprintf(w.out, format, args...); err != nil {
		w.err = fmt.Errorf("write plan: %w", err)
	}
}

// entry starts a labeled structural entry (statement N:, plan:, docs:,
// name:line:column:): the label alone on its own line in the structural
// style, a blank line separating it from the previous entry. The caller
// writes the entry's content indented beneath it.
func (w *stickyWriter) entry(label string) {
	w.entryStyled(w.pal.bold(label))
}

// entryStyled starts a labeled entry whose label is already styled.
func (w *stickyWriter) entryStyled(label string) {
	if w.started {
		w.printf("\n")
	}
	w.started = true
	w.printf("%s\n", label)
}

// diag writes one diagnostic entry: the "severity[code]:" label (or
// "severity:" when there is no code) on its own line in the severity's
// color, the message wrapped at dryRunTextWidth and indented two spaces
// beneath it.
func (w *stickyWriter) diag(severity, code, message string) {
	label := severity + ":"
	if code != "" {
		label = fmt.Sprintf("%s[%s]:", severity, code)
	}
	w.entryStyled(w.pal.severity(severity, label))
	for _, line := range wrapWords(message, dryRunTextWidth-2) {
		w.printf("  %s\n", line)
	}
}

// wrapWords greedily wraps text into lines of at most width columns,
// breaking only between words. A word longer than width gets its own
// overlong line rather than being split.
func wrapWords(text string, width int) []string {
	var lines []string
	var line strings.Builder
	lineLen := 0
	for word := range strings.FieldsSeq(text) {
		wordLen := utf8.RuneCountInString(word)
		if lineLen > 0 && lineLen+1+wordLen > width {
			lines = append(lines, line.String())
			line.Reset()
			lineLen = 0
		}
		if lineLen > 0 {
			line.WriteByte(' ')
			lineLen++
		}
		line.WriteString(word)
		lineLen += wordLen
	}
	if lineLen > 0 {
		lines = append(lines, line.String())
	}
	return lines
}

// writePublishing warns when d sends logical replication subscribers a
// column or a table they may not have yet, naming the publications that
// send it and the slots that may be reading them.
func writePublishing(w *stickyWriter, d planner.Decision) {
	if len(d.ReplicatingPublications) == 0 {
		return
	}
	publications := planner.DependentsPhrase("publication", "publications", d.ReplicatingPublications)
	slots := planner.DependentsPhrase("pgoutput slot", "pgoutput slots", d.ReplicationSlots)
	what := fmt.Sprintf("%s sends this column to logical replication, which %s may be reading; a subscriber without the column stops at the first change that carries it",
		publications, slots)
	if d.Kind == statement.OpCreateTable {
		what = fmt.Sprintf("%s publishes every new table in this schema, which %s may be reading; a subscriber without the table stops at the first change to it",
			publications, slots)
	}
	w.diag("warning", "", fmt.Sprintf("%s — %s, halting every table in its subscription; %s", d.Operation, what, planner.PublishingHelp(d.Kind)))
}
