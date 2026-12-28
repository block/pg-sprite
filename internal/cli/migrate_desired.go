package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/diffplan"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

func (c *MigrateCmd) validateInput() error {
	if c.DropTable != "" {
		return c.validateDropTableInput()
	}
	if (c.Alter == "") == (c.Desired == "") {
		return errors.New("provide exactly one of --alter, --desired, or --drop-table")
	}
	if c.Desired == "" && c.ExpectFingerprint != "" {
		return errors.New("--expect-fingerprint requires --desired or --drop-table: it pins a reviewed plan, and --alter runs one statement with no plan to pin")
	}
	if c.Desired != "" {
		if c.Force != "" {
			return errors.New("--force cannot be combined with --desired")
		}
		if c.AcceptBlocking != "" && (c.ExpectFingerprint == "" || c.AllowDestructive == "") {
			return errors.New("--accept-blocking with --desired requires --expect-fingerprint and --allow-destructive: it accepts the blocking lock " +
				"of a reviewed plan's drop of a partitioned table's index, and nothing else; review the plan with diff --desired, then pass its fingerprint")
		}
		if c.Restart != "" {
			return errors.New("--restart cannot be combined with --desired: the plan, not the operator, decides which run the acknowledgement would discard; run the stopped statement with migrate --alter --copy-and-swap --restart instead")
		}
		if c.AllowDestructive != "" && c.ExpectFingerprint == "" {
			return errors.New("--allow-destructive with --desired requires --expect-fingerprint: a destructive plan runs only when the run pins the reviewed plan; review it with diff --desired, then pass its fingerprint")
		}
		if c.AcceptDefaultWriteWindow != "" {
			return errors.New("--accept-default-write-window cannot be combined with --desired: a desired partitions plan refuses to create a partition beside a DEFAULT partition, so no plan opens the window")
		}
		if c.BlockWrites != "" {
			return errors.New("--block-writes cannot be combined with --desired: the plan, not the operator, decides how many copies would block the table's writes; run each statement with migrate --alter --block-writes instead")
		}
	}
	return nil
}

// desiredOptions is the run policy for a desired-state run. Its destructive
// and accept-blocking acknowledgements travel on the request, bound to the
// pinned plan, never in the policy, which desired-state execution rejects
// them from.
func (c *MigrateCmd) desiredOptions(logger *slog.Logger) migrate.Options {
	opts := c.options(logger)
	opts.AllowDestructive = ""
	opts.AcceptBlocking = ""
	return opts
}

// previewDesiredPlan returns the plan a desired-state dry run prints. A plan
// that discards live structure is previewed as refused, as a run refuses it,
// unless the dry run carries the pin and the acknowledgement the run needs.
// For a refusal it also returns the fingerprint a run must pin, which is not
// the refused preview's own.
func (c *MigrateCmd) previewDesiredPlan(report plan.Report) (preview plan.Report, pinnable string) {
	if !hasDestructive(report) {
		return report, ""
	}
	if c.liftsDestructiveRefusal(report) {
		return report, ""
	}
	plan.RefuseDestructive(&report)
	return report, report.PinnableFingerprint
}

// previewDesired is a desired-state dry run's admission and preview. A plan
// the run's plan admission accepts, under the dry run's pin and
// acknowledgement, next meets the closed copy-and-swap route's refusal of a
// plan that routes a statement there without --copy-and-swap, then the
// route's preflight under the run's --free-disk and --slot-lag-ceiling,
// which the run makes once against the live table and the dry run makes
// the same way, writing nothing, and then the partitioned key build's
// catalog refusals and the partitioned foreign key build's checks of the
// referenced table and the partition tree, which the run reads at admission
// before anything executes, and then a copy-and-swap run stopped on the
// table, which the plan's first statement meets; the dry run prints any such
// refusal or stop as the run's result, and refuses an empty plan over a
// stopped run as the run does. A plan whose first statement is the stopped
// run's own is previewed with that statement marked as the resume the run
// makes (markDesiredResume). Every other plan is previewed by
// writeDesiredPreview, which reports plan admission's refusals as the run
// would.
func (c *MigrateCmd) previewDesired(ctx context.Context, pool *pgxpool.Pool, out io.Writer, report plan.Report) error {
	if err := migrate.CheckDesiredAllowDestructiveTable(c.AllowDestructive, report); err != nil {
		return err
	}
	if len(report.Statements) == 0 {
		// The run refuses an empty plan for a table a copy-and-swap run is
		// stopped on before it checks the pin, and so does the dry run.
		stopped, err := migrate.ReadStoppedRun(ctx, pool, report.Schema, report.Table)
		if err != nil {
			return err
		}
		refusal, refused, err := migrate.AdmitPlanStoppedRun(report, stopped)
		if err != nil {
			return err
		}
		if refused {
			return c.finishDesired(out, refusal, nil)
		}
	}
	req := migrate.DesiredRequest{ExpectedFingerprint: c.ExpectFingerprint, AllowDestructive: c.AllowDestructive}
	preflighted := false
	if _, admitted := migrate.AdmitPlan(req, report); admitted && len(report.Statements) > 0 {
		// The run refuses a plan that routes a statement to copy-and-swap
		// unless --copy-and-swap opens the route, first, before anything
		// is read; so does the dry run.
		opts := c.desiredOptions(c.diag())
		if refusal, admitted := migrate.AdmitPlanCopySwapRoute(report, opts); !admitted {
			return c.finishDesired(out, refusal, nil)
		}
		// The copy-and-swap preflight's resume disk measure, the stopped
		// run's refusal, and the resume mark below all answer from this one
		// read of the table's checkpoint row, so all three judge the same
		// row even if it finishes or is discarded while the dry run reads.
		stopped, err := migrate.ReadStoppedRun(ctx, pool, report.Schema, report.Table)
		if err != nil {
			return err
		}
		// The run then runs the route's preflight once against the live
		// table under its --free-disk and --slot-lag-ceiling, before any
		// statement runs; so does the dry run, with the options the run
		// builds, writing nothing.
		refusal, admitted, err := migrate.AdmitPlanCopySwapPreflight(ctx, pool, report, stopped, opts)
		if !admitted {
			// A preflight that could not finish comes with the failed
			// result the run ends in, which is printed beside the error.
			return c.finishDesired(out, refusal, err)
		}
		preflighted = routesCopySwap(report)
		refusal, admitted, err = migrate.AdmitPlanPartitionedKeys(ctx, pool, report)
		if err != nil {
			return err
		}
		if !admitted {
			return c.finishDesired(out, refusal, nil)
		}
		refusal, admitted, err = migrate.AdmitPlanPartitionedForeignKeys(ctx, pool, report)
		if !admitted {
			return c.finishDesired(out, refusal, err)
		}
		refusal, admitted, err = migrate.AdmitPlanPartitionedRetypes(ctx, pool, report)
		if !admitted {
			return c.finishDesired(out, refusal, err)
		}
		// The admitted plan's first statement meets a copy-and-swap run
		// stopped on the table, which refuses it unless it is the stopped
		// statement.
		refusal, refused, err := migrate.AdmitPlanStoppedRun(report, stopped)
		if err != nil {
			return err
		}
		if refused {
			return c.finishDesired(out, refusal, nil)
		}
		// The stopped statement the run resumes is planned as the resume,
		// as the imperative dry run plans it.
		if report, err = markDesiredResume(report, stopped); err != nil {
			return err
		}
	}
	return c.writeDesiredPreview(out, report, preflighted)
}

// markDesiredResume marks the plan's first statement with the resume the
// run makes when it is the statement of a copy-and-swap run stopped on the
// plan's table: the run hands it back to copy-and-swap whatever it routes
// to against the table's current shape, as the imperative run does, so the
// statement carries the copy-and-swap route and backend and the stopped
// phase. Desired-state execution takes no restart acknowledgement, so the
// resume is never lifted. The fingerprint stays the derived plan's, the
// one the run recomputes and pins, and the marked plan must still hash to
// it: a first statement the router did not already route to copy-and-swap
// would change it, and is an invariant violation. The caller's statements,
// and the first statement's decisions, are copied before they change.
func markDesiredResume(report plan.Report, stopped migrate.StoppedRun) (plan.Report, error) {
	first, err := statement.ParseOne(report.Statements[0].SQL)
	if err != nil {
		return report, fmt.Errorf("parse planned statement 1 for a stopped copy-and-swap run: %w", err)
	}
	resume, resumes := migrate.ResumesStoppedRun(first, stopped, migrate.Options{})
	if !resumes {
		return report, nil
	}
	return resumeDesiredPlan(report, resume)
}

// resumeDesiredPlan marks report's first statement with resume, as
// markDesiredResume describes, on copies of what it changes.
func resumeDesiredPlan(report plan.Report, resume plan.Resume) (plan.Report, error) {
	report.Statements = slices.Clone(report.Statements)
	report.Statements[0].Decisions = slices.Clone(report.Statements[0].Decisions)
	if err := plan.ResumeStoppedRun(&report, resume); err != nil {
		return report, err
	}
	if report.ComputeFingerprint() != report.Fingerprint {
		return report, fmt.Errorf("%w: the resume of planned statement 1 changed what the plan's fingerprint covers",
			executor.ErrInvariantViolation)
	}
	return report, nil
}

// writeDesiredPreview prints a desired-state dry run's plan and, for a
// refused destructive plan, the flags that lift the refusal. It checks the
// acknowledged table first and the pin next, as the run does, before
// anything is rendered. A plan the flags cannot lift gets the refusal a
// pinned run gives it: as the result when the dry run carries the flags,
// and in place of the flags when it does not. preflighted is whether the
// dry run ran the copy-and-swap route's preflight for the plan under this
// command's flags, which the text names.
func (c *MigrateCmd) writeDesiredPreview(out io.Writer, report plan.Report, preflighted bool) error {
	if err := migrate.CheckDesiredAllowDestructiveTable(c.AllowDestructive, report); err != nil {
		return err
	}
	if stale, ok := migrate.CheckPlanPin(c.ExpectFingerprint, report); !ok {
		return c.finishDesired(out, stale, nil)
	}
	if c.liftsDestructiveRefusal(report) {
		// A dry run cannot carry --accept-blocking, so a plan that needs it
		// shows the refusal the run without it gives, which names the flag.
		if refusal, ok := refusedEvenWhenPinned(report, false); !ok {
			return c.finishDesired(out, refusal, nil)
		}
	}
	preview, pinnable := c.previewDesiredPlan(report)
	diff := DiffCmd{URL: c.URL, SessionFlags: c.SessionFlags, OutputFlags: c.OutputFlags, Desired: c.Desired, Schema: c.Schema, ExtensionSchema: c.ExtensionSchema, ForeignKeySchema: c.ForeignKeySchema, RefuseForeignKeys: c.RefuseForeignKeys, JSON: c.JSON, dryRun: true}
	var flags *copySwapRunFlags
	if preflighted {
		f := c.copySwapFlags()
		flags = &f
	}
	reportErr := diff.writeDiffReport(out, preview, flags)
	if pinnable == "" || c.JSON {
		return reportErr
	}
	w := &stickyWriter{out: out, pal: c.palette(out), started: true}
	if refusal, ok := refusedEvenWhenPinned(report, true); !ok {
		w.diag("note", "", "pinning this plan does not let it run: "+refusal.Detail)
		if w.err != nil {
			return w.err
		}
		return reportErr
	}
	table := report.Schema + "." + report.Table
	w.diag("note", "", "a run refuses a plan that discards live structure unless it pins the reviewed plan and names the table; to run this plan, add to the command:")
	if hasBlockingIndexDrop(report) {
		w.printf("  --expect-fingerprint %s --allow-destructive %s --accept-blocking %s --statement-timeout DURATION\n", pinnable, table, table)
		w.diag("note", "", "the plan drops an index of a partitioned table, which PostgreSQL cannot drop concurrently: the plain DROP INDEX takes "+
			"ACCESS EXCLUSIVE on "+table+", every partition, and every partition's index for as long as it runs, under --lock-timeout "+
			"and the --statement-timeout you state, which must be longer")
		w.diag("note", "", "--accept-blocking applies to a run alone: a dry run cannot carry it, so with the other flags it shows the refusal a run without it gives")
	} else {
		w.printf("  --expect-fingerprint %s --allow-destructive %s\n", pinnable, table)
		w.diag("note", "", "with both flags this dry run previews the plan the run would execute")
	}
	if w.err != nil {
		return w.err
	}
	return reportErr
}

// hasDestructive reports whether the plan discards any live structure.
func hasDestructive(report plan.Report) bool {
	return slices.ContainsFunc(report.Statements, func(ps plan.Statement) bool { return ps.Destructive })
}

// liftsDestructiveRefusal reports whether the dry run carries the pin and the
// acknowledgement a run needs for the plan's destructive statements.
func (c *MigrateCmd) liftsDestructiveRefusal(report plan.Report) bool {
	if !hasDestructive(report) {
		return false
	}
	return c.AllowDestructive == report.Schema+"."+report.Table && c.ExpectFingerprint == report.Fingerprint
}

// refusedEvenWhenPinned reports the refusal a run gives a destructive plan
// that the pin and the acknowledgement cannot lift, such as a drop beside a
// copy-and-swap statement, or a statement with no safe path; with
// acceptBlocking the run also accepts the blocking lock of a partitioned
// table's index drop, and without it that drop is refused too. The dry run
// prints that refusal, as the run would, instead of the flags, which would
// only lead to it.
func refusedEvenWhenPinned(report plan.Report, acceptBlocking bool) (migrate.DesiredResult, bool) {
	if !hasDestructive(report) {
		return migrate.DesiredResult{}, true
	}
	table := report.Schema + "." + report.Table
	req := migrate.DesiredRequest{ExpectedFingerprint: report.Fingerprint, AllowDestructive: table}
	if acceptBlocking {
		req.AcceptBlocking = table
	}
	return migrate.AdmitPlan(req, report)
}

// hasBlockingIndexDrop reports whether the plan drops an index of a
// partitioned table, which runs only under the accepted blocking lock.
func hasBlockingIndexDrop(report plan.Report) bool {
	return slices.ContainsFunc(report.Statements, func(ps plan.Statement) bool {
		return ps.Execution == planner.ExecutionBlockingIndexDrop
	})
}

func (c *MigrateCmd) runDesired(ctx context.Context, out io.Writer) error {
	raw, err := os.ReadFile(c.Desired)
	if err != nil {
		return fmt.Errorf("read desired schema: %w", err)
	}
	file, err := statement.ParseDesiredFile(string(raw))
	if err != nil {
		return desiredFileRefusal(out, c.palette(out), c.JSON, false, err, "")
	}
	if enumType, ok := file.EnumType(); ok {
		if err := refuseForeignKeySchemas(c.ForeignKeySchema, "an enum type file, which declares no foreign key"); err != nil {
			return err
		}
		return c.runDesiredEnumType(ctx, out, enumType)
	}
	if extension, ok := file.Extension(); ok {
		if err := refuseForeignKeySchemas(c.ForeignKeySchema, "an extension file, which declares no foreign key"); err != nil {
			return err
		}
		return c.runDesiredExtension(ctx, out, extension)
	}
	if partitions, ok := file.Partitions(); ok {
		if err := refuseForeignKeySchemas(c.ForeignKeySchema, "a partitions file, which declares no foreign key"); err != nil {
			return err
		}
		return c.runDesiredPartitions(ctx, out, partitions)
	}
	if sequence, ok := file.Sequence(); ok {
		if err := refuseForeignKeySchemas(c.ForeignKeySchema, "a sequence file, which declares no foreign key"); err != nil {
			return err
		}
		return c.runDesiredSequence(ctx, out, sequence)
	}
	if rowSecurity, ok := file.RowSecurity(); ok {
		if rowSecurity, err = rowSecurity.WithExtensionSchemas(c.ExtensionSchema...); err != nil {
			return fmt.Errorf("--extension-schema: %w", err)
		}
		rowSecurity = rowSecurity.WithForeignKeySchemas(c.ForeignKeySchema...)
		return c.runDesiredRowSecurity(ctx, out, rowSecurity)
	}
	desired, ok := file.Schema()
	if !ok {
		return fmt.Errorf("desired schema %s admitted no planner input", c.Desired)
	}
	if desired, err = desired.WithExtensionSchemas(c.ExtensionSchema...); err != nil {
		return fmt.Errorf("--extension-schema: %w", err)
	}
	pool, err := dbconn.NewPool(ctx, c.Config())
	if err != nil {
		return err
	}
	defer pool.Close()
	if c.DryRun {
		report, err := diffplan.Plan(ctx, pool, diffplan.Request{Schema: c.Schema, Desired: desired, ForeignKeySchemas: c.ForeignKeySchema, RefuseForeignKeys: c.RefuseForeignKeys})
		if err != nil {
			return desiredFileRefusal(out, c.palette(out), c.JSON, false, err, desired.Statements()[0].SQL())
		}
		// Preview uses desired-state admission: a routed native step can still
		// discard live structure, which RunDesired refuses before execution
		// unless the run pins the plan and names the table.
		return c.previewDesired(ctx, pool, out, report)
	}
	opts, stopProgress, err := c.startProgress(ctx, c.desiredOptions(c.diag()))
	if err != nil {
		return err
	}
	result, runErr := migrate.RunDesired(ctx, pool, migrate.DesiredRequest{
		Schema:              c.Schema,
		Desired:             desired,
		ForeignKeySchemas:   c.ForeignKeySchema,
		RefuseForeignKeys:   c.RefuseForeignKeys,
		ExpectedFingerprint: c.ExpectFingerprint,
		AllowDestructive:    c.AllowDestructive,
		AcceptBlocking:      c.AcceptBlocking,
	}, opts)
	stopProgress()
	return c.finishDesired(out, result, runErr)
}

// runDesiredEnumType converges a desired enum type file: a dry run prints
// the plan diff prints, and a run adds each label the live type lacks. As
// for diff, --extension-schema has no effect on an enum type file.
func (c *MigrateCmd) runDesiredEnumType(ctx context.Context, out io.Writer, desired statement.DesiredEnumType) error {
	if c.AllowDestructive != "" {
		return errors.New("--allow-destructive does not apply to an enum type file: a run only adds labels, and no plan drops one")
	}
	pool, err := dbconn.NewPool(ctx, c.Config())
	if err != nil {
		return err
	}
	defer pool.Close()
	if c.DryRun {
		diff := DiffCmd{URL: c.URL, SessionFlags: c.SessionFlags, OutputFlags: c.OutputFlags, Desired: c.Desired, Schema: c.Schema, JSON: c.JSON, dryRun: true}
		report, err := diffplan.PlanEnumType(ctx, pool, c.Schema, desired)
		if err != nil {
			return desiredFileRefusal(out, c.palette(out), c.JSON, false, err, desired.Statements()[0].SQL())
		}
		if stale, ok := migrate.CheckPlanPin(c.ExpectFingerprint, report); !ok {
			return c.finishDesired(out, stale, nil)
		}
		return diff.writeDiffReport(out, report, nil)
	}
	opts, stopProgress, err := c.startProgress(ctx, c.desiredOptions(c.diag()))
	if err != nil {
		return err
	}
	result, runErr := migrate.RunDesiredEnumType(ctx, pool, migrate.EnumTypeRequest{
		Schema: c.Schema, Desired: desired, ExpectedFingerprint: c.ExpectFingerprint,
	}, opts)
	stopProgress()
	return c.finishDesired(out, result, runErr)
}

// runDesiredExtension converges an extension onto its desired file. As for
// an enum type file, --extension-schema has no effect: the file names
// nothing to resolve.
func (c *MigrateCmd) runDesiredExtension(ctx context.Context, out io.Writer, desired statement.DesiredExtension) error {
	if c.AllowDestructive != "" {
		return errors.New("--allow-destructive does not apply to an extension file: a run only installs the extension, and no plan drops one")
	}
	pool, err := dbconn.NewPool(ctx, c.Config())
	if err != nil {
		return err
	}
	defer pool.Close()
	if c.DryRun {
		diff := DiffCmd{URL: c.URL, SessionFlags: c.SessionFlags, OutputFlags: c.OutputFlags, Desired: c.Desired, Schema: c.Schema, JSON: c.JSON, dryRun: true}
		report, err := diffplan.PlanExtension(ctx, pool, c.Schema, desired)
		if err != nil {
			return desiredFileRefusal(out, c.palette(out), c.JSON, false, err, desired.Statements()[0].SQL())
		}
		if stale, ok := migrate.CheckPlanPin(c.ExpectFingerprint, report); !ok {
			return c.finishDesired(out, stale, nil)
		}
		return diff.writeDiffReport(out, report, nil)
	}
	opts, stopProgress, err := c.startProgress(ctx, c.desiredOptions(c.diag()))
	if err != nil {
		return err
	}
	result, runErr := migrate.RunDesiredExtension(ctx, pool, migrate.ExtensionRequest{
		Schema: c.Schema, Desired: desired, ExpectedFingerprint: c.ExpectFingerprint,
	}, opts)
	stopProgress()
	return c.finishDesired(out, result, runErr)
}

// runDesiredPartitions converges a desired partitions file: a dry run
// prints the plan diff prints, and a run creates each declared partition
// the parent lacks with the online create of a partition. As for diff,
// --extension-schema has no effect on a partitions file.
func (c *MigrateCmd) runDesiredPartitions(ctx context.Context, out io.Writer, desired statement.DesiredPartitions) error {
	if c.AllowDestructive != "" {
		return errors.New("--allow-destructive does not apply to a partitions file: a run only creates partitions, and no plan drops one")
	}
	pool, err := dbconn.NewPool(ctx, c.Config())
	if err != nil {
		return err
	}
	defer pool.Close()
	if c.DryRun {
		diff := DiffCmd{URL: c.URL, SessionFlags: c.SessionFlags, OutputFlags: c.OutputFlags, Desired: c.Desired, Schema: c.Schema, JSON: c.JSON, dryRun: true}
		report, err := diffplan.PlanPartitions(ctx, pool, c.Schema, desired)
		if err != nil {
			return desiredFileRefusal(out, c.palette(out), c.JSON, false, err, desired.Statements()[0].SQL())
		}
		if stale, ok := migrate.CheckPlanPin(c.ExpectFingerprint, report); !ok {
			return c.finishDesired(out, stale, nil)
		}
		return diff.writeDiffReport(out, report, nil)
	}
	opts, stopProgress, err := c.startProgress(ctx, c.desiredOptions(c.diag()))
	if err != nil {
		return err
	}
	result, runErr := migrate.RunDesiredPartitions(ctx, pool, migrate.PartitionsRequest{
		Schema: c.Schema, Desired: desired, ExpectedFingerprint: c.ExpectFingerprint,
	}, opts)
	stopProgress()
	return c.finishDesired(out, result, runErr)
}

func (c *MigrateCmd) runDesiredSequence(ctx context.Context, out io.Writer, desired statement.DesiredSequence) error {
	if c.AllowDestructive != "" {
		return errors.New("--allow-destructive does not apply to a sequence file: a run only creates the sequence, and no plan drops one")
	}
	pool, err := dbconn.NewPool(ctx, c.Config())
	if err != nil {
		return err
	}
	defer pool.Close()
	if c.DryRun {
		diff := DiffCmd{URL: c.URL, SessionFlags: c.SessionFlags, OutputFlags: c.OutputFlags, Desired: c.Desired, Schema: c.Schema, JSON: c.JSON, dryRun: true}
		report, err := diffplan.PlanSequence(ctx, pool, c.Schema, desired)
		if err != nil {
			return desiredFileRefusal(out, c.palette(out), c.JSON, false, err, desired.Statements()[0].SQL())
		}
		if stale, ok := migrate.CheckPlanPin(c.ExpectFingerprint, report); !ok {
			return c.finishDesired(out, stale, nil)
		}
		return diff.writeDiffReport(out, report, nil)
	}
	opts, stopProgress, err := c.startProgress(ctx, c.desiredOptions(c.diag()))
	if err != nil {
		return err
	}
	result, runErr := migrate.RunDesiredSequence(ctx, pool, migrate.SequenceRequest{
		Schema: c.Schema, Desired: desired, ExpectedFingerprint: c.ExpectFingerprint,
	}, opts)
	stopProgress()
	return c.finishDesired(out, result, runErr)
}

// finishDesired writes a desired-state result and returns the exit error
// its outcome maps to.
func (c *MigrateCmd) finishDesired(out io.Writer, result migrate.DesiredResult, runErr error) error {
	if result.Outcome == "" {
		return runErr
	}
	if err := c.writeDesiredResult(out, result); err != nil {
		return err
	}
	if runErr != nil {
		return printedDesiredError(result, runErr)
	}
	switch result.Outcome {
	case verdict.OutcomeRefused:
		return verdict.ErrRefused
	case verdict.OutcomeExecutedWithoutOnlineSafety:
		return verdict.ErrAcceptedBlocking
	default:
		return nil
	}
}

func (c *MigrateCmd) writeDesiredResult(out io.Writer, result migrate.DesiredResult) error {
	if c.JSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(result); err != nil {
			return fmt.Errorf("write desired result: %w", err)
		}
		return nil
	}
	pal := c.palette(out)
	for _, v := range result.Verdicts {
		if err := writeVerdictText(out, pal, v); err != nil {
			return err
		}
	}
	return writeDesiredSummary(out, pal, result)
}

// writeDesiredSummary writes the run's closing line. A whole-run refusal
// (a file refused before anything planned) gets the verdict layout's
// headline, class, owner, and cause, because it carries no statement verdict
// that would show them. A refusal partway through a run already printed
// them in its statement's verdict, so it and every other outcome get one
// line.
func writeDesiredSummary(out io.Writer, pal palette, result migrate.DesiredResult) error {
	if !isWholeRunRefusal(result) {
		if _, err := fmt.Fprintf(out, "%s: %s\n", result.Outcome, result.Detail); err != nil {
			return fmt.Errorf("write desired result: %w", err)
		}
		return nil
	}
	var b strings.Builder
	b.WriteString(pal.severity("error", fmt.Sprintf("refused (%s)", result.Reason)))
	fmt.Fprintf(&b, "\n  %s  %s", pal.bold("class:"), result.Class)
	if result.Owner != "" {
		fmt.Fprintf(&b, "\n  %s  %s", pal.bold("owner:"), result.Owner)
	}
	if result.Cause != verdict.CauseNone {
		fmt.Fprintf(&b, "\n  %s  %s", pal.bold("cause:"), result.Cause)
	}
	fmt.Fprintf(&b, "\n  %s %s", pal.bold("detail:"), result.Detail)
	if _, err := fmt.Fprintln(out, b.String()); err != nil {
		return fmt.Errorf("write desired result: %w", err)
	}
	return nil
}

// isWholeRunRefusal reports a classified refusal that no statement verdict
// carries: the run was refused before any statement was planned or run.
func isWholeRunRefusal(result migrate.DesiredResult) bool {
	return result.Outcome == verdict.OutcomeRefused && result.Reason != "" && len(result.Verdicts) == 0
}

// refuseForeignKeySchemas refuses --foreign-key-schema for a desired file
// that cannot declare a foreign key, described by file, rather than ignore
// the flag.
func refuseForeignKeySchemas(schemas []string, file string) error {
	if len(schemas) == 0 {
		return nil
	}
	return fmt.Errorf("--foreign-key-schema does not apply to %s", file)
}
