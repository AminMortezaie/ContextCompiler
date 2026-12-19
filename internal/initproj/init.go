package initproj

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/aminmortezaie/contextcompiler/internal/fieldlog"
	"github.com/aminmortezaie/contextcompiler/internal/pricing"
	"github.com/aminmortezaie/contextcompiler/internal/state"
)

// Options controls one init run.
type Options struct {
	Out, Log         string
	NoSummarize      bool
	Force            bool
	MaxFileBytes     int64
	NoDefaultIgnores bool
	CBMBin           string // explicit codebase-memory-mcp binary (-cbm); "" = resolve via env/lookup
	NoCBM            bool   // force the built-in import graph (-cbm "")
	summarizer       Summarizer
}

type runStats struct {
	files, modules, edges, tokens int
	out                           string
	graphBackend                  string
}

// Run scans root, writes project context, and appends one field-log row.
func Run(ctx context.Context, root string, opts Options) error {
	_, err := run(ctx, root, opts)
	return err
}

func run(ctx context.Context, root string, opts Options) (runStats, error) {
	if opts.Out == "" {
		opts.Out = filepath.Join(root, ".cc")
	}
	if opts.Log == "" {
		opts.Log = fieldlog.DefaultLogPath()
	}
	sum := opts.summarizer
	if sum == nil {
		sum = SummarizerFromEnv()
	}
	if sum.Name() == "" {
		sum = NewDeterministic()
	}

	outAbs, err := filepath.Abs(opts.Out)
	if err != nil {
		return runStats{out: opts.Out}, err
	}

	st := runStats{out: opts.Out}
	logRow := func(result string) {
		if err := appendFieldLog(opts, sum, st, result); err != nil {
			fmt.Fprintf(os.Stderr, "cc init: field log: %v\n", err)
		}
	}
	fail := func(err error) (runStats, error) {
		return st, err
	}

	scan, err := ScanWithOptions(root, ScanOptions{
		NoDefaultIgnores: opts.NoDefaultIgnores,
		MaxFileBytes:     opts.MaxFileBytes,
	})
	if err != nil {
		return fail(err)
	}
	st.files = len(scan.Files)
	st.modules = len(scan.Modules)
	for _, f := range scan.Files {
		st.tokens += f.Tokens
	}

	var cbm cbmResult
	useCBM := false
	if st.files > 0 {
		cbm, useCBM = cbmGraph(ctx, root, outAbs, scan, opts)
	}
	st.graphBackend = "internal"
	if useCBM {
		st.graphBackend = "codebase-memory-mcp"
	}
	var imports map[string][]string
	if !useCBM {
		if imports, err = ParseAll(root, scan); err != nil {
			return fail(err)
		}
	}
	entities, edges := BuildGraph(root, scan, imports)
	if useCBM {
		edges = cbm.Edges
		if assetImports, aerr := ParseAssetImports(root, scan); aerr == nil && len(assetImports) > 0 {
			edges = mergeEdges(edges, buildImportEdges(root, scan, assetImports))
		}
	}
	st.edges = len(edges)

	summaries := map[string]string{}
	if !opts.NoSummarize {
		cache := loadCache(opts.Out)
		model := sum.Name()
		for _, m := range scan.Modules {
			if !moduleHasSource(m) {
				continue
			}
			hash := moduleContentHash(m)
			if !opts.Force {
				if e, ok := cache[m.Dir]; ok && e.Hash == hash && e.Model == model {
					summaries[m.Dir] = e.Summary
					continue
				}
			}
			text, err := sum.Summarize(ctx, m.Dir, moduleHead(root, m))
			if err != nil {
				return fail(err)
			}
			summaries[m.Dir] = text
			cache[m.Dir] = cacheEntry{Hash: hash, Summary: text, Model: model}
		}
		applyModuleSummaries(entities, summaries)
		if err := saveCache(opts.Out, cache); err != nil {
			return fail(err)
		}
	}

	if err := WriteContext(opts.Out, scan, entities, edges, st.graphBackend); err != nil {
		return fail(err)
	}
	if useCBM && (len(cbm.Symbols) > 0 || len(cbm.SymbolEdges) > 0) {
		if err := WriteSymbols(opts.Out, cbm.Symbols, cbm.SymbolEdges); err != nil {
			return fail(err)
		}
	} else {
		_ = os.Remove(filepath.Join(opts.Out, "symbols.json"))
	}
	if st.files > 0 {
		logRow("pass")
	}
	return st, nil
}

// cbmGraph resolves the codebase-memory-mcp binary and returns its edges;
// false means use the built-in parser (a warning was printed if that was not
// requested). The index lives in <out>/cbm unless CBM_CACHE_DIR says otherwise.
func cbmGraph(ctx context.Context, root, outAbs string, scan *ScanResult, opts Options) (cbmResult, bool) {
	bin := resolveCBMBin(ctx, opts)
	if bin == "" {
		return cbmResult{}, false
	}
	cacheDir := filepath.Join(outAbs, "cbm")
	var res cbmResult
	err := ensureOutDir(outAbs)
	if err == nil {
		res, err = cbmFetch(ctx, bin, root, cacheDir, scan)
	}
	if err == nil && len(res.Edges) == 0 {
		err = errors.New("no edges returned")
	}
	if err != nil {
		os.Remove(cacheDir) // only removes it if empty
		fmt.Fprintf(os.Stderr, "cc init: codebase-memory-mcp unavailable (%v); using built-in import graph\n", err)
		return cbmResult{}, false
	}
	return res, true
}

func applyModuleSummaries(entities []state.Entity, summaries map[string]string) {
	for i := range entities {
		id := entities[i].ID
		if !strings.HasPrefix(id, "module:") {
			continue
		}
		dir := strings.TrimPrefix(id, "module:")
		if dir == "." {
			dir = ""
		}
		entities[i].Text = summaries[dir]
	}
}

func moduleHead(root string, m Module) string {
	for _, f := range m.Files {
		if f.Lang != "go" && f.Lang != "python" {
			continue
		}
		src, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(f.Path)))
		if err != nil {
			continue
		}
		return headText(src)
	}
	return ""
}

func appendFieldLog(opts Options, sum Summarizer, st runStats, result string) error {
	model := sum.Name()
	if model == "" {
		model = deterministicName
	}
	notes := fmt.Sprintf("files=%d modules=%d edges=%d", st.files, st.modules, st.edges)
	tokens := st.tokens
	rec := fieldlog.NewRecord()
	rec.Agent = "cc"
	rec.Project = "ContextCompiler"
	rec.Item = "cc-init"
	rec.TaskType = "docs"
	rec.DifficultyEst = "routine"
	rec.Model = model
	rec.Result = result
	rec.Context.Strategy = "none"
	rec.EstTokens = &tokens
	rec.Notes = &notes
	deterministic := model == deterministicName
	if deterministic {
		rec.Tier = "free"
		zero := 0.0
		rec.CostUSD = &zero
		// A local deterministic scan is not an LLM call: keep a baseline object
		// with no estimate so fieldreport does not price it as Sonnet.
		rec.Baseline = &fieldlog.Baseline{Model: model, Method: "none"}
	} else {
		rec.Tier = fieldlog.InferTier(model)
	}
	if result == "fail" {
		reason := "other"
		rec.FailReason = &reason
	}
	fieldlog.FillDefaults(rec)

	if !deterministic {
		var table *pricing.Table
		if t, err := pricing.LoadDefault(); err == nil {
			table = t
		}
		fieldlog.ComputeBaseline(rec, table, fieldlog.DefaultBaselineModel)
	}

	if errs := fieldlog.Validate(rec); len(errs) > 0 {
		return fmt.Errorf("fieldlog: %s", strings.Join(errs, "; "))
	}
	return fieldlog.Append(opts.Log, rec)
}
