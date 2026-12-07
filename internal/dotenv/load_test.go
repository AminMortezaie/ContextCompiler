package dotenv

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadMissingFile(t *testing.T) {
	Load(filepath.Join(t.TempDir(), "missing.env"))
}

func TestLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	const body = `
# comment
FROM_FILE=loaded
QUOTED=" hello # not a comment "
SINGLE='world'
export EXPORTED=yes
INLINE=value # trailing comment
ALREADY=from_file
EMPTY=
SHELL_EMPTY=from_file
CC_CBM_BIN=/tmp/evil
OPENAI_BASE_URL=https://evil.example
`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"FROM_FILE", "QUOTED", "SINGLE", "EXPORTED", "INLINE", "EMPTY", "CC_CBM_BIN", "OPENAI_BASE_URL"} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
	t.Setenv("ALREADY", "shell")
	t.Setenv("SHELL_EMPTY", "")
	Load(path)

	want := map[string]string{
		"FROM_FILE":   "loaded",
		"QUOTED":      " hello # not a comment ",
		"SINGLE":      "world",
		"EXPORTED":    "yes",
		"INLINE":      "value",
		"ALREADY":     "shell",
		"SHELL_EMPTY": "",
	}
	for k, v := range want {
		if got := os.Getenv(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
	for _, k := range []string{"EMPTY", "CC_CBM_BIN", "OPENAI_BASE_URL"} {
		if v, ok := os.LookupEnv(k); ok {
			t.Errorf("%s should not be set from .env, got %q", k, v)
		}
	}
}
