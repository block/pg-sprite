package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/verdict"
)

// errDropTableAmbiguous reports a --drop-table name that names a relation
// at more than one of its dots.
var errDropTableAmbiguous = errors.New("the name names more than one relation, splitting at different dots")

// validateDropTableInput rejects the flags a reviewed table drop has no
// use for. The drop takes its two acknowledgements, --expect-fingerprint
// and --allow-destructive, as a desired-state run does: the
// acknowledgement alone accepts a loss nobody pinned, so it needs the pin.
// Every other acknowledgement steers a statement this front door does not
// run, so it is refused rather than ignored.
func (c *MigrateCmd) validateDropTableInput() error {
	for _, other := range []struct {
		flag string
		set  bool
	}{
		{"--alter", c.Alter != ""},
		{"--desired", c.Desired != ""},
		{"--force", c.Force != ""},
		{"--accept-blocking", c.AcceptBlocking != ""},
		{"--restart", c.Restart != ""},
		{"--block-writes", c.BlockWrites != ""},
		{"--accept-default-write-window", c.AcceptDefaultWriteWindow != ""},
		{"--copy-and-swap", c.CopyAndSwap},
		{"--keep-old", c.KeepOld},
	} {
		if other.set {
			return fmt.Errorf("%s cannot be combined with --drop-table: the drop runs one DROP TABLE, which the flag does not steer", other.flag)
		}
	}
	if !strings.Contains(c.DropTable, ".") {
		return fmt.Errorf("--drop-table needs the table as SCHEMA.TABLE, as --allow-destructive names it; got %q", c.DropTable)
	}
	if c.AllowDestructive != "" && c.ExpectFingerprint == "" {
		return errors.New("--allow-destructive with --drop-table requires --expect-fingerprint: a table is dropped only when the run pins the definition you reviewed; " +
			"print it with --drop-table --dry-run, then pass its fingerprint")
	}
	return nil
}

// runDropTable is the reviewed drop of one whole table (migrate.RunDropTable):
// the front door for a table whose desired file was deleted, which
// --desired cannot reach because it plans one file's table. A dry run
// prints the preview, what the drop removes and the fingerprint to pin, and
// executes nothing; it exits with the refusal code unless a run with the
// same flags would drop the table now. A run prints one verdict, as every
// migrate route does: a refusal exits 2, a drop the table's state prevents
// or that fails exits 1, and a drop that committed exits 0.
func (c *MigrateCmd) runDropTable(ctx context.Context, out io.Writer) error {
	logger := c.diag()
	pool, err := dbconn.NewPool(ctx, c.Config())
	if err != nil {
		return err
	}
	defer pool.Close()

	schema, table, err := resolveDropTable(ctx, pool, c.DropTable)
	if err != nil {
		return err
	}
	req := migrate.DropTableRequest{
		Schema: schema, Table: table,
		ExpectedFingerprint: c.ExpectFingerprint, AllowDestructive: c.AllowDestructive,
	}
	if c.DryRun {
		p, err := migrate.PreviewDropTable(ctx, pool, req)
		if err != nil {
			return err
		}
		if err := c.writeDropTablePreview(out, p); err != nil {
			return err
		}
		if p.Disposition != router.DispositionExecute {
			return verdict.ErrRefused
		}
		return nil
	}
	// The acknowledgements travel on the request, bound to the pin; the
	// policy carries none.
	opts, stopProgress, err := c.startProgress(ctx, c.options(logger).WithoutAcknowledgements())
	if err != nil {
		return err
	}
	v, runErr := migrate.RunDropTable(ctx, pool, req, opts)
	stopProgress()
	if runErr != nil {
		if v.Outcome == verdict.OutcomeFailed {
			if emitErr := c.emit(out, v); emitErr != nil {
				return emitErr
			}
		}
		return printedVerdictError(v, runErr)
	}
	return c.emit(out, v)
}

// resolveDropTable splits the engine's flat SCHEMA.TABLE spelling, the one
// --allow-destructive compares against: the schema and table names joined
// by a dot, with no quoting. A name may itself hold a dot, so every dot is
// tried, and the split that names a relation is taken; more than one is
// refused. When no split names one, the first dot splits the name, and the
// preview reports the table missing.
func resolveDropTable(ctx context.Context, pool *pgxpool.Pool, flat string) (schema, table string, err error) {
	var found [][2]string
	first := [2]string{}
	for i := range len(flat) {
		if flat[i] != '.' {
			continue
		}
		s, t := flat[:i], flat[i+1:]
		if first[0] == "" {
			first = [2]string{s, t}
		}
		_, err := schemadiff.Introspect(ctx, pool, s, t)
		switch {
		case errors.Is(err, schemadiff.ErrTableNotFound):
			continue
		case errors.Is(err, schemadiff.ErrNotTable):
			return "", "", fmt.Errorf("--drop-table %s: %w; only a table is dropped", flat, err)
		case err != nil:
			return "", "", fmt.Errorf("look up --drop-table %s: %w", flat, err)
		}
		found = append(found, [2]string{s, t})
	}
	switch len(found) {
	case 0:
		return first[0], first[1], nil
	case 1:
		return found[0][0], found[0][1], nil
	default:
		return "", "", fmt.Errorf("--drop-table %s: %w; nothing was dropped", flat, errDropTableAmbiguous)
	}
}

// writeDropTablePreview prints the preview as JSON, or as text in the
// dry-run report's diagnostic grammar.
func (c *MigrateCmd) writeDropTablePreview(out io.Writer, p migrate.DropTablePreview) error {
	if c.JSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(p); err != nil {
			return fmt.Errorf("write table drop preview: %w", err)
		}
		return nil
	}
	return writeDropTablePreviewText(out, c.palette(out), p)
}

// writeDropTablePreviewText renders the preview: the statement, the
// destructive warning, the definition the drop removes, the refusal when a
// run would refuse, the fingerprint, and the command that runs the reviewed
// drop. Display only — the JSON preview is the machine contract.
func writeDropTablePreviewText(out io.Writer, pal palette, p migrate.DropTablePreview) error {
	w := &stickyWriter{out: out, pal: pal}
	w.entry("statement:")
	w.printf("  %s;\n", p.Statement)
	w.diag("warning", "destructive", "this change drops the table and every row in it; it cannot be undone")
	if p.Definition != "" {
		w.entry("definition:")
		for line := range strings.SplitSeq(strings.TrimSuffix(p.Definition, "\n"), "\n") {
			w.printf("  %s\n", line)
		}
	}
	runnable := p.Disposition == router.DispositionExecute
	acknowledgeable := p.Reason == verdict.ReasonDestructiveChange
	switch {
	case runnable:
	case acknowledgeable:
		// The apply entry below names the two flags the run needs.
	case p.Code != "":
		w.diag("error", string(p.Code), p.Detail)
	default:
		w.diag("error", string(p.Reason), p.Detail)
	}
	w.entry("plan:")
	switch {
	case runnable:
		w.printf("  %s (PostgreSQL %s) — 1 table to drop\n", p.Qualified(), p.ServerVersion)
	case acknowledgeable:
		w.printf("  %s (PostgreSQL %s) — 1 table to drop, refused until the run pins it and names the table\n", p.Qualified(), p.ServerVersion)
	default:
		w.printf("  %s (PostgreSQL %s) — refused, nothing would be dropped\n", p.Qualified(), p.ServerVersion)
	}
	if p.Fingerprint != "" {
		w.entry("fingerprint:")
		w.printf("  %s\n", p.Fingerprint)
	}
	w.entry("dry-run:")
	w.printf("  nothing was executed\n")
	if !runnable && !acknowledgeable {
		return w.err
	}
	table := shellWord(p.Qualified())
	w.entry("apply:")
	w.printf("  pg-sprite migrate --drop-table %s --expect-fingerprint %s --allow-destructive %s\n", table, p.Fingerprint, table)
	text := "drops the table only while it still has the definition above, read again under its lock; review the definition and back up the rows first"
	for _, line := range wrapWords(text, dryRunTextWidth-2) {
		w.printf("  %s\n", line)
	}
	return w.err
}
