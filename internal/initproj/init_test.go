package initproj

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/aminmortezaie/contextcompiler/internal/fieldlog"
	"github.com/aminmortezaie/contextcompiler/internal/fieldreport"
)

type stubSummarizer struct {
	name  string
	calls int
	err   error
}

func (s *stubSummarizer) Name() string { return s.name }

func (s *stubSummarizer) Summarize(_ context.Context, dir, _ string) (string, error) {
	s.calls++
	if s.err != nil {
		return "", s.err
	}
	if dir == "" {
		dir = "."
	}
	return "summary of " + dir, nil
}

func copyTree(t *testing.T, src string) string {
	t.Helper()
	dst := filepath.Join(t.TempDir(), "repo")
	if err := filepath.Walk(src, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, info.Mode())
	}); err != nil {
		t.Fatal(err)
	}
	return dst
}

func sourceModuleCount(t *testing.T, root string) int {
	t.Helper()
	scan, err := Scan(root)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, m := range scan.Modules {
		if moduleHasSource(m) {
			n++
		}
	}
	return n
}

func TestRunIncrementalCache(t *testing.T) {
	root := copyTree(t, filepath.Join("testdata", "repo1"))
	want := sourceModuleCount(t, root)
	if want == 0 {
		t.Fatal("fixture has no source modules")
	}
	out := filepath.Join(t.TempDir(), "out")
	logPath := filepath.Join(t.TempDir(), "log.jsonl")
	stub := &stubSummarizer{name: "stub"}
	opts := Options{Out: out, Log: logPath, summarizer: stub}

	if err := Run(context.Background(), root, opts); err != nil {
		t.Fatal(err)
	}
	if stub.calls != want {
		t.Fatalf("first run calls = %d, want %d", stub.calls, want)
	}

	scan, err := Scan(root)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(out, "context.json"))
	if err != nil {
		t.Fatal(err)
	}
	var payload contextJSON
	if err := json.Unmarshal(data, &payload); err != nil {
		t.Fatal(err)
	}
	textByID := make(map[string]string, len(payload.Entities))
	for _, e := range payload.Entities {
		textByID[e.ID] = e.Text
	}
	summaries := make(map[string]string, len(payload.Modules))
	for _, m := range payload.Modules {
		summaries[m.Dir] = m.Summary
		if moduleHasSourceByDir(scan, m.Dir) {
			if m.Summary == "" {
				t.Fatalf("module %q summary empty", m.Dir)
			}
			if textByID[moduleEntityID(m.Dir)] == "" {
				t.Fatalf("module %q entity text empty", m.Dir)
			}
		}
	}

	cacheData, err := os.ReadFile(filepath.Join(out, "cache.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cache summaryCache
	if err := json.Unmarshal(cacheData, &cache); err != nil {
		t.Fatal(err)
	}
	if len(cache) != want {
		t.Fatalf("cache entries = %d, want %d", len(cache), want)
	}

	before := stub.calls
	if err := Run(context.Background(), root, opts); err != nil {
		t.Fatal(err)
	}
	if stub.calls != before {
		t.Fatalf("rerun made %d new calls, want 0", stub.calls-before)
	}

	var sourcePath string
	for _, m := range scan.Modules {
		if !moduleHasSource(m) {
			continue
		}
		for _, f := range m.Files {
			if f.Lang == "go" || f.Lang == "python" {
				sourcePath = filepath.Join(root, filepath.FromSlash(f.Path))
				break
			}
		}
		if sourcePath != "" {
			break
		}
	}
	if sourcePath == "" {
		t.Fatal("no source file found")
	}
	body, err := os.ReadFile(sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sourcePath, append(body, []byte("\n// touched\n")...), 0o644); err != nil {
		t.Fatal(err)
	}

	before = stub.calls
	if err := Run(context.Background(), root, opts); err != nil {
		t.Fatal(err)
	}
	if stub.calls-before != 1 {
		t.Fatalf("one changed file made %d new calls, want 1", stub.calls-before)
	}

	before = stub.calls
	forceOpts := opts
	forceOpts.Force = true
	if err := Run(context.Background(), root, forceOpts); err != nil {
		t.Fatal(err)
	}
	if stub.calls-before != want {
		t.Fatalf("force made %d new calls, want %d", stub.calls-before, want)
	}
}

func TestRunDefaultOutSkipsSelf(t *testing.T) {
	root := copyTree(t, filepath.Join("testdata", "repo1"))
	opts := Options{Log: filepath.Join(t.TempDir(), "log.jsonl"), NoSummarize: true}
	for i := 0; i < 2; i++ {
		if err := Run(context.Background(), root, opts); err != nil {
			t.Fatal(err)
		}
	}

	out := filepath.Join(root, ".cc")
	data, err := os.ReadFile(filepath.Join(out, "context.json"))
	if err != nil {
		t.Fatal(err)
	}
	var payload contextJSON
	if err := json.Unmarshal(data, &payload); err != nil {
		t.Fatal(err)
	}
	for _, f := range payload.Files {
		if strings.HasPrefix(f.Path, ".cc/") {
			t.Fatalf("second run ingested own output: %q", f.Path)
		}
	}
	gi, err := os.ReadFile(filepath.Join(out, ".gitignore"))
	if err != nil {
		t.Fatal(err)
	}
	if string(gi) != "*\n" {
		t.Fatalf(".gitignore = %q, want %q", string(gi), "*\n")
	}
}

func moduleHasSourceByDir(scan *ScanResult, dir string) bool {
	for _, m := range scan.Modules {
		if m.Dir == dir {
			return moduleHasSource(m)
		}
	}
	return false
}

func TestRunFieldlogRow(t *testing.T) {
	root := filepath.Join("testdata", "repo1")
	logPath := filepath.Join(t.TempDir(), "log.jsonl")
	stub := &stubSummarizer{name: "stub"}
	opts := Options{Out: t.TempDir(), Log: logPath, summarizer: stub}
	if err := Run(context.Background(), root, opts); err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 1 {
		t.Fatalf("log lines = %d, want 1: %q", len(lines), string(data))
	}
	var rec fieldlog.Record
	if err := json.Unmarshal([]byte(lines[0]), &rec); err != nil {
		t.Fatal(err)
	}
	if errs := fieldlog.Validate(&rec); len(errs) > 0 {
		t.Fatalf("fieldlog invalid: %v", errs)
	}
	if rec.Item != "cc-init" {
		t.Fatalf("item = %q", rec.Item)
	}
	if rec.Result != "pass" {
		t.Fatalf("result = %q", rec.Result)
	}
}

func TestRunFailureWritesNoRow(t *testing.T) {
	root := filepath.Join("testdata", "repo1")
	logPath := filepath.Join(t.TempDir(), "log.jsonl")
	stub := &stubSummarizer{name: "stub", err: errors.New("boom")}
	opts := Options{Out: t.TempDir(), Log: logPath, summarizer: stub}
	if err := Run(context.Background(), root, opts); err == nil {
		t.Fatal("Run succeeded, want error")
	}
	if _, err := os.Stat(logPath); !os.IsNotExist(err) {
		t.Fatalf("failed init wrote a field-log row: %v", err)
	}
}

func TestRunZeroFilesWritesNoRow(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "log.jsonl")
	opts := Options{Out: t.TempDir(), Log: logPath, NoSummarize: true}
	if err := Run(context.Background(), t.TempDir(), opts); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(logPath); !os.IsNotExist(err) {
		t.Fatalf("zero-file init wrote a field-log row: %v", err)
	}
}

func TestRunDeterministicHasNoBaseline(t *testing.T) {
	root := filepath.Join("testdata", "repo1")
	logPath := filepath.Join(t.TempDir(), "log.jsonl")
	opts := Options{Out: t.TempDir(), Log: logPath, NoSummarize: true}
	if err := Run(context.Background(), root, opts); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	var rec fieldlog.Record
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(data))), &rec); err != nil {
		t.Fatal(err)
	}
	if rec.Model != deterministicName {
		t.Fatalf("model = %q, want %q", rec.Model, deterministicName)
	}
	if rec.Baseline == nil || rec.Baseline.Model != deterministicName {
		t.Fatalf("baseline = %+v, want deterministic model", rec.Baseline)
	}
	if rec.Baseline.EstCostUSD != nil || rec.Baseline.EstTimeS != nil {
		t.Fatalf("deterministic baseline priced: %+v", rec.Baseline)
	}
	if rec.SavingsUSD != nil {
		t.Fatalf("deterministic savings = %v, want null", *rec.SavingsUSD)
	}

	rep, err := fieldreport.Analyze(logPath, nil, fieldlog.DefaultBaselineModel)
	if err != nil {
		t.Fatal(err)
	}
	if rep.BaselineCost.Sum != 0 || rep.BaselineCost.Known != 0 {
		t.Fatalf("report added a baseline for deterministic row: %+v", rep.BaselineCost)
	}
	if rep.Savings.Sum != 0 || rep.Savings.Known != 0 {
		t.Fatalf("report added savings for deterministic row: %+v", rep.Savings)
	}
}

func TestRunNoSummarize(t *testing.T) {
	root := filepath.Join("testdata", "repo1")
	stub := &stubSummarizer{name: "stub"}
	opts := Options{
		Out:         t.TempDir(),
		Log:         filepath.Join(t.TempDir(), "log.jsonl"),
		NoSummarize: true,
		summarizer:  stub,
	}
	if err := Run(context.Background(), root, opts); err != nil {
		t.Fatal(err)
	}
	if stub.calls != 0 {
		t.Fatalf("calls = %d, want 0", stub.calls)
	}
	if _, err := os.ReadFile(filepath.Join(opts.Out, "context.json")); err != nil {
		t.Fatal(err)
	}
}

func TestRunSkipsSymlinksAndSpecialFiles(t *testing.T) {
	root := t.TempDir()
	write := func(rel, body string) {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("main.go", "package main\n")
	write("keep.txt", "kept\n")
	write("realdir/inner.go", "package inner\n")
	if err := os.Symlink(filepath.Join(root, "realdir"), filepath.Join(root, "linked")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if err := syscall.Mkfifo(filepath.Join(root, "pipe"), 0o644); err != nil {
		t.Skipf("mkfifo unsupported: %v", err)
	}

	out := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "nested", "runs.jsonl")
	if err := Run(context.Background(), root, Options{Out: out, Log: logPath, NoSummarize: true}); err != nil {
		t.Fatalf("Run on symlink tree: %v", err)
	}
	if _, err := os.Stat(filepath.Join(out, "context.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(logPath); err != nil {
		t.Fatalf("field log parent not created: %v", err)
	}
}

func TestRunLogFailureDoesNotAbort(t *testing.T) {
	root := filepath.Join("testdata", "repo1")
	out := t.TempDir()
	logDir := t.TempDir()
	if err := Run(context.Background(), root, Options{Out: out, Log: logDir, NoSummarize: true}); err != nil {
		t.Fatalf("init aborted on unwritable log path: %v", err)
	}
	if _, err := os.Stat(filepath.Join(out, "context.json")); err != nil {
		t.Fatal(err)
	}
}

func TestCommandLogFailureDoesNotAbort(t *testing.T) {
	root := filepath.Join("testdata", "repo1")
	out := t.TempDir()
	logDir := t.TempDir()
	var stdout, stderr bytes.Buffer
	code := Command([]string{root, "--no-summarize", "--out", out, "--log", logDir}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit = %d, want 0; stderr=%s", code, stderr.String())
	}
	if _, err := os.Stat(filepath.Join(out, "context.json")); err != nil {
		t.Fatal(err)
	}
}

func TestCommand(t *testing.T) {
	t.Setenv("OPENCODE_API_KEY", "")
	t.Setenv("OPENCODE_API_KEY_3", "")
	t.Setenv("OPENCODE_BASE_URL", "")
	root := filepath.Join("testdata", "repo1")

	t.Run("missing path", func(t *testing.T) {
		var out, errOut bytes.Buffer
		if got := Command([]string{"--no-summarize"}, &out, &errOut); got != 2 {
			t.Fatalf("exit = %d, want 2", got)
		}
	})

	t.Run("unknown flag", func(t *testing.T) {
		var out, errOut bytes.Buffer
		if got := Command([]string{"--bogus", root}, &out, &errOut); got != 2 {
			t.Fatalf("exit = %d, want 2", got)
		}
	})

	t.Run("help", func(t *testing.T) {
		var out, errOut bytes.Buffer
		if got := Command([]string{"-h"}, &out, &errOut); got != 0 {
			t.Fatalf("exit = %d, want 0", got)
		}
	})

	t.Run("success", func(t *testing.T) {
		var out, errOut bytes.Buffer
		code := Command([]string{
			root,
			"--no-summarize",
			"--out", t.TempDir(),
			"--log", filepath.Join(t.TempDir(), "log.jsonl"),
		}, &out, &errOut)
		if code != 0 {
			t.Fatalf("exit = %d, want 0; stderr=%s", code, errOut.String())
		}
		if !strings.Contains(out.String(), "cc init:") {
			t.Fatalf("stdout = %q", out.String())
		}
	})
}

func TestCommandDefaultIgnoreFlags(t *testing.T) {
	root := writeScanTree(t, map[string]string{
		"main.go":           "package main\n",
		"package-lock.json": "{}\n",
		"big.js":            strings.Repeat("a", 200),
	})
	readFiles := func(out string) map[string]bool {
		data, err := os.ReadFile(filepath.Join(out, "context.json"))
		if err != nil {
			t.Fatal(err)
		}
		var payload contextJSON
		if err := json.Unmarshal(data, &payload); err != nil {
			t.Fatal(err)
		}
		got := make(map[string]bool, len(payload.Files))
		for _, f := range payload.Files {
			got[f.Path] = true
		}
		return got
	}

	var stdout, stderr bytes.Buffer
	out := t.TempDir()
	if code := Command([]string{root, "--no-summarize", "--out", out, "--log", filepath.Join(t.TempDir(), "log.jsonl")}, &stdout, &stderr); code != 0 {
		t.Fatalf("default exit = %d; stderr=%s", code, stderr.String())
	}
	got := readFiles(out)
	if !got["main.go"] || !got["big.js"] || got["package-lock.json"] {
		t.Fatalf("default ignore flags wrong: %v", got)
	}

	stdout.Reset()
	stderr.Reset()
	out = t.TempDir()
	if code := Command([]string{
		root, "--no-summarize", "--out", out, "--log", filepath.Join(t.TempDir(), "log.jsonl"),
		"--no-default-ignores", "--max-file-bytes", "100",
	}, &stdout, &stderr); code != 0 {
		t.Fatalf("no-default exit = %d; stderr=%s", code, stderr.String())
	}
	got = readFiles(out)
	if !got["main.go"] || !got["package-lock.json"] || !got["big.js"] {
		t.Fatalf("no-default ignore flags wrong: %v", got)
	}

	stdout.Reset()
	stderr.Reset()
	out = t.TempDir()
	if code := Command([]string{
		root, "--no-summarize", "--out", out, "--log", filepath.Join(t.TempDir(), "log.jsonl"),
		"--max-file-bytes", "100",
	}, &stdout, &stderr); code != 0 {
		t.Fatalf("max-bytes exit = %d; stderr=%s", code, stderr.String())
	}
	got = readFiles(out)
	if !got["main.go"] || got["package-lock.json"] || got["big.js"] {
		t.Fatalf("max-file-bytes flag wrong: %v", got)
	}

	stdout.Reset()
	stderr.Reset()
	if code := Command([]string{"-h"}, &stdout, &stderr); code != 0 {
		t.Fatalf("help exit = %d", code)
	}
	for _, flag := range []string{"no-default-ignores", "max-file-bytes"} {
		if !strings.Contains(stderr.String(), flag) {
			t.Fatalf("help does not document -%s:\n%s", flag, stderr.String())
		}
	}
}
