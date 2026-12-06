// Package fieldlog appends validated ContextCompiler field-log v2 rows and
// computes the counterfactual baseline from the checked-in pricing table.
package fieldlog

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/aminmortezaie/contextcompiler/internal/pricing"
)

// DefaultLogPath is the --log default: CC_FIELD_LOG, then $HOME/.cc/runs.jsonl,
// then a relative .cc/runs.jsonl when the home directory is unavailable.
func DefaultLogPath() string {
	if v := os.Getenv("CC_FIELD_LOG"); v != "" {
		return v
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".cc", "runs.jsonl")
	}
	return filepath.Join(".cc", "runs.jsonl")
}

const DefaultBaselineModel = "anthropic/claude-sonnet-5.5"

var (
	TaskTypes    = map[string]bool{"css": true, "logic": true, "bugfix": true, "refactor": true, "test": true, "review": true, "design": true, "docs": true, "mgmt": true, "research": true}
	Difficulties = map[string]bool{"trivial": true, "routine": true, "hard": true}
	Tiers        = map[string]bool{"free": true, "flash": true, "mid": true, "pro": true}
	Strategies   = map[string]bool{"hand_picked": true, "full_files": true, "snippets": true, "summary": true, "grep_hits": true, "none": true}
	Results      = map[string]bool{"pass": true, "fail": true, "no_diff": true, "timeout": true, "error": true}
	FailReasons  = map[string]bool{"missing_context": true, "wrong_file": true, "misread_task": true, "syntax": true, "test_fail": true, "style": true, "hallucinated_api": true, "overflow": true, "other": true}
	GateValues   = map[string]bool{"pass": true, "fail": true, "n/a": true}
	GateNames    = []string{"tests", "lint", "ponytail", "overflow"}
)

type Scope struct {
	FilesTouched   *int `json:"files_touched"`
	LOCChanged     *int `json:"loc_changed"`
	RepoFilesTotal *int `json:"repo_files_total"`
}

type Context struct {
	Strategy     string   `json:"strategy"`
	Files        []string `json:"files"`
	CharsTotal   *int     `json:"chars_total"`
	CharsTask    *int     `json:"chars_task"`
	CharsFiles   *int     `json:"chars_files"`
	CharsHistory *int     `json:"chars_history"`
	CharsRules   *int     `json:"chars_rules"`
}

type Gates struct {
	Tests    string `json:"tests"`
	Lint     string `json:"lint"`
	Ponytail string `json:"ponytail"`
	Overflow string `json:"overflow"`
}

type Baseline struct {
	Model      string   `json:"model"`
	EstCostUSD *float64 `json:"est_cost_usd"`
	EstTimeS   *float64 `json:"est_time_s"`
	Method     string   `json:"method"`
}

// Record is one schema-v2 line. The v1 orchestrator fields are appended after
// notes.
type Record struct {
	V               int      `json:"v"`
	RunID           string   `json:"run_id"`
	ParentRunID     *string  `json:"parent_run_id"`
	TS              string   `json:"ts"`
	Agent           string   `json:"agent"`
	Project         string   `json:"project"`
	Item            string   `json:"item"`
	TaskType        string   `json:"task_type"`
	DifficultyEst   string   `json:"difficulty_est"`
	Scope           Scope    `json:"scope"`
	Model           string   `json:"model"`
	Tier            string   `json:"tier"`
	Key             *string  `json:"key"`
	Context         Context  `json:"context"`
	Attempt         int      `json:"attempt"`
	Result          string   `json:"result"`
	FailReason      *string  `json:"fail_reason"`
	Gates           Gates    `json:"gates"`
	AcceptedByAgent *bool    `json:"accepted_by_agent"`
	ReworkNeeded    *bool    `json:"rework_needed"`
	TokensIn        *int     `json:"tokens_in"`
	TokensOut       *int     `json:"tokens_out"`
	TokensCached    *int     `json:"tokens_cached"`
	CostUSD         *float64 `json:"cost_usd"`
	WallMin         *float64 `json:"wall_min"`
	EscalatedTo     *string  `json:"escalated_to"`
	Notes           *string  `json:"notes"`

	EstTokens    *int      `json:"est_tokens"`
	NAgents      *int      `json:"n_agents"`
	Conflicts    *int      `json:"conflicts"`
	ReworkRounds *int      `json:"rework_rounds"`
	WallTimeS    *float64  `json:"wall_time_s"`
	Baseline     *Baseline `json:"baseline"`
	SavingsUSD   *float64  `json:"savings_usd"`
}

var utc4 = time.FixedZone("UTC+4", 4*60*60)

func NowISO() string {
	return time.Now().In(utc4).Format("2006-01-02T15:04:05-07:00")
}

func MakeRunID(agent string) string {
	if agent == "" {
		agent = "agent"
	}
	stamp := time.Now().In(utc4).Format("20060102-1504")
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, 2)
	if _, err := rand.Read(b); err != nil {
		b[0], b[1] = 0, 0
	}
	return fmt.Sprintf("%s-%s-%c%c", agent, stamp, alphabet[int(b[0])%len(alphabet)], alphabet[int(b[1])%len(alphabet)])
}

// InferTier maps a model id to its cost tier.
func InferTier(model string) string {
	m := strings.ToLower(model)
	switch {
	case strings.Contains(m, "free") || strings.HasPrefix(m, "opencode/"):
		return "free"
	case strings.Contains(m, "deepseek-v4.1-flash"):
		return "flash"
	case strings.Contains(m, "glm-5.3"):
		return "mid"
	case strings.Contains(m, "kimi") || strings.Contains(m, "-pro"):
		return "pro"
	default:
		return "flash"
	}
}

func NewRecord() *Record {
	return &Record{
		V:       2,
		Attempt: 1,
		Scope:   Scope{},
		Context: Context{Files: []string{}},
		Gates:   Gates{Tests: "n/a", Lint: "n/a", Ponytail: "n/a", Overflow: "n/a"},
	}
}

// FillDefaults supplies required defaults, leaving unknown values nil.
func FillDefaults(rec *Record) {
	if rec.V == 0 {
		rec.V = 2
	}
	if rec.RunID == "" {
		rec.RunID = MakeRunID(rec.Agent)
	}
	if rec.TS == "" {
		rec.TS = NowISO()
	}
	if rec.Attempt == 0 {
		rec.Attempt = 1
	}
	if rec.Tier == "" && rec.Model != "" {
		rec.Tier = InferTier(rec.Model)
	}
	if rec.Context.Files == nil {
		rec.Context.Files = []string{}
	}
	if rec.Gates.Tests == "" {
		rec.Gates.Tests = "n/a"
	}
	if rec.Gates.Lint == "" {
		rec.Gates.Lint = "n/a"
	}
	if rec.Gates.Ponytail == "" {
		rec.Gates.Ponytail = "n/a"
	}
	if rec.Gates.Overflow == "" {
		rec.Gates.Overflow = "n/a"
	}
}

// Validate checks required fields and type-checks the optional fields. Unknown
// optional fields are valid.
func Validate(rec *Record) []string {
	var errs []string
	add := func(format string, args ...any) { errs = append(errs, fmt.Sprintf(format, args...)) }

	for _, k := range []struct {
		name string
		val  string
	}{
		{"agent", rec.Agent}, {"project", rec.Project}, {"item", rec.Item},
		{"task_type", rec.TaskType}, {"difficulty_est", rec.DifficultyEst},
		{"model", rec.Model}, {"tier", rec.Tier}, {"result", rec.Result},
	} {
		if k.val == "" {
			add("missing required field: %s", k.name)
		}
	}
	if !TaskTypes[rec.TaskType] {
		add("bad task_type: %q", rec.TaskType)
	}
	if !Difficulties[rec.DifficultyEst] {
		add("bad difficulty_est: %q", rec.DifficultyEst)
	}
	if !Tiers[rec.Tier] {
		add("bad tier: %q", rec.Tier)
	}
	if !Results[rec.Result] {
		add("bad result: %q", rec.Result)
	}
	if rec.V != 2 {
		add("bad v: %d (expected 2)", rec.V)
	}
	if !Strategies[rec.Context.Strategy] {
		add("bad context.strategy: %q", rec.Context.Strategy)
	}
	if rec.Context.Files == nil {
		add("context.files must be a list")
	}
	for _, k := range GateNames {
		v := gateValue(rec.Gates, k)
		if !GateValues[v] {
			add("bad gates.%s: %q", k, v)
		}
	}
	if rec.FailReason != nil && !FailReasons[*rec.FailReason] {
		add("bad fail_reason: %q", *rec.FailReason)
	}
	if rec.Attempt <= 0 {
		add("attempt must be a positive int")
	}
	for _, k := range []struct {
		name string
		val  *int
	}{{"tokens_in", rec.TokensIn}, {"tokens_out", rec.TokensOut}, {"tokens_cached", rec.TokensCached}, {"est_tokens", rec.EstTokens}, {"n_agents", rec.NAgents}, {"conflicts", rec.Conflicts}, {"rework_rounds", rec.ReworkRounds}} {
		if k.val != nil && *k.val < 0 {
			add("%s must be non-negative or null", k.name)
		}
	}
	for _, k := range []struct {
		name string
		val  *float64
	}{{"cost_usd", rec.CostUSD}, {"wall_min", rec.WallMin}, {"wall_time_s", rec.WallTimeS}, {"savings_usd", rec.SavingsUSD}} {
		if k.val != nil && (*k.val < 0 && k.name != "savings_usd") {
			add("%s must be non-negative or null", k.name)
		}
	}
	return errs
}

func gateValue(g Gates, name string) string {
	switch name {
	case "tests":
		return g.Tests
	case "lint":
		return g.Lint
	case "ponytail":
		return g.Ponytail
	case "overflow":
		return g.Overflow
	default:
		return ""
	}
}

// ComputeBaseline prices the run's actual tokens (or the planner estimate when
// actual tokens are unknown) at the baseline model's input/output rates. It
// never calls the baseline model.
func ComputeBaseline(rec *Record, table *pricing.Table, baselineModel string) {
	if rec == nil || table == nil || baselineModel == "" {
		return
	}
	b := &Baseline{Model: baselineModel, Method: "pricing_table"}

	if rec.TokensIn != nil && rec.TokensOut != nil {
		var cached int64
		if rec.TokensCached != nil {
			cached = int64(*rec.TokensCached)
		}
		if usd, ok := table.CostWithCached(baselineModel, int64(*rec.TokensIn), int64(*rec.TokensOut), cached); ok {
			b.EstCostUSD = &usd
		}
	} else if rec.EstTokens != nil {
		// Conservative fallback: treat the planner's total estimate as input
		// tokens, so we do not inflate the counterfactual output bill.
		if usd, ok := table.Cost(baselineModel, int64(*rec.EstTokens), 0); ok {
			b.EstCostUSD = &usd
		}
	}

	var out int64
	haveOut := false
	if rec.TokensOut != nil {
		out, haveOut = int64(*rec.TokensOut), true
	} else if rec.EstTokens != nil {
		out, haveOut = int64(*rec.EstTokens), true
	}
	if haveOut {
		if sec, ok := table.TimeForOutput(baselineModel, out); ok {
			b.EstTimeS = &sec
		}
	}

	rec.Baseline = b
	if b.EstCostUSD != nil && rec.CostUSD != nil {
		s := *b.EstCostUSD - *rec.CostUSD
		rec.SavingsUSD = &s
	}
}

// Append serialises the record and appends it under an exclusive file lock. It
// never truncates or rewrites existing lines.
func Append(path string, rec *Record) error {
	line, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	if _, err := f.Write(append(line, '\n')); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	return nil
}

func Round3(v float64) float64 { return math.Round(v*1000) / 1000 }
