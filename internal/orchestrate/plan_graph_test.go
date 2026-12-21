package orchestrate

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aminmortezaie/contextcompiler/internal/initproj"
	"github.com/aminmortezaie/contextcompiler/internal/memory"
	"github.com/aminmortezaie/contextcompiler/internal/state"
)

func syntheticContext() (*initproj.ContextFile, *initproj.SymbolsFile) {
	files := []initproj.FileInfo{
		{Path: "internal/core/hub.go", Lang: "go", Tokens: 300},
		{Path: "pkg/a/a1.go", Lang: "go", Tokens: 120},
		{Path: "pkg/a/a2.go", Lang: "go", Tokens: 110},
		{Path: "pkg/b/b1.go", Lang: "go", Tokens: 130},
		{Path: "pkg/b/b2.go", Lang: "go", Tokens: 100},
		{Path: "pkg/c/c1.go", Lang: "go", Tokens: 90},
		{Path: "pkg/d/d1.go", Lang: "go", Tokens: 80},
	}
	edge := func(from, to, rel string) memory.Edge {
		return memory.Edge{
			ID:     rel + ":" + from + "->" + to,
			FromID: "file:" + from,
			ToID:   "file:" + to,
			Rel:    rel,
		}
	}
	edges := []memory.Edge{
		edge("internal/core/hub.go", "pkg/a/a1.go", "imports"),
		edge("internal/core/hub.go", "pkg/b/b1.go", "imports"),
		edge("internal/core/hub.go", "pkg/c/c1.go", "imports"),
		edge("internal/core/hub.go", "pkg/d/d1.go", "imports"),
		edge("pkg/a/a1.go", "pkg/a/a2.go", "imports"),
		edge("pkg/b/b1.go", "pkg/b/b2.go", "imports"),
		edge("pkg/a/a2.go", "pkg/b/b1.go", "tests"),
	}
	cf := &initproj.ContextFile{
		Root:  "/synthetic",
		Files: files,
		Entities: []state.Entity{{
			ID:    "file:pkg/a/a1.go",
			Kind:  state.KindDocument,
			Title: "pkg/a/a1.go",
			Text:  "func rawHunkShouldNeverBeCopied() {}",
		}},
		Edges: edges,
	}
	sf := &initproj.SymbolsFile{
		Symbols: []state.Symbol{
			{Name: "Alpha", Kind: "Function", File: "pkg/a/a1.go", StartLine: 10, EndLine: 20},
			{Name: "Beta", Kind: "Function", File: "pkg/b/b1.go", StartLine: 5, EndLine: 12},
		},
		Edges: []state.SymbolEdge{
			{Rel: "calls", FromFile: "pkg/a/a1.go", ToFile: "pkg/a/a2.go"},
		},
	}
	return cf, sf
}

func TestBuildPlanDAGHubDisjointAcyclicDeterministic(t *testing.T) {
	cf, sf := syntheticContext()
	opts := PlanOptions{Task: "add retry logic", Repo: "/synthetic", BaseSHA: "abc123", MaxParallel: 3}
	plan, err := BuildPlanDAG(cf, sf, opts)
	if err != nil {
		t.Fatal(err)
	}
	again, err := BuildPlanDAG(cf, sf, opts)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := json.Marshal(plan)
	b, _ := json.Marshal(again)
	if !bytes.Equal(a, b) {
		t.Fatal("plan output is not deterministic")
	}

	if plan.Version != planVersion || plan.MaxParallel != 3 || plan.BaseSHA != "abc123" {
		t.Fatalf("header=%+v", plan)
	}
	byID := map[string]Slice{}
	hubFound := false
	seenFiles := map[string]string{}
	for _, s := range plan.Slices {
		byID[s.ID] = s
		if len(s.Files) == 0 {
			t.Fatalf("slice %s has no files", s.ID)
		}
		for _, f := range s.Files {
			if prev, dup := seenFiles[f]; dup {
				t.Fatalf("file %s in both %s and %s", f, prev, s.ID)
			}
			seenFiles[f] = s.ID
		}
		if s.Role == "hub" {
			hubFound = true
			if s.Stage != 0 || s.Kind != "hub" {
				t.Fatalf("hub slice=%+v", s)
			}
			if strings.Join(s.Files, ",") != "internal/core/hub.go" {
				t.Fatalf("hub files=%v", s.Files)
			}
		}
		if !strings.Contains(s.Brief.Goal, "add retry logic") {
			t.Fatalf("slice %s goal=%q", s.ID, s.Brief.Goal)
		}
		if s.Role == "parallel" && s.Brief.TestCmd == "" {
			t.Fatalf("slice %s missing test_cmd", s.ID)
		}
		if strings.Contains(s.Brief.TestCmd, "...") {
			t.Fatalf("slice %s test_cmd runs recursive/unrelated packages: %q", s.ID, s.Brief.TestCmd)
		}
		foundConstraint := false
		for _, c := range s.Brief.Constraints {
			if strings.Contains(c, "edit ONLY assigned files") {
				foundConstraint = true
			}
		}
		if !foundConstraint {
			t.Fatalf("slice %s constraints=%v", s.ID, s.Brief.Constraints)
		}
		if seenFiles["pkg/a/a1.go"] == s.ID {
			foundSymbol := false
			for _, sym := range s.Symbols {
				if sym.File == "pkg/a/a1.go" && sym.Name == "Alpha" && sym.Line == 10 {
					foundSymbol = true
				}
			}
			if !foundSymbol {
				t.Fatalf("slice %s symbols=%v", s.ID, s.Symbols)
			}
		}
	}
	if !hubFound {
		t.Fatal("no hub slice")
	}
	if len(seenFiles) != len(cf.Files) {
		t.Fatalf("covered %d files, want %d", len(seenFiles), len(cf.Files))
	}
	if len(plan.Slices) < 4 {
		t.Fatalf("slices=%d, want several parallel slices", len(plan.Slices))
	}
	if len(plan.Edges) == 0 {
		t.Fatal("expected non-empty DAG edges")
	}

	for _, s := range plan.Slices {
		if s.Role != "parallel" {
			continue
		}
		hasHubDep := false
		for _, d := range s.Deps {
			if d == "hub" {
				hasHubDep = true
			}
			ds, ok := byID[d]
			if !ok {
				t.Fatalf("slice %s depends on unknown %s", s.ID, d)
			}
			if ds.Stage >= s.Stage {
				t.Fatalf("stage order broken: %s(stage %d) depends on %s(stage %d)", s.ID, s.Stage, d, ds.Stage)
			}
		}
		if !hasHubDep {
			t.Fatalf("parallel slice %s does not depend on hub", s.ID)
		}
	}
	if errs := validateAcyclic(plan); len(errs) > 0 {
		t.Fatalf("cycle: %v", errs)
	}
	raw, _ := json.Marshal(plan)
	for _, forbidden := range []string{"rawHunkShouldNeverBeCopied", "```"} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("plan leaked raw code marker %q", forbidden)
		}
	}
}

func TestBuildPlanDAGModuleLevelEdges(t *testing.T) {
	cf := &initproj.ContextFile{
		Root: "/repo",
		Files: []initproj.FileInfo{
			{Path: "cmd/app/main.go", Lang: "go", Tokens: 100},
			{Path: "pkg/lib/a.go", Lang: "go", Tokens: 80},
			{Path: "pkg/other/c.go", Lang: "go", Tokens: 60},
		},
		Modules: []initproj.ContextModule{
			{Dir: "cmd/app"}, {Dir: "pkg/lib"}, {Dir: "pkg/other"},
		},
		Edges: []memory.Edge{{
			ID: "imp:file:cmd/app/main.go:module:pkg/lib", FromID: "file:cmd/app/main.go",
			ToID: "module:pkg/lib", Rel: "imports",
		}},
	}
	plan, err := BuildPlanDAG(cf, nil, PlanOptions{Task: "wire module edge"})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Edges) == 0 {
		t.Fatal("module edge did not produce a slice dependency")
	}
	byID := map[string]Slice{}
	for _, s := range plan.Slices {
		byID[s.ID] = s
	}
	for _, e := range plan.Edges {
		if byID[e.From].Stage <= byID[e.To].Stage {
			t.Fatalf("edge %s->%s stage order: %d <= %d", e.From, e.To, byID[e.From].Stage, byID[e.To].Stage)
		}
	}
}

func TestBuildPlanDAGTightlyCoupledEmitsSingleSlice(t *testing.T) {
	var files []initproj.FileInfo
	for _, p := range []string{
		"pkg/a/a1.go", "pkg/a/a2.go", "pkg/a/a3.go",
		"pkg/b/b1.go", "pkg/b/b2.go", "pkg/b/b3.go",
	} {
		files = append(files, initproj.FileInfo{Path: p, Lang: "go", Tokens: 100})
	}
	edge := func(from, to, rel string) memory.Edge {
		return memory.Edge{ID: rel + ":" + from + "->" + to, FromID: "file:" + from, ToID: "file:" + to, Rel: rel}
	}
	edges := []memory.Edge{
		edge("pkg/a/a1.go", "pkg/a/a2.go", "imports"),
		edge("pkg/a/a2.go", "pkg/a/a3.go", "imports"),
		edge("pkg/a/a1.go", "pkg/a/a3.go", "calls"),
		edge("pkg/b/b1.go", "pkg/b/b2.go", "imports"),
		edge("pkg/b/b2.go", "pkg/b/b3.go", "imports"),
		edge("pkg/b/b1.go", "pkg/b/b3.go", "calls"),
		edge("pkg/a/a1.go", "pkg/b/b1.go", "imports"),
		edge("pkg/a/a2.go", "pkg/b/b2.go", "imports"),
		edge("pkg/a/a3.go", "pkg/b/b3.go", "imports"),
	}
	cf := &initproj.ContextFile{Root: "/coupling", Files: files, Edges: edges}
	plan, err := BuildPlanDAG(cf, nil, PlanOptions{Task: "tight two-package change\n\nwith exact body"})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Slices) != 1 {
		t.Fatalf("tightly coupled subgraph produced %d slices, want 1: %+v", len(plan.Slices), plan.Slices)
	}
	s := plan.Slices[0]
	if s.Role != "single" || s.Kind != "single" || s.Stage != 0 {
		t.Fatalf("single slice metadata role=%q kind=%q stage=%d", s.Role, s.Kind, s.Stage)
	}
	if len(s.Files) != len(files) {
		t.Fatalf("single slice files=%v, want all %d", s.Files, len(files))
	}
	if len(plan.Edges) != 0 {
		t.Fatalf("single slice plan has edges: %v", plan.Edges)
	}
	if s.Brief.Role != "single" {
		t.Fatalf("single slice brief role=%q", s.Brief.Role)
	}
	if s.Brief.Goal != "tight two-package change\n\nwith exact body" {
		t.Fatalf("single slice goal=%q, want exact task prompt", s.Brief.Goal)
	}
	for _, c := range s.Brief.Constraints {
		if strings.Contains(c, "edit ONLY") || strings.Contains(c, "do not modify files outside") {
			t.Fatalf("single slice has restrictive constraint: %q", c)
		}
	}
	if s.Brief.TestCmd != "go test -count=1 ./pkg/a ./pkg/b" {
		t.Fatalf("single slice test_cmd=%q", s.Brief.TestCmd)
	}
}

func TestBuildPlanDAGLooselyCoupledCoarseParallelSlices(t *testing.T) {
	files := []initproj.FileInfo{{Path: "internal/shared/util.go", Lang: "go", Tokens: 200}}
	var edges []memory.Edge
	edge := func(from, to, rel string) {
		edges = append(edges, memory.Edge{
			ID: rel + ":" + from + "->" + to, FromID: "file:" + from, ToID: "file:" + to, Rel: rel,
		})
	}
	for i := 0; i < 6; i++ {
		dir := fmt.Sprintf("pkg/m%d", i)
		first := dir + "/first.go"
		second := dir + "/second.go"
		files = append(files,
			initproj.FileInfo{Path: first, Lang: "go", Tokens: 100},
			initproj.FileInfo{Path: second, Lang: "go", Tokens: 100},
		)
		edge(first, second, "imports")
		edge("internal/shared/util.go", first, "imports")
		if i < 5 {
			edge(second, fmt.Sprintf("pkg/m%d/first.go", i+1), "tests")
		}
	}
	cf := &initproj.ContextFile{Root: "/loose", Files: files, Edges: edges}
	plan, err := BuildPlanDAG(cf, nil, PlanOptions{Task: "loose six-package change"})
	if err != nil {
		t.Fatal(err)
	}
	parallel := 0
	hubStage := -1
	covered := map[string]bool{}
	for _, s := range plan.Slices {
		for _, f := range s.Files {
			covered[f] = true
		}
		switch s.Role {
		case "hub":
			hubStage = s.Stage
			if s.Stage != 0 {
				t.Fatalf("hub stage=%d, want 0", s.Stage)
			}
		case "parallel":
			parallel++
		case "single":
			t.Fatalf("loosely coupled subgraph collapsed to single slice")
		}
	}
	if parallel < 2 || parallel > 4 {
		t.Fatalf("parallel slices=%d, want 2..4 coarse slices", parallel)
	}
	if len(plan.Slices) > 5 {
		t.Fatalf("total slices=%d, want <=5 (hub + <=4 parallel)", len(plan.Slices))
	}
	if hubStage < 0 {
		t.Fatal("expected shared cross-module hub slice at stage 0")
	}
	if len(covered) != len(files) {
		t.Fatalf("covered %d files, want %d", len(covered), len(files))
	}
	if errs := validateAcyclic(plan); len(errs) > 0 {
		t.Fatalf("cycle: %v", errs)
	}
}

func validateAcyclic(plan *PlanDAG) []string {
	deps := map[string][]string{}
	for _, s := range plan.Slices {
		deps[s.ID] = s.Deps
	}
	for _, e := range plan.Edges {
		if _, ok := deps[e.From]; !ok {
			return []string{"unknown edge from " + e.From}
		}
		if _, ok := deps[e.To]; !ok {
			return []string{"unknown edge to " + e.To}
		}
	}
	state := map[string]int{}
	var errs []string
	var visit func(string)
	visit = func(id string) {
		if state[id] == 1 {
			errs = append(errs, "cycle at "+id)
			return
		}
		if state[id] == 2 {
			return
		}
		state[id] = 1
		for _, d := range deps[id] {
			visit(d)
		}
		state[id] = 2
	}
	for _, s := range plan.Slices {
		visit(s.ID)
	}
	return errs
}

func TestCommandPlanGraphEndToEnd(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".cc"), 0o755); err != nil {
		t.Fatal(err)
	}
	cf, sf := syntheticContext()
	ctxBytes, err := json.Marshal(cf)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".cc", "context.json"), ctxBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	symBytes, err := json.Marshal(sf)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".cc", "symbols.json"), symBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	code := CommandPlan([]string{"--dir", dir, "--all", "--max-parallel", "2", "--json", "add retries"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	var plan PlanDAG
	if err := json.Unmarshal(stdout.Bytes(), &plan); err != nil {
		t.Fatalf("stdout JSON: %v\n%s", err, stdout.String())
	}
	if plan.Task != "add retries" || len(plan.Slices) == 0 || len(plan.Edges) == 0 {
		t.Fatalf("plan=%+v", plan)
	}
	if plan.MaxParallel != 2 {
		t.Fatalf("max_parallel=%d", plan.MaxParallel)
	}
	perStage := map[int]int{}
	for _, s := range plan.Slices {
		perStage[s.Stage]++
		if perStage[s.Stage] > plan.MaxParallel {
			t.Fatalf("stage %d has %d slices, max_parallel=%d", s.Stage, perStage[s.Stage], plan.MaxParallel)
		}
	}
	defaultOut := filepath.Join(dir, ".cc", "plan.json")
	data, err := os.ReadFile(defaultOut)
	if err != nil {
		t.Fatal(err)
	}
	var fromFile PlanDAG
	if err := json.Unmarshal(data, &fromFile); err != nil {
		t.Fatal(err)
	}
	if fromFile.Task != plan.Task || len(fromFile.Slices) != len(plan.Slices) {
		t.Fatalf("file plan differs: %+v vs %+v", fromFile, plan)
	}

	// Explicit candidate set restricts the partition.
	restrictedOut := filepath.Join(dir, "restricted.json")
	stdout.Reset()
	stderr.Reset()
	code = CommandPlan([]string{
		"--task", "small change", "--dir", dir, "--files", "pkg/a/a1.go,pkg/a/a2.go",
		"--out", restrictedOut,
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("restricted exit=%d stderr=%s", code, stderr.String())
	}
	b, err := os.ReadFile(restrictedOut)
	if err != nil {
		t.Fatal(err)
	}
	var restricted PlanDAG
	if err := json.Unmarshal(b, &restricted); err != nil {
		t.Fatal(err)
	}
	gotFiles := map[string]bool{}
	for _, s := range restricted.Slices {
		for _, f := range s.Files {
			gotFiles[f] = true
		}
	}
	if len(gotFiles) != 2 || !gotFiles["pkg/a/a1.go"] || !gotFiles["pkg/a/a2.go"] {
		t.Fatalf("restricted files=%v", gotFiles)
	}
}
