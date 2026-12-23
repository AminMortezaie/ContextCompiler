package ecloop

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// ToolEvent is the normalized tool call or result observed by the extension.
type ToolEvent struct {
	Tool    string         `json:"tool"`
	Input   map[string]any `json:"input,omitempty"`
	Output  string         `json:"output,omitempty"`
	IsError bool           `json:"is_error,omitempty"`
}

// GateDecision is the deterministic answer to a source-changing tool_call.
type GateDecision struct {
	Hold     bool             `json:"hold"`
	SoftPass bool             `json:"soft_pass,omitempty"`
	Reason   string           `json:"reason,omitempty"`
	Missing  []ConditionState `json:"missing,omitempty"`
	Tool     string           `json:"tool,omitempty"`
	Targets  []string         `json:"targets,omitempty"`
	State    State            `json:"state"`
}

// SettleDecision is the deterministic answer at agent_before_settle.
type SettleDecision struct {
	Continue   bool             `json:"continue"`
	Reason     string           `json:"reason,omitempty"`
	PatchEmpty bool             `json:"patch_empty"`
	Missing    []ConditionState `json:"missing,omitempty"`
	State      State            `json:"state"`
}

// SettleOptions controls Settle. PatchEmpty is an optional test/CLI override.
type SettleOptions struct {
	Repo       string
	StateDir   string
	PatchEmpty *bool
}

func resolveRepoState(repo, stateDir string) (string, string, error) {
	if strings.TrimSpace(repo) == "" {
		repo = "."
	}
	repoAbs, err := filepath.Abs(repo)
	if err != nil {
		return "", "", err
	}
	if stateDir == "" {
		stateDir = DefaultStateDir(repoAbs)
	}
	if err := ensureStateDir(stateDir); err != nil {
		return "", "", err
	}
	return repoAbs, stateDir, nil
}

func stateLockPath(stateDir string) string { return filepath.Join(stateDir, "state.lock") }

func withStateLock(stateDir string, fn func() error) error {
	lock := stateLockPath(stateDir)
	deadline := time.Now().Add(15 * time.Second)
	for {
		f, err := os.OpenFile(lock, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_ = f.Close()
			defer func() { _ = os.Remove(lock) }()
			return fn()
		}
		if !errors.Is(err, os.ErrExist) {
			return err
		}
		if fi, statErr := os.Stat(lock); statErr == nil && time.Since(fi.ModTime()) > 60*time.Second {
			_ = os.Remove(lock)
			continue
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for ecloop state lock")
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func loadTask(repo, stateDir string) (string, string, Contract, State, error) {
	repoAbs, stateAbs, err := resolveRepoState(repo, stateDir)
	if err != nil {
		return "", "", Contract{}, State{}, err
	}
	c, err := LoadContract(stateAbs)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", "", Contract{}, State{}, fmt.Errorf("no ecloop contract in %s (run cc ecloop compile first)", stateAbs)
		}
		return "", "", Contract{}, State{}, err
	}
	s, err := loadOrInitState(stateAbs, c)
	if err != nil {
		return "", "", Contract{}, State{}, err
	}
	return repoAbs, stateAbs, c, s, nil
}

func stringInput(input map[string]any, keys ...string) string {
	for _, k := range keys {
		v, ok := input[k]
		if !ok || v == nil {
			continue
		}
		switch t := v.(type) {
		case string:
			if strings.TrimSpace(t) != "" {
				return t
			}
		default:
			s := fmt.Sprint(t)
			if strings.TrimSpace(s) != "" {
				return s
			}
		}
	}
	return ""
}

var (
	shellWordRE    = regexp.MustCompile(`[^\s;&|()]+`)
	redirectRE     = regexp.MustCompile(`(?:^|[ \t;&|()])(?:[0-9]?>>?\|?)[ \t]*([^\s;&|()]+)`)
	mutatingVerbRE = regexp.MustCompile(`(?i)(?:^|[;&|]\s*|\b(?:sudo|env|time|xargs)\s+)(?:sed|gsed|perl|tee|rm|mv|cp|touch|truncate|install|dd|patch|apply_patch|gofmt|goimports|black|isort|ruff|prettier|eslint|cargo)(?:\s|$)`)
	mutatingRE     = regexp.MustCompile(`(?i)\b(?:sed|gsed)\b[^;&|]*\s(?:-i|--in-place)\b|\bperl\b[^;&|]*\s-i\b|\b(?:tee|rm|mv|cp|touch|truncate|install|dd|patch|apply_patch)\b|\bgit\s+(?:apply|checkout|restore|mv|rm)\b|\b(?:gofmt|goimports)\b[^;&|]*\s-w\b|\b(?:black|isort)\b|\bruff\s+(?:format|check[^;&|]*--fix)\b|\bprettier\b[^;&|]*--write\b|\beslint\b[^;&|]*--fix\b|\bcargo\s+fmt\b|\*\*\*\s+(?:Update|Add|Delete)\s+File:`)
	applyPatchRE   = regexp.MustCompile(`(?i)(?:^|[;&|]\s*)(?:git\s+apply|patch|apply_patch)\b`)
	testCommandRE  = regexp.MustCompile(`(?i)(?:^|[;&|]\s*)(?:go\s+test|go\s+run|cargo\s+test|pytest|python3?\s+-m\s+pytest|npm\s+(?:run\s+)?test|yarn\s+test|pnpm\s+test|make\s+(?:test|check)|gradle\s+test|mvn\s+test|dotnet\s+test|bundle\s+exec\s+rspec|rspec|jest|vitest|phpunit)\b`)
	readCommandRE  = regexp.MustCompile(`(?i)(?:^|[;&|]\s*)(?:cat|head|tail|sed|grep|rg|ripgrep|less|more|nl|wc|awk|diff|git\s+(?:diff|show|log|blame))\b`)
)

func cleanShellToken(tok string) string {
	tok = strings.TrimSpace(tok)
	tok = strings.Trim(tok, "\"'():,[]{}")
	tok = strings.TrimPrefix(tok, "(")
	tok = strings.TrimSuffix(tok, ")")
	tok = strings.TrimSuffix(tok, ";")
	return tok
}

func sourceRel(repo, tok string) string {
	tok = cleanShellToken(tok)
	if tok == "" || strings.HasPrefix(tok, "-") || strings.HasPrefix(tok, "&") || strings.HasPrefix(tok, "$") {
		return ""
	}
	rel := cleanRel(repo, tok)
	if rel == "" || !IsSourcePath(rel) {
		return ""
	}
	return rel
}

func dirHasSource(repo, rel string) bool {
	if rel == "" {
		return false
	}
	abs := filepath.Join(repo, filepath.FromSlash(rel))
	fi, err := os.Stat(abs)
	if err != nil || !fi.IsDir() {
		return false
	}
	found := false
	_ = filepath.WalkDir(abs, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.IsDir() {
			if path != abs && skippedDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		r, err := filepath.Rel(repo, path)
		if err == nil && IsSourcePath(filepath.ToSlash(r)) {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

func tokenIsSourceTarget(repo, tok string) string {
	if rel := sourceRel(repo, tok); rel != "" {
		return rel
	}
	cleaned := cleanShellToken(tok)
	if cleaned == "" {
		return ""
	}
	rel := cleanRel(repo, cleaned)
	if rel != "" && rel != "." && dirHasSource(repo, rel) {
		return rel
	}
	return ""
}

func bashChangesSource(command, repo string) (bool, []string) {
	cmd := strings.TrimSpace(command)
	if cmd == "" {
		return false, nil
	}
	var targets []string
	seen := map[string]bool{}
	add := func(rel string) {
		if rel != "" && !seen[rel] {
			seen[rel] = true
			targets = append(targets, rel)
		}
	}
	for _, m := range redirectRE.FindAllStringSubmatch(cmd, -1) {
		if len(m) < 2 {
			continue
		}
		if rel := sourceRel(repo, m[1]); rel != "" {
			add(rel)
		}
	}
	if len(targets) > 0 {
		sort.Strings(targets)
		return true, targets
	}
	if applyPatchRE.MatchString(cmd) {
		return true, nil
	}
	if !mutatingRE.MatchString(cmd) {
		return false, nil
	}
	for _, tok := range shellWordRE.FindAllString(cmd, -1) {
		if rel := tokenIsSourceTarget(repo, tok); rel != "" {
			add(rel)
		}
	}
	if len(targets) == 0 {
		// A mutating command with no identifiable target (for example a patch)
		// is still treated as source-changing; harmless commands are filtered
		// by mutatingRE above.
		if mutatingVerbRE.MatchString(cmd) {
			return true, nil
		}
		return false, nil
	}
	sort.Strings(targets)
	return true, targets
}

// SourceChanging reports whether a tool call would change production source.
func SourceChanging(tool string, input map[string]any, repo string) (bool, []string) {
	switch strings.ToLower(strings.TrimSpace(tool)) {
	case "edit", "write", "multi_edit":
		rel := cleanRel(repo, stringInput(input, "path", "file_path", "file"))
		if rel != "" && IsSourcePath(rel) {
			return true, []string{rel}
		}
	case "bash", "shell", "powershell":
		return bashChangesSource(stringInput(input, "command", "cmd"), repo)
	}
	return false, nil
}

func missingBlocking(s State) []ConditionState {
	var out []ConditionState
	for _, c := range s.Conditions {
		if c.Blocking && !c.Satisfied {
			out = append(out, c)
		}
	}
	return out
}

func describeMissing(missing []ConditionState) string {
	parts := make([]string, 0, len(missing))
	for _, c := range missing {
		if c.Description != "" {
			parts = append(parts, fmt.Sprintf("%s (%s)", c.ID, c.Description))
		} else {
			parts = append(parts, c.ID)
		}
	}
	return strings.Join(parts, "; ")
}

func appendUnique(list []string, value string) []string {
	if value == "" {
		return list
	}
	for _, v := range list {
		if v == value {
			return list
		}
	}
	list = append(list, value)
	sort.Strings(list)
	return list
}

// Gate checks a tool_call and records hold attempts. It mutates state only.
func Gate(repo, stateDir string, ev ToolEvent) (GateDecision, error) {
	var decision GateDecision
	err := func() error {
		repoAbs, stateAbs, err := resolveRepoState(repo, stateDir)
		if err != nil {
			return err
		}
		if err := ensureStateDir(stateAbs); err != nil {
			return err
		}
		return withStateLock(stateAbs, func() error {
			_, _, _, s, err := loadTask(repoAbs, stateAbs)
			if err != nil {
				return err
			}
			decision.Tool = ev.Tool
			changed, targets := SourceChanging(ev.Tool, ev.Input, repoAbs)
			if !changed {
				decision.State = s
				return nil
			}
			decision.Targets = targets
			s.SourceEditAttempts++
			missing := missingBlocking(s)
			if len(missing) == 0 {
				decision.State = s
				return SaveState(stateAbs, s)
			}
			if s.TotalHolds >= DefaultHoldBudget {
				s.SoftPasses++
				decision.SoftPass = true
				decision.Reason = "hold budget exhausted; allowing source change with unmet evidence: " + describeMissing(missing)
				decision.Missing = missing
				decision.State = s
				return SaveState(stateAbs, s)
			}
			for _, c := range missing {
				s.HoldCounts[c.ID]++
			}
			s.TotalHolds++
			decision.Hold = true
			decision.Missing = missing
			decision.Reason = "hold: required evidence is missing before changing source: " + describeMissing(missing)
			decision.State = s
			return SaveState(stateAbs, s)
		})
	}()
	return decision, err
}

func markCondition(s *State, kind, target, evidence string) {
	for i := range s.Conditions {
		c := &s.Conditions[i]
		if c.Satisfied || c.Kind != kind || !targetMatches(c.Kind, c.Target, target) {
			continue
		}
		c.Satisfied = true
		c.Evidence = evidence
	}
}

func targetMatches(kind, want, got string) bool {
	want = strings.ToLower(strings.TrimSpace(want))
	got = strings.ToLower(strings.TrimSpace(got))
	if want == "" || got == "" {
		return false
	}
	if want == got {
		return true
	}
	switch kind {
	case "inspect_symbol":
		return symbolBase(want) == symbolBase(got)
	case "inspect_file":
		return cleanRelForCompare(want) == cleanRelForCompare(got)
	case "inspect_package":
		if want == "." || got == "." {
			return true
		}
		return want == got || strings.HasPrefix(want, got+"/") || strings.HasPrefix(got, want+"/")
	}
	return false
}

func cleanRelForCompare(s string) string {
	s = filepath.ToSlash(strings.TrimSpace(s))
	s = strings.TrimPrefix(s, "./")
	s = strings.TrimPrefix(s, "/")
	return strings.TrimSuffix(s, "/")
}

func satisfyFile(s *State, rel, evidence string) {
	if rel == "" {
		return
	}
	s.InspectedFiles = appendUnique(s.InspectedFiles, rel)
	markCondition(s, "inspect_file", rel, evidence)
	for _, c := range s.Conditions {
		if c.Kind != "inspect_package" {
			continue
		}
		pkg := cleanRelForCompare(c.Target)
		if pkg == "." || rel == pkg || strings.HasPrefix(rel, pkg+"/") {
			markCondition(s, "inspect_package", c.Target, evidence)
		}
	}
}

func satisfyPackage(s *State, pkg, evidence string) {
	if pkg == "" {
		return
	}
	markCondition(s, "inspect_package", pkg, evidence)
}

func satisfySymbols(s *State, text, evidence string) {
	if strings.TrimSpace(text) == "" {
		return
	}
	for _, c := range s.Conditions {
		if c.Kind != "inspect_symbol" || c.Satisfied {
			continue
		}
		base := symbolBase(c.Target)
		if IdentInText(text, base) || IdentInText(text, c.Target) {
			markCondition(s, "inspect_symbol", c.Target, evidence)
		}
	}
}

func satisfyReproduce(s *State, command, evidence string) {
	if !testCommandRE.MatchString(command) {
		return
	}
	for _, c := range s.Conditions {
		if c.Kind == "reproduce" && !c.Satisfied {
			markCondition(s, "reproduce", c.Target, evidence)
		}
	}
}

func existingRepoFile(repo, rel string) bool {
	return fileExists(repo, rel)
}

func pathsFromOutput(repo, text string) []string {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, tok := range shellWordRE.FindAllString(text, -1) {
		tok = strings.Trim(tok, "\"'():,[]{}")
		if tok == "" || strings.Contains(tok, ":") && !strings.HasPrefix(tok, "/") {
			if i := strings.Index(tok, ":"); i > 0 {
				tok = tok[:i]
			}
		}
		rel := cleanRel(repo, tok)
		if rel == "" || !existingRepoFile(repo, rel) || seen[rel] {
			continue
		}
		seen[rel] = true
		out = append(out, rel)
		if len(out) >= 32 {
			break
		}
	}
	sort.Strings(out)
	return out
}

func applyObserve(repo string, c Contract, s *State, ev ToolEvent) {
	tool := strings.ToLower(strings.TrimSpace(ev.Tool))
	pathRel := cleanRel(repo, stringInput(ev.Input, "path", "file_path", "file"))
	switch tool {
	case "read":
		if pathRel != "" {
			satisfyFile(s, pathRel, "read:"+pathRel)
		}
		satisfySymbols(s, ev.Output, "read:"+pathRel)
	case "grep":
		pattern := stringInput(ev.Input, "pattern", "query")
		grepPath := cleanRel(repo, stringInput(ev.Input, "path"))
		if grepPath != "" && existingRepoFile(repo, grepPath) {
			satisfyFile(s, grepPath, "grep:"+pattern)
		}
		if grepPath != "" {
			if fi, err := os.Stat(filepath.Join(repo, filepath.FromSlash(grepPath))); err == nil && fi.IsDir() {
				satisfyPackage(s, grepPath, "grep:"+pattern)
			}
		}
		for _, rel := range pathsFromOutput(repo, ev.Output) {
			satisfyFile(s, rel, "grep:"+pattern)
		}
		satisfySymbols(s, ev.Output+"\n"+pattern, "grep:"+pattern)
	case "bash", "shell", "powershell":
		command := stringInput(ev.Input, "command", "cmd")
		changed, targets := bashChangesSource(command, repo)
		evidence := "bash:" + truncateStr(strings.TrimSpace(command), 80)
		if readCommandRE.MatchString(command) && !changed {
			for _, tok := range shellWordRE.FindAllString(command, -1) {
				rel := cleanRel(repo, tok)
				if rel != "" && existingRepoFile(repo, rel) {
					satisfyFile(s, rel, evidence)
				}
			}
		}
		for _, rel := range pathsFromOutput(repo, ev.Output) {
			satisfyFile(s, rel, evidence)
		}
		satisfySymbols(s, ev.Output+"\n"+command, evidence)
		satisfyReproduce(s, command, evidence)
		if changed && !ev.IsError {
			for _, rel := range targets {
				s.EditedFiles = appendUnique(s.EditedFiles, rel)
			}
		}
	case "edit", "write", "multi_edit":
		if !ev.IsError && pathRel != "" {
			s.EditedFiles = appendUnique(s.EditedFiles, pathRel)
		}
	}
}

// Observe updates deterministic evidence state from a completed tool result.
func Observe(repo, stateDir string, ev ToolEvent) (State, error) {
	var out State
	err := func() error {
		repoAbs, stateAbs, err := resolveRepoState(repo, stateDir)
		if err != nil {
			return err
		}
		return withStateLock(stateAbs, func() error {
			_, _, c, s, err := loadTask(repoAbs, stateAbs)
			if err != nil {
				return err
			}
			s.ToolActions++
			applyObserve(repoAbs, c, &s, ev)
			out = s
			return SaveState(stateAbs, s)
		})
	}()
	return out, err
}

func repoPatchEmpty(repo string, s State) bool {
	cmd := exec.Command("git", "-C", repo, "status", "--porcelain", "--untracked-files=all")
	out, err := cmd.Output()
	if err == nil {
		return strings.TrimSpace(string(out)) == ""
	}
	return len(s.EditedFiles) == 0
}

// Settle decides whether the extension should request its single continuation.
func Settle(opts SettleOptions) (SettleDecision, error) {
	var decision SettleDecision
	err := func() error {
		repoAbs, stateAbs, err := resolveRepoState(opts.Repo, opts.StateDir)
		if err != nil {
			return err
		}
		return withStateLock(stateAbs, func() error {
			_, _, _, s, err := loadTask(repoAbs, stateAbs)
			if err != nil {
				return err
			}
			empty := len(s.EditedFiles) == 0
			if opts.PatchEmpty != nil {
				empty = *opts.PatchEmpty
			} else {
				empty = repoPatchEmpty(repoAbs, s)
			}
			missing := missingBlocking(s)
			decision.PatchEmpty = empty
			decision.Missing = missing
			decision.State = s
			if s.SettleContinuations >= 1 {
				return nil
			}
			if !empty && len(missing) == 0 {
				return nil
			}
			var reasons []string
			if empty {
				reasons = append(reasons, "the patch is empty")
			}
			if len(missing) > 0 {
				reasons = append(reasons, "required evidence is unmet: "+describeMissing(missing))
			}
			s.SettleContinuations++
			decision.Continue = true
			decision.Reason = "ecloop continuation: " + strings.Join(reasons, " and ")
			decision.State = s
			return SaveState(stateAbs, s)
		})
	}()
	return decision, err
}
