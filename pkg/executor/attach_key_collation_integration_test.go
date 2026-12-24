package executor

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Every DEFAULT partition below holds 'B', which a linguistic collation such
// as the test server's en_US sorts inside 'a'..'m' and "C" and the pattern
// operator classes sort before 'a'. A proof that compared under the wrong
// collation would therefore fail to validate the DEFAULT partition's
// exclusion, or the server would not accept it and the attach would scan.

// A varchar key compares through text's operators, so the server relabels
// the column to text in its partition constraint, and the proof's COLLATE
// sits inside that relabel. The server accepts the proof for a key that
// names COLLATE "C", varchar_pattern_ops, or both, and scans neither table.
func TestAttachPartitionOnlineProvesAVarcharKeyWithACollationOrOperatorClass(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		for _, tc := range []struct{ name, key string }{
			{"collate", `word COLLATE "C"`},
			{"pattern ops", `word varchar_pattern_ops`},
			{"both", `word COLLATE "C" varchar_pattern_ops`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newFixture(t)
				f.exec(t, `
					CREATE TABLE %[1]s.words (
						id bigint,
						word varchar(20)
					) PARTITION BY RANGE (`+tc.key+`);
					CREATE TABLE %[1]s.words_default PARTITION OF %[1]s.words DEFAULT;
					INSERT INTO %[1]s.words VALUES (1, 'B'), (2, 'zebra');
					CREATE TABLE %[1]s.words_a_to_m (
						id bigint,
						word varchar(20)
					);
					INSERT INTO %[1]s.words_a_to_m VALUES (3, 'apple'), (4, 'lemon')`)

				f.requireAttachesWithoutAScan(t, "words", "words_a_to_m", "words_default", `ALTER TABLE %[1]s.words
					ATTACH PARTITION words_a_to_m
					FOR VALUES FROM ('a') TO ('m')`,
					"FOR VALUES FROM ('a') TO ('m')")
			})
		}
	})
}

// A char(n) key compares through bpchar's own operators, which ignore
// trailing blanks; under COLLATE "C" or bpchar_pattern_ops the server
// accepts the proof the same way.
func TestAttachPartitionOnlineProvesABpcharKeyWithACollationOrOperatorClass(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		for _, tc := range []struct{ name, key string }{
			{"collate", `code COLLATE "C"`},
			{"pattern ops", `code bpchar_pattern_ops`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newFixture(t)
				f.exec(t, `
					CREATE TABLE %[1]s.codes (
						id bigint,
						code char(5)
					) PARTITION BY RANGE (`+tc.key+`);
					CREATE TABLE %[1]s.codes_default PARTITION OF %[1]s.codes DEFAULT;
					INSERT INTO %[1]s.codes VALUES (1, 'B'), (2, 'zz');
					CREATE TABLE %[1]s.codes_a_to_m (
						id bigint,
						code char(5)
					);
					INSERT INTO %[1]s.codes_a_to_m VALUES (3, 'ab'), (4, 'lm')`)

				f.requireAttachesWithoutAScan(t, "codes", "codes_a_to_m", "codes_default", `ALTER TABLE %[1]s.codes
					ATTACH PARTITION codes_a_to_m
					FOR VALUES FROM ('a') TO ('m')`,
					"FOR VALUES FROM ('a    ') TO ('m    ')")
			})
		}
	})
}

// 'M' sorts after 'a' under the database's en_US, and before it under "C",
// so under a key that compares in "C" the range FROM ('a') TO ('M') is
// empty. It is refused as unprovable before anything is added, rather than
// validated as a contradictory proof that blames the table's rows.
func TestAttachPartitionOnlineRefusesARangeInvertedUnderTheKeysCollation(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		for _, tc := range []struct{ name, column, key string }{
			// The key names the collation.
			{"key collation", `word text`, `word COLLATE "C"`},
			// The column's own collation decides the order, with no
			// COLLATE in the printed key.
			{"column collation", `word text COLLATE "C"`, `word`},
			// A key expression naming the collation orders as the
			// column does.
			{"expression collation", `word text`, `lower(word) COLLATE "C"`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newFixture(t)
				f.exec(t, `
					CREATE TABLE %[1]s.words (
						id bigint,
						`+tc.column+`
					) PARTITION BY RANGE (`+tc.key+`);
					CREATE TABLE %[1]s.words_default PARTITION OF %[1]s.words DEFAULT;
					CREATE TABLE %[1]s.words_a_to_m (
						id bigint,
						`+tc.column+`
					);
					INSERT INTO %[1]s.words_a_to_m VALUES (1, 'apple')`)

				f.requireRefusedAsUnprovable(t, "words", "words_a_to_m", "words_default", `ALTER TABLE %[1]s.words
					ATTACH PARTITION words_a_to_m
					FOR VALUES FROM ('a') TO ('M')`)
			})
		}
	})
}

// A range whose sides sort in order under the key's collation but whose
// first column is the same on both sides is not inverted: the order is
// decided on the second column, as the server decides it.
func TestAttachPartitionOnlineProvesARangeOrderedOnItsSecondColumn(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TABLE %[1]s.words (
				id bigint,
				region text,
				word text
			) PARTITION BY RANGE (region COLLATE "C", word COLLATE "C");
			CREATE TABLE %[1]s.words_default PARTITION OF %[1]s.words DEFAULT;
			INSERT INTO %[1]s.words VALUES (1, 'eu', 'B'), (2, 'us', 'apple');
			CREATE TABLE %[1]s.words_eu_a_to_m (
				id bigint,
				region text,
				word text
			);
			INSERT INTO %[1]s.words_eu_a_to_m VALUES (3, 'eu', 'apple')`)

		f.requireAttachesWithoutAScan(t, "words", "words_eu_a_to_m", "words_default", `ALTER TABLE %[1]s.words
			ATTACH PARTITION words_eu_a_to_m
			FOR VALUES FROM ('eu', 'a') TO ('eu', 'm')`,
			"FOR VALUES FROM ('eu', 'a') TO ('eu', 'm')")
	})
}

// A two-column range key names COLLATE "C" on its first column only, and
// the bound's first column is equal on both sides, so the proof's equal
// prefix compares that column under "C". The DEFAULT partition's row
// ('EU', 'b') is outside the bound only because 'EU' differs from 'eu'; and
// its row ('eu', 'B') is outside only because the second column compares
// under the database's en_US, where 'B' sorts after 'a' but the bound is
// FROM 'c'.
func TestAttachPartitionOnlineProvesARangeKeyWithACollationOnSomeColumns(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TABLE %[1]s.words (
				id bigint,
				region text,
				word text
			) PARTITION BY RANGE (region COLLATE "C", word);
			CREATE TABLE %[1]s.words_default PARTITION OF %[1]s.words DEFAULT;
			INSERT INTO %[1]s.words VALUES (1, 'EU', 'd'), (2, 'eu', 'B');
			CREATE TABLE %[1]s.words_eu_c_to_m (
				id bigint,
				region text,
				word text
			);
			INSERT INTO %[1]s.words_eu_c_to_m VALUES (3, 'eu', 'cherry'), (4, 'eu', 'lemon')`)

		f.requireAttachesWithoutAScan(t, "words", "words_eu_c_to_m", "words_default", `ALTER TABLE %[1]s.words
			ATTACH PARTITION words_eu_c_to_m
			FOR VALUES FROM ('eu', 'c') TO ('eu', 'm')`,
			"FOR VALUES FROM ('eu', 'c') TO ('eu', 'm')")
	})
}

// A list key that names text_pattern_ops, and one that names both COLLATE
// "C" and text_pattern_ops, are proven with the operator class's equality
// operator.
func TestAttachPartitionOnlineProvesAListKeyWithAnOperatorClass(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		for _, tc := range []struct{ name, key string }{
			{"pattern ops", `name text_pattern_ops`},
			{"collate and pattern ops", `name COLLATE "C" text_pattern_ops`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newFixture(t)
				f.exec(t, `
					CREATE TABLE %[1]s.tags (
						id bigint,
						name text
					) PARTITION BY LIST (`+tc.key+`);
					CREATE TABLE %[1]s.tags_default PARTITION OF %[1]s.tags DEFAULT;
					INSERT INTO %[1]s.tags VALUES (1, 'A');
					CREATE TABLE %[1]s.tags_ab (
						id bigint,
						name text
					);
					INSERT INTO %[1]s.tags_ab VALUES (2, 'a'), (3, 'b')`)

				f.requireAttachesWithoutAScan(t, "tags", "tags_ab", "tags_default", `ALTER TABLE %[1]s.tags
					ATTACH PARTITION tags_ab
					FOR VALUES IN ('a', 'b')`,
					"FOR VALUES IN ('a', 'b')")
			})
		}
	})
}

// A key that names a collation created in the application's schema, and a
// key that names COLLATE "default" on a column declared COLLATE "C", are
// proven under the collation the key names, schema-qualified.
func TestAttachPartitionOnlineProvesAKeyNamingACollationOutsidePgCatalog(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		t.Run("a collation in the application's schema", func(t *testing.T) {
			f := newFixture(t)
			f.exec(t, `
				CREATE COLLATION %[1]s.bytes (provider = libc, locale = 'C');
				CREATE TABLE %[1]s.words (
					id bigint,
					word text
				) PARTITION BY RANGE (word COLLATE %[1]s.bytes);
				CREATE TABLE %[1]s.words_default PARTITION OF %[1]s.words DEFAULT;
				INSERT INTO %[1]s.words VALUES (1, 'B'), (2, 'zebra');
				CREATE TABLE %[1]s.words_a_to_m (
					id bigint,
					word text
				);
				INSERT INTO %[1]s.words_a_to_m VALUES (3, 'apple')`)

			f.requireAttachesWithoutAScan(t, "words", "words_a_to_m", "words_default", `ALTER TABLE %[1]s.words
				ATTACH PARTITION words_a_to_m
				FOR VALUES FROM ('a') TO ('m')`,
				"FOR VALUES FROM ('a') TO ('m')")
		})
		// The column sorts in "C" and the key in en_US, where 'B' lies
		// inside 'a'..'m'; the DEFAULT partition holds 'Z' instead, which
		// en_US sorts after 'm' and "C" before 'a'.
		t.Run("COLLATE default on a column declared COLLATE C", func(t *testing.T) {
			f := newFixture(t)
			f.exec(t, `
				CREATE TABLE %[1]s.words (
					id bigint,
					word text COLLATE "C"
				) PARTITION BY RANGE (word COLLATE "default");
				CREATE TABLE %[1]s.words_default PARTITION OF %[1]s.words DEFAULT;
				INSERT INTO %[1]s.words VALUES (1, 'Z');
				CREATE TABLE %[1]s.words_a_to_m (
					id bigint,
					word text COLLATE "C"
				);
				INSERT INTO %[1]s.words_a_to_m VALUES (3, 'apple'), (4, 'Bee')`)

			f.requireAttachesWithoutAScan(t, "words", "words_a_to_m", "words_default", `ALTER TABLE %[1]s.words
				ATTACH PARTITION words_a_to_m
				FOR VALUES FROM ('a') TO ('m')`,
				"FOR VALUES FROM ('a') TO ('m')")
		})
	})
}

// A key expression that names the text_pattern_ops operator class
// partitions by that class's operators (~>=~, ~<~), which compare byte by
// byte, and the proofs compare the expression with them too, so the attach
// scans neither table. Byte by byte 'éclair' sorts after 'm', so the
// DEFAULT partition's row lies outside the new range and its exclusion
// holds, where the database's linguistic collation would put it inside.
func TestAttachPartitionOnlineProvesAKeyExpressionWithAnOperatorClass(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TABLE %[1]s.words (
				id bigint,
				word text
			) PARTITION BY RANGE (lower(word) text_pattern_ops);
			CREATE TABLE %[1]s.words_default PARTITION OF %[1]s.words DEFAULT;
			INSERT INTO %[1]s.words VALUES (1, 'Éclair'), (2, 'zebra');
			CREATE TABLE %[1]s.words_a_to_m (
				id bigint,
				word text
			);
			INSERT INTO %[1]s.words_a_to_m VALUES (3, 'Apple'), (4, 'lemon')`)

		f.requireAttachesWithoutAScan(t, "words", "words_a_to_m", "words_default", `ALTER TABLE %[1]s.words
			ATTACH PARTITION words_a_to_m
			FOR VALUES FROM ('a') TO ('m')`,
			"FOR VALUES FROM ('a') TO ('m')")
	})
}

// A key expression that names COLLATE "C" partitions under "C", and the
// proofs compare the expression under it the way the server relabels it,
// so the attach scans neither table. In "C" 'éclair' sorts after 'm', so
// the DEFAULT partition's row lies outside the new range and its exclusion
// holds, where the database's linguistic collation would put it inside.
func TestAttachPartitionOnlineProvesAKeyExpressionWithAnExplicitCollation(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TABLE %[1]s.words (
				id bigint,
				word text
			) PARTITION BY RANGE (lower(word) COLLATE "C");
			CREATE TABLE %[1]s.words_default PARTITION OF %[1]s.words DEFAULT;
			INSERT INTO %[1]s.words VALUES (1, 'Éclair'), (2, 'zebra');
			CREATE TABLE %[1]s.words_a_to_m (
				id bigint,
				word text
			);
			INSERT INTO %[1]s.words_a_to_m VALUES (3, 'Apple'), (4, 'lemon')`)

		f.requireAttachesWithoutAScan(t, "words", "words_a_to_m", "words_default", `ALTER TABLE %[1]s.words
			ATTACH PARTITION words_a_to_m
			FOR VALUES FROM ('a') TO ('m')`,
			"FOR VALUES FROM ('a') TO ('m')")
	})
}

// A key expression that names both a collation and an operator class,
// lower(name) COLLATE "C" text_pattern_ops, is proven with the operator
// class's equality under "C". The DEFAULT partition's 'Zed' lowers to
// 'zed', outside the new list, so its exclusion holds.
func TestAttachPartitionOnlineProvesAKeyExpressionWithACollationAndAnOperatorClass(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TABLE %[1]s.tags (
				id bigint,
				name text
			) PARTITION BY LIST (lower(name) COLLATE "C" text_pattern_ops);
			CREATE TABLE %[1]s.tags_default PARTITION OF %[1]s.tags DEFAULT;
			INSERT INTO %[1]s.tags VALUES (1, 'Zed');
			CREATE TABLE %[1]s.tags_ab (
				id bigint,
				name text
			);
			INSERT INTO %[1]s.tags_ab VALUES (2, 'A'), (3, 'b')`)

		f.requireAttachesWithoutAScan(t, "tags", "tags_ab", "tags_default", `ALTER TABLE %[1]s.tags
			ATTACH PARTITION tags_ab
			FOR VALUES IN ('a', 'b')`,
			"FOR VALUES IN ('a', 'b')")
	})
}

// The online create goes through the same key read: under a key that names
// COLLATE "C" it creates the partition and attaches it, and the DEFAULT
// partition's 'B', inside the bound under en_US, does not stop the
// exclusion's validation.
func TestCreatePartitionOnlineUnderAKeyWithAnExplicitCollation(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TABLE %[1]s.events (
				id bigint,
				region text
			) PARTITION BY RANGE (region COLLATE "C");
			CREATE TABLE %[1]s.events_default PARTITION OF %[1]s.events DEFAULT;
			INSERT INTO %[1]s.events VALUES (1, 'B')`)

		rep, err := f.createOnline(t, `CREATE TABLE %[1]s.events_a_to_m
			PARTITION OF %[1]s.events
			FOR VALUES FROM ('a') TO ('m')`)
		require.NoError(t, err)
		assert.True(t, rep.Attached)
		assert.Equal(t, "FOR VALUES FROM ('a') TO ('m')", f.partitionBound(t, "events_a_to_m"))
		assert.Empty(t, f.proofConstraints(t, "events_default"))
	})
}
