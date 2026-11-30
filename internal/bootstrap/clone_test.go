package bootstrap

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/theczechr/ephemera/internal/config"
)

func TestCloneDirs(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("reflink support varies by filesystem; clonefile is exercised on darwin")
	}
	base := t.TempDir()
	primary, target := filepath.Join(base, "p"), filepath.Join(base, "t")
	if err := os.MkdirAll(filepath.Join(primary, "node_modules", "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(primary, "node_modules", "pkg", "index.js"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	r := config.Repo{Clone: []string{"node_modules", "target", "../escape"}}

	errs := CloneDirs(primary, target, r)
	if len(errs) != 1 {
		t.Fatalf("want exactly the escaping entry refused, got %v", errs)
	}
	body, err := os.ReadFile(filepath.Join(target, "node_modules", "pkg", "index.js"))
	if err != nil || string(body) != "ok" {
		t.Fatalf("clone missing: %v %q", err, body)
	}
	if _, err := os.Lstat(filepath.Join(target, "target")); !os.IsNotExist(err) {
		t.Fatal("a directory absent in the primary must not be created")
	}

	// A second run leaves the existing clone alone, including local edits.
	if err := os.WriteFile(filepath.Join(target, "node_modules", "pkg", "index.js"), []byte("edited"), 0o600); err != nil {
		t.Fatal(err)
	}
	CloneDirs(primary, target, r)
	body, _ = os.ReadFile(filepath.Join(target, "node_modules", "pkg", "index.js"))
	if string(body) != "edited" {
		t.Fatal("re-bootstrap must not overwrite an existing directory")
	}
	if src, _ := os.ReadFile(filepath.Join(primary, "node_modules", "pkg", "index.js")); string(src) != "ok" {
		t.Fatal("editing the clone must not change the primary")
	}
}

func TestCloneDirsSkipsSymlinkSourceAndSelf(t *testing.T) {
	base := t.TempDir()
	primary := filepath.Join(base, "p")
	if err := os.MkdirAll(filepath.Join(base, "elsewhere"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(primary, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "elsewhere"), filepath.Join(primary, "node_modules")); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(base, "t")
	_ = os.MkdirAll(target, 0o755)
	if errs := CloneDirs(primary, target, config.Repo{Clone: []string{"node_modules"}}); len(errs) != 0 {
		t.Fatal(errs)
	}
	if _, err := os.Lstat(filepath.Join(target, "node_modules")); !os.IsNotExist(err) {
		t.Fatal("a symlinked source must not be cloned")
	}
	if errs := CloneDirs(primary, primary, config.Repo{Clone: []string{"x"}}); errs != nil {
		t.Fatal("bootstrapping the primary itself must do nothing")
	}
}
