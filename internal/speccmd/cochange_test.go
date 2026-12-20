package speccmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aminmortezaie/contextcompiler/internal/initproj"
)

func TestParseCoChangeLogFilteringAndThresholds(t *testing.T) {
	valid := map[string]bool{
		"web/page.html": true,
		"web/page.css":  true,
		"web/page.js":   true,
		"web/rare.js":   true,
		"web/solo.js":   true,
	}
	// 1) Bulk commit (>15 files) must be skipped completely.
	var bulk strings.Builder
	bulk.WriteString("---\n")
	for i := 0; i < 16; i++ {
		fmt.Fprintf(&bulk, "bulk/f%02d.go\n", i)
	}
	bulk.WriteString("web/page.html\nweb/rare.js\n")

	// 2) Normal commits:
	// - page.html + page.css + deleted.js + package-lock.json + README.md (x2) -> P(css|html) >= 0.30, support=2
	// - page.html + page.js (x1) -> support=1 (<2), excluded
	// - page.html alone (x2) -> total count(page.html) = 5, so P(css|html) = 2/5 = 0.40 >= 0.30
	// - solo.js alone (x6) + solo.js with rare.js (x2) -> P(rare|solo) = 2/8 = 0.25 < 0.30 (excluded), P(solo|rare) = 2/2 = 1.0 (included)
	raw := bulk.String() + strings.Join([]string{
		"---", "web/page.html", "web/page.css", "web/deleted.js", "package-lock.json", "README.md",
		"---", "web/page.html", "web/page.css", "web/deleted.js",
		"---", "web/page.html", "web/page.js",
		"---", "web/page.html",
		"---", "web/page.html",
		"---", "web/solo.js", "web/rare.js",
		"---", "web/solo.js", "web/rare.js",
		"---", "web/solo.js",
		"---", "web/solo.js",
		"---", "web/solo.js",
		"---", "web/solo.js",
		"---", "web/solo.js",
		"---", "web/solo.js",
	}, "\n")

	g := parseCoChangeLog(raw, valid)

	htmlEdges := g.Neighbors["web/page.html"]
	if len(htmlEdges) != 1 || htmlEdges[0].Path != "web/page.css" || htmlEdges[0].Support != 2 {
		t.Fatalf("unexpected page.html edges: %+v", htmlEdges)
	}
	if htmlEdges[0].Prob < 0.39 || htmlEdges[0].Prob > 0.41 {
		t.Fatalf("expected P(css|html)=0.40, got %.3f", htmlEdges[0].Prob)
	}
	if len(g.Neighbors["web/solo.js"]) != 0 {
		t.Fatalf("expected P(rare|solo)=0.25 to be filtered out, got %+v", g.Neighbors["web/solo.js"])
	}
	if edges := g.Neighbors["web/rare.js"]; len(edges) != 1 || edges[0].Path != "web/solo.js" {
		t.Fatalf("expected P(solo|rare)=1.0 edge, got %+v", edges)
	}

	got := g.Expand([]string{"web/page.html"}, valid, 8)
	if len(got) != 1 || got[0] != "web/page.css" {
		t.Fatalf("Expand returned %+v, want [web/page.css]", got)
	}
}

func TestCoChangeHEADCacheRoundTrip(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := t.TempDir()
	runGit := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=t@t",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=t@t",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	writeSrc := func(rel, body string) {
		p := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	runGit("init")
	writeSrc("app/view.html", "<div>v1</div>\n")
	writeSrc("app/view.css", ".v1{}\n")
	writeSrc("app/gone.js", "export const x = 1;\n")
	runGit("add", ".")
	runGit("commit", "-m", "c1")

	writeSrc("app/view.html", "<div>v2</div>\n")
	writeSrc("app/view.css", ".v2{}\n")
	writeSrc("app/gone.js", "export const x = 2;\n")
	runGit("add", ".")
	runGit("commit", "-m", "c2")

	// Delete app/gone.js before HEAD so it must not appear in HEAD co-change graph.
	runGit("rm", "app/gone.js")
	runGit("commit", "-m", "remove gone")

	ccDir := filepath.Join(repo, ".cc")
	if err := os.MkdirAll(ccDir, 0o755); err != nil {
		t.Fatal(err)
	}
	srcFiles := []string{"app/view.html", "app/view.css", "app/gone.js"}

	_, _, cg1 := LoadOrBuildRepoSignals(context.Background(), repo, ccDir, srcFiles)
	edges := cg1.Neighbors["app/view.html"]
	if len(edges) != 1 || edges[0].Path != "app/view.css" {
		t.Fatalf("expected only existing co-change neighbor app/view.css, got %+v", edges)
	}

	// Patch cached cochange sentinel to prove warm cache hit avoids recomputation.
	cachePath := filepath.Join(ccDir, surfaceFlowCacheFile)
	raw, err := os.ReadFile(cachePath)
	if err != nil {
		t.Fatal(err)
	}
	var cached surfaceFlowCache
	if err := json.Unmarshal(raw, &cached); err != nil {
		t.Fatal(err)
	}
	cached.CoChange.Neighbors["app/view.html"] = []CoChangeEdge{{Path: "app/sentinel.css", Prob: 1, Support: 9}}
	patched, _ := json.Marshal(cached)
	if err := os.WriteFile(cachePath, patched, 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, cgHit := LoadOrBuildRepoSignals(context.Background(), repo, ccDir, srcFiles)
	if got := cgHit.Neighbors["app/view.html"]; len(got) != 1 || got[0].Path != "app/sentinel.css" {
		t.Fatalf("expected cached co-change sentinel, got %+v", got)
	}
}

func TestNonCodeFilteringAndVerifyFallbackTop3Cap(t *testing.T) {
	if !isNonCodeDocOrSkill(".cursor/skills/foo/SKILL.md") ||
		!isNonCodeDocOrSkill(".claude/instructions.txt") ||
		!isNonCodeDocOrSkill("docs/guide.txt") ||
		!isNonCodeDocOrSkill("README.md") {
		t.Fatalf("expected doc/skill paths to be classified as non-code")
	}
	if isNonCodeDocOrSkill("app/service.py") || isNonCodeDocOrSkill("internal/speccmd/cochange.go") {
		t.Fatalf("expected code paths not to be classified as non-code")
	}
	if taskMentionsDocsOrSkills("Fix docker container healthcheck timeout") {
		t.Fatalf("should not match 'docker' as docs")
	}
	if !taskMentionsDocsOrSkills("Update README.md and docs for CLI flags") ||
		!taskMentionsDocsOrSkills("Refactor cursor skill prompt") {
		t.Fatalf("expected docs/readme/skill/prompt tasks to match")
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
	mustWrite(".cursor/skills/billing/helper.py", "def billing_invoice_skill(): return 1\n")
	mustWrite("docs/billing.md", "# billing invoice retry timeout documentation\n")
	for i := 1; i <= 5; i++ {
		mustWrite(fmt.Sprintf("app/billing_%d.py", i), fmt.Sprintf("def billing_invoice_step_%d():\n    return %d\n", i, i))
	}

	outDir := filepath.Join(root, ".cc")
	if err := initproj.Run(context.Background(), root, initproj.Options{Out: outDir, NoSummarize: true, NoCBM: true}); err != nil {
		t.Fatal(err)
	}

	// Default Layer-1 must exclude .cursor/skills/ and docs/*.md on a normal code task.
	pktL1, err := Build(context.Background(), Options{
		Repo:   root,
		Task:   "Fix billing invoice step calculation",
		Budget: 4000,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range pktL1.FilesToEdit {
		if isNonCodeDocOrSkill(f.Path) {
			t.Fatalf("unexpected doc/skill file in default Edit Targets: %s", f.Path)
		}
	}

	// -verify fallback must cap Edit Targets at <= 3 tightest non-doc code files.
	var warn bytes.Buffer
	pktFB, err := Build(context.Background(), Options{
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
	if len(pktFB.FilesToEdit) == 0 || len(pktFB.FilesToEdit) > 3 {
		t.Fatalf("expected 1..3 fallback Edit Targets, got %d (%+v)", len(pktFB.FilesToEdit), pktFB.FilesToEdit)
	}
	for _, f := range pktFB.FilesToEdit {
		if isNonCodeDocOrSkill(f.Path) {
			t.Fatalf("unexpected doc/skill file in fallback Edit Targets: %s", f.Path)
		}
	}

	// When task explicitly mentions docs/markdown, doc files are allowed.
	pktDocs, err := Build(context.Background(), Options{
		Repo:   root,
		Task:   "Update billing markdown docs in docs/billing.md",
		Budget: 4000,
	})
	if err != nil {
		t.Fatal(err)
	}
	foundDoc := false
	for _, f := range pktDocs.FilesToEdit {
		if f.Path == "docs/billing.md" {
			foundDoc = true
		}
	}
	if !foundDoc {
		t.Fatalf("expected docs/billing.md when task explicitly mentions docs, got %+v", pktDocs.FilesToEdit)
	}
}

func TestNewFilesParsingRenderingAndNonFallbackAcceptance(t *testing.T) {
	srcSet := map[string]bool{"app/existing.py": true}
	raw := "{\"edit\": [], \"read_only\": [\"app/existing.py\"], \"new_files\": [{\"path\": \"./app/new_worker.py\", \"reason\": \"standalone worker module\"}, {\"path\": \"app/existing.py\", \"reason\": \"already exists\"}, {\"path\": \"../escape.py\", \"reason\": \"bad\"}]}"
	parsed, err := parseStage2Result(raw, srcSet, nil)
	if err != nil {
		t.Fatalf("parseStage2Result error: %v", err)
	}
	if len(parsed.Edit) != 0 {
		t.Fatalf("expected empty edit, got %+v", parsed.Edit)
	}
	if len(parsed.NewFiles) != 1 || parsed.NewFiles[0].Path != "app/new_worker.py" {
		t.Fatalf("unexpected NewFiles: %+v", parsed.NewFiles)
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
	mustWrite("app/existing.py", "def run_job():\n    return True\n")
	outDir := filepath.Join(root, ".cc")
	if err := initproj.Run(context.Background(), root, initproj.Options{Out: outDir, NoSummarize: true, NoCBM: true}); err != nil {
		t.Fatal(err)
	}

	mock := &seqStubLLM{responses: []string{
		"{\"grep_terms\": [\"run_job\"], \"target_modules\": [\"app\"]}",
		"{\"edit\": [], \"read_only\": [\"app/existing.py\"], \"new_files\": [{\"path\": \"app/new_worker.py\", \"reason\": \"new standalone CLI worker\"}]}",
	}}
	var warn bytes.Buffer
	pkt, err := Build(context.Background(), Options{
		Repo:         root,
		Task:         "Add a new standalone worker module app/new_worker.py",
		Budget:       4000,
		Verify:       true,
		VerifyClient: mock,
		Warn:         &warn,
	})
	if err != nil {
		t.Fatalf("Build(-verify) with new_files only failed: %v", err)
	}
	if strings.Contains(warn.String(), "falling back") {
		t.Fatalf("new_files-only response must NOT trigger Layer-1 fallback, got warn: %q", warn.String())
	}
	if len(pkt.FilesToEdit) != 0 {
		t.Fatalf("expected 0 existing FilesToEdit, got %+v", pkt.FilesToEdit)
	}
	if len(pkt.NewFiles) != 1 || pkt.NewFiles[0].Path != "app/new_worker.py" {
		t.Fatalf("expected NewFiles [app/new_worker.py], got %+v", pkt.NewFiles)
	}

	md, err := Render(pkt, FormatOpenSpec)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(md, "## Files to Create") || !strings.Contains(md, "app/new_worker.py") {
		t.Fatalf("expected Markdown '## Files to Create' section, got:\n%s", md)
	}

	js, err := Render(pkt, FormatJSON)
	if err != nil {
		t.Fatal(err)
	}
	var decoded SpecPacket
	if err := json.Unmarshal([]byte(js), &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.NewFiles) != 1 || decoded.NewFiles[0].Path != "app/new_worker.py" {
		t.Fatalf("expected new_files in JSON output, got %+v", decoded.NewFiles)
	}
}
