package orchestrate

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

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
	pricingPath := fs.String("pricing", "", "pricing table (default: $CC_PRICING, configs/pricing.json, or embedded)")
	plannerModel := fs.String("planner-model", "opencode/deepseek-v4.1-flash-free", "planner model")
	workerModel := fs.String("worker-model", "opencode-go/deepseek-v4.1-flash", "worker model used for the split cost estimate")
	overhead := fs.Int("agent-overhead-tokens", 500, "context overhead per split agent")
	baselineModel := fs.String("baseline-model", fieldlog.DefaultBaselineModel, "counterfactual model")
	baseBranch := fs.String("base-branch", "main", "branch to create subtask branches from")
	bin := fs.String("opencode-bin", "", "opencode binary")
	dir := fs.String("dir", "", "working directory for opencode run (default -repo)")
	timeout := fs.Duration("timeout", 10*time.Minute, "per-attempt OpenCode timeout")
	verifyTimeout := fs.Duration("verify-timeout", 300*time.Second, "per-attempt verification timeout")
	noVerify := fs.Bool("no-verify", false, "skip verification and use the diff check")
	project := fs.String("project", "", "project name (default: $CC_PROJECT or repo dir base name)")
	maxUSD := fs.Float64("max-usd", 0, "stop the ladder when actual spend reaches this USD amount (0 = no cap)")
	if err := fs.Parse(reorderDoArgs(args)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	abs, err := filepath.Abs(*repo)
	if err != nil {
		fmt.Fprintf(stderr, "cc do: %v\n", err)
		return 1
	}
	*repo = abs
	if *dir != "" {
		if abs, err = filepath.Abs(*dir); err != nil {
			fmt.Fprintf(stderr, "cc do: %v\n", err)
			return 1
		}
		*dir = abs
	}
	if *project == "" {
		*project = defaultProject(*repo)
	}
	if *maxUSD < 0 {
		fmt.Fprintln(stderr, "cc do: --max-usd must be non-negative")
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
	logStart := logLineCount(*logPath)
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
			p := &OpenCodePlanner{
				Bin: *bin, Model: *plannerModel, Dir: workDir, LogPath: *logPath,
				Agent: "cc", Project: *project, TaskType: "mgmt", Difficulty: "routine",
			}
			plan = p.Plan
		}
		draft, err = plan(ctx, taskText, result.Context)
		if err != nil {
			fmt.Fprintf(stderr, "cc do: plan: %v\n", err)
			return 1
		}
	}
	plannerSpend := recordCostFor(appendedRecords(*logPath, logStart), "cc-plan")

	var table *pricing.Table
	var priceErr error
	if *pricingPath == "" {
		table, priceErr = pricing.LoadDefault()
	} else {
		table, priceErr = pricing.Load(*pricingPath)
	}
	if priceErr != nil {
		fmt.Fprintf(stderr, "cc do: pricing unavailable (%v); baseline left null\n", priceErr)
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
		Agent: "cc", Project: *project, TaskType: "logic", Difficulty: "routine",
		Dir: workDir, BaseBranch: *baseBranch, DryRun: *dryRun,
		Timeout: *timeout, VerifyTimeout: *verifyTimeout, NoVerify: *noVerify,
		ContextFile: tmpPath, SpentUSD: plannerSpend, MaxUSD: *maxUSD,
	}
	if runner == nil && !*dryRun {
		runner = &OpenCodeRunner{Bin: *bin, Dir: workDir}
	}
	if _, err := RunPlanSummary(ctx, spec, opts, runner, stdout); err != nil {
		fmt.Fprintf(stderr, "cc do: %v\n", err)
		return 1
	}
	rows := appendedRecords(*logPath, logStart)
	printCostReport(stdout, spec, rows, table, *baselineModel, *dryRun, *draftPath == "")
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

func printCostReport(w io.Writer, spec *Spec, rows []fieldlog.Record, table *pricing.Table, baselineModel string, dryRun, plannerRan bool) {
	if dryRun {
		single, split := "unavailable", "unavailable"
		if spec != nil {
			if spec.EstSingleCostUSD != nil {
				single = fmt.Sprintf("$%.6f", *spec.EstSingleCostUSD)
			}
			if spec.EstSplitCostUSD != nil {
				split = fmt.Sprintf("$%.6f", *spec.EstSplitCostUSD)
			}
		}
		fmt.Fprintf(w, "estimate (dry-run): single %s / split %s\n", single, split)
		return
	}

	var actual, baseline float64
	var tokensIn, tokensOut int
	var initActual, initBaseline float64
	var workActual, workBaseline float64
	var plannerActual float64
	initSeen, initBaselineSeen := false, false
	workSeen, workBaselineSeen := false, false
	plannerSeen := false
	haveBaseline, estimated := false, false

	for _, rec := range rows {
		in, out, cached := intVal(rec.TokensIn), intVal(rec.TokensOut), intVal(rec.TokensCached)
		tokensIn += in
		tokensOut += out

		lineActual := 0.0
		switch {
		case rec.CostUSD != nil:
			lineActual = *rec.CostUSD
		case table != nil && (rec.TokensIn != nil || rec.TokensOut != nil):
			// Tokens are known but the export had no cost: price the same
			// tokens at this attempt's model rate, not the planner estimate.
			if c, ok := table.CostWithCached(rec.Model, int64(in), int64(out), int64(cached)); ok {
				lineActual, estimated = c, true
			}
		case table != nil && rec.EstTokens != nil:
			if c, ok := table.CostTokens(rec.Model, int64(*rec.EstTokens)); ok {
				lineActual, estimated = c, true
			}
		}
		actual += lineActual

		lineBaseline, haveLineBaseline := 0.0, false
		if rec.Baseline != nil && rec.Baseline.EstCostUSD != nil {
			lineBaseline, haveLineBaseline = *rec.Baseline.EstCostUSD, true
			haveBaseline = true
		}
		baseline += lineBaseline

		if rec.Item == "cc-init" {
			initSeen = true
			initActual += lineActual
			if haveLineBaseline {
				initBaseline += lineBaseline
				initBaselineSeen = true
			}
			continue
		}
		if rec.Item == "cc-plan" {
			plannerSeen = true
			plannerActual += lineActual
			continue
		}
		workSeen = true
		workActual += lineActual
		if haveLineBaseline {
			workBaseline += lineBaseline
			workBaselineSeen = true
		}
	}

	fmt.Fprintf(w, "actual: $%.6f (%d in / %d out tokens)\n", actual, tokensIn, tokensOut)
	if initSeen {
		fmt.Fprintf(w, "  init: $%.6f", initActual)
		if initBaselineSeen {
			fmt.Fprintf(w, " (Sonnet baseline $%.6f)", initBaseline)
		}
		fmt.Fprintln(w)
	}
	if workSeen {
		fmt.Fprintf(w, "  workers: $%.6f", workActual)
		if workBaselineSeen {
			fmt.Fprintf(w, " (Sonnet baseline $%.6f)", workBaseline)
		}
		fmt.Fprintln(w)
	}
	if plannerSeen {
		fmt.Fprintf(w, "  planner: $%.6f\n", plannerActual)
	} else if plannerRan {
		fmt.Fprintln(w, "planner cost: unknown (planner call is not logged; excluded from actual and baseline)")
	}
	if estimated {
		fmt.Fprintln(w, "note: actual cost unavailable from the session export; estimated from each attempt's tokens at its model pricing")
	}
	fmt.Fprintf(w, "Sonnet baseline: $%.6f (%s)\n", baseline, baselineModel)
	savings := baseline - actual
	pct := 0.0
	if haveBaseline && baseline != 0 {
		pct = savings / baseline * 100
	}
	fmt.Fprintf(w, "savings: $%.6f (%.1f%%)\n", savings, pct)
}

func intVal(v *int) int {
	if v == nil {
		return 0
	}
	return *v
}

// recordCostFor sums known actual cost for rows with the given item.
func recordCostFor(rows []fieldlog.Record, item string) float64 {
	var total float64
	for _, rec := range rows {
		if rec.Item == item && rec.CostUSD != nil {
			total += *rec.CostUSD
		}
	}
	return total
}

// logLineCount counts complete lines already present in the field log so a
// later read only sees rows appended by this cc do invocation.
func logLineCount(path string) int {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	n := strings.Count(string(b), "\n")
	if len(b) > 0 && b[len(b)-1] != '\n' {
		n++
	}
	return n
}

// appendedRecords parses field-log rows written after start.
func appendedRecords(path string, start int) []fieldlog.Record {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	text := strings.TrimRight(string(b), "\n")
	if text == "" {
		return nil
	}
	lines := strings.Split(text, "\n")
	if start >= len(lines) {
		return nil
	}
	rows := make([]fieldlog.Record, 0, len(lines)-start)
	for _, line := range lines[start:] {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec fieldlog.Record
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			continue
		}
		rows = append(rows, rec)
	}
	return rows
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
		"-timeout": true, "--timeout": true,
		"-verify-timeout": true, "--verify-timeout": true,
		"-project": true, "--project": true,
		"-max-usd": true, "--max-usd": true,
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
