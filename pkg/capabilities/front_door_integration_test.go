package capabilities_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/capabilities"
	"github.com/block/pg-sprite/pkg/copier"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// migrateClaim is one row's published promise that the migrate front door
// executes the operation: the schema it needs, and the statements that
// exercise it. %[1]s is the fixture schema, already safely named.
type migrateClaim struct {
	setup      string
	statements []string
	// copyAndSwap marks a row whose statements the router sends through
	// the copy-and-swap backend: the run is given the route's policy (its
	// connection, disk headroom, and the quiesced declaration, since the
	// fixture server has no logical decoding) and its executed outcome is
	// the route's own token.
	copyAndSwap bool
	// destructive marks a row whose statements discard live data or
	// structure: migrate runs them only under the destructive
	// acknowledgement, which the run names for the fixture's accounts
	// table, the table every such row's statements change.
	destructive bool
}

// migrateClaims maps every capability row whose imperative `migrate` door is
// published as supported to statements that must run through the real
// migrate.Run (gate, classification, routing, preflight, and sequence
// admission). A row the engine refuses cannot be published as supported:
// consumers read the matrix to decide whether to submit the statement.
var migrateClaims = map[string]migrateClaim{
	"add-column-no-default-or-constant-default": {
		setup: `
			CREATE TABLE %[1]s.accounts (
				id bigint PRIMARY KEY
			)`,
		statements: []string{
			`ALTER TABLE %[1]s.accounts ADD COLUMN nickname text`,
			`ALTER TABLE %[1]s.accounts ADD COLUMN tier int NOT NULL DEFAULT 0`,
		},
	},
	// The inline check would be validated under the ADD COLUMN's ACCESS
	// EXCLUSIVE lock, so the column is added alone and the check added NOT
	// VALID and validated online; the unnamed one takes the server's name.
	"add-column-with-inline-check": {
		setup: `
			CREATE TABLE %[1]s.accounts (
				id bigint PRIMARY KEY
			);
			INSERT INTO %[1]s.accounts SELECT g FROM generate_series(1, 10) g`,
		statements: []string{
			`ALTER TABLE %[1]s.accounts ADD COLUMN tier text NOT NULL DEFAULT 'free' CHECK (tier IN ('free', 'paid'))`,
			`ALTER TABLE %[1]s.accounts ADD COLUMN seats int CONSTRAINT accounts_seats_positive CHECK (seats > 0)`,
		},
	},
	// A plain index renames as a catalog change on the index alone; the
	// statement names no table, so migrate resolves the index's owner.
	"alter-index-rename": {
		setup: `
			CREATE TABLE %[1]s.accounts (
				id bigint PRIMARY KEY,
				email text NOT NULL
			);
			CREATE INDEX accounts_email_idx ON %[1]s.accounts (email)`,
		statements: []string{`ALTER INDEX %[1]s.accounts_email_idx RENAME TO accounts_contact_email_idx`},
	},
	// Adding a label locks only the enum type; the statement names no
	// table, so migrate resolves the type and checks its owner.
	"alter-type-add-value": {
		setup: `
			CREATE TYPE %[1]s.account_state AS ENUM ('open', 'closed');
			CREATE TABLE %[1]s.accounts (
				id    bigint PRIMARY KEY,
				state %[1]s.account_state NOT NULL
			)`,
		statements: []string{
			`ALTER TYPE %[1]s.account_state ADD VALUE 'frozen' BEFORE 'closed'`,
			`ALTER TYPE %[1]s.account_state ADD VALUE IF NOT EXISTS 'frozen'`,
		},
	},
	// Creating an enum type locks no table: no table can use the type
	// before it exists, so migrate checks the schema and proves the name
	// free.
	"create-type-as-enum": {
		setup: `
			CREATE TABLE %[1]s.accounts (
				id bigint PRIMARY KEY
			)`,
		statements: []string{`CREATE TYPE %[1]s.account_state AS ENUM ('open', 'frozen', 'closed')`},
	},
	// Installing an extension locks no table: nothing uses its objects
	// before they exist, so migrate checks the server offers it and proves
	// it absent. Its objects live in the throwaway schema, so dropping the
	// schema removes the extension with it.
	"extensions-create-extension": {
		setup: `
			CREATE TABLE %[1]s.accounts (
				id bigint PRIMARY KEY
			)`,
		statements: []string{`CREATE EXTENSION tablefunc SCHEMA %[1]s`},
	},
	// Creating a sequence locks no table: nothing uses a sequence before
	// it exists, so migrate checks the schema and proves the name free.
	"create-sequence": {
		setup: `
			CREATE TABLE %[1]s.search_index (
				id bigint PRIMARY KEY
			)`,
		statements: []string{`CREATE SEQUENCE %[1]s.search_index_version AS bigint START 10000000000000000`},
	},
	// An enum column is an ordinary column to the native routes: the add
	// with a constant default, the default change, and the index each run
	// as they would for a built-in type.
	"enum-typed-columns-on-plain-tables": {
		setup: `
			CREATE TYPE %[1]s.account_state AS ENUM ('open', 'closed');
			CREATE TABLE %[1]s.accounts (
				id bigint PRIMARY KEY
			)`,
		statements: []string{
			`ALTER TABLE %[1]s.accounts ADD COLUMN state %[1]s.account_state NOT NULL DEFAULT 'open'`,
			`ALTER TABLE %[1]s.accounts ALTER COLUMN state SET DEFAULT 'closed'`,
			`CREATE INDEX CONCURRENTLY accounts_state_idx ON %[1]s.accounts (state)`,
		},
	},
	// The plain detach is rewritten to its concurrent form, and both forms
	// run concurrently; the partition's rows leave the table, so the run
	// needs the destructive acknowledgement.
	"detach-partition-concurrently": {
		setup: `
			CREATE TABLE %[1]s.accounts (
				id bigint PRIMARY KEY
			) PARTITION BY RANGE (id);
			CREATE TABLE %[1]s.accounts_low PARTITION OF %[1]s.accounts FOR VALUES FROM (0) TO (1000);
			CREATE TABLE %[1]s.accounts_high PARTITION OF %[1]s.accounts FOR VALUES FROM (1000) TO (2000)`,
		statements: []string{
			`ALTER TABLE %[1]s.accounts DETACH PARTITION %[1]s.accounts_low`,
			`ALTER TABLE %[1]s.accounts DETACH PARTITION %[1]s.accounts_high CONCURRENTLY`,
		},
		destructive: true,
	},
	"drop-column": {
		setup: `
			CREATE TABLE %[1]s.accounts (
				id bigint PRIMARY KEY,
				legacy_id int
			)`,
		statements:  []string{`ALTER TABLE %[1]s.accounts DROP COLUMN legacy_id`},
		destructive: true,
	},
	"alter-column-type-binary-coercible-proven-against-live-column-facts": {
		setup: `
			CREATE TABLE %[1]s.accounts (
				id bigint PRIMARY KEY,
				nickname varchar(50)
			)`,
		statements: []string{`ALTER TABLE %[1]s.accounts ALTER COLUMN nickname TYPE varchar(100)`},
	},
	"alter-column-type-general-or-with-using": {
		setup: `
			CREATE TABLE %[1]s.accounts (
				id      bigint PRIMARY KEY,
				balance int
			);
			INSERT INTO %[1]s.accounts SELECT g, g FROM generate_series(1, 100) g`,
		statements: []string{
			`ALTER TABLE %[1]s.accounts ALTER COLUMN balance TYPE bigint`,
			`ALTER TABLE %[1]s.accounts ALTER COLUMN balance TYPE text USING balance::text`,
		},
		copyAndSwap: true,
	},
	"column-transform-expressions-during-a-copy-and-swap-rewrite": {
		setup: `
			CREATE TABLE %[1]s.accounts (
				id    bigint PRIMARY KEY,
				price numeric(10, 2)
			);
			INSERT INTO %[1]s.accounts SELECT g, g * 1.25 FROM generate_series(1, 100) g`,
		statements: []string{
			`ALTER TABLE %[1]s.accounts ALTER COLUMN price TYPE integer USING (price * 100)::integer`,
		},
		copyAndSwap: true,
	},
	"partitioned-tables-in-copy-and-swap": {
		setup: `
			CREATE TABLE %[1]s.events (
				id  bigint PRIMARY KEY,
				qty int
			) PARTITION BY RANGE (id);
			CREATE TABLE %[1]s.events_low PARTITION OF %[1]s.events
				FOR VALUES FROM (0) TO (50);
			CREATE TABLE %[1]s.events_high PARTITION OF %[1]s.events
				FOR VALUES FROM (50) TO (200);
			INSERT INTO %[1]s.events SELECT g, g FROM generate_series(1, 100) g`,
		statements:  []string{`ALTER TABLE %[1]s.events ALTER COLUMN qty TYPE bigint`},
		copyAndSwap: true,
	},
	"set-default-drop-default-drop-not-null": {
		setup: `
			CREATE TABLE %[1]s.accounts (
				id bigint PRIMARY KEY,
				nickname text NOT NULL
			)`,
		statements: []string{
			`ALTER TABLE %[1]s.accounts ALTER COLUMN nickname SET DEFAULT 'anon'`,
			`ALTER TABLE %[1]s.accounts ALTER COLUMN nickname DROP DEFAULT`,
			`ALTER TABLE %[1]s.accounts ALTER COLUMN nickname DROP NOT NULL`,
		},
		destructive: true,
	},
	"set-generated-always-set-generated-by-default": {
		setup: `
			CREATE TABLE %[1]s.accounts (
				id bigint GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
				nickname text
			);
			INSERT INTO %[1]s.accounts (nickname) SELECT 'n' || g FROM generate_series(1, 100) g`,
		statements: []string{
			`ALTER TABLE %[1]s.accounts ALTER COLUMN id SET GENERATED ALWAYS`,
			`ALTER TABLE %[1]s.accounts ALTER COLUMN id SET GENERATED BY DEFAULT`,
		},
	},
	"set-not-null": {
		setup: `
			CREATE TABLE %[1]s.accounts (
				id bigint PRIMARY KEY,
				nickname text
			)`,
		statements: []string{`ALTER TABLE %[1]s.accounts ALTER COLUMN nickname SET NOT NULL`},
	},
	"add-primary-key-add-unique-plain-key-columns": {
		setup: `
			CREATE TABLE %[1]s.accounts (
				id bigint NOT NULL,
				email text NOT NULL
			)`,
		statements: []string{
			`ALTER TABLE %[1]s.accounts ADD PRIMARY KEY (id)`,
			`ALTER TABLE %[1]s.accounts ADD CONSTRAINT accounts_email_key UNIQUE (email)`,
		},
	},
	"add-check-add-foreign-key-imperative": {
		setup: `
			CREATE TABLE %[1]s.owners (
				id bigint PRIMARY KEY
			);
			CREATE TABLE %[1]s.accounts (
				id bigint PRIMARY KEY,
				owner_id bigint,
				balance int
			)`,
		statements: []string{
			`ALTER TABLE %[1]s.accounts ADD CONSTRAINT balance_nonnegative CHECK (balance >= 0)`,
			`ALTER TABLE %[1]s.accounts ADD CONSTRAINT accounts_owner_fk FOREIGN KEY (owner_id) REFERENCES %[1]s.owners (id)`,
		},
	},
	// The drop and the add NOT VALID run as one brief statement, then the
	// VALIDATE; the old rule is dropped, so the run needs the destructive
	// acknowledgement.
	"replace-check-under-its-name-imperative": {
		setup: `
			CREATE TABLE %[1]s.accounts (
				id bigint PRIMARY KEY,
				balance int,
				CONSTRAINT balance_nonnegative CHECK (balance >= 0)
			);
			INSERT INTO %[1]s.accounts VALUES (1, 10), (2, 20)`,
		statements: []string{`
			ALTER TABLE %[1]s.accounts
			    DROP CONSTRAINT balance_nonnegative,
			    ADD CONSTRAINT balance_nonnegative CHECK (balance >= 0 AND balance < 1000000)`},
		destructive: true,
	},
	"add-constraint-not-valid-using-index-validate-constraint": {
		setup: `
			CREATE TABLE %[1]s.accounts (
				id bigint PRIMARY KEY,
				balance int
			)`,
		statements: []string{
			`ALTER TABLE %[1]s.accounts ADD CONSTRAINT balance_nonnegative CHECK (balance >= 0) NOT VALID`,
			`ALTER TABLE %[1]s.accounts VALIDATE CONSTRAINT balance_nonnegative`,
		},
	},
	"add-foreign-key-not-valid-on-a-partitioned-parent": {
		setup: `
			CREATE TABLE %[1]s.owners (
				id bigint PRIMARY KEY
			);
			CREATE TABLE %[1]s.events (
				id bigint NOT NULL,
				owner_id bigint,
				PRIMARY KEY (id)
			) PARTITION BY RANGE (id)`,
		statements: []string{
			`ALTER TABLE %[1]s.events ADD CONSTRAINT events_owner_fk FOREIGN KEY (owner_id) REFERENCES %[1]s.owners (id) NOT VALID`,
		},
	},
	// Before PostgreSQL 18 the foreign key runs as the partitioned foreign key
	// build; from 18 as the ordinary NOT VALID then VALIDATE sequence.
	"add-foreign-key-on-a-partitioned-parent": {
		setup: `
			CREATE TABLE %[1]s.owners (
				id bigint PRIMARY KEY
			);
			CREATE TABLE %[1]s.events (
				id bigint NOT NULL,
				owner_id bigint,
				PRIMARY KEY (id)
			) PARTITION BY RANGE (id);
			CREATE TABLE %[1]s.events_1 PARTITION OF %[1]s.events FOR VALUES FROM (0) TO (100);
			CREATE TABLE %[1]s.events_2 PARTITION OF %[1]s.events FOR VALUES FROM (100) TO (200)`,
		statements: []string{
			`ALTER TABLE %[1]s.events ADD CONSTRAINT events_owner_fk FOREIGN KEY (owner_id) REFERENCES %[1]s.owners (id)`,
		},
	},
	// The attach runs as the online attach: the table is given a validated
	// CHECK proving the bound and the parent's key first, so the ATTACH
	// scans and builds nothing.
	"attach-partition": {
		setup: `
			CREATE TABLE %[1]s.events (
				id bigint NOT NULL,
				PRIMARY KEY (id)
			) PARTITION BY RANGE (id);
			CREATE TABLE %[1]s.events_low (
				id bigint NOT NULL
			);
			INSERT INTO %[1]s.events_low (id) SELECT g FROM generate_series(0, 999) g`,
		statements: []string{
			`ALTER TABLE %[1]s.events ATTACH PARTITION %[1]s.events_low FOR VALUES FROM (0) TO (1000)`,
		},
	},
	// The online create of a partition makes the table standalone and runs
	// the online attach of it, so the parent is never locked against reads.
	"create-table-partition-of": {
		setup: `
			CREATE TABLE %[1]s.events (
				id bigint NOT NULL,
				PRIMARY KEY (id)
			) PARTITION BY RANGE (id);
			CREATE TABLE %[1]s.events_low PARTITION OF %[1]s.events
				FOR VALUES FROM (0) TO (1000)`,
		statements: []string{
			`CREATE TABLE %[1]s.events_high PARTITION OF %[1]s.events FOR VALUES FROM (1000) TO (2000)`,
		},
	},
	"index-build-on-a-partitioned-parent": {
		setup: `
			CREATE TABLE %[1]s.events (
				id bigint NOT NULL,
				name text,
				PRIMARY KEY (id)
			) PARTITION BY RANGE (id);
			CREATE TABLE %[1]s.events_1 PARTITION OF %[1]s.events FOR VALUES FROM (0) TO (100);
			CREATE TABLE %[1]s.events_2 PARTITION OF %[1]s.events FOR VALUES FROM (100) TO (200)`,
		statements: []string{
			`CREATE INDEX events_name_idx ON %[1]s.events (name)`,
		},
	},
	// pg_default exists on every server, so the claim needs no tablespace
	// directory; the partitioned parent's SET TABLESPACE is metadata-only
	// whichever tablespace it names.
	"set-tablespace-on-a-partitioned-parent": {
		setup: `
			CREATE TABLE %[1]s.events (
				id bigint NOT NULL,
				PRIMARY KEY (id)
			) PARTITION BY RANGE (id);
			CREATE TABLE %[1]s.events_1 PARTITION OF %[1]s.events FOR VALUES FROM (0) TO (100)`,
		statements: []string{
			`ALTER TABLE %[1]s.events SET TABLESPACE pg_default`,
		},
	},
	// The key runs as the partitioned key build: each partition's unique
	// index concurrently, then the parent's ADD CONSTRAINT adopts them.
	"add-primary-key-add-unique-on-a-partitioned-parent": {
		setup: `
			CREATE TABLE %[1]s.events (
				id bigint NOT NULL,
				code text,
				created_at date NOT NULL
			) PARTITION BY RANGE (created_at);
			CREATE TABLE %[1]s.events_1 PARTITION OF %[1]s.events FOR VALUES FROM ('2026-01-01') TO ('2026-02-01');
			CREATE TABLE %[1]s.events_2 PARTITION OF %[1]s.events FOR VALUES FROM ('2026-02-01') TO ('2026-03-01')`,
		statements: []string{
			`ALTER TABLE %[1]s.events ADD CONSTRAINT events_pkey PRIMARY KEY (id, created_at)`,
			`ALTER TABLE %[1]s.events ADD CONSTRAINT events_code_key UNIQUE (code, created_at)`,
		},
	},
	"drop-constraint": {
		setup: `
			CREATE TABLE %[1]s.accounts (
				id bigint PRIMARY KEY,
				balance int,
				CONSTRAINT balance_nonnegative CHECK (balance >= 0)
			)`,
		statements:  []string{`ALTER TABLE %[1]s.accounts DROP CONSTRAINT balance_nonnegative`},
		destructive: true,
	},
	"create-unique-index-on-a-plain-table-including-partial-expression-covering-include-gin-gist-brin": {
		setup: `
			CREATE TABLE %[1]s.accounts (
				id bigint PRIMARY KEY,
				email text NOT NULL,
				deleted_at timestamptz
			)`,
		statements: []string{
			`CREATE UNIQUE INDEX accounts_email_live_idx ON %[1]s.accounts (lower(email)) WHERE deleted_at IS NULL`,
		},
	},
}

// declarativeOnlyClaims are the rows whose migrate door is the desired-state
// path (migrate --desired), not an imperative statement; their execution is
// covered by the desired-state integration tests in pkg/migrate,
// pkg/schemadiff, and internal/cli.
var declarativeOnlyClaims = []string{
	"plain-tables-their-indexes",
	"partitioned-parents-in-the-declarative-model",
	"partitions-in-the-declarative-model",
	"greenfield-create-table-apply-the-table-does-not-exist-yet-a-fresh-database-or-a-new-table-in-a-live-one",
	"declarative-row-security-library",
	"declarative-not-valid-constraint",
	"declarative-replace-constraint",
	"declarative-replace-index",
	"declarative-rename-index",
	"declarative-unnamed-check-numbering",
	"extension-objects-named-unqualified-in-a-desired-file",
	"declarative-foreign-key-add",
	"declarative-foreign-key-drop",
}

// Every capability row that publishes `front_doors.migrate: supported` must
// have its representative statements actually executed by migrate.Run. A
// refusal at the gate, the router, preflight, or sequence admission means the
// matrix promised an operation the shipped migrate command rejects.
func TestMigrateSupportedRowsExecute(t *testing.T) {
	rows, err := capabilities.Rows()
	require.NoError(t, err)

	var supported []capabilities.Row
	for _, row := range rows {
		if row.FrontDoors.Migrate == capabilities.DoorSupported {
			supported = append(supported, row)
		}
	}
	for _, row := range supported {
		_, imperative := migrateClaims[row.ID]
		assert.True(t, imperative || slices.Contains(declarativeOnlyClaims, row.ID),
			"row %s publishes migrate: supported but has no representative statement in migrateClaims", row.ID)
	}

	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url, MaxConnsFloor: migrate.CopySwapMinConns(copier.Options{})})
	require.NoError(t, err)
	defer pool.Close()
	major, err := dbconn.ServerMajor(t.Context(), pool)
	require.NoError(t, err)

	for _, row := range supported {
		claim, ok := migrateClaims[row.ID]
		if !ok {
			continue
		}
		t.Run(row.ID, func(t *testing.T) {
			// The row's own min_server_major decides the skip, so a row that
			// drops the field is run, and refused, on an older server.
			if major < row.MinServerMajor {
				t.Skipf("row claims support from PostgreSQL %d; server is %d", row.MinServerMajor, major)
			}
			schema := testutil.NewSchema(t, pool)
			_, err := pool.Exec(t.Context(), fmt.Sprintf(claim.setup, schema))
			require.NoError(t, err)

			opts := migrate.DefaultOptions()
			opts.Connection = dbconn.Config{URL: url}
			if claim.destructive {
				opts.AllowDestructive = schema + ".accounts"
			}
			executed := verdict.OutcomeExecuted
			if claim.copyAndSwap {
				opts.CopySwap = migrate.CopySwapOptions{
					Enabled:       true,
					Connection:    dbconn.Config{URL: url},
					FreeDiskBytes: testutil.UnlimitedDisk,
				}
				executed = verdict.OutcomeExecutedViaCopyAndSwap
			}
			for _, sql := range claim.statements {
				sql = fmt.Sprintf(sql, schema)
				st, err := statement.ParseOne(sql)
				require.NoError(t, err)
				if claim.copyAndSwap {
					opts.CopySwap.BlockWrites = st.Schema() + "." + st.Table()
				}
				v, err := migrate.Run(t.Context(), pool, st, opts)
				require.NoError(t, err, sql)
				assert.Equal(t, executed, v.Outcome,
					"%s: the matrix publishes migrate as supported but it answered %s (%s): %s", sql, v.Outcome, v.Reason, v.Detail)
			}
		})
	}
}
