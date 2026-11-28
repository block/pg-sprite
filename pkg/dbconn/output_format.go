package dbconn

import (
	"context"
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
//
// TimeZone is not pinned. ISO output always carries the offset, so it is
// not needed to read text back the same way. It also decides what a change
// between timestamp and timestamptz does to the stored values, and that
// must follow the target's own zone.
func sessionOutputFormat() []sessionSetting {
	return []sessionSetting{
		{name: "DateStyle", value: "ISO, MDY"},
		{name: "IntervalStyle", value: "postgres"},
		{name: "extra_float_digits", value: "3"},
		{name: "standard_conforming_strings", value: "on"},
	}
}

// pinOutputFormat is the AfterConnect hook that applies sessionOutputFormat
// as statements on every new connection, so a pooler that drops startup
// parameters cannot leave a connection on the database's own settings.
func pinOutputFormat(ctx context.Context, conn *pgx.Conn) error {
	for _, setting := range sessionOutputFormat() {
		// SET takes no placeholder, so the value is interpolated; it is
		// one of this package's own constants, never caller-supplied text.
		if _, err := conn.Exec(ctx, fmt.Sprintf("SET %s = '%s'", setting.name, setting.value)); err != nil {
			return fmt.Errorf("pin session %s to %s: %w", setting.name, setting.value, err)
		}
	}
	return nil
}
