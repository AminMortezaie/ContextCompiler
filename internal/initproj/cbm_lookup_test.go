package initproj

import (
	"os"
	"path/filepath"
	"testing"
)

// isolateCBMLookup points PATH, HOME, and the user cache at a temp dir so
// host installs cannot affect resolveCBMBin / findCBM tests. It returns the
// PATH dir.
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
	unsetenv(t, "CC_CBM_BIN")
	unsetenv(t, cbmAutoDownloadEnv)
	unsetenv(t, "CBM_CACHE_DIR")
	return binDir
}

// unsetenv unsets key for the test and restores it afterwards.
func unsetenv(t *testing.T, key string) {
	t.Helper()
	t.Setenv(key, "")
	os.Unsetenv(key)
}

func writeExe(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}
