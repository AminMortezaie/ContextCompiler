package fieldlog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var (
	fixture = filepath.Join("testdata", "opencode-export-usage.json")
	prices  = filepath.Join("..", "..", "configs", "pricing.json")
)

func baseArgs(log string) []string {
	return []string{
		"--log", log,
		"--pricing", prices,
		"--agent", "tester",
		"--project", "context-compiler",
		"--item", "cc-log-selftest",
		"--task-type", "test",
		"--difficulty-est", "trivial",
		"--model", "opencode-go/deepseek-v4.1-flash",
		"--result", "pass",
		"--context-strategy", "hand_picked",
	}
}

func readRows(t *testing.T, path string) []map[string]any {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var rows []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var row map[string]any
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			t.Fatalf("line %q: %v", line, err)
		}
		rows = append(rows, row)
	}
	return rows
}

func TestCommandAppendsValidRow(t *testing.T) {
	log := filepath.Join(t.TempDir(), "runs.jsonl")
	var out, errb bytes.Buffer
	args := append(baseArgs(log), "--export-json", fixture)
	if code := Command(args, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	rows := readRows(t, log)
	if len(rows) != 1 {
		t.Fatalf("rows=%d", len(rows))
	}
	row := rows[0]
	if row["v"] != float64(2) {
		t.Fatalf("v=%v", row["v"])
	}
	if !strings.HasPrefix(row["run_id"].(string), "tester-") {
		t.Fatalf("run_id=%v", row["run_id"])
	}
	if row["tier"] != "flash" {
		t.Fatalf("tier=%v", row["tier"])
	}
	if row["tokens_in"] != float64(1234) || row["tokens_out"] != float64(321) {
		t.Fatalf("tokens=%v/%v", row["tokens_in"], row["tokens_out"])
	}
	if row["tokens_cached"] != float64(900) {
		t.Fatalf("cached=%v", row["tokens_cached"])
	}
	if math.Abs(row["cost_usd"].(float64)-0.0123) > 1e-9 {
		t.Fatalf("cost=%v", row["cost_usd"])
	}
	if math.Abs(row["wall_min"].(float64)-1.0) > 1e-9 {
		t.Fatalf("wall=%v", row["wall_min"])
	}
	baseline := row["baseline"].(map[string]any)
	if baseline["model"] != DefaultBaselineModel || baseline["method"] != "pricing_table" {
		t.Fatalf("baseline=%v", baseline)
	}
	wantBase := (1234.0/1e6)*2.0 + (900.0/1e6)*0.1 + (321.0/1e6)*10.0
	if math.Abs(baseline["est_cost_usd"].(float64)-wantBase) > 1e-12 {
		t.Fatalf("baseline cost=%v want=%v", baseline["est_cost_usd"], wantBase)
	}
	wantSavings := wantBase - 0.0123
	if math.Abs(row["savings_usd"].(float64)-wantSavings) > 1e-12 {
		t.Fatalf("savings=%v want=%v", row["savings_usd"], wantSavings)
	}
	if row["est_tokens"] != nil || row["n_agents"] != nil || row["conflicts"] != nil {
		t.Fatalf("new optional fields should be null: %v", row)
	}
}

func TestUnknownStaysNull(t *testing.T) {
	log := filepath.Join(t.TempDir(), "runs.jsonl")
	var out, errb bytes.Buffer
	if code := Command(baseArgs(log), &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	row := readRows(t, log)[0]
	for _, key := range []string{"tokens_in", "tokens_out", "tokens_cached", "cost_usd", "wall_min", "accepted_by_agent", "rework_needed", "savings_usd"} {
		if row[key] != nil {
			t.Fatalf("%s should be null, got %v", key, row[key])
		}
	}
	baseline := row["baseline"].(map[string]any)
	if baseline["est_cost_usd"] != nil || baseline["est_time_s"] != nil {
		t.Fatalf("baseline estimates should be null: %v", baseline)
	}
}

func TestEstTokensFeedsBaseline(t *testing.T) {
	log := filepath.Join(t.TempDir(), "runs.jsonl")
	args := append(baseArgs(log),
		"--est-tokens", "1000", "--n-agents", "2", "--conflicts", "1",
		"--rework-rounds", "2", "--wall-time-s", "90")
	var out, errb bytes.Buffer
	if code := Command(args, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	row := readRows(t, log)[0]
	if row["est_tokens"] != float64(1000) || row["n_agents"] != float64(2) ||
		row["conflicts"] != float64(1) || row["rework_rounds"] != float64(2) ||
		row["wall_time_s"] != float64(90) {
		t.Fatalf("new fields not recorded: %v", row)
	}
	baseline := row["baseline"].(map[string]any)
	if math.Abs(baseline["est_cost_usd"].(float64)-0.002) > 1e-12 {
		t.Fatalf("est baseline cost=%v", baseline["est_cost_usd"])
	}
	if math.Abs(baseline["est_time_s"].(float64)-20.0) > 1e-9 {
		t.Fatalf("est baseline time=%v", baseline["est_time_s"])
	}
	if row["savings_usd"] != nil {
		t.Fatalf("savings should be null without actual cost: %v", row["savings_usd"])
	}
}

func TestOptionalBoolForms(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{[]string{"--accepted-by-agent"}, true},
		{[]string{"--accepted-by-agent", "true"}, true},
		{[]string{"--accepted-by-agent=false"}, false},
	} {
		log := filepath.Join(t.TempDir(), "runs.jsonl")
		var out, errb bytes.Buffer
		args := append(baseArgs(log), tc.args...)
		if code := Command(args, &out, &errb); code != 0 {
			t.Fatalf("%v: exit %d: %s", tc.args, code, errb.String())
		}
		got := readRows(t, log)[0]["accepted_by_agent"]
		if got != tc.want {
			t.Fatalf("%v -> %v", tc.args, got)
		}
	}
}

func TestValidationErrorWritesNothing(t *testing.T) {
	log := filepath.Join(t.TempDir(), "runs.jsonl")
	args := baseArgs(log)
	args = removeFlag(args, "--result")
	var out, errb bytes.Buffer
	if code := Command(args, &out, &errb); code == 0 {
		t.Fatal("expected non-zero exit")
	}
	if !strings.Contains(errb.String(), "missing required field: result") {
		t.Fatalf("stderr=%q", errb.String())
	}
	if _, err := os.Stat(log); !os.IsNotExist(err) {
		t.Fatalf("log should not exist: %v", err)
	}
}

func TestAppendPreservesOldRows(t *testing.T) {
	log := filepath.Join(t.TempDir(), "runs.jsonl")
	old := `{"ts":"2026-12-04T02:22:00+04:00","agent":"kio","project":"kuchup","item":"old","task_type":"css","model":"opencode/deepseek-v4.1-flash-free","result":"no_diff","tokens_in":0}`
	if err := os.WriteFile(log, []byte(old+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if code := Command(baseArgs(log), &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	b, _ := os.ReadFile(log)
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != 2 || lines[0] != old {
		t.Fatalf("old line changed: %q", string(b))
	}
}

func TestFixtureAndTier(t *testing.T) {
	exp, err := LoadExportFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	rec := NewRecord()
	FillFromExport(rec, exp)
	if rec.TokensIn == nil || *rec.TokensIn != 1234 || rec.TokensOut == nil || *rec.TokensOut != 321 {
		t.Fatalf("export tokens=%v/%v", rec.TokensIn, rec.TokensOut)
	}
	cases := map[string]string{
		"opencode-go/deepseek-v4.1-flash":   "flash",
		"opencode/deepseek-v4.1-flash-free": "free",
		"opencode-go/glm-5.3":               "mid",
		"opencode-go/kimi-k3.1-pro":         "pro",
	}
	for model, want := range cases {
		if got := InferTier(model); got != want {
			t.Errorf("%s -> %s, want %s", model, got, want)
		}
	}
}

func TestFixtureCountsReasoningAsOutput(t *testing.T) {
	exp, err := LoadExportFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	info := exp["info"].(map[string]any)
	tokens := info["tokens"].(map[string]any)
	tokens["output"] = float64(321)
	tokens["reasoning"] = float64(50)
	rec := NewRecord()
	FillFromExport(rec, exp)
	if rec.TokensOut == nil || *rec.TokensOut != 371 {
		t.Fatalf("tokens_out=%v, want 371 (output 321 + reasoning 50)", rec.TokensOut)
	}
}

func TestDefaultLogPath(t *testing.T) {
	custom := filepath.Join(t.TempDir(), "custom.jsonl")
	t.Setenv("CC_FIELD_LOG", custom)
	if got := DefaultLogPath(); got != custom {
		t.Fatalf("env path = %q, want %q", got, custom)
	}

	t.Setenv("CC_FIELD_LOG", "")
	home := t.TempDir()
	t.Setenv("HOME", home)
	want := filepath.Join(home, ".cc", "runs.jsonl")
	if got := DefaultLogPath(); got != want {
		t.Fatalf("default = %q, want %q (box-only path must not be the default)", got, want)
	}
}

func TestAppendCreatesParent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing", "dir", "runs.jsonl")
	rec := NewRecord()
	rec.Agent = "tester"
	rec.RunID = "run-1"
	if err := Append(path, rec); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var row map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(b))), &row); err != nil {
		t.Fatal(err)
	}
	if row["run_id"] != "run-1" {
		t.Fatalf("row = %v", row)
	}
}

func removeFlag(args []string, name string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		if args[i] == name {
			i++
			continue
		}
		out = append(out, args[i])
	}
	return out
}

// writeExportStub writes a fake `opencode` that models the real CLI: when
// stdout is a pipe it emits only the first 131072 bytes of a large export and
// exits 0; when stdout is a regular file it emits the full valid document.
func writeExportStub(t *testing.T) (stub, fullPath string) {
	t.Helper()
	dir := t.TempDir()
	stub = filepath.Join(dir, "opencode-stub")
	fullPath = stub + ".json"
	pad := strings.Repeat("x", 400000)
	doc := fmt.Sprintf(`{"info":{"id":"ses_stub_full","time":{"created":1764800000000,"updated":1764800600000},"tokens":{"input":987654,"output":654321,"reasoning":12345,"cache":{"write":0,"read":111222}},"cost":1.2345},"messages":[{"role":"user","content":"%s"}]}`, pad)
	if err := os.WriteFile(fullPath, []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
case "$1" in
export)
  if [ -p /dev/stdout ]; then
    head -c 131072 "$0.json"
  else
    cat "$0.json"
  fi
  ;;
session)
  echo "[]"
  ;;
*)
  exit 2
  ;;
esac
`
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return stub, fullPath
}

func TestExportCapturesFullFileNotPipe(t *testing.T) {
	stub, fullPath := writeExportStub(t)
	t.Setenv("OPENCODE_BIN", stub)
	t.Setenv("XDG_DATA_HOME", t.TempDir())

	b, err := os.ReadFile(fullPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) < 300000 {
		t.Fatalf("stub export too small: %d bytes", len(b))
	}

	log := filepath.Join(t.TempDir(), "runs.jsonl")
	var out, errb bytes.Buffer
	args := append(baseArgs(log), "--session", "ses_stub_0001")
	if code := Command(args, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	if errb.Len() != 0 {
		t.Fatalf("unexpected stderr: %s", errb.String())
	}
	row := readRows(t, log)[0]
	if row["tokens_in"] != float64(987654) || row["tokens_out"] != float64(666666) {
		t.Fatalf("tokens=%v/%v, want full-export 987654/666666", row["tokens_in"], row["tokens_out"])
	}
	if row["tokens_cached"] != float64(111222) {
		t.Fatalf("cached=%v", row["tokens_cached"])
	}
	if math.Abs(row["cost_usd"].(float64)-1.2345) > 1e-9 {
		t.Fatalf("cost=%v", row["cost_usd"])
	}
	if math.Abs(row["wall_min"].(float64)-10.0) > 1e-9 {
		t.Fatalf("wall=%v", row["wall_min"])
	}
	if row["baseline"] == nil || row["savings_usd"] == nil {
		t.Fatalf("baseline/savings not filled: %v", row)
	}
}

func TestExportJSONInvalidFailsWithoutRow(t *testing.T) {
	_, fullPath := writeExportStub(t)
	b, err := os.ReadFile(fullPath)
	if err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(t.TempDir(), "truncated.json")
	if err := os.WriteFile(bad, b[:131072], 0o644); err != nil {
		t.Fatal(err)
	}

	log := filepath.Join(t.TempDir(), "runs.jsonl")
	var out, errb bytes.Buffer
	args := append(baseArgs(log), "--export-json", bad)
	if code := Command(args, &out, &errb); code == 0 {
		t.Fatal("expected non-zero exit")
	}
	if !strings.Contains(errb.String(), "cc log:") || !strings.Contains(errb.String(), "invalid JSON") {
		t.Fatalf("stderr=%q", errb.String())
	}
	if _, err := os.Stat(log); !os.IsNotExist(err) {
		t.Fatalf("log should not exist: %v", err)
	}
}
