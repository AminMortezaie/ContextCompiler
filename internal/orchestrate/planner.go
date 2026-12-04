package orchestrate

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/aminmortezaie/contextcompiler/internal/fieldlog"
)

// PlanFunc is the model-calling seam for planning. Tests inject a fake.
type PlanFunc func(ctx context.Context, task, contextText string) (PlanDraft, error)

type OpenCodePlanner struct {
	Bin   string
	Model string
	Dir   string
}

const DefaultPlannerModel = "opencode-go/glm-5.3"

func PlannerPrompt(task, contextText string) string {
	var b strings.Builder
	b.WriteString("You are the strong planner for a coding task. Split only when separate file sets can be worked on independently. ")
	b.WriteString("Return one JSON object and no prose with this shape:\n")
	b.WriteString(`{"subtasks":[{"id":"t1","description":"exact change","target_files":["path/to/file"],"est_tokens":1000}],"est_single_tokens":2000}`)
	b.WriteString("\nUse exact repository-relative target file paths. est_tokens is an integer estimate. ")
	b.WriteString("est_single_tokens is the estimated total for one agent doing all of it.\n\nTASK:\n")
	b.WriteString(task)
	if strings.TrimSpace(contextText) != "" {
		b.WriteString("\n\nCONTEXT:\n")
		b.WriteString(contextText)
	}
	return b.String()
}

func (p *OpenCodePlanner) Plan(ctx context.Context, task, contextText string) (PlanDraft, error) {
	cmd := exec.CommandContext(ctx, fieldlog.ResolveOpenCodeBin(p.Bin), "run", "--model", p.Model, PlannerPrompt(task, contextText))
	if p.Dir != "" {
		cmd.Dir = p.Dir
	}
	cmd.Env = os.Environ()
	out, err := cmd.Output()
	if err != nil {
		return PlanDraft{}, fmt.Errorf("planner: %w", err)
	}
	return ParsePlanDraft(out)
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
