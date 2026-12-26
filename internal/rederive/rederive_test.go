package rederive

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestScanDetectsBlindSpotsAndExcludesTests(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "go.mod"), "module example.com/demo\n\ngo 1.25.0\n")
	clientSrc := "package a\nimport (\n\t\"os\"\n\t\"example.com/demo/pkg/b\"\n)\n" +
		"func CallAPI() string {\n\t_ = os.Getenv(\"API_KEY\")\n\t_ = os.Getenv(\"API_URL\")\n\t_ = os.Getenv(\"API_TIMEOUT\")\n\t// retry with backoff and fallback on ratelimit\n\treturn b.Helper()\n}\n" +
		"func ExtraOne() {}\nfunc ExtraTwo() {}\n" + strings.Repeat("// pad\n", 110)
	mustWrite(t, filepath.Join(dir, "pkg/a/client.go"), clientSrc)
	storeSrc := "package b\nimport \"example.com/demo/pkg/a\"\nfunc Helper() string { return a.CallAPI() }\nfunc LoadA() {}\nfunc LoadB() {}\n" + strings.Repeat("// pad\n", 90)
	mustWrite(t, filepath.Join(dir, "pkg/b/store.go"), storeSrc)
	pgSrc := "package b\nfunc SavePG() {}\n" + strings.Repeat("// pad\n", 90)
	mustWrite(t, filepath.Join(dir, "pkg/b/pg_store.go"), pgSrc)
	mustWrite(t, filepath.Join(dir, "pkg/a/client_test.go"), "package a\nfunc TestFoo() {}\n")

	d, err := Scan(dir, ScanOptions{MaxBlindSpots: 20})
	if err != nil {
		t.Fatalf("Scan failed: %v", err)
	}
	if d.ProdFiles != 3 || d.TestFiles != 1 {
		t.Fatalf("expected 3 prod + 1 test file, got prod=%d test=%d", d.ProdFiles, d.TestFiles)
	}
	if len(d.ImportCycles) != 1 {
		t.Fatalf("expected 1 import cycle, got %v", d.ImportCycles)
	}

	kinds := map[BlindSpotKind]bool{}
	for _, sp := range d.BlindSpots {
		kinds[sp.Kind] = true
	}
	for _, want := range []BlindSpotKind{SpotCrossBoundary, SpotParallelImpl, SpotResilienceBoundary, SpotConfigSurface} {
		if !kinds[want] {
			t.Errorf("expected blind spot kind %q, got kinds=%v", want, kinds)
		}
	}
	if d.DossierTokens <= 0 {
		t.Errorf("expected positive DossierTokens, got %d", d.DossierTokens)
	}
}

func TestADRCompilePrefixByteStable(t *testing.T) {
	dir := t.TempDir()
	cards := []ADRCard{
		{
			ID:        "ADR-002",
			Title:     "Keep fixed prefix immutable",
			Status:    "accepted",
			Scope:     []string{"internal/compilecmd", "internal/rederive"},
			Decision:  "Emit sorted ADRs at the start of context without timestamps.",
			Why:       "Mid-run prefix edits break LLM API prompt caching.",
			Invariant: "Never inject wall-clock timestamps into compiled prefix.",
			Rejected:  "Dynamic per-turn summary rewriting.",
		},
		{
			ID:       "ADR-001",
			Title:    "Use stdlib Go parser",
			Status:   "accepted",
			Scope:    []string{"internal/rederive"},
			Decision: "Use go/parser instead of external AST daemons.",
			Why:      "Zero external runtime dependencies and sub-second scans.",
		},
		{
			ID:       "ADR-003",
			Title:    "Old deprecated rule",
			Status:   "deprecated",
			Decision: "Should be skipped.",
			Why:      "Obsolete.",
		},
	}
	for _, c := range cards {
		if _, err := WriteADR(dir, c); err != nil {
			t.Fatalf("WriteADR(%s): %v", c.ID, err)
		}
	}

	first, err := CompilePrefix(dir, 1500)
	if err != nil {
		t.Fatalf("CompilePrefix #1: %v", err)
	}
	if len(first.IncludedIDs) != 2 || first.IncludedIDs[0] != "ADR-001" || first.IncludedIDs[1] != "ADR-002" {
		t.Fatalf("expected deterministic [ADR-001 ADR-002], got %v", first.IncludedIDs)
	}
	if !strings.Contains(first.Prefix, "<!-- CC-ADR-PREFIX sha256:"+first.PrefixSHA256+" -->") {
		t.Fatalf("missing prefix header: %s", first.Prefix)
	}

	for i := 0; i < 5; i++ {
		again, err := CompilePrefix(dir, 1500)
		if err != nil {
			t.Fatalf("CompilePrefix #%d: %v", i+2, err)
		}
		if again.Prefix != first.Prefix || again.PrefixSHA256 != first.PrefixSHA256 {
			t.Fatalf("prefix not byte-stable on run %d", i+2)
		}
	}
}

func TestCLIScanAndCompile(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "main.py"), "import os\ndef run():\n    return os.getenv('APP_ENV')\n")
	var out, errBuf bytes.Buffer
	if code := Command([]string{"scan", "--repo", dir, "--json"}, &out, &errBuf); code != 0 {
		t.Fatalf("scan exit=%d stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "\"prod_files\": 1") {
		t.Fatalf("unexpected scan JSON: %s", out.String())
	}
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestWriteADRKeepsIDInsideADRDir(t *testing.T) {
	dir := t.TempDir()
	p, err := WriteADR(dir, ADRCard{ID: "../../../../RDUPPER/PWNED", Title: "Escape", Decision: "x", Why: "y"})
	if err != nil {
		t.Fatalf("WriteADR: %v", err)
	}
	want := filepath.Join(dir, ADRDirRel)
	if filepath.Dir(p) != want {
		t.Fatalf("wrote %s outside %s", p, want)
	}
}

func TestScanRejectsMissingRepo(t *testing.T) {
	if _, err := Scan(filepath.Join(t.TempDir(), "missing"), ScanOptions{}); err == nil {
		t.Fatal("expected error for missing repo")
	}
}
