package initproj

import (
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/aminmortezaie/contextcompiler/internal/memory"
	"github.com/aminmortezaie/contextcompiler/internal/state"
)

type contextModule struct {
	Dir     string `json:"dir"`
	Tokens  int    `json:"tokens"`
	Files   int    `json:"files"`
	Summary string `json:"summary"`
}

type contextJSON struct {
	Root     string          `json:"root"`
	Files    []FileInfo      `json:"files"`
	Modules  []contextModule `json:"modules"`
	Entities []state.Entity  `json:"entities"`
	Edges    []memory.Edge   `json:"edges"`
}

// ensureOutDir creates outDir and drops a .gitignore so the output stays out of
// source control even when a custom --out is inside the repo.
func ensureOutDir(outDir string) error {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(outDir, ".gitignore"), []byte("*\n"), 0o644)
}

// WriteContext writes <outDir>/context.json with the scan, entities, and edges.
func WriteContext(outDir string, scan *ScanResult, entities []state.Entity, edges []memory.Edge) error {
	if err := ensureOutDir(outDir); err != nil {
		return err
	}

	payload := contextJSON{
		Root:     scan.Root,
		Files:    scan.Files,
		Entities: entities,
		Edges:    edges,
	}
	textByID := make(map[string]string, len(entities))
	for _, e := range entities {
		textByID[e.ID] = e.Text
	}
	payload.Modules = make([]contextModule, 0, len(scan.Modules))
	for _, m := range scan.Modules {
		id := moduleEntityID(m.Dir)
		payload.Modules = append(payload.Modules, contextModule{
			Dir:     m.Dir,
			Tokens:  m.Tokens,
			Files:   len(m.Files),
			Summary: textByID[id],
		})
	}

	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return os.WriteFile(filepath.Join(outDir, "context.json"), data, 0o644)
}
