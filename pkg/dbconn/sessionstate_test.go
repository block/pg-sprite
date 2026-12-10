package dbconn

import (
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// SHOW renders a millisecond setting in the largest unit that divides it
// exactly, and the read-back converts each of those renderings to the
// milliseconds the pool set. These are the renderings the server returns for
// each value.
func TestShownMillisecondsReadsEveryUnitPostgreSQLShows(t *testing.T) {
	for shown, ms := range map[string]int64{
		"0":            0,
		"1ms":          1,
		"1500ms":       1500,
		"1s":           1000,
		"90s":          90_000,
		"1min":         60_000,
		"90min":        5_400_000,
		"1h":           3_600_000,
		"1d":           86_400_000,
		"2147483647ms": 2_147_483_647,
	} {
		got, err := shownMilliseconds(shown)
		if assert.NoError(t, err, shown) {
			assert.Equal(t, ms, got, shown)
		}
	}
}

// Text that is not a timeout as PostgreSQL shows one is an error, never a
// guessed bound, so the pool refuses to open rather than trusting it.
func TestShownMillisecondsRefusesTextThatIsNotAShownTimeout(t *testing.T) {
	for _, shown := range []string{
		"",
		"ms",
		"1.5s",
		"3 s",
		"500us",
		"-1ms",
		"9223372036854775807d",
	} {
		_, err := shownMilliseconds(shown)
		assert.Error(t, err, shown)
	}
}

// PgBouncer refuses a startup parameter it does not track with a FATAL
// protocol_violation naming the parameter. Only a refusal of a parameter the
// pool sent is the one listing it in ignore_startup_parameters fixes; the
// same SQLSTATE with any other message, or a refusal of a parameter the pool
// did not send, stays untyped.
func TestRefusedStartupParameterNamesOnlyAParameterThePoolSent(t *testing.T) {
	sent := map[string]string{"lock_timeout": "3000", "statement_timeout": "30000", "extra_float_digits": "3"}
	refusal := func(message string) error {
		return fmt.Errorf("ping: %w", &pgconn.PgError{Severity: "FATAL", Code: "08P01", Message: message})
	}
	for name := range sent {
		got, ok := refusedStartupParameter(refusal("unsupported startup parameter: "+name), sent)
		assert.True(t, ok, name)
		assert.Equal(t, name, got)
	}
	for _, err := range []error{
		refusal("unsupported startup parameter: search_path"),
		refusal("query_wait_timeout"),
		fmt.Errorf("ping: %w", &pgconn.PgError{Code: "28P01", Message: "unsupported startup parameter: lock_timeout"}),
		errors.New("unsupported startup parameter: lock_timeout"),
	} {
		_, ok := refusedStartupParameter(err, sent)
		assert.False(t, ok, err.Error())
	}
}

// A login refused over a parameter the pool sets again once connected is
// retried without it, one parameter per refusal. application_name is sent
// only at login, and a refusal that names no parameter the pool sent is not
// one a retry fixes, so both are left for the typed refusal.
func TestDropRefusedLoginSettingDropsOnlyWhatThePoolSetsAgain(t *testing.T) {
	refusal := func(name string) error {
		return fmt.Errorf("ping: %w", &pgconn.PgError{Severity: "FATAL", Code: "08P01", Message: "unsupported startup parameter: " + name})
	}
	params := map[string]string{"application_name": "pg-sprite"}
	requestOutputFormat(params)
	params["lock_timeout"] = "3000"
	params["statement_timeout"] = "30000"

	for _, name := range []string{"lock_timeout", "statement_timeout", "extra_float_digits", "IntervalStyle", "DateStyle"} {
		dropped, ok := dropRefusedLoginSetting(refusal(name), params)
		assert.True(t, ok, name)
		assert.Equal(t, name, dropped)
		assert.NotContains(t, params, name, "a dropped parameter is not sent on the retry")
	}

	_, ok := dropRefusedLoginSetting(refusal("application_name"), params)
	assert.False(t, ok, "application_name is set only at login, so dropping it would lose it")
	assert.Contains(t, params, "application_name")

	_, ok = dropRefusedLoginSetting(refusal("lock_timeout"), params)
	assert.False(t, ok, "a parameter already dropped is not sent, so its refusal is not retried again")
}

// A refused parameter the pool sends only at login is refused in every pool
// mode, so the typed refusal tells the operator to ignore or remove that
// parameter rather than to move to a session-mode endpoint they may already
// use. A refused replication parameter means the endpoint does not take
// replication connections, which ignoring the parameter would not fix.
func TestStartupParameterRefusalNamesTheRemedyForThatParameter(t *testing.T) {
	refusal := func(name string) error {
		return fmt.Errorf("ping: %w", &pgconn.PgError{Severity: "FATAL", Code: "08P01", Message: "unsupported startup parameter: " + name})
	}
	sent := map[string]string{"options": "-c geqo=off", "replication": "database"}

	err := startupParameterRefusal(refusal("options"), sent)
	require.ErrorIs(t, err, ErrStartupParameterRefused)
	assert.Contains(t, err.Error(), "list options in the pooler's ignore_startup_parameters, or remove it from the connection URL")
	assert.NotContains(t, err.Error(), "session-mode endpoint")

	err = startupParameterRefusal(refusal("replication"), sent)
	require.ErrorIs(t, err, ErrStartupParameterRefused)
	assert.Contains(t, err.Error(), "does not accept replication connections")
	assert.NotContains(t, err.Error(), "ignore_startup_parameters")
}
