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
	res, err := parseStage2Result(raw, srcSet, nil)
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
		`"edit":[{"i":1,"reason":"short"}]`,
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

func TestIsRetryableStage2Err(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{name: "deadline exceeded", err: context.DeadlineExceeded, want: true},
		{name: "wrapped timeout", err: fmt.Errorf("opencode run failed: %w", context.DeadlineExceeded), want: true},
		{name: "empty text output", err: errors.New("opencode returned empty text output"), want: true},
		{name: "unrelated error", err: errors.New("backend unavailable"), want: false},
		{name: "nil error", err: nil, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isRetryableStage2Err(tc.err); got != tc.want {
				t.Fatalf("isRetryableStage2Err(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestHybridVerifyRetriesStage2OnEmptyOutputWithHalfSnippets(t *testing.T) {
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
				return llm.Response{}, errors.New("opencode returned empty text output")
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
		t.Fatalf("expected 3 calls (Stage 1 + Stage 2 empty + Stage 2 retry), got %d", len(stub.prompts))
	}
	if len(stub.prompts[2]) >= len(stub.prompts[1]) {
		t.Fatalf("expected retry prompt (%d chars) to be shorter than initial Stage 2 prompt (%d chars)", len(stub.prompts[2]), len(stub.prompts[1]))
	}
	if !strings.Contains(warn.String(), "retrying once with half-length snippets") {
		t.Fatalf("expected empty-output retry warning, got %q", warn.String())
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

func TestParseStage2LeanIndexJSON(t *testing.T) {
	srcSet := map[string]bool{"app/roles.py": true, "app/routes.py": true, "app/service.py": true}
	pool := []string{"app/roles.py", "app/routes.py", "app/service.py"}
	raw := `{"edit":[{"i":1,"reason":"country filter drops roles"},{"i":3,"reason":"service helper"}],"read_only":[2],"new_files":[]}`
	res, err := parseStage2Result(raw, srcSet, pool)
	if err != nil {
		t.Fatalf("parseStage2Result error: %v", err)
	}
	if len(res.Edit) != 2 || res.Edit[0].Path != "app/roles.py" || res.Edit[1].Path != "app/service.py" {
		t.Fatalf("unexpected Edit: %+v", res.Edit)
	}
	if res.Edit[0].Reason != "country filter drops roles" {
		t.Fatalf("expected brief reason, got %q", res.Edit[0].Reason)
	}
	if len(res.ReadOnly) != 1 || res.ReadOnly[0] != "app/routes.py" {
		t.Fatalf("unexpected ReadOnly: %+v", res.ReadOnly)
	}

	long := `{"edit":[{"path":"app/roles.py","reason":"This is a very long verbose sentence that should be clipped. Extra prose follows."}],"read_only":["app/routes.py"]}`
	clipped, err := parseStage2Result(long, srcSet, pool)
	if err != nil {
		t.Fatal(err)
	}
	if clipped.Edit[0].Reason != "This is a very long verbose sentence that should be clipped" {
		t.Fatalf("expected clipped reason, got %q", clipped.Edit[0].Reason)
	}
}

func TestPairTestToSourceAndPoolInjection(t *testing.T) {
	srcSet := map[string]bool{
		"app/company_roles.py": true,
		"pkg/foo.go":           true,
		"clients/src/main/java/org/apache/kafka/Foo.java": true,
	}
	if got := pairTestToSource("tests/test_company_roles.py", srcSet); got != "app/company_roles.py" {
		t.Fatalf("python pair=%q", got)
	}
	if got := pairTestToSource("pkg/foo_test.go", srcSet); got != "pkg/foo.go" {
		t.Fatalf("go pair=%q", got)
	}
	if got := pairTestToSource("clients/src/test/java/org/apache/kafka/FooTest.java", srcSet); got != "clients/src/main/java/org/apache/kafka/Foo.java" {
		t.Fatalf("java pair=%q", got)
	}
	if !isTestFile("clients/src/test/java/org/apache/kafka/FooTest.java") || !isTestFile("pkg/foo_test.go") {
		t.Fatalf("expected Java/Go tests to be classified as tests")
	}

	pool := injectPairedSources("Fix FooTest.java failure", []string{"app/company_roles.py"}, []string{"clients/src/test/java/org/apache/kafka/FooTest.java"}, srcSet, 36)
	if len(pool) == 0 || pool[0] != "clients/src/main/java/org/apache/kafka/Foo.java" {
		t.Fatalf("expected paired production source at pool head, got %v", pool)
	}

	srcSetTest := map[string]bool{"app/company_roles.py": true}
	res, err := parseStage2Result(`{"edit":[{"path":"tests/test_company_roles.py","reason":"failing test"}],"read_only":[]}`, srcSetTest, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Edit) != 1 || res.Edit[0].Path != "app/company_roles.py" {
		t.Fatalf("expected test path remapped to production source, got %+v", res.Edit)
	}
}

func TestExtractEvidenceSnippetKeepsHandlerSignatures(t *testing.T) {
	root := t.TempDir()
	var body strings.Builder
	body.WriteString("from web.services import job_service\n")
	body.WriteString("@router.get(\"/api/jobs/<slug>\")\n")
	body.WriteString("def job_detail(slug):\n")
	body.WriteString("    return job_service.get_job(slug)\n")
	for i := 0; i < 80; i++ {
		fmt.Fprintf(&body, "NOISE_LINE_%02d = %d\n", i, i)
	}
	body.WriteString("UNIQUE_GREP_HIT = True\n")
	p := filepath.Join(root, "job_pages.py")
	if err := os.WriteFile(p, []byte(body.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	snip := extractEvidenceSnippet(root, "job_pages.py", []grepHit{{Line: 85, Term: "UNIQUE_GREP_HIT", Text: "UNIQUE_GREP_HIT = True"}}, nil, tokenizeText("job detail"), 12, 400)
	if !strings.Contains(snip, "signatures:") || !strings.Contains(snip, "def job_detail") || !strings.Contains(snip, "@router.get") {
		t.Fatalf("expected handler signatures inside snippet budget, got:\n%s", snip)
	}
}

func TestBuildStage2DossiersParallelPreservesOrder(t *testing.T) {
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
	pool := []string{"app/routes.py", "app/service.py", "app/repo.py"}
	mustWrite("app/routes.py", "@router.get(\"/api/jobs\")\ndef list_jobs():\n    return job_service.list_jobs()\n")
	mustWrite("app/service.py", "def list_jobs():\n    return job_repo.list_jobs()\n")
	mustWrite("app/repo.py", "def list_jobs():\n    return []\n")
	poolSet := map[string]bool{"app/routes.py": true, "app/service.py": true, "app/repo.py": true}
	graph := FlowGraph{
		Imports: map[string][]string{
			"app/routes.py":  {"app/service.py"},
			"app/service.py": {"app/repo.py"},
		},
	}
	dossiers := buildStage2Dossiers(root, pool, poolSet, SurfaceManifest{}, graph, nil, nil, tokenizeText("list jobs"), 36, 1600)
	if len(dossiers) != 3 {
		t.Fatalf("expected 3 dossiers, got %d", len(dossiers))
	}
	for i, f := range pool {
		want := fmt.Sprintf("=== [%d] %s ", i+1, f)
		if !strings.HasPrefix(dossiers[i], want) {
			t.Fatalf("dossier %d out of order: %q", i, dossiers[i])
		}
		if !strings.Contains(dossiers[i], "signatures:") || !strings.Contains(dossiers[i], "def list_jobs") {
			t.Fatalf("expected service/handler signatures in dossier %s:\n%s", f, dossiers[i])
		}
	}
}

func TestHybridVerifyPairsMentionedTestAndKeepsVerification(t *testing.T) {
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
	mustWrite("app/company_roles.py", "def load_board_company_roles(slug, country=None):\n    return []\n")
	mustWrite("tests/test_company_roles.py", "from app.company_roles import load_board_company_roles\ndef test_ok(): assert load_board_company_roles('x') == []\n")
	outDir := filepath.Join(root, ".cc")
	if err := initproj.Run(context.Background(), root, initproj.Options{Out: outDir, NoSummarize: true, NoCBM: true}); err != nil {
		t.Fatal(err)
	}

	mock := &seqStubLLM{responses: []string{
		`{"grep_terms": ["load_board_company_roles"], "target_modules": ["app"]}`,
		`{"edit":[{"i":1,"reason":"country filter"}],"read_only":[]}`,
	}}
	pkt, err := Build(context.Background(), Options{
		Repo:         root,
		Task:         "Failing tests/test_company_roles.py: company page shows 0 open roles",
		Budget:       4000,
		Verify:       true,
		VerifyClient: mock,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(pkt.FilesToEdit) != 1 || pkt.FilesToEdit[0].Path != "app/company_roles.py" {
		t.Fatalf("expected production source Edit Target, got %+v", pkt.FilesToEdit)
	}
	for _, f := range pkt.FilesToEdit {
		if isTestFile(f.Path) {
			t.Fatalf("test file polluted Edit Targets: %s", f.Path)
		}
	}
	foundTest := false
	for _, tpath := range pkt.Tests {
		if tpath == "tests/test_company_roles.py" {
			foundTest = true
		}
	}
	foundVerify := false
	for _, v := range pkt.Verification {
		if strings.Contains(v.Command, "tests/test_company_roles.py") {
			foundVerify = true
		}
	}
	if !foundTest && !foundVerify {
		t.Fatalf("expected paired test in Tests/Verification, tests=%v verify=%+v", pkt.Tests, pkt.Verification)
	}
}

func TestHybridVerifyTwoHopChainSurfacesStage1Candidate(t *testing.T) {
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
	mustWrite("app/handler.py", "def render_handler():\n    return \"page.html\"\n")
	mustWrite("app/page.html", "<!doctype html>\n<link rel=\"stylesheet\" href=\"page.css\">\n")
	mustWrite("app/page.css", ".page { color: blue; }\n")

	outDir := filepath.Join(root, ".cc")
	if err := initproj.Run(context.Background(), root, initproj.Options{Out: outDir, NoSummarize: true, NoCBM: true}); err != nil {
		t.Fatal(err)
	}

	stub := &recordingStubLLM{
		fn: func(call int, _ llm.Request) (llm.Response, error) {
			switch call {
			case 1:
				return llm.Response{Text: `{"grep_terms": ["render_handler"], "target_modules": ["app"]}`}, nil
			default:
				return llm.Response{Text: `{"edit": [{"path": "app/handler.py", "symbol": "render_handler", "reason": "handler renders the page"}], "read_only": ["app/page.css"]}`}, nil
			}
		},
	}
	pkt, err := Build(context.Background(), Options{
		Repo:         root,
		Task:         "Update render_handler page layout",
		Budget:       4000,
		Verify:       true,
		VerifyClient: stub,
	})
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	if len(stub.prompts) != 2 {
		t.Fatalf("expected 2 LLM calls, got %d", len(stub.prompts))
	}
	if !strings.Contains(stub.prompts[1], "app/page.css") {
		t.Fatalf("expected 2-hop app/page.css in Stage-1 candidate pool, Stage-2 prompt:\n%s", stub.prompts[1])
	}
	if len(pkt.FilesToEdit) != 1 || pkt.FilesToEdit[0].Path != "app/handler.py" {
		t.Fatalf("expected only Stage-2 edit app/handler.py, got %+v", pkt.FilesToEdit)
	}
}

func TestStage1PromptIncludesMatchedErrorStrings(t *testing.T) {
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
	mustWrite("app/board_service.py", "def list_boards():\n    return []\n")
	mustWrite("proxy/client.go", "package proxy\nimport \"fmt\"\nfunc read(n int) error {\n    return fmt.Errorf(\"response body exceeds %d MiB\", n)\n}\n")

	outDir := filepath.Join(root, ".cc")
	if err := initproj.Run(context.Background(), root, initproj.Options{Out: outDir, NoSummarize: true, NoCBM: true}); err != nil {
		t.Fatal(err)
	}

	run := func(task string) []string {
		stub := &recordingStubLLM{fn: func(call int, _ llm.Request) (llm.Response, error) {
			if call == 1 {
				return llm.Response{Text: `{"grep_terms":["boards"],"target_modules":["app","proxy"]}`}, nil
			}
			return llm.Response{Text: `{"edit":[{"path":"proxy/client.go","reason":"response limit"}],"read_only":[]}`}, nil
		}}
		if _, err := Build(context.Background(), Options{
			Repo:         root,
			Task:         task,
			Budget:       4000,
			Verify:       true,
			VerifyClient: stub,
		}); err != nil {
			t.Fatal(err)
		}
		return stub.prompts
	}

	matchedPrompts := run("large boards fail with response body exceeds 8 MiB")
	if len(matchedPrompts) < 2 {
		t.Fatalf("expected Stage 1 + Stage 2 prompts, got %d", len(matchedPrompts))
	}
	wantHint := `proxy/client.go [matched errors: "response body exceeds %d MiB"]`
	if !strings.Contains(matchedPrompts[0], wantHint) {
		t.Fatalf("Stage-1 prompt missing matched error hint %q:\n%s", wantHint, matchedPrompts[0])
	}
	if !strings.Contains(matchedPrompts[1], wantHint) {
		t.Fatalf("Stage-2 candidate prompt missing matched error hint %q:\n%s", wantHint, matchedPrompts[1])
	}

	unmatchedPrompts := run("Update boards list layout")
	if strings.Contains(unmatchedPrompts[0], "matched errors") {
		t.Fatalf("Stage-1 prompt should omit matched error hint when no error strings match:\n%s", unmatchedPrompts[0])
	}
	if strings.Contains(unmatchedPrompts[1], "matched errors") {
		t.Fatalf("Stage-2 candidate prompt should omit matched error hint when no error strings match:\n%s", unmatchedPrompts[1])
	}
}

func TestVerifyFallbackPreservesErrorStringTopRank(t *testing.T) {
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
	mustWrite("app/board_service.py", "def list_boards():\n    return []\n")
	mustWrite("app/board_routes.py", "from app.board_service import list_boards\ndef boards():\n    return list_boards()\n")
	mustWrite("proxy/client.go", "package proxy\nimport \"fmt\"\nfunc read(n int) error {\n    return fmt.Errorf(\"response body exceeds %d MiB\", n)\n}\n")

	outDir := filepath.Join(root, ".cc")
	if err := initproj.Run(context.Background(), root, initproj.Options{Out: outDir, NoSummarize: true, NoCBM: true}); err != nil {
		t.Fatal(err)
	}

	task := "board service fails with response body exceeds 8 MiB"
	base, err := Build(context.Background(), Options{Repo: root, Task: task, Budget: 4000})
	if err != nil {
		t.Fatal(err)
	}
	if len(base.FilesToEdit) == 0 || base.FilesToEdit[0].Path != "proxy/client.go" {
		t.Fatalf("expected proxy/client.go as #1 Layer-1 candidate, got %+v", base.FilesToEdit)
	}

	failStub := &seqStubLLM{err: errors.New("backend unavailable")}
	var warn bytes.Buffer
	fallback, err := Build(context.Background(), Options{
		Repo:         root,
		Task:         task,
		Budget:       4000,
		Verify:       true,
		VerifyClient: failStub,
		Warn:         &warn,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(fallback.FilesToEdit) == 0 || fallback.FilesToEdit[0].Path != "proxy/client.go" {
		t.Fatalf("expected fallback to preserve error-string #1 proxy/client.go, got %+v", fallback.FilesToEdit)
	}
	if !strings.Contains(warn.String(), "falling back to Layer-1") {
		t.Fatalf("expected fallback warning, got %q", warn.String())
	}
}
