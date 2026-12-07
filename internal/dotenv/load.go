// Package dotenv loads KEY=VALUE pairs from trusted .env files into the
// process environment without overriding variables already set by the caller
// (a variable set to an empty value in the shell counts as set and is kept).
package dotenv

import (
	"os"
	"path/filepath"
	"strings"
)

// LoadDefaults loads .env next to the running executable, then
// $HOME/.config/contextcompiler/.env. The current directory is never read, so
// running cc inside an untrusted checkout cannot change its configuration.
func LoadDefaults() {
	if exe, err := os.Executable(); err == nil {
		Load(filepath.Join(filepath.Dir(exe), ".env"))
	}
	if home, err := os.UserHomeDir(); err == nil {
		Load(filepath.Join(home, ".config", "contextcompiler", ".env"))
	}
}

// denied reports keys a .env may never set: the binary cc executes and
// endpoints that API keys are sent to. Set those in the shell instead.
func denied(k string) bool {
	return k == "CC_CBM_BIN" || strings.HasSuffix(k, "_BASE_URL")
}

// Load reads path and applies each KEY=VALUE line, rejecting keys a .env may
// never set (see denied). Missing files are ignored.
func Load(path string) {
	load(path, true)
}

// LoadTrusted reads path like Load but accepts every key, including the ones
// Load rejects. Use it only for user-owned config files outside any repo.
func LoadTrusted(path string) {
	load(path, false)
}

// load reads path and applies each KEY=VALUE line. Missing files are ignored.
// Blank lines and # comments are skipped; an optional "export " prefix is
// allowed. Quoted values ('...' or "...") are taken verbatim; unquoted values
// end at " #". Empty values are not applied.
func load(path string, enforceDenied bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(strings.TrimPrefix(line, "export "), "=")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), value(strings.TrimSpace(v))
		if k == "" || v == "" || (enforceDenied && denied(k)) {
			continue
		}
		if _, ok := os.LookupEnv(k); ok {
			continue
		}
		_ = os.Setenv(k, v)
	}
}

func value(s string) string {
	if len(s) >= 2 && (s[0] == '"' || s[0] == '\'') {
		if end := strings.IndexByte(s[1:], s[0]); end >= 0 {
			return s[1 : end+1]
		}
	}
	if i := strings.Index(s, " #"); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}
