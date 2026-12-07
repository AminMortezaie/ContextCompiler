package initproj

import (
	"os"
	"path/filepath"
	"testing"
)

// isolateCBMLookup clears PATH and user-cache install locations so host
// installs cannot affect resolveCBMBin / findCBM tests.
func isolateCBMLookup(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	binDir := filepath.Join(home, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	return binDir
}
