package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/aminmortezaie/contextcompiler/internal/compilecmd"
	"github.com/aminmortezaie/contextcompiler/internal/fieldlog"
	"github.com/aminmortezaie/contextcompiler/internal/fieldreport"
	"github.com/aminmortezaie/contextcompiler/internal/initproj"
	"github.com/aminmortezaie/contextcompiler/internal/orchestrate"
	"github.com/aminmortezaie/contextcompiler/internal/speccmd"
)

// ToolDef describes one MCP tool and its JSON input schema.
type ToolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

// Tools is the MCP tool catalogue; each tool wraps the matching cc command.
var Tools = []ToolDef{
	{
		Name:        "cc_init",
		Description: "Scan a repository into compact project context (.cc/context.json).",
		InputSchema: schema(map[string]any{
			"repo":         prop("string", "repository path to scan"),
			"out":          prop("string", "output directory (default <repo>/.cc)"),
			"log":          prop("string", "field-log JSONL path"),
			"no_summarize": prop("boolean", "skip module summaries"),
			"force":        prop("boolean", "ignore the summary cache"),
		}, "repo"),
	},
	{
		Name:        "cc_compile",
		Description: "Compile .cc/context.json into a token-budgeted context for a task.",
		InputSchema: schema(map[string]any{
			"repo":      prop("string", "repo root containing .cc/context.json"),
			"context":   prop("string", "explicit context.json path (overrides repo)"),
			"task":      prop("string", "task text to compile for"),
			"task_file": prop("string", "read task text from a file"),
			"budget":    prop("integer", "token budget (default 2000)"),
			"out":       prop("string", "write JSON to this file instead of returning it"),
			"audit":     prop("boolean", "return the full CLI JSON including audit and excluded ids"),
		}, "task"),
	},
	{
		Name:        "cc_spec",
		Description: "Compile a surgical, token-budgeted spec packet for a coding task (openspec|speckit|kiro|json). Use verify=false (default) for instant $0 Layer-1 deterministic specs (<0.5s, HEAD-cached); use verify=true for Layer-2 Hybrid M5 multi-channel recall + code-snippet verification (~$0.006/task, ~10x higher precision and 27-55x less noise) when you need surgical Edit Targets.",
		InputSchema: schema(map[string]any{
			"repo":         prop("string", "repo root (auto-inits .cc/ if missing)"),
			"context":      prop("string", "explicit context.json path (overrides repo)"),
			"task":         prop("string", "task description to compile a spec for"),
			"task_file":    prop("string", "read task description from a file"),
			"budget":       prop("integer", "token budget (default 4000)"),
			"format":       prop("string", "output format: openspec|speckit|kiro|json (default openspec)"),
			"out":          prop("string", "write rendered spec to this file instead of returning it"),
			"out_dir":      prop("string", "write multi-file spec artifacts into this directory"),
			"verify":       prop("boolean", "false (default): instant $0 Layer-1 deterministic spec (<0.5s); true: Layer-2 Hybrid M5 evidence-grounded verifier (~$0.006/task) for high-precision surgical Edit Targets"),
			"verify_model": prop("string", "model override for verify (default opencode-go/deepseek-v4.1-flash)"),
		}, "task"),
	},
	{
		Name:        "cc_plan",
		Description: "Ask the planner for a subtask split and apply the cost rule.",
		InputSchema: schema(map[string]any{
			"task":                  prop("string", "task text"),
			"task_file":             prop("string", "read task text from a file"),
			"context":               prop("string", "optional context file for the planner"),
			"out":                   prop("string", "write plan JSON here instead of returning it"),
			"draft":                 prop("string", "offline planner draft JSON (skips the model)"),
			"dry_run":               prop("boolean", "print the planner prompt and do not call a model"),
			"pricing":               prop("string", "pricing table path"),
			"planner_model":         prop("string", "strong planner model"),
			"worker_model":          prop("string", "worker model for the split cost estimate"),
			"agent_overhead_tokens": prop("integer", "context overhead per split agent"),
			"dir":                   prop("string", "working directory for opencode run"),
			"opencode_bin":          prop("string", "opencode binary"),
		}, "task"),
	},
	{
		Name:        "cc_log",
		Description: "Append one validated v2 field-log row. Arguments map to cc log flags.",
		InputSchema: map[string]any{
			"type":                 "object",
			"additionalProperties": true,
			"description":          "Any cc log flag name (dashes or underscores) to its value.",
		},
	},
	{
		Name:        "cc_report",
		Description: "Aggregate a field log into cost, savings, and acceptance stats.",
		InputSchema: schema(map[string]any{
			"log":            prop("string", "field log JSONL path"),
			"pricing":        prop("string", "pricing table path"),
			"baseline_model": prop("string", "counterfactual model"),
			"json":           prop("boolean", "emit JSON"),
		}),
	},
}

func prop(kind, desc string) map[string]any {
	return map[string]any{"type": kind, "description": desc}
}

func schema(props map[string]any, required ...string) map[string]any {
	s := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func callTool(name string, args map[string]any, stdout, stderr *bytes.Buffer) int {
	switch name {
	case "cc_init":
		repo := stringArg(args, "repo")
		if repo == "" {
			fmt.Fprintln(stderr, "cc_init: repo is required")
			return 2
		}
		var argv []string
		argv = strFlag(argv, args, "out", "--out")
		argv = strFlag(argv, args, "log", "--log")
		argv = boolFlag(argv, args, "no_summarize", "--no-summarize")
		argv = boolFlag(argv, args, "force", "--force")
		argv = append(argv, repo)
		return initproj.Command(argv, stdout, stderr)
	case "cc_compile":
		var argv []string
		argv = strFlag(argv, args, "repo", "--repo")
		argv = strFlag(argv, args, "context", "--context")
		argv = strFlag(argv, args, "task", "--task")
		argv = strFlag(argv, args, "task_file", "--task-file")
		argv = intFlag(argv, args, "budget", "--budget")
		argv = strFlag(argv, args, "out", "--out")

		var cli bytes.Buffer
		if code := compilecmd.Command(argv, &cli, stderr); code != 0 {
			return code
		}
		if stringArg(args, "out") != "" {
			return 0
		}
		if audit, _ := args["audit"].(bool); audit {
			stdout.Write(cli.Bytes())
			return 0
		}
		var full struct {
			Context     string          `json:"compiled_context"`
			Budget      json.RawMessage `json:"budget_usage"`
			SelectedIDs []string        `json:"selected_ids"`
		}
		if err := json.Unmarshal(cli.Bytes(), &full); err != nil {
			stdout.Write(cli.Bytes())
			return 0
		}
		compact, err := json.MarshalIndent(map[string]any{
			"compiled_context": full.Context,
			"budget_usage":     full.Budget,
			"selected_ids":     full.SelectedIDs,
		}, "", "  ")
		if err != nil {
			stdout.Write(cli.Bytes())
			return 0
		}
		stdout.Write(compact)
		stdout.WriteByte('\n')
		return 0
	case "cc_spec":
		var argv []string
		argv = strFlag(argv, args, "repo", "--repo")
		argv = strFlag(argv, args, "context", "--context")
		argv = strFlag(argv, args, "task", "--task")
		argv = strFlag(argv, args, "task_file", "--task-file")
		argv = intFlag(argv, args, "budget", "--budget")
		argv = strFlag(argv, args, "format", "--format")
		argv = strFlag(argv, args, "out", "--out")
		argv = strFlag(argv, args, "out_dir", "--out-dir")
		argv = boolFlag(argv, args, "verify", "--verify")
		argv = strFlag(argv, args, "verify_model", "--verify-model")
		return speccmd.Command(argv, stdout, stderr)
	case "cc_plan":
		var argv []string
		argv = strFlag(argv, args, "task", "--task")
		argv = strFlag(argv, args, "task_file", "--task-file")
		argv = strFlag(argv, args, "context", "--context")
		argv = strFlag(argv, args, "out", "--out")
		argv = strFlag(argv, args, "draft", "--draft")
		argv = boolFlag(argv, args, "dry_run", "--dry-run")
		argv = strFlag(argv, args, "pricing", "--pricing")
		argv = strFlag(argv, args, "planner_model", "--planner-model")
		argv = strFlag(argv, args, "worker_model", "--worker-model")
		argv = intFlag(argv, args, "agent_overhead_tokens", "--agent-overhead-tokens")
		argv = strFlag(argv, args, "dir", "--dir")
		argv = strFlag(argv, args, "opencode_bin", "--opencode-bin")
		return orchestrate.CommandPlan(argv, stdout, stderr)
	case "cc_log":
		return fieldlog.Command(logArgs(args), stdout, stderr)
	case "cc_report":
		var argv []string
		argv = strFlag(argv, args, "log", "--log")
		argv = strFlag(argv, args, "pricing", "--pricing")
		argv = strFlag(argv, args, "baseline_model", "--baseline-model")
		argv = boolFlag(argv, args, "json", "--json")
		return fieldreport.Command(argv, stdout, stderr)
	case "cc_search":
		return searchTool(args, stdout, stderr)
	case "cc_outline":
		return outlineTool(args, stdout, stderr)
	case "cc_impact":
		return impactTool(args, stdout, stderr)
	case "cc_adrs":
		return adrsTool(args, stdout, stderr)
	}
	fmt.Fprintf(stderr, "cc mcp: unknown tool %s\n", name)
	return 2
}

// logArgs forwards an arbitrary argument map as --key value pairs.
func logArgs(args map[string]any) []string {
	keys := make([]string, 0, len(args))
	for k := range args {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var argv []string
	for _, k := range keys {
		v := args[k]
		flag := "--" + strings.ReplaceAll(k, "_", "-")
		if b, ok := v.(bool); ok {
			argv = append(argv, flag, strconv.FormatBool(b))
			continue
		}
		argv = append(argv, flag, fmt.Sprint(v))
	}
	return argv
}

func stringArg(args map[string]any, key string) string {
	v, ok := args[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

func strFlag(argv []string, args map[string]any, key, flag string) []string {
	s := stringArg(args, key)
	if s == "" {
		return argv
	}
	return append(argv, flag, s)
}

func intFlag(argv []string, args map[string]any, key, flag string) []string {
	v, ok := args[key]
	if !ok || v == nil {
		return argv
	}
	switch n := v.(type) {
	case float64:
		return append(argv, flag, strconv.Itoa(int(n)))
	case int:
		return append(argv, flag, strconv.Itoa(n))
	case string:
		return append(argv, flag, n)
	default:
		return append(argv, flag, fmt.Sprint(v))
	}
}

func boolFlag(argv []string, args map[string]any, key, flag string) []string {
	if b, ok := args[key].(bool); ok && b {
		return append(argv, flag)
	}
	return argv
}
