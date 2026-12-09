package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/block/pg-sprite/pkg/verdict"
)

// lintDirectoryFormatVersion is the version of the --json document lint
// --source-dir prints. Each file's result inside it is the document lint
// --desired --json prints for that file alone, versioned on its own.
const lintDirectoryFormatVersion = 1

// lintOutcome is one file's result in a lint --source-dir run.
type lintOutcome string

const (
	// lintOutcomeClean is a file the desired-file admission accepts and no
	// other file of the directory declares the same object as.
	lintOutcomeClean lintOutcome = "clean"
	// lintOutcomeRefused is a file refused with a typed verdict: lint
	// --desired would exit 2 for it.
	lintOutcomeRefused lintOutcome = "refused"
	// lintOutcomeError is a file rejected without a verdict, such as one that
	// cannot be read, is not valid SQL, or declares an object an earlier file
	// of the directory already declares: lint --desired would exit 1 for the
	// first two.
	lintOutcomeError lintOutcome = "error"
)

// lintTally counts a lint --source-dir run's files by outcome.
type lintTally struct {
	Files   int `json:"files"`
	Clean   int `json:"clean"`
	Refused int `json:"refused"`
	Errors  int `json:"errors"`
}

// add counts one file's outcome.
func (t *lintTally) add(o lintOutcome) {
	t.Files++
	switch o {
	case lintOutcomeClean:
		t.Clean++
	case lintOutcomeRefused:
		t.Refused++
	case lintOutcomeError:
		t.Errors++
	}
}

// String is the closing summary line's counts.
func (t lintTally) String() string {
	return fmt.Sprintf("%s: %d clean, %d refused, %s",
		countNoun(t.Files, "file"), t.Clean, t.Refused, countNoun(t.Errors, "error"))
}

// exitErr is the run's result as the worst file outcome: a file with an
// error fails the run (exit 1), else a refused file refuses it (exit 2),
// else the run is clean (exit 0).
func (t lintTally) exitErr() error {
	if t.Errors > 0 {
		return fmt.Errorf("%d of %d desired files failed; each failure is reported with its file", t.Errors, t.Files)
	}
	if t.Refused > 0 {
		return verdict.ErrRefused
	}
	return nil
}

// lintFileOutcome maps a file's result to its outcome: the refusal sentinel
// to refused, any other error to error, and success to clean.
func lintFileOutcome(err error) lintOutcome {
	if errors.Is(err, verdict.ErrRefused) {
		return lintOutcomeRefused
	}
	if err != nil {
		return lintOutcomeError
	}
	return lintOutcomeClean
}

// lintDirectoryReport is the --json document of lint --source-dir: one entry
// per file in load order, and the counts by outcome.
type lintDirectoryReport struct {
	FormatVersion int              `json:"format_version"`
	Directory     string           `json:"directory"`
	Files         []lintFileReport `json:"files"`
	Summary       lintTally        `json:"summary"`
}

// lintFileReport is one file's entry: its kind and outcome, and either the
// document lint --desired --json prints for it (the empty lint report or a
// refusal verdict) or the error it failed with.
type lintFileReport struct {
	Path    string          `json:"path"`
	Kind    desiredKind     `json:"kind"`
	Outcome lintOutcome     `json:"outcome"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   string          `json:"error,omitempty"`
}

// runSourceDir checks every desired file under --source-dir offline, in the
// load order a --desired directory diff uses, printing each file's section
// in the command's format, then the summary. Each file gets the admission
// lint --desired runs on one file. The directory adds one check no single
// file can make: two files that declare the same table or enum type leave
// the desired state ambiguous, so the later file in load order fails. No
// file stops the run, since nothing a file holds can fail the files after
// it.
func (c *LintCmd) runSourceDir(out io.Writer) error {
	paths, err := findDesiredFiles(c.SourceDir, c.Exclude)
	if err != nil {
		return err
	}
	entries := classifyDesiredFiles(paths)
	declared := map[string]string{}

	w := &stickyWriter{out: out, pal: c.palette(out)}
	report := lintDirectoryReport{FormatVersion: lintDirectoryFormatVersion, Directory: c.SourceDir, Files: []lintFileReport{}}
	for _, entry := range entries {
		var section bytes.Buffer
		target := out
		if c.JSON {
			target = &section
		} else {
			writeDesiredFileHeader(w, false, entry)
		}
		fileErr := c.lintEntry(target, entry, declared)
		outcome := lintFileOutcome(fileErr)
		report.Summary.add(outcome)
		if c.JSON {
			fileReport, err := lintJSONFileReport(entry, outcome, section.Bytes(), fileErr)
			if err != nil {
				return err
			}
			report.Files = append(report.Files, fileReport)
			continue
		}
		if outcome == lintOutcomeError {
			writeDesiredFileError(w, false, fileErr)
		}
		if w.err != nil {
			return w.err
		}
	}
	if err := c.writeSourceDirSummary(out, w, report); err != nil {
		return err
	}
	return report.Summary.exitErr()
}

// lintEntry checks one classified file, writing its output to out: the
// refusal of a file no kind admits, the error of a file that declares an
// object an earlier file declares, or the clean result. declared maps each
// object an earlier file declared to that file's path.
func (c *LintCmd) lintEntry(out io.Writer, entry desiredEntry, declared map[string]string) error {
	if entry.kind == desiredKindUnsupported {
		return desiredFileRefusal(out, c.palette(out), c.JSON, false, entry.err, "")
	}
	if object := declaredObject(entry); object != "" {
		if first, ok := declared[object]; ok {
			return fmt.Errorf("%s declares %s, which %s already declares; keep each object in one file", entry.path, object, first)
		}
		declared[object] = entry.path
	}
	return c.writeDesiredClean(out, entry.path)
}

// declaredObject names the object an admitted file declares, as the
// duplicate check compares it: its kind and its unqualified name. A desired
// file names its objects unqualified and the schema comes from the command,
// so two files with the same name declare the same object.
func declaredObject(entry desiredEntry) string {
	switch entry.kind {
	case desiredKindEnumType:
		enumType, _ := entry.file.EnumType()
		return fmt.Sprintf("enum type %s", enumType.Name())
	case desiredKindTable:
		return fmt.Sprintf("table %s", entry.file.Table())
	default:
		return ""
	}
}

// writeSourceDirSummary closes the run: the JSON document under --json,
// otherwise the summary line.
func (c *LintCmd) writeSourceDirSummary(out io.Writer, w *stickyWriter, report lintDirectoryReport) error {
	if c.JSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			return fmt.Errorf("write lint report: %w", err)
		}
		return nil
	}
	w.entry("summary:")
	w.printf("  %s\n", report.Summary.String())
	return w.err
}

// lintJSONFileReport builds one file's JSON entry from the document its
// check printed. A file that failed printed nothing and carries its error
// instead; any other file must have printed exactly one JSON document.
func lintJSONFileReport(entry desiredEntry, outcome lintOutcome, section []byte, fileErr error) (lintFileReport, error) {
	fileReport := lintFileReport{Path: entry.path, Kind: entry.kind, Outcome: outcome}
	if outcome == lintOutcomeError {
		fileReport.Error = fileErr.Error()
		return fileReport, nil
	}
	if !json.Valid(section) {
		return fileReport, fmt.Errorf("lint source directory: the report for %s is not one JSON document", entry.path)
	}
	fileReport.Result = bytes.TrimSpace(section)
	return fileReport, nil
}
