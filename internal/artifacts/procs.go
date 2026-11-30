package artifacts

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// ProcessCwds returns the working directory of every process this user can
// see. Unlike the dashboard's process pane it filters nothing: a cargo
// build, a shell or an editor in a worktree all keep its build output.
func ProcessCwds(ctx context.Context) ([]string, error) {
	if runtime.GOOS == "linux" {
		return procCwds()
	}
	out, err := exec.CommandContext(ctx, "lsof", "-a", "-d", "cwd", "-Fn", "-w").Output()
	// lsof exits 1 when it could not inspect some processes (other users',
	// say) but still prints the rest. Only no output at all is a failure.
	var exit *exec.ExitError
	if err != nil && !(errors.As(err, &exit) && len(out) > 0) {
		return nil, fmt.Errorf("lsof: %w", err)
	}
	var cwds []string
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(line, "n/") {
			cwds = append(cwds, line[1:])
		}
	}
	if len(cwds) == 0 {
		return nil, errors.New("lsof reported no working directories")
	}
	return cwds, nil
}

func procCwds() ([]string, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var cwds []string
	for _, e := range entries {
		if e.Name()[0] < '0' || e.Name()[0] > '9' {
			continue
		}
		if c, err := os.Readlink(filepath.Join("/proc", e.Name(), "cwd")); err == nil {
			cwds = append(cwds, c)
		}
	}
	if len(cwds) == 0 {
		return nil, errors.New("no readable /proc/*/cwd")
	}
	return cwds, nil
}
