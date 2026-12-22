package orchestrate

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aminmortezaie/contextcompiler/internal/initproj"
	"github.com/aminmortezaie/contextcompiler/internal/memory"
	"github.com/aminmortezaie/contextcompiler/internal/state"
)

func initTestRepo(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	mustGit(t, dir, "init", "-q", "-b", "main")
	mustGit(t, dir, "config", "user.name", "test")
	mustGit(t, dir, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("base a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.txt"), []byte("base b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, dir, "add", "-A")
	mustGit(t, dir, "commit", "-q", "-m", "init")
	return dir, gitHead(dir)
}

func mustGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRunDAGParallelWorktreesAndCleanMerge(t *testing.T) {
	repo, base := initTestRepo(t)
	shared := t.TempDir()
	t.Setenv("RUN_SHARED", shared)
	script := writeScript(t, t.TempDir(), "worker.sh", `#!/bin/sh
set -eu
echo "pwd=$PWD id=$CC_SLICE_ID" >> "$RUN_SHARED/workers.log"
: > "$RUN_SHARED/ready-$CC_SLICE_ID"
i=0
while [ "$(ls "$RUN_SHARED"/ready-* 2>/dev/null | wc -l)" -lt 2 ]; do
  i=$((i+1))
  if [ "$i" -gt 300 ]; then echo "barrier timeout" >&2; exit 1; fi
  sleep 0.01
done
f=$(printf '%s' "$CC_SLICE_FILES" | cut -d, -f1)
printf '%s\n' "$CC_SLICE_ID" > "$CC_WORKTREE/$f"
`)
	plan := &PlanDAG{
		Version: "0.2", Task: "parallel", BaseSHA: base,
		Slices: []Slice{
			{ID: "s1", Stage: 0, Files: []string{"a.txt"}, Brief: Brief{TestCmd: "grep -q s1 a.txt"}},
			{ID: "s2", Stage: 0, Files: []string{"b.txt"}, Brief: Brief{TestCmd: "grep -q s2 b.txt"}},
		},
	}
	report, err := RunDAG(context.Background(), plan, RunDAGOptions{
		Repo: repo, RunID: "parallel", WorkerCmd: "sh " + script,
		Timeout: 10 * time.Second, MaxParallel: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Status != "pass" || report.Merged != 2 || report.Vetoed != 0 {
		t.Fatalf("report=%+v", report)
	}
	for _, r := range report.Receipts {
		if !r.Approved || r.Verdict != "pass" {
			t.Fatalf("receipt=%+v", r)
		}
	}
	if got := currentBranch(repo); got != "cc-run/parallel" {
		t.Fatalf("branch=%q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(repo, "a.txt")); string(got) != "s1\n" {
		t.Fatalf("a.txt=%q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(repo, "b.txt")); string(got) != "s2\n" {
		t.Fatalf("b.txt=%q", got)
	}
	if dirtyWorktree(repo) {
		t.Fatal("repository left dirty")
	}
	log, err := os.ReadFile(filepath.Join(shared, "workers.log"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(log)), "\n")
	if len(lines) != 2 {
		t.Fatalf("workers=%q", log)
	}
	if lines[0] == lines[1] || !strings.Contains(lines[0], ".cc/worktrees/parallel/") || !strings.Contains(lines[1], ".cc/worktrees/parallel/") {
		t.Fatalf("workers did not run in distinct worktrees: %q", log)
	}
	if _, err := os.Stat(filepath.Join(repo, ".cc", "worktrees", "parallel")); !os.IsNotExist(err) {
		t.Fatalf("worktree dir not cleaned: %v", err)
	}
	reportData, err := os.ReadFile(filepath.Join(repo, ".cc", "run-report.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fromDisk RunReport
	if err := json.Unmarshal(reportData, &fromDisk); err != nil || fromDisk.Merged != 2 {
		t.Fatalf("report disk=%s err=%v", reportData, err)
	}
}

func TestRunDAGAuditorVetoesOutOfScopeEdit(t *testing.T) {
	repo, base := initTestRepo(t)
	script := writeScript(t, t.TempDir(), "worker.sh", `#!/bin/sh
set -eu
printf 'changed\n' > "$CC_WORKTREE/a.txt"
printf 'oops\n' > "$CC_WORKTREE/outside.txt"
`)
	plan := &PlanDAG{
		Version: "0.2", Task: "scope", BaseSHA: base,
		Slices: []Slice{{ID: "s1", Stage: 0, Files: []string{"a.txt"}, Brief: Brief{TestCmd: "true"}}},
	}
	report, err := RunDAG(context.Background(), plan, RunDAGOptions{
		Repo: repo, RunID: "scope", WorkerCmd: "sh " + script, Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Status != "failed" || report.Merged != 0 || report.Vetoed != 1 {
		t.Fatalf("report=%+v", report)
	}
	r := report.Receipts[0]
	if r.Approved || r.Verdict != "veto" {
		t.Fatalf("receipt=%+v", r)
	}
	scopeOK := false
	for _, c := range r.Checks {
		if c.Name == "scope" {
			scopeOK = !c.OK && strings.Contains(c.Detail, "outside.txt")
		}
	}
	if !scopeOK {
		t.Fatalf("scope check missing: %+v", r.Checks)
	}
	if got, _ := os.ReadFile(filepath.Join(repo, "a.txt")); string(got) != "base a\n" {
		t.Fatalf("a.txt changed: %q", got)
	}
	if _, err := os.Stat(filepath.Join(repo, "outside.txt")); !os.IsNotExist(err) {
		t.Fatalf("out-of-scope file merged: %v", err)
	}
	if dirtyWorktree(repo) {
		t.Fatal("repository left dirty after veto")
	}
	if _, err := os.Stat(filepath.Join(repo, ".cc", "worktrees", "scope")); !os.IsNotExist(err) {
		t.Fatalf("worktree dir not cleaned: %v", err)
	}
}

func TestRunDAGAuditorVetoRetriesOnCleanEscalatedWorktree(t *testing.T) {
	repo, base := initTestRepo(t)
	state := t.TempDir()
	t.Setenv("RETRY_STATE", state)
	script := writeScript(t, t.TempDir(), "worker.sh", `#!/bin/sh
set -eu
if [ ! -f "$RETRY_STATE/first-done" ]; then
  printf 'first\n' > "$CC_WORKTREE/a.txt"
  printf 'oops\n' > "$CC_WORKTREE/outside.txt"
  : > "$RETRY_STATE/first-done"
  exit 0
fi
[ "${CC_ESCALATE:-}" = "1" ] || { echo "CC_ESCALATE missing" >&2; exit 1; }
[ -n "${CC_VETO_REASON:-}" ] || { echo "CC_VETO_REASON missing" >&2; exit 1; }
[ ! -e "$CC_WORKTREE/outside.txt" ] || { echo "stale out-of-scope file leaked into retry" >&2; exit 1; }
[ "$(cat "$CC_WORKTREE/a.txt")" = "base a" ] || { echo "assigned file not reset" >&2; exit 1; }
printf '%s\n' "$CC_VETO_REASON" > "$RETRY_STATE/reason"
printf 'fixed\n' > "$CC_WORKTREE/a.txt"
`)
	plan := &PlanDAG{
		Version: "0.2", Task: "scope retry", BaseSHA: base,
		Slices: []Slice{{ID: "s1", Stage: 0, Files: []string{"a.txt"}, Brief: Brief{TestCmd: "grep -q fixed a.txt"}}},
	}
	report, err := RunDAG(context.Background(), plan, RunDAGOptions{
		Repo: repo, RunID: "scope-retry", WorkerCmd: "sh " + script, Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Status != "pass" || report.Merged != 1 || report.Vetoed != 0 {
		t.Fatalf("report=%+v receipts=%+v", report, report.Receipts)
	}
	r := report.Receipts[0]
	if !r.Approved || r.Verdict != "pass" {
		t.Fatalf("receipt=%+v", r)
	}
	if got, _ := os.ReadFile(filepath.Join(repo, "a.txt")); string(got) != "fixed\n" {
		t.Fatalf("a.txt=%q", got)
	}
	if _, err := os.Stat(filepath.Join(repo, "outside.txt")); !os.IsNotExist(err) {
		t.Fatalf("out-of-scope file merged: %v", err)
	}
	reason, err := os.ReadFile(filepath.Join(state, "reason"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(reason), "outside.txt") {
		t.Fatalf("CC_VETO_REASON=%q, want out-of-scope reason", reason)
	}
	if dirtyWorktree(repo) {
		t.Fatal("repository left dirty")
	}
}

func TestRunDAGSingleRoleAllowsOutOfScopeEdit(t *testing.T) {
	repo, base := initTestRepo(t)
	script := writeScript(t, t.TempDir(), "worker.sh", `#!/bin/sh
set -eu
printf 'changed\n' > "$CC_WORKTREE/a.txt"
printf 'outside\n' > "$CC_WORKTREE/outside.txt"
`)
	plan := &PlanDAG{
		Version: "0.2", Task: "single scope", BaseSHA: base,
		Slices: []Slice{{
			ID: "s1", Role: "single", Kind: "single", Stage: 0,
			Files: []string{"a.txt"}, Brief: Brief{TestCmd: "true"},
		}},
	}
	report, err := RunDAG(context.Background(), plan, RunDAGOptions{
		Repo: repo, RunID: "single-scope", WorkerCmd: "sh " + script, Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Status != "pass" || report.Merged != 1 || report.Vetoed != 0 {
		t.Fatalf("report=%+v", report)
	}
	r := report.Receipts[0]
	if !r.Approved || r.Verdict != "pass" {
		t.Fatalf("receipt=%+v", r)
	}
	scopeOK := false
	for _, c := range r.Checks {
		if c.Name == "scope" {
			scopeOK = c.OK
		}
	}
	if !scopeOK {
		t.Fatalf("scope check failed in single mode: %+v", r.Checks)
	}
	if got, _ := os.ReadFile(filepath.Join(repo, "outside.txt")); string(got) != "outside\n" {
		t.Fatalf("outside.txt=%q", got)
	}
	if dirtyWorktree(repo) {
		t.Fatal("repository left dirty")
	}
}

func TestRunDAGSingleRoleStillVetoesFailingTest(t *testing.T) {
	repo, base := initTestRepo(t)
	script := writeScript(t, t.TempDir(), "worker.sh", `#!/bin/sh
set -eu
printf 'changed\n' > "$CC_WORKTREE/a.txt"
printf 'outside\n' > "$CC_WORKTREE/outside.txt"
`)
	plan := &PlanDAG{
		Version: "0.2", Task: "single failing test", BaseSHA: base,
		Slices: []Slice{{
			ID: "s1", Role: "single", Kind: "single", Stage: 0,
			Files: []string{"a.txt"}, Brief: Brief{TestCmd: "false"},
		}},
	}
	report, err := RunDAG(context.Background(), plan, RunDAGOptions{
		Repo: repo, RunID: "single-test", WorkerCmd: "sh " + script, Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Status != "failed" || report.Merged != 0 || report.Vetoed != 1 {
		t.Fatalf("report=%+v", report)
	}
	r := report.Receipts[0]
	if r.Approved || r.Verdict != "veto" {
		t.Fatalf("receipt=%+v", r)
	}
	if _, err := os.Stat(filepath.Join(repo, "outside.txt")); !os.IsNotExist(err) {
		t.Fatalf("out-of-scope file merged despite failing test: %v", err)
	}
	if dirtyWorktree(repo) {
		t.Fatal("repository left dirty")
	}
}

func TestRunDAGParallelRoleVetoesOutOfScopeEdit(t *testing.T) {
	repo, base := initTestRepo(t)
	script := writeScript(t, t.TempDir(), "worker.sh", `#!/bin/sh
set -eu
printf 'changed\n' > "$CC_WORKTREE/a.txt"
printf 'outside\n' > "$CC_WORKTREE/outside.txt"
`)
	plan := &PlanDAG{
		Version: "0.2", Task: "parallel scope", BaseSHA: base,
		Slices: []Slice{{
			ID: "s1", Role: "parallel", Kind: "parallel", Stage: 0,
			Files: []string{"a.txt"}, Brief: Brief{TestCmd: "true"},
		}},
	}
	report, err := RunDAG(context.Background(), plan, RunDAGOptions{
		Repo: repo, RunID: "parallel-scope", WorkerCmd: "sh " + script, Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Status != "failed" || report.Merged != 0 || report.Vetoed != 1 {
		t.Fatalf("report=%+v", report)
	}
	r := report.Receipts[0]
	if r.Approved || r.Verdict != "veto" {
		t.Fatalf("receipt=%+v", r)
	}
	scopeOK := false
	for _, c := range r.Checks {
		if c.Name == "scope" {
			scopeOK = !c.OK && strings.Contains(c.Detail, "outside.txt")
		}
	}
	if !scopeOK {
		t.Fatalf("scope check missing: %+v", r.Checks)
	}
	if _, err := os.Stat(filepath.Join(repo, "outside.txt")); !os.IsNotExist(err) {
		t.Fatalf("out-of-scope file merged: %v", err)
	}
	if dirtyWorktree(repo) {
		t.Fatal("repository left dirty")
	}
}

func TestRunDAGAuditorVetoesFailingTest(t *testing.T) {
	repo, base := initTestRepo(t)
	script := writeScript(t, t.TempDir(), "worker.sh", `#!/bin/sh
set -eu
printf 'wrong\n' > "$CC_WORKTREE/a.txt"
`)
	plan := &PlanDAG{
		Version: "0.2", Task: "tests", BaseSHA: base,
		Slices: []Slice{{ID: "s1", Stage: 0, Files: []string{"a.txt"}, Brief: Brief{TestCmd: "cat a.txt && false"}}},
	}
	report, err := RunDAG(context.Background(), plan, RunDAGOptions{
		Repo: repo, RunID: "tests", WorkerCmd: "sh " + script, Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Status != "failed" || report.Merged != 0 || report.Vetoed != 1 {
		t.Fatalf("report=%+v", report)
	}
	r := report.Receipts[0]
	if r.Approved || r.Verdict != "veto" || r.ExitCode == 0 {
		t.Fatalf("receipt=%+v", r)
	}
	if r.Command != "cat a.txt && false" || !strings.Contains(r.OutputTail, "wrong") {
		t.Fatalf("receipt command/tail=%+v", r)
	}
	if got, _ := os.ReadFile(filepath.Join(repo, "a.txt")); string(got) != "base a\n" {
		t.Fatalf("a.txt changed: %q", got)
	}
	if dirtyWorktree(repo) {
		t.Fatal("repository left dirty after veto")
	}
}

func TestRunDAGTimeoutCascadeFallback(t *testing.T) {
	repo, base := initTestRepo(t)
	primary := writeScript(t, t.TempDir(), "primary.sh", `#!/bin/sh
set -eu
printf 'partial\n' > "$CC_WORKTREE/a.txt"
sleep 5
`)
	fallback := writeScript(t, t.TempDir(), "fallback.sh", `#!/bin/sh
set -eu
if [ "$(cat "$CC_WORKTREE/a.txt")" != "base a" ]; then
  echo "fallback worktree was not fresh" >&2
  exit 1
fi
printf 'fallback\n' > "$CC_WORKTREE/a.txt"
`)
	plan := &PlanDAG{
		Version: "0.2", Task: "cascade", BaseSHA: base,
		Slices: []Slice{{ID: "s1", Stage: 0, Files: []string{"a.txt"}, Brief: Brief{TestCmd: "grep -q fallback a.txt"}}},
	}
	start := time.Now()
	report, err := RunDAG(context.Background(), plan, RunDAGOptions{
		Repo: repo, RunID: "cascade", WorkerCmd: "sh " + primary,
		FallbackCmd: "sh " + fallback, Timeout: 200 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 4*time.Second {
		t.Fatalf("timeout cascade took too long: %s", time.Since(start))
	}
	if report.Status != "pass" || report.Merged != 1 || report.Vetoed != 0 {
		t.Fatalf("report=%+v", report)
	}
	r := report.Receipts[0]
	if !r.Approved || !strings.HasSuffix(r.Branch, "-fallback") {
		t.Fatalf("receipt=%+v", r)
	}
	if got, _ := os.ReadFile(filepath.Join(repo, "a.txt")); string(got) != "fallback\n" {
		t.Fatalf("a.txt=%q", got)
	}
	if dirtyWorktree(repo) {
		t.Fatal("repository left dirty")
	}
	if _, err := os.Stat(filepath.Join(repo, ".cc", "worktrees", "cascade")); !os.IsNotExist(err) {
		t.Fatalf("worktree dir not cleaned: %v", err)
	}
}

func TestCommandPlanTaskScopedStaysCompact(t *testing.T) {
	dir := t.TempDir()
	ccDir := filepath.Join(dir, ".cc")
	if err := os.MkdirAll(ccDir, 0o755); err != nil {
		t.Fatal(err)
	}
	files := []initproj.FileInfo{
		{Path: "internal/alpha/retry.go", Lang: "go", Tokens: 100},
		{Path: "internal/alpha/retry_test.go", Lang: "go", Tokens: 80},
		{Path: "internal/beta/helper.go", Lang: "go", Tokens: 80},
	}
	entities := []state.Entity{
		{ID: "file:internal/alpha/retry.go", Kind: state.KindDocument, Title: "internal/alpha/retry.go", Text: "add retry backoff logic"},
		{ID: "file:internal/alpha/retry_test.go", Kind: state.KindDocument, Title: "internal/alpha/retry_test.go", Text: "tests for retry backoff"},
		{ID: "file:internal/beta/helper.go", Kind: state.KindDocument, Title: "internal/beta/helper.go", Text: "helper used by retry caller"},
	}
	for i := 0; i < 43; i++ {
		p := fmt.Sprintf("pkg/f%02d/file.go", i)
		files = append(files, initproj.FileInfo{Path: p, Lang: "go", Tokens: 60})
		entities = append(entities, state.Entity{
			ID: "file:" + p, Kind: state.KindDocument, Title: p, Text: "miscellaneous unrelated module code",
		})
	}
	cf := &initproj.ContextFile{
		Root: dir, Files: files, Entities: entities,
		Edges: []memory.Edge{
			{ID: "imp:retry:helper", FromID: "file:internal/alpha/retry.go", ToID: "file:internal/beta/helper.go", Rel: "imports"},
			{ID: "tests:retry", FromID: "file:internal/alpha/retry_test.go", ToID: "file:internal/alpha/retry.go", Rel: "tests"},
		},
	}
	ctxBytes, _ := json.Marshal(cf)
	if err := os.WriteFile(filepath.Join(ccDir, "context.json"), ctxBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	code := CommandPlan([]string{"--task", "add retry backoff", "--dir", dir, "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	var scoped PlanDAG
	if err := json.Unmarshal(stdout.Bytes(), &scoped); err != nil {
		t.Fatal(err)
	}
	scopedFiles := map[string]bool{}
	for _, s := range scoped.Slices {
		for _, f := range s.Files {
			scopedFiles[f] = true
		}
	}
	if len(scopedFiles) == 0 || len(scopedFiles) > 20 {
		t.Fatalf("scoped files=%d", len(scopedFiles))
	}
	if len(scoped.Slices) >= 20 || len(scoped.Slices) == len(files) {
		t.Fatalf("scoped plan is not compact: %d slices for %d files", len(scoped.Slices), len(files))
	}
	if !scopedFiles["internal/alpha/retry.go"] {
		t.Fatalf("task seed missing from scoped plan: %v", scopedFiles)
	}
	if !scopedFiles["internal/beta/helper.go"] {
		t.Fatalf("1-hop neighbor missing from scoped plan: %v", scopedFiles)
	}

	stdout.Reset()
	stderr.Reset()
	code = CommandPlan([]string{"--task", "add retry backoff", "--dir", dir, "--all", "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("all exit=%d stderr=%s", code, stderr.String())
	}
	var full PlanDAG
	if err := json.Unmarshal(stdout.Bytes(), &full); err != nil {
		t.Fatal(err)
	}
	fullFiles := map[string]bool{}
	for _, s := range full.Slices {
		for _, f := range s.Files {
			fullFiles[f] = true
		}
	}
	if len(fullFiles) != len(files) {
		t.Fatalf("--all covered %d files, want %d", len(fullFiles), len(files))
	}
	if len(full.Slices) <= len(scoped.Slices) {
		t.Fatalf("--all slices=%d scoped=%d", len(full.Slices), len(scoped.Slices))
	}
}

func initGoTestRepo(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	mustGit(t, dir, "init", "-q", "-b", "main")
	mustGit(t, dir, "config", "user.name", "test")
	mustGit(t, dir, "config", "user.email", "test@example.com")
	write := func(rel, body string) {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.com/targeted\n\ngo 1.20\n")
	write("pkg/a/a.go", "package a\n\nfunc Value() int { return 1 }\n")
	write("pkg/a/a_test.go", "package a\n\nimport \"testing\"\n\nfunc TestValue(t *testing.T) {\n\tif Value() != 42 {\n\t\tt.Fatal(\"value\")\n\t}\n}\n")
	write("pkg/b/b_test.go", "package b\n\nimport \"testing\"\n\nfunc TestUnrelatedFailure(t *testing.T) {\n\tt.Fatal(\"unrelated package must not run\")\n}\n")
	mustGit(t, dir, "add", "-A")
	mustGit(t, dir, "commit", "-q", "-m", "init")
	return dir, gitHead(dir)
}

func TestRunDAGAuditorRunsOnlyTargetedGoPackages(t *testing.T) {
	repo, base := initGoTestRepo(t)
	script := writeScript(t, t.TempDir(), "worker.sh", `#!/bin/sh
set -eu
cat > "$CC_WORKTREE/pkg/a/a.go" <<'EOF'
package a

func Value() int { return 42 }
EOF
`)
	plan := &PlanDAG{
		Version: "0.2", Task: "targeted go audit", BaseSHA: base,
		Slices: []Slice{{
			ID: "single", Role: "single", Kind: "single", Stage: 0,
			Files: []string{"pkg/a/a.go"},
			Brief: Brief{TestCmd: "go test -count=1 ./..."},
		}},
	}
	report, err := RunDAG(context.Background(), plan, RunDAGOptions{
		Repo: repo, RunID: "targeted-go", WorkerCmd: "sh " + script, Timeout: 30 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Status != "pass" || report.Merged != 1 || report.Vetoed != 0 {
		t.Fatalf("report=%+v receipts=%+v", report, report.Receipts)
	}
	r := report.Receipts[0]
	if !r.Approved || r.Verdict != "pass" {
		t.Fatalf("receipt=%+v", r)
	}
	if r.Command != "go test -count=1 ./pkg/a" {
		t.Fatalf("auditor command=%q, want targeted package only", r.Command)
	}
	if strings.Contains(r.Command, "...") || strings.Contains(r.Command, "pkg/b") {
		t.Fatalf("auditor command ran unrelated packages: %q", r.Command)
	}
}

func TestRunDAGAuditorSkipsRecursiveCmdWhenNoGoFilesChanged(t *testing.T) {
	repo, base := initGoTestRepo(t)
	script := writeScript(t, t.TempDir(), "worker.sh", `#!/bin/sh
set -eu
exit 0
`)
	plan := &PlanDAG{
		Version: "0.2", Task: "no go diff", BaseSHA: base,
		Slices: []Slice{{
			ID: "hub", Role: "hub", Kind: "hub", Stage: 0,
			Files: []string{"pkg/a/a.go"},
			Brief: Brief{TestCmd: "go test -count=1 ./..."},
		}},
	}
	report, err := RunDAG(context.Background(), plan, RunDAGOptions{
		Repo: repo, RunID: "no-go-diff", WorkerCmd: "sh " + script, Timeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Status != "pass" || report.Merged != 1 || report.Vetoed != 0 {
		t.Fatalf("report=%+v receipts=%+v", report, report.Receipts)
	}
	r := report.Receipts[0]
	if r.Command != "" {
		t.Fatalf("recursive test_cmd should be skipped when no Go files changed: %q", r.Command)
	}
	for _, c := range r.Checks {
		if c.Name == "tests" && (!c.OK || !strings.Contains(c.Detail, "no test_cmd configured")) {
			t.Fatalf("tests check=%+v", c)
		}
	}
}

func initReverseDepRepo(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	mustGit(t, dir, "init", "-q", "-b", "main")
	mustGit(t, dir, "config", "user.name", "test")
	mustGit(t, dir, "config", "user.email", "test@example.com")
	write := func(rel, body string) {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.com/revdep\n\ngo 1.20\n")
	write("pkg/a/a.go", "package a\n\nfunc Value() int { return 1 }\n")
	write("pkg/a/a_test.go", "package a\n\nimport \"testing\"\n\nfunc TestNoop(t *testing.T) {}\n")
	write("pkg/b/b.go", "package b\n\nimport \"example.com/revdep/pkg/a\"\n\nfunc Use() int { return a.Value() }\n")
	mustGit(t, dir, "add", "-A")
	mustGit(t, dir, "commit", "-q", "-m", "init")
	return dir, gitHead(dir)
}

func TestRunDAGAuditorCatchesDirectReverseImporterCompileFailure(t *testing.T) {
	repo, base := initReverseDepRepo(t)
	script := writeScript(t, t.TempDir(), "worker.sh", `#!/bin/sh
set -eu
cat > "$CC_WORKTREE/pkg/a/a.go" <<'EOF'
package a

func Value(x int) int { return x }
EOF
`)
	plan := &PlanDAG{
		Version: "0.2", Task: "change signature", BaseSHA: base,
		Slices: []Slice{{
			ID: "s1", Role: "parallel", Kind: "parallel", Stage: 0,
			Files: []string{"pkg/a/a.go"},
			Brief: Brief{TestCmd: "go test -count=1 ./pkg/a"},
		}},
	}
	report, err := RunDAG(context.Background(), plan, RunDAGOptions{
		Repo: repo, RunID: "revdep", WorkerCmd: "sh " + script, Timeout: 30 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Status != "failed" || report.Merged != 0 || report.Vetoed != 1 {
		t.Fatalf("report=%+v receipts=%+v", report, report.Receipts)
	}
	r := report.Receipts[0]
	if r.Approved || r.Verdict != "veto" {
		t.Fatalf("receipt=%+v", r)
	}
	if !strings.Contains(r.Command, "go test -run=^$ ./pkg/b") {
		t.Fatalf("auditor command=%q, want reverse-importer compile check", r.Command)
	}
	found := false
	for _, c := range r.Checks {
		if c.Name == "revdeps" {
			if c.OK || !strings.Contains(c.Detail, "pkg/b") && !strings.Contains(c.Detail, "not enough arguments") {
				t.Fatalf("revdeps check=%+v", c)
			}
			found = true
		}
	}
	if !found {
		t.Fatalf("missing revdeps check: %+v", r.Checks)
	}
	if !strings.Contains(r.OutputTail, "pkg/b") && !strings.Contains(r.OutputTail, "not enough arguments") {
		t.Fatalf("compiler error missing from output tail: %q", r.OutputTail)
	}
	if got, _ := os.ReadFile(filepath.Join(repo, "pkg/a/a.go")); !strings.Contains(string(got), "func Value() int") {
		t.Fatalf("vetoed slice leaked into repository: %q", got)
	}
}

func TestRunDAGSingleSelfRepairsReverseImporterFromAuditorFeedback(t *testing.T) {
	repo, base := initReverseDepRepo(t)
	script := writeScript(t, t.TempDir(), "worker.sh", `#!/bin/sh
set -eu
if grep -q "reverse-importer" "$CC_SLICE_BRIEF"; then
  cat > "$CC_WORKTREE/pkg/b/b.go" <<'EOF'
package b

import "example.com/revdep/pkg/a"

func Use() int { return a.Value(1) }
EOF
else
  cat > "$CC_WORKTREE/pkg/a/a.go" <<'EOF'
package a

func Value(x int) int { return x }
EOF
fi
`)
	plan := &PlanDAG{
		Version: "0.2", Task: "change signature", BaseSHA: base,
		Slices: []Slice{{
			ID: "single", Role: "single", Kind: "single", Stage: 0,
			Files: []string{"pkg/a/a.go"},
			Brief: Brief{Goal: "change signature"},
		}},
	}
	report, err := RunDAG(context.Background(), plan, RunDAGOptions{
		Repo: repo, RunID: "revdep-repair", WorkerCmd: "sh " + script, Timeout: 30 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Status != "pass" || report.Merged != 1 || report.Vetoed != 0 {
		t.Fatalf("report=%+v receipts=%+v", report, report.Receipts)
	}
	if got, _ := os.ReadFile(filepath.Join(repo, "pkg/b/b.go")); !strings.Contains(string(got), "a.Value(1)") {
		t.Fatalf("reverse importer not repaired: %q", got)
	}
}

func TestResolveAuditTestCmdGoRepoFallback(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := resolveAuditTestCmd(dir, []string{"pkg/a/a.go", "pkg/a/a_test.go", "pkg/b/b.go"}, "go test -count=1 ./..."); got != "go test -count=1 ./pkg/a ./pkg/b" {
		t.Fatalf("targeted cmd=%q", got)
	}
	if got := resolveAuditTestCmd(dir, []string{"README.md"}, "go test -count=1 ./..."); got != "" {
		t.Fatalf("recursive fallback=%q, want empty", got)
	}
	if got := resolveAuditTestCmd(dir, []string{"README.md"}, "go test -count=1 ./pkg/a"); got != "go test -count=1 ./pkg/a" {
		t.Fatalf("targeted fallback=%q", got)
	}
}
