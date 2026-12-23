package ecloop

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
)

func writeJSON(w io.Writer, v any) {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func writeError(stdout, stderr io.Writer, err error) int {
	writeJSON(stdout, map[string]string{"error": err.Error()})
	fmt.Fprintln(stderr, "ecloop:", err)
	return 1
}

// Command implements the `cc ecloop` subcommands.
func Command(args []string, stdout, stderr *os.File) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: cc ecloop <compile|contract|gate|observe|settle> [flags]")
		return 2
	}
	switch args[0] {
	case "compile":
		return commandCompile(args[1:], stdout, stderr)
	case "contract":
		return commandContract(args[1:], stdout, stderr)
	case "gate":
		return commandGate(args[1:], stdout, stderr)
	case "observe":
		return commandObserve(args[1:], stdout, stderr)
	case "settle":
		return commandSettle(args[1:], stdout, stderr)
	case "help", "-h", "--help":
		fmt.Fprintln(stdout, "usage: cc ecloop <compile|contract|gate|observe|settle> [flags]")
		return 0
	default:
		fmt.Fprintf(stderr, "ecloop: unknown subcommand %q\n", args[0])
		return 2
	}
}

func newFlagSet(name string, stderr *os.File) *flag.FlagSet {
	fs := flag.NewFlagSet("ecloop "+name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	return fs
}

func parseRepoState(name string, args []string, stderr *os.File) (string, string, bool) {
	fs := newFlagSet(name, stderr)
	repo := fs.String("repo", ".", "repository directory")
	state := fs.String("state", "", "state directory (default: repo .git/cc-ecloop)")
	if err := fs.Parse(args); err != nil {
		return "", "", false
	}
	return strings.TrimSpace(*repo), strings.TrimSpace(*state), true
}

func commandCompile(args []string, stdout, stderr *os.File) int {
	fs := newFlagSet("compile", stderr)
	repo := fs.String("repo", ".", "repository directory")
	state := fs.String("state", "", "state directory (default: repo .git/cc-ecloop)")
	issueFile := fs.String("issue-file", "", "file containing the task issue text")
	model := fs.String("model", DefaultPricingModel, "advisor model")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if strings.TrimSpace(*issueFile) == "" {
		return writeError(stdout, stderr, errors.New("--issue-file is required"))
	}
	issueBytes, err := os.ReadFile(*issueFile)
	if err != nil {
		return writeError(stdout, stderr, err)
	}
	contract, err := Compile(context.Background(), CompileOptions{
		Repo:     *repo,
		Issue:    string(issueBytes),
		StateDir: *state,
		Model:    *model,
	})
	if err != nil {
		return writeError(stdout, stderr, err)
	}
	writeJSON(stdout, contract)
	return 0
}

func commandContract(args []string, stdout, stderr *os.File) int {
	repo, stateDir, ok := parseRepoState("contract", args, stderr)
	if !ok {
		return 2
	}
	_, stateAbs, err := resolveRepoState(repo, stateDir)
	if err != nil {
		return writeError(stdout, stderr, err)
	}
	contract, err := LoadContract(stateAbs)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			err = fmt.Errorf("no ecloop contract in %s (run cc ecloop compile first)", stateAbs)
		}
		return writeError(stdout, stderr, err)
	}
	writeJSON(stdout, contract)
	return 0
}

func decodeToolEvent(r io.Reader, stdout, stderr io.Writer) (ToolEvent, bool) {
	var ev ToolEvent
	if err := json.NewDecoder(r).Decode(&ev); err != nil {
		writeError(stdout, stderr, fmt.Errorf("decode tool event: %w", err))
		return ToolEvent{}, false
	}
	return ev, true
}

func commandGate(args []string, stdout, stderr *os.File) int {
	repo, stateDir, ok := parseRepoState("gate", args, stderr)
	if !ok {
		return 2
	}
	ev, ok := decodeToolEvent(os.Stdin, stdout, stderr)
	if !ok {
		return 1
	}
	decision, err := Gate(repo, stateDir, ev)
	if err != nil {
		return writeError(stdout, stderr, err)
	}
	writeJSON(stdout, decision)
	return 0
}

func commandObserve(args []string, stdout, stderr *os.File) int {
	repo, stateDir, ok := parseRepoState("observe", args, stderr)
	if !ok {
		return 2
	}
	ev, ok := decodeToolEvent(os.Stdin, stdout, stderr)
	if !ok {
		return 1
	}
	s, err := Observe(repo, stateDir, ev)
	if err != nil {
		return writeError(stdout, stderr, err)
	}
	writeJSON(stdout, s)
	return 0
}

func commandSettle(args []string, stdout, stderr *os.File) int {
	repo, stateDir, ok := parseRepoState("settle", args, stderr)
	if !ok {
		return 2
	}
	decision, err := Settle(SettleOptions{Repo: repo, StateDir: stateDir})
	if err != nil {
		return writeError(stdout, stderr, err)
	}
	writeJSON(stdout, decision)
	return 0
}
