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

func intPtr(v int) *int { return &v }
