package mcp

import (
	"fmt"
	"io"
	"os"
)

// Command implements `cc mcp`: a stdio MCP server.
func Command(args []string, stdout, stderr io.Writer) int {
	if len(args) != 0 {
		fmt.Fprintln(stderr, "cc mcp: takes no arguments")
		return 2
	}
	if err := NewServer().Serve(os.Stdin, stdout); err != nil {
		fmt.Fprintf(stderr, "cc mcp: %v\n", err)
		return 1
	}
	return 0
}
