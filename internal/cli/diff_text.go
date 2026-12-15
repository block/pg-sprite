package cli

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/schemadiff"
)

// invalidIndexRunbookURL is where an advisory about an unfinished index
// build sends the operator: the runbook that proves an entry abandoned
// before removing it.
const invalidIndexRunbookURL = "https://github.com/block/pg-sprite/blob/main/docs/invalid-index-recovery.md"

// rowTypeChangeGuideURL is where an advisory about a column change sends the
// operator: what the application's prepared statements see after it, which
// drivers prepare again on their own, and how to avoid the error.
const rowTypeChangeGuideURL = "https://github.com/block/pg-sprite/blob/main/docs/cli.md#what-the-application-sees-after-a-column-change"

// writeDiffText renders the derived convergence plan in the same
// compiler-diagnostic grammar as the dry-run report: one labeled entry per
// finding, the typed reason as the rule code, doc anchors, and a closing
// plan summary. Display only — the JSON report is the machine contract, and
// --sql prints the plan as an executable script (writePlanText). The same
// renderer serves migrate --desired --dry-run, which framing marks, so the
// closing entry says which command executed nothing. The framing differs
// from the imperative dry-run report where the semantics differ: execution
// is routed through migrate --desired with the file framing names,
// and a missing table is the greenfield case — the plan creates the table
// from the full desired schema — not an error, unless the create path
// refuses a statement's shape, in which case the leading note says so
// instead of promising a create the refusal beneath it withdraws. A
// greenfield statement the create path refused by shape carries the typed
// cause on the plan, and the renderer prints its description as a trailing
// note on the refused statement — the executor's explanation, which the
// typed reason alone does not carry. The plan's advisories — the invalid
// indexes the diff observed and declined to drop, and the columns whose
// change fails the application's prepared statements — render as warnings
// after the statements, with the typed kind as the rule code, so an empty
// plan over a table carrying debris never reads as converged. framing.preflight
// is the copy-and-swap policy a desired-state dry run ran the route's
// preflight under, once against the live table as the run's admission
// does, or nil when none ran, as for diff; with it, each copy-and-swap
// statement says whether that reading is the one the run makes when it
// reaches the statement — it is not once a statement planned before it
// changes the table — and the policy is named as the imperative dry run
// names it.
func writeDiffText(out io.Writer, pal palette, report plan.Report, framing diffFraming) error {
	preflight := framing.preflight
	w := &stickyWriter{out: out, pal: pal}
	if tableMissing(report) {
		if report.Disposition == router.DispositionExecute {
			w.diag("note", "", fmt.Sprintf("the table %s.%s does not exist — the plan creates it from the full desired schema", report.Schema, report.Table))
		} else {
			w.diag("note", "", fmt.Sprintf("the table %s.%s does not exist — the plan is the full desired schema, and a statement in it is refused, so nothing would be created", report.Schema, report.Table))
		}
	}
	if len(report.Statements) == 0 {
		writeAdvisoryDiagnostics(w, report.Advisories)
		w.entry("plan:")
		switch {
		case report.Type != "" && len(report.Advisories) == 0:
			w.printf("  %s — no changes; the live type carries every label the file lists\n", targetText(report))
		case report.Type != "":
			w.printf("  %s — no changes; the live type carries every label the file lists and keeps %s the file no longer lists\n",
				targetText(report), countNoun(len(report.Advisories), "label"))
		case report.Extension != "":
			w.printf("  %s — no changes; the extension is installed with every attribute the file declares\n", targetText(report))
		case report.Sequence != "":
			w.printf("  %s — no changes; the live sequence holds every parameter the file declares\n", targetText(report))
		case len(report.Advisories) == 0:
			w.printf("  %s — no changes; the live table matches the desired schema\n", targetText(report))
		case partitionAdvisories(report.Advisories):
			w.printf("  %s — no changes to run; the live table has every partition the file declares and %s the plan leaves alone\n",
				targetText(report), countNoun(len(report.Advisories), "partition difference"))
		default:
			w.printf("  %s — no changes to run; the live table carries %s the plan leaves alone\n",
				targetText(report), countNoun(len(report.Advisories), "unfinished index build"))
		}
		return w.err
	}
	steps, refused := 0, 0
	for i, ps := range report.Statements {
		s, r := writeStatementDiagnostics(w, i+1, ps, "pg-sprite migrate", report.Schema+"."+report.Table, desiredPreflightRead(preflight, i))
		steps += s
		refused += r
		if ps.Cause != "" {
			w.diag("note", "", "the create path refuses this statement: "+ps.Cause.Description())
		}
	}
	writeAdvisoryDiagnostics(w, report.Advisories)
	if preflight != nil && routesCopySwap(report) && !tableMissing(report) {
		writeCopySwapRunFlags(w, report, *preflight)
	}
	w.entry("plan:")
	w.printf("  %s — %s, %s to run, %d refused\n", targetText(report),
		countNoun(len(report.Statements), "statement"), countNoun(steps, "step"), refused)
	if fingerprint := pinFingerprint(report); fingerprint != "" {
		w.entry("fingerprint:")
		w.printf("  %s\n", fingerprint)
	}
	args := framing.desiredArgs(report)
	if framing.dryRun {
		w.entry("dry-run:")
		w.printf("  nothing was executed\n")
		w.entry("sql:")
		w.printf("  pg-sprite diff %s --sql\n", args)
		w.printf("  prints the plan as an executable SQL script\n")
	} else {
		w.entry("diff:")
		w.printf("  nothing was executed\n")
		w.entry("sql:")
		w.printf("  re-run with --sql to print the plan as an executable SQL script\n")
	}
	if refused > 0 || steps == 0 {
		return w.err
	}
	if preflight != nil {
		// The dry run admitted the plan under the run's own copy-and-swap
		// flags, so the run is this command line without --dry-run.
		w.entry("apply:")
		w.printf("  re-run without --dry-run\n")
		return w.err
	}
	if refusal, ok := refusedEvenWhenPinned(report, true); !ok {
		// No acknowledgement lets a run execute this plan, so the report
		// gives the run's refusal rather than a command it refuses.
		w.diag("note", "", "no run accepts this plan as it stands: "+refusal.Detail)
		return w.err
	}
	writeDesiredApply(w, report, args)
	return w.err
}

// writeDesiredApply points at the command that executes the plan: migrate
// --desired with the file and the flags the plan was derived under, pinned
// to the printed fingerprint, which runs the whole plan in order and plans
// again to confirm convergence — for a missing table too, which it creates.
// The command line is never wrapped, so it can be copied whole. The flags
// that acknowledge something — a drop, the preview copy-and-swap route — are
// named in prose rather than added to the command, so running it never makes
// that decision for the reader.
func writeDesiredApply(w *stickyWriter, report plan.Report, args string) {
	command := "pg-sprite migrate " + args
	fingerprint := pinFingerprint(report)
	if fingerprint != "" {
		command += " --expect-fingerprint " + fingerprint
	}
	w.entry("apply:")
	w.printf("  %s\n", command)
	text := "runs the plan in order, refusing blocking forms and substituting safer online sequences, then plans again to confirm nothing is left"
	if fingerprint != "" {
		text += "; the pin refuses, executing nothing, a plan that changed since this review"
	}
	if hasDestructive(report) {
		text += fmt.Sprintf("; the plan discards live structure, so the run also needs --allow-destructive %s — review the drops above first", shellWord(report.Schema+"."+report.Table))
	}
	if routesCopySwap(report) {
		text += "; a copy-and-swap statement also needs --copy-and-swap, which opens the preview route, and --free-disk SIZE, the free space on the table's volume"
	}
	for _, line := range wrapWords(text, dryRunTextWidth-2) {
		w.printf("  %s\n", line)
	}
}

// diffFraming is what the text report knows of the command that derived
// it: the desired file as the reader passed it, the foreign key schemas the
// plan was allowed, whether the report is a migrate --desired --dry-run
// preview rather than a diff, and the copy-and-swap policy such a dry run
// ran the route's preflight under, or nil when none ran.
type diffFraming struct {
	desired           string
	foreignKeySchemas []string
	dryRun            bool
	preflight         *copySwapRunFlags
}

// desiredArgs is the --schema, --desired, and schema-resolution flags that
// derive the same plan again. The extension schemas come from the report,
// since its fingerprint covers them.
func (f diffFraming) desiredArgs(report plan.Report) string {
	args := []string{"--schema", shellWord(report.Schema), "--desired", shellWord(f.desired)}
	if len(report.ExtensionSchemas) > 0 {
		args = append(args, "--extension-schema", shellWord(strings.Join(report.ExtensionSchemas, ",")))
	}
	if len(f.foreignKeySchemas) > 0 {
		args = append(args, "--foreign-key-schema", shellWord(strings.Join(f.foreignKeySchemas, ",")))
	}
	return strings.Join(args, " ")
}

// shellWord returns s as one POSIX shell word: as is when every character
// is safe unquoted, otherwise single-quoted with each embedded quote
// closed, escaped, and reopened.
func shellWord(s string) string {
	if s != "" && strings.IndexFunc(s, shellUnsafe) == -1 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// shellUnsafe reports whether r needs quoting in a POSIX shell word: every
// rune but an ASCII letter, a digit, or one of a few punctuation marks the
// shell gives no meaning.
func shellUnsafe(r rune) bool {
	if r < utf8.RuneSelf && (unicode.IsLetter(r) || unicode.IsDigit(r)) {
		return false
	}
	return !strings.ContainsRune("_-./:@%+=,", r)
}

// desiredPreflightRead is what the report knows of the copy-and-swap
// route's preflight for the desired plan's statement at index i, given the
// policy a dry run ran it under, or nil when none ran. Every statement of a
// desired plan is on the one table it converges, so any statement planned
// before i changes the table the run's own reading at i sees.
func desiredPreflightRead(preflight *copySwapRunFlags, i int) copySwapPreflightRead {
	if preflight == nil {
		return copySwapPreflightNotRun
	}
	if i > 0 {
		return copySwapPreflightAtRunTime
	}
	return copySwapPreflightRan
}

// writeAdvisoryDiagnostics renders each plan advisory as a warning whose
// rule code is the typed kind, followed by one docs entry pointing at the
// invalid-index runbook when an advisory is about an invalid index, and at
// the guide to what the application sees when one is about a column change.
// A warning, not an error: the plan stays executable and the diff's exit
// code is unchanged — the operator is being told what the plan will not do,
// or what it does outside the table.
func writeAdvisoryDiagnostics(w *stickyWriter, advisories []schemadiff.Advisory) {
	var docs []string
	for _, a := range advisories {
		w.diag("warning", string(a.Kind), a.Subject()+" "+a.Kind.Description())
		if url := advisoryDocsURL(a.Kind); url != "" && !slices.Contains(docs, url) {
			docs = append(docs, url)
		}
	}
	if len(docs) == 0 {
		return
	}
	w.entry("docs:")
	for _, url := range docs {
		w.printf("  %s\n", url)
	}
}

// advisoryDocsURL is the page an advisory of kind sends the operator to, or
// "" for a kind whose description is the whole answer.
func advisoryDocsURL(kind schemadiff.AdvisoryKind) string {
	switch {
	case kind.IsInvalidIndex():
		return invalidIndexRunbookURL
	case kind == schemadiff.AdvisoryRowTypeChange:
		return rowTypeChangeGuideURL
	}
	return ""
}

// partitionAdvisories reports whether every advisory is about a partition
// of a desired partitions file's parent.
func partitionAdvisories(advisories []schemadiff.Advisory) bool {
	for _, a := range advisories {
		if !a.Kind.IsPartition() {
			return false
		}
	}
	return len(advisories) > 0
}

// diffRefused reports whether the derived plan contains any statement
// execution would refuse. The diff exits with the refusal code in that
// case — the same contract the dry run uses — so CI can gate on the diff
// without parsing the report. A missing table does not refuse: for diff it
// is the greenfield case, and the plan is the full desired schema.
func diffRefused(report plan.Report) bool {
	return report.Disposition != router.DispositionExecute
}

// pinFingerprint is the fingerprint the text output prints: the pin a
// migrate --desired run takes to execute exactly this plan, which a plan that
// drops live structure needs. A dry run's refused preview of such a plan has
// a fingerprint of its own that no run executes, so the text prints the
// plan's, which a run accepts.
func pinFingerprint(report plan.Report) string {
	if report.PinnableFingerprint != "" {
		return report.PinnableFingerprint
	}
	return report.Fingerprint
}
