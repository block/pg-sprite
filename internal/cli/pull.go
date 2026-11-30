package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/verdict"
)

// ErrPullFailed is returned when at least one table could not be
// introspected or written. Render refusals use verdict.ErrRefused instead.
var ErrPullFailed = errors.New("one or more tables could not be pulled")

type pullStatus string

const (
	pullStatusPulled  pullStatus = "pulled"
	pullStatusRefused pullStatus = "refused"
	pullStatusError   pullStatus = "error"
)

type pullResult struct {
	table  string
	path   string
	status pullStatus
	err    error
	// leftOut lists the table's invalid indexes, which the file leaves out
	// because the table does not deliver them, each with what the operator
	// does about it.
	leftOut []leftOutIndex
}

// leftOutIndex is one invalid index a pulled file leaves out.
type leftOutIndex struct {
	name string
	// fix tells the operator what to do about the index. describeLeftOut
	// fills it once it has read the schema's invalid indexes.
	fix string
}

// tablePuller writes one table's file and returns the indexes it left out.
type tablePuller func(context.Context, *pgxpool.Pool, string, string, string) ([]string, error)

func (c *PullCmd) run(ctx context.Context, out io.Writer) error {
	pool, err := dbconn.NewPool(ctx, c.Config())
	if err != nil {
		return err
	}
	defer pool.Close()

	var schemaExists bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_namespace WHERE nspname OPERATOR(pg_catalog.=) $1)`, c.Schema).Scan(&schemaExists); err != nil {
		return fmt.Errorf("check schema %s: %w", c.Schema, err)
	}
	if !schemaExists {
		return fmt.Errorf("schema %q does not exist", c.Schema)
	}
	tables, err := schemadiff.ListManagedTables(ctx, pool, c.Schema)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(c.Out, 0o755); err != nil {
		return fmt.Errorf("create output directory %s: %w", c.Out, err)
	}
	results := pullTables(ctx, pool, c.Schema, c.Out, tables, pullOneTable)
	listErr := describeLeftOut(ctx, pool, c.Schema, results)
	if err := writePullText(out, results); err != nil {
		return err
	}
	if listErr != nil {
		// An operational error takes precedence over a refusal's exit status.
		return errors.Join(ErrPullFailed, listErr)
	}
	return pullResultsError(results)
}

func pullTables(ctx context.Context, pool *pgxpool.Pool, schema, outDir string, tables []string, pull tablePuller) []pullResult {
	results := make([]pullResult, 0, len(tables))
	seenPaths := make(map[string]string, len(tables))
	for _, table := range tables {
		if err := ctx.Err(); err != nil {
			results = append(results, pullResult{table: table, status: pullStatusError, err: err})
			break
		}
		path, err := tableOutputPath(outDir, table)
		if err != nil {
			results = append(results, pullResult{table: table, status: pullStatusError, err: err})
			continue
		}
		pathKey := strings.ToLower(filepath.Base(path))
		if other, ok := seenPaths[pathKey]; ok {
			results = append(results, pullResult{
				table: table, status: pullStatusError,
				err: fmt.Errorf("output file name has a case collision with table %q", other),
			})
			continue
		}
		seenPaths[pathKey] = table
		leftOut, err := pull(ctx, pool, schema, table, path)
		result := pullResult{table: table, path: path, status: pullStatusPulled}
		for _, name := range leftOut {
			result.leftOut = append(result.leftOut, leftOutIndex{name: name})
		}
		if err != nil {
			result.status = pullStatusError
			result.err = err
			if _, ok := errors.AsType[*renderRefusal](err); ok {
				result.status = pullStatusRefused
			}
		}
		results = append(results, result)
	}
	return results
}

func tableOutputPath(outDir, table string) (string, error) {
	name := table + ".sql"
	if filepath.Base(name) != name || name == ".sql" {
		return "", fmt.Errorf("table %q cannot be represented as a safe file name", table)
	}
	return filepath.Join(outDir, name), nil
}

type renderRefusal struct{ err error }

func (e *renderRefusal) Error() string { return e.err.Error() }
func (e *renderRefusal) Unwrap() error { return e.err }

func pullOneTable(ctx context.Context, pool *pgxpool.Pool, schema, table, path string) ([]string, error) {
	model, err := schemadiff.Introspect(ctx, pool, schema, table)
	if err != nil {
		return nil, fmt.Errorf("introspect %s.%s: %w", schema, table, err)
	}
	rendered, err := schemadiff.Render(model)
	if errors.Is(err, schemadiff.ErrUnrenderableRowSecurity) {
		rendered, err = schemadiff.RenderWithRowSecurity(model)
	}
	if err != nil {
		return nil, &renderRefusal{err: err}
	}
	var leftOut []string
	for _, ix := range schemadiff.UnfinishedBuilds(model) {
		if executor.IsQuarantinedIndex(ix.Name) {
			// The recovery renamed this abandoned entry so it can drop it;
			// it is pg-sprite's own debris, not something to fix by hand.
			continue
		}
		leftOut = append(leftOut, ix.Name)
	}
	return leftOut, pullRenderedFile(path, rendered)
}

// describeLeftOut gives each left-out index the fix that fits its state,
// which a single read of the schema's invalid indexes decides. It reads the
// catalog after every file is written, so an index whose build finished in
// the meantime is reported as no longer invalid rather than as one to drop.
// When that read fails, every left-out index gets a fix that holds whatever
// its state, and the error is returned.
func describeLeftOut(ctx context.Context, q schemadiff.Querier, schema string, results []pullResult) error {
	if !anyLeftOut(results) {
		return nil
	}
	invalid, listErr := schemadiff.ListInvalidIndexes(ctx, q, schema)
	byTable := make(map[string]map[string]schemadiff.InvalidIndex)
	for _, ix := range invalid {
		if byTable[ix.Table] == nil {
			byTable[ix.Table] = make(map[string]schemadiff.InvalidIndex)
		}
		byTable[ix.Table][ix.Name] = ix
	}
	for i := range results {
		result := &results[i]
		for j := range result.leftOut {
			index := &result.leftOut[j]
			if listErr != nil {
				index.fix = leftOutFixUnchecked
				continue
			}
			ix, stillInvalid := byTable[result.table][index.name]
			index.fix = leftOutFix(ix, stillInvalid, result.path)
		}
	}
	if listErr != nil {
		return fmt.Errorf("check the left-out indexes for a build still running: %w", listErr)
	}
	return nil
}

func anyLeftOut(results []pullResult) bool {
	for _, result := range results {
		if len(result.leftOut) > 0 {
			return true
		}
	}
	return false
}

// leftOutFixUnchecked is the fix for a left-out index whose build state
// could not be read.
const leftOutFixUnchecked = "invalid; check pg_stat_progress_create_index for a build still running before dropping it with DROP INDEX CONCURRENTLY or rebuilding it with REINDEX INDEX CONCURRENTLY"

// leftOutFix is the fix for one left-out index, given its entry from the
// schema's invalid indexes. A file that leaves out an index a backend is
// still building drops that index once the build finishes, so a running or
// unobservable build is never answered with advice to drop it.
func leftOutFix(ix schemadiff.InvalidIndex, stillInvalid bool, path string) string {
	switch {
	case !stillInvalid:
		return fmt.Sprintf("no longer invalid since the pull read it; remove %s and pull again", path)
	case ix.BuilderPID != 0:
		return fmt.Sprintf("still being built by backend %d; once the build finishes, remove %s and pull again, since this file would drop the index", ix.BuilderPID, path)
	case !ix.BuilderObservable:
		return fmt.Sprintf("invalid, and this role cannot see whether a build is still running; check pg_stat_progress_create_index as a role with pg_read_all_stats: if a build is running, wait for it, then remove %s and pull again; if none is, drop it with DROP INDEX CONCURRENTLY or rebuild it with REINDEX INDEX CONCURRENTLY", path)
	default:
		return "invalid, a concurrent build that did not finish; drop it with DROP INDEX CONCURRENTLY, or rebuild it with REINDEX INDEX CONCURRENTLY"
	}
}

func pullRenderedFile(path, rendered string) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	if _, err := io.WriteString(file, rendered); err != nil {
		closeErr := file.Close()
		removeErr := os.Remove(path)
		return errors.Join(fmt.Errorf("write %s: %w", path, err), closeErr, removeErr)
	}
	if err := file.Close(); err != nil {
		removeErr := os.Remove(path)
		return errors.Join(fmt.Errorf("close %s: %w", path, err), removeErr)
	}
	return nil
}

func writePullText(out io.Writer, results []pullResult) error {
	counts := map[pullStatus]int{}
	for _, result := range results {
		var err error
		switch result.status {
		case pullStatusPulled:
			counts[result.status]++
			_, err = fmt.Fprintf(out, "PULLED  %s -> %s\n", result.table, result.path)
			for _, index := range result.leftOut {
				if err != nil {
					break
				}
				_, err = fmt.Fprintf(out, "  left out index %s: %s\n", index.name, index.fix)
			}
		case pullStatusRefused:
			counts[result.status]++
			_, err = fmt.Fprintf(out, "REFUSED %s: %v\n", result.table, result.err)
		case pullStatusError:
			counts[result.status]++
			_, err = fmt.Fprintf(out, "ERROR   %s: %v\n", result.table, result.err)
		default:
			return fmt.Errorf("write pull report: unexpected pull status %q for table %q", result.status, result.table)
		}
		if err != nil {
			return fmt.Errorf("write pull report: %w", err)
		}
	}
	if _, err := fmt.Fprintf(out, "Summary: %d pulled, %d refused, %d errors\n",
		counts[pullStatusPulled], counts[pullStatusRefused], counts[pullStatusError]); err != nil {
		return fmt.Errorf("write pull report: %w", err)
	}
	return nil
}

func pullResultsError(results []pullResult) error {
	refused := false
	for _, result := range results {
		if result.status == pullStatusError {
			return ErrPullFailed
		}
		refused = refused || result.status == pullStatusRefused
	}
	if refused {
		return verdict.ErrRefused
	}
	return nil
}
