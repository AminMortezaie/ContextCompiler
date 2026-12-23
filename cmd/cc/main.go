// Command cc is the ContextCompiler v1 orchestrator CLI.
package main

import (
	"fmt"
	"os"

	"github.com/aminmortezaie/contextcompiler/internal/compilecmd"
	"github.com/aminmortezaie/contextcompiler/internal/dotenv"
	"github.com/aminmortezaie/contextcompiler/internal/ecloop"
	"github.com/aminmortezaie/contextcompiler/internal/fieldlog"
	"github.com/aminmortezaie/contextcompiler/internal/fieldreport"
	"github.com/aminmortezaie/contextcompiler/internal/initproj"
	"github.com/aminmortezaie/contextcompiler/internal/liveplan"
	"github.com/aminmortezaie/contextcompiler/internal/mcp"
	"github.com/aminmortezaie/contextcompiler/internal/orchestrate"
	"github.com/aminmortezaie/contextcompiler/internal/speccmd"
)

func main() {
	dotenv.LoadDefaults()
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) == 0 {
		usage(os.Stderr)
		return 2
	}
	switch args[0] {
	case "init":
		return initproj.Command(args[1:], os.Stdout, os.Stderr)
	case "install-cbm":
		return initproj.InstallCommand(args[1:], os.Stdout, os.Stderr)
	case "compile":
		return compilecmd.Command(args[1:], os.Stdout, os.Stderr)
	case "spec":
		return speccmd.Command(args[1:], os.Stdout, os.Stderr)
	case "log":
		return fieldlog.Command(args[1:], os.Stdout, os.Stderr)
	case "report":
		return fieldreport.Command(args[1:], os.Stdout, os.Stderr)
	case "plan":
		return orchestrate.CommandPlan(args[1:], os.Stdout, os.Stderr)
	case "run":
		return orchestrate.CommandRun(args[1:], os.Stdout, os.Stderr)
	case "do":
		return orchestrate.CommandDo(args[1:], os.Stdout, os.Stderr)
	case "mcp":
		return mcp.Command(args[1:], os.Stdout, os.Stderr)
	case "ecloop":
		return ecloop.Command(args[1:], os.Stdout, os.Stderr)
	case "liveplan":
		return liveplan.Command(args[1:], os.Stdout, os.Stderr)
	case "help", "-h", "--help":
		usage(os.Stdout)
		return 0
	default:
		fmt.Fprintf(os.Stderr, "cc: unknown command %q\n", args[0])
		usage(os.Stderr)
		return 2
	}
}

func usage(w *os.File) {
	fmt.Fprint(w, `cc — ContextCompiler v1 orchestrator

usage:
  cc init [flags]     scan a repo into compact project context
  cc install-cbm [dir] download the pinned codebase-memory-mcp used by cc init
  cc compile [flags]   compile .cc/context.json for a task
  cc spec [flags]      compile a deterministic spec packet (openspec|speckit|kiro|json)
  cc log [flags]       append one validated v2 field-log row
  cc report [flags]    aggregate a field log (v1 and v2 rows)
  cc plan [flags]      partition .cc/context.json into a disjoint PlanDAG
  cc run [flags]       execute a PlanDAG in isolated worktrees (or legacy plan)
  cc do [flags] <task> init-if-stale, compile, plan, run, report cost/savings
  cc mcp [--readonly]  serve MCP tools over stdio (--readonly: discovery tools only)
  cc ecloop <compile|contract|gate|observe|settle> [flags]  evidence contract + gate state (JSON)
  cc liveplan <init|step|observe|turn|settle> [flags]  LivePlan drift monitor + advisor (JSON)

Run "cc <command> -h" for flags.
`)
}
