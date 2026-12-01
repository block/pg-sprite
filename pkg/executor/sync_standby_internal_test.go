package executor

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRequiredSynchronousStandbys(t *testing.T) {
	cases := map[string]int{
		"ghost":            1,
		"a, b":             1,
		"*":                1,
		"FIRST 2 (a, b)":   2,
		"first 3 (a,b,c)":  3,
		"ANY 1 (a, b)":     1,
		"any 2 (a, b, c)":  2,
		"2 (a, b, c)":      2,
		"  2(a,b)":         2,
		"0 (a)":            1,
		`"FIRST" (a)`:      1,
		"first":            1,
		"FIRST 2 a":        1,
		"FIRSTNAME (a)":    1,
		"FIRST  4  (a, b)": 4,
		"ANY\v2\v(a, b)":   2,
		"\vFIRST\f3\r(a)":  3,
		"\v2\t(a, b)":      2,
	}
	for names, want := range cases {
		assert.Equal(t, want, requiredSynchronousStandbys(names), "synchronous_standby_names %q", names)
	}
}

func TestSynchronousStandbyRefusal(t *testing.T) {
	t.Run("no synchronous standbys configured", func(t *testing.T) {
		assert.Nil(t, synchronousStandbyRefusal(synchronousStandbyFacts{standbyNames: "  ", synchronousCommit: "on"}))
	})
	t.Run("commits that do not wait for a standby", func(t *testing.T) {
		for _, mode := range []string{"off", "local", "OFF", "false", "no", "0"} {
			assert.Nil(t, synchronousStandbyRefusal(synchronousStandbyFacts{standbyNames: "ghost", synchronousCommit: mode}), mode)
		}
	})
	t.Run("enough synchronous standbys", func(t *testing.T) {
		assert.Nil(t, synchronousStandbyRefusal(synchronousStandbyFacts{standbyNames: "ghost", synchronousCommit: "on", synchronous: 1}))
		assert.Nil(t, synchronousStandbyRefusal(synchronousStandbyFacts{standbyNames: "ANY 2 (a, b, c)", synchronousCommit: "remote_apply", synchronous: 3}))
	})
	t.Run("missing standby", func(t *testing.T) {
		for _, mode := range []string{"on", "remote_write", "remote_apply", "something_new"} {
			got := synchronousStandbyRefusal(synchronousStandbyFacts{standbyNames: "ghost", synchronousCommit: mode})
			require.NotNil(t, got, mode)
			assert.Equal(t, SynchronousStandbyMissingError{StandbyNames: "ghost", Required: 1}, *got, mode)
		}
	})
	t.Run("a quorum separated by a vertical tab", func(t *testing.T) {
		got := synchronousStandbyRefusal(synchronousStandbyFacts{standbyNames: "ANY\v2 (a, b)", synchronousCommit: "on", synchronous: 1})
		require.NotNil(t, got, "PostgreSQL reads the vertical tab as whitespace, so two standbys must confirm")
		assert.Equal(t, 2, got.Required)
		assert.Equal(t, 1, got.Connected)
	})
	t.Run("a name the scanner reads as a standby, not as whitespace", func(t *testing.T) {
		got := synchronousStandbyRefusal(synchronousStandbyFacts{standbyNames: "\u00a0", synchronousCommit: "on"})
		require.NotNil(t, got, "a no-break space is a name byte to PostgreSQL's scanner")
		assert.Equal(t, 1, got.Required)
	})
	t.Run("fewer standbys than the quorum", func(t *testing.T) {
		got := synchronousStandbyRefusal(synchronousStandbyFacts{standbyNames: "FIRST 2 (a, b)", synchronousCommit: "on", synchronous: 1})
		require.NotNil(t, got)
		assert.Equal(t, SynchronousStandbyMissingError{StandbyNames: "FIRST 2 (a, b)", Required: 2, Connected: 1}, *got)
		assert.Equal(t, `synchronous_standby_names is "FIRST 2 (a, b)", so every commit on this server waits for 2 synchronous standbys, `+
			"and 1 is connected; the step was not run, because its commit would hold its table lock and block the table's reads until a standby returns. "+
			"Apply again once the standby is back", got.Error())
		assert.Equal(t, CodeSynchronousStandbyMissing, got.Code())
	})
	t.Run("standbys this role cannot see", func(t *testing.T) {
		got := synchronousStandbyRefusal(synchronousStandbyFacts{standbyNames: "*", synchronousCommit: "on", hidden: 1})
		require.NotNil(t, got)
		assert.Equal(t, 1, got.Hidden)
		assert.Equal(t, `synchronous_standby_names is "*", so every commit on this server waits for 1 synchronous standby, `+
			"and this role cannot see whether the 1 connected standby is synchronous; "+
			"the step was not run, because a commit that waits would hold its table lock and block the table's reads. "+
			"Grant this role pg_monitor so it can see the standbys, then apply again", got.Error())
	})
}
