package orchestrate

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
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
	// ContextFile is the compiled context attached to the worker prompt.
	ContextFile string
	// Timeout bounds the OpenCode child process; zero uses the 10m default.
	Timeout time.Duration
	// VerifyTimeout bounds each verification command; zero uses 300s.
	VerifyTimeout time.Duration
	// NoVerify disables the verification step and falls back to the diff check.
	NoVerify bool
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
	// providerFailure records that the OpenCode process itself reported a
	// provider/auth/region error. Verification output is excluded from it.
	providerFailure bool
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
	Timeout       time.Duration
	VerifyTimeout time.Duration
	NoVerify      bool
	// ContextFile is attached to every worker attempt as a compiled context.
	ContextFile string
	// SpentUSD is cost already incurred before this run (e.g. the planner).
	SpentUSD float64
	// MaxUSD stops the ladder once cumulative actual cost reaches the cap;
	// zero disables the cap.
	MaxUSD float64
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
	if opts.Dir != "" && dirtyWorktree(opts.Dir) {
		return summary, fmt.Errorf("cc run: refuse to run on a dirty worktree; commit or stash first")
	}
	if runner == nil {
		return summary, fmt.Errorf("no runner configured")
	}
	spent := opts.SpentUSD
	if opts.MaxUSD > 0 && spent >= opts.MaxUSD {
		return summary, spendCapError(opts.MaxUSD, spent, "before the first worker attempt (planner cost)")
	}

	var conflicted []string
	unavailable := map[string]bool{}
	for _, sub := range spec.Subtasks {
		branch := branchName(runID, sub.ID)
		parent := ""
		passed := false
		available := make([]string, 0, len(models))
		for _, m := range models {
			if !unavailable[m] {
				available = append(available, m)
			}
		}
		if len(available) == 0 {
			return summary, fmt.Errorf("subtask %s failed: every model is unavailable", sub.ID)
		}
		for i, model := range available {
			attempt := i + 1
			res, runErr := runner.RunTask(ctx, TaskRequest{
				Subtask: sub, Model: model, Branch: branch, BaseBranch: opts.BaseBranch,
				Dir: opts.Dir, Attempt: attempt, ParentRunID: parent,
				ContextFile: opts.ContextFile,
				Timeout:     opts.Timeout, VerifyTimeout: opts.VerifyTimeout, NoVerify: opts.NoVerify,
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
					ContextFile: opts.ContextFile,
					Timeout:     opts.Timeout, VerifyTimeout: opts.VerifyTimeout, NoVerify: opts.NoVerify,
				})
				if integrateErr == nil && conflicts > 0 {
					conflicted = append(conflicted, fmt.Sprintf("%s (branch %s)", sub.ID, branch))
				}
			}
			rec := buildAttemptRecord(sub, spec, opts, model, attempt, parent, res)
			rec.Conflicts = &conflicts
			if res.Result != "pass" && i+1 < len(available) {
				next := available[i+1]
				rec.EscalatedTo = &next
			}
			if isFastProviderFailure(res) {
				unavailable[model] = true
				fmt.Fprintf(stdout, "model=%s unavailable for the rest of this run (provider/auth/region error)\n", model)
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
			if rec.CostUSD != nil {
				spent += *rec.CostUSD
			}
			if opts.MaxUSD > 0 && spent >= opts.MaxUSD {
				where := fmt.Sprintf("after subtask %s attempt %d on %s", sub.ID, attempt, model)
				return summary, spendCapError(opts.MaxUSD, spent, where)
			}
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

func spendCapError(capUSD, spent float64, where string) error {
	return fmt.Errorf("spend cap reached: --max-usd $%.6f (spent $%.6f %s)", capUSD, spent, where)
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

// WorkerBriefMessage is the short argv prompt; the full task goes in a file.
const WorkerBriefMessage = "Follow the attached brief. Do the work. At the end print a SUMMARY of at most 5 short lines."

func WorkerPrompt(sub Subtask, hasContext bool) string {
	var b strings.Builder
	b.WriteString("Implement this subtask and nothing else. Only edit the target files listed below.\n")
	b.WriteString("When done, leave the changes on the current branch.\n")
	if hasContext {
		b.WriteString("A compiled context file is attached; use it to find relevant files first.\n")
	}
	b.WriteString("\nSUBTASK: ")
	b.WriteString(sub.Description)
	b.WriteString("\nTARGET FILES:\n")
	for _, f := range sub.TargetFiles {
		b.WriteString("- ")
		b.WriteString(f)
		b.WriteString("\n")
	}
	return b.String()
}

// writeTempFile writes body to a new temp file and returns its path.
func writeTempFile(pattern, body string) (string, error) {
	f, err := os.CreateTemp("", pattern)
	if err != nil {
		return "", err
	}
	path := f.Name()
	if _, err := io.WriteString(f, body); err != nil {
		f.Close()
		os.Remove(path)
		return "", err
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		return "", err
	}
	return path, nil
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
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	if err := ensureBranch(dir, req.Branch, req.BaseBranch); err != nil {
		return TaskResult{Result: "error", FailReason: "other", Notes: err.Error()}, nil
	}
	// A later ladder step must start from the base, not the previous model's
	// dirty or committed attempt. The first attempt keeps any pre-existing tree.
	if req.Attempt > 1 {
		if err := resetToBase(dir, req.BaseBranch); err != nil {
			return TaskResult{Result: "error", FailReason: "other", Notes: err.Error()}, nil
		}
	}
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	promptPath, err := writeTempFile("cc-worker-prompt-*.txt", WorkerPrompt(req.Subtask, req.ContextFile != ""))
	if err != nil {
		return TaskResult{Result: "error", FailReason: "other", Notes: err.Error()}, nil
	}
	defer os.Remove(promptPath)
	args := []string{"run", "--auto", "--model", req.Model, "--dir", dir, "-f", promptPath}
	if req.ContextFile != "" {
		args = append(args, "-f", req.ContextFile)
	}
	args = append(args, "--", WorkerBriefMessage)
	start := time.Now()
	out, err := captureOpenCode(runCtx, r.Bin, dir, childEnv(req.Model, dir), args...)
	wall := time.Since(start).Seconds()
	res := TaskResult{WallTimeS: &wall}
	text := strings.TrimSpace(string(out))
	var notes []string
	if runCtx.Err() == context.DeadlineExceeded {
		notes = append(notes, "timeout after "+timeout.String())
	} else if ctx.Err() != nil {
		notes = append(notes, "canceled: "+ctx.Err().Error())
	}
	if err != nil {
		notes = append(notes, strings.TrimSpace(err.Error()))
	}
	if text != "" {
		notes = append(notes, lastLine(text))
	}
	res.providerFailure = isProviderError(strings.Join(notes, "; "))
	if !hasChanges(dir, req.BaseBranch) {
		res.Result = "no_diff"
		res.FailReason = "other"
		res.Notes = strings.Join(notes, "; ")
		fillActuals(&res, dir, r.Bin)
		return res, nil
	}
	ran, ok, verifyNote := runVerification(ctx, req, dir)
	if verifyNote != "" {
		notes = append(notes, verifyNote)
	}
	if ran && !ok {
		res.Result = "fail"
		res.FailReason = "other"
		res.Notes = strings.Join(notes, "; ")
		fillActuals(&res, dir, r.Bin)
		return res, nil
	}
	// Passing work is committed before Integrate so the merge carries it.
	if err := commitChanges(dir, req.Subtask, req.Model); err != nil {
		res.Result = "error"
		res.FailReason = "other"
		res.Notes = strings.Join(append(notes, "commit: "+err.Error()), "; ")
		fillActuals(&res, dir, r.Bin)
		return res, nil
	}
	res.Result = "pass"
	res.Notes = strings.Join(notes, "; ")
	fillActuals(&res, dir, r.Bin)
	return res, nil
}

// resetToBase makes the subtask worktree match its base between ladder steps.
func resetToBase(dir, base string) error {
	if base == "" {
		return nil
	}
	if err := exec.Command("git", "-C", dir, "reset", "--hard", base).Run(); err != nil {
		return err
	}
	return exec.Command("git", "-C", dir, "clean", "-fd").Run()
}

// dirtyWorktree reports whether dir is inside a git worktree with uncommitted
// or untracked files. A non-git directory is not considered dirty.
func dirtyWorktree(dir string) bool {
	if err := exec.Command("git", "-C", dir, "rev-parse", "--is-inside-work-tree").Run(); err != nil {
		return false
	}
	out, err := exec.Command("git", "-C", dir, "status", "--porcelain").Output()
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(out)) != ""
}

// commitChanges commits the worker's tree on the current subtask branch,
// falling back to a local identity when the repo has none configured.
func commitChanges(dir string, sub Subtask, model string) error {
	if err := exec.Command("git", "-C", dir, "add", "-A").Run(); err != nil {
		return err
	}
	args := []string{"-C", dir}
	if strings.TrimSpace(gitConfig(dir, "user.name")) == "" {
		args = append(args, "-c", "user.name=cc")
	}
	if strings.TrimSpace(gitConfig(dir, "user.email")) == "" {
		args = append(args, "-c", "user.email=cc@localhost")
	}
	msg := fmt.Sprintf("cc: %s", sub.ID)
	if model != "" {
		msg += " (" + model + ")"
	}
	args = append(args, "commit", "-m", msg)
	out, err := exec.Command("git", args...).CombinedOutput()
	if err != nil && strings.Contains(string(out), "nothing to commit") {
		return nil
	}
	return err
}

func gitConfig(dir, key string) string {
	out, err := exec.Command("git", "-C", dir, "config", key).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// runVerification executes the subtask's verification command when one can be
// determined. ran is false when there is no detector and the caller falls back
// to the diff check.
func runVerification(ctx context.Context, req TaskRequest, dir string) (ran, ok bool, note string) {
	if req.NoVerify {
		return false, false, ""
	}
	argv := verificationCommand(req.Subtask, dir)
	if len(argv) == 0 {
		return false, false, ""
	}
	timeout := req.VerifyTimeout
	if timeout <= 0 {
		timeout = 300 * time.Second
	}
	vctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(vctx, argv[0], argv[1:]...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	note = "verify: " + strings.Join(argv, " ")
	if err != nil {
		if tail := outputTail(out, 400); tail != "" {
			note += ": " + tail
		}
		return true, false, note
	}
	return true, true, note
}

// outputTail keeps the last max bytes of command output on one trimmed line so
// a failure note shows what actually went wrong instead of the first line.
func outputTail(b []byte, max int) string {
	if len(b) > max {
		b = b[len(b)-max:]
	}
	return strings.TrimSpace(strings.Join(strings.Fields(string(b)), " "))
}

// verificationCommand picks a focused command: an explicit test_cmd, then Go
// tests for Go target files or a Go module, then Python test files. It returns
// nil for JS test files and anything else, which keeps the diff fallback.
func verificationCommand(sub Subtask, dir string) []string {
	if cmd := strings.TrimSpace(sub.TestCmd); cmd != "" {
		return []string{"sh", "-c", cmd}
	}
	goTarget := false
	for _, f := range sub.TargetFiles {
		if strings.HasSuffix(f, "_test.go") {
			goTarget = true
		}
	}
	if goTarget || fileExists(filepath.Join(dir, "go.mod")) {
		return append([]string{"go", "test"}, goPackageDirs(sub.TargetFiles)...)
	}
	if tests := pythonTestFiles(sub.TargetFiles, dir); len(tests) > 0 {
		return append([]string{"python3", "-m", "pytest", "-x", "-q"}, tests...)
	}
	return nil
}

func goPackageDirs(files []string) []string {
	seen := map[string]bool{}
	var dirs []string
	for _, f := range files {
		if !strings.HasSuffix(f, ".go") {
			continue
		}
		d := filepath.Dir(f)
		if d == "" {
			d = "."
		}
		d = "./" + strings.TrimPrefix(d, "./")
		if d == "./." {
			d = "."
		}
		if seen[d] {
			continue
		}
		seen[d] = true
		dirs = append(dirs, d)
	}
	if len(dirs) == 0 {
		return []string{"."}
	}
	return dirs
}

func pythonTestFiles(files []string, dir string) []string {
	var tests []string
	for _, f := range files {
		base := filepath.Base(f)
		if !strings.HasPrefix(base, "test_") || !strings.HasSuffix(base, ".py") {
			continue
		}
		if !fileExists(filepath.Join(dir, f)) {
			continue
		}
		tests = append(tests, f)
	}
	return tests
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// isFastProviderFailure marks a model unusable for the rest of the run when it
// fails almost immediately with a provider/auth/region error. Only the OpenCode
// process error/output counts; verification output never does.
func isFastProviderFailure(res TaskResult) bool {
	if res.Result == "pass" || res.WallTimeS == nil || *res.WallTimeS >= 30 {
		return false
	}
	return res.providerFailure
}

func isProviderError(text string) bool {
	lower := strings.ToLower(text)
	for _, needle := range []string{
		"no active subscription", "unauthorized", "invalid api key",
		"not available in your region", "model not found", "providermodelnotfounderror",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

// modelEnv selects the API key like oc-run.sh; opencode-go models failed under cc because the child inherited the ambient OPENCODE_API_KEY instead of OPENCODE_API_KEY_3.
func modelEnv(model string, base []string, getenv func(string) string) []string {
	switch {
	case strings.HasPrefix(model, "opencode-go/"):
		if k := getenv("OPENCODE_API_KEY_3"); k != "" {
			base = setEnv(base, "OPENCODE_API_KEY", k)
		}
	case strings.HasPrefix(model, "opencode/"), strings.HasPrefix(model, "zai/"):
		k := getenv("OPENCODE_API_KEY")
		if k == "" {
			k = getenv("OPENCODE_API_KEY_2")
		}
		if k != "" {
			base = setEnv(base, "OPENCODE_API_KEY", k)
		}
	}
	return base
}

func childEnv(model, dir string) []string {
	env := modelEnv(model, os.Environ(), os.Getenv)
	if dir != "" {
		if abs, err := filepath.Abs(dir); err == nil {
			dir = abs
		}
		env = setEnv(env, "PWD", dir)
	}
	return env
}

func setEnv(base []string, key, value string) []string {
	out := base[:0:0]
	prefix := key + "="
	for _, e := range base {
		if !strings.HasPrefix(e, prefix) {
			out = append(out, e)
		}
	}
	return append(out, prefix+value)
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

// captureOpenCode runs OpenCode with stdout and stderr redirected to regular
// files. The CLI does not reliably drain stdout when it is a pipe, and a stderr
// pipe would make a timed-out child's lingering descendants block Wait.
func captureOpenCode(ctx context.Context, bin, dir string, env []string, args ...string) ([]byte, error) {
	f, err := os.CreateTemp("", "cc-opencode-*.out")
	if err != nil {
		return nil, err
	}
	path := f.Name()
	defer os.Remove(path)
	ef, err := os.CreateTemp("", "cc-opencode-*.err")
	if err != nil {
		f.Close()
		os.Remove(path)
		return nil, err
	}
	epath := ef.Name()
	defer os.Remove(epath)

	cmd := exec.CommandContext(ctx, fieldlog.ResolveOpenCodeBin(bin), args...)
	if dir != "" {
		cmd.Dir = dir
	}
	if env == nil {
		env = os.Environ()
	}
	cmd.Env = env
	cmd.Stdout = f
	cmd.Stderr = ef

	runErr := cmd.Run()
	if err := f.Close(); err != nil && runErr == nil {
		runErr = err
	}
	if err := ef.Close(); err != nil && runErr == nil {
		runErr = err
	}
	out, readErr := os.ReadFile(path)
	if readErr != nil {
		return nil, readErr
	}
	stderr, _ := os.ReadFile(epath)
	if runErr != nil {
		if msg := strings.TrimSpace(string(stderr)); msg != "" {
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
