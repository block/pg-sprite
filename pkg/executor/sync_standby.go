package executor

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

// SynchronousStandbyMissingError refuses a step that takes a lock reads wait
// on when the server is configured to wait for synchronous standbys that are
// not there. Every commit on such a server waits, still holding the step's
// locks, until enough standbys confirm it. PostgreSQL turns statement_timeout
// off before it finishes a transaction, so no server timeout ends that wait.
// A cancel does end it, but only after the commit is already durable on the
// primary: the change stands and may not have reached any standby. So the
// step's commit would block the table's reads until a standby returns or a
// cancel leaves it committed but unreplicated. Nothing was executed.
//
// The check reads the standbys once, before the step's first lock. A standby
// that disconnects after that read still leaves the commit waiting.
//
// Hidden counts the WAL senders whose state this role cannot read: without
// pg_monitor or pg_read_all_stats a role sees that a standby is connected
// but not whether it is synchronous, so the refusal says the standbys could
// not be confirmed rather than letting the step run on a guess.
type SynchronousStandbyMissingError struct {
	// StandbyNames is the server's synchronous_standby_names.
	StandbyNames string
	// Required is how many synchronous standbys must confirm each commit.
	Required int
	// Connected is how many WAL senders this role sees as synchronous.
	Connected int
	// Hidden is how many WAL senders this role cannot read the state of.
	Hidden int
}

func (e *SynchronousStandbyMissingError) Error() string {
	if e.Hidden > 0 {
		return fmt.Sprintf("synchronous_standby_names is %q, so every commit on this server waits for %d synchronous %s, "+
			"and this role cannot see whether the %d connected %s synchronous; "+
			"the step was not run, because a commit that waits would hold its table lock and block the table's reads. "+
			"Grant this role pg_monitor so it can see the standbys, then apply again",
			e.StandbyNames, e.Required, pluralStandby(e.Required), e.Hidden, standbysAre(e.Hidden))
	}
	return fmt.Sprintf("synchronous_standby_names is %q, so every commit on this server waits for %d synchronous %s, "+
		"and %d %s connected; "+
		"the step was not run, because its commit would hold its table lock and block the table's reads until a standby returns. "+
		"Apply again once the standby is back",
		e.StandbyNames, e.Required, pluralStandby(e.Required), e.Connected, isOrAre(e.Connected))
}

// Code reports CodeSynchronousStandbyMissing.
func (e *SynchronousStandbyMissingError) Code() Code { return CodeSynchronousStandbyMissing }

func pluralStandby(n int) string {
	if n == 1 {
		return "standby"
	}
	return "standbys"
}

func isOrAre(n int) string {
	if n == 1 {
		return "is"
	}
	return "are"
}

func standbysAre(n int) string {
	if n == 1 {
		return "standby is"
	}
	return "standbys are"
}

// synchronousStandbyFacts is what RefuseCommitWaitingOnMissingStandby reads
// on the step's own session.
type synchronousStandbyFacts struct {
	standbyNames      string
	synchronousCommit string
	synchronous       int
	hidden            int
}

// RefuseCommitWaitingOnMissingStandby refuses the step whose transaction tx
// is when its commit would wait for synchronous standbys the server does not
// have, returning a *SynchronousStandbyMissingError. Every step that takes a
// lock reads wait on calls it in its own transaction, after its budgets and
// before its first lock, so it reads the synchronous_commit the commit will
// use, including a transaction-local one. It reads settings and the
// replication view only and takes no lock.
func RefuseCommitWaitingOnMissingStandby(ctx context.Context, tx pgx.Tx) error {
	const q = `SELECT pg_catalog.current_setting('synchronous_standby_names'),
	       pg_catalog.current_setting('synchronous_commit'),
	       (SELECT pg_catalog.count(*) FROM pg_catalog.pg_stat_replication r
	         WHERE r.sync_state OPERATOR(pg_catalog.=) ANY (ARRAY['sync', 'quorum']::pg_catalog.text[]))::int,
	       (SELECT pg_catalog.count(*) FROM pg_catalog.pg_stat_replication r
	         WHERE r.sync_state IS NULL)::int`
	var f synchronousStandbyFacts
	if err := tx.QueryRow(ctx, q).Scan(&f.standbyNames, &f.synchronousCommit, &f.synchronous, &f.hidden); err != nil {
		return fmt.Errorf("read the synchronous replication settings: %w", err)
	}
	if refusal := synchronousStandbyRefusal(f); refusal != nil {
		return refusal
	}
	return nil
}

// synchronousStandbyRefusal decides the refusal from the facts. A commit
// waits for a standby only when synchronous_standby_names names one and
// synchronous_commit is on, remote_write or remote_apply: off and local
// return once the commit is on local disk. An unknown synchronous_commit
// value is taken to wait, so a setting this code does not know never lets a
// step run on a guess.
func synchronousStandbyRefusal(f synchronousStandbyFacts) *SynchronousStandbyMissingError {
	if strings.Trim(f.standbyNames, " \t\n\r\f\v") == "" {
		return nil
	}
	switch strings.ToLower(f.synchronousCommit) {
	case "off", "local", "false", "no", "0":
		return nil
	}
	required := requiredSynchronousStandbys(f.standbyNames)
	if f.synchronous >= required {
		return nil
	}
	return &SynchronousStandbyMissingError{
		StandbyNames: f.standbyNames,
		Required:     required,
		Connected:    f.synchronous,
		Hidden:       f.hidden,
	}
}

// postgresSpace is the whitespace PostgreSQL's synchronous_standby_names
// scanner skips: space, tab, newline, carriage return, form feed and
// vertical tab. Go's \s leaves out the vertical tab, and Unicode-aware
// trimming takes in characters the scanner reads as part of a name.
const postgresSpace = `[ \t\n\r\f\v]`

// numSyncPattern matches the FIRST num_sync (...) and ANY num_sync (...)
// forms of synchronous_standby_names, and the bare num_sync (...) form,
// which means FIRST. A list of names alone means one standby.
var numSyncPattern = regexp.MustCompile(`(?i)^` + postgresSpace + `*(?:(?:first|any)` + postgresSpace + `+)?(\d+)` + postgresSpace + `*\(`)

// requiredSynchronousStandbys is how many standbys must confirm each commit
// under the synchronous_standby_names value names.
func requiredSynchronousStandbys(names string) int {
	m := numSyncPattern.FindStringSubmatch(names)
	if m == nil {
		return 1
	}
	n, err := strconv.Atoi(m[1])
	if err != nil || n < 1 {
		return 1
	}
	return n
}
