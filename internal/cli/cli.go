// Package cli defines the pg-sprite command tree (Kong): migrate and
// status (the optimistic front door), pull, diff, and fmt (the declarative
// front door), lint and suggest (the offline checker and advisor),
// capabilities (the embedded support matrix), reap (the orphan-slot
// reaper), and discard (abandon a stopped copy-and-swap run).
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"time"

	"github.com/alecthomas/kong"

	"github.com/block/pg-sprite/pkg/copier"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/schemachange"
)

// CLI is the root command tree.
type CLI struct {
	Version kong.VersionFlag `help:"Print version and exit."`

	Migrate      MigrateCmd      `cmd:"" help:"Run a schema change safely."`
	Pull         PullCmd         `cmd:"" help:"Export live tables to new desired-state schema files. Output is create-only: a second run into a populated directory fails per table; delete or move existing files to refresh them."`
	Diff         DiffCmd         `cmd:"" help:"Diff a desired-state schema file, or every desired file under a directory, against the live schema, or diff two directories of schema files on a scratch database."`
	Fmt          FmtCmd          `cmd:"" help:"Canonicalize a schema file."`
	Lint         LintCmd         `cmd:"" help:"Lint DDL for unsafe patterns."`
	Suggest      SuggestCmd      `cmd:"" help:"Recommend safer native forms for risky DDL."`
	Capabilities CapabilitiesCmd `cmd:"" help:"Print the embedded support matrix."`
	Status       StatusCmd       `cmd:"" help:"Report pg-sprite's live sessions and every copy-and-swap run with a checkpoint row, running or stopped, with its replication slot and write fence."`
	Reap         ReapCmd         `cmd:"" help:"Drop the orphan replication slots and publications that stopped copy-and-swap runs left in the connected database."`
	Discard      DiscardCmd      `cmd:"" help:"Abandon a stopped copy-and-swap run on one table without running its change: drop its shadow table, its write fence or replication slot and publication, and its checkpoint row."`
}

// New returns a command tree for kong.Parse. The version is the same
// release-stamped value the binary prints for --version; requiring it here
// means a caller cannot build the tree and leave the capabilities output
// reporting a default.
func New(version string) *CLI {
	return &CLI{Capabilities: CapabilitiesCmd{version: version}}
}

// DBFlags are the connection flags shared by every command that talks to the
// database, so every entry point carries the same bounded session defaults.
type DBFlags struct {
	URL          string `help:"PostgreSQL connection URL or key=value DSN." env:"PGSPRITE_URL" required:""`
	SessionFlags `embed:""`
}

// Config translates the flags into the connectivity layer's configuration.
func (f DBFlags) Config() dbconn.Config { return f.config(f.URL) }

// SessionFlags are the connection flags other than the URL: how a session is
// secured and bounded, and where its diagnostics go. Every command that
// connects embeds them, through DBFlags or, for diff, beside a URL of its
// own that a run between two directories does not take.
type SessionFlags struct {
	CACert           string        `help:"CA bundle path for verify-full TLS. Overrides the URL's sslmode: every network host is verified against the bundle, with no plaintext or unverified fallback; refused with sslmode=disable. RDS/Aurora endpoints verify with the embedded bundle automatically, every host of a multi-host URL included." env:"PGSPRITE_CA_CERT" type:"existingfile"`
	RequirePQTLS     bool          `name:"require-pq-tls" help:"Refuse every connection whose TLS handshake does not negotiate a post-quantum key exchange (X25519MLKEM768). The URL must verify the server (sslmode=verify-full or verify-ca, or --ca-cert), and the server must support the group: PostgreSQL 18 or later with it in ssl_groups. Behind a pooler it covers the hop to the pooler only." env:"PGSPRITE_REQUIRE_PQ_TLS"`
	LockTimeout      time.Duration `help:"Session lock_timeout applied to every statement. At least 1ms; 0 uses the default. Under migrate --copy-and-swap it is also the lock_timeout of every step that locks the table, its shadow, or the old table (the copy-and-swap guide lists them; see --cutover-attempts for the swap), and must then be shorter than 15s, whatever the statement routes to. Under discard it is the lock_timeout of the shadow drop and the write fence removal, and how long the fence removal first waits outside the lock queue for a reader or writer of the table to leave, and must be shorter than their 30s statement timeout." default:"3s"`
	StatementTimeout time.Duration `help:"Session statement_timeout applied to every statement. At least 1ms; 0 uses the default." default:"30s"`
	Debug            bool          `help:"Log statement-level tracing and lifecycle diagnostics to stderr."`

	// diagOut overrides the diagnostics destination (stderr) in tests. Kong
	// ignores unexported fields.
	diagOut io.Writer
}

// config translates the flags into the connectivity layer's configuration
// for a connection to url. The tracer is wired only under --debug: dbconn skips statement tracing
// entirely for a nil logger. The pool's default size is raised to what a
// copy-and-swap run with the copier's default workers needs, so a small
// host's default pool is not refused; a pool_max_conns in the URL is the
// operator's choice and is kept as given.
func (f SessionFlags) config(url string) dbconn.Config {
	cfg := dbconn.Config{
		URL:              url,
		CACertPath:       f.CACert,
		RequirePQTLS:     f.RequirePQTLS,
		LockTimeout:      f.LockTimeout,
		StatementTimeout: f.StatementTimeout,
		MaxConnsFloor:    migrate.CopySwapMinConns(copier.Options{}),
	}
	if f.Debug {
		cfg.Logger = f.diag()
	}
	return cfg
}

// diag returns the diagnostics logger: debug-level text on stderr (or the
// test override) under --debug, a discarding logger otherwise. Diagnostics
// never share stdout with command output.
func (f SessionFlags) diag() *slog.Logger {
	if !f.Debug {
		return slog.New(slog.DiscardHandler)
	}
	out := f.diagOut
	if out == nil {
		out = os.Stderr
	}
	return slog.New(slog.NewTextHandler(out, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// diagWriter is the diagnostics stream: stderr, or the test override.
func (f SessionFlags) diagWriter() io.Writer {
	if f.diagOut != nil {
		return f.diagOut
	}
	return os.Stderr
}

// audit returns the operator audit logger: info-level text on stderr (or
// the test override), always on — an audit record of a deliberate safety
// override (warn) or of a resumed copy-and-swap run (info) must not depend
// on --debug. Only operator records belong here: whatever is printed at
// info or above reaches every user, so diagnostics go to the --debug
// logger instead. The machine-readable counterpart of an override is the
// verdict itself.
func (f SessionFlags) audit() *slog.Logger {
	out := f.diagOut
	if out == nil {
		out = os.Stderr
	}
	return slog.New(slog.NewTextHandler(out, &slog.HandlerOptions{Level: slog.LevelInfo}))
}

// MigrateCmd runs a schema change (imperative front-end): classify the
// statement, substitute the planner's safer native sequence by default when
// the submitted form blocks, and execute every step under bounded budgets.
// Everything the engine cannot run safely is refused with an explicit
// verdict.
type MigrateCmd struct {
	DBFlags     `embed:""`
	OutputFlags `embed:""`

	Alter             string        `help:"Imperative ALTER statement to run. Its -- and /* */ comments are removed before it is planned, and the plan and verdict say so (comments_removed)." name:"alter"`
	Desired           string        `help:"Converge one table from a desired SQL file (one CREATE TABLE, one enum type, or a partitions file of CREATE TABLE ... PARTITION OF statements for one parent, whose missing partitions run as the online create); mutually exclusive with --alter." type:"existingfile"`
	DropTable         string        `help:"Drop one whole table, such as one whose desired file was deleted, after review: DROP TABLE without CASCADE, in one transaction under --lock-timeout and --statement-timeout. With --dry-run it prints the table's definition, everything the drop removes, and the fingerprint to pin, and executes nothing. The run needs --expect-fingerprint with that fingerprint and --allow-destructive naming the table, or it is refused (exit 2, reason destructive-change); a table whose definition changed since the review is refused (exit 2, reason plan-fingerprint-mismatch), and is read again under its lock, dropping nothing when it changed (exit 1, code dropped-object-drift). A table that is missing, partitioned, a partition, in an inheritance hierarchy, or that a view, another table's foreign key, or another object depends on is never dropped (exit 1, its executor code). Mutually exclusive with --alter and --desired." name:"drop-table" placeholder:"SCHEMA.TABLE"`
	Schema            string        `help:"Target schema for --desired." default:"public"`
	ExtensionSchema   []string      `help:"Schema whose extension types, functions, and operators the desired file names unqualified, such as extensions for a column typed citext; repeat or comma-separate for several, searched in order after --schema and public. Plans still print each such name qualified. Not supported for a file that declares row security. Requires --desired." name:"extension-schema" placeholder:"SCHEMA"`
	ForeignKeySchema  []string      `help:"Schema other than --schema whose tables the desired file's foreign keys may reference, such as auth for a key into auth.users; repeat or comma-separate for several. Without it the plan refuses every reference into another schema. Not supported for a file that declares an enum type. Requires --desired." name:"foreign-key-schema" placeholder:"SCHEMA"`
	RefuseForeignKeys bool          `help:"Refuse a plan that adds a foreign key, for a project that keeps foreign keys out of its schema: an ALTER TABLE ... ADD FOREIGN KEY, or the CREATE TABLE of a new table that declares one, is refused before anything runs (exit 2, reason foreign-key-refused). A foreign key the live table already has is left alone, and so is its drop. A file that declares row security is refused whole when it declares a foreign key. Off by default. Cannot be combined with --alter, which runs the reviewed statement as written." name:"refuse-foreign-keys" env:"PGSPRITE_REFUSE_FOREIGN_KEYS"`
	MaxTableSize      byteSize      `help:"Size threshold above which the optimistic attempt is skipped, measured as the table's full on-disk footprint: heap, indexes, and TOAST, all partitions (binary units: B, KiB, MiB, GiB, TiB; KB, MB, GB, TB are binary too). Planner-proven online steps (concurrent index builds, constraint validation) are not size-guarded." default:"1GiB"`
	IndexBuildTimeout time.Duration `help:"Overall bound (statement_timeout) for one concurrent index build step; expect large tables to need a generous value." default:"30m"`
	ValidateTimeout   time.Duration `help:"Overall bound (statement_timeout) for one VALIDATE CONSTRAINT step; expect large tables to need a generous value." default:"30m"`
	Force             string        `help:"Run the submitted form as-is, overriding a safer-sequence substitution or a rewrite-required/backend-unavailable refusal. The value is the typed acknowledgement: it must name the resolved schema-qualified target table exactly. The forced run is still parsed, preflighted, size-guarded, and budget-bounded; planner refusals (no known safe path) and unsupported statement kinds cannot be forced. Cannot be combined with --desired." placeholder:"SCHEMA.TABLE"`
	AcceptBlocking    string        `help:"Run one refused blocking index statement as-is, without online safety: a plain single-relation DROP INDEX (not CASCADE), REINDEX INDEX, or REINDEX TABLE. The plain DROP INDEX of a partitioned table's invalid index, the leftover of an unfinished partitioned index build, does not need it: that runs as the proven drop under --allow-destructive alone, and ends executed (exit 0) whether or not this flag, which must still name the table, is given. The value is the typed acknowledgement: it must name the schema-qualified table whose lock you accept (the index's owning table) exactly. The statement runs in an engine-owned transaction under --lock-timeout and an explicitly supplied --statement-timeout, which must be longer than --lock-timeout; an exhausted lock budget refuses (exit 2), a cancelled or failed statement fails (exit 1), a commit exits 3. Every other refusal stands. A DROP INDEX also needs --allow-destructive naming the same table, or it is refused (exit 2, reason destructive-change). With --desired it names the desired file's table, requires --expect-fingerprint and --allow-destructive, and lifts only the reviewed plan's drop of a partitioned table's index, which runs as a plain DROP INDEX under the same budgets. Cannot be combined with --force or --dry-run." placeholder:"SCHEMA.TABLE"`
	AllowDestructive  string        `help:"Run a statement that discards live data or structure: DROP COLUMN, DROP CONSTRAINT, ALTER COLUMN ... DROP NOT NULL, a DROP INDEX run under --accept-blocking, or the plain DROP INDEX of a partitioned table's invalid index, the leftover of an unfinished partitioned index build, which runs with this acknowledgement alone once no build of it is running. Without it such a statement is refused (exit 2, reason destructive-change) before anything runs, on every route it could take. The value is the typed acknowledgement: it must name the resolved schema-qualified target table exactly (for a DROP INDEX, the index's owning table). It acknowledges only the loss: the statement is still classified, routed, preflighted, size-guarded, and budget-bounded, and a statement that also needs --force or --accept-blocking needs both. With --dry-run the plan is reported as the acknowledged run would take it. With --desired it names the desired file's table and requires --expect-fingerprint: a plan that drops anything runs only when the run pins the plan you reviewed, and the acknowledgement lifts only that plan's destructive statements; a desired index drop runs as DROP INDEX CONCURRENTLY, and a partitioned table's index, which has no concurrent drop, also needs --accept-blocking. With --drop-table it names the table to drop and requires --expect-fingerprint." name:"allow-destructive" placeholder:"SCHEMA.TABLE"`
	ExpectFingerprint string        `help:"Pin the reviewed desired-state plan: the run refuses, and executes nothing, unless the plan derived at run time has this fingerprint, the sha256:... value diff --desired prints. With --allow-destructive it is how a desired file that drops live structure runs. With --drop-table it pins the table definition the --drop-table dry run printed. Requires --desired or --drop-table." name:"expect-fingerprint" placeholder:"sha256:..."`
	LockAttempts      int           `help:"Maximum bounded attempts when native DDL exceeds lock_timeout; 1 disables retry." default:"3"`
	LockBackoff       time.Duration `help:"Initial exponential backoff between lock-timeout attempts." default:"100ms"`
	LockBackoffMax    time.Duration `help:"Maximum exponential backoff between lock-timeout attempts." default:"1s"`
	CopyAndSwap       bool          `help:"Preview: open the copy-and-swap route for this run. A statement the planner routes to copy-and-swap (a column retype and the other changes PostgreSQL can only apply by rewriting the table) is otherwise refused before anything runs (exit 2, reason copy-and-swap-refused, cause copy-and-swap-not-enabled); every native route is unaffected. The route is still preflighted, size-guarded, and governed by --free-disk, --slot-lag-ceiling, --cutover-attempts, --lock-timeout, --keep-old, --block-writes, and --restart. A --dry-run without it reports the same refusal the run gives; with it, the dry run also runs the route's preflight under those flags, writing nothing, and reports the refusal or the plan the run with the same flags gives." name:"copy-and-swap"`
	FreeDisk          byteSize      `help:"Free space on the volume the table lives on, for a statement the planner routes to copy-and-swap; the preflight refuses the run when the shadow table and its indexes would not fit, and a live run also when they and the --slot-lag-ceiling (1GiB unless set) would not fit together; a resumed run is asked only for what is left to grow, less the shadow and slot WAL the stopped run already holds (binary units: B, KiB, MiB, GiB, TiB; KB, MB, GB, TB are binary too). Unset means no space and refuses. A --dry-run checks it the same way, with --desired too, where the run checks it once against the live table before any planned statement runs." name:"free-disk" placeholder:"SIZE"`
	SlotLagCeiling    byteSize      `help:"WAL a live copy-and-swap's replication slot may hold before the run stops: a stop threshold checked each catch-up cycle, not a limit the server enforces. A resume checks it once more before it starts, against the WAL the slot already holds unconfirmed, and is refused (resume-slot-backlog) over it. The slot and the saved progress stay for the next run to resume from, and the stopped slot keeps retaining WAL while the source takes writes, so resume promptly or drop it deliberately. A positive whole number of bytes, optionally with a binary unit (B, KiB, MiB, GiB, TiB; KB, MB, GB, TB are binary too). Unset is 1GiB. A live run needs more than about 15 seconds and a catch-up cycle of the cluster's WAL (the copy's own writes included), with margin, or it stops with cause wal-retained even while it keeps up. Raise it when a run stopped with cause wal-retained or wal-retained-hard-limit and no open or prepared write transaction holds the WAL back, or with cause stream-behind, whose slot keeps more unconfirmed WAL than the ceiling after the stop (raise it with margin above what the slot holds unconfirmed at the resume), with free space on the volume for the WAL the slot may hold: the preflight counts the ceiling once against --free-disk beside the shadow table, while the slot may reach about three times it, plus a catch-up cycle of the cluster's WAL, before the run stops. A --dry-run counts it against --free-disk the same way. Cannot be combined with --block-writes, whose run holds no slot." name:"slot-lag-ceiling" placeholder:"SIZE"`
	CutoverAttempts   int           `help:"Attempts a copy-and-swap's cutover makes to take its brief ACCESS EXCLUSIVE lock before the run stops (exit 1, code budget-lock-exceeded), with the shadow table and saved progress kept for the next run to resume from. Each attempt waits up to --lock-timeout, outside the lock queue, for a reader or writer of the table to finish, then requests the lock for at most --lock-timeout; a live run first waits outside the queue for the whole budget, still streaming, before its swap. A reader that holds the table through the cutover stops the run after about the attempts times --lock-timeout, plus a backoff of 0.5s, 1s, and so on between attempts: 20s with the defaults, and about 172s at the largest values allowed. Lower it, or --lock-timeout, to give way sooner on a hot table; raise it to wait longer on a busy one, knowing that a --block-writes run keeps the table's writes blocked for that whole wait and after the stop, and that each queued lock request on a live run stalls the application for up to --lock-timeout. Between 1 and 10; unset is 5." name:"cutover-attempts" placeholder:"N"`
	KeepOld           bool          `help:"After a copy-and-swap, keep the retained source table under its _old name for a rollback window you end by hand, instead of dropping it before the run reports done. A --dry-run names the choice in its plan." name:"keep-old"`
	BlockWrites       string        `help:"Offline mode: block the table's writes for the length of a copy-and-swap: the run fences writes instead of streaming them through a replication slot, and needs no logical decoding from the server, but every write that reaches the fence fails with SQLSTATE 55006 until the swap; if the run stops or is killed first, writes keep failing until it is finished (the same command again, --block-writes included) or abandoned (pg-sprite discard SCHEMA.TABLE). The value is the typed acknowledgement: it must name the resolved schema-qualified target table exactly. Cannot be combined with --desired." name:"block-writes" placeholder:"SCHEMA.TABLE"`
	Restart           string        `help:"Start a copy-and-swap over instead of resuming the leftover of an earlier run: the leftover shadow table, checkpoint row, and write fence or replication slot are discarded under the run's lock, then the statement runs from the beginning. The value is the typed acknowledgement: it must name the resolved schema-qualified target table exactly. A leftover whose swap already committed is not discarded; run the statement without this flag to finish it. A --dry-run discards nothing: it checks the route as the run that starts over would. Cannot be combined with --force, --accept-blocking, or --desired." placeholder:"SCHEMA.TABLE"`
	DryRun            bool          `help:"Classify and route the statement, print the plan, and execute nothing. Add it to a run's command line to preview that run: with --alter it takes the run's copy-and-swap flags and runs the route's preflight under them."`
	JSON              bool          `help:"Emit the verdict (or dry-run plan) as JSON."`
	Progress          string        `help:"Show the running change's progress on stderr: the step, operation, percent, and ETA. auto shows it only when stderr is a terminal (TERM=dumb disables it), redrawn in place; always shows it on any stderr, as a plain line per change of step, operation, or ten-percent mark (and every tenth poll that moves a line with no percent) when stderr is not a terminal; never hides it. stdout carries only the verdict either way. Cannot be always with --json or --dry-run." enum:"auto,always,never" default:"auto"`

	RunLock     runLockKey    `help:"Hold this caller-named advisory lock exclusively for the whole run, on a session of pg-sprite's own: one bigint key, in decimal or 0x hexadecimal (0x62757a7a64656c31), taken with the single-bigint form pg_advisory_lock(bigint) and pg_advisory_lock_shared(bigint) use, never the two-argument form, which is a separate key space. An application that serializes its own schema changes on that key passes it here instead of holding it on a connection that could drop while the run goes on. The key is taken before anything is planned and released when the run ends; a key other sessions hold, exclusively or shared, is retried with backoff for --run-lock-wait, never waited for inside pg_advisory_lock, and still held at the end refuses the run (exit 2, reason run-lock-held) with the holders named and nothing executed. A key lost while the run holds it cancels the statement in flight and stops the run before its next statement (exit 1). A --dry-run takes no lock." name:"run-lock" placeholder:"KEY"`
	RunLockWait time.Duration `help:"How long to keep retrying a --run-lock key other sessions hold before the run is refused; 0 makes one attempt. Requires --run-lock." name:"run-lock-wait" default:"1m"`

	AcceptDefaultWriteWindow string `help:"Let an ATTACH PARTITION ... FOR VALUES, or a bare CREATE TABLE ... PARTITION OF ... FOR VALUES, run online on a table that has a DEFAULT partition. To spare the attach a scan of the DEFAULT partition, the run adds a CHECK to it that excludes the new bound, so from then until the attach commits, a write the table routes to the DEFAULT partition inside the new bound fails with SQLSTATE 23514: for as long as that CHECK's validation scans the DEFAULT partition, up to --validate-timeout, and then the attach, or, after a run killed without its cleanup, until the same statement is run again. Without it such an attach is refused (exit 2) before anything runs. The value is the typed acknowledgement: it must name the resolved schema-qualified partitioned table exactly. A DEFAULT bound opens no window, so the flag changes nothing for an ATTACH PARTITION ... DEFAULT or a CREATE TABLE ... PARTITION OF ... DEFAULT, though it is still checked and audited. With --dry-run, the dry run plans the attach or create as the accepted run takes it. Cannot be combined with --force or --desired." name:"accept-default-write-window" placeholder:"SCHEMA.TABLE"`

	// progressInterval overrides how often progress is polled, in tests.
	// Kong ignores unexported fields.
	progressInterval time.Duration
}

// Validate rejects flag combinations with no coherent meaning. A dry run
// reports the plan pg-sprite would execute without an override, so neither
// acknowledgement has anything to acknowledge there; accepting one would
// let an overridden apply ship with a dry run that reported a refusal it
// never checked. --force and --accept-blocking each acknowledge a different
// decision, and a statement reaches one; passing both would leave the audit
// record ambiguous.
// --accept-blocking also requires --statement-timeout on the same command
// line: the shared flag's default would silently become the accepted
// outage bound, so the operator has to state it. Kong records which flags
// the command line actually carried, which is the only place "explicitly
// supplied" is observable — the value alone cannot tell a typed default
// from an inherited one. The copy-and-swap flags combine with an --alter
// dry run, which runs the route's preflight under them and writes nothing,
// so the run's command line with --dry-run added previews that run; a
// desired-state dry run runs no such preflight, so it refuses the ones
// --desired does not already refuse. --restart acknowledges discarding a
// copy-and-swap leftover, so it has no meaning alongside the
// acknowledgements that steer a statement away from
// copy-and-swap. --allow-destructive acknowledges data loss, a different
// risk from the one --force accepts, so the two combine; a dry run with it
// reports the plan the acknowledged run would take, and a restart re-runs
// the same statement, so both combine too. It also combines with
// --accept-blocking, which an accepted DROP INDEX needs both of: one
// accepts the lock, the other the loss.
func (c *MigrateCmd) Validate(kctx *kong.Context) error {
	if err := c.validateInput(); err != nil {
		return err
	}
	if c.Desired == "" && flagSupplied(kctx, "schema") {
		return errors.New("--schema requires --desired; qualify the table in --alter instead")
	}
	if c.Desired == "" && len(c.ExtensionSchema) > 0 {
		return errors.New("--extension-schema requires --desired; qualify extension names in --alter instead")
	}
	if c.Desired == "" && len(c.ForeignKeySchema) > 0 {
		return errors.New("--foreign-key-schema requires --desired; --alter runs a qualified reference as written")
	}
	if c.Alter != "" && c.RefuseForeignKeys {
		return errors.New("--refuse-foreign-keys cannot be combined with --alter, which runs the reviewed statement as written: drop --refuse-foreign-keys, or unset PGSPRITE_REFUSE_FOREIGN_KEYS")
	}
	if c.DryRun && c.Force != "" {
		return errors.New("--force cannot be combined with --dry-run: the dry run reports the unforced plan")
	}
	if c.DryRun && c.AcceptBlocking != "" {
		return errors.New("--accept-blocking cannot be combined with --dry-run: the dry run reports the refusal as it stands")
	}
	if c.Force != "" && c.AcceptBlocking != "" {
		return errors.New("--accept-blocking cannot be combined with --force: each acknowledges a different decision, and a statement reaches one")
	}
	if c.Force != "" && c.AcceptDefaultWriteWindow != "" {
		return errors.New("--accept-default-write-window cannot be combined with --force: the forced ATTACH runs as written and opens no write window to accept")
	}
	if c.Restart != "" && c.Force != "" {
		return errors.New("--restart cannot be combined with --force: a forced run bypasses copy-and-swap, so there is no leftover to discard")
	}
	if c.Restart != "" && c.AcceptBlocking != "" {
		return errors.New("--restart cannot be combined with --accept-blocking: an accepted blocking statement is not a copy-and-swap, so there is no leftover to discard")
	}
	if c.Progress == "always" && c.JSON {
		return errors.New("--progress=always cannot be combined with --json: the machine-readable run shows no progress line")
	}
	if c.Progress == "always" && c.DryRun {
		return errors.New("--progress=always cannot be combined with --dry-run: the dry run executes nothing, so there is no progress to show")
	}
	if c.AcceptBlocking != "" && !flagSupplied(kctx, "statement-timeout") {
		return errors.New("--accept-blocking requires --statement-timeout on the same command line: it is the outage bound you accept after the lock is granted, and the default is not an acknowledgement")
	}
	if c.BlockWrites != "" && flagSupplied(kctx, "slot-lag-ceiling") {
		return errors.New("--slot-lag-ceiling cannot be combined with --block-writes: a run that blocks writes holds no replication slot, so there is no slot lag to bound")
	}
	if err := c.validateRunLock(kctx); err != nil {
		return err
	}
	return c.validateCutoverBudget(kctx)
}

// validateCutoverBudget refuses a copy-and-swap lock budget the run could
// not honour, naming the flag. An explicit --cutover-attempts must be
// between one and schemachange.MaxLockAttempts: zero is the library's
// "unset", so typed on the command line it would silently mean five. With
// the route open, --lock-timeout bounds every lock wait of the run,
// whatever the statement routes to, and must be shorter than half its
// steps' statement timeout: the swap waits for two locks in one
// statement, and two waits that overrun it end the run with no retry.
func (c *MigrateCmd) validateCutoverBudget(kctx *kong.Context) error {
	if flagSupplied(kctx, "cutover-attempts") && (c.CutoverAttempts < 1 || c.CutoverAttempts > schemachange.MaxLockAttempts) {
		return fmt.Errorf("--cutover-attempts must be between 1 and %d, got %d", schemachange.MaxLockAttempts, c.CutoverAttempts)
	}
	if c.CopyAndSwap && 2*c.LockTimeout >= dbconn.DefaultStatementTimeout {
		return fmt.Errorf("--lock-timeout %s bounds every lock wait of the copy-and-swap run once --copy-and-swap opens the route, whatever the statement, and must be shorter than half its steps' %s statement timeout, since the swap waits for two locks in one statement",
			c.LockTimeout, dbconn.DefaultStatementTimeout)
	}
	return nil
}

// flagSupplied reports whether the parsed command line carried the named
// flag, as opposed to the flag holding its default or environment value.
func flagSupplied(kctx *kong.Context, name string) bool {
	for _, el := range kctx.Path {
		if el.Flag != nil && el.Flag.Name == name {
			return true
		}
	}
	return false
}

// Run implements the migrate subcommand.
func (c *MigrateCmd) Run(ctx context.Context) error { return c.run(ctx, os.Stdout) }

// PullCmd exports every table in one schema as a desired-state schema file.
type PullCmd struct {
	DBFlags `embed:""`

	Schema string `help:"Schema containing the tables to export." default:"public"`
	Out    string `help:"Directory for create-only exported .sql files; delete or move existing files before refreshing." short:"o" default:"schema" type:"path"`
}

// Run implements the pull subcommand.
func (c *PullCmd) Run(ctx context.Context) error { return c.run(ctx, os.Stdout) }

// DiffCmd derives statements from a desired-state schema (declarative
// front-end): introspect the live table, materialize the desired state on a
// rolled-back scratch schema, and print the ordered plan without executing
// anything. With --source-dir and --target-dir it reads no live database:
// the source directory's schema, loaded into a scratch database on an
// embedded PostgreSQL or the --scratch-url server, stands in for it.
type DiffCmd struct {
	URL          string `help:"PostgreSQL connection URL or key=value DSN of the database --desired is diffed against. Required with --desired; refused with --source-dir, which never connects to it." env:"PGSPRITE_URL"`
	SessionFlags `embed:""`
	OutputFlags  `embed:""`

	Desired              string   `help:"Path to the desired-state .sql file (one CREATE TABLE with its indexes and row security, one enum type, one sequence, or a partitions file of CREATE TABLE ... PARTITION OF statements for one parent, whose missing partitions the plan creates online), or to a directory: every *.sql file under it, recursively, except those under a name starting with a dot, is diffed in one run over one connection pool, enum types first, then sequences, then tables, then partitions files, each file in path order within its kind and against the live schema on its own, with a verdict per file and a closing summary. Two files that declare one object fail the run. The run exits 1 when any file failed, else 2 when any file was refused, else 0. Required unless --source-dir and --target-dir are given." name:"desired" type:"path" placeholder:"PATH"`
	SourceDir            string   `help:"Diff two directories of schema files without connecting to the database they describe: the schema the *.sql files under DIR declare is loaded into a scratch database that pg-sprite creates and drops when the run ends, on an embedded PostgreSQL it starts for the run or on the --scratch-url server, and every file under --target-dir is diffed against it as a --desired directory run diffs against a live database. Requires --target-dir; cannot be combined with --desired or --url." name:"source-dir" type:"existingdir" placeholder:"DIR"`
	TargetDir            string   `help:"The directory of schema files a --source-dir run plans toward." name:"target-dir" type:"existingdir" placeholder:"DIR"`
	ScratchURL           string   `help:"PostgreSQL connection URL or key=value DSN of a server for a --source-dir run to plan on, in place of the embedded PostgreSQL it starts otherwise. Its role needs CREATEDB: the run creates one database named pg_sprite_scratch_ and a random suffix, works only inside it, and drops it. Use a server with the PostgreSQL version and extensions of the database the files describe." name:"scratch-url" env:"PGSPRITE_SCRATCH_URL" placeholder:"URL"`
	ScratchVersion       int      `help:"PostgreSQL major version (14 to 18) of the embedded server a --source-dir run starts when --scratch-url is not given; match the database the files describe. 0, the default, starts 18. The first run of each version downloads it once from Maven Central into the user cache directory, and every run checks it against the SHA-256 pg-sprite pins for it." name:"scratch-version" placeholder:"MAJOR"`
	Exclude              []string `help:"Leave out of a --desired directory run, or out of both directories of a --source-dir run, each file or directory whose path relative to the directory matches GLOB (path.Match syntax, / separated), such as seeds or schema.sql; a matched directory leaves out everything under it, and * does not cross /. A pattern that matches nothing fails the run; in a --source-dir run, it has to match in one of the two directories. Repeat or comma-separate for several." name:"exclude" placeholder:"GLOB"`
	Schema               string   `help:"Schema containing the live table." default:"public"`
	ExtensionSchema      []string `help:"Schema whose extension types, functions, and operators the desired file names unqualified, such as extensions for a column typed citext; repeat or comma-separate for several, searched in order after --schema and public. Plans still print each such name qualified. Not supported for a file that declares row security." name:"extension-schema" placeholder:"SCHEMA"`
	ForeignKeySchema     []string `help:"Schema other than --schema whose tables the desired file's foreign keys may reference, such as auth for a key into auth.users; repeat or comma-separate for several. Without it the plan refuses every reference into another schema. Not supported for a file that declares an enum type; a --desired directory run applies it to the table files only." name:"foreign-key-schema" placeholder:"SCHEMA"`
	RefuseForeignKeys    bool     `help:"Refuse a plan that adds a foreign key, for a project that keeps foreign keys out of its schema: an ALTER TABLE ... ADD FOREIGN KEY, or the CREATE TABLE of a new table that declares one, is refused (exit 2, reason foreign-key-refused). A foreign key the live table already has is left alone, and so is its drop. A file that declares row security is refused whole when it declares a foreign key. In a --source-dir run it applies to the --target-dir files only. Off by default." name:"refuse-foreign-keys" env:"PGSPRITE_REFUSE_FOREIGN_KEYS"`
	AssumeTablesHoldRows bool     `help:"Plan every live table as one that holds rows, without reading it, for a project whose tables hold rows in production while the database it diffs against does not, such as the scratch database of a --source-dir run: an ADD COLUMN that is NOT NULL with no default, which PostgreSQL refuses on a table with rows, is refused (exit 2, reason not-null-without-default) even when the table is empty. Off by default, which reads whether each table holds rows." name:"assume-tables-hold-rows" env:"PGSPRITE_ASSUME_TABLES_HOLD_ROWS"`
	JSON                 bool     `help:"Emit the plan as JSON."`
	SQL                  bool     `help:"Print the plan as an executable SQL script instead of the diagnostic report."`

	// dryRun is not a flag: migrate --desired --dry-run sets it when it
	// renders its preview through this command's report writer, so the
	// report names the command that executed nothing.
	dryRun bool
	// database is not a flag: a --source-dir run sets it to the scratch
	// database it plans on, on the server --url then names.
	database string
	// source is not a flag: a --source-dir run sets it to the directory it
	// loaded and what only that directory declares, which the directory
	// report names.
	source *loadedSource
	// changes is not a flag: a --desired directory run sets it for each
	// file, and the report writer stores in it whether the printed plan has
	// a statement to run, which tells a file with changes from a converged
	// one.
	changes *bool
}

// Validate rejects flag combinations with no coherent meaning: --json and
// --sql each replace the default report with a different whole-output
// format, so combining them names no single output. A run diffs either
// --desired against --url or --target-dir against --source-dir on
// --scratch-url, so each mode's flags are refused in the other. An --exclude
// pattern that is not a valid glob is rejected before anything is read.
func (c *DiffCmd) Validate() error {
	if c.JSON && c.SQL {
		return errors.New("--sql cannot be combined with --json: each replaces the report with a different format")
	}
	var err error
	if c.betweenDirectories() {
		err = c.validateBetweenDirectories()
	} else {
		err = c.validateAgainstDatabase()
	}
	if err != nil {
		return err
	}
	return validateExcludes(c.Exclude)
}

// betweenDirectories reports whether the run diffs two directories of
// schema files on a scratch database rather than --desired against a live
// one.
func (c *DiffCmd) betweenDirectories() bool {
	return c.SourceDir != "" || c.TargetDir != ""
}

// validateBetweenDirectories holds a --source-dir run to its own flags. It
// never connects to --url, so a URL given there, or left in PGSPRITE_URL,
// is refused rather than ignored: the operator learns that the run plans on
// a scratch database alone instead of believing it read the database --url
// names.
func (c *DiffCmd) validateBetweenDirectories() error {
	switch {
	case c.SourceDir == "":
		return errors.New("--target-dir needs --source-dir: name the directory of schema files to plan from")
	case c.TargetDir == "":
		return errors.New("--source-dir needs --target-dir: name the directory of schema files to plan toward")
	case c.Desired != "":
		return errors.New("--desired cannot be combined with --source-dir: --target-dir already names the desired files")
	case c.URL != "":
		return errors.New("--url cannot be combined with --source-dir, which plans on a scratch database and never connects to --url: drop --url, or unset PGSPRITE_URL")
	case c.ScratchURL != "" && c.ScratchVersion != 0:
		return errors.New("--scratch-version cannot be combined with --scratch-url: it chooses the embedded server, and --scratch-url plans on a server of your own. Drop one, or unset PGSPRITE_SCRATCH_URL")
	case c.ScratchVersion != 0 && !isScratchServerVersion(c.ScratchVersion):
		return fmt.Errorf("--scratch-version %d is not a PostgreSQL major pg-sprite supports: use 14, 15, 16, 17, or 18", c.ScratchVersion)
	case len(c.ExtensionSchema) > 0:
		return errors.New("--extension-schema cannot be combined with --source-dir: the scratch database holds only what the source files declare")
	case len(c.ForeignKeySchema) > 0:
		return errors.New("--foreign-key-schema cannot be combined with --source-dir: the scratch database holds only what the source files declare")
	}
	return nil
}

// validateAgainstDatabase holds a --desired run to its own flags: it needs
// the files and the database to diff them against, and has no use for the
// server a --source-dir run plans on.
func (c *DiffCmd) validateAgainstDatabase() error {
	switch {
	case c.Desired == "":
		return errors.New("missing flags: --desired=PATH, or --source-dir and --target-dir")
	case c.URL == "":
		return errors.New("missing flags: --url=STRING (or set PGSPRITE_URL)")
	case c.ScratchURL != "" && !c.scratchURLFromEnvironment():
		return errors.New("--scratch-url applies only with --source-dir and --target-dir. --desired runs against --url, so drop --scratch-url")
	case c.ScratchVersion != 0:
		return errors.New("--scratch-version applies only with --source-dir and --target-dir. --desired runs against --url, so drop --scratch-version")
	}
	return nil
}

// scratchURLFromEnvironment reports whether --scratch-url holds the value of
// PGSPRITE_SCRATCH_URL. A --desired run ignores that value rather than
// refusing it: an operator who exports it for directory runs still runs
// diff --desired in the same shell, and the run never connects to it.
func (c *DiffCmd) scratchURLFromEnvironment() bool {
	return c.ScratchURL == os.Getenv("PGSPRITE_SCRATCH_URL")
}

// Config translates the connection flags into the connectivity layer's
// configuration for the database --url names.
func (c *DiffCmd) Config() dbconn.Config {
	cfg := c.config(c.URL)
	cfg.Database = c.database
	return cfg
}

// recordChanges stores whether the printed plan has a statement to run when
// a directory run asked for it.
func (c *DiffCmd) recordChanges(changes bool) {
	if c.changes != nil {
		*c.changes = changes
	}
}

// Run implements the diff subcommand.
func (c *DiffCmd) Run(ctx context.Context) error { return c.run(ctx, os.Stdout) }

// FmtCmd canonicalizes a schema file. It is offline — no database flags.
type FmtCmd struct {
	Path string `arg:"" optional:"" help:"Schema file to format; stdin when omitted." type:"existingfile"`
}

// Run implements the fmt subcommand.
func (c *FmtCmd) Run() error { return c.runFmt(os.Stdin, os.Stdout) }

// LintCmd checks a DDL script for patterns the engine would refuse,
// rewrite, or gate. It is offline — no database flags.
type LintCmd struct {
	OutputFlags `embed:""`

	Path      string   `arg:"" optional:"" help:"DDL file to lint; stdin when omitted." type:"existingfile"`
	JSON      bool     `help:"Emit the findings report as JSON."`
	SourceDir string   `help:"Check every *.sql file under DIR, recursively, as a desired schema file, offline and in one run, in the load order diff --desired DIR uses, with a verdict per file and a closing summary. Two files that declare one object fail the run before any file is checked. The run exits 1 when any file failed, else 2 when any file was refused, else 0. Cannot be combined with a file argument or --desired." name:"source-dir" type:"existingdir" placeholder:"DIR"`
	Exclude   []string `help:"Leave out of a --source-dir run each file or directory whose path relative to the directory matches GLOB (path.Match syntax, / separated), such as seeds or schema.sql; a matched directory leaves out everything under it, and * does not cross /. A pattern that matches nothing fails the run. Repeat or comma-separate for several." name:"exclude" placeholder:"GLOB"`
	Desired   bool     `help:"Check the file as a desired schema file (one CREATE TABLE, its indexes, and its row security; one enum type; or the partitions of one table) instead of a DDL script. A file the desired-file admission refuses prints its refusal verdict and exits 2; planning can still refuse what admission does not inspect. Unlike diff and migrate, --desired here takes no value: pass the file as the argument."`
}

// Validate rejects flag combinations with no coherent meaning: --source-dir
// names its own input, so it takes no file argument, and it already checks
// each file as a desired file, so --desired would name a second mode for
// the same run. --exclude only narrows a --source-dir run, and a pattern
// that is not a valid glob is rejected before anything is read.
func (c *LintCmd) Validate() error {
	if c.SourceDir == "" {
		if len(c.Exclude) > 0 {
			return errors.New("--exclude applies only with --source-dir")
		}
		return nil
	}
	if c.Path != "" {
		return errors.New("--source-dir cannot be combined with a file argument: it checks every .sql file under the directory")
	}
	if c.Desired {
		return errors.New("--source-dir cannot be combined with --desired: it already checks each file as a desired schema file")
	}
	return validateExcludes(c.Exclude)
}

// Run implements the lint subcommand.
func (c *LintCmd) Run() error { return c.runLint(os.Stdin, os.Stdout) }

// SuggestCmd maps risky-as-written DDL to the safer native form the engine
// would run instead, with typed caveats. It is offline and advisory — no
// database flags, nothing executes, and it always exits zero.
type SuggestCmd struct {
	OutputFlags `embed:""`

	Path string `arg:"" optional:"" help:"DDL file to advise on; stdin when omitted." type:"existingfile"`
	JSON bool   `help:"Emit the suggestions report as JSON."`
}

// Run implements the suggest subcommand.
func (c *SuggestCmd) Run() error { return c.runSuggest(os.Stdin, os.Stdout) }

// CapabilitiesCmd prints the embedded support matrix without connecting to
// a database.
type CapabilitiesCmd struct {
	OutputFlags `embed:""`

	JSON    bool `help:"Emit the support matrix as JSON."`
	version string
}

// Run implements the capabilities subcommand.
func (c *CapabilitiesCmd) Run() error { return c.run(os.Stdout) }

func (c *CapabilitiesCmd) binaryVersion() string { return c.version }

// StatusCmd reports the engine's live sessions and the copy-and-swap runs
// whose checkpoint rows are still in flight.
type StatusCmd struct {
	DBFlags `embed:""`

	JSON bool `help:"Emit the status report as JSON."`
}

// Run implements the status subcommand.
func (c *StatusCmd) Run(ctx context.Context) error { return c.run(ctx, os.Stdout) }

// ReapCmd drops the engine's orphan replication slots, publications
// included, in the connected database: pgsprite_ slots of the engine's name
// shape that no checkpoint row in a non-terminal phase names and no process
// holds. Slots of other databases are never read.
type ReapCmd struct {
	DBFlags `embed:""`

	DryRun bool `help:"Report which slots a run would drop and which it would keep, and drop nothing. A slot can change hands before a later run: a run then keeps a slot a schema change has claimed or a process holds since."`
	JSON   bool `help:"Emit the report as JSON."`
}

// Run implements the reap subcommand.
func (c *ReapCmd) Run(ctx context.Context) error { return c.run(ctx, os.Stdout) }

// DiscardCmd abandons the stopped copy-and-swap run on one table: whatever
// the run left — its shadow table, its write fence (offline) or replication
// slot and publication (live), and its checkpoint row — is dropped, and the
// change is not run. A run in progress, a run whose swap committed, and a
// change that completed are refused and nothing is dropped.
type DiscardCmd struct {
	DBFlags `embed:""`

	Table string `arg:"" name:"table" placeholder:"SCHEMA.TABLE" help:"The table whose stopped run to discard, named exactly as --restart names it: the schema-qualified name, an unquoted name in lower case."`
	JSON  bool   `help:"Emit the report as JSON."`
}

// Validate refuses a lock budget the discard could not honour, naming the
// flag. --lock-timeout is the lock_timeout of every drop that locks the
// table or its shadow, and those drops run under a 30s statement timeout,
// so a lock timeout no shorter than it would end a lock wait as a
// statement timeout instead.
func (c *DiscardCmd) Validate() error {
	if c.LockTimeout >= dbconn.DefaultStatementTimeout {
		return fmt.Errorf("--lock-timeout %s bounds every lock wait of the discard and must be shorter than its steps' %s statement timeout", c.LockTimeout, dbconn.DefaultStatementTimeout)
	}
	return nil
}

// Run implements the discard subcommand.
func (c *DiscardCmd) Run(ctx context.Context) error { return c.run(ctx, os.Stdout) }
