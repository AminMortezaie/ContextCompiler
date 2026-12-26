package rederive

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
)

// Command implements "cc rederive <scan|ask|compile> [flags]".
func Command(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		usage(stderr)
		if len(args) == 0 {
			return 2
		}
		return 0
	}
	switch args[0] {
	case "scan":
		return cmdScan(args[1:], stdout, stderr)
	case "ask":
		return cmdAsk(args[1:], stdout, stderr)
	case "compile":
		return cmdCompile(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "cc rederive: unknown subcommand %q\n", args[0])
		usage(stderr)
		return 2
	}
}

func usage(w io.Writer) {
	fmt.Fprint(w, `usage: cc rederive <scan|ask|compile> [flags]

subcommands:
  scan     deterministic zero-token static + git blind-spot dossier
  ask      generate symbol-anchored architectural "why" questions + hypotheses
  compile  compile .contextcompiler/adrs/ into a byte-stable fixed prefix
`)
}

func cmdScan(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("cc rederive scan", flag.ContinueOnError)
	fs.SetOutput(stderr)
	repo := fs.String("repo", ".", "repository root")
	asJSON := fs.Bool("json", false, "emit JSON instead of Markdown")
	maxSpots := fs.Int("max-spots", 24, "maximum blind spots to emit")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	d, err := Scan(*repo, ScanOptions{MaxBlindSpots: *maxSpots})
	if err != nil {
		fmt.Fprintf(stderr, "cc rederive scan: %v\n", err)
		return 1
	}
	if *asJSON {
		b, _ := json.MarshalIndent(d, "", "  ")
		_, _ = stdout.Write(append(b, '\n'))
		return 0
	}
	_, _ = io.WriteString(stdout, d.FormatMarkdown())
	return 0
}

func cmdAsk(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("cc rederive ask", flag.ContinueOnError)
	fs.SetOutput(stderr)
	repo := fs.String("repo", ".", "repository root")
	mode := fs.String("mode", string(ModeHybrid), "prompt-only|static-graph|hybrid")
	model := fs.String("model", DefaultAPIModel, "API model name")
	maxQ := fs.Int("max-questions", 0, "maximum questions (default 10 prompt-only, 12 otherwise)")
	outFile := fs.String("out", "", "write JSON result to file")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	res, err := Ask(context.Background(), *repo, AskOptions{
		Mode:         AskMode(*mode),
		Model:        *model,
		MaxQuestions: *maxQ,
	})
	if err != nil {
		fmt.Fprintf(stderr, "cc rederive ask: %v\n", err)
		return 1
	}
	b, _ := json.MarshalIndent(res, "", "  ")
	b = append(b, '\n')
	if *outFile != "" {
		if err := os.WriteFile(*outFile, b, 0o644); err != nil {
			fmt.Fprintf(stderr, "cc rederive ask: %v\n", err)
			return 1
		}
		return 0
	}
	_, _ = stdout.Write(b)
	return 0
}

func cmdCompile(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("cc rederive compile", flag.ContinueOnError)
	fs.SetOutput(stderr)
	repo := fs.String("repo", ".", "repository root containing .contextcompiler/adrs/")
	fromJSON := fs.String("from", "", "optional JSON array of ADRCard answers to import first")
	budget := fs.Int("budget", 1500, "token budget for fixed ADR prefix")
	asJSON := fs.Bool("json", false, "emit JSON metadata + prefix")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *fromJSON != "" {
		if _, err := ImportAnswersJSON(*repo, *fromJSON); err != nil {
			fmt.Fprintf(stderr, "cc rederive compile: import %v\n", err)
			return 1
		}
	}
	cp, err := CompilePrefix(*repo, *budget)
	if err != nil {
		fmt.Fprintf(stderr, "cc rederive compile: %v\n", err)
		return 1
	}
	if *asJSON {
		b, _ := json.MarshalIndent(cp, "", "  ")
		_, _ = stdout.Write(append(b, '\n'))
		return 0
	}
	_, _ = io.WriteString(stdout, cp.Prefix)
	return 0
}
