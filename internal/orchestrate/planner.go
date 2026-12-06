package orchestrate

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/aminmortezaie/contextcompiler/internal/fieldlog"
)

// PlanFunc is the model-calling seam for planning. Tests inject a fake.
type PlanFunc func(ctx context.Context, task, contextText string) (PlanDraft, error)

type OpenCodePlanner struct {
	Bin   string
	Model string
	Dir   string
	// LogPath, when set, records the planner call as a field-log row.
	LogPath    string
	Agent      string
	Project    string
	TaskType   string
	Difficulty string
}

const DefaultPlannerModel = "opencode-go/glm-5.3"

func PlannerPrompt(task, contextText string) string {
	var b strings.Builder
	b.WriteString("You are the strong planner for a coding task. Split only when separate file sets can be worked on independently. ")
	b.WriteString("Return one JSON object and no prose with this shape:\n")
	b.WriteString(`{"subtasks":[{"id":"t1","description":"exact change","target_files":["path/to/file"],"est_tokens":1000,"test_cmd":"go test ./pkg"}],"est_single_tokens":2000}`)
	b.WriteString("\nUse exact repository-relative target file paths. est_tokens is an integer estimate. ")
	b.WriteString("test_cmd is optional: when the change has a focused verification command, include the exact shell command. ")
	b.WriteString("est_single_tokens is the estimated total for one agent doing all of it.\n\nTASK:\n")
	b.WriteString(task)
	if strings.TrimSpace(contextText) != "" {
		b.WriteString("\n\nCONTEXT:\n")
		b.WriteString(contextText)
	}
	return b.String()
}

func (p *OpenCodePlanner) Plan(ctx context.Context, task, contextText string) (PlanDraft, error) {
	out, err := captureOpenCode(ctx, p.Bin, p.Dir, childEnv(p.Model, p.Dir), "run", "--auto", "--model", p.Model, PlannerPrompt(task, contextText))
	if err != nil {
		p.logCall("fail", err)
		return PlanDraft{}, fmt.Errorf("planner: %w", err)
	}
	draft, err := ParsePlanDraft(out)
	if err != nil {
		p.logCall("fail", err)
		return PlanDraft{}, err
	}
	p.logCall("pass", nil)
	return draft, nil
}

// logCall appends one planner row. Cost comes from the OpenCode session export;
// when it is unavailable the row keeps a null cost rather than a fabricated 0.
func (p *OpenCodePlanner) logCall(result string, failure error) {
	if p.LogPath == "" {
		return
	}
	rec := fieldlog.NewRecord()
	rec.Agent = p.Agent
	if rec.Agent == "" {
		rec.Agent = "cc"
	}
	rec.Project = p.Project
	rec.Item = "cc-plan"
	rec.TaskType = p.TaskType
	if rec.TaskType == "" {
		rec.TaskType = "mgmt"
	}
	rec.DifficultyEst = p.Difficulty
	if rec.DifficultyEst == "" {
		rec.DifficultyEst = "routine"
	}
	rec.Model = p.Model
	rec.Result = result
	rec.Context.Strategy = "none"
	n := 1
	rec.NAgents = &n
	exp, expErr := fieldlog.LoadExport(fieldlog.ExportOptions{Dir: p.Dir, Session: "latest", Bin: p.Bin})
	fieldlog.FillFromExport(rec, exp)
	fieldlog.FillDefaults(rec)
	var notes []string
	if failure != nil {
		notes = append(notes, failure.Error())
	}
	if expErr != nil {
		notes = append(notes, "actuals unavailable: "+expErr.Error())
	}
	if len(notes) > 0 {
		s := strings.Join(notes, "; ")
		rec.Notes = &s
	}
	if result != "pass" {
		reason := "other"
		rec.FailReason = &reason
	}
	if errs := fieldlog.Validate(rec); len(errs) > 0 {
		return
	}
	_ = fieldlog.Append(p.LogPath, rec)
}

// ParsePlanDraft extracts the first JSON object from model output and validates
// its shape.
func ParsePlanDraft(out []byte) (PlanDraft, error) {
	s := string(out)
	start := strings.Index(s, "{")
	end := strings.LastIndex(s, "}")
	if start < 0 || end <= start {
		return PlanDraft{}, fmt.Errorf("planner output has no JSON object")
	}
	var d PlanDraft
	if err := json.Unmarshal([]byte(s[start:end+1]), &d); err != nil {
		return PlanDraft{}, fmt.Errorf("planner JSON: %w", err)
	}
	if len(d.Subtasks) == 0 {
		return PlanDraft{}, fmt.Errorf("planner JSON has no subtasks")
	}
	return d, nil
}
