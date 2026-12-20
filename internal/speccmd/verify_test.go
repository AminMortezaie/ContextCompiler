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
	"github.com/aminmortezaie/contextcompiler/internal/llm"
	"github.com/aminmortezaie/contextcompiler/internal/state"
)

type seqStubLLM struct {
	responses []string
	err       error
	calls     int
}

func (s *seqStubLLM) Name() string { return "stub-verify" }

func (s *seqStubLLM) Generate(_ context.Context, _ llm.Request) (llm.Response, error) {
	s.calls++
	if s.err != nil {
		return llm.Response{}, s.err
	}
	idx := s.calls - 1
	if idx >= len(s.responses) {
		idx = len(s.responses) - 1
	}
	return llm.Response{Text: s.responses[idx]}, nil
}

func TestMergeRecallPoolMonotonicQuotas(t *testing.T) {
	mk := func(prefix string, n int) []string {
		out := make([]string, n)
		for i := 0; i < n; i++ {
			out[i] = fmt.Sprintf("%s_%d.py", prefix, i)
		}
		return out
	}
	channels := map[string][]string{
		"ChA_cc":        mk("a", 12),
		"ChB_grep":      mk("b", 12),
		"ChC_mod":       mk("c", 12),
		"ChD_1hop":      mk("d", 12),
		"ChE_http_flow": mk("e", 10),
		"ChF_cochange":  mk("f", 8),
	}
	pool := mergeRecallPool(channels, maxVerifyPool)
	if len(pool) != maxVerifyPool {
		t.Fatalf("pool len=%d, want %d", len(pool), maxVerifyPool)
	}
	inPool := make(map[string]bool, len(pool))
	for _, f := range pool {
		inPool[f] = true
	}
	// Every channel must retain its top unique files without crowding.
	for _, want := range []string{"a_0.py", "a_4.py", "b_0.py", "b_6.py", "c_0.py", "c_4.py", "d_0.py", "d_6.py", "e_0.py", "e_5.py", "f_0.py", "f_5.py"} {
		if !inPool[want] {
			t.Fatalf("expected %s in 36-file recall union, missing", want)
		}
	}
}

func TestParseStage2ResultSanitizesPaths(t *testing.T) {
	srcSet := map[string]bool{"app/roles.py": true, "app/routes.py": true}
	raw := "```json\n{\"edit\": [{\"path\": \"./app/roles.py\", \"symbol\": \"load_roles()\", \"reason\": \"filters wrong country\"}, {\"path\": \"hallucinated/ghost.py\", \"symbol\": \"x\", \"reason\": \"fake\"}], \"read_only\": [\"app/routes.py\", \"nope.py\"]}\n```"
	res, err := parseStage2Result(raw, srcSet)
	if err != nil {
		t.Fatalf("parseStage2Result error: %v", err)
	}
	if len(res.Edit) != 1 || res.Edit[0].Path != "app/roles.py" {
		t.Fatalf("unexpected Edit: %+v", res.Edit)
	}
	if len(res.ReadOnly) != 1 || res.ReadOnly[0] != "app/routes.py" {
		t.Fatalf("unexpected ReadOnly: %+v", res.ReadOnly)
	}
}

func TestHybridVerifyEndToEndAndGracefulFallback(t *testing.T) {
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
	mustWrite("pyproject.toml", "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n")
	mustWrite("app/company_roles.py", "def load_board_company_roles(slug, country=None):\n    # VERIFIED_BODY_MARKER\n    return []\n")
	mustWrite("app/routes.py", "from app.company_roles import load_board_company_roles\ndef get_company(slug):\n    return load_board_company_roles(slug)\n")
	mustWrite("static/noise.js", "export function noise() { return 1; }\n")
	mustWrite("tests/test_company_roles.py", "from app.company_roles import load_board_company_roles\ndef test_ok(): assert load_board_company_roles(\"x\") == []\n")

	outDir := filepath.Join(root, ".cc")
	if err := initproj.Run(context.Background(), root, initproj.Options{Out: outDir, NoSummarize: true, NoCBM: true}); err != nil {
		t.Fatal(err)
	}
	if err := initproj.WriteSymbols(outDir, []state.Symbol{
		{Name: "load_board_company_roles", Kind: "Function", File: "app/company_roles.py", StartLine: 1, EndLine: 3},
	}, nil); err != nil {
		t.Fatal(err)
	}

	// Happy path: Stage 1 + Stage 2 isolate app/company_roles.py as Edit Target, app/routes.py as Read-Only.
	mock := &seqStubLLM{responses: []string{
		`{"grep_terms": ["load_board_company_roles"], "target_modules": ["app"]}`,
		`{"edit": [{"path": "app/company_roles.py", "symbol": "load_board_company_roles", "reason": "country filter drops open roles"}], "read_only": ["app/routes.py"]}`,
	}}
	var warn bytes.Buffer
	pkt, err := Build(context.Background(), Options{
		Repo:         root,
		Task:         "Company page shows 0 open roles when filtered by country",
		Budget:       4000,
		Verify:       true,
		VerifyClient: mock,
		Warn:         &warn,
	})
	if err != nil {
		t.Fatalf("Build(-verify) failed: %v", err)
	}
	if mock.calls != 2 {
		t.Fatalf("expected 2 LLM calls (Stage 1 + Stage 2), got %d", mock.calls)
	}
	if len(pkt.FilesToEdit) != 1 || pkt.FilesToEdit[0].Path != "app/company_roles.py" {
		t.Fatalf("expected verified Edit Target app/company_roles.py only, got %+v", pkt.FilesToEdit)
	}
	if len(pkt.ReadOnlyFiles) != 1 || pkt.ReadOnlyFiles[0].Path != "app/routes.py" {
		t.Fatalf("expected verified ReadOnly app/routes.py, got %+v", pkt.ReadOnlyFiles)
	}
	if !strings.Contains(pkt.SurgicalContext, "VERIFIED_BODY_MARKER") {
		t.Fatalf("expected full body of verified Edit Target in SurgicalContext")
	}
	for _, v := range pkt.Verification {
		if strings.Contains(v.Command, "node --check") {
			t.Fatalf("unexpected JS verification on Python-only verified Edit Target: %+v", pkt.Verification)
		}
	}

	// Failure path: LLM errors must warn cleanly and fall back to Layer-1 deterministic spec.
	warn.Reset()
	failMock := &seqStubLLM{err: errors.New("backend unavailable")}
	pktFallback, err := Build(context.Background(), Options{
		Repo:         root,
		Task:         "Company page shows 0 open roles when filtered by country",
		Budget:       4000,
		Verify:       true,
		VerifyClient: failMock,
		Warn:         &warn,
	})
	if err != nil {
		t.Fatalf("Build fallback failed: %v", err)
	}
	if len(pktFallback.FilesToEdit) == 0 {
		t.Fatalf("expected Layer-1 fallback Edit Targets, got empty")
	}
	if !strings.Contains(warn.String(), "falling back to Layer-1") {
		t.Fatalf("expected fallback warning on stderr, got %q", warn.String())
	}
}

type recordingStubLLM struct {
	prompts []string
	fn      func(call int, req llm.Request) (llm.Response, error)
}

func (r *recordingStubLLM) Name() string { return "recording-stub" }

func (r *recordingStubLLM) Generate(_ context.Context, req llm.Request) (llm.Response, error) {
	r.prompts = append(r.prompts, req.Prompt)
	return r.fn(len(r.prompts), req)
}

func TestStage2PromptEnforcesSharedHelperRootCause(t *testing.T) {
	p := buildStage2Prompt("Badge date shows [object Object]", "surfaces", []string{"=== [1] static/js/utils.js ==="})
	for _, want := range []string{
		"SHARED-HELPER ROOT-CAUSE PRIORITY",
		"shared helper file MUST be placed in edit",
		"NEVER relegate the shared helper to read_only",
	} {
		if !strings.Contains(p, want) {
			t.Fatalf("Stage 2 prompt missing %q", want)
		}
	}
}

func TestHybridVerifyRetriesStage2OnTimeoutWithHalfSnippets(t *testing.T) {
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
	var longHelper strings.Builder
	longHelper.WriteString("export function formatFriendlyDate(value) {\n")
	for i := 0; i < 40; i++ {
		fmt.Fprintf(&longHelper, "export function formatFriendlyDateHelper%02d(v) { return String(v); }\n", i)
	}
	longHelper.WriteString("  return String(value);\n}\n")
	mustWrite("static/js/utils.js", longHelper.String())
	mustWrite("static/js/render.js", "import { formatFriendlyDate } from './utils.js';\nexport function renderBadge(d) { return formatFriendlyDate(d); }\n")

	outDir := filepath.Join(root, ".cc")
	if err := initproj.Run(context.Background(), root, initproj.Options{Out: outDir, NoSummarize: true, NoCBM: true}); err != nil {
		t.Fatal(err)
	}

	stub := &recordingStubLLM{
		fn: func(call int, _ llm.Request) (llm.Response, error) {
			switch call {
			case 1:
				return llm.Response{Text: `{"grep_terms": ["formatFriendlyDate"], "target_modules": ["static/js"]}`}, nil
			case 2:
				return llm.Response{}, fmt.Errorf("opencode run failed: %w", context.DeadlineExceeded)
			default:
				return llm.Response{Text: `{"edit": [{"path": "static/js/utils.js", "symbol": "formatFriendlyDate", "reason": "shared date formatter fails on object input"}], "read_only": ["static/js/render.js"]}`}, nil
			}
		},
	}
	var warn bytes.Buffer
	pkt, err := Build(context.Background(), Options{
		Repo:         root,
		Task:         "Badge date formatter renders [object Object]",
		Budget:       4000,
		Verify:       true,
		VerifyClient: stub,
		Warn:         &warn,
	})
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	if len(stub.prompts) != 3 {
		t.Fatalf("expected 3 calls (Stage 1 + Stage 2 timeout + Stage 2 retry), got %d", len(stub.prompts))
	}
	if len(stub.prompts[2]) >= len(stub.prompts[1]) {
		t.Fatalf("expected retry prompt (%d chars) to be shorter than initial Stage 2 prompt (%d chars)", len(stub.prompts[2]), len(stub.prompts[1]))
	}
	if !strings.Contains(warn.String(), "retrying once with half-length snippets") {
		t.Fatalf("expected timeout retry warning, got %q", warn.String())
	}
	if len(pkt.FilesToEdit) != 1 || pkt.FilesToEdit[0].Path != "static/js/utils.js" {
		t.Fatalf("expected static/js/utils.js after retry, got %+v", pkt.FilesToEdit)
	}
}

func TestSurfaceFlowCacheHitMissAndHeadInvalidation(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	ccDir := filepath.Join(repo, ".cc")
	if err := os.MkdirAll(ccDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v (%s)", args, err, string(out))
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

	// Non-git repo: graceful no-op (no cache file written).
	nonGit := t.TempDir()
	LoadOrBuildSurfaceAndFlow(ctx, nonGit, filepath.Join(nonGit, ".cc"), []string{"app/a.py"})
	if _, err := os.Stat(filepath.Join(nonGit, ".cc", surfaceFlowCacheFile)); err == nil {
		t.Fatalf("expected no cache file in non-git repo")
	}

	// Git repo commit 1: cold miss builds & writes HEAD-keyed cache.
	runGit("init")
	writeSrc("app/a.py", "def a(): return 1\n")
	writeSrc("app/b.py", "from app.a import a\ndef b(): return a()\n")
	runGit("add", ".")
	runGit("commit", "-m", "init")
	head1 := runGit("rev-parse", "HEAD")

	srcFiles := []string{"app/a.py", "app/b.py"}
	m1, f1 := LoadOrBuildSurfaceAndFlow(ctx, repo, ccDir, srcFiles)
	if len(f1.Imports["app/b.py"]) != 1 || f1.Imports["app/b.py"][0] != "app/a.py" {
		t.Fatalf("expected app/b.py -> app/a.py import edge, got %+v", f1.Imports)
	}
	cachePath := filepath.Join(ccDir, surfaceFlowCacheFile)
	raw1, err := os.ReadFile(cachePath)
	if err != nil {
		t.Fatalf("expected cache file at %s: %v", cachePath, err)
	}
	var c1 surfaceFlowCache
	if err := json.Unmarshal(raw1, &c1); err != nil || c1.Head != head1 || c1.Version != surfaceFlowCacheVersion {
		t.Fatalf("unexpected cache payload: err=%v head=%q want=%q ver=%d", err, c1.Head, head1, c1.Version)
	}

	// Warm hit at same HEAD: sentinel in cache proves we loaded from disk instead of recomputing.
	c1.Manifest.Summary = "CACHED_SENTINEL"
	patched, _ := json.Marshal(c1)
	if err := os.WriteFile(cachePath, patched, 0o644); err != nil {
		t.Fatal(err)
	}
	mHit, _ := LoadOrBuildSurfaceAndFlow(ctx, repo, ccDir, srcFiles)
	if mHit.Summary != "CACHED_SENTINEL" {
		t.Fatalf("expected cache hit with sentinel summary, got %q", mHit.Summary)
	}

	// Commit 2 changes HEAD: cache must auto-invalidate and refresh to head2.
	writeSrc("app/c.py", "from app.b import b\ndef c(): return b()\n")
	runGit("add", ".")
	runGit("commit", "-m", "second")
	head2 := runGit("rev-parse", "HEAD")
	if head2 == head1 {
		t.Fatalf("expected HEAD to change")
	}

	m2, f2 := LoadOrBuildSurfaceAndFlow(ctx, repo, ccDir, []string{"app/a.py", "app/b.py", "app/c.py"})
	if m2.Summary == "CACHED_SENTINEL" || m2.Summary == "" {
		t.Fatalf("expected refreshed manifest after HEAD change, got %q (prev %q)", m2.Summary, m1.Summary)
	}
	if len(f2.Imports["app/c.py"]) != 1 || f2.Imports["app/c.py"][0] != "app/b.py" {
		t.Fatalf("expected refreshed flow edge app/c.py -> app/b.py, got %+v", f2.Imports)
	}
	raw2, err := os.ReadFile(cachePath)
	if err != nil {
		t.Fatal(err)
	}
	var c2 surfaceFlowCache
	if err := json.Unmarshal(raw2, &c2); err != nil || c2.Head != head2 {
		t.Fatalf("expected refreshed cache HEAD=%q, got %q (err=%v)", head2, c2.Head, err)
	}

	// Unwritable ccDir: graceful no-op, returns valid manifest & flow without error.
	mRo, _ := LoadOrBuildSurfaceAndFlow(ctx, repo, filepath.Join(repo, "nonexistent-dir", "cc"), srcFiles)
	if len(mRo.Surfaces) == 0 {
		t.Fatalf("expected valid manifest when cache dir is missing/unwritable")
	}
}
