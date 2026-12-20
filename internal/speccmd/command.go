package speccmd

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
)

// Command implements "cc spec". It returns a process exit code.
func Command(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("cc spec", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: cc spec [flags]")
		fs.PrintDefaults()
	}

	var (
		repo        = fs.String("repo", ".", "repo root (auto-inits .cc/ if missing)")
		ctxPath     = fs.String("context", "", "explicit context.json path (overrides -repo)")
		task        = fs.String("task", "", "task description to compile a spec for")
		taskFile    = fs.String("task-file", "", "read task description from a file")
		budget      = fs.Int("budget", DefaultBudget, "token budget")
		format      = fs.String("format", FormatOpenSpec, "output format: openspec|speckit|kiro|json")
		out         = fs.String("out", "", "write rendered spec to this file instead of stdout")
		outDir      = fs.String("out-dir", "", "write multi-file spec artifacts into this directory")
		useLLM      = fs.Bool("llm", false, "enrich proposal and tasks with a cheap LLM (Layer 2; default off)")
		model       = fs.String("model", "", "model override for -llm (defaults to OPENAI_MODEL or gpt-4o-mini)")
		verify      = fs.Bool("verify", false, "run Layer-2 Hybrid M5 multi-channel recall + code-snippet verifier (default off)")
		verifyModel = fs.String("verify-model", "", "model for -verify (default "+DefaultVerifyModel+")")
	)

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 1 {
		fs.Usage()
		return 2
	}
	if *out != "" && *outDir != "" {
		fmt.Fprintln(stderr, "cc spec: -out and -out-dir are mutually exclusive")
		return 2
	}

	question := strings.TrimSpace(*task)
	if question == "" && fs.NArg() == 1 {
		question = strings.TrimSpace(fs.Arg(0))
	}
	if *taskFile != "" {
		data, err := os.ReadFile(*taskFile)
		if err != nil {
			fmt.Fprintf(stderr, "cc spec: %v\n", err)
			return 1
		}
		question = strings.TrimSpace(string(data))
	}
	if question == "" {
		fmt.Fprintln(stderr, "cc spec: -task or -task-file is required")
		return 2
	}

	fmtName := strings.ToLower(strings.TrimSpace(*format))
	if !ValidFormat(fmtName) {
		fmt.Fprintf(stderr, "cc spec: unsupported -format %q (want openspec|speckit|kiro|json)\n", *format)
		return 2
	}

	pkt, err := Build(context.Background(), Options{
		Repo:        *repo,
		ContextPath: *ctxPath,
		Task:        question,
		Budget:      *budget,
		Format:      fmtName,
		UseLLM:      *useLLM,
		Model:       *model,
		Verify:      *verify,
		VerifyModel: *verifyModel,
		Warn:        stderr,
	})
	if err != nil {
		fmt.Fprintf(stderr, "cc spec: %v\n", err)
		return 1
	}

	if *outDir != "" {
		written, err := WriteDir(pkt, fmtName, *outDir)
		if err != nil {
			fmt.Fprintf(stderr, "cc spec: %v\n", err)
			return 1
		}
		sort.Strings(written)
		for _, p := range written {
			fmt.Fprintln(stdout, p)
		}
		return 0
	}

	rendered, err := Render(pkt, fmtName)
	if err != nil {
		fmt.Fprintf(stderr, "cc spec: %v\n", err)
		return 1
	}
	if *out != "" {
		if err := os.WriteFile(*out, []byte(rendered), 0o644); err != nil {
			fmt.Fprintf(stderr, "cc spec: %v\n", err)
			return 1
		}
		return 0
	}
	if _, err := io.WriteString(stdout, rendered); err != nil {
		fmt.Fprintf(stderr, "cc spec: %v\n", err)
		return 1
	}
	return 0
}
