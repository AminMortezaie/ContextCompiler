package fieldreport

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"strconv"

	"github.com/aminmortezaie/contextcompiler/internal/fieldlog"
	"github.com/aminmortezaie/contextcompiler/internal/pricing"
)

// Command implements `cc report`.
func Command(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("cc report", flag.ContinueOnError)
	fs.SetOutput(stderr)
	logPath := fs.String("log", fieldlog.DefaultLog, "field log JSONL")
	pricingPath := fs.String("pricing", "configs/pricing.json", "pricing table")
	baselineModel := fs.String("baseline-model", fieldlog.DefaultBaselineModel, "counterfactual model")
	asJSON := fs.Bool("json", false, "emit JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	var table *pricing.Table
	if t, err := pricing.Load(*pricingPath); err == nil {
		table = t
	} else {
		fmt.Fprintf(stderr, "cc report: pricing unavailable (%v); baseline computed only from logged values\n", err)
	}

	rep, err := Analyze(*logPath, table, *baselineModel)
	if err != nil {
		fmt.Fprintf(stderr, "cc report: %v\n", err)
		return 1
	}
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(rep); err != nil {
			fmt.Fprintf(stderr, "cc report: %v\n", err)
			return 1
		}
		return 0
	}
	printReport(stdout, rep)
	return 0
}

func printReport(w io.Writer, rep *Report) {
	fmt.Fprintf(w, "log: %s\n", rep.Log)
	fmt.Fprintf(w, "entries=%d runs=%d\n", rep.Entries, rep.Runs)
	fmt.Fprintf(w, "actual: cost=$%s (%d known, %d unknown) tokens_in=%s tokens_out=%s wall_min=%s\n",
		money(rep.ActualCost), rep.ActualCost.Known, rep.ActualCost.Unknown,
		intStat(rep.TokensIn), intStat(rep.TokensOut), floatStat(rep.WallMin))
	fmt.Fprintf(w, "baseline: est_cost=$%s est_time=%ss\n", money(rep.BaselineCost), floatStat(rep.BaselineTime))
	fmt.Fprintf(w, "savings: $%s (%d known, %d unknown)\n", money(rep.Savings), rep.Savings.Known, rep.Savings.Unknown)
	fmt.Fprintf(w, "accept_rate=%s rework_rate=%s\n", rate(rep.Accept), rate(rep.Rework))

	for _, title := range []string{"by model", "by tier"} {
		fmt.Fprintf(w, "\n%s:\n", title)
		groups := rep.ByModel
		if title == "by tier" {
			groups = rep.ByTier
		}
		fmt.Fprintf(w, "  %-40s %6s %12s %12s %12s %12s %8s\n", "name", "runs", "cost", "baseline", "savings", "tokens_in", "accept")
		for _, k := range SortedKeys(groups) {
			g := groups[k]
			fmt.Fprintf(w, "  %-40s %6d %12s %12s %12s %12s %8s\n",
				k, g.Runs, moneyPtr(g.ActualCost), moneyPtr(g.BaselineCost), moneyPtr(g.Savings), intPtr(g.TokensIn), rate(g.Accept))
		}
	}
}

func money(s FloatStat) string {
	if s.Known == 0 {
		return "unknown"
	}
	return strconv.FormatFloat(s.Sum, 'f', 6, 64)
}

func moneyPtr(s FloatStat) string {
	if s.Known == 0 {
		return "unknown"
	}
	return strconv.FormatFloat(s.Sum, 'f', 6, 64)
}

func intStat(s IntStat) string {
	if s.Known == 0 {
		return "unknown"
	}
	return strconv.FormatInt(s.Sum, 10)
}

func intPtr(s IntStat) string {
	if s.Known == 0 {
		return "unknown"
	}
	return strconv.FormatInt(s.Sum, 10)
}

func floatStat(s FloatStat) string {
	if s.Known == 0 {
		return "unknown"
	}
	return strconv.FormatFloat(s.Sum, 'f', 3, 64)
}

func rate(r Rate) string {
	if r.Rate == nil {
		return "unknown"
	}
	return fmt.Sprintf("%.1f%% (%d/%d)", *r.Rate*100, r.Accepted, r.Known)
}
