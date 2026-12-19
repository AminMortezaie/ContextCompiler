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
	for _, name := range []string{"cc_init", "cc_compile", "cc_spec", "cc_plan", "cc_log", "cc_report"} {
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

func responseMap(t *testing.T, resp any) map[string]any {
	t.Helper()
	b, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestPing(t *testing.T) {
	m := responseMap(t, NewServer().HandleLine([]byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}`)))
	result, ok := m["result"].(map[string]any)
	if !ok {
		t.Fatalf("ping result missing: %v", m)
	}
	if len(result) != 0 {
		t.Fatalf("ping result=%v, want empty object", result)
	}
}

func TestProtocolVersionNegotiation(t *testing.T) {
	s := NewServer()
	for _, tc := range []struct{ requested, want string }{
		{"2024-11-05", "2024-11-05"},
		{"2025-03-26", "2025-03-26"},
		{"2025-06-18", "2025-06-18"},
		{"1999-01-01", "2025-06-18"},
	} {
		line := []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"` + tc.requested + `"}}`)
		m := responseMap(t, s.HandleLine(line))
		result := m["result"].(map[string]any)
		if got := result["protocolVersion"]; got != tc.want {
			t.Fatalf("requested %s got %v, want %s", tc.requested, got, tc.want)
		}
	}
}

func TestToolErrorReturnsResult(t *testing.T) {
	line := []byte(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"cc_init","arguments":{}}}`)
	m := responseMap(t, NewServer().HandleLine(line))
	if _, ok := m["error"]; ok {
		t.Fatalf("tool failure returned JSON-RPC error: %v", m)
	}
	result, ok := m["result"].(map[string]any)
	if !ok {
		t.Fatalf("tool failure result missing: %v", m)
	}
	if result["isError"] != true {
		t.Fatalf("isError=%v, want true", result["isError"])
	}
	content := result["content"].([]any)
	text := content[0].(map[string]any)["text"].(string)
	if !strings.Contains(text, "repo is required") {
		t.Fatalf("tool error text=%q", text)
	}
}

func TestInvalidRequestKeepsID(t *testing.T) {
	s := NewServer()
	m := responseMap(t, s.HandleLine([]byte(`{"jsonrpc":"2.0","id":42,"method":5}`)))
	e, ok := m["error"].(map[string]any)
	if !ok || int(e["code"].(float64)) != -32600 {
		t.Fatalf("wrong-typed method response=%v, want -32600", m)
	}
	if id, ok := m["id"].(float64); !ok || int(id) != 42 {
		t.Fatalf("id=%v, want 42", m["id"])
	}

	m = responseMap(t, s.HandleLine([]byte(`{"jsonrpc":"1.0","id":"x","method":"ping"}`)))
	e, ok = m["error"].(map[string]any)
	if !ok || int(e["code"].(float64)) != -32600 {
		t.Fatalf("bad jsonrpc response=%v, want -32600", m)
	}
	if m["id"] != "x" {
		t.Fatalf("id=%v, want x", m["id"])
	}
}

func TestLogUnderscoreKeys(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "fieldlog.jsonl")
	req := map[string]any{
		"jsonrpc": "2.0",
		"id":      8,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "cc_log",
			"arguments": map[string]any{
				"log":               logPath,
				"agent":             "tester",
				"project":           "proj",
				"item":              "item-1",
				"task_type":         "bugfix",
				"difficulty_est":    "routine",
				"model":             "test/model",
				"tier":              "mid",
				"result":            "pass",
				"context_strategy":  "none",
				"accepted_by_agent": true,
			},
		},
	}
	line, _ := json.Marshal(req)
	m := responseMap(t, NewServer().HandleLine(line))
	result, ok := m["result"].(map[string]any)
	if !ok {
		t.Fatalf("cc_log failed: %v", m)
	}
	if result["isError"] == true {
		t.Fatalf("cc_log isError: %v", result["content"])
	}
	text := resultText(t, m)
	if !strings.Contains(text, "logged run_id=") {
		t.Fatalf("cc_log output=%q", text)
	}
	if _, err := os.Stat(logPath); err != nil {
		t.Fatalf("log not written: %v", err)
	}
}

func TestCompileCompactAndAudit(t *testing.T) {
	ctxPath := setupContext(t)
	call := func(audit bool) (map[string]any, string) {
		args := map[string]any{
			"context": ctxPath,
			"task":    "fix cc log export truncation",
			"budget":  2000,
		}
		if audit {
			args["audit"] = true
		}
		req := map[string]any{
			"jsonrpc": "2.0",
			"id":      9,
			"method":  "tools/call",
			"params":  map[string]any{"name": "cc_compile", "arguments": args},
		}
		line, _ := json.Marshal(req)
		text := resultText(t, NewServer().HandleLine(line))
		var out map[string]any
		if err := json.Unmarshal([]byte(text), &out); err != nil {
			t.Fatalf("compile output is not JSON: %v\n%s", err, text)
		}
		return out, text
	}

	compact, compactText := call(false)
	for _, key := range []string{"compiled_context", "budget_usage", "selected_ids"} {
		if _, ok := compact[key]; !ok {
			t.Fatalf("compact output missing %s: %s", key, compactText)
		}
	}
	if _, ok := compact["audit"]; ok {
		t.Fatalf("compact output should omit audit: %s", compactText)
	}
	if _, ok := compact["excluded_ids"]; ok {
		t.Fatalf("compact output should omit excluded_ids: %s", compactText)
	}

	full, fullText := call(true)
	if _, ok := full["audit"]; !ok {
		t.Fatalf("audit output missing audit: %s", fullText)
	}
	if len(fullText) <= len(compactText) {
		t.Fatalf("audit output (%d B) not larger than compact (%d B)", len(fullText), len(compactText))
	}
}

func TestCallSpec(t *testing.T) {
	ctxPath := setupContext(t)
	req := map[string]any{
		"jsonrpc": "2.0",
		"id":      10,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "cc_spec",
			"arguments": map[string]any{
				"context": ctxPath,
				"task":    "add pkg a helper",
				"budget":  2000,
				"format":  "openspec",
			},
		},
	}
	line, _ := json.Marshal(req)
	text := resultText(t, NewServer().HandleLine(line))
	if !strings.Contains(text, "# Proposal / Goal") {
		t.Fatalf("cc_spec openspec output missing Proposal heading: %s", text)
	}
	if !strings.Contains(text, "## Verification") {
		t.Fatalf("cc_spec openspec output missing Verification heading: %s", text)
	}

	req["params"].(map[string]any)["arguments"].(map[string]any)["format"] = "json"
	line, _ = json.Marshal(req)
	jsonText := resultText(t, NewServer().HandleLine(line))
	var parsed map[string]any
	if err := json.Unmarshal([]byte(jsonText), &parsed); err != nil {
		t.Fatalf("cc_spec json output invalid: %v\n%s", err, jsonText)
	}
	if _, ok := parsed["files_to_edit"]; !ok {
		t.Fatalf("cc_spec json output missing files_to_edit: %s", jsonText)
	}
}
