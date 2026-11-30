package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/theczechr/ephemera/internal/artifacts"
	"github.com/theczechr/ephemera/internal/config"
	"github.com/theczechr/ephemera/internal/resolve"
)

const cleanUsage = "usage: wt clean [--dry-run] [--json] [--quiet]"

// runClean implements `wt clean`: delete the build output of idle
// worktrees. `wt reap --all` runs the same sweep after reaping.
func runClean(cfg config.Config, args []string, stdout, stderr io.Writer) int {
	var dryRun, asJSON, quiet bool
	for _, a := range args {
		switch a {
		case "--dry-run":
			dryRun = true
		case "--json":
			asJSON = true
		case "--quiet":
			quiet = true
		default:
			fmt.Fprintln(stderr, cleanUsage)
			return 2
		}
	}
	ds, err := sweepArtifacts(cfg, dryRun)
	if err != nil {
		if errors.Is(err, artifacts.ErrBusy) {
			if !quiet {
				fmt.Fprintln(stderr, "wt: clean: another artifact sweep is already running; skipped")
			}
			return 0
		}
		fmt.Fprintln(stderr, "wt: clean:", err)
		return 1
	}
	if asJSON {
		if ds == nil {
			ds = []artifacts.Decision{}
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(ds); err != nil {
			fmt.Fprintln(stderr, "wt: clean:", err)
			return 1
		}
		return 0
	}
	if !quiet {
		printArtifactDecisions(stdout, ds, dryRun, true)
	}
	return 0
}

func sweepArtifacts(cfg config.Config, dryRun bool) ([]artifacts.Decision, error) {
	ctx, cancel := context.WithTimeout(context.Background(), sweepTimeout)
	defer cancel()
	return artifacts.Sweep(ctx, cfg, resolve.Primaries(cfg), artifacts.Options{
		DryRun: dryRun,
		Idle:   time.Duration(cfg.EffectiveArtifactIdleDays()) * 24 * time.Hour,
		Names:  cfg.EffectiveArtifacts(),
	})
}

// printArtifactDecisions prints one line per worktree whose build output
// was (or, in a dry run, would be) deleted; with all, also the kept ones
// that have build output, and why they were kept.
func printArtifactDecisions(w io.Writer, ds []artifacts.Decision, dryRun, all bool) {
	for _, d := range ds {
		if !d.Clean && (!all || len(d.Dirs) == 0) {
			continue
		}
		verb := "kept"
		switch {
		case d.Clean && dryRun:
			verb = "clean"
		case d.Clean:
			verb = "cleaned"
		case dryRun:
			verb = "keep"
		}
		rels := make([]string, len(d.Dirs))
		for i, dir := range d.Dirs {
			rels[i], _ = filepath.Rel(d.Path, dir)
		}
		fmt.Fprintf(w, "%-7s %s  [%s]  %s\n", verb, d.Path, strings.Join(rels, ", "), d.Reason)
	}
}
