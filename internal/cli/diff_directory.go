package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
)

// desiredDirectoryFormatVersion is the version of the --json document a
// --desired directory diff prints. Each file's result inside it is the
// single-file document, versioned by its own format_version.
const desiredDirectoryFormatVersion = 1

// desiredDirectoryReport is the --json document of a --desired directory
// diff: one entry per file in load order, and the counts by outcome.
type desiredDirectoryReport struct {
	FormatVersion int                 `json:"format_version"`
	Directory     string              `json:"directory"`
	Files         []desiredFileReport `json:"files"`
	// SourceDirectory is, for a --source-dir run, the directory loaded into
	// the scratch database that each result reads as the live schema.
	SourceDirectory string `json:"source_directory,omitempty"`
	// SourceOnly is, for a --source-dir run, what only the source files
	// declare: diff plans no drop for it.
	SourceOnly []string     `json:"source_only,omitempty"`
	Summary    desiredTally `json:"summary"`
}

// desiredFileReport is one file's entry: its kind and outcome, and either
// the document a single-file diff --json prints for it (a plan report or a
// refusal verdict) or the error it failed with.
type desiredFileReport struct {
	Path    string          `json:"path"`
	Kind    desiredKind     `json:"kind"`
	Outcome desiredOutcome  `json:"outcome"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   string          `json:"error,omitempty"`
}

// runDirectory diffs every desired file under the --desired directory.
func (c *DiffCmd) runDirectory(ctx context.Context, out io.Writer) error {
	paths, err := findDesiredFiles(c.Desired, c.Exclude)
	if err != nil {
		return err
	}
	entries := classifyDesiredFiles(paths)
	if err := refuseDuplicateDeclarations(entries); err != nil {
		return err
	}
	return c.diffEntries(ctx, out, entries)
}

// diffEntries diffs the classified files of the --desired directory in load
// order over one connection pool, printing each file's section in the
// command's format, then the summary. A file that is refused or fails does
// not stop the run; a pool that cannot be opened, or a cancelled context,
// does, since every later file would fail the same way.
func (c *DiffCmd) diffEntries(ctx context.Context, out io.Writer, entries []desiredEntry) error {
	pools := newRunPool(c.Config())
	defer pools.close()

	w := &stickyWriter{out: out, pal: c.palette(out)}
	report := desiredDirectoryReport{FormatVersion: desiredDirectoryFormatVersion, Directory: c.Desired, Files: []desiredFileReport{}}
	if c.source != nil {
		report.SourceDirectory, report.SourceOnly = c.source.dir, c.source.only
		if !c.JSON {
			writeLoadedSource(w, c.SQL, c.source)
		}
	}
	for _, entry := range entries {
		var section bytes.Buffer
		target := out
		if c.JSON {
			target = &section
		} else {
			writeDesiredFileHeader(w, c.SQL, entry)
		}
		changes := false
		fileErr := c.diffEntry(ctx, target, pools, entry, &changes)
		if pools.failed() {
			return fileErr
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("diff desired directory %s: stopped at %s: %w", c.Desired, entry.path, ctxErr)
		}
		outcome := fileOutcome(fileErr, changes)
		report.Summary.add(outcome)
		if c.JSON {
			fileReport, err := jsonFileReport(entry, outcome, section.Bytes(), fileErr)
			if err != nil {
				return err
			}
			report.Files = append(report.Files, fileReport)
			continue
		}
		if outcome == desiredOutcomeError {
			writeDesiredFileError(w, c.SQL, fileErr)
		}
		if w.err != nil {
			return w.err
		}
	}
	if err := c.writeDirectorySummary(out, w, report); err != nil {
		return err
	}
	return report.Summary.exitErr()
}

// diffEntry runs the single-file diff for one classified file, writing its
// output to out: the refusal of a file no kind admits, or the plan of an
// admitted one. changes receives whether the plan has a statement to run.
// --foreign-key-schema applies to the table files only: an extension, enum
// type, sequence, or partitions file declares no foreign key, and a
// single-file run refuses the flag for one, but a directory holds every
// kind under one set of flags.
func (c *DiffCmd) diffEntry(ctx context.Context, out io.Writer, pools *runPool, entry desiredEntry, changes *bool) error {
	fileCmd := *c
	fileCmd.Desired = entry.path
	fileCmd.Exclude = nil
	fileCmd.changes = changes
	if entry.kind != desiredKindTable {
		fileCmd.ForeignKeySchema = nil
	}
	if entry.kind == desiredKindUnsupported {
		return desiredFileRefusal(out, c.palette(out), c.JSON, c.SQL, entry.err, "")
	}
	return fileCmd.diffFile(ctx, out, pools, entry.file)
}

// writeDesiredFileHeader opens one file's section of a directory run's text
// output, or of its --sql output when sqlFormat is set.
func writeDesiredFileHeader(w *stickyWriter, sqlFormat bool, entry desiredEntry) {
	header := fmt.Sprintf("desired file: %s (%s)", entry.path, entry.kind)
	if sqlFormat {
		w.printf("%s%s\n", blankLineAfterFirst(w), sqlDiagnosticComment(header))
		return
	}
	w.entry(header)
	w.printf("\n")
}

// writeDesiredFileError reports, in its file's section, the error a file
// failed with, which a single-file run would have printed on stderr. The
// message stays on one line, unwrapped, so a path in it is never split from
// the words around it and a search for the message finds it. The header
// already ended in a blank line, so the entry starts without one.
func writeDesiredFileError(w *stickyWriter, sqlFormat bool, fileErr error) {
	if sqlFormat {
		w.printf("%s\n", sqlDiagnosticComment("error: "+fileErr.Error()))
		return
	}
	w.printf("%s\n", w.pal.severity("error", "error:"))
	w.printf("  %s\n", fileErr.Error())
}

// writeDirectorySummary closes the run: the JSON document under --json,
// otherwise the summary line in the text or --sql format.
func (c *DiffCmd) writeDirectorySummary(out io.Writer, w *stickyWriter, report desiredDirectoryReport) error {
	switch {
	case c.JSON:
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			return fmt.Errorf("write desired directory report: %w", err)
		}
		return nil
	case c.SQL:
		writeSourceOnly(w, true, report.SourceOnly)
		w.printf("\n%s\n", sqlDiagnosticComment("summary: "+report.Summary.String()))
	default:
		writeSourceOnly(w, false, report.SourceOnly)
		w.entry("summary:")
		w.printf("  %s\n", report.Summary.String())
	}
	return w.err
}

// jsonFileReport builds one file's JSON entry from the document its
// single-file diff printed. A file that failed printed nothing and carries
// its error instead; any other file must have printed exactly one JSON
// document.
func jsonFileReport(entry desiredEntry, outcome desiredOutcome, section []byte, fileErr error) (desiredFileReport, error) {
	fileReport := desiredFileReport{Path: entry.path, Kind: entry.kind, Outcome: outcome}
	if outcome == desiredOutcomeError {
		fileReport.Error = fileErr.Error()
		return fileReport, nil
	}
	if !json.Valid(section) {
		return fileReport, fmt.Errorf("diff desired directory: the report for %s is not one JSON document", entry.path)
	}
	fileReport.Result = bytes.TrimSpace(section)
	return fileReport, nil
}

// blankLineAfterFirst is the separator before an --sql section header: a
// blank line before every header but the first.
func blankLineAfterFirst(w *stickyWriter) string {
	if !w.started {
		w.started = true
		return ""
	}
	return "\n"
}
