// Package fieldreport aggregates field-log rows (v1 and v2) without treating
// unknown values as zero.
package fieldreport

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"sort"

	"github.com/aminmortezaie/contextcompiler/internal/fieldlog"
	"github.com/aminmortezaie/contextcompiler/internal/pricing"
)

type IntStat struct {
	Sum     int64 `json:"sum"`
	Known   int   `json:"known"`
	Unknown int   `json:"unknown"`
}

type FloatStat struct {
	Sum     float64 `json:"sum"`
	Known   int     `json:"known"`
	Unknown int     `json:"unknown"`
}

type Rate struct {
	Accepted int      `json:"accepted"`
	Known    int      `json:"known"`
	Rate     *float64 `json:"rate"`
}

type Metrics struct {
	Entries      int       `json:"entries"`
	Runs         int       `json:"runs"`
	TokensIn     IntStat   `json:"tokens_in"`
	TokensOut    IntStat   `json:"tokens_out"`
	TokensCached IntStat   `json:"tokens_cached"`
	WallMin      FloatStat `json:"wall_min"`
	ActualCost   FloatStat `json:"actual_cost_usd"`
	BaselineCost FloatStat `json:"baseline_est_cost_usd"`
	BaselineTime FloatStat `json:"baseline_est_time_s"`
	Savings      FloatStat `json:"savings_usd"`
	Accept       Rate      `json:"accept_rate"`
	Rework       Rate      `json:"rework_rate"`

	runIDs map[string]bool
}

type Report struct {
	Log string `json:"log"`
	Metrics
	ByModel map[string]*Metrics `json:"by_model"`
	ByTier  map[string]*Metrics `json:"by_tier"`
}

func newMetrics() *Metrics { return &Metrics{runIDs: map[string]bool{}} }

func (m *Metrics) addInt(stat *IntStat, v *int) {
	if v == nil {
		stat.Unknown++
		return
	}
	stat.Known++
	stat.Sum += int64(*v)
}

func (m *Metrics) addFloat(stat *FloatStat, v *float64) {
	if v == nil {
		stat.Unknown++
		return
	}
	stat.Known++
	stat.Sum += *v
}

func (m *Metrics) add(row map[string]any, runID string, table *pricing.Table, baselineModel string) {
	m.Entries++
	if runID != "" {
		m.runIDs[runID] = true
	}

	tokensIn := tokenField(row, "tokens_in")
	tokensOut := tokenField(row, "tokens_out")
	tokensCached := tokenField(row, "tokens_cached")
	estTokens := intField(row, "est_tokens")
	actualCost := costField(row, "cost_usd")
	wall := wallField(row, "wall_min")
	if wall == nil {
		if seconds := wallField(row, "wall_time_s"); seconds != nil {
			minutes := *seconds / 60.0
			wall = &minutes
		}
	}

	m.addInt(&m.TokensIn, tokensIn)
	m.addInt(&m.TokensOut, tokensOut)
	m.addInt(&m.TokensCached, tokensCached)
	m.addFloat(&m.WallMin, wall)
	m.addFloat(&m.ActualCost, actualCost)

	baseCost, baseTime := baselineValues(row, tokensIn, tokensOut, tokensCached, estTokens, table, baselineModel)
	m.addFloat(&m.BaselineCost, baseCost)
	m.addFloat(&m.BaselineTime, baseTime)

	var savings *float64
	if v := floatField(row, "savings_usd"); v != nil {
		savings = v
	} else if baseCost != nil && actualCost != nil {
		s := *baseCost - *actualCost
		savings = &s
	}
	m.addFloat(&m.Savings, savings)

	if v := boolField(row, "accepted_by_agent"); v != nil {
		m.Accept.Known++
		if *v {
			m.Accept.Accepted++
		}
	}
	if v := boolField(row, "rework_needed"); v != nil {
		m.Rework.Known++
		if *v {
			m.Rework.Accepted++
		}
	}
}

func (m *Metrics) finalize() {
	m.Runs = len(m.runIDs)
	if m.Accept.Known > 0 {
		r := float64(m.Accept.Accepted) / float64(m.Accept.Known)
		m.Accept.Rate = &r
	}
	if m.Rework.Known > 0 {
		r := float64(m.Rework.Accepted) / float64(m.Rework.Known)
		m.Rework.Rate = &r
	}
}

// Analyze reads a JSONL log, tolerating v1 rows. A malformed line is an error.
func Analyze(path string, table *pricing.Table, baselineModel string) (*Report, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	rep := &Report{Log: path, Metrics: *newMetrics(), ByModel: map[string]*Metrics{}, ByTier: map[string]*Metrics{}}

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	lineNo := 0
	v1Seq := 0
	for sc.Scan() {
		lineNo++
		line := sc.Bytes()
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var row map[string]any
		if err := json.Unmarshal(line, &row); err != nil {
			return nil, fmt.Errorf("%s:%d: %w", path, lineNo, err)
		}
		isV2 := rowIsV2(row)
		runID := ""
		if isV2 {
			runID = stringField(row, "run_id")
		}
		if runID == "" {
			v1Seq++
			runID = fmt.Sprintf("line-%d", v1Seq)
		}
		model := stringField(row, "model")
		tier := stringField(row, "tier")
		if tier == "" && model != "" {
			tier = fieldlog.InferTier(model)
		}
		if model == "" {
			model = "unknown"
		}
		if tier == "" {
			tier = "unknown"
		}

		rep.add(row, runID, table, baselineModel)
		mg := rep.ByModel[model]
		if mg == nil {
			mg = newMetrics()
			rep.ByModel[model] = mg
		}
		mg.add(row, runID, table, baselineModel)
		tg := rep.ByTier[tier]
		if tg == nil {
			tg = newMetrics()
			rep.ByTier[tier] = tg
		}
		tg.add(row, runID, table, baselineModel)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	rep.finalize()
	for _, g := range rep.ByModel {
		g.finalize()
	}
	for _, g := range rep.ByTier {
		g.finalize()
	}
	return rep, nil
}

func baselineValues(row map[string]any, in, out, cached, est *int, table *pricing.Table, baselineModel string) (*float64, *float64) {
	if b, ok := row["baseline"].(map[string]any); ok {
		return floatField(b, "est_cost_usd"), floatField(b, "est_time_s")
	}
	if table == nil || baselineModel == "" {
		return nil, nil
	}
	var cost *float64
	if in != nil && out != nil {
		var cachedTokens int64
		if cached != nil {
			cachedTokens = int64(*cached)
		}
		if v, ok := table.CostWithCached(baselineModel, int64(*in), int64(*out), cachedTokens); ok {
			cost = &v
		}
	} else if est != nil {
		if v, ok := table.Cost(baselineModel, int64(*est), 0); ok {
			cost = &v
		}
	}
	var tm *float64
	if out != nil {
		if v, ok := table.TimeForOutput(baselineModel, int64(*out)); ok {
			tm = &v
		}
	} else if est != nil {
		if v, ok := table.TimeForOutput(baselineModel, int64(*est)); ok {
			tm = &v
		}
	}
	return cost, tm
}

func tokenField(row map[string]any, key string) *int {
	n, ok := intOK(row[key])
	if !ok {
		return nil
	}
	// v1 rows used 0 as "unknown"; newer rows can legitimately be free.
	if !rowIsV2(row) && n == 0 {
		return nil
	}
	return &n
}

func costField(row map[string]any, key string) *float64 {
	n, ok := fieldlog.NumberOK(row[key])
	if !ok {
		return nil
	}
	if !rowIsV2(row) && n == 0 {
		return nil
	}
	return &n
}

func wallField(row map[string]any, key string) *float64 {
	n, ok := fieldlog.NumberOK(row[key])
	if !ok {
		return nil
	}
	if !rowIsV2(row) && n == 0 {
		return nil
	}
	return &n
}

func intField(row map[string]any, key string) *int {
	n, ok := intOK(row[key])
	if !ok {
		return nil
	}
	return &n
}

func floatField(row map[string]any, key string) *float64 {
	n, ok := fieldlog.NumberOK(row[key])
	if !ok {
		return nil
	}
	return &n
}

func boolField(row map[string]any, key string) *bool {
	v, ok := row[key].(bool)
	if !ok {
		return nil
	}
	return &v
}

func stringField(row map[string]any, key string) string {
	v, _ := row[key].(string)
	return v
}

func rowIsV2(row map[string]any) bool {
	n, ok := fieldlog.NumberOK(row["v"])
	return ok && int(n) == 2
}

func intOK(v any) (int, bool) {
	f, ok := fieldlog.NumberOK(v)
	if !ok {
		return 0, false
	}
	return int(f), true
}

func SortedKeys[T any](m map[string]T) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
