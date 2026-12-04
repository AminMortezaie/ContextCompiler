package orchestrate

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/aminmortezaie/contextcompiler/internal/compilecmd"
	"github.com/aminmortezaie/contextcompiler/internal/fieldlog"
	"github.com/aminmortezaie/contextcompiler/internal/initproj"
	"github.com/aminmortezaie/contextcompiler/internal/pricing"
)

// CommandDo implements `cc do`: refresh context, compile, plan, run, report.
func CommandDo(args []string, stdout, stderr io.Writer) int {
	return commandDo(args, stdout, stderr, nil, nil)
}

// commandDo carries the planner and runner seams. A nil plan uses OpenCode, and
// a nil runner with a real run constructs an OpenCodeRunner.
func commandDo(args []string, stdout, stderr io.Writer, plan PlanFunc, runner Runner) int {
	fs := flag.NewFlagSet("cc do", flag.ContinueOnError)
	fs.SetOutput(stderr)
	taskFile := fs.String("task-file", "", "read task text from a file")
	repo := fs.String("repo", ".", "repository root")
	budget := fs.Int("budget", 2000, "compiled-context token budget")
	draftPath := fs.String("draft", "", "offline planner draft JSON (skips the model)")
	dryRun := fs.Bool("dry-run", false, "print planned attempts without running anything")
	logPath := fs.String("log", fieldlog.DefaultLogPath(), "field log JSONL")
	pricingPath := fs.String("pricing", "configs/pricing.json", "pricing table")
	plannerModel := fs.String("planner-model", DefaultPlannerModel, "strong planner model")
	workerModel := fs.String("worker-model", "opencode-go/deepseek-v4.1-flash", "worker model used for the split cost estimate")
	overhead := fs.Int("agent-overhead-tokens", 500, "context overhead per split agent")
	baselineModel := fs.String("baseline-model", fieldlog.DefaultBaselineModel, "counterfactual model")
	baseBranch := fs.String("base-branch", "main", "branch to create subtask branches from")
	bin := fs.String("opencode-bin", "", "opencode binary")
	dir := fs.String("dir", "", "working directory for opencode run (default -repo)")
	if err := fs.Parse(reorderDoArgs(args)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	taskText := ""
	if fs.NArg() > 0 {
		taskText = fs.Arg(0)
	}
	if taskText == "" && *taskFile != "" {
		b, err := os.ReadFile(*taskFile)
		if err != nil {
			fmt.Fprintf(stderr, "cc do: %v\n", err)
			return 1
		}
		taskText = strings.TrimSpace(string(b))
	}
	if taskText == "" {
		fmt.Fprintln(stderr, "cc do: provide a task argument or --task-file")
		return 1
	}

	workDir := *dir
	if workDir == "" {
		workDir = *repo
	}
	ccDir := filepath.Join(*repo, ".cc")
	contextPath := filepath.Join(ccDir, "context.json")

	ctx := context.Background()
	if contextStale(*repo, contextPath) {
		if err := initproj.Run(ctx, *repo, initproj.Options{Out: ccDir, Log: *logPath}); err != nil {
			fmt.Fprintf(stderr, "cc do: refresh context: %v\n", err)
			return 1
		}
	}

	result, err := compilecmd.CompileFromFile(contextPath, taskText, *budget)
	if err != nil {
		fmt.Fprintf(stderr, "cc do: compile: %v\n", err)
		return 1
	}
	tmp, err := os.CreateTemp("", "cc-do-context-*.txt")
	if err != nil {
		fmt.Fprintf(stderr, "cc do: %v\n", err)
		return 1
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := io.WriteString(tmp, result.Context); err != nil {
		tmp.Close()
		fmt.Fprintf(stderr, "cc do: %v\n", err)
		return 1
	}
	if err := tmp.Close(); err != nil {
		fmt.Fprintf(stderr, "cc do: %v\n", err)
		return 1
	}

	if *dryRun && *draftPath == "" {
		fmt.Fprint(stdout, PlannerPrompt(taskText, result.Context))
		return 0
	}

	var draft PlanDraft
	if *draftPath != "" {
		b, err := os.ReadFile(*draftPath)
		if err != nil {
			fmt.Fprintf(stderr, "cc do: %v\n", err)
			return 1
		}
		draft, err = ParsePlanDraft(b)
		if err != nil {
			fmt.Fprintf(stderr, "cc do: %v\n", err)
			return 1
		}
	} else {
		if plan == nil {
			p := &OpenCodePlanner{Bin: *bin, Model: *plannerModel, Dir: workDir}
			plan = p.Plan
		}
		draft, err = plan(ctx, taskText, result.Context)
		if err != nil {
			fmt.Fprintf(stderr, "cc do: plan: %v\n", err)
			return 1
		}
	}

	var table *pricing.Table
	if t, err := pricing.Load(*pricingPath); err == nil {
		table = t
	} else {
		fmt.Fprintf(stderr, "cc do: pricing unavailable (%v); baseline left null\n", err)
	}
	spec, err := BuildSpec(draft, SpecOptions{
		Task: taskText, PlannerModel: *plannerModel, WorkerModel: *workerModel,
		OverheadTokens: *overhead, Pricing: table,
	})
	if err != nil {
		fmt.Fprintf(stderr, "cc do: %v\n", err)
		return 1
	}

	opts := RunOptions{
		LogPath: *logPath, Pricing: table, BaselineModel: *baselineModel,
		Agent: "cc", Project: "context-compiler", TaskType: "logic", Difficulty: "routine",
		Dir: workDir, BaseBranch: *baseBranch, DryRun: *dryRun,
	}
	if runner == nil && !*dryRun {
		runner = &OpenCodeRunner{Bin: *bin, Dir: workDir}
	}
	summary, err := RunPlanSummary(ctx, spec, opts, runner, stdout)
	if err != nil {
		fmt.Fprintf(stderr, "cc do: %v\n", err)
		return 1
	}
	printCostReport(stdout, summary, table, *baselineModel)
	return 0
}

// contextStale reports whether the stored context is missing, unreadable, or
// no longer matches a fresh scan's file hashes.
func contextStale(repo, contextPath string) bool {
	cf, err := initproj.ReadContext(contextPath)
	if err != nil {
		return true
	}
	scan, err := initproj.Scan(repo)
	if err != nil {
		return true
	}
	if len(scan.Files) != len(cf.Files) {
		return true
	}
	stored := make(map[string]string, len(cf.Files))
	for _, f := range cf.Files {
		stored[f.Path] = f.Hash
	}
	for _, f := range scan.Files {
		if h, ok := stored[f.Path]; !ok || h != f.Hash {
			return true
		}
	}
	return false
}

func printCostReport(w io.Writer, summary RunSummary, table *pricing.Table, baselineModel string) {
	var actual, baseline float64
	var tokensIn, tokensOut int
	haveActual, haveBaseline, estimated := false, false, false
	for _, a := range summary.Attempts {
		tokensIn += a.TokensIn
		tokensOut += a.TokensOut
		if a.CostUSD != nil {
			actual += *a.CostUSD
			haveActual = true
		} else if table != nil {
			if c, ok := table.CostTokens(a.Model, int64(a.EstTokens)); ok {
				actual += c
				estimated = true
			}
		}
		if a.BaselineCostUSD != nil {
			baseline += *a.BaselineCostUSD
			haveBaseline = true
		}
	}
	fmt.Fprintf(w, "actual: $%.6f (%d in / %d out tokens)\n", actual, tokensIn, tokensOut)
	if estimated || !haveActual {
		fmt.Fprintln(w, "note: actual cost unavailable from the session export; estimated from token estimates at worker pricing")
	}
	fmt.Fprintf(w, "Sonnet baseline: $%.6f (%s)\n", baseline, baselineModel)
	savings := baseline - actual
	pct := 0.0
	if haveBaseline && baseline != 0 {
		pct = savings / baseline * 100
	}
	fmt.Fprintf(w, "savings: $%.6f (%.1f%%)\n", savings, pct)
}

// reorderDoArgs lets the task positional appear before flags, which the
// standard flag package does not accept on its own.
func reorderDoArgs(args []string) []string {
	valueFlags := map[string]bool{
		"-task-file": true, "--task-file": true,
		"-repo": true, "--repo": true,
		"-budget": true, "--budget": true,
		"-draft": true, "--draft": true,
		"-log": true, "--log": true,
		"-pricing": true, "--pricing": true,
		"-planner-model": true, "--planner-model": true,
		"-worker-model": true, "--worker-model": true,
		"-agent-overhead-tokens": true, "--agent-overhead-tokens": true,
		"-baseline-model": true, "--baseline-model": true,
		"-base-branch": true, "--base-branch": true,
		"-opencode-bin": true, "--opencode-bin": true,
		"-dir": true, "--dir": true,
	}
	flags := make([]string, 0, len(args))
	positional := make([]string, 0, 1)
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			flags = append(flags, a)
			name := a
			if j := strings.IndexByte(name, '='); j >= 0 {
				name = name[:j]
			} else if valueFlags[name] && i+1 < len(args) {
				flags = append(flags, args[i+1])
				i++
			}
			continue
		}
		positional = append(positional, a)
	}
	return append(flags, positional...)
}
