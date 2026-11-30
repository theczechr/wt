package bootstrap

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/theczechr/ephemera/internal/config"
)

// CloneDirs gives the target worktree a copy-on-write clone of each
// directory in r.Clone that exists in the primary checkout -- typically
// node_modules or target. The clone shares disk blocks with the primary
// until either side rewrites a file, so a fresh worktree starts with warm
// dependencies and build output at almost no disk cost.
//
// It never falls back to a real copy: a filesystem that cannot clone would
// turn a 30 GB target/ into 30 GB more, which is the opposite of the point.
// An existing destination is left alone, so re-running bootstrap is safe.
func CloneDirs(primary, target string, r config.Repo) []error {
	if len(r.Clone) == 0 || samePath(primary, target) {
		return nil
	}
	var errs []error
	for _, name := range r.Clone {
		src := filepath.Join(primary, name)
		dst := filepath.Join(target, name)
		if !contained(target, dst) || !contained(primary, src) {
			errs = append(errs, fmt.Errorf("clone %s: entry escapes its worktree root, refusing", name))
			continue
		}
		fi, err := os.Lstat(src)
		if err != nil || !fi.IsDir() {
			continue // nothing to clone yet
		}
		if _, err := os.Lstat(dst); err == nil {
			continue
		} else if !os.IsNotExist(err) {
			errs = append(errs, fmt.Errorf("clone %s: %w", name, err))
			continue
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			errs = append(errs, fmt.Errorf("clone %s: %w", name, err))
			continue
		}
		// Clone beside the destination and rename into place, so an
		// interrupted clone never leaves a half-populated directory under
		// the real name.
		tmp := fmt.Sprintf("%s.wt-cloning-%d", dst, time.Now().UnixNano())
		if err := cloneTree(src, tmp); err != nil {
			_ = os.RemoveAll(tmp)
			errs = append(errs, fmt.Errorf("clone %s: %w", name, err))
			continue
		}
		if err := os.Rename(tmp, dst); err != nil {
			_ = os.RemoveAll(tmp)
			errs = append(errs, fmt.Errorf("clone %s: %w", name, err))
		}
	}
	return errs
}
