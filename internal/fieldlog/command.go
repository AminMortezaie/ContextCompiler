package fieldlog

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/aminmortezaie/contextcompiler/internal/pricing"
)

// Command implements `cc log`. It returns a process exit code.
func Command(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("cc log", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var (
		logPath         = fs.String("log", DefaultLogPath(), "append-only JSONL path")
		pricingPath     = fs.String("pricing", "", "pricing table (default: $CC_PRICING, configs/pricing.json, or embedded)")
		baselineModel   = fs.String("baseline-model", DefaultBaselineModel, "counterfactual model")
		scopeJSON       = fs.String("scope-json", "", "scope object")
		contextJSON     = fs.String("context-json", "", "context object")
		gatesJSON       = fs.String("gates-json", "", "gates object")
		baseJSON        = fs.String("json", "", "base record object")
		agent           = fs.String("agent", "", "agent name")
		project         = fs.String("project", "", "project name")
		item            = fs.String("item", "", "task id")
		taskType        = fs.String("task-type", "", "task type")
		difficulty      = fs.String("difficulty-est", "", "difficulty")
		model           = fs.String("model", "", "model id")
		tier            = fs.String("tier", "", "tier")
		result          = fs.String("result", "", "result")
		failReason      = fs.String("fail-reason", "", "fail reason")
		parentRunID     = fs.String("parent-run-id", "", "parent run id")
		escalatedTo     = fs.String("escalated-to", "", "escalated model")
		notes           = fs.String("notes", "", "one-line note")
		key             = fs.String("key", "", "key name only")
		ts              = fs.String("ts", "", "timestamp")
		runID           = fs.String("run-id", "", "run id")
		contextStrategy = fs.String("context-strategy", "", "context strategy")
		dir             = fs.String("dir", "", "working directory for OpenCode lookup")
		session         = fs.String("session", "", "session id or latest")
		title           = fs.String("title", "", "session title substring")
		exportJSON      = fs.String("export-json", "", "saved session export")
		attempt         = fs.Int("attempt", 0, "attempt number")
		wallMin         = fs.Float64("wall-min", 0, "wall minutes")
		tokensIn        = fs.Int("tokens-in", 0, "input tokens")
		tokensOut       = fs.Int("tokens-out", 0, "output tokens")
		tokensCached    = fs.Int("tokens-cached", 0, "cached input tokens")
		costUSD         = fs.Float64("cost-usd", 0, "actual cost")
		estTokens       = fs.Int("est-tokens", 0, "planner token estimate")
		nAgents         = fs.Int("n-agents", 0, "number of agents")
		conflicts       = fs.Int("conflicts", 0, "conflict count")
		reworkRounds    = fs.Int("rework-rounds", 0, "rework rounds")
		wallTimeS       = fs.Float64("wall-time-s", 0, "wall seconds")
		accepted        = fs.Bool("accepted-by-agent", false, "accepted by agent")
		rework          = fs.Bool("rework-needed", false, "rework needed")
	)

	args = normalizeOptionalBools(args, "accepted-by-agent", "rework-needed")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })

	rec := NewRecord()
	for _, j := range []struct {
		name string
		raw  string
		dst  any
	}{
		{"json", *baseJSON, rec},
		{"scope-json", *scopeJSON, &rec.Scope},
		{"context-json", *contextJSON, &rec.Context},
		{"gates-json", *gatesJSON, &rec.Gates},
	} {
		if !set[j.name] {
			continue
		}
		if !json.Valid([]byte(j.raw)) {
			fmt.Fprintf(stderr, "cc log: bad --%s: invalid JSON\n", j.name)
			return 2
		}
		if err := json.Unmarshal([]byte(j.raw), j.dst); err != nil {
			fmt.Fprintf(stderr, "cc log: bad --%s: %v\n", j.name, err)
			return 1
		}
	}

	for _, f := range []struct {
		name string
		src  *string
		dst  *string
	}{
		{"agent", agent, &rec.Agent},
		{"project", project, &rec.Project},
		{"item", item, &rec.Item},
		{"task-type", taskType, &rec.TaskType},
		{"difficulty-est", difficulty, &rec.DifficultyEst},
		{"model", model, &rec.Model},
		{"tier", tier, &rec.Tier},
		{"result", result, &rec.Result},
		{"ts", ts, &rec.TS},
		{"run-id", runID, &rec.RunID},
		{"context-strategy", contextStrategy, &rec.Context.Strategy},
	} {
		if set[f.name] {
			*f.dst = *f.src
		}
	}
	if set["fail-reason"] {
		rec.FailReason = failReason
	}
	if set["parent-run-id"] {
		rec.ParentRunID = parentRunID
	}
	if set["escalated-to"] {
		rec.EscalatedTo = escalatedTo
	}
	if set["notes"] {
		rec.Notes = notes
	}
	if set["key"] {
		rec.Key = key
	}
	if set["attempt"] {
		rec.Attempt = *attempt
	}
	if set["wall-min"] {
		rec.WallMin = wallMin
	}
	if set["tokens-in"] {
		rec.TokensIn = tokensIn
	}
	if set["tokens-out"] {
		rec.TokensOut = tokensOut
	}
	if set["tokens-cached"] {
		rec.TokensCached = tokensCached
	}
	if set["cost-usd"] {
		rec.CostUSD = costUSD
	}
	if set["est-tokens"] {
		rec.EstTokens = estTokens
	}
	if set["n-agents"] {
		rec.NAgents = nAgents
	}
	if set["conflicts"] {
		rec.Conflicts = conflicts
	}
	if set["rework-rounds"] {
		rec.ReworkRounds = reworkRounds
	}
	if set["wall-time-s"] {
		rec.WallTimeS = wallTimeS
	}
	if set["accepted-by-agent"] {
		rec.AcceptedByAgent = accepted
	}
	if set["rework-needed"] {
		rec.ReworkNeeded = rework
	}

	FillDefaults(rec)
	exp, exportErr := LoadExport(ExportOptions{
		Dir: *dir, Session: *session, Title: *title,
		ExportJSON: *exportJSON,
	})
	if *exportJSON != "" && exportErr != nil {
		fmt.Fprintf(stderr, "cc log: %v\n", exportErr)
		return 1
	}
	if exportErr != nil {
		fmt.Fprintf(stderr, "cc log: warning: %v\n", exportErr)
	}
	FillFromExport(rec, exp)

	var table *pricing.Table
	var priceErr error
	if *pricingPath == "" {
		table, priceErr = pricing.LoadDefault()
	} else {
		table, priceErr = pricing.Load(*pricingPath)
	}
	if priceErr != nil {
		fmt.Fprintf(stderr, "cc log: pricing unavailable (%v); baseline left null\n", priceErr)
	}
	ComputeBaseline(rec, table, *baselineModel)

	if errs := Validate(rec); len(errs) > 0 {
		for _, e := range errs {
			fmt.Fprintf(stderr, "cc log: %s\n", e)
		}
		return 1
	}
	if err := Append(*logPath, rec); err != nil {
		fmt.Fprintf(stderr, "cc log: append: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "logged run_id=%s model=%s result=%s tokens_in=%s tokens_out=%s cost_usd=%s\n",
		rec.RunID, rec.Model, rec.Result, fmtInt(rec.TokensIn), fmtInt(rec.TokensOut), fmtFloat(rec.CostUSD))
	return 0
}

// normalizeOptionalBools accepts both `--flag` and `--flag false` by turning
// the latter into `--flag=false`.
func normalizeOptionalBools(args []string, names ...string) []string {
	wanted := map[string]bool{}
	for _, n := range names {
		wanted[n] = true
	}
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		name := strings.TrimLeft(a, "-")
		if (strings.HasPrefix(a, "--") || strings.HasPrefix(a, "-")) && !strings.Contains(name, "=") && wanted[name] {
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				out = append(out, a+"="+args[i+1])
				i++
				continue
			}
			out = append(out, a+"=true")
			continue
		}
		out = append(out, a)
	}
	return out
}

func fmtInt(v *int) string {
	if v == nil {
		return "None"
	}
	return strconv.Itoa(*v)
}

func fmtFloat(v *float64) string {
	if v == nil {
		return "None"
	}
	return strconv.FormatFloat(*v, 'f', -1, 64)
}
