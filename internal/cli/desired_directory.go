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
	"strings"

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
	// desiredKindExtension is a file that declares one extension.
	desiredKindExtension desiredKind = "extension"
	// desiredKindEnumType is a file that declares one enum type.
	desiredKindEnumType desiredKind = "enum_type"
	// desiredKindSequence is a file that declares one standalone sequence.
	desiredKindSequence desiredKind = "sequence"
	// desiredKindTable is a file that declares one table, its indexes, and
	// optionally its row security.
	desiredKindTable desiredKind = "table"
	// desiredKindPartitions is a file that declares partitions of one
	// partitioned table with CREATE TABLE ... PARTITION OF.
	desiredKindPartitions desiredKind = "partitions"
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
// run reports them: extensions, types, sequences, tables, then partitions,
// the order an apply would need them in, since a table may use a type an
// extension installs. Each file is still planned against the live schema
// alone, so the order does not let a file name what only another file of
// the run declares. A new kind is one rule here, in its load position.
func desiredLoadOrder() []desiredKindRule {
	return []desiredKindRule{
		{kind: desiredKindExtension, admits: declaresExtension},
		{kind: desiredKindEnumType, admits: declaresEnumType},
		{kind: desiredKindSequence, admits: declaresSequence},
		{kind: desiredKindTable, admits: declaresTable},
		{kind: desiredKindPartitions, admits: declaresPartitions},
	}
}

// declaresExtension reports whether f was admitted as an extension file.
func declaresExtension(f statement.DesiredFile) bool {
	_, ok := f.Extension()
	return ok
}

// declaresPartitions reports whether f was admitted as a partitions file.
func declaresPartitions(f statement.DesiredFile) bool {
	_, ok := f.Partitions()
	return ok
}

// declaresEnumType reports whether f was admitted as an enum type file.
func declaresEnumType(f statement.DesiredFile) bool {
	_, ok := f.EnumType()
	return ok
}

// declaresSequence reports whether f was admitted as a sequence file.
func declaresSequence(f statement.DesiredFile) bool {
	_, ok := f.Sequence()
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
	unsupported.err = fmt.Errorf("desired schema %s was admitted as a %s file, a kind a directory run has no load position for",
		p, file.Statements()[0].Kind())
	return unsupported
}

// declaredObject is an object an admitted desired file declares, keyed as
// PostgreSQL keys names in --schema: tables, sequences, and partitions
// share the relation namespace, an enum type has a name of its own, and an
// extension's name is unique in the database, whatever its schema. A
// partitions file also claims the set of its parent's partitions, since it
// reports every live partition it does not declare.
type declaredObject struct {
	namespace string
	name      string
}

// partitionSetNamespace keys a partitions file's claim on the set of its
// parent's partitions.
const partitionSetNamespace = "partition-set"

// declares returns the objects entry's file declares, and none for a file
// no kind admits.
func (e desiredEntry) declares() []declaredObject {
	switch e.kind {
	case desiredKindExtension:
		extension, _ := e.file.Extension()
		return []declaredObject{{namespace: "extension", name: extension.Name()}}
	case desiredKindEnumType:
		enumType, _ := e.file.EnumType()
		return []declaredObject{{namespace: "type", name: enumType.Name()}}
	case desiredKindSequence:
		sequence, _ := e.file.Sequence()
		return []declaredObject{{namespace: "relation", name: sequence.Name()}}
	case desiredKindTable:
		return []declaredObject{{namespace: "relation", name: e.file.Table()}}
	case desiredKindPartitions:
		partitions, _ := e.file.Partitions()
		objects := []declaredObject{{namespace: partitionSetNamespace, name: "the partition set of " + partitions.Parent()}}
		for _, p := range partitions.Partitions() {
			objects = append(objects, declaredObject{namespace: "relation", name: p.Name})
		}
		return objects
	default:
		return nil
	}
}

// refuseDuplicateDeclarations fails a directory run in which two files
// declare one object. Each file is compared with the live schema on its
// own, so the run would report one answer per file for that object, and
// which file states the desired state is the author's to settle. The error
// names every file of every such object.
func refuseDuplicateDeclarations(entries []desiredEntry) error {
	paths := map[declaredObject][]string{}
	var order []declaredObject
	for _, e := range entries {
		for _, obj := range e.declares() {
			if len(paths[obj]) == 0 {
				order = append(order, obj)
			}
			paths[obj] = append(paths[obj], e.path)
		}
	}
	var clashes []string
	for _, obj := range order {
		if len(paths[obj]) > 1 {
			clashes = append(clashes, fmt.Sprintf("%s is declared by %s", obj.name, strings.Join(paths[obj], ", ")))
		}
	}
	if len(clashes) == 0 {
		return nil
	}
	return fmt.Errorf("a desired directory declares each object in one file, and %s; keep one file per object, "+
		"or --exclude the others", strings.Join(clashes, "; "))
}

// findDesiredFiles walks root and returns the path of every file under it,
// recursively, whose name ends in .sql, in lowercase. It leaves out each
// file or directory whose name starts with a dot, such as .git, and each
// whose path relative to root matches an exclude pattern. The walk follows
// a symbolic link to a file, wherever it points, and does not follow one to
// a directory. A directory run with nothing to check is an error, not a
// clean pass, and so is an exclude pattern that matches nothing, which is a
// typo or a pattern a rename left stale.
func findDesiredFiles(root string, exclude []string) ([]string, error) {
	matched := make([]bool, len(exclude))
	paths, err := walkDesiredFiles(root, exclude, matched)
	if err != nil {
		return nil, err
	}
	if err := refuseUnmatchedExcludes(exclude, matched, root); err != nil {
		return nil, err
	}
	return paths, nil
}

// walkDesiredFiles is findDesiredFiles without the check that every exclude
// pattern matched: it marks in matched each pattern that matched a path
// under root, so a run over two directories can require each pattern to
// match in either of them.
func walkDesiredFiles(root string, exclude []string, matched []bool) ([]string, error) {
	paths, err := collectDesiredFiles(root, exclude, matched)
	if err != nil {
		return nil, err
	}
	if len(paths) == 0 {
		return nil, fmt.Errorf("desired directory %s holds no .sql file to check", root)
	}
	return paths, nil
}

// collectDesiredFiles is walkDesiredFiles for a directory that may hold no
// .sql file, such as the source of the first schema files of a project.
func collectDesiredFiles(root string, exclude []string, matched []bool) ([]string, error) {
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
		if strings.HasPrefix(d.Name(), ".") || excluded(exclude, filepath.ToSlash(rel), matched) {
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
	return paths, nil
}

// refuseUnmatchedExcludes fails a run with an exclude pattern that matched
// nothing under any of its directories.
func refuseUnmatchedExcludes(exclude []string, matched []bool, roots ...string) error {
	for i, pattern := range exclude {
		if !matched[i] {
			return fmt.Errorf("--exclude %q matched no file or directory under %s; "+
				"a pattern matches the whole path relative to the directory, and * does not cross /", pattern, strings.Join(roots, " or "))
		}
	}
	return nil
}

// excluded reports whether rel, a slash-separated path relative to the
// desired directory, matches any exclude pattern, and marks in matched each
// pattern that does. The patterns were validated before the walk, so a
// match cannot fail.
func excluded(patterns []string, rel string, matched []bool) bool {
	hit := false
	for i, pattern := range patterns {
		if ok, _ := path.Match(pattern, rel); ok {
			matched[i] = true
			hit = true
		}
	}
	return hit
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
	return directoryRunExitErr(t.Errors, t.Refused, t.Files)
}

// directoryRunExitErr is the result of a run over a directory of desired
// files as its worst file outcome, the same for every command that runs
// over one: a file with an error fails the run (exit 1), else a refused
// file refuses it (exit 2), else the run succeeds (exit 0).
func directoryRunExitErr(errored, refused, files int) error {
	if errored > 0 {
		return fmt.Errorf("%d of %d desired files failed; each failure is reported with its file", errored, files)
	}
	if refused > 0 {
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
