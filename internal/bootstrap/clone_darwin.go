package bootstrap

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// cloneTree clones a whole directory tree with one clonefile(2) call. APFS
// shares every block; other volumes fail with ENOTSUP or EXDEV.
func cloneTree(src, dst string) error {
	if err := unix.Clonefile(src, dst, unix.CLONE_NOFOLLOW); err != nil {
		return fmt.Errorf("clonefile (needs APFS, same volume): %w", err)
	}
	return nil
}
