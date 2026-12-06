package orchestrate

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/aminmortezaie/contextcompiler/internal/fieldlog"
	"github.com/aminmortezaie/contextcompiler/internal/pricing"
)

var DefaultLadder = []string{
	"opencode/deepseek-v4.1-flash-free",
	"zai/glm-4.7-flash",
	"opencode-go/deepseek-v4.1-flash",
	"opencode-go/glm-5.3",
}

const KimiModel = "opencode-go/kimi-k3.1-pro"

type TaskRequest struct {
	Subtask     Subtask
	Model       string
	Branch      string
	BaseBranch  string
	Dir         string
	Attempt     int
	ParentRunID string
}

type TaskResult struct {
	Result       string
	FailReason   string
	TokensIn     *int
	TokensOut    *int
	TokensCached *int
	CostUSD      *float64
	WallTimeS    *float64
	Notes        string
}

// Runner is the only worker-execution seam. Tests use a fake; the real
// implementation shells out to OpenCode and git.
type Runner interface {
	RunTask(ctx context.Context, req TaskRequest) (TaskResult, error)
	Integrate(ctx context.Context, req TaskRequest) (conflicts int, err error)
}

type RunOptions struct {
	LogPath       string
	Pricing       *pricing.Table
	BaselineModel string
	Agent         string
	Project       string
	TaskType      string
	Difficulty    string
	Dir           string
	BaseBranch    string
	Ladder        []string
	StartModel    string
	AllowKimi     bool
	DryRun        bool
}

// Ladder returns the worker model order. Kimi is appended only when explicitly
// allowed.
func Ladder(opts RunOptions) ([]string, error) {
	base := opts.Ladder
	if len(base) == 0 {
		base = DefaultLadder
	}
	if opts.AllowKimi {
		found := false
		for _, m := range base {
			if m == KimiModel {
				found = true
			}
		}
		if !found {
			base = append(append([]string{}, base...), KimiModel)
		}
	}
	if opts.StartModel == "" {
		return append([]string{}, base...), nil
	}
	for i, m := range base {
		if m == opts.StartModel {
			return append([]string{}, base[i:]...), nil
		}
	}
	return nil, fmt.Errorf("start model %q is not on the ladder", opts.StartModel)
}

// AttemptSummary is the per-attempt cost/token view of a run.
type AttemptSummary struct {
	SubtaskID       string
	Model           string
	Result          string
	TokensIn        int
	TokensOut       int
	EstTokens       int
	CostUSD         *float64
	BaselineCostUSD *float64
}

// RunSummary is the aggregate result of RunPlanSummary.
type RunSummary struct {
	Attempts []AttemptSummary
}

// RunPlan executes each subtask on the ladder, logging every attempt through
// the same fieldlog append/validate/baseline path as `cc log`.
func RunPlan(ctx context.Context, spec *Spec, opts RunOptions, runner Runner, stdout io.Writer) error {
	_, err := RunPlanSummary(ctx, spec, opts, runner, stdout)
	return err
}

// RunPlanSummary is RunPlan plus a per-attempt summary for cost reporting.
func RunPlanSummary(ctx context.Context, spec *Spec, opts RunOptions, runner Runner, stdout io.Writer) (RunSummary, error) {
	var summary RunSummary
	if errs := ValidateSpec(spec); len(errs) > 0 {
		return summary, fmt.Errorf("invalid plan: %s", strings.Join(errs, "; "))
	}
	models, err := Ladder(opts)
	if err != nil {
		return summary, err
	}
	runID := fieldlog.MakeRunID(opts.Agent)

	if opts.DryRun {
		for _, sub := range spec.Subtasks {
			branch := branchName(runID, sub.ID)
			for i, model := range models {
				fmt.Fprintf(stdout, "dry-run subtask=%s model=%s attempt=%d branch=%s\n", sub.ID, model, i+1, branch)
			}
		}
		return summary, nil
	}
	if runner == nil {
		return summary, fmt.Errorf("no runner configured")
	}

	var conflicted []string
	for _, sub := range spec.Subtasks {
		branch := branchName(runID, sub.ID)
		parent := ""
		passed := false
		for i, model := range models {
			attempt := i + 1
			res, runErr := runner.RunTask(ctx, TaskRequest{
				Subtask: sub, Model: model, Branch: branch, BaseBranch: opts.BaseBranch,
				Dir: opts.Dir, Attempt: attempt, ParentRunID: parent,
			})
			if runErr != nil {
				res = TaskResult{Result: "error", FailReason: "other", Notes: runErr.Error()}
			}
			if res.Result == "" {
				res.Result = "error"
			}
			conflicts := 0
			var integrateErr error
			if res.Result == "pass" {
				conflicts, integrateErr = runner.Integrate(ctx, TaskRequest{
					Subtask: sub, Model: model, Branch: branch, BaseBranch: opts.BaseBranch,
					Dir: opts.Dir, Attempt: attempt, ParentRunID: parent,
				})
				if integrateErr == nil && conflicts > 0 {
					conflicted = append(conflicted, fmt.Sprintf("%s (branch %s)", sub.ID, branch))
				}
			}
			rec := buildAttemptRecord(sub, spec, opts, model, attempt, parent, res)
			rec.Conflicts = &conflicts
			if res.Result != "pass" && i+1 < len(models) {
				next := models[i+1]
				rec.EscalatedTo = &next
			}
			fieldlog.ComputeBaseline(rec, opts.Pricing, opts.BaselineModel)
			if errs := fieldlog.Validate(rec); len(errs) > 0 {
				return summary, fmt.Errorf("log record invalid: %s", strings.Join(errs, "; "))
			}
			if err := fieldlog.Append(logPath(opts), rec); err != nil {
				fmt.Fprintf(os.Stderr, "cc run: field log: %v\n", err)
			}
			summary.Attempts = append(summary.Attempts, summarizeAttempt(rec, sub))
			fmt.Fprintf(stdout, "subtask=%s model=%s result=%s run_id=%s conflicts=%d\n", sub.ID, model, res.Result, rec.RunID, conflicts)
			parent = rec.RunID
			if integrateErr != nil {
				return summary, fmt.Errorf("subtask %s integration failed: %w", sub.ID, integrateErr)
			}
			if res.Result == "pass" {
				passed = true
				break
			}
		}
		if !passed {
			return summary, fmt.Errorf("subtask %s failed on every model in the ladder", sub.ID)
		}
	}
	if len(conflicted) > 0 {
		return summary, fmt.Errorf("integration conflicts on %s", strings.Join(conflicted, ", "))
	}
	return summary, nil
}

func summarizeAttempt(rec *fieldlog.Record, sub Subtask) AttemptSummary {
	a := AttemptSummary{
		SubtaskID: sub.ID,
		Model:     rec.Model,
		Result:    rec.Result,
		EstTokens: sub.EstTokens,
	}
	if rec.TokensIn != nil {
		a.TokensIn = *rec.TokensIn
	}
	if rec.TokensOut != nil {
		a.TokensOut = *rec.TokensOut
	}
	if rec.CostUSD != nil {
		c := *rec.CostUSD
		a.CostUSD = &c
	}
	if rec.Baseline != nil && rec.Baseline.EstCostUSD != nil {
		c := *rec.Baseline.EstCostUSD
		a.BaselineCostUSD = &c
	}
	return a
}

func buildAttemptRecord(sub Subtask, spec *Spec, opts RunOptions, model string, attempt int, parent string, res TaskResult) *fieldlog.Record {
	rec := fieldlog.NewRecord()
	rec.Agent = opts.Agent
	rec.Project = opts.Project
	rec.Item = sub.ID
	rec.TaskType = opts.TaskType
	if rec.TaskType == "" {
		rec.TaskType = "logic"
	}
	rec.DifficultyEst = opts.Difficulty
	if rec.DifficultyEst == "" {
		rec.DifficultyEst = "routine"
	}
	rec.Model = model
	rec.Result = res.Result
	files := len(sub.TargetFiles)
	rec.Scope.FilesTouched = &files
	rec.Context.Strategy = "summary"
	rec.Context.Files = append([]string{}, sub.TargetFiles...)
	rec.Attempt = attempt
	rec.TokensIn = res.TokensIn
	rec.TokensOut = res.TokensOut
	rec.TokensCached = res.TokensCached
	rec.CostUSD = res.CostUSD
	rec.WallTimeS = res.WallTimeS
	if res.WallTimeS != nil {
		minutes := fieldlog.Round3(*res.WallTimeS / 60.0)
		rec.WallMin = &minutes
	}
	est := sub.EstTokens
	rec.EstTokens = &est
	n := len(spec.Subtasks)
	rec.NAgents = &n
	rounds := attempt - 1
	rec.ReworkRounds = &rounds
	accepted := res.Result == "pass"
	rework := res.Result != "pass"
	rec.AcceptedByAgent = &accepted
	rec.ReworkNeeded = &rework
	if res.FailReason != "" {
		rec.FailReason = &res.FailReason
	}
	if res.Notes != "" {
		rec.Notes = &res.Notes
	}
	fieldlog.FillDefaults(rec)
	if parent != "" {
		rec.ParentRunID = &parent
	}
	return rec
}

func logPath(opts RunOptions) string {
	if opts.LogPath != "" {
		return opts.LogPath
	}
	return fieldlog.DefaultLogPath()
}

func branchName(runID, subtaskID string) string {
	safe := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			return r
		default:
			return '-'
		}
	}, subtaskID)
	return fmt.Sprintf("cc/%s/%s", runID, safe)
}

func WorkerPrompt(sub Subtask) string {
	var b strings.Builder
	b.WriteString("Implement this subtask and nothing else. Only edit the target files listed below.\n")
	b.WriteString("When done, leave the changes on the current branch.\n\n")
	b.WriteString("SUBTASK: ")
	b.WriteString(sub.Description)
	b.WriteString("\nTARGET FILES:\n")
	for _, f := range sub.TargetFiles {
		b.WriteString("- ")
		b.WriteString(f)
		b.WriteString("\n")
	}
	return b.String()
}

// OpenCodeRunner executes one worker attempt and creates/checks out the
// subtask branch. It never pushes.
type OpenCodeRunner struct {
	Bin string
	Dir string
}

func (r *OpenCodeRunner) RunTask(ctx context.Context, req TaskRequest) (TaskResult, error) {
	dir := r.Dir
	if dir == "" {
		dir = req.Dir
	}
	if dir == "" {
		dir = "."
	}
	if err := ensureBranch(dir, req.Branch, req.BaseBranch); err != nil {
		return TaskResult{Result: "error", FailReason: "other", Notes: err.Error()}, nil
	}
	start := time.Now()
	out, err := captureOpenCode(ctx, r.Bin, dir, "run", "--model", req.Model, WorkerPrompt(req.Subtask))
	wall := time.Since(start).Seconds()
	res := TaskResult{WallTimeS: &wall}
	if ctx.Err() != nil {
		res.Result = "timeout"
		res.FailReason = "other"
		res.Notes = ctx.Err().Error()
		return res, nil
	}
	if err != nil {
		res.Result = "fail"
		res.FailReason = "other"
		res.Notes = strings.TrimSpace(err.Error())
		return res, nil
	}
	res.Notes = lastLine(string(out))
	if !hasChanges(dir, req.BaseBranch) {
		res.Result = "no_diff"
		res.FailReason = "other"
	} else {
		res.Result = "pass"
	}
	fillActuals(&res, dir, r.Bin)
	return res, nil
}

// Integrate merges the passing subtask branch back into the base branch. A
// merge conflict is counted and aborted; the subtask branch is kept.
func (r *OpenCodeRunner) Integrate(ctx context.Context, req TaskRequest) (int, error) {
	dir := r.Dir
	if dir == "" {
		dir = req.Dir
	}
	if dir == "" {
		dir = "."
	}
	base := req.BaseBranch
	if base == "" {
		base = "main"
	}
	if err := exec.CommandContext(ctx, "git", "-C", dir, "switch", base).Run(); err != nil {
		return 0, err
	}
	var stderr bytes.Buffer
	merge := exec.CommandContext(ctx, "git", "-C", dir, "merge", "--no-edit", req.Branch)
	merge.Stdout = io.Discard
	merge.Stderr = &stderr
	if err := merge.Run(); err != nil {
		out, _ := exec.Command("git", "-C", dir, "diff", "--name-only", "--diff-filter=U").Output()
		conflicts := countLines(out)
		_ = exec.Command("git", "-C", dir, "merge", "--abort").Run()
		if conflicts == 0 {
			msg := strings.TrimSpace(stderr.String())
			if msg == "" {
				msg = err.Error()
			}
			return 0, fmt.Errorf("%s", msg)
		}
		return conflicts, nil
	}
	return 0, nil
}

// captureOpenCode runs OpenCode with stdout redirected to a regular file. The
// CLI does not reliably drain stdout when it is a pipe, so a temp file is used
// instead (same pattern as fieldlog's export capture).
func captureOpenCode(ctx context.Context, bin, dir string, args ...string) ([]byte, error) {
	f, err := os.CreateTemp("", "cc-opencode-*.out")
	if err != nil {
		return nil, err
	}
	path := f.Name()
	defer os.Remove(path)

	cmd := exec.CommandContext(ctx, fieldlog.ResolveOpenCodeBin(bin), args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = os.Environ()
	var stderr bytes.Buffer
	cmd.Stdout = f
	cmd.Stderr = &stderr

	runErr := cmd.Run()
	if err := f.Close(); err != nil && runErr == nil {
		runErr = err
	}
	out, readErr := os.ReadFile(path)
	if readErr != nil {
		return nil, readErr
	}
	if runErr != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return out, fmt.Errorf("%v: %s", runErr, msg)
		}
		return out, runErr
	}
	return out, nil
}

func hasChanges(dir, base string) bool {
	if out, err := exec.Command("git", "-C", dir, "status", "--porcelain").Output(); err == nil {
		if strings.TrimSpace(string(out)) != "" {
			return true
		}
	}
	if base == "" {
		return false
	}
	out, err := exec.Command("git", "-C", dir, "rev-list", "--count", base+"..HEAD").Output()
	if err != nil {
		return false
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(out)))
	return err == nil && n > 0
}

// fillActuals reads the just-finished OpenCode session through the free
// session list/export path. Export errors leave the fields null and add a note.
func fillActuals(res *TaskResult, dir, bin string) {
	exp, err := fieldlog.LoadExport(fieldlog.ExportOptions{Dir: dir, Session: "latest", Bin: bin})
	if err != nil {
		if res.Notes != "" {
			res.Notes += "; "
		}
		res.Notes += "actuals unavailable: " + err.Error()
		return
	}
	scratch := fieldlog.NewRecord()
	fieldlog.FillFromExport(scratch, exp)
	res.TokensIn = scratch.TokensIn
	res.TokensOut = scratch.TokensOut
	res.TokensCached = scratch.TokensCached
	res.CostUSD = scratch.CostUSD
}

func countLines(b []byte) int {
	trimmed := strings.TrimSpace(string(b))
	if trimmed == "" {
		return 0
	}
	return len(strings.Split(trimmed, "\n"))
}

func ensureBranch(dir, branch, base string) error {
	check := exec.Command("git", "-C", dir, "rev-parse", "--verify", "--quiet", branch)
	if check.Run() == nil {
		return exec.Command("git", "-C", dir, "switch", branch).Run()
	}
	args := []string{"-C", dir, "switch", "-c", branch}
	if base != "" {
		args = append(args, base)
	}
	return exec.Command("git", args...).Run()
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) == 0 {
		return ""
	}
	return strings.TrimSpace(lines[len(lines)-1])
}
