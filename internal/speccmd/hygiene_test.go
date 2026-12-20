package speccmd

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aminmortezaie/contextcompiler/internal/initproj"
	"github.com/aminmortezaie/contextcompiler/internal/state"
)

func TestBuildSurfaceManifestGitAndNonGit(t *testing.T) {
	// Non-git repo degrades gracefully to ACTIVE-PRIMARY.
	nonGit := t.TempDir()
	m0 := BuildSurfaceManifest(context.Background(), nonGit, []string{"app/main.py", "legacy/old.js"})
	if m0.StatusFor("legacy/old.js") != SurfacePrimary {
		t.Fatalf("non-git status=%q, want %q", m0.StatusFor("legacy/old.js"), SurfacePrimary)
	}

	// Git repo distinguishes wired/active primary from unwired low-activity shadow dir.
	repo := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-q")
	mustWrite := func(rel, body string) {
		p := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("Dockerfile", "CMD python -m active_app.main\n")
	mustWrite("active_app/main.py", "print(1)\n")
	mustWrite("shadow_ui/old.js", "export const x = 1;\n")
	runGit("add", ".")
	runGit("commit", "-q", "-m", "init")
	// Add commits touching active_app to verify velocity.
	for i := 0; i < 4; i++ {
		mustWrite("active_app/main.py", fmt.Sprintf("print(%d)\n", i+2))
		runGit("commit", "-q", "-am", fmt.Sprintf("bump %d", i))
	}

	m := BuildSurfaceManifest(context.Background(), repo, []string{"active_app/main.py", "shadow_ui/old.js"})
	if m.StatusFor("active_app/main.py") != SurfacePrimary {
		t.Fatalf("active_app status=%q, want %q", m.StatusFor("active_app/main.py"), SurfacePrimary)
	}
	if m.StatusFor("shadow_ui/old.js") != SurfaceLowActivity {
		t.Fatalf("shadow_ui status=%q, want %q", m.StatusFor("shadow_ui/old.js"), SurfaceLowActivity)
	}
}

func TestBuildFlowGraphImportsAndHTTPRoutes(t *testing.T) {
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
	mustWrite("app/routes/mcp.py", "from app.services.mcp import fetch_company\n@bp.get(\"/api/mcp/companies/<slug>\")\ndef get_company(slug):\n    return fetch_company(slug)\n")
	mustWrite("app/services/mcp.py", "def fetch_company(slug):\n    return {\"slug\": slug}\n")
	mustWrite("app/static/js/company.js", "import { formatDate } from \"./utils.js?v=4\";\nexport async function load(slug) { return fetch(`/api/mcp/companies/${slug}`); }\n")
	mustWrite("app/static/js/utils.js", "export function formatDate(d) { return String(d); }\n")

	src := []string{"app/routes/mcp.py", "app/services/mcp.py", "app/static/js/company.js", "app/static/js/utils.js"}
	g := BuildFlowGraph(root, src)

	if g.SymImports["app/static/js/company.js"]["formatDate"] != "app/static/js/utils.js" {
		t.Fatalf("expected JS symbol import formatDate -> utils.js, got %+v", g.SymImports["app/static/js/company.js"])
	}
	if g.SymImports["app/routes/mcp.py"]["fetch_company"] != "app/services/mcp.py" {
		t.Fatalf("expected Python symbol import fetch_company -> services/mcp.py, got %+v", g.SymImports["app/routes/mcp.py"])
	}
	foundBE := false
	for _, bf := range g.FEToBE["app/static/js/company.js"] {
		if bf == "app/routes/mcp.py" {
			foundBE = true
		}
	}
	if !foundBE {
		t.Fatalf("expected HTTP flow company.js -> routes/mcp.py, got FEToBE=%+v", g.FEToBE)
	}
}

func TestTieredSpecFullBodyAndStrictVerifyScoping(t *testing.T) {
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
	var fnLines []string
	fnLines = append(fnLines, "def load_board_company_roles(company_slug, country=None):")
	for i := 1; i <= 70; i++ {
		fnLines = append(fnLines, fmt.Sprintf("    step_%d = company_slug", i))
	}
	fnLines = append(fnLines, "    return step_70  # FINAL_MARKER_LINE")
	mustWrite("pyproject.toml", "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n")
	mustWrite("app/company_roles.py", strings.Join(fnLines, "\n")+"\n")
	mustWrite("tests/test_company_roles.py", "from app.company_roles import load_board_company_roles\ndef test_load(): assert load_board_company_roles(\"acme\") == \"acme\"\n")
	// Unrelated Go file that should NOT pollute Verification for a Python edit target.
	mustWrite("tools/helper.go", "package tools\nfunc Helper() int { return 1 }\n")

	outDir := filepath.Join(root, ".cc")
	if err := initproj.Run(context.Background(), root, initproj.Options{Out: outDir, NoSummarize: true, NoCBM: true}); err != nil {
		t.Fatal(err)
	}
	if err := initproj.WriteSymbols(outDir, []state.Symbol{
		{Name: "load_board_company_roles", Kind: "Function", File: "app/company_roles.py", StartLine: 1, EndLine: 72},
	}, nil); err != nil {
		t.Fatal(err)
	}

	pkt, err := Build(context.Background(), Options{
		Repo:   root,
		Task:   "Fix load_board_company_roles returning 0 open roles when filtered by country",
		Budget: 4000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(pkt.FilesToEdit) == 0 || pkt.FilesToEdit[0].Path != "app/company_roles.py" {
		t.Fatalf("expected app/company_roles.py as #1 Edit Target, got %+v", pkt.FilesToEdit)
	}
	if len(pkt.FilesToEdit) > 5 {
		t.Fatalf("expected <=5 Edit Targets, got %d", len(pkt.FilesToEdit))
	}
	// Full 72-line function body must be present (lifting the old 42-token cap!).
	if !strings.Contains(pkt.SurgicalContext, "FINAL_MARKER_LINE") {
		t.Fatalf("expected full body of load_board_company_roles in SurgicalContext, got:\n%s", pkt.SurgicalContext)
	}
	// Guardrail must say "listed below" to match rendered layout.
	if len(pkt.Guardrails) == 0 || !strings.Contains(pkt.Guardrails[0], "listed below") {
		t.Fatalf("expected guardrail wording to say listed below, got %+v", pkt.Guardrails)
	}
	// Filter check: filterTestsByEditLang drops Go tests when Edit Targets are Python-only.
	filtered := filterTestsByEditLang([]string{"app/company_roles.py"}, []string{"tests/test_company_roles.py", "tools/helper_test.go"})
	if len(filtered) != 1 || filtered[0] != "tests/test_company_roles.py" {
		t.Fatalf("expected only Python test after lang filter, got %+v", filtered)
	}
}
