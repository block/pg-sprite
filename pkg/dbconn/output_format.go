package dbconn

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// sessionSetting is one setting the pool pins to a fixed value on every
// connection.
type sessionSetting struct {
	name, value string
}

// sessionOutputFormat returns the settings that decide how the server prints
// a value as text and how it reads that text back. pg-sprite reads
// expressions, defaults, and index predicates from the catalog as text,
// replays them to see whether they settle, and writes them into desired
// files that other databases then read. Left to a database's own settings,
// the same expression prints differently on each database, and a text
// printed under one setting can read back as a different value under
// another: a day-first date read month-first, a zone abbreviation read as
// another zone, a backslash doubled on every replay. So each connection
// pins them, as pg_dump does:
//
//   - DateStyle ISO prints dates and times in the one unambiguous form, and
//     a timestamptz with a numeric UTC offset rather than a zone
//     abbreviation. MDY is PostgreSQL's default order for reading an
//     ambiguous date someone wrote by hand.
//   - IntervalStyle postgres prints intervals in the form every setting
//     reads back.
//   - extra_float_digits 3 prints a float with every digit it holds.
//   - standard_conforming_strings on reads a backslash in a plain string
//     literal as a backslash. pgx also assumes it when it builds a query.
//   - client_encoding UTF8 has the server convert text between the
//     database's encoding and UTF-8, which Go strings and the desired files
//     hold. pgx sends no client encoding of its own, so a session would
//     otherwise take the database's: on a LATIN1 database a value pg-sprite
//     reads back arrives as Latin-1 bytes, and one it writes is read as
//     Latin-1. A SQL_ASCII database is the exception, and its sessions pin
//     client_encoding SQL_ASCII (see clientEncoding).
//
// The replication session is pinned the same way, because the stream it
// decodes carries values printed as text under its own settings, and the
// pool writes them back under the pinned ones.
//
// TimeZone is not pinned. ISO output always carries the offset, so it is
// not needed to read text back the same way. It also decides what a change
// between timestamp and timestamptz does to the stored values, and that
// must follow the target's own zone.
func sessionOutputFormat(serverEncoding string) []sessionSetting {
	return []sessionSetting{
		{name: "DateStyle", value: "ISO, MDY"},
		{name: "IntervalStyle", value: "postgres"},
		{name: "extra_float_digits", value: "3"},
		{name: "standard_conforming_strings", value: "on"},
		{name: "client_encoding", value: clientEncoding(serverEncoding)},
	}
}

// sqlASCII is the server_encoding of a database that stores text as bytes
// without declaring an encoding.
const sqlASCII = "SQL_ASCII"

// clientEncoding is the client_encoding a session pins on a database whose
// server_encoding the server reported as serverEncoding. It is UTF8, except
// on a SQL_ASCII database, which pins SQL_ASCII. That server converts
// nothing: asking it for UTF-8 only has it check each value it sends or
// reads, and refuse one whose bytes are not valid UTF-8 (22021). Such bytes
// are legal in a SQL_ASCII row, so a UTF-8 session would end a replication
// stream at the first row that holds them, and fail the write that copies
// that row back. Under SQL_ASCII both pass through as stored, and the
// renderer still refuses a definition whose text is not valid UTF-8
// (schemadiff.ErrUnrenderableEncoding) before it reaches a desired file. An
// encoding the session cannot read, such as a pooler that reports none,
// takes UTF8, which refuses rather than passes text it cannot vouch for.
func clientEncoding(serverEncoding string) string {
	if serverEncoding == sqlASCII {
		return sqlASCII
	}
	return "UTF8"
}

// requestOutputFormat asks for sessionOutputFormat as startup parameters,
// the earliest the settings can take effect, so even the statements that
// pin them run under them. The database's encoding is not known before the
// session opens, so the request asks for UTF8, and the statements that run
// once the server has reported its encoding pin SQL_ASCII on a SQL_ASCII
// database.
func requestOutputFormat(params map[string]string) {
	for _, setting := range sessionOutputFormat("") {
		params[setting.name] = setting.value
	}
}

// outputFormatStatements returns the SET statements that apply
// sessionOutputFormat for a database whose server_encoding is
// serverEncoding. SET takes no placeholder, so each value is interpolated;
// it is one of this package's own constants, never caller-supplied text.
func outputFormatStatements(serverEncoding string) []string {
	settings := sessionOutputFormat(serverEncoding)
	statements := make([]string, 0, len(settings))
	for _, setting := range settings {
		statements = append(statements, fmt.Sprintf("SET %s = '%s'", setting.name, setting.value))
	}
	return statements
}

// ErrSimpleProtocolOnSQLASCII is returned when a pool on a SQL_ASCII
// database is configured for pgx's simple protocol. The session pins
// client_encoding SQL_ASCII on such a database (see clientEncoding), and pgx
// runs a simple-protocol query that has arguments only with client_encoding
// UTF8, so every parameterized statement would fail. Use
// pgx.QueryExecModeExec, which also suits a pooler that cannot keep
// prepared statements.
var ErrSimpleProtocolOnSQLASCII = errors.New("pgx's simple protocol cannot run parameterized statements on a SQL_ASCII database; set QueryExecMode to pgx.QueryExecModeExec")

// pinOutputFormat is the AfterConnect hook that applies sessionOutputFormat
// as statements on every new connection, so a pooler that drops startup
// parameters cannot leave a connection on the database's own settings.
func pinOutputFormat(ctx context.Context, conn *pgx.Conn) error {
	serverEncoding := conn.PgConn().ParameterStatus("server_encoding")
	if serverEncoding == sqlASCII && conn.Config().DefaultQueryExecMode == pgx.QueryExecModeSimpleProtocol {
		return ErrSimpleProtocolOnSQLASCII
	}
	for _, statement := range outputFormatStatements(serverEncoding) {
		if _, err := conn.Exec(ctx, statement); err != nil {
			return fmt.Errorf("pin session output format with %q: %w", statement, err)
		}
	}
	return nil
}
