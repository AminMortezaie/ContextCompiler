package speccmd

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aminmortezaie/contextcompiler/internal/initproj"
)

func TestExtractEvidenceSnippetPrefersQueryHunksOverImports(t *testing.T) {
	root := t.TempDir()
	var body strings.Builder
	body.WriteString("package app\n\n")
	body.WriteString("import (\n")
	body.WriteString("\t\"fmt\"\n")
	body.WriteString("\t\"strings\"\n")
	body.WriteString("\t\"example.com/salary/badge\"\n")
	body.WriteString(")\n\n")
	for i := 0; i < 40; i++ {
		body.WriteString("const unusedNoise = 1\n")
	}
	body.WriteString("func formatSalaryBadge(amount int) string {\n")
	body.WriteString("\treturn fmt.Sprintf(\"$%d\", amount) // SALARY_BADGE_BODY\n")
	body.WriteString("}\n")
	if err := os.WriteFile(filepath.Join(root, "badge.go"), []byte(body.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	snip := extractEvidenceSnippet(root, "badge.go", nil, nil, tokenizeText("format salary badge amount"), 18, 700)
	if !strings.Contains(snip, "SALARY_BADGE_BODY") || !strings.Contains(snip, "formatSalaryBadge") {
		t.Fatalf("expected query-matched function body in snippet, got:\n%s", snip)
	}
	importIdx := strings.Index(snip, "example.com/salary/badge")
	bodyIdx := strings.Index(snip, "SALARY_BADGE_BODY")
	if importIdx >= 0 && bodyIdx >= 0 && importIdx < bodyIdx && strings.Count(snip, "import") > 0 && !strings.Contains(snip, "func formatSalaryBadge") {
		t.Fatalf("snippet wasted budget on imports instead of the matching body:\n%s", snip)
	}
	if !strings.Contains(snip, "signatures:") {
		t.Fatalf("expected compact signatures plus hunks, got:\n%s", snip)
	}
}

func TestJavaIsTestFileAndSkeletonRegex(t *testing.T) {
	if isTestFile("Contest.java") || isTestFile("src/main/java/Contest.java") || isTestFile("Testimony.java") {
		t.Fatalf("Contest.java and Testimony.java must not be classified as tests")
	}
	for _, p := range []string{
		"FooTest.java",
		"TestFoo.java",
		"src/test/java/Foo.java",
		"app/src/test/java/org/example/Foo.java",
		"module/test/Helper.java",
		"pkg/tests/Helper.java",
		"FooTests.java",
		"FooTestCase.java",
		"FooIT.java",
		"FooITCase.java",
		"FooSpec.java",
	} {
		if !isTestFile(p) {
			t.Fatalf("expected %s to be classified as a test", p)
		}
	}

	src := "" +
		"package org.example;\n" +
		"public class Consumer {\n" +
		"  private final String foo;\n" +
		"  public static final int BAR = 1;\n" +
		"  public Consumer() {}\n" +
		"  public String poll() { return foo; }\n" +
		"}\n" +
		"interface Poller { String poll(); }\n" +
		"enum Kind { A }\n" +
		"record Point(int x) {}\n"
	skel := extractCompactSkeleton(src, 20)
	for _, want := range []string{"package org.example;", "public class Consumer", "public String poll()", "interface Poller", "enum Kind", "record Point"} {
		if !strings.Contains(skel, want) {
			t.Fatalf("Java skeleton missing %q:\n%s", want, skel)
		}
	}
	if strings.Contains(skel, "private final String foo") || strings.Contains(skel, "public static final int BAR") {
		t.Fatalf("Java skeleton must skip field declarations:\n%s", skel)
	}
}

func TestFlowGraphGoModuleAndTSAliasResolution(t *testing.T) {
	root := t.TempDir()
	mustWrite := func(rel, body string) {
		t.Helper()
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("go.mod", "module example.com/app\n\ngo 1.22\n")
	mustWrite("cmd/main.go", "package main\nimport \"example.com/app/pkg/util\"\nfunc main() { util.Hi() }\n")
	mustWrite("pkg/util/util.go", "package util\nfunc Hi() string { return \"hi\" }\n")
	mustWrite("tsconfig.json", "{\n  // next-style alias\n  \"compilerOptions\": { \"baseUrl\": \".\", \"paths\": { \"@/*\": [\"src/*\"] } }\n}\n")
	mustWrite("src/app.ts", "import { greet } from \"@/lib/util\";\nexport function run() { return greet(); }\n")
	mustWrite("src/lib/util.ts", "export function greet() { return \"hi\"; }\n")

	g := BuildFlowGraph(root, []string{"cmd/main.go", "pkg/util/util.go", "src/app.ts", "src/lib/util.ts"})
	if !slices.Contains(g.Imports["cmd/main.go"], "pkg/util/util.go") {
		t.Fatalf("expected go.mod module import cmd/main.go -> pkg/util/util.go, got %+v", g.Imports)
	}
	if !slices.Contains(g.Imports["src/app.ts"], "src/lib/util.ts") {
		t.Fatalf("expected tsconfig @/ alias src/app.ts -> src/lib/util.ts, got %+v", g.Imports)
	}
}

func TestRefineVerifiedEditsKeepsStage2EditsAndFiltersNonCode(t *testing.T) {
	edit, ro := refineVerifiedEdits([]FileAnchor{
		{Path: "app/salary_badge.py", Reason: "format_salary_badge"},
		{Path: "app/unrelated_peer.py", Reason: "cochange neighbor"},
		{Path: "docs/salary.md", Reason: "docs"},
		{Path: "engineering/launch.html", Reason: "blog"},
		{Path: "tests/test_salary_badge.py", Reason: "test"},
	}, nil, false, false)

	if len(edit) != 2 || edit[0].Path != "app/salary_badge.py" || edit[1].Path != "app/unrelated_peer.py" {
		t.Fatalf("expected Stage-2 edits kept without weak-neighbor demotion, got %+v", edit)
	}
	for _, a := range ro {
		if a.Path == "app/unrelated_peer.py" {
			t.Fatalf("Stage-2 edit was demoted to read_only: %+v", ro)
		}
		if isForbiddenEditTarget(a.Path) || isTestFile(a.Path) {
			t.Fatalf("docs/blog/test leaked into read-only unexpectedly: %+v", ro)
		}
	}
}

func TestRefineVerifiedEditsKeepsStage2EditWithoutTaskTokens(t *testing.T) {
	edit, ro := refineVerifiedEdits([]FileAnchor{
		{Path: "paper/repo.py", Reason: "stage-2 edit pick"},
		{Path: "copytrade/api/control.py", Reason: "stage-2 edit pick"},
	}, []FileAnchor{
		{Path: "copytrade/engine.py"},
		{Path: "paper/copytrade_client.py"},
		{Path: "paper/panel.html"},
		{Path: "copytrade/panel/config_api.py"},
		{Path: "copytrade/api/internal.py"},
		{Path: "copytrade/api/state.py"},
	}, true, false)

	if len(edit) != 2 || edit[0].Path != "paper/repo.py" || edit[1].Path != "copytrade/api/control.py" {
		t.Fatalf("expected tokenless Stage-2 edit paper/repo.py kept in files_to_edit, got %+v", edit)
	}
	if len(ro) != 5 {
		t.Fatalf("expected read_only capped at 5, got %d: %+v", len(ro), ro)
	}
	for _, a := range ro {
		if a.Path == "paper/repo.py" || a.Reason == "demoted-weak-neighbor" {
			t.Fatalf("paper/repo.py must not be demoted or dropped: %+v", ro)
		}
	}
}

func TestConsensusFallbackCapsThreeCodeFiles(t *testing.T) {
	got := rankConsensusCodeFiles(
		"Fix billing invoice step calculation",
		[]string{"app/billing_1.py", "app/billing_2.py", "docs/billing.md", "tests/test_billing.py", "app/billing_3.py", "app/billing_4.py"},
		[]string{"app/billing_1.py", "app/billing_2.py", "app/billing_3.py", "app/billing_4.py", "docs/billing.md", "engineering/billing.html"},
		SurfaceManifest{},
		FlowGraph{},
		CoChangeGraph{},
		false, false,
		3,
	)
	if len(got) == 0 || len(got) > 3 {
		t.Fatalf("expected 1..3 consensus fallback files, got %v", got)
	}
	for _, p := range got {
		if isForbiddenEditTarget(p) || isTestFile(p) {
			t.Fatalf("consensus fallback emitted non-code path %s in %v", p, got)
		}
	}

	root := t.TempDir()
	mustWrite := func(rel, body string) {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("docs/billing.md", "# billing invoice retry timeout documentation\n")
	mustWrite("engineering/billing.html", "<html>billing blog</html>\n")
	mustWrite("tests/test_billing.py", "def test_billing():\n    assert True\n")
	for i := 1; i <= 5; i++ {
		mustWrite(filepath.ToSlash(filepath.Join("app", "billing_"+string(rune('0'+i))+".py")), "def billing_invoice_step():\n    return 1\n")
	}
	outDir := filepath.Join(root, ".cc")
	if err := initproj.Run(context.Background(), root, initproj.Options{Out: outDir, NoSummarize: true, NoCBM: true}); err != nil {
		t.Fatal(err)
	}
	var warn bytes.Buffer
	pkt, err := Build(context.Background(), Options{
		Repo:         root,
		Task:         "Fix billing invoice step calculation",
		Budget:       4000,
		Verify:       true,
		VerifyClient: &seqStubLLM{err: errors.New("timeout")},
		Warn:         &warn,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(pkt.FilesToEdit) == 0 || len(pkt.FilesToEdit) > 3 {
		t.Fatalf("expected 1..3 consensus fallback Edit Targets, got %+v", pkt.FilesToEdit)
	}
	for _, f := range pkt.FilesToEdit {
		if isForbiddenEditTarget(f.Path) || isTestFile(f.Path) {
			t.Fatalf("fallback Edit Targets contain non-code path %s", f.Path)
		}
	}
}

func TestStage2PromptPrefersTightEditSet(t *testing.T) {
	p := buildStage2Prompt("Badge date shows [object Object]", "surfaces", []string{"=== [1] static/js/utils.js ==="})
	for _, want := range []string{
		"edit ONLY files whose code MUST be modified",
		"Prefer 1-3 high-confidence edit files",
		"Never add speculative siblings",
		"SHARED-HELPER ROOT-CAUSE PRIORITY",
		"shared helper file MUST be placed in edit",
	} {
		if !strings.Contains(p, want) {
			t.Fatalf("Stage 2 prompt missing %q", want)
		}
	}
}

func TestHybridVerifyDropsDocsAndBlogHTMLFromEdit(t *testing.T) {
	root := t.TempDir()
	mustWrite := func(rel, body string) {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("app/salary_badge.py", "def format_salary_badge(amount):\n    return str(amount)\n")
	mustWrite("docs/salary.md", "# salary badge docs\n")
	mustWrite("engineering/launch.html", "<html><body>salary badge launch post</body></html>\n")
	outDir := filepath.Join(root, ".cc")
	if err := initproj.Run(context.Background(), root, initproj.Options{Out: outDir, NoSummarize: true, NoCBM: true}); err != nil {
		t.Fatal(err)
	}
	mock := &seqStubLLM{responses: []string{
		`{"grep_terms": ["format_salary_badge"], "target_modules": ["app"]}`,
		`{"edit":[{"path":"app/salary_badge.py","reason":"format_salary_badge"},{"path":"docs/salary.md","reason":"docs"},{"path":"engineering/launch.html","reason":"blog"}],"read_only":[]}`,
	}}
	pkt, err := Build(context.Background(), Options{
		Repo:         root,
		Task:         "Fix salary badge formatter",
		Budget:       4000,
		Verify:       true,
		VerifyClient: mock,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(pkt.FilesToEdit) != 1 || pkt.FilesToEdit[0].Path != "app/salary_badge.py" {
		t.Fatalf("expected only code Edit Target, got %+v", pkt.FilesToEdit)
	}
}
