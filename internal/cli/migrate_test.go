package cli

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/alecthomas/kong"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/verdict"
)

// parseMigrate runs args through the real command grammar so these tests
// exercise the same flag-to-field path production does.
func parseMigrate(t *testing.T, args ...string) *MigrateCmd {
	t.Helper()
	c := New("test")
	k, err := kong.New(c, kong.Vars{"version": "test"})
	require.NoError(t, err)
	_, err = k.Parse(append([]string{
		"migrate",
		"--url", "postgres://user@localhost:5432/app",
		"--alter", "ALTER TABLE t ADD COLUMN c int",
	}, args...))
	require.NoError(t, err)
	return &c.Migrate
}

// A dry run reports the unforced plan, so pairing it with the --force
// acknowledgement is a contradiction the grammar rejects up front rather
// than silently ignoring the override.
func TestForceRejectedWithDryRun(t *testing.T) {
	c := New("test")
	k, err := kong.New(c, kong.Vars{"version": "test"})
	require.NoError(t, err)
	_, err = k.Parse([]string{
		"migrate",
		"--url", "postgres://user@localhost:5432/app",
		"--alter", "ALTER TABLE t ALTER COLUMN c TYPE text",
		"--dry-run",
		"--force", "public.t",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--force cannot be combined with --dry-run")
}

// --accept-blocking is an acknowledgement of an outage bound, so the grammar
// requires the bound to be spelled on the same command line: the default
// statement_timeout is a policy, not a decision the operator made for this
// statement. The two acknowledgements name different decisions, so both at
// once is a contradiction the grammar rejects.
func TestAcceptBlockingFlagGrammar(t *testing.T) {
	parse := func(args ...string) error {
		c := New("test")
		k, err := kong.New(c, kong.Vars{"version": "test"})
		require.NoError(t, err)
		_, err = k.Parse(append([]string{
			"migrate",
			"--url", "postgres://user@localhost:5432/app",
			"--alter", "DROP INDEX public.users_email_idx",
		}, args...))
		return err
	}

	t.Run("requires --statement-timeout", func(t *testing.T) {
		err := parse("--accept-blocking", "public.users")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--accept-blocking requires --statement-timeout")
	})

	t.Run("rejects --dry-run", func(t *testing.T) {
		err := parse("--accept-blocking", "public.users", "--statement-timeout", "10m", "--dry-run")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--accept-blocking cannot be combined with --dry-run")
	})

	t.Run("accepts an explicit --statement-timeout", func(t *testing.T) {
		require.NoError(t, parse("--accept-blocking", "public.users", "--statement-timeout", "10m"))
	})

	t.Run("rejects --force", func(t *testing.T) {
		err := parse("--accept-blocking", "public.users", "--statement-timeout", "10m", "--force", "public.users")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--accept-blocking cannot be combined with --force")
	})

	t.Run("wires the acknowledgement into the engine policy", func(t *testing.T) {
		c := parseMigrate(t, "--accept-blocking", "public.users", "--statement-timeout", "10m")
		got := c.options(nil)
		assert.Equal(t, "public.users", got.AcceptBlocking)
		assert.Equal(t, 10*time.Minute, got.Budget.Brief.StatementTimeout)
	})
}

// The copy-and-swap policy flags govern a run the planner routes to that
// backend: the preview opt-in that opens the route at all, the connection
// the route's dedicated sessions dial from, the free space the preflight
// sizes the shadow against, and the two operator choices. They reach the
// engine policy as typed values — a size in bytes, not the flag's spelling
// — and an --alter dry run takes them as the run does, so it can run the
// route's preflight under them.
func TestCopySwapFlagsWireIntoEnginePolicy(t *testing.T) {
	t.Run("wires the opt-in, connection, free space, and choices", func(t *testing.T) {
		c := parseMigrate(t, "--copy-and-swap", "--free-disk", "20GiB", "--keep-old", "--block-writes", "app.orders")
		got := c.options(nil).CopySwap
		assert.True(t, got.Enabled)
		assert.Equal(t, c.Config(), got.Connection)
		assert.Equal(t, int64(20<<30), got.FreeDiskBytes)
		assert.True(t, got.KeepOld)
		assert.Equal(t, "app.orders", got.BlockWrites)
	})

	t.Run("defaults to the closed route, no free space, and the live path", func(t *testing.T) {
		got := parseMigrate(t).options(nil).CopySwap
		assert.False(t, got.Enabled, "the preview route opens only on the explicit flag")
		assert.Zero(t, got.FreeDiskBytes)
		assert.False(t, got.KeepOld)
		assert.Empty(t, got.BlockWrites)
	})

	// Blocking a table's writes needs the table named: a bare
	// --block-writes is a parse error rather than a fence on whatever table
	// the statement names.
	t.Run("rejects --block-writes without the table", func(t *testing.T) {
		c := New("test")
		k, err := kong.New(c, kong.Vars{"version": "test"})
		require.NoError(t, err)
		_, err = k.Parse([]string{
			"migrate",
			"--url", "postgres://user@localhost:5432/app",
			"--alter", "ALTER TABLE t ALTER COLUMN c TYPE bigint",
			"--block-writes",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--block-writes")
	})

	// The declarative front door never takes a table offline for writes:
	// the derived plan, not the operator, would decide how many fenced
	// copies run, so the acknowledgement is a usage error there. It is
	// decided at parse, before the command parses the desired file or dials
	// the server: the file below is not SQL and nothing listens on the port.
	t.Run("rejects --block-writes with --desired", func(t *testing.T) {
		desired := filepath.Join(t.TempDir(), "orders.sql")
		require.NoError(t, os.WriteFile(desired, []byte("this is not SQL"), 0o600))
		c := New("test")
		k, err := kong.New(c, kong.Vars{"version": "test"})
		require.NoError(t, err)
		_, err = k.Parse([]string{
			"migrate",
			"--url", "postgres://user@127.0.0.1:1/app",
			"--desired", desired,
			"--block-writes", "public.orders",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--block-writes cannot be combined with --desired")
	})

	// Under --desired the derived plan, not the operator, decides which
	// stopped run --restart would discard, so the flag is a usage error
	// there that points at the imperative door, decided at parse like the
	// --block-writes case above.
	t.Run("rejects --restart with --desired", func(t *testing.T) {
		desired := filepath.Join(t.TempDir(), "orders.sql")
		require.NoError(t, os.WriteFile(desired, []byte("this is not SQL"), 0o600))
		c := New("test")
		k, err := kong.New(c, kong.Vars{"version": "test"})
		require.NoError(t, err)
		_, err = k.Parse([]string{
			"migrate",
			"--url", "postgres://user@127.0.0.1:1/app",
			"--desired", desired,
			"--restart", "public.orders",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--restart cannot be combined with --desired")
		assert.Contains(t, err.Error(), "migrate --alter --copy-and-swap --restart")
	})

	// A dry run takes --copy-and-swap: whether the route is open decides
	// whether the run refuses a statement routed to it, so the dry run needs
	// it to report the run's outcome.
	t.Run("accepts --copy-and-swap with --dry-run", func(t *testing.T) {
		c := New("test")
		k, err := kong.New(c, kong.Vars{"version": "test"})
		require.NoError(t, err)
		_, err = k.Parse([]string{
			"migrate",
			"--url", "postgres://user@localhost:5432/app",
			"--alter", "ALTER TABLE t ALTER COLUMN c TYPE bigint",
			"--dry-run",
			"--copy-and-swap",
		})
		require.NoError(t, err)
		assert.True(t, c.Migrate.CopyAndSwap)
	})

	// The run's own command line with --dry-run added is a valid dry run:
	// an --alter dry run runs the route's preflight under the run's
	// copy-and-swap flags, so it reports what that run would do instead of
	// making the operator keep a second command line for the preview.
	t.Run("accepts the run's copy-and-swap flags with --dry-run", func(t *testing.T) {
		for _, run := range [][]string{
			{"--copy-and-swap", "--free-disk=1GiB", "--keep-old", "--block-writes=public.t"},
			{"--copy-and-swap", "--free-disk=1GiB", "--slot-lag-ceiling=2GiB", "--cutover-attempts=2", "--keep-old"},
			{"--copy-and-swap", "--free-disk=1GiB", "--keep-old", "--block-writes=public.t", "--restart=public.t"},
		} {
			c := New("test")
			k, err := kong.New(c, kong.Vars{"version": "test"})
			require.NoError(t, err)
			_, err = k.Parse(append([]string{
				"migrate",
				"--url", "postgres://user@localhost:5432/app",
				"--alter", "ALTER TABLE t ALTER COLUMN c TYPE bigint",
				"--dry-run",
			}, run...))
			require.NoError(t, err, "%v", run)
			assert.True(t, c.Migrate.DryRun)
			got := c.Migrate.options(nil).CopySwap
			assert.Equal(t, int64(1<<30), got.FreeDiskBytes, "%v", run)
			assert.True(t, got.KeepOld, "%v", run)
		}
	})

	// A desired-state dry run takes the run's own copy-and-swap flags too:
	// it runs the route's preflight under them once against the live table,
	// as the run's admission does before any planned statement runs.
	t.Run("accepts the run's copy-and-swap flags with --desired --dry-run", func(t *testing.T) {
		desired := filepath.Join(t.TempDir(), "t.sql")
		require.NoError(t, os.WriteFile(desired, []byte("CREATE TABLE t (c bigint);\n"), 0o600))
		c := New("test")
		k, err := kong.New(c, kong.Vars{"version": "test"})
		require.NoError(t, err)
		_, err = k.Parse([]string{
			"migrate",
			"--url", "postgres://user@localhost:5432/app",
			"--desired", desired,
			"--dry-run",
			"--copy-and-swap",
			"--free-disk=1GiB",
			"--slot-lag-ceiling=2GiB",
			"--cutover-attempts=2",
			"--keep-old",
		})
		require.NoError(t, err)
		got := c.Migrate.desiredOptions(nil).CopySwap
		assert.Equal(t, int64(1<<30), got.FreeDiskBytes)
		assert.Equal(t, int64(2<<30), got.SlotLagCeilingBytes)
		assert.Equal(t, 2, got.CutoverLockAttempts)
		assert.True(t, got.KeepOld)
	})

	// An offline run holds no replication slot, so a ceiling typed with
	// --block-writes would bound nothing; the grammar refuses it rather than
	// let the operator believe a WAL bound is in force.
	t.Run("rejects --slot-lag-ceiling with --block-writes", func(t *testing.T) {
		c := New("test")
		k, err := kong.New(c, kong.Vars{"version": "test"})
		require.NoError(t, err)
		_, err = k.Parse([]string{
			"migrate",
			"--url", "postgres://user@localhost:5432/app",
			"--alter", "ALTER TABLE t ALTER COLUMN c TYPE bigint",
			"--copy-and-swap", "--free-disk=1GiB",
			"--block-writes=public.t",
			"--slot-lag-ceiling=2GiB",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--slot-lag-ceiling cannot be combined with --block-writes")
	})
}

// --restart acknowledges discarding a copy-and-swap leftover, so it wires
// into the engine policy as the typed acknowledgement and is refused by the
// grammar wherever no copy-and-swap can run: --force or --accept-blocking
// steer the statement away from the copy-and-swap backend. A dry run takes
// it, checking the route as the run that starts over would.
func TestRestartFlagGrammarAndWiring(t *testing.T) {
	t.Run("wires the acknowledgement into the copy-and-swap policy", func(t *testing.T) {
		got := parseMigrate(t, "--restart", "public.t").options(nil).CopySwap
		assert.Equal(t, "public.t", got.Restart)
	})

	t.Run("defaults to no acknowledgement", func(t *testing.T) {
		assert.Empty(t, parseMigrate(t).options(nil).CopySwap.Restart)
	})

	parse := func(args ...string) error {
		c := New("test")
		k, err := kong.New(c, kong.Vars{"version": "test"})
		require.NoError(t, err)
		_, err = k.Parse(append([]string{
			"migrate",
			"--url", "postgres://user@localhost:5432/app",
			"--alter", "ALTER TABLE t ALTER COLUMN c TYPE bigint",
			"--restart", "public.t",
		}, args...))
		return err
	}
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"force", []string{"--force", "public.t"}, "--restart cannot be combined with --force"},
		{"accept blocking", []string{"--accept-blocking", "public.t", "--statement-timeout", "10s"}, "--restart cannot be combined with --accept-blocking"},
	} {
		t.Run("rejects "+tc.name, func(t *testing.T) {
			err := parse(tc.args...)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

// --accept-default-write-window reaches the engine policy, and is outside the
// grammar where it accepts nothing: --force runs the blocking ATTACH, and a
// desired partitions file never attaches beside a DEFAULT partition. A dry
// run takes it, to plan the attach as the accepted run takes it.
func TestAcceptDefaultWriteWindowFlagGrammarAndWiring(t *testing.T) {
	t.Run("wires the acknowledgement into the policy", func(t *testing.T) {
		got := parseMigrate(t, "--accept-default-write-window", "public.t").options(nil)
		assert.Equal(t, "public.t", got.AcceptDefaultWriteWindow)
	})

	parse := func(args ...string) error {
		c := New("test")
		k, err := kong.New(c, kong.Vars{"version": "test"})
		require.NoError(t, err)
		_, err = k.Parse(append([]string{
			"migrate",
			"--url", "postgres://user@localhost:5432/app",
			"--accept-default-write-window", "public.t",
		}, args...))
		return err
	}
	t.Run("takes a dry run", func(t *testing.T) {
		require.NoError(t, parse("--alter", "ALTER TABLE t ATTACH PARTITION t_1 FOR VALUES IN (1)", "--dry-run"))
	})
	desired := filepath.Join(t.TempDir(), "t.sql")
	require.NoError(t, os.WriteFile(desired, []byte("CREATE TABLE t (id bigint PRIMARY KEY);"), 0600))
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"force", []string{"--alter", "ALTER TABLE t ATTACH PARTITION t_1 FOR VALUES IN (1)", "--force", "public.t"}, "--accept-default-write-window cannot be combined with --force"},
		{"desired", []string{"--desired", desired}, "--accept-default-write-window cannot be combined with --desired"},
	} {
		t.Run("rejects "+tc.name, func(t *testing.T) {
			err := parse(tc.args...)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

// The disk-headroom refusal names the flag that supplies the measurement
// only when no measurement was supplied: the library's wording says the
// space was not measured, and this front door owns the spelling of how to
// measure it. A refusal against a size the operator did pass, and every
// other refusal, pass through untouched.
func TestDiskHeadroomRefusalNamesTheFlagWhenNoneWasPassed(t *testing.T) {
	refused := verdict.Verdict{
		Outcome: verdict.OutcomeRefused,
		Reason:  verdict.ReasonCopyAndSwapRefused,
		Cause:   verdict.Cause(preflight.CopySwapCauseDiskHeadroom),
		Detail:  "free disk space was not measured (0 bytes reported)",
	}

	t.Run("no --free-disk appends the flag", func(t *testing.T) {
		got := parseMigrate(t).cliDiskHeadroomIdiom(refused)
		assert.Equal(t, refused.Detail+"; pass --free-disk SIZE with the free space on the volume the table lives on", got.Detail)
		assert.Equal(t, refused.Cause, got.Cause, "only the detail changes")
	})

	t.Run("a passed --free-disk leaves the refusal as the library put it", func(t *testing.T) {
		got := parseMigrate(t, "--free-disk", "1GiB").cliDiskHeadroomIdiom(refused)
		assert.Equal(t, refused, got)
	})

	t.Run("another cause passes through", func(t *testing.T) {
		other := refused
		other.Cause = verdict.Cause(preflight.CopySwapCauseUnlogged)
		got := parseMigrate(t).cliDiskHeadroomIdiom(other)
		assert.Equal(t, other, got)
	})
}

func TestRetryFlagsWireIntoRetryPolicy(t *testing.T) {
	c := parseMigrate(t,
		"--lock-attempts", "5",
		"--lock-backoff", "250ms",
		"--lock-backoff-max", "2s",
	)
	// Full-struct equality: swapping the backoff fields, inverting the
	// zero-value fallback, or dropping the passthrough must all fail here.
	assert.Equal(t, executor.RetryPolicy{
		MaxAttempts:    5,
		InitialBackoff: 250 * time.Millisecond,
		MaxBackoff:     2 * time.Second,
		HolderWait:     executor.DefaultHolderWait,
	}, c.retryPolicy())
}

// The library's sanctioned starting point and this front door's flag
// defaults are one policy by contract: an embedder starting from
// migrate.DefaultOptions and an operator running the CLI with no flags get
// identical budgets, size guard, and retry. Full-struct equality on each
// policy field, so a drift on either side fails here.
func TestMigrateDefaultsMatchLibraryDefaults(t *testing.T) {
	c := parseMigrate(t)
	got := c.options(nil)
	want := migrate.DefaultOptions()
	assert.Equal(t, want.MaxTableSizeBytes, got.MaxTableSizeBytes)
	assert.Equal(t, want.Budget, got.Budget)
	assert.Equal(t, want.Retry, got.Retry)
}

// The exit-code ladder is a constant↔behavior contract, not only a
// constant↔docs one: each verdict outcome must reach the entry point as the
// sentinel that maps to its documented code. The two committing outcomes
// are the pair that must never be confused — an accepted-blocking commit
// returning nil would exit 0 and claim online safety it does not have. A
// failed verdict returns nil from emit by design; its caller returns the run
// error, which exits 1.
func TestEmitReturnsTheSentinelForEachOutcome(t *testing.T) {
	for _, tc := range []struct {
		outcome verdict.Outcome
		want    error
	}{
		{outcome: verdict.OutcomeExecuted, want: nil},
		{outcome: verdict.OutcomeExecutedViaCopyAndSwap, want: nil},
		{outcome: verdict.OutcomeExecutedWithoutOnlineSafety, want: verdict.ErrAcceptedBlocking},
		{outcome: verdict.OutcomeRefused, want: verdict.ErrRefused},
		{outcome: verdict.OutcomeFailed, want: nil},
	} {
		t.Run(string(tc.outcome), func(t *testing.T) {
			c := parseMigrate(t, "--json")
			var out bytes.Buffer
			got := c.emit(&out, verdict.Verdict{Outcome: tc.outcome, Statement: "ALTER TABLE t ADD COLUMN c int"})
			if tc.want == nil {
				assert.NoError(t, got)
			} else {
				assert.ErrorIs(t, got, tc.want)
			}
			assert.Contains(t, out.String(), fmt.Sprintf(`"outcome": %q`, tc.outcome), "the verdict is printed before the sentinel returns")
		})
	}
}

func TestRetryPolicyDefaults(t *testing.T) {
	t.Run("kong defaults match the executor defaults", func(t *testing.T) {
		c := parseMigrate(t)
		assert.Equal(t, executor.DefaultRetryPolicy(), c.retryPolicy())
	})

	t.Run("zero-valued command falls back to the executor defaults", func(t *testing.T) {
		var c MigrateCmd
		assert.Equal(t, executor.DefaultRetryPolicy(), c.retryPolicy())
	})
}
