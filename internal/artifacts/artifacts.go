// Package artifacts deletes regenerable build output -- target/,
// node_modules/, .next/ -- from worktrees nobody has used for a while.
//
// A worktree's source is a few megabytes; its build output is routinely tens
// of gigabytes (a Rust target/ directory is 30-50 GB), and agents create
// worktrees far faster than anyone removes them. Removing the worktree itself
// is the ephemeral reaper's job and needs every safety check it has. This
// sweep never removes a worktree: it deletes only directories that git
// reports ignored, that contain no tracked file, and that the build tool
// recreates on the next run. The worst case of a wrong decision is a
// rebuild.
package artifacts

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/theczechr/ephemera/internal/config"
	"github.com/theczechr/ephemera/internal/discover"
	"github.com/theczechr/ephemera/internal/ephemeral"
	"github.com/theczechr/ephemera/internal/model"
)

// lockName serialises artifact sweeps. It is separate from the ephemeral
// sweep's lock so the two can run back to back in one `wt reap --all`.
const lockName = "artifacts.lock"

// maxDepth bounds how deep below a worktree root a build directory is
// looked for: apps/web/node_modules is depth 3. Deeper matches are almost
// always inside a dependency tree that the shallower match already covers.
const maxDepth = 3

// ErrBusy means another artifact sweep holds the lock.
var ErrBusy = errors.New("another artifact sweep is already running")

// Decision is the verdict for one worktree.
type Decision struct {
	Path   string   `json:"path"`
	Repo   string   `json:"repo"`
	Dirs   []string `json:"dirs,omitempty"`
	Clean  bool     `json:"clean"`
	Reason string   `json:"reason"`
}

// Options tunes a sweep.
type Options struct {
	DryRun bool
	// Idle is how long a worktree must be unused before its build output
	// goes.
	Idle  time.Duration
	Names []string
	Now   time.Time
	// Cwds returns the working directory of every running process. A nil
	// Cwds uses ProcessCwds. A failure aborts the sweep: a process list
	// that cannot be read is never taken to mean "nothing is running".
	Cwds func(context.Context) ([]string, error)
	// T3Dir is scanned for worktrees of repos absent from the config.
	// Empty means model.T3WorktreesDir().
	T3Dir string
}

// Target is one worktree the sweep considers.
type Target struct {
	Path string
	Repo string
}

// Sweep deletes the build output of every idle, process-free, non-primary
// worktree of every configured repo, plus every T3 Code worktree.
func Sweep(ctx context.Context, cfg config.Config, primaries map[string]string, opts Options) ([]Decision, error) {
	if len(opts.Names) == 0 {
		return nil, nil
	}
	release, ok, err := ephemeral.TryLock(lockName)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrBusy
	}
	defer release()

	if opts.Now.IsZero() {
		opts.Now = time.Now()
	}
	if opts.Cwds == nil {
		opts.Cwds = ProcessCwds
	}
	cwds, err := snapshot(ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("reading process working directories: %w", err)
	}

	var out []Decision
	for _, t := range Targets(ctx, primaries, opts.T3Dir) {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		d := Decide(ctx, t, cwds, opts)
		if d.Clean && !opts.DryRun {
			d = clean(ctx, t, d, opts)
		}
		out = append(out, d)
	}
	return out, nil
}

// Targets lists every non-primary worktree of the configured repos, plus
// every worktree under the T3 Code worktrees directory, deduplicated.
func Targets(ctx context.Context, primaries map[string]string, t3Dir string) []Target {
	seen := map[string]bool{}
	primarySet := map[string]bool{}
	for _, p := range primaries {
		primarySet[real(p)] = true
	}
	var out []Target
	add := func(path, repo string) {
		r := real(path)
		if seen[r] || primarySet[r] {
			return
		}
		seen[r] = true
		out = append(out, Target{Path: path, Repo: repo})
	}

	names := make([]string, 0, len(primaries))
	for n := range primaries {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		ws, err := discover.Worktrees(ctx, primaries[name], name)
		if err != nil {
			continue
		}
		for _, w := range ws {
			if w.Kind == model.KindPrimary {
				continue
			}
			if _, err := os.Stat(w.Path); err != nil {
				continue // registered but gone: prunable, nothing to clean
			}
			add(w.Path, name)
		}
	}

	if t3Dir == "" {
		t3Dir = model.T3WorktreesDir()
	}
	if t3Dir != "" {
		// T3 keeps <repo>/<worktree>, but a worktree placed directly at
		// <name> exists too; a directory counts only if it is a worktree's
		// own top level.
		for _, path := range t3Candidates(t3Dir) {
			if top, err := toplevel(ctx, path); err == nil && real(top) == real(path) {
				repo := filepath.Base(filepath.Dir(path))
				if filepath.Dir(path) == t3Dir {
					repo = filepath.Base(path)
				}
				add(path, repo)
			}
		}
	}
	return out
}

func t3Candidates(dir string) []string {
	var out []string
	top, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	for _, e := range top {
		if !e.IsDir() {
			continue
		}
		p := filepath.Join(dir, e.Name())
		out = append(out, p)
		sub, err := os.ReadDir(p)
		if err != nil {
			continue
		}
		for _, s := range sub {
			if s.IsDir() {
				out = append(out, filepath.Join(p, s.Name()))
			}
		}
	}
	return out
}

// Decide works out whether t's build output may be deleted, without
// deleting anything.
func Decide(ctx context.Context, t Target, cwds []string, opts Options) Decision {
	d := Decision{Path: t.Path, Repo: t.Repo}
	if p, ok := busy(t.Path, cwds); ok {
		d.Reason = "a process is running in " + p
		return d
	}
	dirs, err := Find(ctx, t.Path, opts.Names)
	if err != nil {
		d.Reason = "cannot list build output: " + err.Error()
		return d
	}
	if len(dirs) == 0 {
		d.Reason = "no build output"
		return d
	}
	d.Dirs = dirs
	last, err := LastActivity(ctx, t.Path, dirs)
	if err != nil {
		d.Reason = "cannot tell when it was last used: " + err.Error()
		return d
	}
	idle := opts.Now.Sub(last)
	if idle < opts.Idle {
		d.Reason = fmt.Sprintf("used %s ago; build output goes after %s idle", days(idle), days(opts.Idle))
		return d
	}
	d.Clean = true
	d.Reason = fmt.Sprintf("idle %s", days(idle))
	return d
}

// clean deletes d.Dirs, re-checking for a process first: the snapshot the
// decision used may be minutes old by the time a big fleet is walked.
func clean(ctx context.Context, t Target, d Decision, opts Options) Decision {
	cwds, err := snapshot(ctx, opts)
	if err != nil {
		d.Clean = false
		d.Reason = "kept: process list unreadable: " + err.Error()
		return d
	}
	if p, ok := busy(t.Path, cwds); ok {
		d.Clean = false
		d.Reason = "kept: a process started in " + p
		return d
	}
	var removed []string
	var errs []string
	for _, dir := range d.Dirs {
		if err := remove(dir); err != nil {
			errs = append(errs, err.Error())
			continue
		}
		removed = append(removed, dir)
	}
	rels := make([]string, len(removed))
	for i, r := range removed {
		rels[i], _ = filepath.Rel(t.Path, r)
	}
	d.Dirs = removed
	if len(errs) > 0 {
		d.Reason += "; failed: " + strings.Join(errs, "; ")
	}
	if len(removed) == 0 {
		d.Clean = false
	} else {
		ephemeral.LogLine(t.Path, "cleaned", d.Reason+": deleted "+strings.Join(rels, ", "))
	}
	return d
}

// remove renames dir aside before deleting it, so a build that starts
// mid-delete finds the directory missing -- which it handles -- rather
// than half-deleted.
func remove(dir string) error {
	aside := fmt.Sprintf("%s.wt-deleting-%d", dir, time.Now().UnixNano())
	if err := os.Rename(dir, aside); err != nil {
		return fmt.Errorf("%s: %w", dir, err)
	}
	if err := os.RemoveAll(aside); err != nil {
		return fmt.Errorf("%s: %w", dir, err)
	}
	return nil
}

// Find returns the directories under root named in names that git reports
// as ignored and that hold no tracked file. Symlinks, .git, nested
// repositories and submodules are never entered.
func Find(ctx context.Context, root string, names []string) ([]string, error) {
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	var found []string
	err := filepath.WalkDir(root, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			if path == root {
				return err
			}
			return fs.SkipDir
		}
		if path == root {
			return nil
		}
		if !e.IsDir() || e.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		name := e.Name()
		if name == ".git" || strings.Contains(name, ".wt-deleting-") {
			return fs.SkipDir
		}
		// A nested repository or submodule has its own .git; its ignore
		// rules are not this worktree's.
		if _, err := os.Lstat(filepath.Join(path, ".git")); err == nil {
			return fs.SkipDir
		}
		if want[name] {
			found = append(found, path)
			return fs.SkipDir
		}
		rel, _ := filepath.Rel(root, path)
		if strings.Count(rel, string(filepath.Separator))+1 >= maxDepth {
			return fs.SkipDir
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return nil, nil
	}
	ignored, err := ignoredPaths(ctx, root, found)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, p := range found {
		if !ignored[p] {
			continue
		}
		tracked, err := hasTracked(ctx, root, p)
		if err != nil {
			return nil, err
		}
		if !tracked {
			out = append(out, p)
		}
	}
	return out, nil
}

func ignoredPaths(ctx context.Context, root string, paths []string) (map[string]bool, error) {
	var in bytes.Buffer
	for _, p := range paths {
		rel, _ := filepath.Rel(root, p)
		in.WriteString(rel)
		in.WriteByte(0)
	}
	cmd := exec.CommandContext(ctx, "git", "--no-optional-locks", "-C", root, "check-ignore", "-z", "--stdin")
	cmd.Stdin = &in
	out, err := cmd.Output()
	var exit *exec.ExitError
	if err != nil && !(errors.As(err, &exit) && exit.ExitCode() == 1) {
		return nil, fmt.Errorf("git check-ignore: %w", err)
	}
	res := map[string]bool{}
	for _, rel := range strings.Split(string(out), "\x00") {
		if rel != "" {
			res[filepath.Join(root, rel)] = true
		}
	}
	return res, nil
}

// hasTracked reports whether git tracks any file under dir: a force-added
// file inside an ignored directory is still somebody's source.
func hasTracked(ctx context.Context, root, dir string) (bool, error) {
	rel, _ := filepath.Rel(root, dir)
	out, err := exec.CommandContext(ctx, "git", "--no-optional-locks", "-C", root,
		"ls-files", "-z", "--", rel).Output()
	if err != nil {
		return false, fmt.Errorf("git ls-files: %w", err)
	}
	return len(out) > 0, nil
}

// LastActivity is the most recent sign that anyone used the worktree: the
// newest HEAD reflog entry (a commit, checkout or reset), the newest
// modification among its uncommitted changes, and the newest change to a
// build directory or its direct children (cargo rewrites
// target/.rustc_info.json on every run; npm rewrites
// node_modules/.package-lock.json).
//
// It deliberately ignores the mtime of the index and of the reflog file:
// `git status` -- which every dashboard refresh runs -- rewrites the index,
// and the reflog file is touched by maintenance that adds no entry, so both
// make a long-abandoned worktree look fresh.
func LastActivity(ctx context.Context, root string, dirs []string) (time.Time, error) {
	var last time.Time
	bump := func(t time.Time) {
		if t.After(last) {
			last = t
		}
	}

	logPath, err := gitPath(ctx, root, "logs/HEAD")
	if err != nil {
		return time.Time{}, err
	}
	if t, ok := lastReflogTime(logPath); ok {
		bump(t)
	} else if headPath, err := gitPath(ctx, root, "HEAD"); err == nil {
		if fi, err := os.Stat(headPath); err == nil {
			bump(fi.ModTime())
		}
	}

	changed, err := exec.CommandContext(ctx, "git", "--no-optional-locks", "-C", root,
		"status", "--porcelain", "-z", "--untracked-files=normal").Output()
	if err != nil {
		return time.Time{}, fmt.Errorf("git status: %w", err)
	}
	for _, entry := range strings.Split(string(changed), "\x00") {
		if len(entry) < 4 {
			continue
		}
		if fi, err := os.Lstat(filepath.Join(root, entry[3:])); err == nil {
			bump(fi.ModTime())
		}
	}

	for _, d := range dirs {
		if fi, err := os.Lstat(d); err == nil {
			bump(fi.ModTime())
		}
		entries, err := os.ReadDir(d)
		if err != nil {
			continue
		}
		for i, e := range entries {
			if i >= 512 {
				break
			}
			if fi, err := e.Info(); err == nil {
				bump(fi.ModTime())
			}
		}
	}
	if last.IsZero() {
		return time.Time{}, errors.New("no reflog, HEAD or build directory timestamp")
	}
	return last, nil
}

// lastReflogTime parses the timestamp of the last reflog entry:
// "<old> <new> <name> <email> <unix-time> <tz>\t<message>".
func lastReflogTime(path string) (time.Time, bool) {
	body, err := os.ReadFile(path)
	if err != nil {
		return time.Time{}, false
	}
	lines := strings.Split(strings.TrimRight(string(body), "\n"), "\n")
	head, _, _ := strings.Cut(lines[len(lines)-1], "\t")
	f := strings.Fields(head)
	if len(f) < 2 {
		return time.Time{}, false
	}
	sec, err := strconv.ParseInt(f[len(f)-2], 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	return time.Unix(sec, 0), true
}

func gitPath(ctx context.Context, root, name string) (string, error) {
	out, err := exec.CommandContext(ctx, "git", "--no-optional-locks", "-C", root,
		"rev-parse", "--path-format=absolute", "--git-path", name).Output()
	if err != nil {
		return "", fmt.Errorf("git rev-parse --git-path: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

func toplevel(ctx context.Context, dir string) (string, error) {
	out, err := exec.CommandContext(ctx, "git", "--no-optional-locks", "-C", dir,
		"rev-parse", "--show-toplevel").Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// snapshot reads process working directories and resolves symlinks in each
// (/var -> /private/var on macOS), so busy compares like with like.
func snapshot(ctx context.Context, opts Options) ([]string, error) {
	cwds, err := opts.Cwds(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(cwds))
	for _, c := range cwds {
		out = append(out, real(c))
	}
	return out, nil
}

// busy reports the first process working directory inside root.
func busy(root string, cwds []string) (string, bool) {
	r := real(root)
	for _, c := range cwds {
		if c == root || c == r || strings.HasPrefix(c, root+"/") || strings.HasPrefix(c, r+"/") {
			return c, true
		}
	}
	return "", false
}

// real resolves symlinks in p. For a path that no longer exists it
// resolves the nearest existing parent, so /var/x/gone still becomes
// /private/var/x/gone on macOS.
func real(p string) string {
	p = filepath.Clean(p)
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	parent := filepath.Dir(p)
	if parent == p {
		return p
	}
	return filepath.Join(real(parent), filepath.Base(p))
}

func days(d time.Duration) string {
	return strconv.FormatFloat(d.Hours()/24, 'f', 1, 64) + "d"
}
