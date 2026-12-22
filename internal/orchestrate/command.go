package orchestrate

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/aminmortezaie/contextcompiler/internal/fieldlog"
	"github.com/aminmortezaie/contextcompiler/internal/pricing"
)

// CommandPlan implements `cc plan`.
func CommandPlan(args []string, stdout, stderr io.Writer) int {
	if !hasLegacyPlanFlag(args) {
		return CommandPlanGraph(args, stdout, stderr)
	}
	return commandPlan(args, stdout, stderr, nil)
}

// commandPlan carries the planner seam: a nil plan calls OpenCode, while tests
// inject a fake.
func commandPlan(args []string, stdout, stderr io.Writer, plan PlanFunc) int {
	fs := flag.NewFlagSet("cc plan", flag.ContinueOnError)
	fs.SetOutput(stderr)
	task := fs.String("task", "", "task text")
	taskFile := fs.String("task-file", "", "read task text from a file")
	contextPath := fs.String("context", "", "optional context file for the planner")
	out := fs.String("out", "", "write plan JSON here (default stdout)")
	pricingPath := fs.String("pricing", "", "pricing table (default: $CC_PRICING, configs/pricing.json, or embedded)")
	plannerModel := fs.String("planner-model", DefaultPlannerModel, "strong planner model")
	workerModel := fs.String("worker-model", "opencode-go/deepseek-v4.1-flash", "model used for the split cost estimate")
	overhead := fs.Int("agent-overhead-tokens", 500, "context overhead per split agent")
	draftPath := fs.String("draft", "", "offline planner draft JSON (skips the model)")
	dryRun := fs.Bool("dry-run", false, "print the planner prompt and do not call a model")
	dir := fs.String("dir", "", "working directory for opencode run")
	bin := fs.String("opencode-bin", "", "opencode binary")
	logPath := fs.String("log", fieldlog.DefaultLogPath(), "field log JSONL for the planner row")
	agent := fs.String("agent", "cc", "agent name for the planner row")
	project := fs.String("project", "", "project name (default: $CC_PROJECT or repo dir base name)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *project == "" {
		*project = defaultProject(*dir)
	}

	taskText := *task
	if taskText == "" && *taskFile != "" {
		b, err := os.ReadFile(*taskFile)
		if err != nil {
			fmt.Fprintf(stderr, "cc plan: %v\n", err)
			return 1
		}
		taskText = string(b)
	}
	if taskText == "" {
		fmt.Fprintln(stderr, "cc plan: provide --task or --task-file")
		return 1
	}
	contextText := ""
	if *contextPath != "" {
		b, err := os.ReadFile(*contextPath)
		if err != nil {
			fmt.Fprintf(stderr, "cc plan: %v\n", err)
			return 1
		}
		contextText = string(b)
	}

	if *dryRun && *draftPath == "" {
		fmt.Fprint(stdout, PlannerPrompt(taskText, contextText))
		return 0
	}

	var draft PlanDraft
	if *draftPath != "" {
		b, err := os.ReadFile(*draftPath)
		if err != nil {
			fmt.Fprintf(stderr, "cc plan: %v\n", err)
			return 1
		}
		draft, err = ParsePlanDraft(b)
		if err != nil {
			fmt.Fprintf(stderr, "cc plan: %v\n", err)
			return 1
		}
	} else {
		if plan == nil {
			p := &OpenCodePlanner{
				Bin: *bin, Model: *plannerModel, Dir: *dir, LogPath: *logPath,
				Agent: *agent, Project: *project, TaskType: "mgmt", Difficulty: "routine",
			}
			plan = p.Plan
		}
		var err error
		draft, err = plan(context.Background(), taskText, contextText)
		if err != nil {
			fmt.Fprintf(stderr, "cc plan: %v\n", err)
			return 1
		}
	}

	var table *pricing.Table
	var priceErr error
	if *pricingPath == "" {
		table, priceErr = pricing.LoadDefault()
	} else {
		table, priceErr = pricing.Load(*pricingPath)
	}
	if priceErr != nil {
		fmt.Fprintf(stderr, "cc plan: pricing unavailable (%v); split cannot be proven cheaper\n", priceErr)
	}
	spec, err := BuildSpec(draft, SpecOptions{
		Task: taskText, PlannerModel: *plannerModel, WorkerModel: *workerModel,
		OverheadTokens: *overhead, Pricing: table,
	})
	if err != nil {
		fmt.Fprintf(stderr, "cc plan: %v\n", err)
		return 1
	}
	b, err := MarshalSpec(spec)
	if err != nil {
		fmt.Fprintf(stderr, "cc plan: %v\n", err)
		return 1
	}
	b = append(b, '\n')
	if *out != "" {
		if err := os.WriteFile(*out, b, 0o644); err != nil {
			fmt.Fprintf(stderr, "cc plan: %v\n", err)
			return 1
		}
		return 0
	}
	if _, err := stdout.Write(b); err != nil {
		return 1
	}
	return 0
}

// defaultProject resolves the project name: $CC_PROJECT, else the base name of
// the (absolute) repo directory.
func defaultProject(dir string) string {
	if v := os.Getenv("CC_PROJECT"); v != "" {
		return v
	}
	if dir == "" {
		dir = "."
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return filepath.Base(dir)
	}
	return filepath.Base(abs)
}

// CommandRun implements `cc run`, dispatching PlanDAG worktree execution or
// the legacy spec runner.
func CommandRun(args []string, stdout, stderr io.Writer) int {
	if isDAGRun(args) {
		return CommandRunDAG(args, stdout, stderr)
	}
	return commandRun(args, stdout, stderr, nil)
}

// commandRun carries the runner seam: a nil runner with a real run constructs
// an OpenCodeRunner, while tests inject a fake.
func commandRun(args []string, stdout, stderr io.Writer, runner Runner) int {
	fs := flag.NewFlagSet("cc run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	planPath := fs.String("plan", "", "plan spec JSON")
	logPath := fs.String("log", fieldlog.DefaultLogPath(), "field log JSONL")
	pricingPath := fs.String("pricing", "", "pricing table (default: $CC_PRICING, configs/pricing.json, or embedded)")
	baselineModel := fs.String("baseline-model", fieldlog.DefaultBaselineModel, "counterfactual model")
	agent := fs.String("agent", "cc", "agent name")
	project := fs.String("project", "", "project name (default: $CC_PROJECT or repo dir base name)")
	taskType := fs.String("task-type", "logic", "task type for log rows")
	difficulty := fs.String("difficulty-est", "routine", "difficulty for log rows")
	dir := fs.String("dir", ".", "repository working directory")
	baseBranch := fs.String("base-branch", "main", "branch to create subtask branches from")
	allowKimi := fs.Bool("allow-kimi", false, "append kimi-k3.1-pro to the ladder")
	startModel := fs.String("start-model", "", "start at this ladder model")
	dryRun := fs.Bool("dry-run", false, "print planned attempts without running anything")
	bin := fs.String("opencode-bin", "", "opencode binary")
	contextFile := fs.String("context", "", "compiled context file attached to worker attempts")
	maxUSD := fs.Float64("max-usd", 0, "stop the ladder when actual spend reaches this USD amount (0 = no cap)")
	timeout := fs.Duration("timeout", 10*time.Minute, "per-attempt OpenCode timeout")
	verifyTimeout := fs.Duration("verify-timeout", 300*time.Second, "per-attempt verification timeout")
	noVerify := fs.Bool("no-verify", false, "skip verification and use the diff check")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	abs, err := filepath.Abs(*dir)
	if err != nil {
		fmt.Fprintf(stderr, "cc run: %v\n", err)
		return 1
	}
	*dir = abs
	if *project == "" {
		*project = defaultProject(*dir)
	}
	if *maxUSD < 0 {
		fmt.Fprintln(stderr, "cc run: --max-usd must be non-negative")
		return 2
	}
	contextPath := ""
	if *contextFile != "" {
		abs, err := filepath.Abs(*contextFile)
		if err != nil {
			fmt.Fprintf(stderr, "cc run: %v\n", err)
			return 1
		}
		if _, err := os.Stat(abs); err != nil {
			fmt.Fprintf(stderr, "cc run: context: %v\n", err)
			return 1
		}
		contextPath = abs
	}
	if *planPath == "" {
		fmt.Fprintln(stderr, "cc run: --plan is required")
		return 1
	}
	b, err := os.ReadFile(*planPath)
	if err != nil {
		fmt.Fprintf(stderr, "cc run: %v\n", err)
		return 1
	}
	var spec Spec
	if err := json.Unmarshal(b, &spec); err != nil {
		fmt.Fprintf(stderr, "cc run: %v\n", err)
		return 1
	}
	if errs := ValidateSpec(&spec); len(errs) > 0 {
		fmt.Fprintf(stderr, "cc run: invalid plan: %v\n", errs)
		return 1
	}

	var table *pricing.Table
	var priceErr error
	if *pricingPath == "" {
		table, priceErr = pricing.LoadDefault()
	} else {
		table, priceErr = pricing.Load(*pricingPath)
	}
	if priceErr != nil {
		fmt.Fprintf(stderr, "cc run: pricing unavailable (%v); baseline left null\n", priceErr)
	}
	opts := RunOptions{
		LogPath: *logPath, Pricing: table, BaselineModel: *baselineModel,
		Agent: *agent, Project: *project, TaskType: *taskType, Difficulty: *difficulty,
		Dir: *dir, BaseBranch: *baseBranch, StartModel: *startModel,
		AllowKimi: *allowKimi, DryRun: *dryRun,
		Timeout: *timeout, VerifyTimeout: *verifyTimeout, NoVerify: *noVerify,
		ContextFile: contextPath, MaxUSD: *maxUSD,
	}
	if runner == nil && !*dryRun {
		runner = &OpenCodeRunner{Bin: *bin, Dir: *dir}
	}
	if err := RunPlan(context.Background(), &spec, opts, runner, stdout); err != nil {
		fmt.Fprintf(stderr, "cc run: %v\n", err)
		return 1
	}
	return 0
}
