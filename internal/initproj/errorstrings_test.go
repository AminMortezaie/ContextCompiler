package initproj

import (
	"fmt"
	"strings"
	"testing"
)

func TestExtractErrorStringsAcrossLanguages(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "go",
			src:  "package p\nimport \"fmt\"\nfunc check(n int) error { return fmt.Errorf(\"response body exceeds %d MiB\", n) }\n",
			want: "response body exceeds %d MiB",
		},
		{
			name: "python",
			src:  "def check(tok):\n    if not tok:\n        raise ValueError(\"invalid session token\")\n",
			want: "invalid session token",
		},
		{
			name: "typescript",
			src:  "export function check(r) {\n  if (r.over) throw new Error(\"rate limit exceeded for upstream\");\n}\n",
			want: "rate limit exceeded for upstream",
		},
		{
			name: "rust",
			src:  "fn check() -> Result<(), &'static str> {\n    Err(\"connection reset by peer\")\n}\n",
			want: "connection reset by peer",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := extractErrorStrings(tc.src)
			found := false
			for _, s := range got {
				if s == tc.want {
					found = true
				}
			}
			if !found {
				t.Fatalf("extractErrorStrings() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestExtractErrorStringsCapsPerFile(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 30; i++ {
		fmt.Fprintf(&b, "    raise ValueError(\"invalid session token number %02d alpha beta\")\n", i)
	}
	got := extractErrorStrings(b.String())
	if len(got) != maxErrorStringsPerFile {
		t.Fatalf("len = %d, want cap %d", len(got), maxErrorStringsPerFile)
	}
	for i, s := range got {
		if len(s) < 12 || len(s) > 100 {
			t.Fatalf("literal %q out of length bounds", s)
		}
		for j := 0; j < i; j++ {
			if got[j] == s {
				t.Fatalf("duplicate literal %q", s)
			}
		}
	}
}

func TestExtractErrorStringsSkipsNoise(t *testing.T) {
	src := `raise ValueError("https://example.com/a")
log.Error("/var/lib/app/state.json")
raise ValueError("SELECT * FROM users WHERE id = 1")
raise ValueError("okay")
raise ValueError("too short")
`
	if got := extractErrorStrings(src); len(got) != 0 {
		t.Fatalf("expected no noisy literals, got %q", got)
	}
}
