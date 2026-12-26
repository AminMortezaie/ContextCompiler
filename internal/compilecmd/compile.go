// Package compilecmd implements `cc compile`: context.json-driven compilation.
package compilecmd

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/aminmortezaie/contextcompiler/internal/compiler"
	"github.com/aminmortezaie/contextcompiler/internal/initproj"
	"github.com/aminmortezaie/contextcompiler/internal/memory"
	"github.com/aminmortezaie/contextcompiler/internal/rederive"
	"github.com/aminmortezaie/contextcompiler/internal/tokens"
)

// CompileFromFile reads a context.json written by `cc init` and compiles it for task.
func CompileFromFile(path, task string, budget int) (compiler.Result, error) {
	cf, err := initproj.ReadContext(path)
	if err != nil {
		return compiler.Result{}, err
	}
	contract := compiler.BuildContextContract(task)
	opts := compiler.Options{
		TokenBudget: budget,
		Graph:       memory.NewStaticGraph(cf.Entities, cf.Edges),
		Handle:      memory.InlineHandle,
		RepoRoot:    cf.Root,
	}
	if sf, serr := initproj.ReadSymbols(filepath.Join(filepath.Dir(path), "symbols.json")); serr == nil {
		opts.Symbols = sf.Symbols
		opts.SymbolEdges = sf.Edges
	}
	prefix := ""
	prefixTokens := 0
	cp, aerr := rederive.CompilePrefix(cf.Root, prefixBudget(budget))
	if aerr != nil {
		return compiler.Result{}, aerr
	}
	if cp.Prefix != "" {
		prefix = cp.Prefix + "\n"
		prefixTokens = tokens.Estimate(prefix)
		effective := budget
		if effective <= 0 {
			effective = 2000
		}
		opts.TokenBudget = effective - prefixTokens
		if opts.TokenBudget < 1 {
			opts.TokenBudget = 1
		}
	}
	res := compiler.Compile(cf.Entities, contract, opts)
	if prefix != "" {
		res.Context = prefix + res.Context
		res.Budget.TokensUsed += prefixTokens
		res.Budget.TokenBudget = opts.TokenBudget + prefixTokens
	}
	return res, nil
}

func prefixBudget(budget int) int {
	if budget <= 0 {
		budget = 2000
	}
	return budget / 2
}

// Command implements `cc compile`. It returns a process exit code.
func Command(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("cc compile", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: cc compile [flags]")
		fs.PrintDefaults()
	}

	var (
		repo     = fs.String("repo", ".", "repo root containing .cc/context.json")
		ctxPath  = fs.String("context", "", "explicit context.json path (overrides -repo)")
		task     = fs.String("task", "", "task text to compile for")
		taskFile = fs.String("task-file", "", "read task text from a file")
		budget   = fs.Int("budget", 2000, "token budget")
		out      = fs.String("out", "", "write JSON to this file instead of stdout")
	)

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 {
		fs.Usage()
		return 2
	}

	question := *task
	if *taskFile != "" {
		data, err := os.ReadFile(*taskFile)
		if err != nil {
			fmt.Fprintf(stderr, "cc compile: %v\n", err)
			return 1
		}
		question = strings.TrimSpace(string(data))
	}
	if question == "" {
		fmt.Fprintln(stderr, "cc compile: -task or -task-file is required")
		return 2
	}

	path := *ctxPath
	if path == "" {
		path = filepath.Join(*repo, ".cc", "context.json")
	}

	result, err := CompileFromFile(path, question, *budget)
	if err != nil {
		fmt.Fprintf(stderr, "cc compile: %v\n", err)
		return 1
	}

	data, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		fmt.Fprintf(stderr, "cc compile: %v\n", err)
		return 1
	}
	data = append(data, '\n')

	if *out != "" {
		if err := os.WriteFile(*out, data, 0o644); err != nil {
			fmt.Fprintf(stderr, "cc compile: %v\n", err)
			return 1
		}
		return 0
	}
	if _, err := stdout.Write(data); err != nil {
		fmt.Fprintf(stderr, "cc compile: %v\n", err)
		return 1
	}
	return 0
}
