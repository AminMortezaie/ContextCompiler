package mcp

import (
	"fmt"
	"io"
	"os"
)

// Command implements `cc mcp [--readonly]`: a stdio MCP server.
func Command(args []string, stdout, stderr io.Writer) int {
	readonly := false
	for _, arg := range args {
		switch arg {
		case "--readonly", "-readonly":
			readonly = true
		case "-h", "--help":
			fmt.Fprintln(stderr, "usage: cc mcp [--readonly]")
			return 0
		default:
			fmt.Fprintf(stderr, "cc mcp: unknown argument %q\n", arg)
			return 2
		}
	}
	if err := NewServerWithReadonly(readonly).Serve(os.Stdin, stdout); err != nil {
		fmt.Fprintf(stderr, "cc mcp: %v\n", err)
		return 1
	}
	return 0
}
