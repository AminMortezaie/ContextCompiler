package ecloop

import (
	"os"
	"path/filepath"
	"testing"
)

func TestBashChangesSourceDetectsPythonWrites(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "pkg", "a.go"), []byte("package pkg\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	write := "python3 - <<'PY'\nfrom pathlib import Path\np=Path('pkg/a.go')\np.write_text(p.read_text())\nPY"
	changed, targets := bashChangesSource(write, repo)
	if !changed || len(targets) != 1 || targets[0] != "pkg/a.go" {
		t.Fatalf("python write: changed=%v targets=%v", changed, targets)
	}
	read := "python3 - <<'PY'\nfrom pathlib import Path\nprint(Path('pkg/a.go').read_text())\nPY"
	if changed, _ := bashChangesSource(read, repo); changed {
		t.Fatal("python read treated as a source change")
	}
}

func TestBashObserveIgnoresPathsOnlyInOutput(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "pkg", "a.go"), []byte("package pkg\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := &State{}
	applyObserve(repo, Contract{}, s, ToolEvent{Tool: "bash", Input: map[string]any{"command": "ls pkg"}, Output: "pkg/a.go\n"})
	applyObserve(repo, Contract{}, s, ToolEvent{Tool: "bash", Input: map[string]any{"command": "grep -R pkg ."}, Output: "pkg/a.go:package pkg\n"})
	if len(s.InspectedFiles) != 0 {
		t.Fatalf("output-only paths counted as inspected: %v", s.InspectedFiles)
	}
	applyObserve(repo, Contract{}, s, ToolEvent{Tool: "bash", Input: map[string]any{"command": "cat pkg/a.go"}, Output: "package pkg\n"})
	if len(s.InspectedFiles) != 1 || s.InspectedFiles[0] != "pkg/a.go" {
		t.Fatalf("cat of named file not inspected: %v", s.InspectedFiles)
	}
}
