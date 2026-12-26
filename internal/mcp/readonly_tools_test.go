package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFixture(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, body := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func callToolResult(t *testing.T, args map[string]any, name string) (string, bool) {
	t.Helper()
	req := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params":  map[string]any{"name": name, "arguments": args},
	}
	line, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	m := responseMap(t, NewServer().HandleLine(line))
	result, ok := m["result"].(map[string]any)
	if !ok {
		t.Fatalf("tool %s returned no result: %v", name, m)
	}
	isError, _ := result["isError"].(bool)
	return resultText(t, m), isError
}

func TestSearchMatchesTruncationAndMissingRepo(t *testing.T) {
	repo := t.TempDir()
	writeFixture(t, repo, map[string]string{
		"alpha.go":  "package demo\n// needle here\n",
		"other.txt": "needle too\n",
	})

	text, isErr := callToolResult(t, map[string]any{
		"repo_dir": repo,
		"query":    "needle",
		"glob":     "*.go",
	}, "cc_search")
	if isErr {
		t.Fatalf("cc_search error: %s", text)
	}
	if !strings.Contains(text, "alpha.go:2:") || !strings.Contains(text, "needle here") {
		t.Fatalf("cc_search output missing match: %s", text)
	}
	if strings.Contains(text, "other.txt") {
		t.Fatalf("cc_search glob filter not applied: %s", text)
	}

	missing := filepath.Join(repo, "does-not-exist")
	text, isErr = callToolResult(t, map[string]any{
		"repo_dir": missing,
		"query":    "needle",
	}, "cc_search")
	if !isErr || !strings.Contains(text, "not a directory") {
		t.Fatalf("cc_search missing repo: isError=%v text=%q", isErr, text)
	}
}

func TestOutlineGoFileAndDir(t *testing.T) {
	repo := t.TempDir()
	src := `package sample

type Widget struct {
	Name  string
	Count int
}

func NewWidget(name string) *Widget {
	bodySecret := 42
	return &Widget{Name: name, Count: bodySecret}
}

func (w *Widget) Label(prefix string) string {
	return prefix + w.Name + "SECRET_BODY"
}
`
	writeFixture(t, repo, map[string]string{"pkg/a.go": src})

	text, isErr := callToolResult(t, map[string]any{
		"repo_dir": repo,
		"path":     "pkg/a.go",
	}, "cc_outline")
	if isErr {
		t.Fatalf("cc_outline file error: %s", text)
	}
	for _, want := range []string{
		"package sample",
		"pkg/a.go:3: type Widget struct{Name string; Count int}",
		"pkg/a.go:8: func NewWidget(name string) *Widget",
		"pkg/a.go:13: func (w *Widget) Label(prefix string) string",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("cc_outline file missing %q:\n%s", want, text)
		}
	}
	for _, secret := range []string{"bodySecret", "SECRET_BODY", "return"} {
		if strings.Contains(text, secret) {
			t.Fatalf("cc_outline leaked body content %q:\n%s", secret, text)
		}
	}

	text, isErr = callToolResult(t, map[string]any{
		"repo_dir": repo,
		"path":     "pkg",
	}, "cc_outline")
	if isErr {
		t.Fatalf("cc_outline dir error: %s", text)
	}
	for _, want := range []string{
		"package sample",
		"pkg/a.go:3: type Widget",
		"pkg/a.go:8: func NewWidget",
		"pkg/a.go:13: func (w *Widget) Label",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("cc_outline dir missing %q:\n%s", want, text)
		}
	}
}

func TestImpactMultiPackage(t *testing.T) {
	repo := t.TempDir()
	writeFixture(t, repo, map[string]string{
		"go.mod":                "module example.com/fixture\n\ngo 1.25.0\n",
		"pkg/core/core.go":      "package core\n\nfunc Do() {}\n",
		"pkg/core/core_test.go": "package core\n",
		"pkg/api/api.go":        "package api\n\nimport \"example.com/fixture/pkg/core\"\n\nfunc Use() { core.Do() }\n",
		"pkg/api/api_test.go":   "package api\n",
		"pkg/cli/cli.go":        "package cli\n\nimport \"example.com/fixture/pkg/core\"\n\nfunc Main() { core.Do() }\n",
		"pkg/cli/cli_test.go":   "package cli\n",
		"pkg/unrelated/u.go":    "package unrelated\n",
	})

	text, isErr := callToolResult(t, map[string]any{
		"repo_dir": repo,
		"paths":    []string{"pkg/core"},
	}, "cc_impact")
	if isErr {
		t.Fatalf("cc_impact error: %s", text)
	}
	for _, want := range []string{
		"target packages:",
		"./pkg/core",
		"reverse importers:",
		"./pkg/api",
		"./pkg/cli",
		"test files:",
		"pkg/api/api_test.go",
		"pkg/cli/cli_test.go",
		"pkg/core/core_test.go",
		"go test -count=1 ./pkg/core",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("cc_impact missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "unrelated") {
		t.Fatalf("cc_impact included unrelated package:\n%s", text)
	}
	if strings.Index(text, "./pkg/api") > strings.Index(text, "./pkg/cli") {
		t.Fatalf("cc_impact reverse importers not sorted:\n%s", text)
	}
}

func TestOmittedRepoDirDefaultsToCwd(t *testing.T) {
	repo := t.TempDir()
	writeFixture(t, repo, map[string]string{
		"go.mod":                "module example.com/fixture\n\ngo 1.25.0\n",
		"pkg/core/core.go":      "package core\n\n// needle\nfunc Do() {}\n",
		"pkg/core/core_test.go": "package core\n",
		"pkg/api/api.go":        "package api\n\nimport \"example.com/fixture/pkg/core\"\n\nfunc Use() { core.Do() }\n",
	})
	t.Chdir(repo)

	text, isErr := callToolResult(t, map[string]any{"query": "needle"}, "cc_search")
	if isErr || !strings.Contains(text, "pkg/core/core.go:3:") {
		t.Fatalf("cc_search without repo_dir: isError=%v text=%q", isErr, text)
	}
	text, isErr = callToolResult(t, map[string]any{"path": "pkg/core/core.go"}, "cc_outline")
	if isErr || !strings.Contains(text, "func Do()") {
		t.Fatalf("cc_outline without repo_dir: isError=%v text=%q", isErr, text)
	}
	text, isErr = callToolResult(t, map[string]any{"paths": []string{"pkg/core"}}, "cc_impact")
	if isErr || !strings.Contains(text, "./pkg/api") || !strings.Contains(text, "go test -count=1 ./pkg/core") {
		t.Fatalf("cc_impact without repo_dir: isError=%v text=%q", isErr, text)
	}
}

func TestReadonlyOutputCapSpill(t *testing.T) {
	repo := t.TempDir()
	var src strings.Builder
	src.WriteString("package huge\n")
	for i := 0; i < 600; i++ {
		fmt.Fprintf(&src, "func F%04d(x string) string { return x }\n", i)
	}
	writeFixture(t, repo, map[string]string{"huge.go": src.String()})

	text, isErr := callToolResult(t, map[string]any{
		"repo_dir": repo,
		"path":     "huge.go",
	}, "cc_outline")
	if isErr {
		t.Fatalf("cc_outline huge error: %s", text)
	}
	if len(text) > readonlyOutputMaxBytes {
		t.Fatalf("capped output %d bytes, want <= %d", len(text), readonlyOutputMaxBytes)
	}
	if !strings.Contains(text, "func F0000(") || !strings.Contains(text, "func F0599(") {
		t.Fatalf("capped output did not keep head and tail")
	}
	const prefix = "full output at "
	start := strings.Index(text, prefix)
	if start < 0 {
		t.Fatalf("missing full-output path marker: %s", text)
	}
	rest := text[start+len(prefix):]
	end := strings.Index(rest, "] ...")
	if end < 0 {
		t.Fatalf("malformed truncation marker: %s", text)
	}
	fullPath := rest[:end]
	t.Cleanup(func() { _ = os.Remove(fullPath) })
	if !strings.Contains(text, "... [truncated ") {
		t.Fatalf("missing truncation byte count: %s", text)
	}
	info, err := os.Stat(fullPath)
	if err != nil {
		t.Fatalf("stat spilled file %q: %v", fullPath, err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("spilled file mode = %o, want 600", info.Mode().Perm())
	}
	data, err := os.ReadFile(fullPath)
	if err != nil {
		t.Fatalf("read spilled file: %v", err)
	}
	if len(data) <= readonlyOutputMaxBytes || !strings.Contains(string(data), "func F0599(") {
		t.Fatalf("spilled file does not contain full output (%d bytes)", len(data))
	}
}

func TestReadonlyToolsListBudget(t *testing.T) {
	resp := NewServerWithReadonly(true).HandleLine([]byte(listLine))
	b, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) > 2700 {
		t.Fatalf("readonly tools/list JSON is %d bytes, want <= 2700", len(b))
	}
	m := responseMap(t, resp)
	tools := m["result"].(map[string]any)["tools"].([]any)
	for _, raw := range tools {
		tool := raw.(map[string]any)
		schema := tool["inputSchema"].(map[string]any)
		required, _ := schema["required"].([]any)
		for _, r := range required {
			if r == "repo_dir" {
				t.Fatalf("%s still requires repo_dir", tool["name"])
			}
		}
	}
}

func toolNamesFromList(t *testing.T, line string) []string {
	t.Helper()
	m := responseMap(t, NewServer().HandleLine([]byte(line)))
	result, ok := m["result"].(map[string]any)
	if !ok {
		t.Fatalf("tools/list no result: %v", m)
	}
	rawTools, ok := result["tools"].([]any)
	if !ok {
		t.Fatalf("tools/list no tools: %v", m)
	}
	names := make([]string, 0, len(rawTools))
	for _, tool := range rawTools {
		names = append(names, tool.(map[string]any)["name"].(string))
	}
	return names
}

func TestReadonlyToolsList(t *testing.T) {
	names := toolNamesFromList(t, listLine)
	got := map[string]bool{}
	for _, n := range names {
		got[n] = true
	}
	for _, n := range []string{"cc_search", "cc_outline", "cc_impact"} {
		if !got[n] {
			t.Fatalf("default tools/list missing %s: %v", n, names)
		}
	}

	oldIn, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldStdin := os.Stdin
	os.Stdin = oldIn
	defer func() {
		os.Stdin = oldStdin
		_ = oldIn.Close()
	}()
	go func() {
		_, _ = io.WriteString(w, listLine+"\n")
		_ = w.Close()
	}()
	var out, errBuf bytes.Buffer
	if code := Command([]string{"--readonly"}, &out, &errBuf); code != 0 {
		t.Fatalf("cc mcp --readonly exit=%d stderr=%s", code, errBuf.String())
	}
	msgs := decodeLines(t, out.Bytes())
	if len(msgs) != 1 {
		t.Fatalf("cc mcp --readonly responses=%q", out.String())
	}
	result, ok := msgs[0]["result"].(map[string]any)
	if !ok {
		t.Fatalf("readonly tools/list no result: %v", msgs[0])
	}
	tools := result["tools"].([]any)
	if len(tools) != 4 {
		t.Fatalf("readonly tools/list has %d tools, want 4: %v", len(tools), tools)
	}
	only := map[string]bool{}
	for _, tool := range tools {
		only[tool.(map[string]any)["name"].(string)] = true
	}
	for _, want := range []string{"cc_search", "cc_outline", "cc_impact"} {
		if !only[want] {
			t.Fatalf("readonly tools/list missing %s: %v", want, only)
		}
	}
	for _, unwanted := range []string{"cc_init", "cc_compile", "cc_spec", "cc_plan", "cc_log", "cc_report"} {
		if only[unwanted] {
			t.Fatalf("readonly tools/list exposed %s: %v", unwanted, only)
		}
	}
}
