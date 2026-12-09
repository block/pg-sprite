package cli

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"

	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// A --desired directory run takes every *.sql file under the directory,
// classifies each by what it declares, and processes the files in load
// order: the kinds in desiredLoadOrder's order, then path order within a
// kind, then every file no kind admits. Each file gets its own outcome, and
// the run's exit code is the worst of them.

// desiredKind names what a desired file declares, as a directory run
// reports it.
type desiredKind string

const (
	// desiredKindEnumType is a file that declares one enum type.
	desiredKindEnumType desiredKind = "enum_type"
	// desiredKindTable is a file that declares one table, its indexes, and
	// optionally its row security.
	desiredKindTable desiredKind = "table"
	// desiredKindUnsupported is a file no desired-file kind admits: it
	// could not be read, or its admission refused it, and its outcome says
	// why.
	desiredKindUnsupported desiredKind = "unsupported"
)

// desiredKindRule matches one desired-file kind to the files it admits.
type desiredKindRule struct {
	kind   desiredKind
	admits func(statement.DesiredFile) bool
}

// desiredLoadOrder lists the desired-file kinds in the order a directory
// run processes them: types, sequences, tables, partitions, so a file is
// planned after the files that declare what it names. A new kind is one
// rule here, in its load position.
func desiredLoadOrder() []desiredKindRule {
	return []desiredKindRule{
		{kind: desiredKindEnumType, admits: declaresEnumType},
		{kind: desiredKindTable, admits: declaresTable},
	}
}

// declaresEnumType reports whether f was admitted as an enum type file.
func declaresEnumType(f statement.DesiredFile) bool {
	_, ok := f.EnumType()
	return ok
}

// declaresTable reports whether f was admitted as a table file, with or
// without row security.
func declaresTable(f statement.DesiredFile) bool {
	if _, ok := f.Schema(); ok {
		return true
	}
	_, ok := f.RowSecurity()
	return ok
}

// desiredEntry is one file of a directory run, classified.
type desiredEntry struct {
	path string
	kind desiredKind
	// rank is the kind's position in desiredLoadOrder; an unsupported file
	// ranks after every kind.
	rank int
	file statement.DesiredFile
	// err is why the file was not admitted: the read error, or the
	// admission's typed refusal. It is set exactly when kind is
	// desiredKindUnsupported.
	err error
}

// classifyDesiredFiles reads and admits each file and returns the entries
// in load order. A file that cannot be read or is refused is kept, ranked
// last, so its outcome is reported with the others.
func classifyDesiredFiles(paths []string) []desiredEntry {
	rules := desiredLoadOrder()
	entries := make([]desiredEntry, 0, len(paths))
	for _, p := range paths {
		entries = append(entries, classifyDesiredFile(p, rules))
	}
	slices.SortStableFunc(entries, func(a, b desiredEntry) int {
		return cmp.Or(cmp.Compare(a.rank, b.rank), cmp.Compare(a.path, b.path))
	})
	return entries
}

// classifyDesiredFile reads and admits one file and names its kind.
func classifyDesiredFile(p string, rules []desiredKindRule) desiredEntry {
	unsupported := desiredEntry{path: p, kind: desiredKindUnsupported, rank: len(rules)}
	raw, err := os.ReadFile(p)
	if err != nil {
		unsupported.err = fmt.Errorf("read desired schema: %w", err)
		return unsupported
	}
	file, err := statement.ParseDesiredFile(string(raw))
	if err != nil {
		unsupported.err = err
		return unsupported
	}
	for rank, rule := range rules {
		if rule.admits(file) {
			return desiredEntry{path: p, kind: rule.kind, rank: rank, file: file}
		}
	}
	unsupported.err = fmt.Errorf("desired schema %s was admitted as a kind a directory run has no load position for", p)
	return unsupported
}

// findDesiredFiles walks root and returns the path of every *.sql file
// under it, recursively, leaving out each file or directory whose path
// relative to root matches an exclude pattern. A directory run with nothing
// to check is an error, not a clean pass.
func findDesiredFiles(root string, exclude []string) ([]string, error) {
	var paths []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if p == root {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if excluded(exclude, filepath.ToSlash(rel)) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() || filepath.Ext(p) != ".sql" {
			return nil
		}
		paths = append(paths, p)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read desired directory %s: %w", root, err)
	}
	if len(paths) == 0 {
		return nil, fmt.Errorf("desired directory %s holds no .sql file to check", root)
	}
	return paths, nil
}

// excluded reports whether rel, a slash-separated path relative to the
// desired directory, matches any exclude pattern. The patterns were
// validated before the walk, so a match cannot fail.
func excluded(patterns []string, rel string) bool {
	for _, pattern := range patterns {
		if matched, _ := path.Match(pattern, rel); matched {
			return true
		}
	}
	return false
}

// validateExcludes rejects an --exclude pattern that is not valid
// path.Match syntax.
func validateExcludes(patterns []string) error {
	for _, pattern := range patterns {
		if _, err := path.Match(pattern, ""); err != nil {
			return fmt.Errorf("--exclude %q: %w", pattern, err)
		}
	}
	return nil
}

// desiredOutcome is one file's result in a directory run.
type desiredOutcome string

const (
	// desiredOutcomeChanges is a file whose plan has a statement to run.
	desiredOutcomeChanges desiredOutcome = "changes"
	// desiredOutcomeNoChanges is a file the live schema already matches.
	desiredOutcomeNoChanges desiredOutcome = "no_changes"
	// desiredOutcomeRefused is a file refused with a typed verdict: the
	// single-file run would exit 2.
	desiredOutcomeRefused desiredOutcome = "refused"
	// desiredOutcomeError is a file that failed without a verdict: the
	// single-file run would exit 1.
	desiredOutcomeError desiredOutcome = "error"
)

// desiredTally counts a directory run's files by outcome.
type desiredTally struct {
	Files     int `json:"files"`
	Changes   int `json:"changes"`
	NoChanges int `json:"no_changes"`
	Refused   int `json:"refused"`
	Errors    int `json:"errors"`
}

// add counts one file's outcome.
func (t *desiredTally) add(o desiredOutcome) {
	t.Files++
	switch o {
	case desiredOutcomeChanges:
		t.Changes++
	case desiredOutcomeNoChanges:
		t.NoChanges++
	case desiredOutcomeRefused:
		t.Refused++
	case desiredOutcomeError:
		t.Errors++
	}
}

// String is the closing summary line's counts.
func (t desiredTally) String() string {
	return fmt.Sprintf("%s: %d with changes, %d with no changes, %d refused, %s",
		countNoun(t.Files, "file"), t.Changes, t.NoChanges, t.Refused, countNoun(t.Errors, "error"))
}

// exitErr is the run's result as the worst file outcome: a failed file
// fails the run (exit 1), else a refused file refuses it (exit 2), else the
// run succeeds (exit 0) whether or not a file has changes, as a single-file
// diff does.
func (t desiredTally) exitErr() error {
	if t.Errors > 0 {
		return fmt.Errorf("%d of %d desired files failed; each failure is reported with its file", t.Errors, t.Files)
	}
	if t.Refused > 0 {
		return verdict.ErrRefused
	}
	return nil
}

// fileOutcome maps a file's single-file result to its outcome: the refusal
// sentinel to refused, any other error to error, and success to changes or
// no changes by whether its plan has a statement to run.
func fileOutcome(err error, changes bool) desiredOutcome {
	if errors.Is(err, verdict.ErrRefused) {
		return desiredOutcomeRefused
	}
	if err != nil {
		return desiredOutcomeError
	}
	if changes {
		return desiredOutcomeChanges
	}
	return desiredOutcomeNoChanges
}
