package initproj

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/aminmortezaie/contextcompiler/internal/fieldlog"
)

// Command implements `cc init`. It returns a process exit code.
func Command(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("cc init", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: cc init [flags] <repo-path>")
		fs.PrintDefaults()
	}

	var (
		out              = fs.String("out", "", "output directory (default <repo>/.cc)")
		logPath          = fs.String("log", fieldlog.DefaultLogPath(), "field-log JSONL path")
		noSummarize      = fs.Bool("no-summarize", false, "skip module summaries")
		force            = fs.Bool("force", false, "ignore the summary cache")
		maxFileBytes     = fs.Int64("max-file-bytes", defaultMaxFileBytes, "skip html/js/json/css/csv/txt/svg files larger than this (0 disables the cap)")
		cbmBin           = fs.String("cbm", "", "codebase-memory-mcp binary for the graph; empty value forces the built-in parser.\nUnset: $CC_CBM_BIN, then PATH, <cc dir>/third_party, user cache; install with `cc install-cbm` or CC_CBM_AUTO_DOWNLOAD=1")
		noDefaultIgnores = fs.Bool("no-default-ignores", false, "do not skip lockfiles, build dirs, minified/oversize files, or large fixture data")
	)

	if err := fs.Parse(reorderInitArgs(args)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return 2
	}
	noCBM := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "cbm" && *cbmBin == "" {
			noCBM = true
		}
	})

	maxBytes := *maxFileBytes
	if maxBytes == 0 {
		maxBytes = -1 // ScanOptions: negative disables the cap
	}
	opts := Options{
		Out:              *out,
		Log:              *logPath,
		NoSummarize:      *noSummarize,
		Force:            *force,
		MaxFileBytes:     maxBytes,
		NoDefaultIgnores: *noDefaultIgnores,
		CBMBin:           *cbmBin,
		NoCBM:            noCBM,
	}
	st, err := run(context.Background(), fs.Arg(0), opts)
	if err != nil {
		fmt.Fprintf(stderr, "cc init: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "cc init: %d files, %d modules, %d edges -> %s\n",
		st.files, st.modules, st.edges, st.out)
	fmt.Fprintf(stdout, "graph: %s\n", st.graphBackend)
	return 0
}

// reorderInitArgs lets flags appear before or after the repo path, which the
// standard flag package does not accept on its own.
func reorderInitArgs(args []string) []string {
	valueFlags := map[string]bool{
		"-out": true, "--out": true, "-log": true, "--log": true,
		"-max-file-bytes": true, "--max-file-bytes": true,
		"-cbm": true, "--cbm": true,
	}
	flags := make([]string, 0, len(args))
	positional := make([]string, 0, 1)
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			flags = append(flags, a)
			name := a
			if j := strings.IndexByte(name, '='); j >= 0 {
				name = name[:j]
			} else if valueFlags[name] && i+1 < len(args) {
				flags = append(flags, args[i+1])
				i++
			}
			continue
		}
		positional = append(positional, a)
	}
	return append(flags, positional...)
}
