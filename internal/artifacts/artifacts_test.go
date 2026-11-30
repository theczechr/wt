package artifacts_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/theczechr/ephemera/internal/artifacts"
	"github.com/theczechr/ephemera/internal/config"
	"github.com/theczechr/ephemera/internal/gittest"
)

var names = config.DefaultArtifacts

func mkdir(t *testing.T, parts ...string) string {
	t.Helper()
	p := filepath.Join(parts...)
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p, "blob"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// setup makes a repo whose .gitignore ignores node_modules and target, and
// a linked worktree of it.
func setup(t *testing.T) (*gittest.Repo, string) {
	t.Helper()
	t.Setenv("WT_STATE_DIR", t.TempDir())
	t.Setenv("T3CODE_HOME", t.TempDir())
	r := gittest.New(t)
	r.WriteCommit(t, r.Primary, ".gitignore", "node_modules/\ntarget/\n")
	wt := filepath.Join(filepath.Dir(r.Primary), "wt-feature")
	r.Git(t, r.Primary, "worktree", "add", "-q", "-b", "feature", wt)
	return r, wt
}

func noProcs(context.Context) ([]string, error) { return nil, nil }

func opts(now time.Time) artifacts.Options {
	return artifacts.Options{Idle: 48 * time.Hour, Names: names, Now: now, Cwds: noProcs, T3Dir: "/nonexistent-t3"}
}

func exists(p string) bool { _, err := os.Lstat(p); return err == nil }

func TestFindOnlyIgnoredUntrackedDirectories(t *testing.T) {
	r, wt := setup(t)
	nm := mkdir(t, wt, "node_modules")
	nested := mkdir(t, wt, "apps", "web", "node_modules")
	// "target" here is not ignored: apps/target is matched by "target/"... so
	// use a name the .gitignore does not cover.
	notIgnored := mkdir(t, wt, ".next")
	// A force-added file inside an ignored directory is somebody's source.
	mkdir(t, wt, "vendor", "target")
	r.Git(t, wt, "add", "-f", "vendor/target/blob")
	r.Git(t, wt, "commit", "-qm", "vendor")
	// A symlinked node_modules points somewhere else entirely.
	if err := os.Symlink(nm, filepath.Join(wt, "apps", "node_modules")); err != nil {
		t.Fatal(err)
	}
	// A nested repository has its own ignore rules.
	inner := mkdir(t, wt, "inner")
	r.Git(t, inner, "init", "-q")
	mkdir(t, inner, "node_modules")

	got, err := artifacts.Find(context.Background(), wt, names)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{nm: true, nested: true}
	if len(got) != len(want) {
		t.Fatalf("Find = %v, want exactly %v (not %s)", got, want, notIgnored)
	}
	for _, g := range got {
		if !want[g] {
			t.Errorf("Find returned %s, which must be left alone", g)
		}
	}
}

func TestSweepCleansIdleWorktreeOnly(t *testing.T) {
	r, wt := setup(t)
	target := mkdir(t, wt, "target")
	primaryNM := mkdir(t, r.Primary, "node_modules")
	cfg := config.Config{}
	primaries := map[string]string{"demo": r.Primary}

	ds, err := artifacts.Sweep(context.Background(), cfg, primaries, opts(time.Now()))
	if err != nil {
		t.Fatal(err)
	}
	if !exists(target) || len(ds) != 1 || ds[0].Clean {
		t.Fatalf("a worktree used just now must keep its build output: %+v", ds)
	}

	ds, err = artifacts.Sweep(context.Background(), cfg, primaries, opts(time.Now().Add(72*time.Hour)))
	if err != nil {
		t.Fatal(err)
	}
	if exists(target) {
		t.Fatalf("idle worktree's target/ should be gone: %+v", ds)
	}
	if !exists(primaryNM) {
		t.Fatal("the primary checkout must never be cleaned")
	}
	entries, _ := os.ReadDir(wt)
	for _, e := range entries {
		if strings.Contains(e.Name(), "wt-deleting") {
			t.Errorf("leftover %s", e.Name())
		}
	}
	if !exists(filepath.Join(wt, "README")) {
		t.Fatal("tracked files must survive")
	}
}

func TestSweepDryRunDeletesNothing(t *testing.T) {
	r, wt := setup(t)
	target := mkdir(t, wt, "target")
	o := opts(time.Now().Add(72 * time.Hour))
	o.DryRun = true
	ds, err := artifacts.Sweep(context.Background(), config.Config{}, map[string]string{"demo": r.Primary}, o)
	if err != nil {
		t.Fatal(err)
	}
	if !exists(target) || len(ds) != 1 || !ds[0].Clean {
		t.Fatalf("dry run must report clean but delete nothing: %+v", ds)
	}
}

func TestSweepKeepsWorktreeWithProcess(t *testing.T) {
	r, wt := setup(t)
	target := mkdir(t, wt, "target")
	o := opts(time.Now().Add(72 * time.Hour))
	o.Cwds = func(context.Context) ([]string, error) { return []string{filepath.Join(wt, "src")}, nil }
	ds, err := artifacts.Sweep(context.Background(), config.Config{}, map[string]string{"demo": r.Primary}, o)
	if err != nil {
		t.Fatal(err)
	}
	if !exists(target) || ds[0].Clean {
		t.Fatalf("a process inside the worktree must block cleaning: %+v", ds)
	}
}

func TestSweepAbortsWhenProcessesUnreadable(t *testing.T) {
	r, wt := setup(t)
	target := mkdir(t, wt, "target")
	o := opts(time.Now().Add(72 * time.Hour))
	o.Cwds = func(context.Context) ([]string, error) { return nil, errors.New("lsof broke") }
	if _, err := artifacts.Sweep(context.Background(), config.Config{}, map[string]string{"demo": r.Primary}, o); err == nil {
		t.Fatal("an unreadable process list must abort the sweep")
	}
	if !exists(target) {
		t.Fatal("nothing may be deleted when processes cannot be read")
	}
}

func TestUncommittedEditCountsAsActivity(t *testing.T) {
	r, wt := setup(t)
	mkdir(t, wt, "target")
	edit := filepath.Join(wt, "README")
	if err := os.WriteFile(edit, []byte("wip\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(72 * time.Hour)
	if err := os.Chtimes(edit, future, future); err != nil {
		t.Fatal(err)
	}
	ds, err := artifacts.Sweep(context.Background(), config.Config{}, map[string]string{"demo": r.Primary}, opts(future.Add(time.Hour)))
	if err != nil {
		t.Fatal(err)
	}
	if ds[0].Clean {
		t.Fatalf("a freshly edited file means the worktree is in use: %+v", ds)
	}
}

func TestSweepFindsT3WorktreesOfUnconfiguredRepos(t *testing.T) {
	r, _ := setup(t)
	t3 := t.TempDir()
	wt := filepath.Join(t3, "other", "t3-abc")
	r.Git(t, r.Primary, "worktree", "add", "-q", "-b", "t3/x", wt)
	target := mkdir(t, wt, "target")
	o := opts(time.Now().Add(72 * time.Hour))
	o.T3Dir = t3
	if _, err := artifacts.Sweep(context.Background(), config.Config{}, map[string]string{}, o); err != nil {
		t.Fatal(err)
	}
	if exists(target) {
		t.Fatal("an idle T3 worktree's build output should be cleaned even when its repo is not configured")
	}
}

func TestEmptyNamesDisablesSweep(t *testing.T) {
	r, wt := setup(t)
	target := mkdir(t, wt, "target")
	o := opts(time.Now().Add(72 * time.Hour))
	o.Names = nil
	ds, err := artifacts.Sweep(context.Background(), config.Config{}, map[string]string{"demo": r.Primary}, o)
	if err != nil || ds != nil || !exists(target) {
		t.Fatalf("empty artifacts list must turn the sweep off: %+v %v", ds, err)
	}
}
