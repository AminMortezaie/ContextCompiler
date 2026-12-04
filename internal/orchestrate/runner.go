package orchestrate

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/aminmortezaie/contextcompiler/internal/fieldlog"
	"github.com/aminmortezaie/contextcompiler/internal/pricing"
)

var DefaultLadder = []string{
	"opencode/deepseek-v4.1-flash-free",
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

// RunPlan executes each subtask on the ladder, logging every attempt through
// the same fieldlog append/validate/baseline path as `cc log`.
func RunPlan(ctx context.Context, spec *Spec, opts RunOptions, runner Runner, stdout io.Writer) error {
	if errs := ValidateSpec(spec); len(errs) > 0 {
		return fmt.Errorf("invalid plan: %s", strings.Join(errs, "; "))
	}
	models, err := Ladder(opts)
	if err != nil {
		return err
	}
	runID := fieldlog.MakeRunID(opts.Agent)

	if opts.DryRun {
		for _, sub := range spec.Subtasks {
			branch := branchName(runID, sub.ID)
			for i, model := range models {
				fmt.Fprintf(stdout, "dry-run subtask=%s model=%s attempt=%d branch=%s\n", sub.ID, model, i+1, branch)
			}
		}
		return nil
	}
	if runner == nil {
		return fmt.Errorf("no runner configured")
	}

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
			rec := buildAttemptRecord(sub, spec, opts, model, attempt, parent, res)
			fieldlog.ComputeBaseline(rec, opts.Pricing, opts.BaselineModel)
			if errs := fieldlog.Validate(rec); len(errs) > 0 {
				return fmt.Errorf("log record invalid: %s", strings.Join(errs, "; "))
			}
			if err := fieldlog.Append(logPath(opts), rec); err != nil {
				return err
			}
			fmt.Fprintf(stdout, "subtask=%s model=%s result=%s run_id=%s\n", sub.ID, model, res.Result, rec.RunID)
			parent = rec.RunID
			if res.Result == "pass" {
				passed = true
				break
			}
		}
		if !passed {
			return fmt.Errorf("subtask %s failed on every model in the ladder", sub.ID)
		}
	}
	return nil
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
	return fieldlog.DefaultLog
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
	bin := r.Bin
	if bin == "" {
		bin = os.Getenv("OPENCODE_BIN")
	}
	if bin == "" {
		bin = fieldlog.DefaultOpenCodeBin
	}
	start := time.Now()
	cmd := exec.CommandContext(ctx, bin, "run", "--model", req.Model, WorkerPrompt(req.Subtask))
	cmd.Dir = dir
	cmd.Env = os.Environ()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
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
		res.Notes = strings.TrimSpace(stderr.String())
		if res.Notes == "" {
			res.Notes = err.Error()
		}
		return res, nil
	}
	res.Result = "pass"
	res.Notes = lastLine(stdout.String())
	return res, nil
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
