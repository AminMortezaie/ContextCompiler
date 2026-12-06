// Package orchestrate contains the v1 planner and worker skeleton: it turns a
// planner draft into a deterministic split decision and runs the resulting
// subtasks through a small Runner interface.
package orchestrate

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/aminmortezaie/contextcompiler/internal/pricing"
)

type Subtask struct {
	ID          string   `json:"id"`
	Description string   `json:"description"`
	TargetFiles []string `json:"target_files"`
	EstTokens   int      `json:"est_tokens"`
	TestCmd     string   `json:"test_cmd,omitempty"`
}

type PlanDraft struct {
	Subtasks        []Subtask `json:"subtasks"`
	EstSingleTokens *int      `json:"est_single_tokens"`
}

type Spec struct {
	Task                   string    `json:"task"`
	PlannerModel           string    `json:"planner_model"`
	WorkerModel            string    `json:"worker_model"`
	Split                  bool      `json:"split"`
	SplitReason            string    `json:"split_reason"`
	Subtasks               []Subtask `json:"subtasks"`
	EstSingleTokens        int       `json:"est_single_tokens"`
	EstSplitTokens         int       `json:"est_split_tokens"`
	EstSingleCostUSD       *float64  `json:"est_single_cost_usd"`
	EstSplitCostUSD        *float64  `json:"est_split_cost_usd"`
	PerAgentOverheadTokens int       `json:"per_agent_overhead_tokens"`
}

type SpecOptions struct {
	Task           string
	PlannerModel   string
	WorkerModel    string
	OverheadTokens int
	Pricing        *pricing.Table
}

// BuildSpec applies the v1 rule: split only when the target-file sets are
// pairwise disjoint and the split estimate (including per-agent overhead) is
// strictly cheaper than one agent. Otherwise the plan collapses to one task.
func BuildSpec(draft PlanDraft, opts SpecOptions) (*Spec, error) {
	if len(draft.Subtasks) == 0 {
		return nil, fmt.Errorf("planner returned no subtasks")
	}
	if opts.OverheadTokens < 0 {
		return nil, fmt.Errorf("per-agent overhead must be non-negative")
	}

	subs := make([]Subtask, 0, len(draft.Subtasks))
	seenIDs := map[string]bool{}
	sumTokens := 0
	for i, s := range draft.Subtasks {
		if s.EstTokens < 0 {
			return nil, fmt.Errorf("subtask %d has negative est_tokens", i+1)
		}
		if strings.TrimSpace(s.Description) == "" {
			return nil, fmt.Errorf("subtask %d has no description", i+1)
		}
		id := strings.TrimSpace(s.ID)
		if id == "" || seenIDs[id] {
			id = fmt.Sprintf("t%d", i+1)
		}
		seenIDs[id] = true
		subs = append(subs, Subtask{
			ID:          id,
			Description: s.Description,
			TargetFiles: dedupe(s.TargetFiles),
			EstTokens:   s.EstTokens,
			TestCmd:     strings.TrimSpace(s.TestCmd),
		})
		sumTokens += s.EstTokens
	}

	singleTokens := sumTokens
	if draft.EstSingleTokens != nil && *draft.EstSingleTokens > 0 {
		singleTokens = *draft.EstSingleTokens
	}
	splitTokens := sumTokens + opts.OverheadTokens*len(subs)

	spec := &Spec{
		Task:                   opts.Task,
		PlannerModel:           opts.PlannerModel,
		WorkerModel:            opts.WorkerModel,
		Subtasks:               subs,
		EstSingleTokens:        singleTokens,
		EstSplitTokens:         splitTokens,
		PerAgentOverheadTokens: opts.OverheadTokens,
	}
	if opts.Pricing != nil {
		if c, ok := opts.Pricing.CostTokens(opts.WorkerModel, int64(singleTokens)); ok {
			spec.EstSingleCostUSD = &c
		}
		if c, ok := opts.Pricing.CostTokens(opts.WorkerModel, int64(splitTokens)); ok {
			spec.EstSplitCostUSD = &c
		}
	}

	disjoint := Disjoint(subs)
	switch {
	case len(subs) < 2:
		spec.SplitReason = "planner returned a single subtask"
	case !disjoint:
		spec.SplitReason = "target files overlap across subtasks"
	case spec.EstSingleCostUSD == nil || spec.EstSplitCostUSD == nil:
		spec.SplitReason = "worker price unavailable; cannot prove split is cheaper"
	case *spec.EstSplitCostUSD >= *spec.EstSingleCostUSD:
		spec.SplitReason = fmt.Sprintf("split estimate $%.6f is not cheaper than single $%.6f", *spec.EstSplitCostUSD, *spec.EstSingleCostUSD)
	default:
		spec.Split = true
		spec.SplitReason = fmt.Sprintf("disjoint files and split estimate $%.6f < single $%.6f", *spec.EstSplitCostUSD, *spec.EstSingleCostUSD)
	}

	if !spec.Split {
		spec.Subtasks = []Subtask{{
			ID:          "t1",
			Description: opts.Task,
			TargetFiles: unionFiles(subs),
			EstTokens:   singleTokens,
			TestCmd:     joinTestCmds(subs),
		}}
	}
	return spec, nil
}

// Disjoint reports whether every subtask has at least one target file and no
// file appears in more than one subtask.
func Disjoint(subs []Subtask) bool {
	seen := map[string]bool{}
	for _, s := range subs {
		if len(s.TargetFiles) == 0 {
			return false
		}
		for _, f := range s.TargetFiles {
			f = strings.TrimSpace(f)
			if f == "" || seen[f] {
				return false
			}
			seen[f] = true
		}
	}
	return true
}

func dedupe(files []string) []string {
	if len(files) == 0 {
		return []string{}
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(files))
	for _, f := range files {
		f = strings.TrimSpace(f)
		if f == "" || seen[f] {
			continue
		}
		seen[f] = true
		out = append(out, f)
	}
	return out
}

func unionFiles(subs []Subtask) []string {
	var all []string
	for _, s := range subs {
		all = append(all, s.TargetFiles...)
	}
	return dedupe(all)
}

// joinTestCmds keeps a collapsed task's verification: distinct subtask test
// commands are chained so all of them must pass.
func joinTestCmds(subs []Subtask) string {
	var cmds []string
	seen := map[string]bool{}
	for _, s := range subs {
		cmd := strings.TrimSpace(s.TestCmd)
		if cmd == "" || seen[cmd] {
			continue
		}
		seen[cmd] = true
		cmds = append(cmds, cmd)
	}
	return strings.Join(cmds, " && ")
}

func MarshalSpec(spec *Spec) ([]byte, error) {
	return json.MarshalIndent(spec, "", "  ")
}

// ValidateSpec is used by `cc run` before any worker is invoked.
func ValidateSpec(spec *Spec) []string {
	var errs []string
	if spec == nil || len(spec.Subtasks) == 0 {
		return []string{"plan has no subtasks"}
	}
	seen := map[string]bool{}
	for i, s := range spec.Subtasks {
		if strings.TrimSpace(s.ID) == "" {
			errs = append(errs, fmt.Sprintf("subtask %d has no id", i+1))
		} else if seen[s.ID] {
			errs = append(errs, fmt.Sprintf("duplicate subtask id %q", s.ID))
		}
		seen[s.ID] = true
		if strings.TrimSpace(s.Description) == "" {
			errs = append(errs, fmt.Sprintf("subtask %s has no description", s.ID))
		}
		if s.EstTokens < 0 {
			errs = append(errs, fmt.Sprintf("subtask %s has negative est_tokens", s.ID))
		}
	}
	return errs
}
