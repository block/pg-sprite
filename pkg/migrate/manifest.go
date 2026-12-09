package migrate

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// ErrManifestLine means a manifest line is not one a manifest holds: a
// manifest holds only blank lines, -- comments, and \i include lines.
var ErrManifestLine = errors.New("manifest line is not an include")

// ErrManifestEmpty means a manifest includes no file.
var ErrManifestEmpty = errors.New("manifest includes no file")

// ManifestLineError is a manifest line ReadManifest cannot take, with the
// reason it cannot.
type ManifestLineError struct {
	// Line is the line's number, counted from 1.
	Line int
	// Text is the line as the manifest wrote it.
	Text string
	// Reason says why the line cannot be taken.
	Reason string
}

func (e *ManifestLineError) Error() string {
	return fmt.Sprintf("manifest line %d (%s): %s", e.Line, e.Text, e.Reason)
}

// Unwrap reports ErrManifestLine.
func (e *ManifestLineError) Unwrap() error { return ErrManifestLine }

// ManifestEntry is one file a manifest includes.
type ManifestEntry struct {
	// Path is the file's path in the manifest's file system, resolved
	// against the manifest's directory.
	Path string
	// SQL is the file's contents.
	SQL string
}

// Manifest is the ordered list of desired files a manifest includes.
type Manifest struct {
	// Entries are the included files, in the order the manifest names
	// them.
	Entries []ManifestEntry
}

// ReadManifest reads the manifest name in fsys and every file it includes.
// A manifest is the psql form of a schema directory's load order: each line
// is blank, a -- comment, or \i (or \ir, \include, \include_relative)
// followed by a path, which is resolved against the manifest's own
// directory, as psql resolves \ir. An absolute path, a path that climbs out
// of the manifest's directory, a path with quotes or spaces, a file
// included twice, and any other line are refused with a
// [*ManifestLineError], so the run executes nothing; a file fsys cannot
// read is an error.
func ReadManifest(fsys fs.FS, name string) (Manifest, error) {
	raw, err := fs.ReadFile(fsys, name)
	if err != nil {
		return Manifest{}, fmt.Errorf("read manifest %s: %w", name, err)
	}
	dir := path.Dir(name)
	seen := map[string]int{}
	var m Manifest
	for i, line := range strings.Split(string(raw), "\n") {
		number := i + 1
		text := strings.TrimSpace(line)
		if text == "" || strings.HasPrefix(text, "--") {
			continue
		}
		include, err := manifestInclude(text)
		if err != nil {
			return Manifest{}, &ManifestLineError{Line: number, Text: text, Reason: err.Error()}
		}
		resolved := path.Join(dir, include)
		if first, twice := seen[resolved]; twice {
			return Manifest{}, &ManifestLineError{Line: number, Text: text,
				Reason: fmt.Sprintf("line %d already includes %s, and a file runs once", first, include)}
		}
		seen[resolved] = number
		body, err := fs.ReadFile(fsys, resolved)
		if err != nil {
			return Manifest{}, fmt.Errorf("read %s, which manifest %s includes on line %d: %w", resolved, name, number, err)
		}
		m.Entries = append(m.Entries, ManifestEntry{Path: resolved, SQL: string(body)})
	}
	if len(m.Entries) == 0 {
		return Manifest{}, fmt.Errorf("manifest %s: %w", name, ErrManifestEmpty)
	}
	return m, nil
}

// manifestInclude returns the path an include line names, or why the line
// is not an include this engine takes.
func manifestInclude(text string) (string, error) {
	fields := strings.Fields(text)
	switch {
	case !strings.HasPrefix(text, `\`):
		return "", errors.New("a manifest holds only blank lines, -- comments, and \\i include lines, so SQL belongs in an included file")
	case len(fields) != 2 || !isIncludeCommand(fields[0]):
		return "", errors.New("the only psql command a manifest holds is \\i (or \\ir, \\include, \\include_relative) followed by one path")
	}
	include := fields[1]
	switch {
	case strings.ContainsAny(include, `'"`):
		return "", errors.New("write the path without quotes")
	case strings.HasPrefix(include, "/"):
		return "", errors.New("an absolute path is not allowed: write the path relative to the manifest's directory")
	case !fs.ValidPath(include) || include == ".":
		return "", errors.New("the path must name a file inside the manifest's directory, with no . or .. elements")
	}
	return include, nil
}

// isIncludeCommand reports a psql command that includes a file.
func isIncludeCommand(command string) bool {
	switch command {
	case `\i`, `\ir`, `\include`, `\include_relative`:
		return true
	default:
		return false
	}
}

// ManifestRequest is a manifest run: every file the manifest includes
// converges onto Schema, in order.
type ManifestRequest struct {
	// Schema is the schema every file converges onto.
	Schema string
	// Manifest is the manifest [ReadManifest] read.
	Manifest Manifest
}

// ManifestFileResult is what happened to one included file.
type ManifestFileResult struct {
	// Path is the file's path, as [ManifestEntry.Path] names it.
	Path string `json:"path"`
	// Refusal is set when the file itself was refused before anything in
	// the manifest ran, as a desired file refused on its own is.
	Refusal *verdict.Verdict `json:"refusal,omitempty"`
	// Result is the file's desired-state run, set for every file that ran.
	Result *DesiredResult `json:"result,omitempty"`
}

// ManifestResult is a manifest run's outcome.
type ManifestResult struct {
	// Outcome is executed when every file converged, refused when a file
	// was refused, and failed when a file's run stopped on an operational
	// error. A refusal of a file itself comes before anything runs; a
	// refusal or failure of a file's run stops the manifest there, after
	// the files before it converged.
	Outcome verdict.Outcome `json:"outcome"`
	// Files are the files that were refused or ran, in manifest order. The
	// files after a refused or failed one are not listed: they did not run.
	Files []ManifestFileResult `json:"files"`
	// Detail is the human explanation of the outcome.
	Detail string `json:"detail"`
}

// manifestFile is an included file the parser admitted.
type manifestFile struct {
	path string
	file statement.DesiredFile
}

// RunManifest converges every file a manifest includes, in manifest order,
// on one pool. Every file is parsed first: a file the parser refuses, or
// two files that declare the same name, refuse the manifest before
// anything runs, so a manifest never stops partway on a file that could
// never have run. Each file then runs as [RunDesired],
// [RunDesiredWithRowSecurity], [RunDesiredEnumType], or [RunDesiredSequence]
// would run it on its own, with the same proofs and the same refusals,
// and the manifest stops at the first file whose run is refused or fails.
// A file that does not parse is an error.
func RunManifest(ctx context.Context, pool *pgxpool.Pool, req ManifestRequest, opts Options) (ManifestResult, error) {
	files, refused, err := parseManifest(req.Manifest)
	if err != nil {
		return ManifestResult{}, err
	}
	if refused != nil {
		return *refused, nil
	}
	logger := opts.logger()
	result := ManifestResult{Files: make([]ManifestFileResult, 0, len(files))}
	planned := 0
	for i, f := range files {
		run, err := runManifestFile(ctx, pool, req.Schema, f.file, opts)
		if run.Outcome != "" {
			result.Files = append(result.Files, ManifestFileResult{Path: f.path, Result: &run})
		}
		if err != nil {
			return result, fmt.Errorf("converge %s, file %d of %d in the manifest: %w", f.path, i+1, len(files), err)
		}
		logger.Debug("manifest file converged", "path", f.path, "outcome", run.Outcome, "statements", len(run.Plan.Statements))
		if run.Outcome != verdict.OutcomeExecuted {
			result.Outcome = run.Outcome
			result.Detail = fmt.Sprintf("%s was %s: %s; the %s before it converged, and the %s after it did not run",
				f.path, run.Outcome, run.Detail, countFiles(i), countFiles(len(files)-i-1))
			return result, nil
		}
		planned += len(run.Plan.Statements)
	}
	result.Outcome = verdict.OutcomeExecuted
	result.Detail = fmt.Sprintf("every one of the %s converged, running %d planned statements", countFiles(len(files)), planned)
	return result, nil
}

// parseManifest parses every included file. A refused file, or two files
// declaring one name, returns the manifest's refusal; a file the parser
// cannot read returns an error.
func parseManifest(m Manifest) ([]manifestFile, *ManifestResult, error) {
	if len(m.Entries) == 0 {
		return nil, nil, ErrManifestEmpty
	}
	files := make([]manifestFile, 0, len(m.Entries))
	declaredBy := map[string]string{}
	for _, e := range m.Entries {
		file, err := statement.ParseDesiredFile(e.SQL)
		if err != nil {
			v, ok := DesiredFileRefusal(err, "")
			if !ok {
				return nil, nil, fmt.Errorf("parse %s: %w", e.Path, err)
			}
			return nil, manifestRefusal(e.Path, v), nil
		}
		name := declaredName(file)
		if other, taken := declaredBy[name]; taken {
			v := refusedVerdict(file.Statements()[0], verdict.ByDesign(verdict.ReasonUnsupportedStatement),
				fmt.Sprintf("%s and %s both declare %s, and a name belongs to one file; nothing was planned or executed", other, e.Path, name))
			return nil, manifestRefusal(e.Path, v), nil
		}
		declaredBy[name] = e.Path
		files = append(files, manifestFile{path: e.Path, file: file})
	}
	return files, nil, nil
}

// manifestRefusal is the manifest's refusal of one file before anything
// ran.
func manifestRefusal(path string, v verdict.Verdict) *ManifestResult {
	return &ManifestResult{
		Outcome: verdict.OutcomeRefused,
		Files:   []ManifestFileResult{{Path: path, Refusal: &v}},
		Detail:  path + " is refused, so no file in the manifest ran",
	}
}

// declaredName is the name a desired file declares. Tables, sequences, and
// enum types share one namespace in a schema, since a table and a
// sequence each have a row type of their own name.
func declaredName(file statement.DesiredFile) string {
	if t := file.Table(); t != "" {
		return t
	}
	if e, ok := file.EnumType(); ok {
		return e.Name()
	}
	if s, ok := file.Sequence(); ok {
		return s.Name()
	}
	return ""
}

// runManifestFile runs one file through the desired-state door its
// statements select.
func runManifestFile(ctx context.Context, pool *pgxpool.Pool, schema string, file statement.DesiredFile, opts Options) (DesiredResult, error) {
	if enumType, ok := file.EnumType(); ok {
		return RunDesiredEnumType(ctx, pool, EnumTypeRequest{Schema: schema, Desired: enumType}, opts)
	}
	if sequence, ok := file.Sequence(); ok {
		return RunDesiredSequence(ctx, pool, SequenceRequest{Schema: schema, Desired: sequence}, opts)
	}
	if rowSecurity, ok := file.RowSecurity(); ok {
		return RunDesiredWithRowSecurity(ctx, pool, RowSecurityRequest{Schema: schema, Desired: rowSecurity}, opts)
	}
	desired, ok := file.Schema()
	if !ok {
		return DesiredResult{}, errors.New("the desired file admitted no planner input")
	}
	return RunDesired(ctx, pool, DesiredRequest{Schema: schema, Desired: desired}, opts)
}

// countFiles is n files, in words.
func countFiles(n int) string {
	if n == 1 {
		return "1 file"
	}
	return fmt.Sprintf("%d files", n)
}
