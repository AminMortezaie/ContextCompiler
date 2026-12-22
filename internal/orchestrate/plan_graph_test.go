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
	opts := PlanOptions{Task: "add retry logic", Repo: "/synthetic", BaseSHA: "abc123", MaxParallel: 3, ForceSplit: true}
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
			if strings.Contains(c, "edit ONLY files under owned package directories") {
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
	plan, err := BuildPlanDAG(cf, nil, PlanOptions{Task: "wire module edge", ForceSplit: true})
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
	if len(s.Brief.Constraints) != 0 {
		t.Fatalf("single slice has restrictive constraints: %v", s.Brief.Constraints)
	}
	if len(s.Brief.Symbols) != 0 {
		t.Fatalf("single slice brief dumps symbols: %v", s.Brief.Symbols)
	}
	if s.Brief.TestCmd != "" {
		t.Fatalf("single slice brief has test_cmd=%q", s.Brief.TestCmd)
	}
	if len(s.Brief.PackageHints) == 0 || len(s.Brief.PackageHints) > maxSinglePkgHints {
		t.Fatalf("single slice package_hints=%v, want 1..%d", s.Brief.PackageHints, maxSinglePkgHints)
	}
}

func TestBuildPlanDAGLooselyCoupledCoarseParallelSlices(t *testing.T) {
	var files []initproj.FileInfo
	var edges []memory.Edge
	edge := func(from, to, rel string) {
		edges = append(edges, memory.Edge{
			ID: rel + ":" + from + "->" + to, FromID: "file:" + from, ToID: "file:" + to, Rel: rel,
		})
	}
	for i := 0; i < 3; i++ {
		dir := fmt.Sprintf("pkg/module%d", i)
		first := dir + "/first.go"
		second := dir + "/second.go"
		files = append(files,
			initproj.FileInfo{Path: first, Lang: "go", Tokens: 100},
			initproj.FileInfo{Path: second, Lang: "go", Tokens: 100},
		)
		edge(first, second, "imports")
	}
	cf := &initproj.ContextFile{Root: "/loose", Files: files, Edges: edges}
	plan, err := BuildPlanDAG(cf, nil, PlanOptions{
		Task: "loose module0 module1 module2 change",
	})
	if err != nil {
		t.Fatal(err)
	}
	parallel := 0
	covered := map[string]bool{}
	for _, s := range plan.Slices {
		for _, f := range s.Files {
			covered[f] = true
		}
		switch s.Role {
		case "parallel":
			parallel++
			if s.Stage != 0 {
				t.Fatalf("parallel slice %s stage=%d, want 0", s.ID, s.Stage)
			}
			dirs := map[string]bool{}
			for _, f := range s.Files {
				dirs[dirOf(f)] = true
			}
			for d := range dirs {
				for _, f := range files {
					if dirOf(f.Path) == d && !containsString(s.Files, f.Path) {
						t.Fatalf("parallel slice %s does not own full package directory %s: missing %s", s.ID, d, f.Path)
					}
				}
			}
		default:
			t.Fatalf("unexpected slice role %q in flat parallel plan: %+v", s.Role, s)
		}
	}
	if parallel < 2 || parallel > 4 {
		t.Fatalf("parallel slices=%d, want 2..4 coarse slices", parallel)
	}
	if len(plan.Slices) > 4 {
		t.Fatalf("total slices=%d, want <=4 parallel", len(plan.Slices))
	}
	if len(covered) != len(files) {
		t.Fatalf("covered %d files, want %d", len(covered), len(files))
	}
	if errs := validateAcyclic(plan); len(errs) > 0 {
		t.Fatalf("cycle: %v", errs)
	}
}

func TestBuildPlanDAGIndependentSiblingsWithOutHub(t *testing.T) {
	cf := syntheticSiblingContext(false)
	plan, err := BuildPlanDAG(cf, nil, PlanOptions{
		Task:        "add widget router create list view commands",
		Repo:        "/siblings",
		MaxParallel: 4,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Slices) != 4 {
		t.Fatalf("slices=%d, want 3 parallel + 1 out-hub: %+v", len(plan.Slices), plan.Slices)
	}
	roles := map[string]int{}
	byID := map[string]Slice{}
	dirOwner := map[string]string{}
	for _, s := range plan.Slices {
		roles[s.Role]++
		byID[s.ID] = s
		for _, f := range s.Files {
			d := dirOf(f)
			if s.Role == "parallel" {
				if prev, ok := dirOwner[d]; ok && prev != s.ID {
					t.Fatalf("package dir %s split across %s and %s", d, prev, s.ID)
				}
				dirOwner[d] = s.ID
			}
		}
	}
	if roles["parallel"] != 3 || roles["out-hub"] != 1 || roles["single"] != 0 || roles["hub"] != 0 {
		t.Fatalf("roles=%v, want 3 parallel + 1 out-hub", roles)
	}
	var out Slice
	for _, s := range plan.Slices {
		if s.Role == "out-hub" {
			out = s
		}
		if s.Role == "parallel" && s.Stage != 0 {
			t.Fatalf("parallel slice %s stage=%d, want 0", s.ID, s.Stage)
		}
	}
	if out.Stage != 1 || len(out.Deps) != 3 || strings.Join(out.Files, ",") != "pkg/cmd/widget/router.go,pkg/cmd/widget/widget.go" {
		t.Fatalf("out-hub slice=%+v", out)
	}
	for dir, files := range map[string][]string{
		"pkg/cmd/widget/create": {"create.go", "http.go"},
		"pkg/cmd/widget/list":   {"list.go", "http.go"},
		"pkg/cmd/widget/view":   {"view.go", "http.go"},
	} {
		owner := byID[dirOwner[dir]]
		if owner.ID == "" {
			t.Fatalf("no slice owns sibling package %s", dir)
		}
		for _, name := range files {
			if !containsString(owner.Files, dir+"/"+name) {
				t.Fatalf("slice %s missing %s/%s: %v", owner.ID, dir, name, owner.Files)
			}
		}
	}
	if errs := validateAcyclic(plan); len(errs) > 0 {
		t.Fatalf("cycle: %v", errs)
	}
}

func TestBuildPlanDAGInHubCollapsesToSingleUnderFlatD1(t *testing.T) {
	cf := syntheticSiblingContext(true)
	plan, err := BuildPlanDAG(cf, nil, PlanOptions{
		Task:        "add widget router create list view commands",
		Repo:        "/siblings-in",
		MaxParallel: 4,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Slices) != 1 || plan.Slices[0].Role != "single" || plan.Slices[0].Kind != "single" {
		t.Fatalf("in-hub dependent plan should collapse to single under flat D=1, got %+v", plan.Slices)
	}
	if len(plan.Edges) != 0 {
		t.Fatalf("single slice plan has edges: %v", plan.Edges)
	}
}

func syntheticSiblingContext(childrenImportParent bool) *initproj.ContextFile {
	return syntheticSiblingContextWith([]string{"create", "list", "view"}, childrenImportParent)
}

func syntheticSiblingContextWith(children []string, childrenImportParent bool) *initproj.ContextFile {
	files := []initproj.FileInfo{
		{Path: "pkg/cmd/widget/router.go", Lang: "go", Tokens: 100},
		{Path: "pkg/cmd/widget/widget.go", Lang: "go", Tokens: 100},
		{Path: "pkg/cmd/widget/shared/shared.go", Lang: "go", Tokens: 50},
	}
	for _, pkg := range children {
		dir := "pkg/cmd/widget/" + pkg
		files = append(files,
			initproj.FileInfo{Path: dir + "/" + pkg + ".go", Lang: "go", Tokens: 100},
			initproj.FileInfo{Path: dir + "/http.go", Lang: "go", Tokens: 80},
			initproj.FileInfo{Path: dir + "/" + pkg + "_test.go", Lang: "go", Tokens: 70},
		)
	}
	edge := func(from, to, rel string) memory.Edge {
		return memory.Edge{
			ID: rel + ":" + from + "->" + to, FromID: "file:" + from, ToID: "module:" + to, Rel: rel,
		}
	}
	fileEdge := func(from, to, rel string) memory.Edge {
		return memory.Edge{
			ID: rel + ":" + from + "->" + to, FromID: "file:" + from, ToID: "file:" + to, Rel: rel,
		}
	}
	var edges []memory.Edge
	for _, pkg := range children {
		dir := "pkg/cmd/widget/" + pkg
		if childrenImportParent {
			edges = append(edges, edge(dir+"/"+pkg+".go", "pkg/cmd/widget", "imports"))
		} else {
			edges = append(edges, edge("pkg/cmd/widget/router.go", dir, "imports"))
		}
		edges = append(edges, edge(dir+"/"+pkg+".go", "pkg/cmd/widget/shared", "imports"))
		edges = append(edges, fileEdge(dir+"/"+pkg+"_test.go", dir+"/"+pkg+".go", "imports"))
	}
	return &initproj.ContextFile{Root: "/siblings", Files: files, Edges: edges}
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func TestBuildPlanDAGFourSiblingsParallelStage0AndCrispOutHubBrief(t *testing.T) {
	cf := syntheticSiblingContextWith([]string{"create", "delete", "list", "view"}, false)
	plan, err := BuildPlanDAG(cf, nil, PlanOptions{
		Task:        "add widget router create delete list view commands",
		Repo:        "/siblings4",
		MaxParallel: 4,
	})
	if err != nil {
		t.Fatal(err)
	}
	roles := map[string]int{}
	parallelStages := map[int]int{}
	dirOwner := map[string]string{}
	var out Slice
	for _, s := range plan.Slices {
		roles[s.Role]++
		if s.Role == "parallel" {
			parallelStages[s.Stage]++
			for _, f := range s.Files {
				d := dirOf(f)
				if prev, ok := dirOwner[d]; ok && prev != s.ID {
					t.Fatalf("package dir %s split across %s and %s", d, prev, s.ID)
				}
				dirOwner[d] = s.ID
			}
		}
		if s.Role == "out-hub" {
			out = s
		}
	}
	if roles["parallel"] != 4 || roles["out-hub"] != 1 || roles["single"] != 0 {
		t.Fatalf("roles=%v, want 4 parallel + 1 out-hub", roles)
	}
	if parallelStages[0] != 4 || len(parallelStages) != 1 {
		t.Fatalf("parallel stages=%v, want all 4 parallel slices at stage 0", parallelStages)
	}
	if out.Stage != 1 || len(out.Deps) != 4 {
		t.Fatalf("out-hub stage=%d deps=%v, want stage 1 with 4 deps", out.Stage, out.Deps)
	}
	for _, pkg := range []string{"create", "delete", "list", "view"} {
		if dirOwner["pkg/cmd/widget/"+pkg] == "" {
			t.Fatalf("sibling package %s missing from parallel Stage 0 slices", pkg)
		}
	}
	if !strings.Contains(strings.ToLower(out.Brief.Goal), "wire") || !strings.Contains(strings.ToLower(out.Brief.Goal), "router") {
		t.Fatalf("out-hub goal not crisp wiring brief: %q", out.Brief.Goal)
	}
	if strings.Contains(out.Brief.Goal, "## Examples") || len(out.Brief.Goal) > 400 {
		t.Fatalf("out-hub goal leaked full task prose: %q", out.Brief.Goal)
	}
	joinedConstraints := strings.Join(out.Brief.Constraints, " | ")
	if !strings.Contains(joinedConstraints, "never re-implement") {
		t.Fatalf("out-hub constraints=%v, want non-reimplementation rule", out.Brief.Constraints)
	}
	if errs := validateAcyclic(plan); len(errs) > 0 {
		t.Fatalf("cycle: %v", errs)
	}
}

func TestBuildPlanDAGExcludesNoisePaths(t *testing.T) {
	noise := []string{
		"README.md",
		"notes.txt",
		"pkg/a/data.json",
		"pkg/a/cfg.yml",
		"pkg/a/cfg2.yaml",
		"pkg/a/testdata/fixture.go",
		"pkg/a/fixtures/fixture.go",
		"docs/guide.go",
	}
	cf := &initproj.ContextFile{Root: "/noise"}
	for _, p := range noise {
		cf.Files = append(cf.Files, initproj.FileInfo{Path: p, Lang: "go", Tokens: 50})
	}
	cf.Files = append(cf.Files,
		initproj.FileInfo{Path: "pkg/a/a.go", Lang: "go", Tokens: 100},
		initproj.FileInfo{Path: "pkg/b/b.go", Lang: "go", Tokens: 100},
	)
	plan, err := BuildPlanDAG(cf, nil, PlanOptions{Task: "clean api", ForceSplit: true})
	if err != nil {
		t.Fatal(err)
	}
	noiseSet := map[string]bool{}
	for _, p := range noise {
		noiseSet[p] = true
	}
	seen := map[string]bool{}
	for _, s := range plan.Slices {
		for _, f := range s.Files {
			if noiseSet[f] || isNoisePath(f) {
				t.Fatalf("slice %s contains noise file %q", s.ID, f)
			}
			seen[f] = true
		}
		for _, h := range s.Brief.PackageHints {
			if strings.Contains(h, ".md") || strings.Contains(h, "testdata") || strings.Contains(h, "fixtures") {
				t.Fatalf("slice %s package hint is noise: %q", s.ID, h)
			}
		}
	}
	if !seen["pkg/a/a.go"] || !seen["pkg/b/b.go"] {
		t.Fatalf("code files missing from plan: %v", seen)
	}
}

func TestBuildPlanDAGNoInterfaceInversion(t *testing.T) {
	edge := func(from, to, rel string) memory.Edge {
		return memory.Edge{
			ID: rel + ":" + from + "->" + to, FromID: "file:" + from, ToID: "file:" + to, Rel: rel,
		}
	}
	cf := &initproj.ContextFile{
		Root: "/iface",
		Files: []initproj.FileInfo{
			{Path: "pkg/a/a.go", Lang: "go", Tokens: 100},
			{Path: "pkg/b/b.go", Lang: "go", Tokens: 100},
			{Path: "pkg/c/c.go", Lang: "go", Tokens: 100},
		},
		Edges: []memory.Edge{
			edge("pkg/a/a.go", "pkg/b/b.go", "imports"),
			edge("pkg/b/b.go", "pkg/c/c.go", "imports"),
		},
	}
	plan, err := BuildPlanDAG(cf, nil, PlanOptions{Task: "wire packages", ForceSplit: true})
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]Slice{}
	for _, s := range plan.Slices {
		byID[s.ID] = s
	}
	interfaces := 0
	for _, s := range plan.Slices {
		for _, line := range s.Brief.Interfaces {
			if !strings.HasPrefix(line, "depends on ") {
				t.Fatalf("slice %s unexpected interface line %q", s.ID, line)
			}
			rest := strings.TrimPrefix(line, "depends on ")
			id, target := rest, ""
			if i := strings.Index(rest, ": "); i >= 0 {
				id, target = rest[:i], rest[i+2:]
			}
			if id == s.ID {
				t.Fatalf("slice %s interface references itself: %q", s.ID, line)
			}
			dep, ok := byID[id]
			if !ok {
				t.Fatalf("slice %s interface references unknown slice %q", s.ID, id)
			}
			if dep.Stage >= s.Stage {
				t.Fatalf("inverted interface: %s(stage %d) references %s(stage %d)", s.ID, s.Stage, id, dep.Stage)
			}
			if !containsString(s.Deps, id) {
				t.Fatalf("slice %s interface references %s not in deps %v", s.ID, id, s.Deps)
			}
			if target != "" && !containsString(dep.Files, target) {
				t.Fatalf("slice %s interface target %q not owned by %s files %v", s.ID, target, id, dep.Files)
			}
			interfaces++
		}
	}
	if interfaces == 0 {
		t.Fatal("expected interface entries for dependency chain")
	}
}

func TestBuildPlanDAGCompactSingleBrief(t *testing.T) {
	cf := &initproj.ContextFile{Root: "/compact"}
	sf := &initproj.SymbolsFile{}
	for p := 0; p < 5; p++ {
		dir := fmt.Sprintf("pkg/pkg%d", p)
		for f := 0; f < 4; f++ {
			path := fmt.Sprintf("%s/file%d.go", dir, f)
			cf.Files = append(cf.Files, initproj.FileInfo{Path: path, Lang: "go", Tokens: 100})
			if f < 3 {
				sf.Symbols = append(sf.Symbols, state.Symbol{
					Name: fmt.Sprintf("Symbol%d_%d", p, f), Kind: "Function", File: path, StartLine: 1, EndLine: 2,
				})
			}
		}
	}
	plan, err := BuildPlanDAG(cf, sf, PlanOptions{Task: "unrelated zzztask"})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Slices) != 1 || plan.Slices[0].Role != "single" {
		t.Fatalf("expected single slice, got %+v", plan.Slices)
	}
	brief := plan.Slices[0].Brief
	if len(brief.PackageHints) == 0 || len(brief.PackageHints) > maxSinglePkgHints {
		t.Fatalf("package_hints=%v, want 1..%d", brief.PackageHints, maxSinglePkgHints)
	}
	if len(brief.Symbols) != 0 || brief.TestCmd != "" || len(brief.Constraints) != 0 || len(brief.Interfaces) != 0 {
		t.Fatalf("single brief is not compact: %+v", brief)
	}
	raw, err := json.Marshal(brief)
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	for _, forbidden := range []string{".go", "Symbol", "go test", "testdata"} {
		if strings.Contains(s, forbidden) {
			t.Fatalf("single brief leaked %q: %s", forbidden, s)
		}
	}
}

func TestBuildPlanDAGSharedPrefixASTAndTDAD(t *testing.T) {
	root := t.TempDir()
	files := []string{
		"pkg/cmd/widget/widget.go",
		"pkg/cmd/widget/router.go",
		"pkg/cmd/widget/create/create.go",
		"pkg/cmd/widget/create/create_test.go",
		"pkg/cmd/widget/list/list.go",
		"pkg/cmd/widget/list/list_test.go",
		"pkg/other/use.go",
		"pkg/other/use_test.go",
	}
	sources := map[string]string{
		"pkg/cmd/widget/widget.go": `package widget

type Router struct{ Name string }
`,
		"pkg/cmd/widget/router.go": `package widget

type Command interface {
	Run() error
}

func NewRouter(name string) *Router { return &Router{Name: name} }
`,
		"pkg/cmd/widget/create/create.go": `package create

type CreateOptions struct{ Name string }

func NewCreateCmd() error { return nil }
`,
		"pkg/cmd/widget/create/create_test.go": `package create

import "testing"

func TestCreate(t *testing.T) {}
`,
		"pkg/cmd/widget/list/list.go": `package list

type ListOptions struct{ Limit int }

func NewListCmd() error { return nil }
`,
		"pkg/cmd/widget/list/list_test.go": `package list

import "testing"

func TestList(t *testing.T) {}
`,
		"pkg/other/use.go": `package other

import "example.com/widget/create"

func Use() error { return create.NewCreateCmd() }
`,
		"pkg/other/use_test.go": `package other

import "testing"

func TestUse(t *testing.T) {}
`,
	}
	var cfFiles []initproj.FileInfo
	for _, f := range files {
		full := filepath.Join(root, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(sources[f]), 0o644); err != nil {
			t.Fatal(err)
		}
		cfFiles = append(cfFiles, initproj.FileInfo{Path: f, Lang: "go", Tokens: 100})
	}
	edge := func(from, to, rel string) memory.Edge {
		return memory.Edge{
			ID:     rel + ":" + from + "->" + to,
			FromID: from,
			ToID:   to,
			Rel:    rel,
		}
	}
	cf := &initproj.ContextFile{
		Root:  root,
		Files: cfFiles,
		Edges: []memory.Edge{
			edge("file:pkg/cmd/widget/router.go", "module:pkg/cmd/widget/create", "imports"),
			edge("file:pkg/cmd/widget/router.go", "module:pkg/cmd/widget/list", "imports"),
			edge("file:pkg/cmd/widget/create/create_test.go", "file:pkg/cmd/widget/create/create.go", "tests"),
			edge("file:pkg/cmd/widget/list/list_test.go", "file:pkg/cmd/widget/list/list.go", "tests"),
			edge("file:pkg/other/use.go", "module:pkg/cmd/widget/create", "imports"),
			edge("file:pkg/other/use_test.go", "file:pkg/other/use.go", "tests"),
		},
	}
	opts := PlanOptions{
		Task:        "add widget router create list view commands",
		Repo:        root,
		MaxParallel: 4,
	}
	plan, err := BuildPlanDAG(cf, nil, opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Slices) < 2 {
		t.Fatalf("slices=%d, want multi-slice plan: %+v", len(plan.Slices), plan.Slices)
	}
	prefix := plan.SharedPrefix
	if strings.TrimSpace(prefix) == "" {
		t.Fatal("SharedPrefix is empty")
	}
	for i := range plan.Slices {
		if plan.SharedPrefix != prefix {
			t.Fatalf("slice %s does not share byte-identical prefix", plan.Slices[i].ID)
		}
	}
	for _, want := range []string{
		"add widget router create list view commands",
		"Cross-slice contract",
		"NewRouter",
		"type Command interface",
		"NewCreateCmd",
		"Test-impact map",
		"create_test.go",
		"list_test.go",
		"./pkg/cmd/widget/create",
		"./pkg/cmd/widget/list",
		"pkg/other",
	} {
		if !strings.Contains(prefix, want) {
			t.Fatalf("SharedPrefix missing %q:\n%s", want, prefix)
		}
	}
	low := strings.ToLower(prefix)
	for _, forbidden := range []string{"write a failing", "test-driven", "do tdd", "write tests first", "test first"} {
		if strings.Contains(low, forbidden) {
			t.Fatalf("SharedPrefix contains generic TDD prose %q:\n%s", forbidden, prefix)
		}
	}
	contractSection := prefix[strings.Index(prefix, "Cross-slice contract"):]
	if idx := strings.Index(contractSection, "## Test-impact"); idx >= 0 {
		contractSection = contractSection[:idx]
	}
	if lines := strings.Split(strings.TrimRight(contractSection, "\n"), "\n"); len(lines) > maxContractLines+2 {
		t.Fatalf("AST contract too long: %d lines", len(lines))
	}
	tdadSection := prefix[strings.Index(prefix, "Test-impact map"):]
	if lines := strings.Split(strings.TrimRight(tdadSection, "\n"), "\n"); len(lines) > maxTestImpactLines+1 {
		t.Fatalf("TDAD map too long: %d lines", len(lines))
	}
}

func TestTestImpactMapHardCapsFilesPackagesImporters(t *testing.T) {
	cf := &initproj.ContextFile{
		Root: "/repo",
		Files: []initproj.FileInfo{
			{Path: "core/logx/logs.go", Lang: "go", Tokens: 100},
			{Path: "core/logx/alpha_test.go", Lang: "go", Tokens: 50},
			{Path: "core/logx/beta_test.go", Lang: "go", Tokens: 50},
			{Path: "unrelated/other.go", Lang: "go", Tokens: 100},
			{Path: "unrelated/other_test.go", Lang: "go", Tokens: 50},
		},
	}
	for i := 0; i < 30; i++ {
		dir := fmt.Sprintf("pkg/importer%02d", i)
		cf.Files = append(cf.Files,
			initproj.FileInfo{Path: dir + "/code.go", Lang: "go", Tokens: 100},
			initproj.FileInfo{Path: dir + "/a_test.go", Lang: "go", Tokens: 50},
			initproj.FileInfo{Path: dir + "/b_test.go", Lang: "go", Tokens: 50},
			initproj.FileInfo{Path: dir + "/c_test.go", Lang: "go", Tokens: 50},
		)
		cf.Edges = append(cf.Edges, memory.Edge{
			ID:     fmt.Sprintf("imports:%d", i),
			FromID: "file:" + dir + "/code.go",
			ToID:   "module:core/logx",
			Rel:    "imports",
		})
	}
	lines := testImpactMap(cf, nil, []string{"core/logx"}, maxTestImpactLines)
	if len(lines) == 0 {
		t.Fatal("test impact map is empty")
	}
	var testFiles, testPackages, directImporters []string
	for _, line := range lines {
		switch {
		case strings.HasPrefix(line, "test files: "):
			raw := strings.TrimPrefix(line, "test files: ")
			if raw != "(none found for localized packages)" {
				testFiles = strings.Split(raw, ", ")
			}
		case strings.HasPrefix(line, "test packages: "):
			testPackages = strings.Fields(strings.TrimPrefix(line, "test packages: "))
		case strings.HasPrefix(line, "direct importers: "):
			directImporters = strings.Fields(strings.TrimPrefix(line, "direct importers: "))
		}
	}
	if len(testFiles) == 0 || len(testFiles) > maxTestImpactFiles {
		t.Fatalf("test files=%d, want 1..%d: %v", len(testFiles), maxTestImpactFiles, testFiles)
	}
	if testFiles[0] != "core/logx/alpha_test.go" || testFiles[1] != "core/logx/beta_test.go" {
		t.Fatalf("localized target tests were not prioritized: %v", testFiles)
	}
	if len(testPackages) == 0 || len(testPackages) > maxTestImpactPackages {
		t.Fatalf("test packages=%d, want 1..%d: %v", len(testPackages), maxTestImpactPackages, testPackages)
	}
	if len(directImporters) == 0 || len(directImporters) > maxDirectImporters {
		t.Fatalf("direct importers=%d, want 1..%d: %v", len(directImporters), maxDirectImporters, directImporters)
	}
	for _, f := range testFiles {
		if strings.HasPrefix(f, "unrelated/") {
			t.Fatalf("unrelated test file leaked into impact map: %s", f)
		}
	}
}

func TestBuildPlanDAGFlatD1GateCollapsesDependentChain(t *testing.T) {
	packages := []string{"alpha", "beta", "gamma", "delta"}
	var files []initproj.FileInfo
	var edges []memory.Edge
	for _, pkg := range packages {
		dir := "pkg/" + pkg
		files = append(files, initproj.FileInfo{Path: dir + "/" + pkg + ".go", Lang: "go", Tokens: 100})
	}
	for i := 0; i+1 < len(packages); i++ {
		from := "pkg/" + packages[i] + "/" + packages[i] + ".go"
		to := "pkg/" + packages[i+1] + "/" + packages[i+1] + ".go"
		edges = append(edges, memory.Edge{
			ID:     "imports:" + from + "->" + to,
			FromID: "file:" + from,
			ToID:   "file:" + to,
			Rel:    "imports",
		})
	}
	cf := &initproj.ContextFile{Root: "/chain", Files: files, Edges: edges}
	plan, err := BuildPlanDAG(cf, nil, PlanOptions{
		Task:        "fix pkg/alpha pkg/beta pkg/gamma pkg/delta dependent chain",
		Repo:        "/chain",
		MaxParallel: 4,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Slices) != 1 || plan.Slices[0].Role != "single" || plan.Slices[0].Kind != "single" {
		t.Fatalf("dependent chain should collapse to single slice, got %+v", plan.Slices)
	}
	if len(plan.Edges) != 0 {
		t.Fatalf("single slice plan has edges: %v", plan.Edges)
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
