package initproj

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aminmortezaie/contextcompiler/internal/compiler"
	"github.com/aminmortezaie/contextcompiler/internal/memory"
	"github.com/aminmortezaie/contextcompiler/internal/state"
)

func loadGraphFixture(t *testing.T) (string, *ScanResult, []state.Entity, []memory.Edge) {
	t.Helper()
	root := filepath.Join("testdata", "repo1")
	scan, err := Scan(root)
	if err != nil {
		t.Fatal(err)
	}
	imports, err := ParseAll(root, scan)
	if err != nil {
		t.Fatal(err)
	}
	entities, edges := BuildGraph(root, scan, imports)
	return root, scan, entities, edges
}

func TestBuildGraphFixture(t *testing.T) {
	_, _, entities, edges := loadGraphFixture(t)

	entityByID := make(map[string]state.Entity, len(entities))
	for _, e := range entities {
		if _, ok := entityByID[e.ID]; ok {
			t.Fatalf("duplicate entity id %q", e.ID)
		}
		entityByID[e.ID] = e
	}
	for _, id := range []string{
		"file:pkg/a/a.go", "file:pkg/a/main.go", "file:pkg/b/b.go",
		"file:pyapp/core.py", "file:lib/util.py", "file:pyapp/helpers.py",
		"module:.", "module:pkg/a", "module:pkg/b", "module:lib",
		"module:pyapp", "project:repo1",
	} {
		if _, ok := entityByID[id]; !ok {
			t.Fatalf("missing entity %q", id)
		}
	}

	wantEdges := map[string]bool{
		"file:pkg/a/main.go->module:pkg/b":          true,
		"file:pkg/b/b.go->module:pkg/a":             true,
		"file:main.go->module:pkg/a":                true,
		"file:pyapp/core.py->file:lib/util.py":      true,
		"file:pyapp/core.py->file:pyapp/helpers.py": true,
	}
	gotEdges := make(map[string]bool, len(edges))
	for _, e := range edges {
		key := e.FromID + "->" + e.ToID
		gotEdges[key] = true
		if e.Rel != RelImports {
			t.Fatalf("edge %s rel = %q, want %q", e.ID, e.Rel, RelImports)
		}
		if e.ID != "imp:"+e.FromID+":"+e.ToID {
			t.Fatalf("edge id %q does not match from/to", e.ID)
		}
		if !strings.Contains(e.Fact, " imports ") {
			t.Fatalf("edge %s fact = %q", e.ID, e.Fact)
		}
	}
	for key := range wantEdges {
		if !gotEdges[key] {
			t.Fatalf("missing edge %s; got %v", key, gotEdges)
		}
	}
	for key := range gotEdges {
		if !wantEdges[key] {
			t.Fatalf("unexpected edge %s", key)
		}
	}
	for _, e := range edges {
		if strings.Contains(e.ToID, "os") || strings.Contains(e.ToID, "github.com") {
			t.Fatalf("external import produced edge %+v", e)
		}
	}
}

func TestBuildGraphCompileAndContextRoundTrip(t *testing.T) {
	_, scan, entities, edges := loadGraphFixture(t)

	contract := compiler.TaskContract{
		Question:      "where are pkg/a and util imported",
		RequiredKinds: []string{string(state.KindDocument), string(state.KindProject)},
		Keywords:      []string{"pkg/a", "util"},
	}
	want := map[string]bool{
		"file:pkg/a/a.go":  true,
		"module:pkg/a":     true,
		"file:lib/util.py": true,
	}

	g := memory.GraphFromEntities(entities, edges, nil)
	res := compiler.Compile(entities, contract, compiler.Options{
		Graph:       g,
		Handle:      memory.InlineHandle,
		TokenBudget: 900,
	})
	assertCompiled(t, res, want)

	outDir := t.TempDir()
	if err := WriteContext(outDir, scan, entities, edges, "internal"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(outDir, "context.json"))
	if err != nil {
		t.Fatal(err)
	}
	var payload struct {
		Root     string          `json:"root"`
		Modules  []contextModule `json:"modules"`
		Entities []state.Entity  `json:"entities"`
		Edges    []memory.Edge   `json:"edges"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Root != scan.Root {
		t.Fatalf("root = %q, want %q", payload.Root, scan.Root)
	}
	if len(payload.Modules) != len(scan.Modules) {
		t.Fatalf("modules = %d, want %d", len(payload.Modules), len(scan.Modules))
	}
	if len(payload.Entities) != len(entities) || len(payload.Edges) != len(edges) {
		t.Fatalf("round-trip counts entities=%d/%d edges=%d/%d",
			len(payload.Entities), len(entities), len(payload.Edges), len(edges))
	}

	g2 := memory.GraphFromEntities(payload.Entities, payload.Edges, nil)
	res2 := compiler.Compile(payload.Entities, contract, compiler.Options{
		Graph:       g2,
		Handle:      memory.InlineHandle,
		TokenBudget: 900,
	})
	assertCompiled(t, res2, want)
}

func assertCompiled(t *testing.T, res compiler.Result, want map[string]bool) {
	t.Helper()
	if res.Context == "" {
		t.Fatal("empty compiled context")
	}
	if len(res.SelectedIDs) == 0 {
		t.Fatal("compile selected no ids")
	}
	for _, id := range res.SelectedIDs {
		if want[id] {
			return
		}
	}
	t.Fatalf("imported file/module not selected: %v", res.SelectedIDs)
}
