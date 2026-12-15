package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/block/pg-sprite/pkg/lint"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// ErrLintFindings is returned by lint when the script has error-severity
// findings, the statements the engine would refuse. It is always wrapped
// together with verdict.ErrRefused, so the process exits with the refusal
// code, as every other command does for a refusal; warnings alone pass. An
// unreadable or unparsable script is an input error and exits 1.
var ErrLintFindings = errors.New("lint found errors")

// onlineDDLReferenceURL is where output that recommends a safer form sends
// the reader. A URL rather than a repo path: an installed build has no
// docs/ tree, so the reference must be reachable from the string alone.
const onlineDDLReferenceURL = "https://github.com/block/pg-sprite/blob/main/docs/postgres-online-ddl-reference.md"

// runLint lints a DDL script: parse every statement through the PostgreSQL
// grammar, classify it with zero live facts, and report typed findings.
// Offline — no database. A clean script prints the lint summary alone, or
// the empty report under --json.
func (c *LintCmd) runLint(in io.Reader, out io.Writer) error {
	if c.SourceDir != "" {
		return c.runSourceDir(out)
	}
	var src []byte
	var err error
	if c.Path == "" {
		if src, err = io.ReadAll(in); err != nil {
			return fmt.Errorf("read DDL from stdin: %w", err)
		}
	} else if src, err = os.ReadFile(c.Path); err != nil {
		return fmt.Errorf("read DDL file: %w", err)
	}
	if c.Desired {
		return c.lintDesired(out, string(src))
	}
	report, err := lint.Check(string(src))
	if err != nil {
		return err
	}
	if c.JSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			return fmt.Errorf("write lint report: %w", err)
		}
	} else if err := c.writeScriptText(out, string(src), report); err != nil {
		return err
	}
	if report.Errors > 0 {
		return fmt.Errorf("%w: %w: %d", verdict.ErrRefused, ErrLintFindings, report.Errors)
	}
	return nil
}

// writeScriptText renders a script's report as text. A clean report of a
// script that holds no statement, such as one of comments alone or an empty
// file, says so, so a truncated file in a CI log never reads as checked.
func (c *LintCmd) writeScriptText(out io.Writer, src string, report lint.Report) error {
	empty := false
	if len(report.Findings) == 0 {
		stmts, err := statement.Split(src)
		if err != nil {
			return fmt.Errorf("count the script's statements: %w", err)
		}
		empty = len(stmts) == 0
	}
	return writeLintText(out, c.palette(out), sourceName(c.Path), report, empty)
}

// lintDesired checks a desired schema file offline with the file admission
// diff and migrate --desired share before they connect. A file that declares
// a second table or partitions, or holds a statement such a file may not
// hold, is refused with its verdict and exits 2. Any other rejection (a
// schema-qualified name, CREATE INDEX CONCURRENTLY, an index on another
// table, no CREATE TABLE, an invalid row-security rule, or invalid SQL) is an
// input error, as it is for diff: it exits 1 with the error and prints no
// verdict. An admitted file is clean: text prints the clean summary line and
// JSON prints the empty lint report. Its statements are declarations, not
// operations, so the script rules do not apply to them; how the file differs
// from a live table is diff's to report, because only diff reads the table,
// and so is a table shape refused when the server builds it: admission does
// not mean planning will succeed.
func (c *LintCmd) lintDesired(out io.Writer, src string) error {
	if _, err := statement.ParseDesiredFile(src); err != nil {
		return desiredFileRefusal(out, c.palette(out), c.JSON, false, err, "")
	}
	return c.writeDesiredClean(out, sourceName(c.Path))
}

// writeDesiredClean prints the result of a desired file the admission
// accepted: the clean summary line in text, the empty lint report in JSON.
func (c *LintCmd) writeDesiredClean(out io.Writer, name string) error {
	if !c.JSON {
		return writeLintText(out, c.palette(out), name, lint.EmptyReport(), false)
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	if err := enc.Encode(lint.EmptyReport()); err != nil {
		return fmt.Errorf("write lint report: %w", err)
	}
	return nil
}

// sourceName names a command's DDL source for text findings: the file
// path, or the conventional "<stdin>" when the script came from the pipe.
func sourceName(path string) string {
	if path == "" {
		return "<stdin>"
	}
	return path
}
