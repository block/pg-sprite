package cli

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/verdict"
)

// scratchDatabasePrefix starts the name of every database a --source-dir run
// creates, so an operator can tell one left behind by a killed run from the
// server's own databases.
const scratchDatabasePrefix = "pg_sprite_scratch_"

// scratchDropTimeout bounds the drop of the scratch database, which runs
// even when the run was interrupted.
const scratchDropTimeout = 30 * time.Second

// SQLSTATEs the scratch flow reads.
const (
	sqlstateUndefinedTable    = "42P01"
	sqlstateUndefinedObject   = "42704"
	sqlstateDuplicateDatabase = "42P04"
)

// runBetweenDirectories diffs --target-dir against --source-dir without
// connecting to the database the files describe. It creates a scratch
// database on the --scratch-url server, or on an embedded server it starts
// when --scratch-url is not given, loads the schema the source files
// declare into it, and diffs every target file against it the way a
// --desired directory run diffs against a live database, printing the same
// per-file sections and summary. The scratch database is dropped, and the
// embedded server stopped, when the run ends, whether it succeeded, failed,
// or was interrupted.
func (c *DiffCmd) runBetweenDirectories(ctx context.Context, out io.Writer) (err error) {
	sources, targets, err := c.betweenDirectoriesEntries()
	if err != nil {
		return err
	}
	sourceOnly := sourceOnlyObjects(sources, targets)

	serverURL, serverName := c.ScratchURL, "the --scratch-url server"
	if serverURL == "" {
		cacheDir, err := scratchBinaryCacheDir()
		if err != nil {
			return err
		}
		c.noteDefaultScratchVersion()
		server, err := startScratchServer(ctx, scratchServerOptions{
			major:      c.scratchVersion(),
			cacheDir:   cacheDir,
			repository: scratchBinaryRepository,
			client:     http.DefaultClient,
			log:        c.scratchServerLog(),
			notice:     c.diagWriter(),
		})
		if err != nil {
			return err
		}
		c.diag().Debug("started embedded PostgreSQL server", "version", c.scratchVersion(), "directory", server.dir)
		defer func() {
			err = withCleanupError(err, server.stop())
		}()
		serverURL, serverName = server.url, fmt.Sprintf("the embedded PostgreSQL %d server", c.scratchVersion())
	}
	scratch, err := createScratchDatabase(ctx, c.config(serverURL), serverName)
	if err != nil {
		return err
	}
	c.diag().Debug("created scratch database", "database", scratch.name)
	defer func() {
		err = withCleanupError(err, scratch.drop(ctx))
	}()
	if err := scratch.load(ctx, c.Schema, sources); err != nil {
		return err
	}

	planCmd := *c
	planCmd.SourceDir, planCmd.TargetDir, planCmd.ScratchURL, planCmd.ScratchVersion = "", "", "", 0
	planCmd.URL = serverURL
	planCmd.database = scratch.name
	planCmd.Desired = c.TargetDir
	planCmd.source = &loadedSource{dir: c.SourceDir, only: sourceOnly}
	return planCmd.diffEntries(ctx, out, targets)
}

// withCleanupError is the run's result once one of its cleanups, the drop
// of the scratch database or the stop of the embedded server, has run.
// Something left behind fails the run and is printed, whatever the plans
// said: a refusal or an accepted-blocking verdict exits with its own code
// and prints no error, so keeping its identity would leave the operator no
// word of what was left. Their verdicts are already printed, so the cleanup
// error alone replaces them. Any other error is kept beside it.
func withCleanupError(runErr, cleanupErr error) error {
	switch {
	case cleanupErr == nil:
		return runErr
	case runErr == nil, isVerdictOutcome(runErr):
		return cleanupErr
	default:
		return errors.Join(runErr, cleanupErr)
	}
}

// scratchVersion is the PostgreSQL major of the embedded server the run
// starts.
func (c *DiffCmd) scratchVersion() int {
	if c.ScratchVersion == 0 {
		return defaultScratchServerVersion
	}
	return c.ScratchVersion
}

// noteDefaultScratchVersion tells the operator on stderr which major the
// embedded server runs when --scratch-version is not given. A plan depends
// on the major, and the default is the newest, which accepts syntax an
// older target rejects.
func (c *DiffCmd) noteDefaultScratchVersion() {
	if c.ScratchVersion != 0 {
		return
	}
	_, _ = fmt.Fprintf(c.diagWriter(), "pg-sprite: planning on PostgreSQL %d, the default. Pass --scratch-version with the major of the database the files describe.\n", defaultScratchServerVersion)
}

// scratchServerLog is where the embedded server's own log goes: the
// diagnostics stream under --debug, nowhere otherwise. It never goes to
// stdout, which carries the plans and the --json document.
func (c *DiffCmd) scratchServerLog() io.Writer {
	if c.Debug {
		return c.diagWriter()
	}
	return io.Discard
}

// isVerdictOutcome reports whether err is a verdict the command already
// printed, which the entry point maps to its own exit code without printing
// it again.
func isVerdictOutcome(err error) bool {
	return errors.Is(err, verdict.ErrRefused) || errors.Is(err, verdict.ErrAcceptedBlocking)
}

// betweenDirectoriesEntries reads and admits the files of both
// directories, before any database is created. An --exclude pattern applies
// to both and has to match in one of them, since a file left out of one
// version of a schema is often absent from the other. The source schema has
// to be loaded whole for the plan to mean anything, so a source file no
// kind admits fails the run, unlike a target file, which is refused in its
// own section while the rest are planned. Two files of one directory that
// declare one object fail the run, as they fail a --desired directory run.
// A source directory with no file left to load is an empty schema, so the
// first schema files of a project can be planned against it.
func (c *DiffCmd) betweenDirectoriesEntries() (sources, targets []desiredEntry, err error) {
	matched := make([]bool, len(c.Exclude))
	sourcePaths, err := collectDesiredFiles(c.SourceDir, c.Exclude, matched)
	if err != nil {
		return nil, nil, err
	}
	targetPaths, err := walkDesiredFiles(c.TargetDir, c.Exclude, matched)
	if err != nil {
		return nil, nil, err
	}
	if err := refuseUnmatchedExcludes(c.Exclude, matched, c.SourceDir, c.TargetDir); err != nil {
		return nil, nil, err
	}
	sources = classifyDesiredFiles(sourcePaths)
	for _, entry := range sources {
		if entry.kind == desiredKindUnsupported {
			return nil, nil, fmt.Errorf("source file %s is not a desired schema file, so its schema cannot be loaded. Leave it out with --exclude, or fix it: %w", entry.path, entry.err)
		}
	}
	if err := refuseDuplicateDeclarations(sources); err != nil {
		return nil, nil, err
	}
	targets = classifyDesiredFiles(targetPaths)
	if err := refuseDuplicateDeclarations(targets); err != nil {
		return nil, nil, err
	}
	return sources, targets, nil
}

// sourceOnlyObjects lists, in load order, what a source file declares and
// no target file does, named by kind. diff plans no drop for them, so the
// run names them rather than reporting the target as converged. Objects
// are matched as refuseDuplicateDeclarations matches them. A partitions
// file's claim on its parent's partition set is not an object, so each of
// its partitions is named instead.
func sourceOnlyObjects(sources, targets []desiredEntry) []string {
	declared := map[declaredObject]bool{}
	for _, entry := range targets {
		for _, object := range entry.declares() {
			declared[object] = true
		}
	}
	var only []string
	for _, entry := range sources {
		for _, object := range entry.declares() {
			if object.namespace == partitionSetNamespace || declared[object] {
				continue
			}
			only = append(only, entry.kind.noun()+" "+object.name)
		}
	}
	return only
}

// noun names the kind of object an admitted file declares, as the source
// only list names it.
func (k desiredKind) noun() string {
	switch k {
	case desiredKindEnumType:
		return "enum type"
	case desiredKindSequence:
		return "sequence"
	case desiredKindTable:
		return "table"
	case desiredKindPartitions:
		return "partition"
	default:
		return string(k)
	}
}

// loadedSource is what the directory report of a --source-dir run says about
// the source: the directory loaded into the scratch database, and what only
// it declares.
type loadedSource struct {
	dir  string
	only []string
}

// writeLoadedSource opens a --source-dir run's text or --sql output by
// naming the directory each plan reads as the live schema, since every plan
// section says "live" for what is the source loaded into the scratch
// database.
func writeLoadedSource(w *stickyWriter, sqlFormat bool, source *loadedSource) {
	if source == nil {
		return
	}
	const meaning = "loaded into a scratch database, which each plan below reads as the live schema"
	if sqlFormat {
		w.printf("%s%s\n", blankLineAfterFirst(w), sqlDiagnosticComment("source directory: "+source.dir+"\n  "+meaning))
		return
	}
	w.entry("source directory: " + source.dir)
	w.printf("  %s\n", meaning)
}

// scratchDatabase is the database a --source-dir run plans on: created
// under a random name on the --scratch-url server or the embedded server,
// and dropped by the same run.
type scratchDatabase struct {
	name string
	// cfg connects to the server's own database, from which the scratch
	// database is created and dropped.
	cfg dbconn.Config
	// server names the server in errors: the --scratch-url server, or the
	// embedded server the run started.
	server string
}

// createScratchDatabase creates a database with a fresh random name on the
// server cfg connects to, which errors call server. A CREATE DATABASE that
// fails may still have committed, such as when the run is interrupted while
// it waits for the server's reply, so a failed create drops the name it
// chose. The one exception is a name that already exists, which belongs to
// someone else.
func createScratchDatabase(ctx context.Context, cfg dbconn.Config, server string) (scratchDatabase, error) {
	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		return scratchDatabase{}, fmt.Errorf("name the scratch database: %w", err)
	}
	scratch := scratchDatabase{name: scratchDatabasePrefix + hex.EncodeToString(suffix), cfg: cfg, server: server}
	admin, err := dbconn.NewPool(ctx, cfg)
	if err != nil {
		return scratchDatabase{}, fmt.Errorf("connect to %s: %w", server, err)
	}
	defer admin.Close()
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{scratch.name}.Sanitize()); err != nil {
		if hasSQLState(err, sqlstateInsufficientPrivilege) {
			return scratchDatabase{}, fmt.Errorf("the role of %s cannot create the scratch database. Grant it CREATEDB, or use a server where it has it: %w", server, err)
		}
		createErr := fmt.Errorf("create scratch database %s on %s: %w", scratch.name, server, err)
		if hasSQLState(err, sqlstateDuplicateDatabase) {
			return scratchDatabase{}, createErr
		}
		return scratchDatabase{}, errors.Join(createErr, scratch.dropAfterFailedCreate(ctx))
	}
	return scratch, nil
}

// load runs the statements of every source file on the scratch database,
// each file in its own transaction under the search_path an apply runs it
// under (executor.AttemptSearchPath), so the unqualified names a desired
// file uses land where --schema says the live tables live, and a name only
// public holds resolves as it does on a live database. Files load in the
// directory's load order. A file that
// names a table or type a later file declares, such as a foreign key to a
// table whose path sorts after its own, is retried once the others have
// loaded; a file that still fails when no other file can load fails the
// run.
func (s scratchDatabase) load(ctx context.Context, schema string, entries []desiredEntry) error {
	cfg := s.cfg
	cfg.Database = s.name
	pool, err := dbconn.NewPool(ctx, cfg)
	if err != nil {
		return fmt.Errorf("connect to scratch database %s: %w", s.name, err)
	}
	defer pool.Close()
	if schema != "public" {
		if _, err := pool.Exec(ctx, "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize()); err != nil {
			return fmt.Errorf("create schema %s in scratch database %s: %w", schema, s.name, err)
		}
	}
	pending := entries
	for len(pending) > 0 {
		var waiting []desiredEntry
		var firstWaitErr error
		for _, entry := range pending {
			err := loadSourceFile(ctx, pool, schema, entry)
			switch {
			case err == nil:
			case namesAnObjectNotYetLoaded(err):
				waiting = append(waiting, entry)
				if firstWaitErr == nil {
					firstWaitErr = err
				}
			default:
				return fmt.Errorf("load source file %s into the scratch database: %w", entry.path, err)
			}
		}
		if len(waiting) == len(pending) {
			return fmt.Errorf("load source file %s into the scratch database: %w", waiting[0].path, firstWaitErr)
		}
		pending = waiting
	}
	return nil
}

// loadSourceFile runs one admitted file's statements in one transaction.
func loadSourceFile(ctx context.Context, pool *pgxpool.Pool, schema string, entry desiredEntry) error {
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, dbconn.LocalSearchPath(executor.AttemptSearchPath(schema, nil)...)); err != nil {
			return fmt.Errorf("set search_path: %w", err)
		}
		for _, st := range entry.file.Statements() {
			if _, err := tx.Exec(ctx, st.SQL()); err != nil {
				return err
			}
		}
		return nil
	})
}

// namesAnObjectNotYetLoaded reports whether a file failed because it names
// a table or type that no file has created yet.
func namesAnObjectNotYetLoaded(err error) bool {
	return hasSQLState(err, sqlstateUndefinedTable) || hasSQLState(err, sqlstateUndefinedObject)
}

// drop drops the scratch database. It runs on a context of its own, so an
// interrupted run still removes what it created; the pools on the scratch
// database are closed before it runs.
func (s scratchDatabase) drop(ctx context.Context) error {
	return s.dropWithStatus(ctx, "which is left behind")
}

// dropAfterFailedCreate drops the scratch database after its CREATE DATABASE
// failed. The create most likely never committed, so a failed drop says the
// database may be left behind rather than that it is.
func (s scratchDatabase) dropAfterFailedCreate(ctx context.Context) error {
	return s.dropWithStatus(ctx, "which may be left behind if its create went through")
}

// dropWithStatus drops the scratch database, and a failure names it with
// leftBehind, which says what the operator may have to clean up.
func (s scratchDatabase) dropWithStatus(ctx context.Context, leftBehind string) error {
	dropCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), scratchDropTimeout)
	defer cancel()
	admin, err := dbconn.NewPool(dropCtx, s.cfg)
	if err != nil {
		return fmt.Errorf("connect to %s to drop scratch database %s, %s: %w", s.server, s.name, leftBehind, err)
	}
	defer admin.Close()
	if _, err := admin.Exec(dropCtx, "DROP DATABASE IF EXISTS "+pgx.Identifier{s.name}.Sanitize()); err != nil {
		return fmt.Errorf("drop scratch database %s, %s: %w", s.name, leftBehind, err)
	}
	return nil
}

// hasSQLState reports whether err carries a PostgreSQL error with code.
func hasSQLState(err error, code string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == code
}

// writeSourceOnly names, before a --source-dir run's summary, what only the
// source declares, so a target with no file for a table does not read as
// converged.
func writeSourceOnly(w *stickyWriter, sqlFormat bool, objects []string) {
	if len(objects) == 0 {
		return
	}
	lines := make([]string, 0, len(objects))
	for _, object := range objects {
		lines = append(lines, fmt.Sprintf("%s: no target file declares it, and diff plans no drop.", object))
	}
	if sqlFormat {
		w.printf("\n%s\n", sqlDiagnosticComment("source only:\n  "+strings.Join(lines, "\n  ")))
		return
	}
	w.entry("source only:")
	for _, line := range lines {
		w.printf("  %s\n", line)
	}
}
