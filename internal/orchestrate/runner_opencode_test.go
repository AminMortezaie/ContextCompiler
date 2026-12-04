package orchestrate

import (
	"context"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const fakeOpenCodeScript = `#!/bin/sh
cmd="$1"
case "$cmd" in
  run)
    if [ -n "$CC_FAKE_TOUCH" ]; then
      printf 'touched\n' > "$CC_FAKE_TOUCH"
    fi
    if [ -n "$CC_FAKE_LARGE" ]; then
      if [ ! -f /dev/stdout ]; then
        printf 'large output requires a regular stdout file\n' >&2
        exit 1
      fi
      i=0
      while [ $i -lt 4000 ]; do
        printf 'xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx\n'
        i=$((i+1))
      done
      printf '{"subtasks":[{"id":"t1","description":"large","target_files":["a.go"],"est_tokens":5}],"est_single_tokens":10}\n'
    else
      printf 'done\n'
    fi
    exit 0
    ;;
  session)
    if [ "$2" = "list" ]; then
      printf '[{"id":"ses_fake_1","updated":1764800060000}]\n'
      exit 0
    fi
    ;;
  export)
    cat <<'EOF'
{"info":{"id":"ses_fake_1","time":{"created":1764800000000,"updated":1764800060000},"tokens":{"input":1234,"output":321,"reasoning":0,"cache":{"write":0,"read":900}},"cost":0.0123},"messages":[]}
EOF
    exit 0
    ;;
esac
exit 1
`

func fakeOpenCode(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "opencode")
	if err := os.WriteFile(path, []byte(fakeOpenCodeScript), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func newRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	gitRun(t, dir, "init", "-b", "main")
	gitRun(t, dir, "config", "user.email", "test@example.com")
	gitRun(t, dir, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(dir, "base.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, dir, "add", ".")
	gitRun(t, dir, "commit", "-m", "initial")
	return dir
}

func TestOpenCodeRunnerPassAndTokenFill(t *testing.T) {
	dir := newRepo(t)
	bin := fakeOpenCode(t)
	t.Setenv("CC_FAKE_TOUCH", filepath.Join(dir, "touched.txt"))

	r := &OpenCodeRunner{Bin: bin, Dir: dir}
	res, err := r.RunTask(context.Background(), TaskRequest{
		Subtask:    Subtask{ID: "t1", Description: "d", TargetFiles: []string{"touched.txt"}},
		Model:      "m",
		Branch:     "cc/run/t1",
		BaseBranch: "main",
		Dir:        dir,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Result != "pass" {
		t.Fatalf("result=%q notes=%q", res.Result, res.Notes)
	}
	if res.TokensIn == nil || *res.TokensIn != 1234 {
		t.Fatalf("tokens_in=%v", res.TokensIn)
	}
	if res.TokensOut == nil || *res.TokensOut != 321 {
		t.Fatalf("tokens_out=%v", res.TokensOut)
	}
	if res.TokensCached == nil || *res.TokensCached != 900 {
		t.Fatalf("tokens_cached=%v", res.TokensCached)
	}
	if res.CostUSD == nil || math.Abs(*res.CostUSD-0.0123) > 1e-9 {
		t.Fatalf("cost=%v", res.CostUSD)
	}
	if res.WallTimeS == nil {
		t.Fatal("wall_time_s should be measured locally")
	}
}

func TestOpenCodeRunnerNoDiffWhenClean(t *testing.T) {
	dir := newRepo(t)
	bin := fakeOpenCode(t)

	r := &OpenCodeRunner{Bin: bin, Dir: dir}
	res, err := r.RunTask(context.Background(), TaskRequest{
		Subtask:    Subtask{ID: "t1", Description: "d", TargetFiles: []string{"a.go"}},
		Model:      "m",
		Branch:     "cc/run/t1",
		BaseBranch: "main",
		Dir:        dir,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Result != "no_diff" {
		t.Fatalf("result=%q notes=%q", res.Result, res.Notes)
	}
}

func TestOpenCodeRunnerMergeConflictCounted(t *testing.T) {
	dir := newRepo(t)

	gitRun(t, dir, "switch", "-c", "feature")
	if err := os.WriteFile(filepath.Join(dir, "foo.txt"), []byte("feature\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, dir, "add", ".")
	gitRun(t, dir, "commit", "-m", "feature change")

	gitRun(t, dir, "switch", "main")
	if err := os.WriteFile(filepath.Join(dir, "foo.txt"), []byte("main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, dir, "add", ".")
	gitRun(t, dir, "commit", "-m", "main change")

	r := &OpenCodeRunner{Dir: dir}
	conflicts, err := r.Integrate(context.Background(), TaskRequest{
		Branch: "feature", BaseBranch: "main", Dir: dir,
	})
	if err != nil {
		t.Fatal(err)
	}
	if conflicts < 1 {
		t.Fatalf("conflicts=%d", conflicts)
	}
	if branch := strings.TrimSpace(gitRun(t, dir, "rev-parse", "--abbrev-ref", "HEAD")); branch != "main" {
		t.Fatalf("HEAD branch=%q", branch)
	}
	if _, err := os.Stat(filepath.Join(dir, ".git", "MERGE_HEAD")); !os.IsNotExist(err) {
		t.Fatal("merge was not aborted")
	}
}

func TestOpenCodePlannerFakeBinaryLargeOutput(t *testing.T) {
	bin := fakeOpenCode(t)
	t.Setenv("CC_FAKE_LARGE", "1")

	p := &OpenCodePlanner{Bin: bin, Model: "m", Dir: t.TempDir()}
	draft, err := p.Plan(context.Background(), "task", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(draft.Subtasks) != 1 || draft.Subtasks[0].ID != "t1" {
		t.Fatalf("draft=%+v", draft)
	}
	if draft.EstSingleTokens == nil || *draft.EstSingleTokens != 10 {
		t.Fatalf("est_single_tokens=%v", draft.EstSingleTokens)
	}
}
