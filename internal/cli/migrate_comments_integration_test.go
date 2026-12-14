package cli

import (
	"encoding/json"
	"fmt"
	neturl "net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/verdict"
)

// migrate --alter runs a statement whose subcommands carry a line comment
// as it runs the same statement without the comment. The statement relaxes
// a NOT NULL, which is destructive and so needs --allow-destructive, and
// adds two columns, one NOT NULL with a constant default; the table is
// unqualified, resolved on the session's search_path, which re-emits the
// statement through the deparser that cannot carry comments. Both the dry
// run's plan and the run's verdict carry comments_removed, the dry run's
// fingerprint is the uncommented statement's, and the columns change.
func TestMigrateRunsAnAlterWithALineCommentBetweenSubcommands(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %s.personal_read_frontiers (
			id                bigint PRIMARY KEY,
			through_timestamp timestamptz NOT NULL
		)`, schema))
	require.NoError(t, err)
	u, err := neturl.Parse(url)
	require.NoError(t, err)
	q := u.Query()
	q.Set("options", "-csearch_path="+schema)
	u.RawQuery = q.Encode()

	const commented = `ALTER TABLE personal_read_frontiers
    ALTER COLUMN through_timestamp DROP NOT NULL,
    -- 'default' or 'muted'.
    ADD COLUMN state TEXT NOT NULL DEFAULT 'default',
    ADD COLUMN engaged_at TIMESTAMPTZ`
	const uncommented = `ALTER TABLE personal_read_frontiers
    ALTER COLUMN through_timestamp DROP NOT NULL,
    ADD COLUMN state TEXT NOT NULL DEFAULT 'default',
    ADD COLUMN engaged_at TIMESTAMPTZ`
	table := schema + ".personal_read_frontiers"

	dryRun := func(alter string) plan.Report {
		cmd := newMigrateCmd(u.String(), alter)
		cmd.AllowDestructive = table
		return dryRunPlanOf(t, cmd)
	}
	plain := dryRun(uncommented)
	assert.False(t, plain.CommentsRemoved)
	report := dryRun(commented)
	assert.True(t, report.CommentsRemoved)
	assert.Equal(t, router.DispositionExecute, report.Disposition)
	assert.Equal(t, plain.Fingerprint, report.Fingerprint, "the plan is the uncommented statement's")

	cmd := newMigrateCmd(u.String(), commented)
	cmd.AllowDestructive = table
	cmd.JSON = true
	var out strings.Builder
	require.NoError(t, cmd.run(t.Context(), &out))
	var v verdict.Verdict
	require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
	assert.True(t, v.CommentsRemoved)
	assert.True(t, v.AllowedDestructive)
	assert.Equal(t, table, v.Table)

	var nullable string
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT is_nullable FROM information_schema.columns
		 WHERE table_schema = $1 AND table_name = 'personal_read_frontiers' AND column_name = 'through_timestamp'`,
		schema).Scan(&nullable))
	assert.Equal(t, "YES", nullable)
	var added int
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_schema = $1 AND table_name = 'personal_read_frontiers'
		   AND column_name IN ('state', 'engaged_at')`,
		schema).Scan(&added))
	assert.Equal(t, 2, added)
}

// A schema-qualified ADD COLUMN with a line comment after the table runs too:
// the qualified statement is never re-emitted, but the plan's canonical
// rendering is, so the comment is removed before planning all the same.
// The dry run and the run both say so.
func TestMigrateRunsAQualifiedAddColumnWithALineComment(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %s.t (
			id bigint PRIMARY KEY
		)`, schema))
	require.NoError(t, err)
	alter := fmt.Sprintf(`ALTER TABLE %s.t -- why
    ADD COLUMN note text`, schema)

	report := dryRunPlan(t, url, alter)
	assert.True(t, report.CommentsRemoved)
	assert.Equal(t, router.DispositionExecute, report.Disposition)

	cmd := newMigrateCmd(url, alter)
	cmd.JSON = true
	var out strings.Builder
	require.NoError(t, cmd.run(t.Context(), &out))
	var v verdict.Verdict
	require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
	assert.True(t, v.CommentsRemoved)

	var typ string
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT data_type FROM information_schema.columns
		 WHERE table_schema = $1 AND table_name = 't' AND column_name = 'note'`, schema).Scan(&typ))
	assert.Equal(t, "text", typ)
}

// A refused commented statement says its comments were removed, in the dry
// run and the apply alike: a plain CREATE INDEX, which the gate refuses
// before any connection, and a DROP COLUMN without --allow-destructive,
// which the dry run refuses on admission and the apply inside the run.
// Automation reading a refusal is the reader that most needs to know the
// text it shows was not the text submitted.
func TestMigrateRefusalsOfACommentedStatementSayTheCommentsWereRemoved(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %s.t (
			id bigint PRIMARY KEY,
			a  int
		)`, schema))
	require.NoError(t, err)

	refusals := map[string]string{
		"a blocking index build the gate refuses": fmt.Sprintf(`CREATE INDEX ON %s.t (a) -- for the report`, schema),
		"a destructive change without its acknowledgement": fmt.Sprintf(`ALTER TABLE %s.t
    -- no reader is left
    DROP COLUMN a`, schema),
	}
	for name, alter := range refusals {
		t.Run(name, func(t *testing.T) {
			dryRun, applied := admissionRefusalVerdicts(t, url, alter)
			assert.True(t, dryRun.CommentsRemoved)
			assert.True(t, applied.CommentsRemoved)
		})
	}
}

// The dry run of the proven drop of an unfinished partitioned index build's
// leftover, a plan the library builds, says the statement's comments were
// removed, as the run's verdict does.
func TestMigrateDryRunOfACommentedUnfinishedPartitionedIndexDropSaysTheCommentsWereRemoved(t *testing.T) {
	url, _, schema := seedUnfinishedUniqueBuild(t)
	drop := fmt.Sprintf(`DROP INDEX %s.events_region_ref_key -- the build was killed`, schema)

	dry := newMigrateCmd(url, drop)
	dry.AllowDestructive = schema + ".events"
	report := dryRunPlanOf(t, dry)
	assert.Equal(t, router.DispositionExecute, report.Disposition)
	assert.True(t, report.CommentsRemoved)
}

// A commented CREATE TABLE ... PARTITION OF beside a DEFAULT partition says
// its comments were removed on every outcome of its dry run: the refusal
// without --accept-default-write-window, which equals the apply's, and the
// plan with it.
func TestMigrateCommentedPartitionCreateSaysTheCommentsWereRemoved(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.orders (
		    id  bigint NOT NULL,
		    day date NOT NULL,
		    PRIMARY KEY (id, day)
		) PARTITION BY RANGE (day);
		CREATE TABLE %[1]s.orders_default PARTITION OF %[1]s.orders DEFAULT`, schema))
	require.NoError(t, err)
	parent := schema + ".orders"
	create := fmt.Sprintf(`CREATE TABLE %[1]s.orders_2027
	    PARTITION OF %[1]s.orders
	    -- next year's orders
	    FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`, schema)

	dry := newMigrateCmd(url, create)
	dry.DryRun = true
	forecast, err := runMigrate(t, dry)
	require.ErrorIs(t, err, verdict.ErrRefused)
	assert.Equal(t, verdict.CauseDefaultWriteWindow, forecast.Cause)
	assert.True(t, forecast.CommentsRemoved)
	applied, err := runMigrate(t, newMigrateCmd(url, create))
	require.ErrorIs(t, err, verdict.ErrRefused)
	assert.Equal(t, applied, forecast, "the dry run reports the refusal the apply reports")

	accepting := newMigrateCmd(url, create)
	accepting.AcceptDefaultWriteWindow = parent
	report := dryRunPlanOf(t, accepting)
	assert.Equal(t, router.DispositionExecute, report.Disposition)
	assert.True(t, report.CommentsRemoved)
}
