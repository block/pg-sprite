package cli

import (
	"context"
	"fmt"
	"io"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// runDryRun is the imperative dry-run flow: the identical classify-and-route
// pipeline the declarative front-end uses, with the diff step skipped — the
// submitted statement feeds the classifier directly. It prints the routed
// plan and never executes anything. The statement-type gate runs first,
// exactly as it does on apply, so a gated kind dry-runs to the same refusal
// verdict (and refusal exit code) the apply would end in — for a
// single-index DROP INDEX after the same catalog read of the index's kind
// the apply makes, and the plain drop of a partitioned table's invalid
// index, which the apply runs as the proven drop of an unfinished build's
// leftover, dry-runs to that drop's plan or to the refusal the apply gives
// it first; so does the refusal of any statement but the stopped
// one while a copy-and-swap run on the table is stopped, the
// destructive-change gate, unless --allow-destructive names the table, the
// closed copy-and-swap route, unless --copy-and-swap opens it, the opened
// route's preflight under the run's own --block-writes, --free-disk,
// --slot-lag-ceiling, and --restart, which writes nothing, and
// the executor's shape admission of the routed steps, once they are known, when
// no earlier apply check refuses first, the partitioned index and key
// builds' check of a unique key against the tree's partition keys, the
// online attach's checks of its table, its bound, and a DEFAULT partition
// whose write window --accept-default-write-window does not accept, and a
// concurrent detach's read of the tree's pending detaches. So the
// command line of a run with --dry-run added reports what that run would do.
// The checks that need the apply's
// live facts — the size guard and the privilege preflight of a native
// route, which the apply runs before admission, and the copy-and-swap
// route's checks of its own connections and pool — are
// not run. Introspecting the
// target table sharpens type-change classification; a missing table means
// zero facts and a strictly more conservative plan.
func (c *MigrateCmd) runDryRun(ctx context.Context, out io.Writer) error {
	logger := c.diag()
	st, err := statement.ParseOneRemovingComments(c.Alter)
	if err != nil {
		return err
	}
	logger.Debug("statement parsed", "kind", st.Kind(), "schema", st.Schema(), "table", st.Table())
	if v, refused := migrate.Gate(st); refused && !migrate.GateReadsCatalog(st) {
		return c.emitAlter(out, st, v)
	}
	if st.Kind() == statement.KindCreateTable {
		// Past the gate, a CREATE TABLE is a PARTITION OF, which the apply
		// runs as the online create of a partition.
		return c.runCreatePartitionDryRun(ctx, out, st)
	}

	pool, err := dbconn.NewPool(ctx, c.Config())
	if err != nil {
		return err
	}
	defer pool.Close()

	// A single-index DROP INDEX is refused on apply too, but which refusal
	// depends on whether the index is partitioned, so the dry run reads
	// the same catalog the apply does.
	gated, gateRefused, err := migrate.GateWithCatalog(ctx, pool, st)
	if err != nil {
		return err
	}
	if gateRefused {
		return c.emitAlter(out, st, gated)
	}
	// The plain drop of a partitioned table's invalid index passes the gate
	// and runs on apply as the proven drop of an unfinished build's
	// leftover, behind the same stopped-run and destructive refusals, which
	// the dry run reports in its place.
	if migrate.RunsUnfinishedPartitionedIndexDrop(st) {
		report, v, refused, err := migrate.PlanUnfinishedPartitionedIndexDrop(ctx, pool, st, c.options(logger))
		if err != nil {
			return err
		}
		if refused {
			return c.emitAlter(out, st, v)
		}
		return c.writeDryRunReport(out, st, report)
	}

	opts := c.options(logger)
	// The apply hands an index rename and a statement that names a type to
	// its own executor, which rejects every acknowledgement that does not
	// apply to it before it reads the index or type, so the dry run does
	// too: an acknowledgement on a rename of a missing index ends in the
	// acknowledgement error, not the missing index.
	if err := migrate.RejectOwnExecutorAcks(st, opts); err != nil {
		return err
	}
	facts, err := migrate.LiveFacts(ctx, pool, st)
	if err != nil {
		return err
	}
	// The report carries the engine's canonical rendering, not an echo of
	// the submitted text, so both front doors describe the same change
	// with the same string (and the fingerprint agrees across them).
	canonical, err := statement.Canonical(st.SQL())
	if err != nil {
		return err
	}
	classified, err := planner.Classify(canonical, facts.Classifier)
	if err != nil {
		return err
	}
	routed := router.Route([]planner.Plan{classified})
	logger.Debug("statement routed",
		"route", string(classified.Route), "disposition", string(routed.Disposition))
	// Every forecast below of a copy-and-swap run stopped on the table
	// answers from this one read of its checkpoint row, so a row that
	// finishes or is discarded while the dry run reads cannot give a plan
	// whose admissions ran as a resume and whose route shows the current
	// shape.
	stopped, err := migrate.ReadStoppedRun(ctx, pool, facts.Schema, facts.Table)
	if err != nil {
		return err
	}
	// The apply checks that --restart and --block-writes name the target
	// table, and that a restart has a copy-and-swap run to start over,
	// before its stopped-run, destructive, and copy-and-swap gates, and so
	// does the dry run. The apply checks a schema-qualified statement's
	// acknowledgements before it reads the table, so a missing qualified
	// table is checked too; an unqualified one keeps its table-not-found
	// report, since the apply cannot resolve it first.
	tableFound := facts.TableExists == nil || *facts.TableExists
	acksChecked := tableFound || st.Schema() != ""
	if acksChecked {
		if err := migrate.CheckCopySwapAcknowledgements(st, stopped, routed.Statements[0], opts); err != nil {
			return err
		}
	}
	// The apply rejects a destructive and then an accept-default-write-window
	// acknowledgement that does not name the table right after the
	// copy-and-swap ones, and so does the dry run. The dry run has already
	// read the stopped run above, which the restart check needs, so a read
	// that fails ends the dry run in that error ahead of any acknowledgement
	// error the apply would give first; it never admits what the apply
	// refuses.
	if c.AllowDestructive != "" {
		if err := migrate.AdmitAllowDestructiveAck(st, facts.Schema, c.AllowDestructive); err != nil {
			return err
		}
	}
	if c.AcceptDefaultWriteWindow != "" {
		if err := migrate.AdmitAcceptDefaultWriteWindow(st, facts.Schema, c.AcceptDefaultWriteWindow); err != nil {
			return err
		}
	}
	// The apply refuses any statement but the stopped one while a
	// copy-and-swap run on the table is stopped, once it has routed the
	// statement and before its other gates, and so does the dry run. Under
	// --restart the apply discards the stopped run instead, so neither
	// refuses.
	v, refused, err := migrate.AdmitStoppedRun(st, stopped, opts)
	if err != nil {
		return err
	}
	if refused {
		return c.emitAlter(out, st, v)
	}
	// The apply refuses a destructive statement before any route runs it,
	// so without the acknowledgement the dry run ends in that same refusal
	// verdict; with it, the plan below is the one the acknowledged apply
	// takes.
	v, refused, err = migrate.AdmitDestructive(st, facts.Schema, routed.Statements[0], c.AllowDestructive)
	if err != nil {
		return err
	}
	if refused {
		return c.emitAlter(out, st, v)
	}

	report := plan.NewReport(plan.SourceAlter)
	report.Schema = facts.Schema
	report.Table = facts.Table
	report.TableExists = facts.TableExists
	// The apply refuses a statement that would run through copy-and-swap
	// unless --copy-and-swap opens the route, next, and so does the dry run,
	// asking the same gate with the options the apply builds from the same
	// flags. A missing target table keeps its table-not-found report, which
	// exits with the refusal code too: an unqualified one is where the apply
	// stops first.
	if !tableMissing(report) {
		v, refused, err = migrate.AdmitCopySwapRoute(st, stopped, routed.Statements[0], opts)
		if err != nil {
			return err
		}
		if refused {
			return c.emitAlter(out, st, v)
		}
		// The opened route then runs its preflight under the run's
		// --block-writes, --free-disk, --slot-lag-ceiling, and --restart
		// before it writes anything, and so does the dry run, which writes
		// nothing either: a live run without logical decoding, a shadow
		// that would not fit the declared free disk, a table of a shape the
		// route refuses, and a role without the route's privileges end in
		// the apply's refusal verdict.
		v, refused, err = migrate.AdmitCopySwapPreflight(ctx, pool, st, stopped,
			routed.Statements[0], opts)
		if err != nil {
			return err
		}
		if refused {
			return c.emitAlter(out, st, c.cliDiskHeadroomIdiom(v))
		}
	}
	if report.ServerVersion, err = dbconn.ServerVersion(ctx, pool); err != nil {
		return err
	}
	report.Disposition = routed.Disposition
	for _, rs := range routed.Statements {
		ps, err := plan.FromRouted(rs)
		if err != nil {
			return fmt.Errorf("plan statement %q: %w", rs.Statement, err)
		}
		report.Statements = append(report.Statements, ps)
	}
	if facts.Target.Partitioned() {
		// An ADD PRIMARY KEY or ADD UNIQUE runs as the partitioned key build
		// on apply, routed on the submitted statement before the
		// partitioned-parent policy sees the planner's steps.
		if err = plan.RoutePartitionedKeyBuilds(&report); err != nil {
			return err
		}
		// An ADD FOREIGN KEY before PostgreSQL 18 runs as the partitioned
		// foreign key build on apply, routed on the submitted statement
		// before the partitioned-parent policy sees the planner's steps.
		if err = plan.RoutePartitionedForeignKeyBuilds(&report, facts.Target.ServerMajor()); err != nil {
			return err
		}
		// An ATTACH PARTITION ... FOR VALUES runs as the online attach on
		// apply, which builds the proofs the planner cannot, so the dry run
		// plans it as executing rather than rewrite-required.
		if err = plan.RouteOnlineAttach(&report); err != nil {
			return err
		}
		// A retype of columns a plain or unique partitioned index reads
		// runs as the online partitioned retype on apply, not through
		// copy-and-swap, which the router sent it to, so the dry run plans
		// that execution.
		retypes, err := migrate.RunsPartitionedRetype(st, stopped, routed.Statements[0], opts)
		if err != nil {
			return err
		}
		if retypes {
			plan.RoutePartitionedRetype(&report)
		}
		if err = plan.RoutePartitionedParent(&report, facts.Target.ServerMajor()); err != nil {
			return err
		}
	}
	// The apply hands the statement a copy-and-swap run stopped on the
	// table records back to copy-and-swap, whatever it routes to against
	// the table's current shape, and resumes the run, so the dry run plans
	// that resume. A missing target table keeps its table-not-found report.
	if !tableMissing(report) {
		if resume, resumes := migrate.ResumesStoppedRun(st, stopped, opts); resumes {
			if err := plan.ResumeStoppedRun(&report, resume); err != nil {
				return err
			}
		}
	}
	// A refusal the apply decides from the routed steps' shape alone is
	// knowable now, so the dry run ends in that same refusal
	// verdict instead of an executable plan. The checks that need live
	// facts (size guard, privileges) stay the apply's; a missing target
	// table is reported as such, since the apply stops there first. An
	// index rename, an enum value add, and an enum type create are each run
	// by their own executor, not the sequence executor, so the sequence
	// admission does not apply to them.
	if !tableMissing(report) && !runsOwnExecutor(st) {
		for i, ps := range report.Statements {
			if ps.Disposition != router.DispositionExecute {
				continue
			}
			// Only the native route's steps run through the sequence
			// executor; a copy-and-swap statement has none, since the
			// engine builds its shadow from the statement itself, and the
			// route's preflight above already admitted it.
			if ps.Route != planner.RouteNative {
				continue
			}
			// The online partitioned retype runs no sequence executor
			// either: it builds its index copies and runs its swap itself.
			// The index shapes it refuses before the first copy are in the
			// live catalog, so the dry run reads them and ends in the same
			// refusal.
			if ps.Execution == planner.ExecutionPartitionedRetype {
				v, refused, admitErr := migrate.AdmitPartitionedRetypeCatalog(ctx, pool, st, report.Schema, ps.Decisions)
				if admitErr != nil {
					return admitErr
				}
				if refused {
					return c.emitAlter(out, st, v)
				}
				continue
			}
			admit := migrate.AdmitRoutedSteps
			switch ps.Execution {
			case planner.ExecutionPartitionedIndexBuild:
				admit = migrate.AdmitPartitionedIndexRequest
			case planner.ExecutionPartitionedKeyBuild:
				admit = migrate.AdmitPartitionedKeyRequest
			case planner.ExecutionPartitionedForeignKeyBuild:
				admit = migrate.AdmitPartitionedForeignKeyRequest
			case planner.ExecutionOnlineAttach:
				admit = migrate.AdmitOnlineAttachRequest
			}
			v, refused, admitErr := admit(st, report.Schema, ps.ExecSQL)
			if admitErr != nil {
				return admitErr
			}
			if refused {
				return c.emitAlter(out, st, v)
			}
			// A unique index or key must contain the tree's partition keys,
			// and a foreign key's referenced table must be one the build
			// takes, which only the live catalog knows; the build refuses
			// one that does not before it creates anything, and so does the
			// dry run. The foreign key build also refuses a sub-partitioned
			// tree there, and the online attach refuses a table it does not
			// take, a bound it cannot prove, and a DEFAULT partition whose
			// write window is not accepted. An attach whose window the
			// acknowledgement accepts records it on the statement, so the
			// plan says the run will not refuse it.
			if catalogAdmit := c.partitionedCatalogAdmission(ps.Execution, &report.Statements[i].AcceptsDefaultWriteWindow); catalogAdmit != nil {
				v, refused, admitErr = catalogAdmit(ctx, pool, st, report.Schema, ps.ExecSQL)
				if admitErr != nil {
					return admitErr
				}
				if refused {
					return c.emitAlter(out, st, v)
				}
			}
			// A concurrent detach is refused when the table has a DEFAULT
			// partition, which only the live catalog knows. A detach is
			// destructive, so it got this far only under the
			// acknowledgement, which the apply's refusal records.
			v, refused, admitErr = migrate.AdmitDetachPartition(ctx, pool, st, report.Schema, ps.ExecSQL)
			if admitErr != nil {
				return admitErr
			}
			if refused {
				v.AllowedDestructive = ps.Destructive
				return c.emitAlter(out, st, v)
			}
			// The detach then reads the partition's state before it runs:
			// a partition left detach-pending is finished with FINALIZE,
			// which the plan shows in place of the statement, and while
			// another partition of the table is detach-pending the apply
			// fails before anything runs, which the dry run reports with
			// the apply's failed verdict and exit.
			execSQL, v, previewErr := migrate.PreviewDetachPartition(ctx, pool, st, report.Schema, report.Table,
				ps.ExecSQL, opts.Budget.Brief)
			if previewErr != nil {
				if v.Outcome != verdict.OutcomeFailed {
					return previewErr
				}
				v.AllowedDestructive = ps.Destructive
				if emitErr := c.emitAlter(out, st, v); emitErr != nil {
					return emitErr
				}
				return printedVerdictError(v, previewErr)
			}
			report.Statements[i].ExecSQL = execSQL
		}
	}
	if report.Advisories, err = alterAdvisories(report, canonical, facts.Classifier); err != nil {
		return err
	}
	report.Fingerprint = report.ComputeFingerprint()
	return c.writeDryRunReport(out, st, report)
}

// alterAdvisories names each column the canonical statement adds, drops,
// retypes, or renames on the live table described by facts (a renamed
// column by its new name, with its old one), which changes the
// table's row type and fails the application's prepared statements on it,
// as a desired-state plan does. An operation that leaves the live table as
// it is, such as ADD COLUMN IF NOT EXISTS of a column the table has, names
// nothing. Explanatory: the fingerprint does not cover it. A report on a
// missing table carries none: it has no prepared statements to break, and
// the plan is refused.
func alterAdvisories(report plan.Report, canonical string, facts planner.Facts) ([]schemadiff.Advisory, error) {
	if tableMissing(report) {
		return nil, nil
	}
	ops, err := statement.ParseOps(canonical)
	if err != nil {
		return nil, fmt.Errorf("parse operations of %q: %w", canonical, err)
	}
	return schemadiff.AlterRowTypeAdvisories(planner.RowTypeOps(ops, facts)), nil
}

// writeDryRunReport prints the dry run's plan report for st, as JSON or
// text, and returns the refusal sentinel for a plan the run would not
// execute. The report says whether st's comments were removed before it was
// planned, as every --alter verdict does through emitAlter.
func (c *MigrateCmd) writeDryRunReport(out io.Writer, st statement.Statement, report plan.Report) error {
	report.CommentsRemoved = st.CommentsRemoved()
	if c.JSON {
		if err := writeJSON(out, report); err != nil {
			return err
		}
	} else if err := writeDryRunTextWithCopySwapFlags(out, c.palette(out), report, c.copySwapFlags()); err != nil {
		return err
	}
	// A plan execution would not run exits with the refusal code — the same
	// contract migrate uses for refusal verdicts — so CI can gate on the
	// dry run without parsing the report. A missing target table carries
	// the same code: the plan was classified from zero facts and running
	// without --dry-run would fail, so a gate must not read it as green.
	if report.Disposition != router.DispositionExecute || tableMissing(report) {
		return verdict.ErrRefused
	}
	return nil
}

// partitionedCatalogAdmission returns the catalog check a partitioned build
// makes before it creates anything — a unique key against the tree's
// partition keys, a foreign key's referenced table and tree, the online
// attach's table, bound, and DEFAULT partition under the command's
// --accept-default-write-window — or nil for an execution that makes none.
// The online attach's check sets windowAccepted when the attach opens the
// DEFAULT partition's write window and the acknowledgement accepts it.
func (c *MigrateCmd) partitionedCatalogAdmission(e planner.Execution, windowAccepted *bool) func(context.Context, *pgxpool.Pool, statement.Statement, string, []string) (verdict.Verdict, bool, error) {
	switch e {
	case planner.ExecutionOnlineAttach:
		acceptWindow := c.AcceptDefaultWriteWindow != ""
		return func(ctx context.Context, pool *pgxpool.Pool, st statement.Statement, schema string, steps []string) (verdict.Verdict, bool, error) {
			v, refused, window, err := migrate.AdmitOnlineAttachCatalog(ctx, pool, st, schema, steps, acceptWindow)
			*windowAccepted = window == migrate.DefaultWriteWindowAccepted
			return v, refused, err
		}
	case planner.ExecutionPartitionedIndexBuild:
		return migrate.AdmitPartitionedUniqueIndex
	case planner.ExecutionPartitionedKeyBuild:
		return migrate.AdmitPartitionedKeyCatalog
	case planner.ExecutionPartitionedForeignKeyBuild:
		return migrate.AdmitPartitionedForeignKeyCatalog
	default:
		return nil
	}
}

// runsOwnExecutor reports whether the apply runs the statement through an
// executor of its own rather than the sequence executor.
func runsOwnExecutor(st statement.Statement) bool {
	switch st.Kind() {
	case statement.KindRenameIndex, statement.KindAddEnumValue, statement.KindCreateEnumType, statement.KindCreateSequence, statement.KindCreateExtension:
		return true
	}
	return false
}
