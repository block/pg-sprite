package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/diffplan"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// run is the diff flow: parse and admit the desired file, derive the routed
// convergence plan through the exported pipeline (pkg/diffplan — the same
// front door orchestrators call as a library), and print the ordered plan.
// A --desired directory diffs every desired file under it in one run
// (runDirectory). Nothing is ever executed against the live table.
func (c *DiffCmd) run(ctx context.Context, out io.Writer) error {
	if c.betweenDirectories() {
		return c.runBetweenDirectories(ctx, out)
	}
	info, err := os.Stat(c.Desired)
	if err != nil {
		return fmt.Errorf("read desired schema: %w", err)
	}
	if info.IsDir() {
		return c.runDirectory(ctx, out)
	}
	if len(c.Exclude) > 0 {
		return fmt.Errorf("--exclude applies only when --desired names a directory, and %s is a file", c.Desired)
	}
	raw, err := os.ReadFile(c.Desired)
	if err != nil {
		return fmt.Errorf("read desired schema: %w", err)
	}
	file, err := statement.ParseDesiredFile(string(raw))
	if err != nil {
		return desiredFileRefusal(out, c.palette(out), c.JSON, c.SQL, err, "")
	}
	pools := newRunPool(c.Config())
	defer pools.close()
	return c.diffFile(ctx, out, pools, file)
}

// diffFile derives and prints the plan for the admitted desired file
// c.Desired names, through the planner its front door selects. pools opens
// the connection on first use, so a run over several files shares one.
func (c *DiffCmd) diffFile(ctx context.Context, out io.Writer, pools *runPool, file statement.DesiredFile) error {
	logger := c.diag()
	var err error
	if enumType, ok := file.EnumType(); ok {
		if err := refuseForeignKeySchemas(c.ForeignKeySchema, "an enum type file, which declares no foreign key"); err != nil {
			return err
		}
		return c.runEnumTypeDiff(ctx, out, pools, enumType)
	}
	if partitions, ok := file.Partitions(); ok {
		if err := refuseForeignKeySchemas(c.ForeignKeySchema, "a partitions file, which declares no foreign key"); err != nil {
			return err
		}
		return c.runPartitionsDiff(ctx, out, partitions)
	}
	if extension, ok := file.Extension(); ok {
		if err := refuseForeignKeySchemas(c.ForeignKeySchema, "an extension file, which declares no foreign key"); err != nil {
			return err
		}
		return c.runExtensionDiff(ctx, out, extension)
	}
	if sequence, ok := file.Sequence(); ok {
		if err := refuseForeignKeySchemas(c.ForeignKeySchema, "a sequence file, which declares no foreign key"); err != nil {
			return err
		}
		return c.runSequenceDiff(ctx, out, sequence)
	}
	if rowSecurity, ok := file.RowSecurity(); ok {
		if rowSecurity, err = rowSecurity.WithExtensionSchemas(c.ExtensionSchema...); err != nil {
			return fmt.Errorf("--extension-schema: %w", err)
		}
		rowSecurity = rowSecurity.WithForeignKeySchemas(c.ForeignKeySchema...)
		if c.RefuseForeignKeys {
			if v, refused := migrate.RowSecurityForeignKeyVerdict(rowSecurity); refused {
				return c.writeVerdictRefusal(out, v, errors.New(v.Detail))
			}
		}
		return c.runRowSecurityDiff(ctx, out, pools, rowSecurity, migrate.DefaultOptions().Budget.Brief)
	}
	ds, ok := file.Schema()
	if !ok {
		return fmt.Errorf("desired schema %s admitted no planner input", c.Desired)
	}
	if ds, err = ds.WithExtensionSchemas(c.ExtensionSchema...); err != nil {
		return fmt.Errorf("--extension-schema: %w", err)
	}
	logger.Debug("desired schema parsed", "table", ds.Table(), "statements", len(ds.Statements()))

	pool, err := pools.get(ctx)
	if err != nil {
		return err
	}

	report, err := diffplan.Plan(ctx, pool, diffplan.Request{
		Schema:               c.Schema,
		Desired:              ds,
		ForeignKeySchemas:    c.ForeignKeySchema,
		RefuseForeignKeys:    c.RefuseForeignKeys,
		AssumeTablesHoldRows: c.AssumeTablesHoldRows,
	})
	if err != nil {
		return desiredFileRefusal(out, c.palette(out), c.JSON, c.SQL, err, ds.Statements()[0].SQL())
	}
	logger.Debug("diff derived",
		"schema", report.Schema, "table", report.Table, "changes", len(report.Statements),
		"table_exists", report.TableExists != nil && *report.TableExists,
		"disposition", string(report.Disposition))

	return c.writeDiffReport(out, report, nil)
}

// runEnumTypeDiff is the diff flow for a desired enum type file: the plan
// adds the labels the live type lacks. --extension-schema widens how a
// table file's names resolve, and an enum type file names nothing to
// resolve, so the flag has no effect here.
func (c *DiffCmd) runEnumTypeDiff(ctx context.Context, out io.Writer, pools *runPool, desired statement.DesiredEnumType) error {
	logger := c.diag()
	logger.Debug("desired enum type parsed", "type", desired.Name(), "labels", len(desired.Labels()))
	pool, err := pools.get(ctx)
	if err != nil {
		return err
	}
	report, err := diffplan.PlanEnumType(ctx, pool, c.Schema, desired)
	if err != nil {
		return desiredFileRefusal(out, c.palette(out), c.JSON, c.SQL, err, desired.Statements()[0].SQL())
	}
	logger.Debug("enum type diff derived", "schema", report.Schema, "type", report.Type, "changes", len(report.Statements))
	return c.writeDiffReport(out, report, nil)
}

// runExtensionDiff is the diff flow for a desired extension file: the plan
// installs the extension when the database lacks it. --extension-schema
// widens how a table file's names resolve, and an extension file names
// nothing to resolve, so the flag has no effect here.
func (c *DiffCmd) runExtensionDiff(ctx context.Context, out io.Writer, desired statement.DesiredExtension) error {
	logger := c.diag()
	logger.Debug("desired extension parsed", "extension", desired.Name())
	pool, err := dbconn.NewPool(ctx, c.Config())
	if err != nil {
		return err
	}
	defer pool.Close()
	report, err := diffplan.PlanExtension(ctx, pool, c.Schema, desired)
	if err != nil {
		return desiredFileRefusal(out, c.palette(out), c.JSON, c.SQL, err, desired.Statements()[0].SQL())
	}
	logger.Debug("extension diff derived", "schema", report.Schema, "extension", report.Extension, "changes", len(report.Statements))
	return c.writeDiffReport(out, report, nil)
}

// runPartitionsDiff is the diff flow for a desired partitions file: the
// plan creates each declared partition the live parent lacks, and reports
// the live partitions the file does not match as advisories.
// --extension-schema widens how a table file's names resolve, and a
// partitions file names nothing to resolve but its tables, so the flag has
// no effect here.
func (c *DiffCmd) runPartitionsDiff(ctx context.Context, out io.Writer, desired statement.DesiredPartitions) error {
	logger := c.diag()
	logger.Debug("desired partitions parsed", "table", desired.Parent(), "partitions", len(desired.Partitions()))
	pool, err := dbconn.NewPool(ctx, c.Config())
	if err != nil {
		return err
	}
	defer pool.Close()
	report, err := diffplan.PlanPartitions(ctx, pool, c.Schema, desired)
	if err != nil {
		return desiredFileRefusal(out, c.palette(out), c.JSON, c.SQL, err, desired.Statements()[0].SQL())
	}
	logger.Debug("partitions diff derived", "schema", report.Schema, "table", report.Table, "changes", len(report.Statements))
	return c.writeDiffReport(out, report, nil)
}

// runSequenceDiff derives and prints the plan for a desired sequence file.
func (c *DiffCmd) runSequenceDiff(ctx context.Context, out io.Writer, desired statement.DesiredSequence) error {
	logger := c.diag()
	logger.Debug("desired sequence parsed", "sequence", desired.Name())
	pool, err := dbconn.NewPool(ctx, c.Config())
	if err != nil {
		return err
	}
	defer pool.Close()
	report, err := diffplan.PlanSequence(ctx, pool, c.Schema, desired)
	if err != nil {
		return desiredFileRefusal(out, c.palette(out), c.JSON, c.SQL, err, desired.Statements()[0].SQL())
	}
	logger.Debug("sequence diff derived", "schema", report.Schema, "sequence", report.Sequence, "changes", len(report.Statements))
	return c.writeDiffReport(out, report, nil)
}

// writeDiffReport prints report in the command's format. preflight is the
// copy-and-swap policy a desired-state dry run ran the route's preflight
// under for the plan, which the text names, or nil when no preflight ran,
// as for diff.
func (c *DiffCmd) writeDiffReport(out io.Writer, report plan.Report, preflight *copySwapRunFlags) error {
	var err error
	switch {
	case c.JSON:
		err = writeJSON(out, report)
	case c.SQL:
		err = writePlanText(out, report)
	default:
		err = writeDiffText(out, c.palette(out), report, diffFraming{desired: c.Desired, foreignKeySchemas: c.ForeignKeySchema, dryRun: c.dryRun, preflight: preflight})
	}
	if err != nil {
		return err
	}
	c.recordChanges(len(report.Statements) > 0)
	// A plan execution would refuse exits with the refusal code — the same
	// contract the dry run uses — so CI can gate on the diff without
	// parsing the report.
	if diffRefused(report) {
		return verdict.ErrRefused
	}
	return nil
}

// writeJSON emits the plan report as JSON.
func writeJSON(out io.Writer, report plan.Report) error {
	if report.Statements == nil {
		report.Statements = []plan.Statement{}
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	if err := enc.Encode(report); err != nil {
		return fmt.Errorf("write plan report: %w", err)
	}
	return nil
}

// writePlanText emits the plan as an executable SQL script (the --sql
// rendering): one statement per line, each annotated with its route,
// destructive statements flagged, and SQL comments for the no-change and
// missing-table cases so the output stays valid SQL. Safer sequences
// appear as comment lines — never
// substituted into the script body, which stays the literal convergence
// plan (a CONCURRENTLY rewrite could not run inside a transaction block).
// The header points at migrate as the executing front door: running this
// script directly bypasses the gate that refuses blocking statements. A
// greenfield statement the create path refuses by shape is annotated with
// the plan's typed cause — the executor's own explanation. The plan's
// advisories — invalid indexes the diff declined to drop — are comment
// lines too, so a script over a table carrying debris says so and an empty
// plan does not claim the table converged.
func writePlanText(out io.Writer, report plan.Report) error {
	if len(report.Statements) == 0 {
		if report.Type != "" {
			if _, err := fmt.Fprintln(out, sqlDiagnosticComment(fmt.Sprintf("no changes: enum type %s.%s carries every label the file lists", report.Schema, report.Type))); err != nil {
				return fmt.Errorf("write plan: %w", err)
			}
			return writeAdvisoryText(out, report.Advisories)
		}
		if report.Extension != "" {
			if _, err := fmt.Fprintln(out, sqlDiagnosticComment(fmt.Sprintf("no changes: extension %s is installed with every attribute the file declares", report.Extension))); err != nil {
				return fmt.Errorf("write plan: %w", err)
			}
			return nil
		}
		if report.Sequence != "" {
			if _, err := fmt.Fprintln(out, sqlDiagnosticComment(fmt.Sprintf("no changes: sequence %s.%s holds every parameter the file declares", report.Schema, report.Sequence))); err != nil {
				return fmt.Errorf("write plan: %w", err)
			}
			return nil
		}
		if len(report.Advisories) == 0 {
			if _, err := fmt.Fprintln(out, "-- no changes: live table matches the desired schema"); err != nil {
				return fmt.Errorf("write plan: %w", err)
			}
			return nil
		}
		note := "-- no changes to run; the live table carries an unfinished index build the plan leaves alone"
		if partitionAdvisories(report.Advisories) {
			note = "-- no changes to run; the live table has every partition the file declares and partitions the file does not match, which the plan leaves alone"
		}
		if _, err := fmt.Fprintln(out, note); err != nil {
			return fmt.Errorf("write plan: %w", err)
		}
		return writeAdvisoryText(out, report.Advisories)
	}
	if _, err := fmt.Fprintln(out, "-- plan derived by pg-sprite diff; execute statements via pg-sprite migrate,"); err != nil {
		return fmt.Errorf("write plan: %w", err)
	}
	if _, err := fmt.Fprintln(out, "-- which refuses blocking forms — running this script directly bypasses that gate"); err != nil {
		return fmt.Errorf("write plan: %w", err)
	}
	if tableMissing(report) {
		if _, err := fmt.Fprintln(out, sqlDiagnosticComment(fmt.Sprintf("table %s.%s does not exist; the plan is the full desired schema", report.Schema, report.Table))); err != nil {
			return fmt.Errorf("write plan: %w", err)
		}
		// The create statements are the desired file's own, so their
		// unqualified names resolve through the extension schemas only
		// under the search path the create path runs them under.
		if len(report.ExtensionSchemas) > 0 {
			if _, err := fmt.Fprintf(out, "%s;\n", dbconn.SessionSearchPath(executor.AttemptSearchPath(report.Schema, report.ExtensionSchemas)...)); err != nil {
				return fmt.Errorf("write plan: %w", err)
			}
		}
	}
	for _, ps := range report.Statements {
		if err := writeChangeText(out, ps); err != nil {
			return err
		}
	}
	return writeAdvisoryText(out, report.Advisories)
}

// writeAdvisoryText emits each plan advisory as an SQL comment: the typed
// kind, the index or label, and the kind's description. Comments only — an
// advisory is never a statement to run.
func writeAdvisoryText(out io.Writer, advisories []schemadiff.Advisory) error {
	for _, a := range advisories {
		if _, err := fmt.Fprintln(out, sqlDiagnosticComment(fmt.Sprintf("%s: %s %s", a.Kind, a.Subject(), a.Description()))); err != nil {
			return fmt.Errorf("write plan: %w", err)
		}
	}
	return nil
}

// refusedStatementSQL is the SQL a plan shows for a refused statement: the
// drop and re-add of a generated column on a server with no SET EXPRESSION,
// which a reviewer could run there by hand, otherwise the statement itself.
func refusedStatementSQL(ps plan.Statement) string {
	if ps.DropAndAdd != "" {
		return ps.DropAndAdd
	}
	return ps.SQL
}

// writeChangeText emits one annotated statement of the text plan. A
// refused statement, and one only the engine can run, is emitted as an SQL
// comment: the script is copy-pasteable, and it must never carry a statement
// a reader could run by accident with an effect the plan does not describe.
func writeChangeText(out io.Writer, ps plan.Statement) error {
	if _, err := fmt.Fprintln(out, sqlDiagnosticComment(annotate(ps))); err != nil {
		return fmt.Errorf("write plan: %w", err)
	}
	if ps.Disposition == router.DispositionRefuse {
		if ps.Cause != "" {
			if _, err := fmt.Fprintln(out, sqlDiagnosticComment("the create path refuses this statement: "+ps.Cause.Description())); err != nil {
				return fmt.Errorf("write plan: %w", err)
			}
		}
		if ps.Execution == planner.ExecutionBlockingIndexDrop {
			if _, err := fmt.Fprintln(out, "-- PostgreSQL has no concurrent drop for this index; this plain drop locks the table, every partition, "+
				"and every partition's index, and pg-sprite migrate --desired runs it only with --accept-blocking beside the pin and --allow-destructive"); err != nil {
				return fmt.Errorf("write plan: %w", err)
			}
		}
		if _, err := fmt.Fprintln(out, sqlDiagnosticComment(refusedStatementSQL(ps)+";")); err != nil {
			return fmt.Errorf("write plan: %w", err)
		}
		return nil
	}
	if ps.Execution == planner.ExecutionPartitionedIndexBuild {
		// The build lists the partitions when it runs and builds and attaches
		// each one's index in turn, which no script does. Run as written, the
		// statement leaves the partitions unindexed and the parent's index
		// invalid, or fails on the name of a build it would resume, so it is
		// commented out like a refusal.
		return writeEngineOnlyBuild(out, ps)
	}
	if ps.Execution == planner.ExecutionUnfinishedPartitionedIndexDrop {
		// Run as written, the drop skips the proof that no build of the
		// index is still running, so it is commented out like a refusal.
		if _, err := fmt.Fprintln(out, "-- only the engine runs this drop, once it has proven no build of the index is still running: use pg-sprite migrate --desired"); err != nil {
			return fmt.Errorf("write plan: %w", err)
		}
		if _, err := fmt.Fprintln(out, sqlDiagnosticComment(ps.SQL+";")); err != nil {
			return fmt.Errorf("write plan: %w", err)
		}
		return nil
	}
	if ps.Execution == planner.ExecutionPartitionedKeyBuild {
		// The build gives each partition the key online and then adds the
		// parent's constraint, which adopts them. Run as written, the
		// statement builds every partition's index under ACCESS EXCLUSIVE
		// on the whole tree, so it is commented out like a refusal.
		return writeEngineOnlyBuild(out, ps)
	}
	if ps.Execution == planner.ExecutionPartitionedForeignKeyBuild {
		// Run as written, the statement validates every partition while it
		// holds SHARE ROW EXCLUSIVE on the whole tree, so it is commented out
		// like a refusal.
		if _, err := fmt.Fprintln(out, "-- only the engine runs this build, one partition at a time while the table keeps taking writes, then a brief ACCESS EXCLUSIVE lock on the referenced table: use pg-sprite migrate --desired or pg-sprite migrate --alter"); err != nil {
			return fmt.Errorf("write plan: %w", err)
		}
		if _, err := fmt.Fprintln(out, sqlDiagnosticComment(ps.SQL+";")); err != nil {
			return fmt.Errorf("write plan: %w", err)
		}
		return nil
	}
	if ps.Execution == planner.ExecutionPartitionedRetype {
		// Run as written, the statement rebuilds every partition's index
		// under ACCESS EXCLUSIVE on the whole tree, so it is commented out
		// like a refusal.
		if _, err := fmt.Fprintln(out, "-- only the engine runs this retype, building a copy of each partition's index while the table keeps taking writes, then swapping them in under a brief lock: use pg-sprite migrate --desired or pg-sprite migrate --alter"); err != nil {
			return fmt.Errorf("write plan: %w", err)
		}
		if _, err := fmt.Fprintln(out, sqlDiagnosticComment(ps.SQL+";")); err != nil {
			return fmt.Errorf("write plan: %w", err)
		}
		return nil
	}
	if len(ps.ExecSQL) > 0 && ps.ExecSQL[0] != ps.SQL {
		if _, err := fmt.Fprintf(out, "-- safer form the engine would run (not equivalent; each step in its own transaction — see %s):\n",
			onlineDDLReferenceURL); err != nil {
			return fmt.Errorf("write plan: %w", err)
		}
		for _, safer := range ps.ExecSQL {
			if _, err := fmt.Fprintln(out, sqlDiagnosticComment("  "+safer+";")); err != nil {
				return fmt.Errorf("write plan: %w", err)
			}
		}
	}
	if ps.Destructive {
		if _, err := fmt.Fprintln(out, "-- destructive"); err != nil {
			return fmt.Errorf("write plan: %w", err)
		}
	}
	if _, err := fmt.Fprintf(out, "%s;\n", ps.SQL); err != nil {
		return fmt.Errorf("write plan: %w", err)
	}
	return nil
}

// writeEngineOnlyBuild emits a statement only the engine's partition-aware
// build runs, commented out with the commands that run it.
func writeEngineOnlyBuild(out io.Writer, ps plan.Statement) error {
	if _, err := fmt.Fprintln(out, "-- only the engine runs this build, one partition at a time: use pg-sprite migrate --desired or pg-sprite migrate --alter"); err != nil {
		return fmt.Errorf("write plan: %w", err)
	}
	if _, err := fmt.Fprintln(out, sqlDiagnosticComment(ps.SQL+";")); err != nil {
		return fmt.Errorf("write plan: %w", err)
	}
	return nil
}

// annotate renders one statement's route annotation: the route, the
// distinct decision reasons, and the availability note for an operation
// its backend does not carry in this build.
func annotate(ps plan.Statement) string {
	var reasons []string
	seen := map[planner.Reason]bool{}
	for _, d := range ps.Decisions {
		if !seen[d.Reason] {
			seen[d.Reason] = true
			reasons = append(reasons, string(d.Reason))
		}
	}
	s := fmt.Sprintf("%s (%s)", ps.Route, strings.Join(reasons, ", "))
	switch ps.Disposition {
	case router.DispositionUnavailable:
		s += ": needs the " + string(ps.Backend) + " backend, which does not carry this operation yet"
	case router.DispositionRewriteRequired:
		// diff derives a renamed column as a drop and an add and never
		// emits a rename, so a rewrite-required statement here blocks.
		s += ": blocks as submitted and no online rewrite was constructed — the engine will not run it"
	case router.DispositionRefuse:
		s += ": refused — the engine will not run it"
	}
	return s
}

// runFmt canonicalizes a desired-state schema file with
// statement.FormatDesired: the file is admitted by ParseDesiredFile — the
// same front door diff and migrate --desired use, so a file that declares row
// security is accepted too — and printed back in the deparser's canonical
// form, in the order the admitted file reports its statements (policy
// comments last). Offline — no database.
// Commented input is refused (statement.ErrCommentLoss): the parser drops
// comments, and a formatter must never silently discard content.
func (c *FmtCmd) runFmt(in io.Reader, out io.Writer) error {
	var src []byte
	var err error
	if c.Path == "" {
		if src, err = io.ReadAll(in); err != nil {
			return fmt.Errorf("read schema from stdin: %w", err)
		}
	} else if src, err = os.ReadFile(c.Path); err != nil {
		return fmt.Errorf("read schema file: %w", err)
	}
	formatted, err := statement.FormatDesired(string(src))
	if err != nil {
		return err
	}
	if _, err := io.WriteString(out, formatted); err != nil {
		return fmt.Errorf("write formatted schema: %w", err)
	}
	return nil
}
