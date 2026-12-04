package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aminmortezaie/contextcompiler/internal/initproj"
)

func setupContext(t *testing.T) string {
	t.Helper()
	t.Setenv("OPENCODE_BASE_URL", "")
	t.Setenv("OPENCODE_API_KEY", "")
	t.Setenv("OPENCODE_API_KEY_3", "")

	root := filepath.Join("..", "initproj", "testdata", "repo1")
	out := t.TempDir()
	err := initproj.Run(context.Background(), root, initproj.Options{
		Out:         out,
		Log:         filepath.Join(out, "fieldlog.jsonl"),
		NoSummarize: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(out, "context.json")
}

func decodeLines(t *testing.T, b []byte) []map[string]any {
	t.Helper()
	var msgs []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("bad response line %q: %v", line, err)
		}
		msgs = append(msgs, m)
	}
	return msgs
}

func resultText(t *testing.T, resp any) string {
	t.Helper()
	b, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	result, ok := m["result"].(map[string]any)
	if !ok {
		t.Fatalf("response has no result: %s", b)
	}
	content, ok := result["content"].([]any)
	if !ok || len(content) == 0 {
		t.Fatalf("response has no content: %s", b)
	}
	item, _ := content[0].(map[string]any)
	text, _ := item["text"].(string)
	return text
}

func errorCode(t *testing.T, resp any) int {
	t.Helper()
	b, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	e, ok := m["error"].(map[string]any)
	if !ok {
		t.Fatalf("response has no error: %s", b)
	}
	return int(e["code"].(float64))
}

const initLine = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`
const listLine = `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`

func TestInitializeToolsList(t *testing.T) {
	s := NewServer()

	var buf bytes.Buffer
	if err := s.Serve(strings.NewReader(initLine+"\n"+listLine+"\n"), &buf); err != nil {
		t.Fatal(err)
	}
	msgs := decodeLines(t, buf.Bytes())
	if len(msgs) != 2 {
		t.Fatalf("got %d responses, want 2: %s", len(msgs), buf.String())
	}
	info := msgs[0]["result"].(map[string]any)["serverInfo"].(map[string]any)
	if info["name"] != "cc" {
		t.Fatalf("serverInfo=%v", info)
	}

	tools := msgs[1]["result"].(map[string]any)["tools"].([]any)
	got := map[string]bool{}
	for _, tool := range tools {
		got[tool.(map[string]any)["name"].(string)] = true
	}
	for _, name := range []string{"cc_init", "cc_compile", "cc_plan", "cc_log", "cc_report"} {
		if !got[name] {
			t.Fatalf("tools/list missing %s: %v", name, got)
		}
	}

	// io.Pipe proves the server streams responses instead of buffering input.
	pr, pw := io.Pipe()
	var piped bytes.Buffer
	done := make(chan error, 1)
	go func() { done <- s.Serve(pr, &piped) }()
	if _, err := io.WriteString(pw, initLine+"\n"+listLine+"\n"); err != nil {
		t.Fatal(err)
	}
	pw.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(decodeLines(t, piped.Bytes())) != 2 {
		t.Fatalf("pipe responses=%q", piped.String())
	}
}

func TestCallCompile(t *testing.T) {
	ctxPath := setupContext(t)
	req := map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "cc_compile",
			"arguments": map[string]any{
				"context": ctxPath,
				"task":    "fix cc log export truncation",
				"budget":  1500,
			},
		},
	}
	line, _ := json.Marshal(req)
	text := resultText(t, NewServer().HandleLine(line))
	if !strings.Contains(text, `"compiled_context"`) {
		t.Fatalf("compile output missing compiled_context: %s", text)
	}
	if !strings.Contains(text, `"tokens_used"`) {
		t.Fatalf("compile output missing tokens_used: %s", text)
	}
}

func TestCallPlanDraft(t *testing.T) {
	dir := t.TempDir()
	draft := filepath.Join(dir, "draft.json")
	body := `{"subtasks":[{"id":"a","description":"a","target_files":["a.go"],"est_tokens":100}],"est_single_tokens":1000}`
	if err := os.WriteFile(draft, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	req := map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "cc_plan",
			"arguments": map[string]any{"task": "do a thing", "draft": draft},
		},
	}
	line, _ := json.Marshal(req)
	text := resultText(t, NewServer().HandleLine(line))
	if !strings.Contains(text, `"subtasks"`) {
		t.Fatalf("plan output missing subtasks: %s", text)
	}
}

func TestErrorsAndNotifications(t *testing.T) {
	s := NewServer()

	if code := errorCode(t, s.HandleLine([]byte(`{"jsonrpc":"2.0","id":1,"method":"nope"}`))); code != -32601 {
		t.Fatalf("unknown method code=%d", code)
	}
	if code := errorCode(t, s.HandleLine([]byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"nope"}}`))); code != -32602 {
		t.Fatalf("unknown tool code=%d", code)
	}
	if code := errorCode(t, s.HandleLine([]byte(`{not json`))); code != -32700 {
		t.Fatalf("malformed line code=%d", code)
	}

	var out bytes.Buffer
	if err := s.Serve(strings.NewReader(`{"jsonrpc":"2.0","method":"tools/list"}`+"\n"), &out); err != nil {
		t.Fatal(err)
	}
	if out.Len() != 0 {
		t.Fatalf("notification produced output: %q", out.String())
	}
}
