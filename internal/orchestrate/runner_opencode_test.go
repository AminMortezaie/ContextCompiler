package orchestrate

import (
	"context"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const fakeOpenCodeScript = `#!/bin/sh
cmd="$1"
case "$cmd" in
  run)
    if [ -n "$CC_FAKE_ARGS" ]; then
      : > "$CC_FAKE_ARGS"
      for a in "$@"; do printf '%s\n' "$a" >> "$CC_FAKE_ARGS"; done
    fi
    if [ -n "$CC_FAKE_PROMPT_COPY" ]; then
      prev=""
      for a in "$@"; do
        if [ "$prev" = "-f" ]; then cp "$a" "$CC_FAKE_PROMPT_COPY"; break; fi
        prev="$a"
      done
    fi
    if [ -n "$CC_FAKE_TOUCH" ]; then
      printf 'touched\n' > "$CC_FAKE_TOUCH"
    fi
    if [ -n "$CC_FAKE_SLEEP" ]; then
      sleep "$CC_FAKE_SLEEP"
    fi
    if [ -n "$CC_FAKE_EXIT" ]; then
      printf '%s\n' "$CC_FAKE_MSG"
      exit "$CC_FAKE_EXIT"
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
    if [ -n "$CC_FAKE_EXPORT_FAIL" ]; then
      exit 1
    fi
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

func TestOpenCodeRunnerVerificationFailureFails(t *testing.T) {
	dir := newRepo(t)
	bin := fakeOpenCode(t)
	t.Setenv("CC_FAKE_TOUCH", filepath.Join(dir, "touched.txt"))

	r := &OpenCodeRunner{Bin: bin, Dir: dir}
	res, err := r.RunTask(context.Background(), TaskRequest{
		Subtask: Subtask{ID: "t1", Description: "d", TargetFiles: []string{"touched.txt"}, TestCmd: "false"},
		Model:   "m", Branch: "cc/run/t1", BaseBranch: "main", Dir: dir, Attempt: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Result != "fail" {
		t.Fatalf("result=%q notes=%q", res.Result, res.Notes)
	}
	if !strings.Contains(res.Notes, "verify: sh -c false") {
		t.Fatalf("notes should name verification: %q", res.Notes)
	}
}

func TestOpenCodeRunnerVerificationNoteUsesOutputTail(t *testing.T) {
	dir := newRepo(t)
	bin := fakeOpenCode(t)
	t.Setenv("CC_FAKE_TOUCH", filepath.Join(dir, "touched.txt"))

	cmd := `printf 'useless%s\n' '-start-marker'; i=0; while [ $i -lt 100 ]; do printf 'padding-%s\n' "$i"; i=$((i+1)); done; printf 'TAIL%s\n' '-MARKER-42'; exit 1`
	r := &OpenCodeRunner{Bin: bin, Dir: dir}
	res, err := r.RunTask(context.Background(), TaskRequest{
		Subtask: Subtask{ID: "t1", Description: "d", TargetFiles: []string{"touched.txt"}, TestCmd: cmd},
		Model:   "m", Branch: "cc/run/t1", BaseBranch: "main", Dir: dir, Attempt: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Result != "fail" {
		t.Fatalf("result=%q notes=%q", res.Result, res.Notes)
	}
	if !strings.Contains(res.Notes, "TAIL-MARKER-42") {
		t.Fatalf("notes should include the output tail: %q", res.Notes)
	}
	if strings.Contains(res.Notes, "useless-start-marker") {
		t.Fatalf("notes should not keep the useless first line: %q", res.Notes)
	}
	if strings.Contains(res.Notes, "\n") {
		t.Fatalf("notes should be a single line: %q", res.Notes)
	}
}

func TestOpenCodeRunnerTimeoutAcceptedWhenVerificationPasses(t *testing.T) {
	dir := newRepo(t)
	bin := fakeOpenCode(t)
	t.Setenv("CC_FAKE_TOUCH", filepath.Join(dir, "touched.txt"))
	t.Setenv("CC_FAKE_SLEEP", "5")

	r := &OpenCodeRunner{Bin: bin, Dir: dir}
	res, err := r.RunTask(context.Background(), TaskRequest{
		Subtask: Subtask{ID: "t1", Description: "d", TargetFiles: []string{"touched.txt"}, TestCmd: "true"},
		Model:   "m", Branch: "cc/run/t1", BaseBranch: "main", Dir: dir, Attempt: 1,
		Timeout: 150 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Result != "pass" {
		t.Fatalf("result=%q notes=%q", res.Result, res.Notes)
	}
	if !strings.Contains(res.Notes, "timeout") {
		t.Fatalf("notes should mention timeout: %q", res.Notes)
	}
}

func TestOpenCodeRunnerNonZeroExitAcceptedWhenVerificationPasses(t *testing.T) {
	dir := newRepo(t)
	bin := fakeOpenCode(t)
	t.Setenv("CC_FAKE_TOUCH", filepath.Join(dir, "touched.txt"))
	t.Setenv("CC_FAKE_EXIT", "1")
	t.Setenv("CC_FAKE_MSG", "provider hiccup")

	r := &OpenCodeRunner{Bin: bin, Dir: dir}
	res, err := r.RunTask(context.Background(), TaskRequest{
		Subtask: Subtask{ID: "t1", Description: "d", TargetFiles: []string{"touched.txt"}, TestCmd: "true"},
		Model:   "m", Branch: "cc/run/t1", BaseBranch: "main", Dir: dir, Attempt: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Result != "pass" {
		t.Fatalf("result=%q notes=%q", res.Result, res.Notes)
	}
	if !strings.Contains(res.Notes, "exit status 1") {
		t.Fatalf("notes should mention the non-zero exit: %q", res.Notes)
	}
}

func TestOpenCodeRunnerCommitsPassingBranch(t *testing.T) {
	dir := newRepo(t)
	bin := fakeOpenCode(t)
	t.Setenv("CC_FAKE_TOUCH", filepath.Join(dir, "touched.txt"))

	r := &OpenCodeRunner{Bin: bin, Dir: dir}
	res, err := r.RunTask(context.Background(), TaskRequest{
		Subtask: Subtask{ID: "t1", Description: "d", TargetFiles: []string{"touched.txt"}, TestCmd: "true"},
		Model:   "m", Branch: "cc/run/t1", BaseBranch: "main", Dir: dir, Attempt: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Result != "pass" {
		t.Fatalf("result=%q notes=%q", res.Result, res.Notes)
	}
	if branch := strings.TrimSpace(gitRun(t, dir, "rev-parse", "--abbrev-ref", "HEAD")); branch != "cc/run/t1" {
		t.Fatalf("HEAD branch=%q", branch)
	}
	if subj := strings.TrimSpace(gitRun(t, dir, "log", "-1", "--format=%s")); subj != "cc: t1 (m)" {
		t.Fatalf("commit subject=%q", subj)
	}
	if status := strings.TrimSpace(gitRun(t, dir, "status", "--porcelain")); status != "" {
		t.Fatalf("tree should be committed: %q", status)
	}
}

func TestOpenCodeRunnerResetsDirtyTreeBetweenLadderSteps(t *testing.T) {
	dir := newRepo(t)
	bin := fakeOpenCode(t)
	first := filepath.Join(dir, "first.txt")
	second := filepath.Join(dir, "second.txt")

	r := &OpenCodeRunner{Bin: bin, Dir: dir}
	t.Setenv("CC_FAKE_TOUCH", first)
	res, err := r.RunTask(context.Background(), TaskRequest{
		Subtask: Subtask{ID: "t1", Description: "d", TargetFiles: []string{"first.txt"}, TestCmd: "false"},
		Model:   "m1", Branch: "cc/run/t1", BaseBranch: "main", Dir: dir, Attempt: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Result != "fail" {
		t.Fatalf("first attempt result=%q notes=%q", res.Result, res.Notes)
	}

	t.Setenv("CC_FAKE_TOUCH", second)
	res, err = r.RunTask(context.Background(), TaskRequest{
		Subtask: Subtask{ID: "t1", Description: "d", TargetFiles: []string{"second.txt"}, TestCmd: "true"},
		Model:   "m2", Branch: "cc/run/t1", BaseBranch: "main", Dir: dir, Attempt: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Result != "pass" {
		t.Fatalf("second attempt result=%q notes=%q", res.Result, res.Notes)
	}
	if _, err := os.Stat(first); !os.IsNotExist(err) {
		t.Fatal("first attempt's dirty file survived the reset")
	}
	if _, err := os.Stat(second); err != nil {
		t.Fatalf("second attempt file missing: %v", err)
	}
}

func TestModelEnvSelection(t *testing.T) {
	base := []string{"OPENCODE_API_KEY=ambient", "PATH=/bin"}
	cases := []struct {
		name  string
		model string
		env   map[string]string
		want  string
	}{
		{"go key3", "opencode-go/deepseek-v4.1-flash", map[string]string{"OPENCODE_API_KEY_3": "go-key"}, "go-key"},
		{"go no key3 keeps ambient", "opencode-go/glm-5.3", map[string]string{}, "ambient"},
		{"free primary", "opencode/deepseek-v4.1-flash-free", map[string]string{"OPENCODE_API_KEY": "free-key"}, "free-key"},
		{"free fallback", "zai/glm-4.7-flash", map[string]string{"OPENCODE_API_KEY_2": "backup-key"}, "backup-key"},
		{"unknown keeps ambient", "other/model", map[string]string{"OPENCODE_API_KEY_2": "backup-key"}, "ambient"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			getenv := func(k string) string { return tc.env[k] }
			got := modelEnv(tc.model, append([]string{}, base...), getenv)
			if v, _ := envValue(got, "OPENCODE_API_KEY"); v != tc.want {
				t.Fatalf("OPENCODE_API_KEY=%q want=%q", v, tc.want)
			}
			if _, ok := envValue(got, "PATH"); !ok {
				t.Fatal("unrelated env was dropped")
			}
		})
	}
}

func TestChildEnvSetsSinglePWD(t *testing.T) {
	t.Setenv("PWD", "/stale/place")
	dir := t.TempDir()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	rel, err := filepath.Rel(cwd, dir)
	if err != nil {
		t.Fatal(err)
	}

	env := childEnv("other/model", rel)
	var pwds []string
	for _, e := range env {
		if strings.HasPrefix(e, "PWD=") {
			pwds = append(pwds, strings.TrimPrefix(e, "PWD="))
		}
	}
	if len(pwds) != 1 {
		t.Fatalf("PWD entries=%v want exactly one", pwds)
	}
	if pwds[0] != dir {
		t.Fatalf("PWD=%q want absolute %q", pwds[0], dir)
	}
}

func envValue(env []string, key string) (string, bool) {
	prefix := key + "="
	for i := len(env) - 1; i >= 0; i-- {
		if strings.HasPrefix(env[i], prefix) {
			return strings.TrimPrefix(env[i], prefix), true
		}
	}
	return "", false
}

func TestOpenCodeRunnerAttachesContextAndPromptFiles(t *testing.T) {
	dir := newRepo(t)
	bin := fakeOpenCode(t)
	t.Setenv("CC_FAKE_TOUCH", filepath.Join(dir, "touched.txt"))
	argsPath := filepath.Join(t.TempDir(), "args.txt")
	promptCopy := filepath.Join(t.TempDir(), "prompt.txt")
	t.Setenv("CC_FAKE_ARGS", argsPath)
	t.Setenv("CC_FAKE_PROMPT_COPY", promptCopy)

	ctx := filepath.Join(t.TempDir(), "context.txt")
	if err := os.WriteFile(ctx, []byte("compiled context"), 0o644); err != nil {
		t.Fatal(err)
	}

	r := &OpenCodeRunner{Bin: bin, Dir: dir}
	res, err := r.RunTask(context.Background(), TaskRequest{
		Subtask:     Subtask{ID: "t1", Description: "d", TargetFiles: []string{"touched.txt"}},
		Model:       "m",
		Branch:      "cc/run/t1",
		BaseBranch:  "main",
		Dir:         dir,
		ContextFile: ctx,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Result != "pass" {
		t.Fatalf("result=%q notes=%q", res.Result, res.Notes)
	}

	b, err := os.ReadFile(argsPath)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, line := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
		got = append(got, line)
	}
	if len(got) == 0 || got[len(got)-1] != WorkerBriefMessage {
		t.Fatalf("argv must end with the short brief: %v", got)
	}
	attachments := 0
	for i, a := range got {
		if a == "-f" && i+1 < len(got) {
			attachments++
		}
		if strings.Contains(a, "Implement this subtask") {
			t.Fatalf("long prompt leaked into argv: %v", got)
		}
	}
	if attachments != 2 {
		t.Fatalf("attachments=%d want prompt+context: %v", attachments, got)
	}
	foundContext := false
	for _, a := range got {
		if a == ctx {
			foundContext = true
		}
	}
	if !foundContext {
		t.Fatalf("context file missing from argv: %v", got)
	}
	foundDir := false
	for i, a := range got {
		if a == "--dir" && i+1 < len(got) && got[i+1] == dir {
			foundDir = true
		}
	}
	if !foundDir {
		t.Fatalf("--dir %q missing from argv: %v", dir, got)
	}
	pb, err := os.ReadFile(promptCopy)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(pb), "A compiled context file is attached") {
		t.Fatalf("prompt missing context instruction:\n%s", pb)
	}
}

func TestPlannerCallLoggedWithExportCost(t *testing.T) {
	clearOpenCodeEnv(t)
	bin := fakeOpenCode(t)
	t.Setenv("CC_FAKE_LARGE", "1")
	log := filepath.Join(t.TempDir(), "runs.jsonl")

	p := &OpenCodePlanner{
		Bin: bin, Model: "opencode-go/glm-5.3", Dir: t.TempDir(),
		LogPath: log, Agent: "cc", Project: "proj", TaskType: "mgmt", Difficulty: "routine",
	}
	if _, err := p.Plan(context.Background(), "task", ""); err != nil {
		t.Fatal(err)
	}
	rows := readLog(t, log)
	if len(rows) != 1 {
		t.Fatalf("rows=%d want 1", len(rows))
	}
	row := rows[0]
	if row["item"] != "cc-plan" || row["model"] != "opencode-go/glm-5.3" || row["project"] != "proj" {
		t.Fatalf("planner row=%v", row)
	}
	cost, ok := row["cost_usd"].(float64)
	if !ok || math.Abs(cost-0.0123) > 1e-9 {
		t.Fatalf("planner cost=%v want 0.0123", row["cost_usd"])
	}
}

func TestPlannerCallLoggedWithUnknownCostWhenExportFails(t *testing.T) {
	clearOpenCodeEnv(t)
	bin := fakeOpenCode(t)
	t.Setenv("CC_FAKE_LARGE", "1")
	t.Setenv("CC_FAKE_EXPORT_FAIL", "1")
	log := filepath.Join(t.TempDir(), "runs.jsonl")

	p := &OpenCodePlanner{
		Bin: bin, Model: "opencode-go/glm-5.3", Dir: t.TempDir(),
		LogPath: log, Agent: "cc", Project: "proj", TaskType: "mgmt", Difficulty: "routine",
	}
	if _, err := p.Plan(context.Background(), "task", ""); err != nil {
		t.Fatal(err)
	}
	rows := readLog(t, log)
	if len(rows) != 1 {
		t.Fatalf("rows=%d want 1", len(rows))
	}
	if v, present := rows[0]["cost_usd"]; present && v != nil {
		t.Fatalf("unknown cost must be null, not zero: %v", v)
	}
}
