package cli

import (
	"context"
	"fmt"
	"io"
	"log/slog"

	"github.com/block/pg-sprite/pkg/copier"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// run is the migrate flow: parse the statement, gate its type before
// dialing, and hand it to the engine's imperative pipeline (pkg/migrate),
// which classifies, routes, executes, and ends in exactly one verdict.
// Refusal verdicts are printed to out and returned as verdict.ErrRefused so
// the entry point maps them to the refusal exit code; an execution failure
// prints a failed verdict — the stable executor code plus the committed
// prefix — and still returns the operational error, behind a line that
// points at the verdict when the verdict states it. --dry-run diverts to
// the classify-and-route plan instead.
func (c *MigrateCmd) run(ctx context.Context, out io.Writer) error {
	if err := c.validateInput(); err != nil {
		return err
	}
	if c.Desired != "" {
		return c.runDesired(ctx, out)
	}
	if c.DropTable != "" {
		return c.runDropTable(ctx, out)
	}
	if c.DryRun {
		return c.runDryRun(ctx, out)
	}
	logger := c.diag()
	st, err := statement.ParseOneRemovingComments(c.Alter)
	if err != nil {
		return err
	}
	logger.Debug("statement parsed", "kind", st.Kind(), "schema", st.Schema(), "table", st.Table())
	// Gate before dialing so an unsupported statement kind refuses without
	// a database connection. Run re-checks the gate — this early check is
	// an ordering choice, not the safety boundary. An eligible refusal the
	// operator acknowledged with --accept-blocking needs the database: Run
	// resolves the locked table and executes. So does a single-index DROP
	// INDEX, whose refusal depends on whether the index is partitioned.
	if v, refused := migrate.Gate(st); refused && !c.acceptsRefusal(v) && !migrate.GateReadsCatalog(st) {
		return c.emitAlter(out, st, cliSaferIdiom(st, v))
	}

	pool, err := dbconn.NewPool(ctx, c.Config())
	if err != nil {
		return err
	}
	defer pool.Close()

	opts, stopProgress, err := c.startProgress(ctx, c.options(logger))
	if err != nil {
		return err
	}
	v, runErr := migrate.Run(ctx, pool, st, opts)
	stopProgress()
	v = cliPoolSizeIdiom(c.cliDiskHeadroomIdiom(v))
	if runErr != nil {
		// The failed verdict is the error's machine-readable twin on
		// stdout, while the error itself still returns so the process
		// exits 1, not the refusal code. An error without a verdict means
		// the pipeline stopped before reaching one.
		if v.Outcome == verdict.OutcomeFailed {
			if emitErr := c.emit(out, v); emitErr != nil {
				return emitErr
			}
		}
		return printedVerdictError(v, runErr)
	}
	return c.emit(out, v)
}

// options is the engine policy this command wires from its flags. With no
// flags set it must equal [migrate.DefaultOptions] field for field — the
// defaults test pins the two together so the CLI's flag defaults and the
// library's sanctioned starting point cannot drift. The audit logger is
// wired here, always on: the library discards a nil Audit, and a
// deliberate safety override on this front door must be visible even
// without --debug.
func (c *MigrateCmd) options(logger *slog.Logger) migrate.Options {
	return migrate.Options{
		Force:             c.Force,
		AcceptBlocking:    c.AcceptBlocking,
		AllowDestructive:  c.AllowDestructive,
		MaxTableSizeBytes: int64(c.MaxTableSize),
		Budget: executor.SequenceBudget{
			Brief:      executor.Budget{LockTimeout: c.LockTimeout, StatementTimeout: c.StatementTimeout},
			Concurrent: executor.ConcurrentBudget{Overall: c.IndexBuildTimeout},
			Validate:   executor.ValidateBudget{LockTimeout: c.LockTimeout, Overall: c.ValidateTimeout},
		},
		Retry:      c.retryPolicy(),
		Logger:     logger,
		Audit:      c.audit(),
		Connection: c.Config(),
		CopySwap: migrate.CopySwapOptions{
			Enabled:             c.CopyAndSwap,
			Connection:          c.Config(),
			FreeDiskBytes:       int64(c.FreeDisk),
			SlotLagCeilingBytes: int64(c.SlotLagCeiling),
			MaxPartitions:       c.MaxPartitions,
			CutoverLockAttempts: c.CutoverAttempts,
			LockTimeout:         c.LockTimeout,
			KeepOld:             c.KeepOld,
			BlockWrites:         c.BlockWrites,
			Restart:             c.Restart,
		},
		AcceptDefaultWriteWindow: c.AcceptDefaultWriteWindow,
		RunLock:                  c.runLock(),
	}
}

// acceptsRefusal reports whether --accept-blocking applies to a gate
// refusal: the flag is present and the refusal's in-process identity is in
// the eligible set. Ineligible refusals print and exit exactly as they do
// without the flag.
func (c *MigrateCmd) acceptsRefusal(v verdict.Verdict) bool {
	_, ok := migrate.AcceptedRefusal(c.AcceptBlocking, v)
	return ok
}

// cliSaferIdiom attaches this front door's actionable spelling to a gate
// refusal whose safer path is the declarative front door: the library
// names the concept, each front door owns its own syntax. A refused
// CREATE TABLE ... PARTITION OF is a capability boundary the declarative
// front door refuses too, so it gets no pointer there.
func cliSaferIdiom(st statement.Statement, v verdict.Verdict) verdict.Verdict {
	if st.Kind() == statement.KindCreateTable && v.Class != verdict.ClassCapabilityBoundary {
		v.SaferIdiom = "pg-sprite diff --desired schema.sql"
	}
	return v
}

// cliDiskHeadroomIdiom attaches this front door's spelling to the
// copy-and-swap disk-headroom refusal when the operator passed no free
// space at all: the library says the volume's free space was not measured,
// and the flag that measures it is this front door's to name. A refusal
// against a size the operator did pass is left as the library put it; the
// number is the answer then, not the flag.
func (c *MigrateCmd) cliDiskHeadroomIdiom(v verdict.Verdict) verdict.Verdict {
	if v.Cause != verdict.Cause(preflight.CopySwapCauseDiskHeadroom) {
		return v
	}
	if c.FreeDisk != 0 {
		return v
	}
	v.Detail += "; pass --free-disk SIZE with the free space on the volume the table lives on"
	return v
}

// cliPoolSizeIdiom attaches this front door's spelling to a pool-too-small
// verdict. The CLI sizes its own pool to what copy-and-swap needs, so the
// refusal only reaches an operator whose --url names a smaller
// pool_max_conns; the copy's worker count is not a CLI setting.
func cliPoolSizeIdiom(v verdict.Verdict) verdict.Verdict {
	if v.Code != string(executor.CodePoolTooSmall) {
		return v
	}
	v.Detail += fmt.Sprintf("; with the CLI, set pool_max_conns to %d or more in --url, or leave it out and the CLI sizes the pool",
		migrate.CopySwapMinConns(copier.Options{}))
	return v
}

func (c *MigrateCmd) retryPolicy() executor.RetryPolicy {
	// Programmatic callers do not pass through Kong's default population.
	// Preserve the safe defaults for a zero-valued command while rejecting
	// partially configured or invalid policies in the executor.
	if c.LockAttempts == 0 && c.LockBackoff == 0 && c.LockBackoffMax == 0 {
		return executor.DefaultRetryPolicy()
	}
	return executor.RetryPolicy{
		MaxAttempts:    c.LockAttempts,
		InitialBackoff: c.LockBackoff,
		MaxBackoff:     c.LockBackoffMax,
		HolderWait:     executor.DefaultHolderWait,
	}
}

// emitAlter is emit for a verdict the --alter front door reaches without
// migrate.Run, which discloses its own: the verdict says whether st's
// comments were removed before it was gated and planned.
func (c *MigrateCmd) emitAlter(out io.Writer, st statement.Statement, v verdict.Verdict) error {
	return c.emit(out, migrate.DiscloseCommentsRemoved(st, v))
}

// emit prints the verdict in the selected format and returns the sentinel
// the entry point maps to the outcome's exit code: ErrRefused for a refusal
// and ErrAcceptedBlocking for a commit without an online-safety guarantee,
// so neither can be read as online-safe exit 0 or as an operational error. A
// failed verdict returns nil here; its caller returns the run error, which
// is what exits 1. The JSON contract stays plain; the human rendering styles
// its labels.
func (c *MigrateCmd) emit(out io.Writer, v verdict.Verdict) error {
	if c.JSON {
		text, err := v.JSON()
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintln(out, text); err != nil {
			return fmt.Errorf("write verdict: %w", err)
		}
	} else if err := writeVerdictText(out, c.palette(out), v); err != nil {
		return err
	}
	switch v.Outcome {
	case verdict.OutcomeRefused:
		return verdict.ErrRefused
	case verdict.OutcomeExecutedWithoutOnlineSafety:
		return verdict.ErrAcceptedBlocking
	default:
		return nil
	}
}
