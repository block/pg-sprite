package schemachange

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/statement"
)

// The zero proof and a proof with any identifying field blank are refused
// before a database round trip: a forged CopySwapTarget cannot carry the
// builder past ST-6.
func TestCheckProofRefusesTheZeroProof(t *testing.T) {
	require.ErrorIs(t, checkProof(preflight.CopySwapTarget{}), ErrInvariantViolation)
	require.Equal(t, CauseProofEmpty, RefusalCauseOf(checkProof(preflight.CopySwapTarget{})))
}

// Both builders refuse the zero proof as empty before they ask which kind
// of proof it is, so a zero proof handed to the tree builder is not
// reported as a plain table's.
func TestShadowBuildersRefuseTheZeroProofAsEmpty(t *testing.T) {
	_, err := BuildShadow(t.Context(), nil, nil, preflight.CopySwapTarget{}, statement.Statement{}, Options{})
	require.Equal(t, CauseProofEmpty, RefusalCauseOf(err), "BuildShadow: %v", err)
	_, err = BuildShadowTree(t.Context(), nil, nil, preflight.CopySwapTarget{}, statement.Statement{}, Options{})
	require.Equal(t, CauseProofEmpty, RefusalCauseOf(err), "BuildShadowTree: %v", err)
}

// PostgreSQL counts timeouts in whole milliseconds and reads zero as
// disabled: a nonzero value that rounds to zero, or a negative one, would
// silently remove the bound, so it is refused; zero keeps the default and
// one millisecond is the smallest value that encodes.
func TestOptionsValidateRefusesTimeoutsBelowOneMillisecond(t *testing.T) {
	require.NoError(t, Options{}.validate())
	require.NoError(t, Options{LockTimeout: time.Millisecond, StatementTimeout: 2 * time.Millisecond}.validate())
	require.ErrorIs(t, Options{LockTimeout: time.Microsecond}.validate(), ErrInvalidOptions)
	require.ErrorIs(t, Options{StatementTimeout: 999 * time.Microsecond}.validate(), ErrInvalidOptions)
	require.ErrorIs(t, Options{StatementTimeout: -time.Second}.validate(), ErrInvalidOptions)
}

// A lock timeout that is not shorter than the statement timeout never
// ends as a lock wait: the statement timeout cuts the wait off first, so a
// host that sets one would read a lock wait as a statement that ran too
// long. It is refused against the statement timeout the options run under,
// the default included, so a library host gets the guard the CLI's
// --lock-timeout has. An unset lock timeout takes the default and is not
// compared.
func TestOptionsValidateRefusesALockTimeoutNotShorterThanTheStatementTimeout(t *testing.T) {
	require.NoError(t, Options{LockTimeout: dbconn.DefaultStatementTimeout - time.Millisecond}.validate())
	require.ErrorIs(t, Options{LockTimeout: dbconn.DefaultStatementTimeout}.validate(), ErrInvalidOptions,
		"a lock timeout equal to the default statement timeout")
	require.ErrorIs(t, Options{LockTimeout: 45 * time.Second}.validate(), ErrInvalidOptions,
		"a lock timeout past the default statement timeout")
	require.ErrorIs(t, Options{LockTimeout: 2 * time.Second, StatementTimeout: 2 * time.Second}.validate(), ErrInvalidOptions,
		"a lock timeout equal to the statement timeout set beside it")
	require.NoError(t, Options{StatementTimeout: time.Second}.validate(),
		"an unset lock timeout is not compared")

	_, err := NewRunner(dbconn.Config{}, &checkpoint.Store{}, RunOptions{Shadow: Options{LockTimeout: 45 * time.Second}})
	require.ErrorIs(t, err, ErrInvalidOptions, "NewRunner refuses it before any discard or run")
}

// The ST-7 re-proof holds the retargeted text to two facts independently of
// the retarget that produced it: it must name the shadow and nothing else,
// and it must carry the gated statement's operations unchanged.
func TestProveRetargetRefusesTextThatIsNotTheGatedStatementOnTheShadow(t *testing.T) {
	gated, err := statement.ParseOne(`ALTER TABLE sales.widgets ADD COLUMN note text`)
	require.NoError(t, err)
	shadow := ShadowName("sales", "widgets")

	require.NoError(t, proveRetarget(gated, "sales", shadow, `ALTER TABLE sales.`+shadow+` ADD COLUMN note text`))

	err = proveRetarget(gated, "sales", shadow, `ALTER TABLE sales.other ADD COLUMN note text`)
	require.ErrorIs(t, err, ErrInvariantViolation, "a retarget onto another relation")
	require.Equal(t, CauseStatementTarget, RefusalCauseOf(err))

	err = proveRetarget(gated, "sales", shadow, `ALTER TABLE sales.`+shadow+` ADD COLUMN note text NOT NULL`)
	require.ErrorIs(t, err, ErrInvariantViolation, "an operation that differs beyond the target")
	require.Equal(t, CauseStatementTarget, RefusalCauseOf(err))

	err = proveRetarget(gated, "sales", shadow, `ALTER TABLE sales.`+shadow+` ADD COLUMN`)
	require.ErrorIs(t, err, ErrInvariantViolation, "text that does not re-parse")
	require.Equal(t, CauseStatementTarget, RefusalCauseOf(err))
}
