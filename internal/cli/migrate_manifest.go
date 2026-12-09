package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/verdict"
)

// validateManifestInput refuses the flags a manifest run does not take. A
// manifest's later files plan against what the earlier ones created, so a
// dry run could not preview past the first file, and the acknowledgements
// and plan pins each name one file's table or plan.
func (c *MigrateCmd) validateManifestInput() error {
	refused := []struct {
		flag string
		set  bool
	}{
		{"--dry-run", c.DryRun},
		{"--expect-fingerprint", c.ExpectFingerprint != ""},
		{"--allow-destructive", c.AllowDestructive != ""},
		{"--accept-blocking", c.AcceptBlocking != ""},
		{"--force", c.Force != ""},
		{"--restart", c.Restart != ""},
		{"--block-writes", c.BlockWrites != ""},
		{"--accept-default-write-window", c.AcceptDefaultWriteWindow != ""},
		{"--extension-schema", len(c.ExtensionSchema) > 0},
		{"--foreign-key-schema", len(c.ForeignKeySchema) > 0},
		{"--progress always", c.Progress == "always"},
	}
	for _, r := range refused {
		if r.set {
			return fmt.Errorf("%s cannot be combined with --manifest: run the file it applies to with --desired instead", r.flag)
		}
	}
	return nil
}

// runManifest converges every file the manifest includes, in order, on one
// pool, and prints each file's result and the manifest's outcome.
func (c *MigrateCmd) runManifest(ctx context.Context, out io.Writer) error {
	manifest, err := migrate.ReadManifest(os.DirFS(filepath.Dir(c.Manifest)), filepath.Base(c.Manifest))
	if lineErr, isLine := errors.AsType[*migrate.ManifestLineError](err); isLine {
		return fmt.Errorf("%s: %w", c.Manifest, lineErr)
	}
	if err != nil {
		return err
	}
	pool, err := dbconn.NewPool(ctx, c.Config())
	if err != nil {
		return err
	}
	defer pool.Close()
	result, runErr := migrate.RunManifest(ctx, pool, migrate.ManifestRequest{Schema: c.Schema, Manifest: manifest}, c.desiredOptions(c.diag()))
	if result.Outcome == "" && len(result.Files) == 0 {
		return runErr
	}
	if err := c.writeManifestResult(out, result); err != nil {
		return err
	}
	if runErr != nil {
		return runErr
	}
	if result.Outcome == verdict.OutcomeRefused {
		return verdict.ErrRefused
	}
	return nil
}

func (c *MigrateCmd) writeManifestResult(out io.Writer, result migrate.ManifestResult) error {
	if c.JSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(result); err != nil {
			return fmt.Errorf("write manifest result: %w", err)
		}
		return nil
	}
	pal := c.palette(out)
	for _, f := range result.Files {
		if _, err := fmt.Fprintln(out, pal.bold(f.Path)); err != nil {
			return fmt.Errorf("write manifest result: %w", err)
		}
		if f.Refusal != nil {
			if err := writeVerdictText(out, pal, *f.Refusal); err != nil {
				return err
			}
			continue
		}
		if f.Result != nil {
			if err := c.writeDesiredResult(out, *f.Result); err != nil {
				return err
			}
		}
	}
	if _, err := fmt.Fprintf(out, "manifest %s: %s\n", result.Outcome, result.Detail); err != nil {
		return fmt.Errorf("write manifest result: %w", err)
	}
	return nil
}
