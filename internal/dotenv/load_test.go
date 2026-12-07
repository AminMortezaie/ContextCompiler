package dotenv

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadMissingFile(t *testing.T) {
	t.Setenv("SHOULD_STAY", "1")
	Load(filepath.Join(t.TempDir(), "missing.env"))
}

func TestLoadSetsAndSkips(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".env")
	const body = `
# comment
FROM_FILE=loaded

QUOTED="hello"
SINGLE='world'
ALREADY=from_file
EMPTY=

BLANK=

NOTSET=
`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ALREADY", "shell")
	t.Setenv("NOTSET", "keep")
	Load(path)
	if os.Getenv("FROM_FILE") != "loaded" {
		t.Fatalf("FROM_FILE=%q", os.Getenv("FROM_FILE"))
	}
	if os.Getenv("QUOTED") != "hello" || os.Getenv("SINGLE") != "world" {
		t.Fatalf("quotes: QUOTED=%q SINGLE=%q", os.Getenv("QUOTED"), os.Getenv("SINGLE"))
	}
	if os.Getenv("ALREADY") != "shell" {
		t.Fatalf("should not override shell, got %q", os.Getenv("ALREADY"))
	}
	if _, ok := os.LookupEnv("EMPTY"); ok {
		t.Fatalf("EMPTY should not be set from file")
	}
	if os.Getenv("NOTSET") != "keep" {
		t.Fatalf("NOTSET=%q", os.Getenv("NOTSET"))
	}
}
