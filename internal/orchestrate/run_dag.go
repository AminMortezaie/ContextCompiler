package orchestrate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/aminmortezaie/contextcompiler/internal/fieldlog"
)

// AuditReceipt is the independent deterministic Auditor's verdict for a slice.
type AuditReceipt struct {
	SliceID    string       `json:"slice_id"`
	RunID      string       `json:"run_id"`
	Worktree   string       `json:"worktree,omitempty"`
	Branch     string       `json:"branch"`
	BaseSHA    string       `json:"base_sha"`
	HeadSHA    string       `json:"head_sha"`
	DiffFiles  []string     `json:"diff_files"`
	Command    string       `json:"command"`
	ExitCode   int          `json:"exit_code"`
	DurationMS int64        `json:"duration_ms"`
	StdoutHash string       `json:"stdout_hash,omitempty"`
	OutputTail string       `json:"output_tail,omitempty"`
	Checks     []AuditCheck `json:"checks"`
	Verdict    string       `json:"verdict"`
	Approved   bool         `json:"approved"`
	Auditor    string       `json:"auditor"`
}

// AuditCheck is one deterministic gate check.
type AuditCheck struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
}

// RunDAGOptions controls DAG worktree execution.
type RunDAGOptions struct {
	Repo             string
	RunID            string
	WorktreesDir     string
	WorkerCmd        string
	FallbackCmd      string
	Timeout          time.Duration
	MaxParallel      int
	Retries          int
	InPlace          bool
	AllowNewTests    bool
	SharedPrefix     string
	sharedPrefixFile string
	Stdout           io.Writer
}

// StageReport records one executed DAG stage.
type StageReport struct {
	Stage      int      `json:"stage"`
	DurationMS int64    `json:"duration_ms"`
	SliceIDs   []string `json:"slices"`
}

// RunReport is persisted to .cc/run-report.json.
type RunReport struct {
	RunID    string         `json:"run_id"`
	Task     string         `json:"task,omitempty"`
	Branch   string         `json:"branch"`
	BaseSHA  string         `json:"base_sha"`
	Status   string         `json:"status"`
	Merged   int            `json:"merged"`
	Vetoed   int            `json:"vetoed"`
	Stages   []StageReport  `json:"stages"`
	Receipts []AuditReceipt `json:"receipts"`
}

type shellResult struct {
	ExitCode int
	Output   []byte
	Duration time.Duration
	TimedOut bool
	Err      error
}

// RunDAG executes a PlanDAG in isolated git worktrees and merges only slices
// that pass the independent deterministic Auditor.
func RunDAG(ctx context.Context, plan *PlanDAG, opts RunDAGOptions) (*RunReport, error) {
	if plan == nil || len(plan.Slices) == 0 {
		return nil, fmt.Errorf("plan has no slices")
	}
	repo := strings.TrimSpace(opts.Repo)
	if repo == "" {
		repo = "."
	}
	repo, err := filepath.Abs(repo)
	if err != nil {
		return nil, err
	}
	if err := requireGitRepo(repo); err != nil {
		return nil, err
	}
	if dirtyWorktree(repo) {
		return nil, fmt.Errorf("refuse to run on a dirty worktree; commit or stash first")
	}
	runID := strings.TrimSpace(opts.RunID)
	if runID == "" {
		runID = fieldlog.MakeRunID("run")
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	maxParallel := opts.MaxParallel
	if maxParallel <= 0 {
		maxParallel = plan.MaxParallel
	}
	if maxParallel <= 0 {
		maxParallel = 4
	}
	if strings.TrimSpace(opts.WorkerCmd) == "" {
		return nil, fmt.Errorf("worker command is required")
	}

	baseSHA := strings.TrimSpace(plan.BaseSHA)
	if !opts.InPlace {
		if baseSHA == "" || !gitCommitExists(repo, baseSHA) {
			baseSHA = gitHead(repo)
		}
	} else {
		baseSHA = gitHead(repo)
	}
	if baseSHA == "" {
		return nil, fmt.Errorf("cannot resolve base commit")
	}

	branch := ""
	if opts.InPlace {
		branch = currentBranch(repo)
		if branch == "" {
			return nil, fmt.Errorf("--in-place requires a checked-out branch")
		}
	} else {
		branch = "cc-run/" + runID
		if out, err := gitCombined(repo, "switch", "-c", branch, baseSHA); err != nil {
			return nil, fmt.Errorf("create integration branch %s: %v: %s", branch, err, strings.TrimSpace(out))
		}
	}

	worktreesRoot := strings.TrimSpace(opts.WorktreesDir)
	if worktreesRoot == "" {
		worktreesRoot = filepath.Join(repo, ".cc", "worktrees")
	} else if !filepath.IsAbs(worktreesRoot) {
		worktreesRoot = filepath.Join(repo, worktreesRoot)
	}
	runDir := filepath.Join(worktreesRoot, runID)
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		return nil, err
	}
	if err := ensureCCIgnore(repo); err != nil {
		return nil, err
	}
	defer cleanupWorktrees(repo, runDir, runID)

	sharedPrefix := opts.SharedPrefix
	if strings.TrimSpace(sharedPrefix) == "" {
		sharedPrefix = plan.SharedPrefix
	}
	if strings.TrimSpace(sharedPrefix) != "" {
		opts.sharedPrefixFile = filepath.Join(runDir, "shared-prefix.txt")
		if err := os.WriteFile(opts.sharedPrefixFile, []byte(sharedPrefix), 0o644); err != nil {
			return nil, err
		}
	}

	report := &RunReport{
		RunID:   runID,
		Task:    plan.Task,
		Branch:  branch,
		BaseSHA: baseSHA,
	}
	out := opts.Stdout
	if out == nil {
		out = io.Discard
	}
	var gitMu sync.Mutex
	merged := map[string]bool{}
	byStage := map[int][]Slice{}
	for _, s := range plan.Slices {
		byStage[s.Stage] = append(byStage[s.Stage], s)
	}
	stages := make([]int, 0, len(byStage))
	for st := range byStage {
		stages = append(stages, st)
	}
	sort.Ints(stages)

	for _, st := range stages {
		stageStart := time.Now()
		stageBase := baseSHA
		if st > 0 {
			if head := gitHead(repo); head != "" {
				stageBase = head
			}
		}
		slices := append([]Slice(nil), byStage[st]...)
		sort.Slice(slices, func(i, j int) bool { return slices[i].ID < slices[j].ID })
		results := make([]sliceExecResult, len(slices))
		sem := make(chan struct{}, maxParallel)
		var wg sync.WaitGroup
		for i, sl := range slices {
			if missing := missingDeps(sl, merged); len(missing) > 0 {
				results[i] = sliceExecResult{receipt: failedReceipt(runID, stageBase, sl, "deps", "unmerged dependencies: "+strings.Join(missing, ", "))}
				continue
			}
			wg.Add(1)
			go func(i int, sl Slice) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				results[i] = executeSlice(ctx, repo, runID, runDir, stageBase, sl, timeout, opts, &gitMu)
			}(i, sl)
		}
		wg.Wait()

		for i, sl := range slices {
			res := &results[i]
			receipt := res.receipt
			if receipt.SliceID == "" {
				receipt = failedReceipt(runID, baseSHA, sl, "worker", "slice produced no receipt")
			}
			if receipt.Approved && res.branch != "" {
				before := gitHead(repo)
				if out, err := gitCombined(repo, "merge", "--no-edit", res.branch); err != nil {
					_ = runGitQuiet(repo, "merge", "--abort")
					_ = runGitQuiet(repo, "reset", "--hard", before)
					receipt.Approved = false
					receipt.Verdict = "veto"
					receipt.Checks = append(receipt.Checks, AuditCheck{
						Name:   "merge",
						OK:     false,
						Detail: "merge conflict: " + strings.TrimSpace(out),
					})
				} else {
					receipt.Checks = append(receipt.Checks, AuditCheck{Name: "merge", OK: true, Detail: "merged into " + branch})
					merged[sl.ID] = true
				}
			}
			if receipt.Approved {
				report.Merged++
				fmt.Fprintf(out, "slice=%s verdict=pass merged=true\n", sl.ID)
			} else {
				if receipt.Verdict == "" {
					receipt.Verdict = "veto"
				}
				report.Vetoed++
				fmt.Fprintf(out, "slice=%s verdict=%s merged=false\n", sl.ID, receipt.Verdict)
			}
			report.Receipts = append(report.Receipts, receipt)
		}
		ids := make([]string, 0, len(slices))
		for _, sl := range slices {
			ids = append(ids, sl.ID)
		}
		report.Stages = append(report.Stages, StageReport{
			Stage:      st,
			DurationMS: time.Since(stageStart).Milliseconds(),
			SliceIDs:   ids,
		})
	}

	if report.Vetoed == 0 {
		report.Status = "pass"
	} else {
		report.Status = "failed"
	}
	reportPath := filepath.Join(repo, ".cc", "run-report.json")
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return report, err
	}
	data = append(data, '\n')
	if err := os.MkdirAll(filepath.Dir(reportPath), 0o755); err != nil {
		return report, err
	}
	if err := os.WriteFile(reportPath, data, 0o644); err != nil {
		return report, err
	}
	return report, nil
}

type sliceExecResult struct {
	receipt AuditReceipt
	branch  string
}

func executeSlice(ctx context.Context, repo, runID, runDir, baseSHA string, sl Slice, timeout time.Duration, opts RunDAGOptions, gitMu *sync.Mutex) sliceExecResult {
	branch := "cc/" + runID + "/" + safeSliceID(sl.ID)
	wtPath := filepath.Join(runDir, safeSliceID(sl.ID))
	briefPath := filepath.Join(runDir, "briefs", safeSliceID(sl.ID)+".json")
	if err := writeBriefFile(briefPath, sl.Brief); err != nil {
		return sliceExecResult{
			receipt: failedReceipt(runID, baseSHA, sl, "brief", err.Error()),
			branch:  branch,
		}
	}

	retries := opts.Retries
	if retries < 1 {
		retries = 1
	}
	attemptCmd := opts.WorkerCmd
	attemptBranch := branch
	escalate := false
	vetoReason := ""
	var lastReceipt AuditReceipt
	for attempt := 0; attempt <= retries; attempt++ {
		addFreshWorktree := attempt == 0
		if attempt > 0 {
			escalate = true
			vetoReason = conciseVetoReason(lastReceipt)
			if attempt == 1 && strings.TrimSpace(opts.FallbackCmd) != "" {
				attemptCmd = opts.FallbackCmd
				attemptBranch = branch + "-fallback"
				removeWorktree(repo, wtPath, gitMu)
				addFreshWorktree = true
			} else if err := resetWorktree(wtPath); err != nil {
				return sliceExecResult{
					receipt: failedReceipt(runID, baseSHA, sl, "worktree", "reset before retry: "+err.Error()),
					branch:  attemptBranch,
				}
			}
		}
		if addFreshWorktree {
			if err := addWorktree(repo, wtPath, attemptBranch, baseSHA, gitMu); err != nil {
				return sliceExecResult{
					receipt: failedReceipt(runID, baseSHA, sl, "worktree", err.Error()),
					branch:  attemptBranch,
				}
			}
		}
		repairAttempted := false
		for {
			workerRes := runShell(ctx, attemptCmd, wtPath, timeout, workerEnv(wtPath, briefPath, sl, opts.sharedPrefixFile, escalate, vetoReason))
			if workerRes.TimedOut || workerRes.ExitCode != 0 {
				detail := fmt.Sprintf("worker exit=%d timeout=%v", workerRes.ExitCode, workerRes.TimedOut)
				if workerRes.Err != nil {
					detail += ": " + workerRes.Err.Error()
				} else if tail := outputTail(workerRes.Output, 400); tail != "" {
					detail += ": " + tail
				}
				receipt := failedReceipt(runID, baseSHA, sl, "worker", detail)
				receipt.Worktree = wtPath
				receipt.Branch = attemptBranch
				receipt.Command = attemptCmd
				receipt.ExitCode = workerRes.ExitCode
				receipt.DurationMS = workerRes.Duration.Milliseconds()
				lastReceipt = receipt
				break
			}
			receipt := auditSlice(ctx, repo, runID, wtPath, attemptBranch, baseSHA, sl, timeout, opts.AllowNewTests)
			receipt.Checks = append([]AuditCheck{{Name: "worker", OK: true, Detail: "worker exited 0"}}, receipt.Checks...)
			if receipt.Approved {
				head, err := commitWorktree(wtPath, "cc: "+sl.ID+" ("+runID+")")
				if err != nil {
					receipt.Approved = false
					receipt.Verdict = "veto"
					receipt.Checks = append(receipt.Checks, AuditCheck{Name: "commit", OK: false, Detail: err.Error()})
				} else {
					receipt.HeadSHA = head
				}
			}
			lastReceipt = receipt
			if receipt.Approved {
				return sliceExecResult{receipt: receipt, branch: attemptBranch}
			}
			if !repairAttempted && sl.Role == "single" && hasReverseDepFailure(receipt) {
				feedback := reverseDepFailureDetail(receipt)
				if strings.TrimSpace(feedback) != "" {
					repairAttempted = true
					repaired := sl
					repaired.Brief.Goal = sl.Brief.Goal + "\n\nAuditor self-repair feedback (direct reverse-importer compile failure):\n" + feedback + "\nFix the compile breakage in the reverse-importing package(s) while preserving the requested slice change, then re-run the relevant tests."
					repaired.Brief.Constraints = append(append([]string(nil), sl.Brief.Constraints...), "self-repair: fix direct reverse-importer compile errors in any repository package")
					if err := writeBriefFile(briefPath, repaired.Brief); err == nil {
						continue
					}
				}
			}
			break
		}
		if lastReceipt.Approved {
			return sliceExecResult{receipt: lastReceipt, branch: attemptBranch}
		}
	}
	if lastReceipt.SliceID != "" {
		return sliceExecResult{receipt: lastReceipt, branch: attemptBranch}
	}
	return sliceExecResult{receipt: failedReceipt(runID, baseSHA, sl, "worker", "all worker attempts failed"), branch: attemptBranch}
}

func resetWorktree(wtPath string) error {
	if _, err := os.Stat(wtPath); err != nil {
		return err
	}
	if out, err := gitCombined(wtPath, "checkout", "--", "."); err != nil {
		return fmt.Errorf("git checkout: %v: %s", err, strings.TrimSpace(out))
	}
	if out, err := gitCombined(wtPath, "clean", "-fd"); err != nil {
		return fmt.Errorf("git clean: %v: %s", err, strings.TrimSpace(out))
	}
	return nil
}

func conciseVetoReason(r AuditReceipt) string {
	for _, c := range r.Checks {
		if c.OK {
			continue
		}
		detail := strings.Join(strings.Fields(c.Detail), " ")
		if detail == "" {
			continue
		}
		const maxLen = 240
		if len(detail) > maxLen {
			detail = detail[:maxLen]
		}
		return detail
	}
	if strings.TrimSpace(r.Verdict) != "" {
		return r.Verdict
	}
	return "auditor veto"
}

func writeBriefFile(path string, brief Brief) error {
	data, err := json.MarshalIndent(brief, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

func failedReceipt(runID, baseSHA string, sl Slice, checkName, detail string) AuditReceipt {
	return AuditReceipt{
		SliceID:    sl.ID,
		RunID:      runID,
		BaseSHA:    baseSHA,
		DiffFiles:  []string{},
		Checks:     []AuditCheck{{Name: checkName, OK: false, Detail: detail}},
		Verdict:    "veto",
		Approved:   false,
		Auditor:    "deterministic",
		ExitCode:   -1,
		DurationMS: 0,
	}
}

func auditSlice(ctx context.Context, repo, runID, wtPath, branch, baseSHA string, sl Slice, timeout time.Duration, allowNewTests bool) AuditReceipt {
	receipt := AuditReceipt{
		SliceID:   sl.ID,
		RunID:     runID,
		Worktree:  wtPath,
		Branch:    branch,
		BaseSHA:   baseSHA,
		HeadSHA:   gitHead(wtPath),
		Auditor:   "deterministic",
		Verdict:   "pass",
		Approved:  true,
		Checks:    []AuditCheck{},
		DiffFiles: []string{},
	}
	changed, err := changedFiles(wtPath, baseSHA)
	if err != nil {
		receipt.Checks = append(receipt.Checks, AuditCheck{Name: "scope", OK: false, Detail: "diff failed: " + err.Error()})
		receipt.Approved = false
		receipt.Verdict = "veto"
	} else {
		receipt.DiffFiles = changed
		if sl.Role == "single" {
			detail := fmt.Sprintf("%d changed file(s) allowed in single-slice mode", len(changed))
			receipt.Checks = append(receipt.Checks, AuditCheck{Name: "scope", OK: true, Detail: detail})
		} else {
			violations := scopeViolations(sl.Files, changed, allowNewTests)
			detail := fmt.Sprintf("%d changed file(s) within assigned scope", len(changed))
			if len(violations) > 0 {
				detail = "out-of-scope: " + strings.Join(violations, ", ")
			}
			ok := len(violations) == 0
			receipt.Checks = append(receipt.Checks, AuditCheck{Name: "scope", OK: ok, Detail: detail})
			if !ok {
				receipt.Approved = false
				receipt.Verdict = "veto"
			}
		}
	}

	testCmd := resolveAuditTestCmd(wtPath, changed, sl.Brief.TestCmd)
	if testCmd == "" {
		receipt.Checks = append(receipt.Checks, AuditCheck{Name: "tests", OK: true, Detail: "no test_cmd configured"})
		return receipt
	}
	receipt.Command = testCmd
	res := runShell(ctx, testCmd, wtPath, timeout, nil)
	receipt.ExitCode = res.ExitCode
	receipt.DurationMS = res.Duration.Milliseconds()
	if len(res.Output) > 0 {
		sum := sha256.Sum256(res.Output)
		receipt.StdoutHash = hex.EncodeToString(sum[:])
		receipt.OutputTail = outputTail(res.Output, 2000)
	}
	ok := res.ExitCode == 0 && !res.TimedOut && res.Err == nil
	detail := fmt.Sprintf("exit=%d duration_ms=%d", res.ExitCode, res.Duration.Milliseconds())
	if res.TimedOut {
		detail += " timed_out=true"
	}
	if res.Err != nil {
		detail += ": " + res.Err.Error()
	} else if tail := outputTail(res.Output, 200); tail != "" && !ok {
		detail += ": " + tail
	}
	receipt.Checks = append(receipt.Checks, AuditCheck{Name: "tests", OK: ok, Detail: detail})
	if !ok {
		receipt.Approved = false
		receipt.Verdict = "veto"
	}
	if revArgs := goDirectReverseImporters(wtPath, changed); len(revArgs) > 0 {
		revCmd := "go test -run=^$ " + strings.Join(revArgs, " ")
		if receipt.Command == "" {
			receipt.Command = revCmd
		} else {
			receipt.Command = receipt.Command + " && " + revCmd
		}
		revRes := runShell(ctx, revCmd, wtPath, timeout, nil)
		receipt.DurationMS += revRes.Duration.Milliseconds()
		revOK := revRes.ExitCode == 0 && !revRes.TimedOut && revRes.Err == nil
		revDetail := fmt.Sprintf("%s exit=%d duration_ms=%d", revCmd, revRes.ExitCode, revRes.Duration.Milliseconds())
		if revRes.TimedOut {
			revDetail += " timed_out=true"
		}
		if revRes.Err != nil {
			revDetail += ": " + revRes.Err.Error()
		} else if tail := outputTail(revRes.Output, 800); tail != "" {
			revDetail += ": " + tail
		}
		receipt.Checks = append(receipt.Checks, AuditCheck{Name: "revdeps", OK: revOK, Detail: revDetail})
		if !revOK {
			receipt.Approved = false
			receipt.Verdict = "veto"
			if revRes.ExitCode != 0 {
				receipt.ExitCode = revRes.ExitCode
			}
			if len(revRes.Output) > 0 {
				sum := sha256.Sum256(revRes.Output)
				receipt.StdoutHash = hex.EncodeToString(sum[:])
				receipt.OutputTail = outputTail(revRes.Output, 2000)
			}
		}
	}
	return receipt
}

func resolveAuditTestCmd(wtPath string, changed []string, sliceCmd string) string {
	sliceCmd = strings.TrimSpace(sliceCmd)
	if _, err := os.Stat(filepath.Join(wtPath, "go.mod")); err == nil {
		if cmd := goTestCmdForChangedFiles(changed); cmd != "" {
			return cmd
		}
		if sliceCmd != "" && !strings.Contains(sliceCmd, "...") {
			return sliceCmd
		}
		return ""
	}
	return sliceCmd
}

func goTestCmdForChangedFiles(changed []string) string {
	dirs := map[string]bool{}
	for _, f := range changed {
		if !strings.HasSuffix(f, ".go") {
			continue
		}
		d := dirOf(f)
		if d == "" {
			d = "."
		}
		dirs[d] = true
	}
	if len(dirs) == 0 {
		return ""
	}
	paths := make([]string, 0, len(dirs))
	for d := range dirs {
		if d == "." {
			paths = append(paths, ".")
		} else {
			paths = append(paths, "./"+d)
		}
	}
	sort.Strings(paths)
	return "go test -count=1 " + strings.Join(paths, " ")
}

const maxReverseDeps = 10

func hasReverseDepFailure(receipt AuditReceipt) bool {
	for _, c := range receipt.Checks {
		if c.Name == "revdeps" && !c.OK {
			return true
		}
	}
	return false
}

func reverseDepFailureDetail(receipt AuditReceipt) string {
	if receipt.OutputTail != "" {
		return receipt.OutputTail
	}
	for _, c := range receipt.Checks {
		if c.Name == "revdeps" && !c.OK {
			return c.Detail
		}
	}
	return ""
}

func readGoModulePath(wtPath string) string {
	data, err := os.ReadFile(filepath.Join(wtPath, "go.mod"))
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) >= 2 && fields[0] == "module" {
			return strings.Trim(fields[1], `"'`)
		}
	}
	return ""
}

// goDirectReverseImporters returns relative package arguments for direct
// importers of the packages touched by changed Go files, capped for speed.
func goDirectReverseImporters(wtPath string, changed []string) []string {
	if _, err := os.Stat(filepath.Join(wtPath, "go.mod")); err != nil {
		return nil
	}
	modulePath := readGoModulePath(wtPath)
	if modulePath == "" {
		return nil
	}
	modified := map[string]bool{}
	for _, f := range changed {
		if !strings.HasSuffix(f, ".go") {
			continue
		}
		d := dirOf(f)
		imp := modulePath
		if d != "." && d != "" {
			imp = modulePath + "/" + strings.TrimPrefix(d, "./")
		}
		modified[imp] = true
	}
	if len(modified) == 0 {
		return nil
	}
	cmd := exec.Command("go", "list", "-e", "-f", `{{.ImportPath}}	{{join .Imports " "}}	{{join .TestImports " "}}	{{join .XTestImports " "}}`, "./...")
	cmd.Dir = wtPath
	out, err := cmd.Output()
	if err != nil && len(out) == 0 {
		return nil
	}
	seen := map[string]bool{}
	var rev []string
	for _, line := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		fields := strings.Split(line, "\t")
		imp := strings.TrimSpace(fields[0])
		if imp == "" || modified[imp] || seen[imp] {
			continue
		}
		hit := false
		for _, field := range fields[1:] {
			for _, dep := range strings.Fields(field) {
				if modified[dep] {
					hit = true
					break
				}
			}
			if hit {
				break
			}
		}
		if hit {
			seen[imp] = true
			rev = append(rev, imp)
		}
	}
	sort.Strings(rev)
	if len(rev) > maxReverseDeps {
		rev = rev[:maxReverseDeps]
	}
	args := make([]string, 0, len(rev))
	for _, imp := range rev {
		switch {
		case imp == modulePath:
			args = append(args, ".")
		case strings.HasPrefix(imp, modulePath+"/"):
			args = append(args, "./"+strings.TrimPrefix(imp, modulePath+"/"))
		default:
			args = append(args, imp)
		}
	}
	return args
}

func scopeViolations(assignedFiles, changed []string, allowNewTests bool) []string {
	assigned := map[string]bool{}
	assignedDirs := map[string]bool{}
	for _, f := range assignedFiles {
		p := cleanRepoPath(f)
		if p == "" {
			continue
		}
		assigned[p] = true
		assignedDirs[dirOf(p)] = true
	}
	var out []string
	for _, f := range changed {
		if assigned[f] {
			continue
		}
		if allowNewTests && strings.HasSuffix(f, "_test.go") && assignedDirs[dirOf(f)] {
			continue
		}
		out = append(out, f)
	}
	sort.Strings(out)
	return out
}

func changedFiles(wtPath, baseSHA string) ([]string, error) {
	seen := map[string]bool{}
	add := func(raw []byte) {
		for _, p := range strings.Split(string(raw), "\x00") {
			p = cleanRepoPath(p)
			if p != "" {
				seen[p] = true
			}
		}
	}
	diff, err := gitBytes(wtPath, "diff", "--name-only", "-z", baseSHA)
	if err != nil {
		return nil, err
	}
	add(diff)
	others, err := gitBytes(wtPath, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, err
	}
	add(others)
	out := make([]string, 0, len(seen))
	for f := range seen {
		out = append(out, f)
	}
	sort.Strings(out)
	return out, nil
}

func commitWorktree(wtPath, message string) (string, error) {
	if out, err := gitCombined(wtPath, "add", "-A"); err != nil {
		return "", fmt.Errorf("git add: %v: %s", err, strings.TrimSpace(out))
	}
	out, err := gitCombined(wtPath, "-c", "user.name=cc", "-c", "user.email=cc@localhost", "commit", "-m", message)
	if err != nil {
		msg := string(out)
		if strings.Contains(msg, "nothing to commit") || strings.Contains(msg, "no changes added") {
			return gitHead(wtPath), nil
		}
		return "", fmt.Errorf("git commit: %v: %s", err, strings.TrimSpace(msg))
	}
	return gitHead(wtPath), nil
}

func missingDeps(sl Slice, merged map[string]bool) []string {
	var missing []string
	for _, d := range sl.Deps {
		if !merged[d] {
			missing = append(missing, d)
		}
	}
	sort.Strings(missing)
	return missing
}

func workerEnv(wtPath, briefPath string, sl Slice, sharedPrefixFile string, escalate bool, vetoReason string) []string {
	env := os.Environ()
	env = unsetEnv(env, "CC_ESCALATE")
	env = unsetEnv(env, "CC_VETO_REASON")
	env = setEnv(env, "CC_SLICE_ID", sl.ID)
	env = setEnv(env, "CC_SLICE_BRIEF", briefPath)
	env = setEnv(env, "CC_WORKTREE", wtPath)
	env = setEnv(env, "CC_SLICE_FILES", strings.Join(sl.Files, ","))
	if sharedPrefixFile != "" {
		env = setEnv(env, "CC_SHARED_PREFIX_FILE", sharedPrefixFile)
	}
	if escalate {
		env = setEnv(env, "CC_ESCALATE", "1")
		env = setEnv(env, "CC_VETO_REASON", vetoReason)
	}
	return env
}

func unsetEnv(base []string, key string) []string {
	out := base[:0:0]
	prefix := key + "="
	for _, e := range base {
		if !strings.HasPrefix(e, prefix) {
			out = append(out, e)
		}
	}
	return out
}

func runShell(ctx context.Context, command, dir string, timeout time.Duration, env []string) shellResult {
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "sh", "-c", command)
	cmd.Dir = dir
	if env != nil {
		cmd.Env = env
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 2 * time.Second
	start := time.Now()
	out, err := cmd.CombinedOutput()
	res := shellResult{Output: out, Duration: time.Since(start)}
	if runCtx.Err() == context.DeadlineExceeded {
		res.TimedOut = true
	}
	if err == nil {
		res.ExitCode = 0
		return res
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		res.ExitCode = exitErr.ExitCode()
		if res.ExitCode == 0 {
			res.ExitCode = -1
		}
	} else {
		res.ExitCode = -1
		res.Err = err
	}
	return res
}

func addWorktree(repo, path, branch, base string, gitMu *sync.Mutex) error {
	gitMu.Lock()
	defer gitMu.Unlock()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	removeWorktreeLocked(repo, path)
	out, err := gitCombined(repo, "worktree", "add", "-b", branch, path, base)
	if err != nil {
		return fmt.Errorf("git worktree add: %v: %s", err, strings.TrimSpace(out))
	}
	return nil
}

func removeWorktree(repo, path string, gitMu *sync.Mutex) {
	gitMu.Lock()
	defer gitMu.Unlock()
	removeWorktreeLocked(repo, path)
}

func removeWorktreeLocked(repo, path string) {
	if _, err := os.Stat(path); err == nil {
		_ = runGitQuiet(repo, "worktree", "remove", "--force", path)
	}
	_ = os.RemoveAll(path)
	_ = runGitQuiet(repo, "worktree", "prune")
}

func cleanupWorktrees(repo, runDir, runID string) {
	out, _ := gitBytes(repo, "worktree", "list", "--porcelain")
	for _, line := range strings.Split(string(out), "\n") {
		if !strings.HasPrefix(line, "worktree ") {
			continue
		}
		p := strings.TrimSpace(strings.TrimPrefix(line, "worktree "))
		if pathWithin(runDir, p) {
			_ = runGitQuiet(repo, "worktree", "remove", "--force", p)
		}
	}
	_ = runGitQuiet(repo, "worktree", "prune")
	_ = os.RemoveAll(runDir)
	refs, _ := gitBytes(repo, "for-each-ref", "--format=%(refname)", "refs/heads/cc/"+runID+"/")
	for _, ref := range strings.Split(strings.TrimSpace(string(refs)), "\n") {
		if ref = strings.TrimSpace(ref); ref != "" {
			_ = runGitQuiet(repo, "branch", "-D", strings.TrimPrefix(ref, "refs/heads/"))
		}
	}
}

func ensureCCIgnore(repo string) error {
	ccDir := filepath.Join(repo, ".cc")
	if err := os.MkdirAll(ccDir, 0o755); err != nil {
		return err
	}
	ignore := filepath.Join(ccDir, ".gitignore")
	if _, err := os.Stat(ignore); err == nil {
		return nil
	}
	return os.WriteFile(ignore, []byte("*\n"), 0o644)
}

func pathWithin(root, path string) bool {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func requireGitRepo(dir string) error {
	if err := runGitQuiet(dir, "rev-parse", "--is-inside-work-tree"); err != nil {
		return fmt.Errorf("%s is not a git repository", dir)
	}
	return nil
}

func gitCommitExists(dir, rev string) bool {
	return runGitQuiet(dir, "rev-parse", "--verify", "--quiet", rev+"^{commit}") == nil
}

func currentBranch(dir string) string {
	out, err := exec.Command("git", "-C", dir, "symbolic-ref", "--quiet", "--short", "HEAD").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func gitHead(dir string) string {
	out, err := exec.Command("git", "-C", dir, "rev-parse", "HEAD").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func gitBytes(dir string, args ...string) ([]byte, error) {
	cmdArgs := append([]string{"-C", dir}, args...)
	return exec.Command("git", cmdArgs...).Output()
}

func gitCombined(dir string, args ...string) (string, error) {
	cmdArgs := append([]string{"-C", dir}, args...)
	out, err := exec.Command("git", cmdArgs...).CombinedOutput()
	return string(out), err
}

func runGitQuiet(dir string, args ...string) error {
	cmdArgs := append([]string{"-C", dir}, args...)
	cmd := exec.Command("git", cmdArgs...)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	return cmd.Run()
}

func safeSliceID(id string) string {
	id = strings.TrimSpace(id)
	id = strings.ReplaceAll(id, "/", "_")
	id = strings.ReplaceAll(id, "\\", "_")
	if id == "" || id == "." || id == ".." {
		return "slice"
	}
	return id
}

// CommandRunDAG implements the PlanDAG executor form of `cc run`.
func CommandRunDAG(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("cc run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	planPath := fs.String("plan", "", "PlanDAG JSON (default <repo>/.cc/plan.json)")
	task := fs.String("task", "", "task text; generates .cc/plan.json with cc plan before running")
	repo := fs.String("repo", ".", "repository root")
	dirAlias := fs.String("dir", "", "alias for --repo")
	workerCmd := fs.String("worker-cmd", "", "worker shell command run per slice")
	fallbackCmd := fs.String("fallback-cmd", "", "fallback shell command after timeout or Auditor veto")
	timeout := fs.Duration("timeout", 5*time.Minute, "per-slice worker/auditor timeout")
	maxParallel := fs.Int("max-parallel", 0, "maximum concurrent slices per stage")
	jobs := fs.Int("jobs", 0, "alias for --max-parallel")
	retries := fs.Int("retries", 1, "auditor-veto retries per slice (minimum 1)")
	worktrees := fs.String("worktrees", ".cc/worktrees", "worktree root (relative to repo)")
	inPlace := fs.Bool("in-place", false, "merge into the current branch instead of cc-run/<run-id>")
	allowNewTests := fs.Bool("allow-new-tests", false, "permit *_test.go additions in an assigned package")
	if err := fs.Parse(reorderRunArgs(args)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	repoPath := strings.TrimSpace(*repo)
	if strings.TrimSpace(*dirAlias) != "" {
		repoPath = *dirAlias
	}
	absRepo, err := filepath.Abs(repoPath)
	if err != nil {
		fmt.Fprintf(stderr, "cc run: %v\n", err)
		return 1
	}
	taskText := strings.TrimSpace(*task)
	if taskText == "" {
		taskText = strings.TrimSpace(strings.Join(fs.Args(), " "))
	}
	if strings.TrimSpace(*workerCmd) == "" {
		fmt.Fprintln(stderr, "cc run: --worker-cmd is required")
		return 2
	}
	if *jobs > 0 {
		*maxParallel = *jobs
	}
	if *retries < 1 {
		*retries = 1
	}
	pPath := strings.TrimSpace(*planPath)
	if taskText != "" && pPath == "" {
		pPath = filepath.Join(absRepo, ".cc", "plan.json")
		planArgs := []string{"--task", taskText, "--dir", absRepo, "--out", pPath}
		if *maxParallel > 0 {
			planArgs = append(planArgs, "--max-parallel", fmt.Sprintf("%d", *maxParallel))
		}
		if code := CommandPlanGraph(planArgs, stdout, stderr); code != 0 {
			return code
		}
	}
	if pPath == "" {
		pPath = filepath.Join(absRepo, ".cc", "plan.json")
	}
	data, err := os.ReadFile(pPath)
	if err != nil {
		fmt.Fprintf(stderr, "cc run: read plan: %v\n", err)
		return 1
	}
	var plan PlanDAG
	if err := json.Unmarshal(data, &plan); err != nil {
		fmt.Fprintf(stderr, "cc run: parse plan: %v\n", err)
		return 1
	}
	if len(plan.Slices) == 0 {
		fmt.Fprintln(stderr, "cc run: plan has no slices")
		return 1
	}
	report, err := RunDAG(context.Background(), &plan, RunDAGOptions{
		Repo:          absRepo,
		WorktreesDir:  *worktrees,
		WorkerCmd:     *workerCmd,
		FallbackCmd:   *fallbackCmd,
		Timeout:       *timeout,
		MaxParallel:   *maxParallel,
		Retries:       *retries,
		InPlace:       *inPlace,
		AllowNewTests: *allowNewTests,
		SharedPrefix:  plan.SharedPrefix,
		Stdout:        stdout,
	})
	if err != nil {
		fmt.Fprintf(stderr, "cc run: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "cc run: run_id=%s branch=%s merged=%d vetoed=%d status=%s report=%s\n",
		report.RunID, report.Branch, report.Merged, report.Vetoed, report.Status,
		filepath.Join(absRepo, ".cc", "run-report.json"))
	if report.Status != "pass" {
		return 1
	}
	return 0
}

func isDAGRun(args []string) bool {
	newFlags := map[string]bool{
		"task": true, "repo": true, "jobs": true, "max-parallel": true,
		"retries": true, "worktrees": true, "worker-cmd": true, "fallback-cmd": true,
		"in-place": true, "allow-new-tests": true,
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		if !strings.HasPrefix(a, "-") {
			continue
		}
		name := strings.TrimLeft(a, "-")
		if j := strings.IndexByte(name, '='); j >= 0 {
			name = name[:j]
		}
		if newFlags[name] {
			return true
		}
		if name == "plan" {
			path := ""
			if j := strings.IndexByte(a, '='); j >= 0 {
				path = a[j+1:]
			} else if i+1 < len(args) {
				path = args[i+1]
				i++
			}
			if path != "" && planFileIsDAG(path) {
				return true
			}
		}
	}
	return false
}

func planFileIsDAG(path string) bool {
	b, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var probe struct {
		Slices   []json.RawMessage `json:"slices"`
		Subtasks []json.RawMessage `json:"subtasks"`
	}
	if err := json.Unmarshal(b, &probe); err != nil {
		return false
	}
	return len(probe.Slices) > 0 && len(probe.Subtasks) == 0
}

func reorderRunArgs(args []string) []string {
	valueFlags := map[string]bool{
		"-plan": true, "--plan": true, "-task": true, "--task": true,
		"-repo": true, "--repo": true, "-dir": true, "--dir": true,
		"-worker-cmd": true, "--worker-cmd": true,
		"-fallback-cmd": true, "--fallback-cmd": true,
		"-timeout": true, "--timeout": true,
		"-max-parallel": true, "--max-parallel": true,
		"-jobs": true, "--jobs": true,
		"-retries": true, "--retries": true,
		"-worktrees": true, "--worktrees": true,
	}
	flags := make([]string, 0, len(args))
	positional := make([]string, 0)
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			flags = append(flags, a)
			name := a
			if j := strings.IndexByte(name, '='); j >= 0 {
				name = name[:j]
			} else if valueFlags[name] && i+1 < len(args) {
				flags = append(flags, args[i+1])
				i++
			}
			continue
		}
		positional = append(positional, a)
	}
	return append(flags, positional...)
}
