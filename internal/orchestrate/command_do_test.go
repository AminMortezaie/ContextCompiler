package orchestrate

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aminmortezaie/contextcompiler/internal/fieldlog"
	"github.com/aminmortezaie/contextcompiler/internal/initproj"
)

func clearOpenCodeEnv(t *testing.T) {
	t.Helper()
	t.Setenv("OPENCODE_BASE_URL", "")
	t.Setenv("OPENCODE_API_KEY", "")
	t.Setenv("OPENCODE_API_KEY_3", "")
}

func copyFixture(t *testing.T, src string) string {
	t.Helper()
	dst := t.TempDir()
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		return os.WriteFile(target, b, info.Mode())
	})
	if err != nil {
		t.Fatal(err)
	}
	return dst
}

func writeDraft(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "draft.json")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

const oneSubtaskDraft = `{"subtasks":[{"id":"t1","description":"edit main","target_files":["main.go"],"est_tokens":100}],"est_single_tokens":1000}`

func TestDoOfflineEndToEnd(t *testing.T) {
	clearOpenCodeEnv(t)
	repo := copyFixture(t, filepath.Join("..", "initproj", "testdata", "repo1"))
	log := filepath.Join(t.TempDir(), "log.jsonl")

	var gotContext string
	plan := func(_ context.Context, task, contextText string) (PlanDraft, error) {
		if task != "fix main" {
			t.Fatalf("task=%q", task)
		}
		gotContext = contextText
		return PlanDraft{
			Subtasks:        []Subtask{{ID: "t1", Description: "edit main", TargetFiles: []string{"main.go"}, EstTokens: 100}},
			EstSingleTokens: intPtr(1000),
		}, nil
	}
	cost, in, out := 0.01, 100, 20
	runner := funcRunner(func(context.Context, TaskRequest) (TaskResult, error) {
		return TaskResult{Result: "pass", TokensIn: &in, TokensOut: &out, CostUSD: &cost}, nil
	})

	var stdout, stderr bytes.Buffer
	code := commandDo([]string{
		"fix main", "--repo", repo, "--log", log, "--pricing", prices,
		"--worker-model", "opencode-go/deepseek-v4.1-flash", "--agent-overhead-tokens", "100",
	}, &stdout, &stderr, plan, runner)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	if _, err := os.Stat(filepath.Join(repo, ".cc", "context.json")); err != nil {
		t.Fatalf("context.json missing: %v", err)
	}
	if !strings.Contains(gotContext, "module:") {
		t.Fatalf("planner context not compiled from modules: %q", gotContext)
	}
	outText := stdout.String()
	for _, want := range []string{"actual", "claude-sonnet-5.5", "savings"} {
		if !strings.Contains(outText, want) {
			t.Fatalf("stdout missing %q: %s", want, outText)
		}
	}

	rows := readLog(t, log)
	passes := 0
	for _, row := range rows {
		if row["item"] == "t1" && row["result"] == "pass" {
			passes++
		}
	}
	if passes != 1 {
		t.Fatalf("t1 pass rows=%d want 1", passes)
	}
}

func TestDoResolvesRelativeRepoAndDir(t *testing.T) {
	clearOpenCodeEnv(t)
	repo := copyFixture(t, filepath.Join("..", "initproj", "testdata", "repo1"))
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	rel, err := filepath.Rel(cwd, repo)
	if err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(t.TempDir(), "log.jsonl")

	plan := func(context.Context, string, string) (PlanDraft, error) {
		return PlanDraft{
			Subtasks:        []Subtask{{ID: "t1", Description: "edit main", TargetFiles: []string{"main.go"}, EstTokens: 100}},
			EstSingleTokens: intPtr(1000),
		}, nil
	}
	var gotDir string
	runner := funcRunner(func(_ context.Context, req TaskRequest) (TaskResult, error) {
		gotDir = req.Dir
		return TaskResult{Result: "pass"}, nil
	})

	var stdout, stderr bytes.Buffer
	code := commandDo([]string{
		"fix main", "--repo", rel, "--dir", rel, "--log", log, "--pricing", prices,
	}, &stdout, &stderr, plan, runner)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	if !filepath.IsAbs(gotDir) {
		t.Fatalf("runner dir=%q must be absolute", gotDir)
	}
	if gotDir != repo {
		t.Fatalf("runner dir=%q want=%q", gotDir, repo)
	}
}

func TestDoReinitWhenStale(t *testing.T) {
	clearOpenCodeEnv(t)
	repo := copyFixture(t, filepath.Join("..", "initproj", "testdata", "repo1"))
	draft := writeDraft(t, oneSubtaskDraft)
	log := filepath.Join(t.TempDir(), "log.jsonl")
	args := []string{"fix main", "--repo", repo, "--draft", draft, "--dry-run", "--log", log, "--pricing", prices}

	var stdout, stderr bytes.Buffer
	if code := commandDo(args, &stdout, &stderr, nil, nil); code != 0 {
		t.Fatalf("first exit=%d stderr=%s", code, stderr.String())
	}
	first := contextHash(t, repo, "main.go")

	if err := os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\n\n// changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	if code := commandDo(args, &stdout, &stderr, nil, nil); code != 0 {
		t.Fatalf("second exit=%d stderr=%s", code, stderr.String())
	}
	second := contextHash(t, repo, "main.go")
	if first == second {
		t.Fatal("context.json was not refreshed after the file changed")
	}
}

func TestDoDryRunNoRunner(t *testing.T) {
	clearOpenCodeEnv(t)
	repo := copyFixture(t, filepath.Join("..", "initproj", "testdata", "repo1"))
	draft := writeDraft(t, oneSubtaskDraft)
	log := filepath.Join(t.TempDir(), "log.jsonl")
	runner := funcRunner(func(context.Context, TaskRequest) (TaskResult, error) {
		t.Fatal("runner must not be called in dry-run")
		return TaskResult{}, nil
	})
	var stdout, stderr bytes.Buffer
	code := commandDo([]string{
		"fix main", "--repo", repo, "--draft", draft, "--dry-run", "--log", log, "--pricing", prices,
	}, &stdout, &stderr, nil, runner)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "dry-run subtask=t1") {
		t.Fatalf("stdout=%q", out)
	}
	if !strings.Contains(out, "estimate (dry-run): single $") {
		t.Fatalf("dry-run must print labelled estimates: %s", out)
	}
	if strings.Contains(out, "session export") {
		t.Fatalf("dry-run must not print the export note: %s", out)
	}
	if strings.Contains(out, "actual:") {
		t.Fatalf("dry-run must not print a bogus actual total: %s", out)
	}
}

func TestPrintCostReportFallbackUsesActualTokensAtModelRate(t *testing.T) {
	table := testTable(t)
	tokensIn := 1_000_000
	est := 5000
	rows := []fieldlog.Record{{
		Item: "t1", Model: "opencode-go/deepseek-v4.1-flash",
		TokensIn: &tokensIn, EstTokens: &est,
	}}

	var buf bytes.Buffer
	printCostReport(&buf, &Spec{}, rows, table, fieldlog.DefaultBaselineModel, false, false)
	out := buf.String()
	if !strings.Contains(out, "actual: $0.150000 (1000000 in / 0 out tokens)") {
		t.Fatalf("fallback must price the printed tokens at the model rate: %s", out)
	}
	if !strings.Contains(out, "each attempt's tokens") {
		t.Fatalf("missing fallback note: %s", out)
	}
}

func TestPrintCostReportFallbackUsesEstimateOnlyWithoutTokens(t *testing.T) {
	table := testTable(t)
	est := 1_000_000
	rows := []fieldlog.Record{{
		Item: "t1", Model: "opencode-go/deepseek-v4.1-flash", EstTokens: &est,
	}}

	var buf bytes.Buffer
	printCostReport(&buf, &Spec{}, rows, table, fieldlog.DefaultBaselineModel, false, false)
	out := buf.String()
	if !strings.Contains(out, "actual: $0.150000 (0 in / 0 out tokens)") {
		t.Fatalf("estimate-only fallback must price EstTokens: %s", out)
	}
}

func TestDoPipelineCostIncludesInitRow(t *testing.T) {
	clearOpenCodeEnv(t)
	src, err := filepath.Abs(filepath.Join("..", "initproj", "testdata", "repo1"))
	if err != nil {
		t.Fatal(err)
	}
	pricePath, err := filepath.Abs(prices)
	if err != nil {
		t.Fatal(err)
	}
	repo := copyFixture(t, src)
	draft := writeDraft(t, oneSubtaskDraft)
	log := filepath.Join(t.TempDir(), "log.jsonl")

	// initproj resolves pricing from configs/pricing.json relative to cwd.
	work := t.TempDir()
	if err := os.MkdirAll(filepath.Join(work, "configs"), 0o755); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(pricePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "configs", "pricing.json"), body, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(work)

	cost, in, out := 0.01, 100, 20
	runner := funcRunner(func(context.Context, TaskRequest) (TaskResult, error) {
		return TaskResult{Result: "pass", TokensIn: &in, TokensOut: &out, CostUSD: &cost}, nil
	})
	var stdout, stderr bytes.Buffer
	code := commandDo([]string{
		"fix main", "--repo", repo, "--draft", draft, "--log", log, "--pricing", pricePath,
	}, &stdout, &stderr, nil, runner)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}

	rows := readLog(t, log)
	var wantBaseline float64
	initRows := 0
	for _, row := range rows {
		if row["item"] == "cc-init" {
			initRows++
		}
		if base, ok := row["baseline"].(map[string]any); ok {
			if c, ok := base["est_cost_usd"].(float64); ok {
				wantBaseline += c
			}
		}
	}
	if initRows != 1 {
		t.Fatalf("cc-init rows=%d want 1", initRows)
	}
	if wantBaseline <= 0 {
		t.Fatalf("init baseline was not priced; rows=%v", rows)
	}

	text := stdout.String()
	if !strings.Contains(text, "init: $") {
		t.Fatalf("stdout missing init stage line: %s", text)
	}
	if !strings.Contains(text, fmt.Sprintf("actual: $%.6f", cost)) {
		t.Fatalf("actual must include worker+init: %s", text)
	}
	if !strings.Contains(text, fmt.Sprintf("Sonnet baseline: $%.6f", wantBaseline)) {
		t.Fatalf("baseline must include the init row: want $%.6f\n%s", wantBaseline, text)
	}
}

func contextHash(t *testing.T, repo, path string) string {
	t.Helper()
	cf, err := initproj.ReadContext(filepath.Join(repo, ".cc", "context.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range cf.Files {
		if f.Path == path {
			return f.Hash
		}
	}
	t.Fatalf("file %q not in context", path)
	return ""
}
