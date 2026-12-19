package initproj

import (
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/aminmortezaie/contextcompiler/internal/memory"
	"github.com/aminmortezaie/contextcompiler/internal/state"
)

// ContextModule is one module entry in context.json.
type ContextModule struct {
	Dir     string `json:"dir"`
	Tokens  int    `json:"tokens"`
	Files   int    `json:"files"`
	Summary string `json:"summary"`
}

// ContextFile is the on-disk <repo>/.cc/context.json shape.
type ContextFile struct {
	Root         string          `json:"root"`
	GraphBackend string          `json:"graph_backend,omitempty"`
	Files        []FileInfo      `json:"files"`
	Modules      []ContextModule `json:"modules"`
	Entities     []state.Entity  `json:"entities"`
	Edges        []memory.Edge   `json:"edges"`
}

type contextModule = ContextModule
type contextJSON = ContextFile

// ensureOutDir creates outDir and drops a .gitignore so the output stays out of
// source control even when a custom --out is inside the repo.
func ensureOutDir(outDir string) error {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(outDir, ".gitignore"), []byte("*\n"), 0o644)
}

// ReadContext reads and decodes a context.json written by WriteContext.
func ReadContext(path string) (*ContextFile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cf ContextFile
	if err := json.Unmarshal(data, &cf); err != nil {
		return nil, err
	}
	return &cf, nil
}

// WriteContext writes <outDir>/context.json with the scan, entities, and edges.
func WriteContext(outDir string, scan *ScanResult, entities []state.Entity, edges []memory.Edge, graphBackend string) error {
	if err := ensureOutDir(outDir); err != nil {
		return err
	}

	payload := ContextFile{
		Root:         scan.Root,
		GraphBackend: graphBackend,
		Files:        scan.Files,
		Entities:     entities,
		Edges:        edges,
	}
	textByID := make(map[string]string, len(entities))
	for _, e := range entities {
		textByID[e.ID] = e.Text
	}
	payload.Modules = make([]ContextModule, 0, len(scan.Modules))
	for _, m := range scan.Modules {
		id := moduleEntityID(m.Dir)
		payload.Modules = append(payload.Modules, ContextModule{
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

// SymbolsFile is the on-disk <repo>/.cc/symbols.json shape written when CBM
// symbol metadata and rich edges are available.
type SymbolsFile struct {
	Symbols []state.Symbol     `json:"symbols,omitempty"`
	Edges   []state.SymbolEdge `json:"edges,omitempty"`
}

// ReadSymbols reads and decodes a symbols.json written by WriteSymbols.
func ReadSymbols(path string) (*SymbolsFile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var sf SymbolsFile
	if err := json.Unmarshal(data, &sf); err != nil {
		return nil, err
	}
	return &sf, nil
}

// WriteSymbols writes <outDir>/symbols.json in compact JSON for fast compile loads.
func WriteSymbols(outDir string, symbols []state.Symbol, edges []state.SymbolEdge) error {
	if err := ensureOutDir(outDir); err != nil {
		return err
	}
	data, err := json.Marshal(SymbolsFile{Symbols: symbols, Edges: edges})
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return os.WriteFile(filepath.Join(outDir, "symbols.json"), data, 0o644)
}
