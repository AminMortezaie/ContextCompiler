package speccmd

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aminmortezaie/contextcompiler/internal/initproj"
	"github.com/aminmortezaie/contextcompiler/internal/state"
	"github.com/aminmortezaie/contextcompiler/internal/tokens"
)

func makeSyntheticRepo(t *testing.T) string {
	t.Helper()
	t.Setenv("OPENCODE_BASE_URL", "")
	t.Setenv("OPENCODE_API_KEY", "")
	t.Setenv("OPENCODE_API_KEY_3", "")

	root := t.TempDir()
	mustWrite := func(rel, content string) {
		t.Helper()
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	mustWrite("AGENTS.md", "# Repo Rules\n\n- Always run pytest before pushing.\n- Bump ?v= on static JS/CSS edits.\n"+strings.Repeat("- Extra standing rule line for budget testing.\n", 80))
	mustWrite("pyproject.toml", "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n")
	mustWrite("static/company.html", `<!doctype html>
<html>
<head>
  <link rel="stylesheet" href="/static/company.css?v=5" />
</head>
<body>
  <script type="module" src="/static/js/company.js?v=12"></script>
</body>
</html>
`)
	mustWrite("static/company.css", ".role-detail { display: block; }\n")
	mustWrite("static/js/company.js", `import { renderDetail } from "./detail.js?v=3";
export function loadRoleDetail(id) {
  return renderDetail(id);
}
`)
	mustWrite("static/js/detail.js", `export function renderDetail(id) {
  return "detail-" + id;
}
`)
	mustWrite("app/service.py", `def search_positions(tag_filter=None):
    return [tag_filter]
`)
	mustWrite("tests/test_service.py", `from app.service import search_positions

def test_search_positions():
    assert search_positions("go") == ["go"]
`)
	return root
}

func TestBuildAutoInitRulesAssetsAndVerify(t *testing.T) {
	root := makeSyntheticRepo(t)

	// No .cc/ exists yet: Build must auto-init cleanly in one call.
	pkt, err := Build(context.Background(), Options{
		Repo:   root,
		Task:   "Fix company role detail load flash in company.js and detail.js",
		Budget: 2000,
	})
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	if pkt.Kind != "bugfix" {
		t.Fatalf("Kind=%q, want bugfix", pkt.Kind)
	}
	if _, err := os.Stat(filepath.Join(root, ".cc", "context.json")); err != nil {
		t.Fatalf("auto-init did not create .cc/context.json: %v", err)
	}

	// Repo rules must be extracted and capped at <= 15% of budget.
	if len(pkt.RepoRules) == 0 || pkt.RepoRules[0].Source != "AGENTS.md" {
		t.Fatalf("expected AGENTS.md rule excerpt, got %+v", pkt.RepoRules)
	}
	ruleToks := tokens.Estimate(pkt.RepoRules[0].Excerpt)
	if ruleToks > 2000*15/100+5 {
		t.Fatalf("rule excerpt tokens=%d exceeded 15%% cap (%d)", ruleToks, 2000*15/100)
	}

	// Coupled ?v= asset chain must trace HTML -> JS/CSS and JS -> JS.
	foundHTMLBust := false
	foundJSBust := false
	for _, a := range pkt.CoupledAssets {
		if a.From == "static/company.html" && strings.Contains(a.CacheBust, "?v=") {
			foundHTMLBust = true
		}
		if a.From == "static/js/company.js" && strings.Contains(a.CacheBust, "detail.js?v=3") {
			foundJSBust = true
		}
	}
	if !foundHTMLBust {
		t.Fatalf("expected HTML ?v= cache-bust link, got %+v", pkt.CoupledAssets)
	}
	if !foundJSBust {
		t.Fatalf("expected JS ?v= cache-bust link, got %+v", pkt.CoupledAssets)
	}

	// Verification contract must include node --check for selected JS files.
	foundNodeCheck := false
	for _, v := range pkt.Verification {
		if strings.Contains(v.Command, "node --check") {
			foundNodeCheck = true
		}
	}
	if !foundNodeCheck {
		t.Fatalf("expected node --check verify command, got %+v", pkt.Verification)
	}

	if pkt.Budget.TokenBudget != 2000 {
		t.Fatalf("TokenBudget=%d, want 2000", pkt.Budget.TokenBudget)
	}
	if pkt.Budget.TokensUsed > 2000 {
		t.Fatalf("TokensUsed=%d exceeded budget 2000", pkt.Budget.TokensUsed)
	}
}

func TestBuildWithSymbolsAndPythonVerify(t *testing.T) {
	root := makeSyntheticRepo(t)
	outDir := filepath.Join(root, ".cc")
	if err := initproj.Run(context.Background(), root, initproj.Options{
		Out:         outDir,
		Log:         filepath.Join(outDir, "fieldlog.jsonl"),
		NoSummarize: true,
		NoCBM:       true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := initproj.WriteSymbols(outDir, []state.Symbol{
		{Name: "search_positions", Kind: "Function", File: "app/service.py", StartLine: 1, EndLine: 2},
	}, []state.SymbolEdge{
		{Rel: initproj.RelCalls, FromFile: "app/api.py", FromName: "handle_search", ToFile: "app/service.py", ToName: "search_positions"},
		{Rel: initproj.RelTests, FromFile: "tests/test_service.py", ToFile: "app/service.py"},
	}); err != nil {
		t.Fatal(err)
	}

	pkt, err := Build(context.Background(), Options{
		Repo:   root,
		Task:   "Add tag filter to search_positions in app/service.py",
		Budget: 3000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if pkt.Kind != "feature" {
		t.Fatalf("Kind=%q, want feature", pkt.Kind)
	}
	foundSym := false
	for _, f := range pkt.FilesToEdit {
		if f.Path == "app/service.py" && len(f.Symbols) > 0 && f.Symbols[0].Name == "search_positions" {
			foundSym = true
		}
	}
	if !foundSym {
		t.Fatalf("expected search_positions anchor on app/service.py, got %+v", pkt.FilesToEdit)
	}
	if len(pkt.Callers) == 0 || !strings.Contains(pkt.Callers[0], "handle_search") {
		t.Fatalf("expected 1-hop caller handle_search, got %+v", pkt.Callers)
	}
	foundPytest := false
	for _, v := range pkt.Verification {
		if strings.Contains(v.Command, "pytest") && strings.Contains(v.Command, "tests/test_service.py") {
			foundPytest = true
		}
	}
	if !foundPytest {
		t.Fatalf("expected pytest command targeting tests/test_service.py, got %+v", pkt.Verification)
	}
}

func TestAllFormatsAndOutDir(t *testing.T) {
	pkt := SpecPacket{
		Task:     "Fix login redirect",
		Kind:     "bugfix",
		RepoRoot: "/tmp/example",
		FilesToEdit: []FileAnchor{
			{Path: "auth/login.go", Reason: "lexical", Symbols: []SymbolAnchor{{Name: "HandleLogin", StartLine: 10, EndLine: 40}}},
		},
		Guardrails:      []string{"Edit only scoped files."},
		RepoRules:       []RuleExcerpt{{Source: "CLAUDE.md", Excerpt: "Run go test ./..."}},
		CoupledAssets:   []AssetLink{{From: "static/login.html", To: "static/login.js", CacheBust: "/static/login.js?v=2"}},
		SurgicalContext: "func HandleLogin() {}",
		Tasks:           []string{"Fix redirect in auth/login.go"},
		Verification:    []VerifyCommand{{Command: "go test ./auth", Reason: "run matched Go package tests"}},
	}

	checks := map[string]struct {
		heading string
		files   []string
	}{
		FormatOpenSpec: {"# Proposal / Goal", []string{"proposal.md", "design.md", "tasks.md"}},
		FormatSpecKit:  {"# Specification", []string{"spec.md", "plan.md", "tasks.md"}},
		FormatKiro:     {"# Bugfix Requirements", []string{"requirements.md", "design.md", "tasks.md"}},
		FormatJSON:     {`"files_to_edit"`, []string{"spec.json"}},
	}

	for format, want := range checks {
		out, err := Render(pkt, format)
		if err != nil {
			t.Fatalf("Render(%s): %v", format, err)
		}
		if !strings.Contains(out, want.heading) {
			t.Fatalf("Render(%s) missing %q:\n%s", format, want.heading, out)
		}
		if format == FormatJSON {
			var decoded SpecPacket
			if err := json.Unmarshal([]byte(out), &decoded); err != nil {
				t.Fatalf("JSON output invalid: %v", err)
			}
			if decoded.Task != pkt.Task {
				t.Fatalf("decoded task=%q, want %q", decoded.Task, pkt.Task)
			}
		}

		dir := filepath.Join(t.TempDir(), format)
		written, err := WriteDir(pkt, format, dir)
		if err != nil {
			t.Fatalf("WriteDir(%s): %v", format, err)
		}
		if len(written) != len(want.files) {
			t.Fatalf("WriteDir(%s) wrote %d files, want %d", format, len(written), len(want.files))
		}
		for _, fname := range want.files {
			if _, err := os.Stat(filepath.Join(dir, fname)); err != nil {
				t.Fatalf("WriteDir(%s) missing %s: %v", format, fname, err)
			}
		}
	}
}

func TestCommandFlagsAndErrors(t *testing.T) {
	root := makeSyntheticRepo(t)

	var stdout, stderr bytes.Buffer
	if code := Command([]string{"-repo", root}, &stdout, &stderr); code != 2 {
		t.Fatalf("missing task exit=%d, want 2", code)
	}

	stdout.Reset()
	stderr.Reset()
	if code := Command([]string{"-repo", root, "-task", "test", "-format", "yaml"}, &stdout, &stderr); code != 2 {
		t.Fatalf("bad format exit=%d, want 2", code)
	}

	stdout.Reset()
	stderr.Reset()
	if code := Command([]string{"-repo", root, "-task", "test", "-out", "a.md", "-out-dir", "dir"}, &stdout, &stderr); code != 2 {
		t.Fatalf("out+out-dir exit=%d, want 2", code)
	}

	outDir := filepath.Join(t.TempDir(), "spec-out")
	stdout.Reset()
	stderr.Reset()
	if code := Command([]string{"-repo", root, "-task", "Fix company role detail flash", "-format", "openspec", "-out-dir", outDir}, &stdout, &stderr); code != 0 {
		t.Fatalf("Command exit=%d stderr=%s", code, stderr.String())
	}
	for _, f := range []string{"proposal.md", "design.md", "tasks.md"} {
		if _, err := os.Stat(filepath.Join(outDir, f)); err != nil {
			t.Fatalf("missing %s: %v", f, err)
		}
	}
}
