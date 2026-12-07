package orchestrate

import (
	"os"
	"testing"
)

// TestMain keeps cc init on the built-in graph so tests do not depend on a
// host codebase-memory-mcp install.
func TestMain(m *testing.M) {
	os.Setenv("CC_CBM_BIN", "")
	os.Exit(m.Run())
}
