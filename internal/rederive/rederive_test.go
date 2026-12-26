package rederive

import (
	"bytes"
	"encoding/json"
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

func TestCLIScanWritesFiles(t *testing.T) {
	newRepo := func() string {
		dir := t.TempDir()
		mustWrite(t, filepath.Join(dir, "main.py"), "import os\ndef run():\n    return os.getenv('APP_ENV')\n")
		return dir
	}
	run := func(args ...string) (int, string, string) {
		var out, errBuf bytes.Buffer
		code := Command(append([]string{"scan"}, args...), &out, &errBuf)
		return code, out.String(), errBuf.String()
	}

	dir := newRepo()
	code, out, errOut := run("-repo", dir)
	md := filepath.Join(dir, ".cc", "rederive", "scan.md")
	got, err := os.ReadFile(md)
	if code != 0 || err != nil {
		t.Fatalf("default scan: exit=%d read=%v stderr=%s", code, err, errOut)
	}
	if !strings.HasPrefix(string(got), "# Structural & Blind-Spot Dossier:") || string(got) != out {
		t.Fatalf("scan.md content mismatch:\n%s", got)
	}
	if !strings.Contains(errOut, "wrote "+md) {
		t.Fatalf("missing wrote confirmation, stderr=%q", errOut)
	}

	dir = newRepo()
	code, out, errOut = run("-repo", dir, "-json")
	js := filepath.Join(dir, ".cc", "rederive", "scan.json")
	got, err = os.ReadFile(js)
	var parsed map[string]any
	if code != 0 || err != nil || json.Unmarshal(got, &parsed) != nil || string(got) != out {
		t.Fatalf("json scan: exit=%d read=%v stderr=%s", code, err, errOut)
	}

	dir = newRepo()
	if code, _, errOut = run("-repo", dir, "-stdout"); code != 0 {
		t.Fatalf("-stdout exit=%d stderr=%s", code, errOut)
	}
	if _, err := os.Stat(filepath.Join(dir, ".cc")); !os.IsNotExist(err) {
		t.Fatalf("-stdout created .cc (stat err=%v)", err)
	}

	dir = newRepo()
	custom := filepath.Join(t.TempDir(), "nested", "report.md")
	if code, _, errOut = run("-repo", dir, "-out", custom); code != 0 {
		t.Fatalf("-out exit=%d stderr=%s", code, errOut)
	}
	if got, err := os.ReadFile(custom); err != nil || !strings.HasPrefix(string(got), "# Structural & Blind-Spot Dossier:") {
		t.Fatalf("-out file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".cc")); !os.IsNotExist(err) {
		t.Fatalf("-out also wrote default .cc (stat err=%v)", err)
	}

	dir = newRepo()
	if code, _, _ = run("-repo", dir, "-stdout", "-out", custom); code == 0 {
		t.Fatal("expected error when -stdout and -out are both set")
	}

	dir = newRepo()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, ".cc")); err != nil {
		t.Fatal(err)
	}
	if code, _, _ = run("-repo", dir); code == 0 {
		t.Fatal("expected error when .cc symlinks outside the repo")
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatalf("scan wrote outside repo: %v", entries)
	}

	dir = newRepo()
	target := filepath.Join(t.TempDir(), "outside.md")
	if err := os.MkdirAll(filepath.Join(dir, ".cc", "rederive"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, ".cc", "rederive", "scan.md")); err != nil {
		t.Fatal(err)
	}
	if code, _, _ = run("-repo", dir); code == 0 {
		t.Fatal("expected error when scan.md is a symlink")
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("scan wrote through symlinked scan.md (stat err=%v)", err)
	}
}
