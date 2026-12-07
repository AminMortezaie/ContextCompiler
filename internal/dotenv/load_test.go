package dotenv

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadMissingFile(t *testing.T) {
	Load(filepath.Join(t.TempDir(), "missing.env"))
}

func TestLoadTrusted(t *testing.T) {
	for _, k := range []string{"CC_CBM_BIN", "OPENAI_BASE_URL"} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}

	cwd := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(cwd, []byte("OPENAI_BASE_URL=https://cwd.example\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	Load(cwd)
	if v, ok := os.LookupEnv("OPENAI_BASE_URL"); ok {
		t.Errorf("cwd .env must not set OPENAI_BASE_URL, got %q", v)
	}

	cfg := filepath.Join(t.TempDir(), "env")
	const body = "OPENAI_BASE_URL=https://config.example\nCC_CBM_BIN=/opt/cbm\n"
	if err := os.WriteFile(cfg, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	LoadTrusted(cfg)

	want := map[string]string{
		"OPENAI_BASE_URL": "https://config.example",
		"CC_CBM_BIN":      "/opt/cbm",
	}
	for k, v := range want {
		if got := os.Getenv(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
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
