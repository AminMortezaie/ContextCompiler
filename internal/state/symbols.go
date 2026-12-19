package state

// Symbol is a code symbol (Function, Method, Class, Struct, Interface, Type)
// extracted from a repository index such as codebase-memory-mcp.
type Symbol struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	File      string `json:"file"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
}

// SymbolEdge is a directed symbol- or file-level relation from CBM
// (calls, tests, co_change).
type SymbolEdge struct {
	Rel      string `json:"rel"`
	FromFile string `json:"from_file"`
	FromName string `json:"from_name,omitempty"`
	ToFile   string `json:"to_file"`
	ToName   string `json:"to_name,omitempty"`
}
