package orchestrate

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aminmortezaie/contextcompiler/internal/pricing"
)

var prices = filepath.Join("..", "..", "configs", "pricing.json")

func testTable(t *testing.T) *pricing.Table {
	t.Helper()
	tab, err := pricing.Load(prices)
	if err != nil {
		t.Fatal(err)
	}
	return tab
}

func TestBuildSpecSplitsWhenDisjointAndCheaper(t *testing.T) {
	draft := PlanDraft{
		Subtasks: []Subtask{
			{ID: "a", Description: "edit a", TargetFiles: []string{"a.go"}, EstTokens: 100},
			{ID: "b", Description: "edit b", TargetFiles: []string{"b.go"}, EstTokens: 100},
		},
		EstSingleTokens: intPtr(1000),
	}
	spec, err := BuildSpec(draft, SpecOptions{
		Task: "task", PlannerModel: "p", WorkerModel: "opencode-go/deepseek-v4.1-flash",
		OverheadTokens: 100, Pricing: testTable(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !spec.Split || len(spec.Subtasks) != 2 {
		t.Fatalf("expected split: %+v", spec)
	}
	if spec.EstSplitTokens != 400 || spec.EstSingleTokens != 1000 {
		t.Fatalf("tokens single=%d split=%d", spec.EstSingleTokens, spec.EstSplitTokens)
	}
}

func TestBuildSpecCollapsesOnOverlap(t *testing.T) {
	draft := PlanDraft{
		Subtasks: []Subtask{
			{ID: "a", Description: "edit", TargetFiles: []string{"x.go", "a.go"}, EstTokens: 100},
			{ID: "b", Description: "edit", TargetFiles: []string{"x.go"}, EstTokens: 100},
		},
		EstSingleTokens: intPtr(1000),
	}
	spec, err := BuildSpec(draft, SpecOptions{Task: "whole task", WorkerModel: "opencode-go/deepseek-v4.1-flash", OverheadTokens: 100, Pricing: testTable(t)})
	if err != nil {
		t.Fatal(err)
	}
	if spec.Split || len(spec.Subtasks) != 1 {
		t.Fatalf("expected one agent: %+v", spec)
	}
	if spec.Subtasks[0].ID != "t1" || spec.Subtasks[0].Description != "whole task" {
		t.Fatalf("collapsed subtask=%+v", spec.Subtasks[0])
	}
	if len(spec.Subtasks[0].TargetFiles) != 2 {
		t.Fatalf("union files=%v", spec.Subtasks[0].TargetFiles)
	}
	if !strings.Contains(spec.SplitReason, "overlap") {
		t.Fatalf("reason=%q", spec.SplitReason)
	}
}

func TestBuildSpecRequiresStrictlyCheaper(t *testing.T) {
	draft := PlanDraft{
		Subtasks: []Subtask{
			{ID: "a", Description: "a", TargetFiles: []string{"a.go"}, EstTokens: 100},
			{ID: "b", Description: "b", TargetFiles: []string{"b.go"}, EstTokens: 100},
		},
		EstSingleTokens: intPtr(300),
	}
	spec, err := BuildSpec(draft, SpecOptions{Task: "t", WorkerModel: "opencode-go/deepseek-v4.1-flash", OverheadTokens: 100, Pricing: testTable(t)})
	if err != nil {
		t.Fatal(err)
	}
	if spec.Split {
		t.Fatalf("equal cost must not split: %+v", spec)
	}
}

func TestBuildSpecNoPricingDoesNotSplit(t *testing.T) {
	draft := PlanDraft{Subtasks: []Subtask{
		{ID: "a", Description: "a", TargetFiles: []string{"a.go"}, EstTokens: 100},
		{ID: "b", Description: "b", TargetFiles: []string{"b.go"}, EstTokens: 100},
	}, EstSingleTokens: intPtr(1000)}
	spec, err := BuildSpec(draft, SpecOptions{Task: "t", WorkerModel: "m", OverheadTokens: 100})
	if err != nil {
		t.Fatal(err)
	}
	if spec.Split || !strings.Contains(spec.SplitReason, "price unavailable") {
		t.Fatalf("spec=%+v", spec)
	}
}

func TestParsePlanDraftWithProseAndFence(t *testing.T) {
	out := []byte("here is the plan:\n```json\n{\"subtasks\":[{\"id\":\"t1\",\"description\":\"d\",\"target_files\":[\"a.go\"],\"est_tokens\":5}],\"est_single_tokens\":10}\n```\n")
	d, err := ParsePlanDraft(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Subtasks) != 1 || d.EstSingleTokens == nil || *d.EstSingleTokens != 10 {
		t.Fatalf("draft=%+v", d)
	}
}

type funcRunner func(context.Context, TaskRequest) (TaskResult, error)

func (f funcRunner) RunTask(ctx context.Context, req TaskRequest) (TaskResult, error) {
	return f(ctx, req)
}

func (f funcRunner) Integrate(context.Context, TaskRequest) (int, error) { return 0, nil }

type conflictRunner struct {
	funcRunner
	conflicts int
}

func (c conflictRunner) Integrate(context.Context, TaskRequest) (int, error) {
	return c.conflicts, nil
}

func readLog(t *testing.T, path string) []map[string]any {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var rows []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if line == "" {
			continue
		}
		var row map[string]any
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			t.Fatal(err)
		}
		rows = append(rows, row)
	}
	return rows
}

func TestRunPlanLogsEveryAttemptWithFakeRunner(t *testing.T) {
	log := filepath.Join(t.TempDir(), "runs.jsonl")
	spec := &Spec{
		Task: "task", WorkerModel: "opencode-go/deepseek-v4.1-flash",
		Subtasks: []Subtask{
			{ID: "a", Description: "edit a", TargetFiles: []string{"a.go"}, EstTokens: 100},
			{ID: "b", Description: "edit b", TargetFiles: []string{"b.go"}, EstTokens: 100},
		},
	}
	var calls []TaskRequest
	runner := funcRunner(func(_ context.Context, req TaskRequest) (TaskResult, error) {
		calls = append(calls, req)
		if req.Subtask.ID == "a" && req.Attempt == 1 {
			return TaskResult{Result: "no_diff", FailReason: "other"}, nil
		}
		cost := 0.01
		in, out := 100, 20
		wall := 3.0
		return TaskResult{Result: "pass", TokensIn: &in, TokensOut: &out, CostUSD: &cost, WallTimeS: &wall}, nil
	})
	var stdout bytes.Buffer
	err := RunPlan(context.Background(), spec, RunOptions{
		LogPath: log, Pricing: testTable(t), BaselineModel: "anthropic/claude-sonnet-5.5",
		Agent: "tester", Project: "p", TaskType: "logic", Difficulty: "routine",
		Dir: t.TempDir(), BaseBranch: "main",
	}, runner, &stdout)
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 3 {
		t.Fatalf("calls=%d", len(calls))
	}
	if calls[0].Model != DefaultLadder[0] || calls[1].Model != DefaultLadder[1] || calls[2].Model != DefaultLadder[0] {
		t.Fatalf("ladder order: %v %v %v", calls[0].Model, calls[1].Model, calls[2].Model)
	}
	if calls[1].ParentRunID == "" {
		t.Fatal("retry should carry parent_run_id")
	}
	rows := readLog(t, log)
	if len(rows) != 3 {
		t.Fatalf("rows=%d", len(rows))
	}
	first := rows[0]
	second := rows[1]
	if first["parent_run_id"] != nil {
		t.Fatalf("first parent=%v", first["parent_run_id"])
	}
	if second["parent_run_id"] != first["run_id"] {
		t.Fatalf("parent chain broken: %v vs %v", second["parent_run_id"], first["run_id"])
	}
	if first["est_tokens"] != float64(100) || first["n_agents"] != float64(2) {
		t.Fatalf("new fields=%v", first)
	}
	if first["rework_rounds"] != float64(0) || second["rework_rounds"] != float64(1) {
		t.Fatalf("rework rounds=%v %v", first["rework_rounds"], second["rework_rounds"])
	}
	if first["escalated_to"] != DefaultLadder[1] {
		t.Fatalf("escalated_to=%v want=%v", first["escalated_to"], DefaultLadder[1])
	}
	if second["escalated_to"] != nil {
		t.Fatalf("passed row should not escalate: %v", second["escalated_to"])
	}
	for i, row := range rows {
		if row["conflicts"] != float64(0) {
			t.Fatalf("row %d conflicts=%v", i, row["conflicts"])
		}
	}
	if second["baseline"] == nil || second["savings_usd"] == nil {
		t.Fatalf("baseline/savings missing: %v", second)
	}
}

func TestRunPlanDryRunMakesNoCalls(t *testing.T) {
	log := filepath.Join(t.TempDir(), "runs.jsonl")
	spec := &Spec{Subtasks: []Subtask{{ID: "a", Description: "d", TargetFiles: []string{"a.go"}}}}
	runner := funcRunner(func(context.Context, TaskRequest) (TaskResult, error) {
		t.Fatal("runner must not be called in dry-run")
		return TaskResult{}, nil
	})
	var stdout bytes.Buffer
	if err := RunPlan(context.Background(), spec, RunOptions{LogPath: log, Agent: "tester", DryRun: true}, runner, &stdout); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "dry-run subtask=a") {
		t.Fatalf("stdout=%q", stdout.String())
	}
	if _, err := os.Stat(log); !os.IsNotExist(err) {
		t.Fatal("dry-run must not write the log")
	}
}

func TestCommandPlanOfflineDraft(t *testing.T) {
	dir := t.TempDir()
	draft := filepath.Join(dir, "draft.json")
	body := `{"subtasks":[{"id":"a","description":"a","target_files":["a.go"],"est_tokens":100},{"id":"b","description":"b","target_files":["b.go"],"est_tokens":100}],"est_single_tokens":1000}`
	if err := os.WriteFile(draft, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "plan.json")
	var stdout, stderr bytes.Buffer
	code := CommandPlan([]string{
		"--task", "task", "--draft", draft, "--out", out, "--pricing", prices,
		"--worker-model", "opencode-go/deepseek-v4.1-flash", "--agent-overhead-tokens", "100",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	var spec Spec
	if err := json.Unmarshal(b, &spec); err != nil {
		t.Fatal(err)
	}
	if !spec.Split || len(spec.Subtasks) != 2 {
		t.Fatalf("spec=%+v", spec)
	}
}

func TestCommandPlanDryRunPrintsPromptOnly(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := CommandPlan([]string{"--task", "do a thing", "--dry-run"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "TASK:\ndo a thing") {
		t.Fatalf("stdout=%q", stdout.String())
	}
}

func TestLadder(t *testing.T) {
	base := []string{"a", "b"}
	cases := []struct {
		name    string
		opts    RunOptions
		want    []string
		wantErr bool
	}{
		{"default", RunOptions{}, DefaultLadder, false},
		{"allow kimi", RunOptions{Ladder: base, AllowKimi: true}, []string{"a", "b", KimiModel}, false},
		{"allow kimi once", RunOptions{Ladder: []string{"a", KimiModel}, AllowKimi: true}, []string{"a", KimiModel}, false},
		{"start model", RunOptions{Ladder: base, StartModel: "b"}, []string{"b"}, false},
		{"unknown start", RunOptions{Ladder: base, StartModel: "z"}, nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Ladder(tc.opts)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %v", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("ladder=%v want=%v", got, tc.want)
			}
		})
	}
}

func TestCommandPlanWithFakePlanner(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "plan.json")
	var gotTask string
	plan := func(_ context.Context, task, contextText string) (PlanDraft, error) {
		gotTask = task
		return PlanDraft{
			Subtasks: []Subtask{
				{ID: "a", Description: "a", TargetFiles: []string{"a.go"}, EstTokens: 100},
				{ID: "b", Description: "b", TargetFiles: []string{"b.go"}, EstTokens: 100},
			},
			EstSingleTokens: intPtr(1000),
		}, nil
	}
	var stdout, stderr bytes.Buffer
	code := commandPlan([]string{
		"--task", "do work", "--out", out, "--pricing", prices,
		"--worker-model", "opencode-go/deepseek-v4.1-flash", "--agent-overhead-tokens", "100",
	}, &stdout, &stderr, plan)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	if gotTask != "do work" {
		t.Fatalf("planner task=%q", gotTask)
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	var spec Spec
	if err := json.Unmarshal(b, &spec); err != nil {
		t.Fatal(err)
	}
	if !spec.Split || len(spec.Subtasks) != 2 {
		t.Fatalf("spec=%+v", spec)
	}
	if DefaultPlannerModel != "opencode-go/glm-5.3" {
		t.Fatalf("default planner model=%q", DefaultPlannerModel)
	}
	if spec.PlannerModel != DefaultPlannerModel {
		t.Fatalf("planner model=%q", spec.PlannerModel)
	}
}

func TestBuildSpecCollapsesWhenSplitCostsMore(t *testing.T) {
	draft := PlanDraft{
		Subtasks: []Subtask{
			{ID: "a", Description: "a", TargetFiles: []string{"a.go"}, EstTokens: 100},
			{ID: "b", Description: "b", TargetFiles: []string{"b.go"}, EstTokens: 100},
		},
		EstSingleTokens: intPtr(150),
	}
	spec, err := BuildSpec(draft, SpecOptions{Task: "t", WorkerModel: "opencode-go/deepseek-v4.1-flash", OverheadTokens: 100, Pricing: testTable(t)})
	if err != nil {
		t.Fatal(err)
	}
	if spec.Split || len(spec.Subtasks) != 1 {
		t.Fatalf("costlier split must collapse: %+v", spec)
	}
	if !strings.Contains(spec.SplitReason, "not cheaper") {
		t.Fatalf("reason=%q", spec.SplitReason)
	}
}

func TestDefaultLadderOrder(t *testing.T) {
	want := []string{
		"opencode/deepseek-v4.1-flash-free",
		"zai/glm-4.7-flash",
		"opencode-go/deepseek-v4.1-flash",
		"opencode-go/glm-5.3",
	}
	if strings.Join(DefaultLadder, ",") != strings.Join(want, ",") {
		t.Fatalf("ladder=%v want=%v", DefaultLadder, want)
	}
	for _, m := range DefaultLadder {
		if m == KimiModel {
			t.Fatalf("kimi must not be on the default ladder")
		}
	}
}

func TestRunPlanLogsConflicts(t *testing.T) {
	log := filepath.Join(t.TempDir(), "runs.jsonl")
	spec := &Spec{Subtasks: []Subtask{{ID: "a", Description: "d", TargetFiles: []string{"a.go"}, EstTokens: 10}}}
	wall := 1.0
	runner := conflictRunner{
		funcRunner: func(context.Context, TaskRequest) (TaskResult, error) {
			return TaskResult{Result: "pass", WallTimeS: &wall}, nil
		},
		conflicts: 2,
	}
	var stdout bytes.Buffer
	err := RunPlan(context.Background(), spec, RunOptions{
		LogPath: log, Pricing: testTable(t), BaselineModel: "anthropic/claude-sonnet-5.5",
		Agent: "tester", Project: "p", TaskType: "logic", Difficulty: "routine",
		Dir: t.TempDir(), BaseBranch: "main",
	}, runner, &stdout)
	if err == nil {
		t.Fatal("expected integration conflict error")
	}
	if !strings.Contains(err.Error(), "branch cc/") || !strings.Contains(err.Error(), "a") {
		t.Fatalf("error should name subtask and kept branch: %v", err)
	}
	rows := readLog(t, log)
	if len(rows) != 1 {
		t.Fatalf("rows=%d", len(rows))
	}
	if rows[0]["conflicts"] != float64(2) || rows[0]["result"] != "pass" {
		t.Fatalf("row=%v", rows[0])
	}
}

func TestRunPlanExhaustedLadderFailsLoudly(t *testing.T) {
	log := filepath.Join(t.TempDir(), "runs.jsonl")
	spec := &Spec{Subtasks: []Subtask{{ID: "a", Description: "d", TargetFiles: []string{"a.go"}, EstTokens: 10}}}
	runner := funcRunner(func(context.Context, TaskRequest) (TaskResult, error) {
		return TaskResult{Result: "fail", FailReason: "other"}, nil
	})
	var stdout bytes.Buffer
	err := RunPlan(context.Background(), spec, RunOptions{
		LogPath: log, Agent: "tester", Project: "p", TaskType: "logic", Difficulty: "routine",
		Dir: t.TempDir(), BaseBranch: "main",
	}, runner, &stdout)
	if err == nil || !strings.Contains(err.Error(), "failed on every model") {
		t.Fatalf("err=%v", err)
	}
	rows := readLog(t, log)
	if len(rows) != len(DefaultLadder) {
		t.Fatalf("rows=%d want=%d", len(rows), len(DefaultLadder))
	}
}

func writeSpecFile(t *testing.T, spec *Spec) string {
	t.Helper()
	b, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "plan.json")
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCommandRunDryRunMakesNoCalls(t *testing.T) {
	plan := writeSpecFile(t, &Spec{Subtasks: []Subtask{{ID: "a", Description: "d", TargetFiles: []string{"a.go"}}}})
	log := filepath.Join(t.TempDir(), "runs.jsonl")
	runner := funcRunner(func(context.Context, TaskRequest) (TaskResult, error) {
		t.Fatal("runner must not be called in dry-run")
		return TaskResult{}, nil
	})
	var stdout, stderr bytes.Buffer
	code := commandRun([]string{"--plan", plan, "--log", log, "--dry-run"}, &stdout, &stderr, runner)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "dry-run subtask=a") {
		t.Fatalf("stdout=%q", stdout.String())
	}
	if _, err := os.Stat(log); !os.IsNotExist(err) {
		t.Fatal("dry-run must not write the log")
	}
}

func TestCommandRunLadderFlags(t *testing.T) {
	plan := writeSpecFile(t, &Spec{Subtasks: []Subtask{{ID: "a", Description: "d", TargetFiles: []string{"a.go"}}}})
	run := func(extra ...string) string {
		args := append([]string{"--plan", plan, "--dry-run", "--log", filepath.Join(t.TempDir(), "runs.jsonl")}, extra...)
		var stdout, stderr bytes.Buffer
		if code := commandRun(args, &stdout, &stderr, nil); code != 0 {
			t.Fatalf("exit=%d stderr=%s", code, stderr.String())
		}
		return stdout.String()
	}

	plain := run()
	if strings.Contains(plain, "kimi") {
		t.Fatalf("kimi must be opt-in: %q", plain)
	}

	withKimi := run("--allow-kimi")
	if !strings.Contains(withKimi, KimiModel) {
		t.Fatalf("allow-kimi missing: %q", withKimi)
	}
	lines := strings.Split(strings.TrimSpace(withKimi), "\n")
	if !strings.Contains(lines[len(lines)-1], KimiModel) {
		t.Fatalf("kimi must be last: %q", lines[len(lines)-1])
	}

	sliced := run("--start-model", "zai/glm-4.7-flash")
	if !strings.Contains(sliced, "model=zai/glm-4.7-flash") || strings.Contains(sliced, "flash-free") {
		t.Fatalf("start-model slice wrong: %q", sliced)
	}
}

func TestCommandRunInvalidPlanExitsNonZero(t *testing.T) {
	dir := t.TempDir()
	cases := map[string]string{
		"bad json":   `{`,
		"empty plan": `{"subtasks":[]}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			plan := filepath.Join(dir, strings.ReplaceAll(name, " ", "-")+".json")
			if err := os.WriteFile(plan, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
			log := filepath.Join(t.TempDir(), "runs.jsonl")
			var stdout, stderr bytes.Buffer
			if code := commandRun([]string{"--plan", plan, "--log", log}, &stdout, &stderr, nil); code != 1 {
				t.Fatalf("exit=%d stderr=%s", code, stderr.String())
			}
			if _, err := os.Stat(log); !os.IsNotExist(err) {
				t.Fatal("invalid plan must not write the log")
			}
		})
	}
}

func TestCommandRunFakeRunnerWritesLogRows(t *testing.T) {
	spec := &Spec{Subtasks: []Subtask{
		{ID: "a", Description: "edit a", TargetFiles: []string{"a.go"}, EstTokens: 100},
		{ID: "b", Description: "edit b", TargetFiles: []string{"b.go"}, EstTokens: 100},
	}}
	plan := writeSpecFile(t, spec)
	log := filepath.Join(t.TempDir(), "runs.jsonl")
	wall := 2.0
	runner := funcRunner(func(context.Context, TaskRequest) (TaskResult, error) {
		return TaskResult{Result: "pass", WallTimeS: &wall}, nil
	})
	var stdout, stderr bytes.Buffer
	code := commandRun([]string{
		"--plan", plan, "--log", log, "--pricing", prices,
		"--base-branch", "main", "--dir", t.TempDir(),
	}, &stdout, &stderr, runner)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	rows := readLog(t, log)
	if len(rows) != 2 {
		t.Fatalf("rows=%d", len(rows))
	}
	for _, row := range rows {
		if row["est_tokens"] != float64(100) || row["n_agents"] != float64(2) {
			t.Fatalf("new fields=%v", row)
		}
		if row["conflicts"] != float64(0) || row["rework_rounds"] != float64(0) {
			t.Fatalf("conflicts/rework=%v", row)
		}
	}
}

func TestCommandRunPassesContextFile(t *testing.T) {
	spec := &Spec{Subtasks: []Subtask{{ID: "a", Description: "d", TargetFiles: []string{"a.go"}, EstTokens: 10}}}
	plan := writeSpecFile(t, spec)
	contextFile := filepath.Join(t.TempDir(), "ctx.txt")
	if err := os.WriteFile(contextFile, []byte("compiled context"), 0o644); err != nil {
		t.Fatal(err)
	}
	var got string
	wall := 1.0
	runner := funcRunner(func(_ context.Context, req TaskRequest) (TaskResult, error) {
		got = req.ContextFile
		return TaskResult{Result: "pass", WallTimeS: &wall}, nil
	})
	var stdout, stderr bytes.Buffer
	code := commandRun([]string{
		"--plan", plan, "--log", filepath.Join(t.TempDir(), "runs.jsonl"), "--dir", t.TempDir(),
		"--context", contextFile,
	}, &stdout, &stderr, runner)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	if got != contextFile {
		t.Fatalf("context=%q want=%q", got, contextFile)
	}
}

func TestCommandRunResolvesRelativeDir(t *testing.T) {
	spec := &Spec{Subtasks: []Subtask{{ID: "a", Description: "d", TargetFiles: []string{"a.go"}, EstTokens: 10}}}
	plan := writeSpecFile(t, spec)
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	rel, err := filepath.Rel(cwd, dir)
	if err != nil {
		t.Fatal(err)
	}
	var got string
	runner := funcRunner(func(_ context.Context, req TaskRequest) (TaskResult, error) {
		got = req.Dir
		return TaskResult{Result: "pass"}, nil
	})
	var stdout, stderr bytes.Buffer
	code := commandRun([]string{
		"--plan", plan, "--log", filepath.Join(t.TempDir(), "runs.jsonl"), "--dir", rel,
	}, &stdout, &stderr, runner)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	if !filepath.IsAbs(got) {
		t.Fatalf("runner dir=%q must be absolute", got)
	}
	if got != dir {
		t.Fatalf("runner dir=%q want=%q", got, dir)
	}
}

func intPtr(v int) *int { return &v }

func TestRunPlanSkipsUnavailableModel(t *testing.T) {
	log := filepath.Join(t.TempDir(), "runs.jsonl")
	spec := &Spec{Subtasks: []Subtask{
		{ID: "a", Description: "d", TargetFiles: []string{"a.go"}, EstTokens: 10},
		{ID: "b", Description: "d", TargetFiles: []string{"b.go"}, EstTokens: 10},
	}}
	var calls []string
	runner := funcRunner(func(_ context.Context, req TaskRequest) (TaskResult, error) {
		calls = append(calls, req.Subtask.ID+":"+req.Model)
		if req.Model == "bad-model" {
			wall := 0.5
			return TaskResult{Result: "no_diff", FailReason: "other", WallTimeS: &wall, Notes: "401 unauthorized", providerFailure: true}, nil
		}
		wall := 5.0
		return TaskResult{Result: "pass", WallTimeS: &wall}, nil
	})
	var stdout bytes.Buffer
	err := RunPlan(context.Background(), spec, RunOptions{
		LogPath: log, Pricing: testTable(t), BaselineModel: "anthropic/claude-sonnet-5.5",
		Agent: "tester", Project: "p", TaskType: "logic", Difficulty: "routine",
		Dir: t.TempDir(), BaseBranch: "main",
		Ladder: []string{"bad-model", "good-model"},
	}, runner, &stdout)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"a:bad-model", "a:good-model", "b:good-model"}
	if strings.Join(calls, ",") != strings.Join(want, ",") {
		t.Fatalf("calls=%v want=%v", calls, want)
	}
	if !strings.Contains(stdout.String(), "unavailable") {
		t.Fatalf("stdout should note the skip: %q", stdout.String())
	}
}

func TestRunPlanRefusesDirtyWorktree(t *testing.T) {
	dir := newRepo(t)
	dirty := filepath.Join(dir, "user-dirty.txt")
	if err := os.WriteFile(dirty, []byte("keep me\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	spec := &Spec{Subtasks: []Subtask{
		{ID: "a", Description: "d", TargetFiles: []string{"a.go"}, EstTokens: 10},
	}}
	runner := funcRunner(func(context.Context, TaskRequest) (TaskResult, error) {
		t.Fatal("runner must not start on a dirty worktree")
		return TaskResult{}, nil
	})
	var stdout bytes.Buffer
	_, err := RunPlanSummary(context.Background(), spec, RunOptions{
		LogPath: filepath.Join(t.TempDir(), "runs.jsonl"), Agent: "tester", Project: "p",
		TaskType: "logic", Difficulty: "routine", Dir: dir, BaseBranch: "main",
	}, runner, &stdout)
	if err == nil || !strings.Contains(err.Error(), "refuse to run on a dirty worktree") {
		t.Fatalf("err=%v", err)
	}
	if _, statErr := os.Stat(dirty); statErr != nil {
		t.Fatalf("dirty file was removed: %v", statErr)
	}
}

func TestIsFastProviderFailureIgnoresVerificationOutput(t *testing.T) {
	wall := 0.4
	res := TaskResult{
		Result: "fail", WallTimeS: &wall,
		Notes: "verify: go test ./...: --- FAIL: TestRegion status 403",
	}
	if isFastProviderFailure(res) {
		t.Fatalf("verification output marked the model unavailable: %q", res.Notes)
	}
}

func TestIsProviderErrorMatchesSpecificPhrases(t *testing.T) {
	for _, text := range []string{"not available in your region", "invalid api key"} {
		if !isProviderError(text) {
			t.Fatalf("%q should match a provider error", text)
		}
	}
	for _, text := range []string{"TestRegion", "status 403"} {
		if isProviderError(text) {
			t.Fatalf("%q should not match a provider error", text)
		}
	}
}

func TestDefaultProjectFromRepoDir(t *testing.T) {
	t.Setenv("CC_PROJECT", "")
	dir := t.TempDir()
	if got := defaultProject(dir); got != filepath.Base(dir) {
		t.Fatalf("default project=%q want=%q", got, filepath.Base(dir))
	}
	t.Setenv("CC_PROJECT", "custom-project")
	if got := defaultProject(dir); got != "custom-project" {
		t.Fatalf("CC_PROJECT not honored: %q", got)
	}
}

func TestMaxUSDStopsLadderAfterAttempt(t *testing.T) {
	log := filepath.Join(t.TempDir(), "runs.jsonl")
	spec := &Spec{Subtasks: []Subtask{{ID: "a", Description: "d", TargetFiles: []string{"a.go"}, EstTokens: 10}}}
	var calls int
	runner := funcRunner(func(context.Context, TaskRequest) (TaskResult, error) {
		calls++
		cost := 0.6
		wall := 5.0
		return TaskResult{Result: "fail", FailReason: "other", CostUSD: &cost, WallTimeS: &wall}, nil
	})
	var stdout bytes.Buffer
	err := RunPlan(context.Background(), spec, RunOptions{
		LogPath: log, Agent: "tester", Project: "p", TaskType: "logic", Difficulty: "routine",
		Dir: t.TempDir(), BaseBranch: "main", Ladder: []string{"m1", "m2", "m3"},
		MaxUSD: 1.0,
	}, runner, &stdout)
	if err == nil || !strings.Contains(err.Error(), "spend cap reached") || !strings.Contains(err.Error(), "--max-usd") {
		t.Fatalf("err=%v", err)
	}
	if calls != 2 {
		t.Fatalf("calls=%d want 2 before the cap stops the ladder", calls)
	}
	if rows := readLog(t, log); len(rows) != 2 {
		t.Fatalf("rows=%d want 2", len(rows))
	}
}

func TestMaxUSDIncludesPlannerSpend(t *testing.T) {
	spec := &Spec{Subtasks: []Subtask{{ID: "a", Description: "d", TargetFiles: []string{"a.go"}, EstTokens: 10}}}
	runner := funcRunner(func(context.Context, TaskRequest) (TaskResult, error) {
		t.Fatal("runner must not be called when the planner already hit the cap")
		return TaskResult{}, nil
	})
	var stdout bytes.Buffer
	err := RunPlan(context.Background(), spec, RunOptions{
		LogPath: filepath.Join(t.TempDir(), "runs.jsonl"), Agent: "tester", Project: "p",
		TaskType: "logic", Difficulty: "routine", Dir: t.TempDir(),
		Ladder: []string{"m1"}, SpentUSD: 1.5, MaxUSD: 1.0,
	}, runner, &stdout)
	if err == nil || !strings.Contains(err.Error(), "planner cost") {
		t.Fatalf("err=%v", err)
	}
}
