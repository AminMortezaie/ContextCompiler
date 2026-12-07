// Package dotenv loads KEY=VALUE pairs from a local .env file into the process
// environment without overriding variables already set by the caller.
package dotenv

import (
	"os"
	"strings"
)

// Load reads path and applies each KEY=VALUE line. Missing files are ignored.
// Blank lines and # comments are skipped. Values may be wrapped in single or
// double quotes. Keys with empty values are not applied (set vars in the shell
// if you need an explicit empty value, e.g. CC_CBM_BIN= for the built-in parser).
func Load(path string) {
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(unquote(v))
		if k == "" || v == "" {
			continue
		}
		if _, ok := os.LookupEnv(k); ok {
			continue
		}
		_ = os.Setenv(k, v)
	}
}

func unquote(s string) string {
	if len(s) >= 2 {
		if s[0] == '"' && s[len(s)-1] == '"' {
			return s[1 : len(s)-1]
		}
		if s[0] == '\'' && s[len(s)-1] == '\'' {
			return s[1 : len(s)-1]
		}
	}
	return s
}
