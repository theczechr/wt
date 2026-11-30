//go:build !darwin

package bootstrap

import (
	"fmt"
	"os/exec"
)

// cloneTree reflinks a directory tree with GNU cp. --reflink=always makes cp
// fail rather than copy on a filesystem without reflinks (ext4, tmpfs).
func cloneTree(src, dst string) error {
	if out, err := exec.Command("cp", "-a", "--reflink=always", src, dst).CombinedOutput(); err != nil {
		return fmt.Errorf("cp --reflink=always (needs btrfs or XFS): %w: %s", err, out)
	}
	return nil
}
