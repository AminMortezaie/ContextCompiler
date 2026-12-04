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

type optString struct {
	val string
	set bool
}

func (o *optString) String() string { return o.val }
func (o *optString) Set(s string) error {
	o.val, o.set = s, true
	return nil
}

type optInt struct {
	val int
	set bool
}

func (o *optInt) String() string { return strconv.Itoa(o.val) }
func (o *optInt) Set(s string) error {
	v, err := strconv.Atoi(s)
	if err != nil {
		return err
	}
	o.val, o.set = v, true
	return nil
}

type optFloat struct {
	val float64
	set bool
}

func (o *optFloat) String() string { return strconv.FormatFloat(o.val, 'g', -1, 64) }
func (o *optFloat) Set(s string) error {
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return err
	}
	o.val, o.set = v, true
	return nil
}

type optBool struct {
	val bool
	set bool
}

func (o *optBool) String() string   { return strconv.FormatBool(o.val) }
func (o *optBool) IsBoolFlag() bool { return true }
func (o *optBool) Set(s string) error {
	v, err := parseBool(s)
	if err != nil {
		return err
	}
	o.val, o.set = v, true
	return nil
}

func parseBool(s string) (bool, error) {
	switch strings.ToLower(s) {
	case "true", "1", "yes", "y":
		return true, nil
	case "false", "0", "no", "n":
		return false, nil
	default:
		return false, fmt.Errorf("expected true or false")
	}
}

type optJSON struct {
	raw string
	set bool
}

func (o *optJSON) String() string { return o.raw }
func (o *optJSON) Set(s string) error {
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		return err
	}
	o.raw, o.set = s, true
	return nil
}

// Command implements `cc log`. It returns a process exit code.
func Command(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("cc log", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var (
		logPath         = fs.String("log", DefaultLog, "append-only JSONL path")
		pricingPath     = fs.String("pricing", "configs/pricing.json", "pricing table")
		baselineModel   = fs.String("baseline-model", DefaultBaselineModel, "counterfactual model")
		scopeJSON       optJSON
		contextJSON     optJSON
		gatesJSON       optJSON
		baseJSON        optJSON
		agent           optString
		project         optString
		item            optString
		taskType        optString
		difficulty      optString
		model           optString
		tier            optString
		result          optString
		failReason      optString
		parentRunID     optString
		escalatedTo     optString
		notes           optString
		key             optString
		ts              optString
		runID           optString
		contextStrategy optString
		dir             optString
		session         optString
		title           optString
		exportJSON      optString
		attempt         optInt
		wallMin         optFloat
		tokensIn        optInt
		tokensOut       optInt
		tokensCached    optInt
		costUSD         optFloat
		estTokens       optInt
		nAgents         optInt
		conflicts       optInt
		reworkRounds    optInt
		wallTimeS       optFloat
		accepted        optBool
		rework          optBool
	)
	fs.Var(&scopeJSON, "scope-json", "scope object")
	fs.Var(&contextJSON, "context-json", "context object")
	fs.Var(&gatesJSON, "gates-json", "gates object")
	fs.Var(&baseJSON, "json", "base record object")
	fs.Var(&agent, "agent", "agent name")
	fs.Var(&project, "project", "project name")
	fs.Var(&item, "item", "task id")
	fs.Var(&taskType, "task-type", "task type")
	fs.Var(&difficulty, "difficulty-est", "difficulty")
	fs.Var(&model, "model", "model id")
	fs.Var(&tier, "tier", "tier")
	fs.Var(&result, "result", "result")
	fs.Var(&failReason, "fail-reason", "fail reason")
	fs.Var(&parentRunID, "parent-run-id", "parent run id")
	fs.Var(&escalatedTo, "escalated-to", "escalated model")
	fs.Var(&notes, "notes", "one-line note")
	fs.Var(&key, "key", "key name only")
	fs.Var(&ts, "ts", "timestamp")
	fs.Var(&runID, "run-id", "run id")
	fs.Var(&contextStrategy, "context-strategy", "context strategy")
	fs.Var(&dir, "dir", "working directory for OpenCode lookup")
	fs.Var(&session, "session", "session id or latest")
	fs.Var(&title, "title", "session title substring")
	fs.Var(&exportJSON, "export-json", "saved session export")
	fs.Var(&attempt, "attempt", "attempt number")
	fs.Var(&wallMin, "wall-min", "wall minutes")
	fs.Var(&tokensIn, "tokens-in", "input tokens")
	fs.Var(&tokensOut, "tokens-out", "output tokens")
	fs.Var(&tokensCached, "tokens-cached", "cached input tokens")
	fs.Var(&costUSD, "cost-usd", "actual cost")
	fs.Var(&estTokens, "est-tokens", "planner token estimate")
	fs.Var(&nAgents, "n-agents", "number of agents")
	fs.Var(&conflicts, "conflicts", "conflict count")
	fs.Var(&reworkRounds, "rework-rounds", "rework rounds")
	fs.Var(&wallTimeS, "wall-time-s", "wall seconds")
	fs.Var(&accepted, "accepted-by-agent", "accepted by agent")
	fs.Var(&rework, "rework-needed", "rework needed")

	args = normalizeOptionalBools(args, "accepted-by-agent", "rework-needed")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	rec := NewRecord()
	if baseJSON.set {
		if err := json.Unmarshal([]byte(baseJSON.raw), rec); err != nil {
			fmt.Fprintf(stderr, "cc log: bad --json: %v\n", err)
			return 1
		}
	}
	if scopeJSON.set {
		if err := json.Unmarshal([]byte(scopeJSON.raw), &rec.Scope); err != nil {
			fmt.Fprintf(stderr, "cc log: bad --scope-json: %v\n", err)
			return 1
		}
	}
	if contextJSON.set {
		if err := json.Unmarshal([]byte(contextJSON.raw), &rec.Context); err != nil {
			fmt.Fprintf(stderr, "cc log: bad --context-json: %v\n", err)
			return 1
		}
	}
	if gatesJSON.set {
		if err := json.Unmarshal([]byte(gatesJSON.raw), &rec.Gates); err != nil {
			fmt.Fprintf(stderr, "cc log: bad --gates-json: %v\n", err)
			return 1
		}
	}

	applyString := func(o optString, dst *string) {
		if o.set {
			*dst = o.val
		}
	}
	applyString(agent, &rec.Agent)
	applyString(project, &rec.Project)
	applyString(item, &rec.Item)
	applyString(taskType, &rec.TaskType)
	applyString(difficulty, &rec.DifficultyEst)
	applyString(model, &rec.Model)
	applyString(tier, &rec.Tier)
	applyString(result, &rec.Result)
	applyString(ts, &rec.TS)
	applyString(runID, &rec.RunID)
	applyString(contextStrategy, &rec.Context.Strategy)
	if failReason.set {
		rec.FailReason = &failReason.val
	}
	if parentRunID.set {
		rec.ParentRunID = &parentRunID.val
	}
	if escalatedTo.set {
		rec.EscalatedTo = &escalatedTo.val
	}
	if notes.set {
		rec.Notes = &notes.val
	}
	if key.set {
		rec.Key = &key.val
	}
	if attempt.set {
		rec.Attempt = attempt.val
	}
	if wallMin.set {
		rec.WallMin = &wallMin.val
	}
	if tokensIn.set {
		rec.TokensIn = &tokensIn.val
	}
	if tokensOut.set {
		rec.TokensOut = &tokensOut.val
	}
	if tokensCached.set {
		rec.TokensCached = &tokensCached.val
	}
	if costUSD.set {
		rec.CostUSD = &costUSD.val
	}
	if estTokens.set {
		rec.EstTokens = &estTokens.val
	}
	if nAgents.set {
		rec.NAgents = &nAgents.val
	}
	if conflicts.set {
		rec.Conflicts = &conflicts.val
	}
	if reworkRounds.set {
		rec.ReworkRounds = &reworkRounds.val
	}
	if wallTimeS.set {
		rec.WallTimeS = &wallTimeS.val
	}
	if accepted.set {
		rec.AcceptedByAgent = &accepted.val
	}
	if rework.set {
		rec.ReworkNeeded = &rework.val
	}

	FillDefaults(rec)
	FillFromExport(rec, LoadExport(ExportOptions{
		Dir: dir.val, Session: session.val, Title: title.val,
		ExportJSON: exportJSON.val,
	}))

	var table *pricing.Table
	if t, err := pricing.Load(*pricingPath); err == nil {
		table = t
	} else {
		fmt.Fprintf(stderr, "cc log: pricing unavailable (%v); baseline left null\n", err)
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

// normalizeOptionalBools accepts both `--flag` and `--flag false`, matching the
// original argparse helper, by turning the latter into `--flag=false`.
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
