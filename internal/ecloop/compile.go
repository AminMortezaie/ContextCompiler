package ecloop

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/aminmortezaie/contextcompiler/internal/pricing"
)

const compileSystemPrompt = `You compile a compact, grounded evidence contract for a coding agent.
Return STRICT JSON only (no prose, no markdown fences) with this shape:
{"required_files":["repo-relative existing file paths"],
 "required_packages":["repo-relative package directories"],
 "exported_api_names":[{"name":"identifier implied by the issue","file":"repo-relative path if known"}],
 "evidence_conditions":[{"kind":"inspect_file|inspect_package|inspect_symbol|reproduce","target":"path, package, symbol, or reproduction target","description":"one concise check","blocking":true}],
 "notes":"optional one-line note"}
Rules:
- Use only paths/symbols present in the repository view or strongly implied by the issue.
- Keep it compact: at most 4 required_files, 2 required_packages, 6 exported_api_names, 6 evidence_conditions.
- Evidence must be deterministically checkable from tool calls (read/grep/bash output).
- Include a reproduce condition only when the issue has a concrete failure to demonstrate.
- Prefer the few files and symbols the agent must inspect before editing source.`

const compileUserTemplate = `Issue:
---
%s
---

%s

Return the JSON contract now.`

// CompileOptions controls one task's contract compilation.
type CompileOptions struct {
	Repo          string
	Issue         string
	StateDir      string
	Model         string
	PricingModel  string
	BaseURL       string
	APIKey        string
	Pricing       *pricing.Table
	MaxFiles      int
	MaxSignatures int
}

func hashString(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func shortHash(s string) string { return hashString(s)[:16] }

func normalizeAPIModel(model string) (apiModel, pricingModel string) {
	model = strings.TrimSpace(model)
	if model == "" {
		model = DefaultAPIModel
	}
	if strings.Contains(model, "/") {
		parts := strings.SplitN(model, "/", 2)
		return parts[1], model
	}
	return model, "opencode-go/" + model
}

func truncateIssue(s string, max int) string {
	if max <= 0 {
		max = 12000
	}
	if len(s) <= max {
		return s
	}
	return s[:max]
}

// Compile produces the evidence contract for one task, calling the advisor at
// most once per issue hash and caching the contract in StateDir.
func Compile(ctx context.Context, opts CompileOptions) (Contract, error) {
	if strings.TrimSpace(opts.Repo) == "" {
		opts.Repo = "."
	}
	repoAbs, err := filepath.Abs(opts.Repo)
	if err != nil {
		return Contract{}, err
	}
	opts.Repo = repoAbs
	if opts.StateDir == "" {
		opts.StateDir = DefaultStateDir(repoAbs)
	}
	if err := ensureStateDir(opts.StateDir); err != nil {
		return Contract{}, err
	}
	apiModel, priceModel := normalizeAPIModel(opts.Model)
	if opts.PricingModel != "" {
		priceModel = opts.PricingModel
	}
	opts.Model = apiModel
	opts.PricingModel = priceModel
	issueHash := shortHash(opts.Issue)

	// Fast path: cached contract for the same issue.
	if cached, err := LoadContract(opts.StateDir); err == nil {
		if cached.IssueHash == issueHash {
			cached.Advisor.CacheHit = true
			return cached, nil
		}
		_ = os.Remove(contractPath(opts.StateDir))
		_ = os.Remove(statePath(opts.StateDir))
		_ = os.Remove(advisorPath(opts.StateDir))
	}

	unlock, err := acquireCompileLock(ctx, opts.StateDir)
	if err != nil {
		return Contract{}, err
	}
	defer unlock()

	// Another process may have finished while we waited for the lock.
	if cached, err := LoadContract(opts.StateDir); err == nil && cached.IssueHash == issueHash {
		cached.Advisor.CacheHit = true
		return cached, nil
	}
	// Never make a second paid call for the same issue after a failed attempt.
	if prior, err := LoadAdvisor(opts.StateDir); err == nil && prior.IssueHash == issueHash && prior.CallCount > 0 {
		msg := prior.Error
		if msg == "" {
			msg = "contract missing after prior advisor call"
		}
		return Contract{}, fmt.Errorf("advisor call already attempted for this task: %s", msg)
	}

	view, err := BuildRepoView(repoAbs, opts.Issue, opts.MaxFiles, opts.MaxSignatures)
	if err != nil {
		return Contract{}, err
	}
	baseURL := resolveBaseURL(opts.BaseURL)
	apiKey := resolveAPIKey(opts.APIKey)
	if apiKey == "" {
		usage := AdvisorUsage{
			Model: apiModel, Endpoint: baseURL, CallCount: 1, Success: false,
			Error: "missing advisor API key", CreatedAt: time.Now().UTC().Format(time.RFC3339),
			IssueHash: issueHash,
		}
		_ = SaveAdvisor(opts.StateDir, usage)
		return Contract{}, errors.New(usage.Error)
	}

	prompt := fmt.Sprintf(compileUserTemplate, truncateIssue(opts.Issue, 12000), view.Text)
	result, callErr := CallAdvisor(ctx, baseURL, apiKey, apiModel, compileSystemPrompt, prompt, issueHash)
	now := time.Now().UTC().Format(time.RFC3339)
	if callErr != nil {
		usage := result.Usage
		usage.Model = apiModel
		usage.Endpoint = baseURL
		usage.CallCount = 1
		usage.Success = false
		usage.Error = callErr.Error()
		usage.CreatedAt = now
		usage.IssueHash = issueHash
		_ = SaveAdvisor(opts.StateDir, usage)
		return Contract{}, callErr
	}
	usage := result.Usage
	usage.Model = apiModel
	usage.Endpoint = baseURL
	usage.CallCount = 1
	usage.Success = true
	usage.CreatedAt = now
	usage.IssueHash = issueHash
	table := opts.Pricing
	if table == nil {
		table, _ = pricing.LoadDefault()
	}
	if table != nil {
		if usd, ok := table.CostWithCached(priceModel, int64(usage.InputTokens), int64(usage.OutputTokens), int64(usage.CachedTokens)); ok {
			usage.CostUSD = math.Round(usd*1e12) / 1e12
		}
	}

	raw, err := parseAdvisorRaw(result.Text)
	if err != nil {
		usage.Success = false
		usage.Error = "invalid advisor JSON: " + err.Error()
		_ = SaveAdvisor(opts.StateDir, usage)
		return Contract{}, errors.New(usage.Error)
	}
	contract := normalizeContract(repoAbs, opts.Issue, issueHash, view, apiModel, raw, usage)
	if err := SaveAdvisor(opts.StateDir, usage); err != nil {
		return Contract{}, err
	}
	if err := SaveContract(opts.StateDir, contract); err != nil {
		return Contract{}, err
	}
	if err := SaveState(opts.StateDir, newState(contract)); err != nil {
		return Contract{}, err
	}
	return contract, nil
}

func acquireCompileLock(ctx context.Context, stateDir string) (func(), error) {
	lock := lockPath(stateDir)
	deadline := time.Now().Add(45 * time.Second)
	for {
		f, err := os.OpenFile(lock, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_, _ = f.WriteString(fmt.Sprintf("%d\n", os.Getpid()))
			_ = f.Close()
			return func() { _ = os.Remove(lock) }, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("timed out waiting for compile lock")
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

type rawAdvisorContract struct {
	RequiredFiles      []string          `json:"required_files"`
	RequiredPackages   []string          `json:"required_packages"`
	ExportedAPINames   json.RawMessage   `json:"exported_api_names"`
	EvidenceConditions []json.RawMessage `json:"evidence_conditions"`
	Conditions         []json.RawMessage `json:"conditions"`
	Notes              string            `json:"notes"`
}

type rawCondition struct {
	Kind        string `json:"kind"`
	Type        string `json:"type"`
	Condition   string `json:"condition"`
	Target      string `json:"target"`
	Path        string `json:"path"`
	Symbol      string `json:"symbol"`
	File        string `json:"file"`
	Description string `json:"description"`
	Why         string `json:"why"`
	Blocking    *bool  `json:"blocking"`
}

func parseAdvisorRaw(text string) (rawAdvisorContract, error) {
	s := strings.TrimSpace(text)
	if strings.HasPrefix(s, "```") {
		if nl := strings.IndexByte(s, '\n'); nl >= 0 {
			s = s[nl+1:]
		}
		if end := strings.LastIndex(s, "```"); end >= 0 {
			s = s[:end]
		}
		s = strings.TrimSpace(s)
	}
	start := strings.IndexByte(s, '{')
	end := strings.LastIndexByte(s, '}')
	if start < 0 || end <= start {
		return rawAdvisorContract{}, fmt.Errorf("no JSON object found")
	}
	s = s[start : end+1]
	var raw rawAdvisorContract
	if err := json.Unmarshal([]byte(s), &raw); err != nil {
		return rawAdvisorContract{}, err
	}
	return raw, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func parseRawAPINames(raw json.RawMessage) []APISymbol {
	if len(raw) == 0 {
		return nil
	}
	var arr []json.RawMessage
	if err := json.Unmarshal(raw, &arr); err != nil {
		return nil
	}
	var out []APISymbol
	for _, item := range arr {
		var s string
		if err := json.Unmarshal(item, &s); err == nil {
			if name := strings.TrimSpace(s); name != "" {
				out = append(out, APISymbol{Name: name, Exported: true})
			}
			continue
		}
		var obj struct {
			Name     string `json:"name"`
			Symbol   string `json:"symbol"`
			File     string `json:"file"`
			Path     string `json:"path"`
			Exported *bool  `json:"exported"`
		}
		if err := json.Unmarshal(item, &obj); err == nil {
			name := firstNonEmpty(obj.Name, obj.Symbol)
			if name == "" {
				continue
			}
			sym := APISymbol{Name: name, File: firstNonEmpty(obj.File, obj.Path), Exported: true}
			if obj.Exported != nil {
				sym.Exported = *obj.Exported
			}
			out = append(out, sym)
		}
	}
	return out
}

func parseRawCondition(item json.RawMessage) (rawCondition, bool) {
	var s string
	if err := json.Unmarshal(item, &s); err == nil {
		s = strings.TrimSpace(s)
		if s == "" {
			return rawCondition{}, false
		}
		if i := strings.IndexByte(s, ':'); i > 0 {
			return rawCondition{Kind: strings.TrimSpace(s[:i]), Target: strings.TrimSpace(s[i+1:])}, true
		}
		return rawCondition{Kind: "reproduce", Target: s}, true
	}
	var obj rawCondition
	if err := json.Unmarshal(item, &obj); err != nil {
		return rawCondition{}, false
	}
	return obj, true
}

func cleanRel(repo, raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.Trim(s, "`'\"")
	if s == "" {
		return ""
	}
	s = filepath.ToSlash(s)
	repoAbs, _ := filepath.Abs(repo)
	if filepath.IsAbs(s) || strings.HasPrefix(s, "/") {
		if rel, err := filepath.Rel(repoAbs, filepath.FromSlash(s)); err == nil {
			s = filepath.ToSlash(rel)
		} else {
			return ""
		}
	}
	s = strings.TrimPrefix(s, "./")
	s = path.Clean(s)
	if s == "." || s == ".." || strings.HasPrefix(s, "../") || strings.HasPrefix(s, "/") {
		return ""
	}
	return s
}

func cleanPackage(repo, raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.Trim(s, "`'\"")
	s = strings.TrimSuffix(s, "/...")
	s = strings.TrimSuffix(s, "...")
	s = strings.TrimRight(s, "/")
	return cleanRel(repo, s)
}

func fileExists(repo, rel string) bool {
	fi, err := os.Stat(filepath.Join(repo, filepath.FromSlash(rel)))
	return err == nil && !fi.IsDir()
}

func packageExists(repo string, view RepoView, pkg string) bool {
	if pkg == "" {
		return false
	}
	if fi, err := os.Stat(filepath.Join(repo, filepath.FromSlash(pkg))); err == nil && fi.IsDir() {
		return true
	}
	prefix := pkg + "/"
	for _, f := range view.Files {
		if f.Path == pkg || strings.HasPrefix(f.Path, prefix) {
			return true
		}
	}
	return false
}

func symbolBase(name string) string {
	name = strings.TrimSpace(name)
	if i := strings.LastIndexByte(name, '.'); i >= 0 && i+1 < len(name) {
		return name[i+1:]
	}
	return name
}

func symbolGrounded(view RepoView, issue, name string) bool {
	base := symbolBase(name)
	if base == "" {
		return false
	}
	return IdentInText(view.Text, base) || IdentInText(issue, base) || IdentInText(view.Text, name) || IdentInText(issue, name)
}

func symbolFile(view RepoView, name string) string {
	base := symbolBase(name)
	for _, f := range view.Files {
		if IdentInText(strings.Join(f.Signatures, " "), base) {
			return f.Path
		}
	}
	return ""
}

func cleanKind(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "inspect_file", "read_file", "file", "file_inspected", "view_file":
		return "inspect_file"
	case "inspect_package", "read_package", "package", "package_inspected":
		return "inspect_package"
	case "inspect_symbol", "read_symbol", "symbol", "api", "api_symbol", "symbol_inspected":
		return "inspect_symbol"
	case "reproduce", "reproduction", "reproduction_evidence", "repro":
		return "reproduce"
	default:
		return ""
	}
}

func defaultConditionDescription(kind, target string) string {
	switch kind {
	case "inspect_file":
		return "read or inspect " + target
	case "inspect_package":
		return "inspect package " + target
	case "inspect_symbol":
		return "inspect code or output mentioning " + target
	case "reproduce":
		return "demonstrate or run the reported failure"
	default:
		return ""
	}
}

func conditionID(kind, target string) string {
	if kind == "reproduce" {
		return "reproduce"
	}
	return kind + ":" + target
}

func normalizeContract(repo, issue, issueHash string, view RepoView, model string, raw rawAdvisorContract, usage AdvisorUsage) Contract {
	c := Contract{
		Version: Version, IssueHash: issueHash, RepoViewHash: view.Hash,
		Model: model, Advisor: usage,
		RequiredFiles: []string{}, RequiredPackages: []string{},
		ExportedAPINames: []APISymbol{}, EvidenceConditions: []Condition{},
		Notes: strings.TrimSpace(raw.Notes),
	}
	if len(c.Notes) > 300 {
		c.Notes = c.Notes[:300]
	}
	seenFiles := map[string]bool{}
	for _, rawPath := range raw.RequiredFiles {
		rel := cleanRel(repo, rawPath)
		if rel == "" || seenFiles[rel] || !fileExists(repo, rel) {
			continue
		}
		seenFiles[rel] = true
		c.RequiredFiles = append(c.RequiredFiles, rel)
		if len(c.RequiredFiles) >= DefaultMaxRequiredFile {
			break
		}
	}
	seenPkgs := map[string]bool{}
	for _, rawPkg := range raw.RequiredPackages {
		pkg := cleanPackage(repo, rawPkg)
		if pkg == "" || seenPkgs[pkg] || !packageExists(repo, view, pkg) {
			continue
		}
		seenPkgs[pkg] = true
		c.RequiredPackages = append(c.RequiredPackages, pkg)
		if len(c.RequiredPackages) >= DefaultMaxRequiredPkg {
			break
		}
	}
	seenAPIs := map[string]bool{}
	for _, sym := range parseRawAPINames(raw.ExportedAPINames) {
		name := strings.TrimSpace(sym.Name)
		if name == "" || seenAPIs[name] {
			continue
		}
		if !symbolGrounded(view, issue, name) {
			continue
		}
		seenAPIs[name] = true
		file := cleanRel(repo, sym.File)
		if file == "" || !fileExists(repo, file) {
			file = symbolFile(view, name)
		}
		c.ExportedAPINames = append(c.ExportedAPINames, APISymbol{Name: name, File: file, Exported: sym.Exported})
		if len(c.ExportedAPINames) >= DefaultMaxAPINames {
			break
		}
	}
	seenCond := map[string]bool{}
	addCond := func(kind, target, desc string, blocking bool) {
		if kind == "" || target == "" || seenCond[conditionID(kind, target)] || len(c.EvidenceConditions) >= DefaultMaxConditions {
			return
		}
		id := conditionID(kind, target)
		seenCond[id] = true
		if desc == "" {
			desc = defaultConditionDescription(kind, target)
		}
		c.EvidenceConditions = append(c.EvidenceConditions, Condition{ID: id, Kind: kind, Target: target, Description: desc, Blocking: blocking})
	}
	rawConds := append([]json.RawMessage{}, raw.EvidenceConditions...)
	rawConds = append(rawConds, raw.Conditions...)
	explicitCount := 0
	for _, item := range rawConds {
		if explicitCount >= 6 {
			break
		}
		rc, ok := parseRawCondition(item)
		if !ok {
			continue
		}
		kind := cleanKind(firstNonEmpty(rc.Kind, rc.Type, rc.Condition))
		targetRaw := firstNonEmpty(rc.Target, rc.Path, rc.Symbol, rc.File)
		if kind == "" || targetRaw == "" {
			continue
		}
		blocking := true
		if rc.Blocking != nil {
			blocking = *rc.Blocking
		}
		desc := firstNonEmpty(rc.Description, rc.Why)
		switch kind {
		case "inspect_file":
			target := cleanRel(repo, targetRaw)
			if target == "" || !fileExists(repo, target) {
				continue
			}
			addCond(kind, target, desc, blocking)
		case "inspect_package":
			target := cleanPackage(repo, targetRaw)
			if target == "" || !packageExists(repo, view, target) {
				continue
			}
			addCond(kind, target, desc, blocking)
		case "inspect_symbol":
			target := strings.TrimSpace(targetRaw)
			if symbolBase(target) == "" || !symbolGrounded(view, issue, target) {
				continue
			}
			addCond(kind, target, desc, blocking)
		case "reproduce":
			target := firstNonEmpty(targetRaw, "issue reproduction")
			if len(target) > 120 {
				target = target[:120]
			}
			addCond(kind, target, desc, blocking)
		}
		explicitCount++
	}
	for _, f := range c.RequiredFiles {
		addCond("inspect_file", f, "", true)
	}
	for _, pkg := range c.RequiredPackages {
		addCond("inspect_package", pkg, "", true)
	}
	for _, api := range c.ExportedAPINames {
		addCond("inspect_symbol", api.Name, "", true)
	}
	return c
}

// SortedUnique returns a sorted unique copy of vals.
func SortedUnique(vals []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(vals))
	for _, v := range vals {
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}
