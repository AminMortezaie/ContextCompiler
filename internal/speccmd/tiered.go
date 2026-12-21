package speccmd

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/aminmortezaie/contextcompiler/internal/state"
	"github.com/aminmortezaie/contextcompiler/internal/tokens"
)

var (
	skeletonLineRe = regexp.MustCompile(`^(?:def |async def |class |func |type |interface |export |function |async function |const [A-Za-z0-9_]+\s*=|@\w+\.|package )`)
	javaTypeSkelRe = regexp.MustCompile(`^(?:(?:public|protected|private|static|final|abstract|sealed|non-sealed|strictfp)\s+)*(?:class|interface|enum|record)\b`)
	javaMethSkelRe = regexp.MustCompile(`^(?:(?:public|protected|private|static|final|abstract|synchronized|native|default|strictfp)\s+)*(?:[\w.<>,\[\]?]+\s+)+[A-Za-z_]\w*\s*\(`)
	javaCtorSkelRe = regexp.MustCompile(`^(?:(?:public|protected|private)\s+)+[A-Z]\w*\s*\(`)
)

func isSkeletonLine(trimmed string) bool {
	return skeletonLineRe.MatchString(trimmed) ||
		javaTypeSkelRe.MatchString(trimmed) ||
		javaMethSkelRe.MatchString(trimmed) ||
		javaCtorSkelRe.MatchString(trimmed)
}

// packTieredContext builds a budget-aware surgical context giving ~75% of budget
// to full enclosing symbol bodies of Edit Targets (lifting any 42-token cap) and
// ~25% to compact signature skeletons of Read-Only Context.
// It returns the rendered context plus the subset of edit and read-only anchors
// that actually fit, preventing stale file lists.
func packTieredContext(
	repoRoot string,
	editTargets []FileAnchor,
	readOnly []FileAnchor,
	symByFile map[string][]state.Symbol,
	keywords []string,
	budgetTokens int,
) (string, []FileAnchor, []FileAnchor) {
	if repoRoot == "" || budgetTokens <= 0 || (len(editTargets) == 0 && len(readOnly) == 0) {
		return "", editTargets, readOnly
	}

	editBudget := budgetTokens * 75 / 100
	if len(readOnly) == 0 {
		editBudget = budgetTokens
	}
	if editBudget < 80 {
		editBudget = budgetTokens
	}

	var b strings.Builder
	used := 0
	var keptEdit []FileAnchor

	for i, f := range editTargets {
		remaining := editBudget - used
		if i > 0 && remaining < 60 {
			break
		}
		share := remaining
		if left := len(editTargets) - i; left > 1 {
			// Give #1 target up to 55% of remaining edit budget so primary function bodies fit in full.
			if i == 0 {
				share = remaining * 55 / 100
			} else {
				share = remaining / left
			}
			if share < 120 && remaining >= 120 {
				share = 120
			}
		}
		block := renderEditTargetBlock(repoRoot, f, symByFile[f.Path], keywords, share)
		if block == "" {
			continue
		}
		toks := tokens.Estimate(block)
		if i > 0 && used+toks > editBudget {
			block = truncateToTokens(block, remaining)
			toks = tokens.Estimate(block)
		}
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString(block)
		used += toks
		keptEdit = append(keptEdit, f)
	}

	var keptRO []FileAnchor
	roRemaining := budgetTokens - used
	if len(readOnly) > 0 && roRemaining >= 60 {
		perRO := roRemaining / len(readOnly)
		if perRO > 220 {
			perRO = 220
		}
		if perRO < 60 {
			perRO = 60
		}
		for _, f := range readOnly {
			if budgetTokens-used < 50 {
				break
			}
			limit := perRO
			if avail := budgetTokens - used; limit > avail {
				limit = avail
			}
			block := renderReadOnlySkeletonBlock(repoRoot, f, limit)
			if block == "" {
				continue
			}
			toks := tokens.Estimate(block)
			if used+toks > budgetTokens {
				break
			}
			if b.Len() > 0 {
				b.WriteString("\n\n")
			}
			b.WriteString(block)
			used += toks
			keptRO = append(keptRO, f)
		}
	}

	if len(keptEdit) == 0 && len(editTargets) > 0 {
		keptEdit = editTargets[:1]
	}
	return strings.TrimSpace(b.String()), keptEdit, keptRO
}

func renderEditTargetBlock(repoRoot string, f FileAnchor, fileSyms []state.Symbol, keywords []string, maxTokens int) string {
	data, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(f.Path)))
	if err != nil || len(data) == 0 {
		return ""
	}
	lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")

	var out strings.Builder
	fmt.Fprintf(&out, "### [EDIT] %s", f.Path)
	if f.Reason != "" {
		fmt.Fprintf(&out, " (%s)", f.Reason)
	}
	out.WriteByte('\n')

	// If the entire file fits cleanly inside maxTokens, include it directly.
	if tokens.Estimate(string(data))+20 <= maxTokens && len(lines) <= 220 {
		writeNumberedLines(&out, lines, 1, len(lines))
		return strings.TrimSpace(out.String())
	}

	// Otherwise render full enclosing symbol bodies for anchored symbols (no 42-token cap!).
	anchors := f.Symbols
	if len(anchors) == 0 && len(fileSyms) > 0 {
		anchors = pickSymbolAnchors(fileSyms, keywords, 3)
	}
	if len(anchors) > 0 {
		type span struct {
			name  string
			start int
			end   int
		}
		var spans []span
		for _, a := range anchors {
			s, e := a.StartLine, a.EndLine
			if s < 1 {
				s = 1
			}
			if e > len(lines) {
				e = len(lines)
			}
			if e < s {
				continue
			}
			if e-s+1 > 160 {
				e = s + 159
			}
			spans = append(spans, span{name: a.Name, start: s, end: e})
		}
		for idx, sp := range spans {
			var seg strings.Builder
			fmt.Fprintf(&seg, "# symbol %s (L%d-L%d)\n", sp.name, sp.start, sp.end)
			writeNumberedLines(&seg, lines, sp.start, sp.end)
			if idx > 0 && tokens.Estimate(out.String()+seg.String()) > maxTokens {
				break
			}
			out.WriteString(seg.String())
		}
		return truncateToTokens(strings.TrimSpace(out.String()), maxTokens)
	}

	// Fallback: keyword-centered window or top of file.
	maxLines := 120
	if maxLines > len(lines) {
		maxLines = len(lines)
	}
	writeNumberedLines(&out, lines, 1, maxLines)
	return truncateToTokens(strings.TrimSpace(out.String()), maxTokens)
}

func renderReadOnlySkeletonBlock(repoRoot string, f FileAnchor, maxTokens int) string {
	data, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(f.Path)))
	if err != nil || len(data) == 0 {
		return ""
	}
	skel := extractCompactSkeleton(string(data), 28)
	if skel == "" {
		return ""
	}
	var out strings.Builder
	fmt.Fprintf(&out, "### [READ-ONLY] %s (signatures)\n", f.Path)
	out.WriteString(skel)
	return truncateToTokens(strings.TrimSpace(out.String()), maxTokens)
}

func extractCompactSkeleton(content string, maxLines int) string {
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	var out []string
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if isSkeletonLine(trimmed) {
			if len(trimmed) > 140 {
				trimmed = trimmed[:140]
			}
			out = append(out, fmt.Sprintf("L%d: %s", i+1, trimmed))
			if len(out) >= maxLines {
				break
			}
		}
	}
	if len(out) == 0 {
		for i := 0; i < len(lines) && i < 12; i++ {
			trimmed := strings.TrimSpace(lines[i])
			if trimmed != "" {
				out = append(out, fmt.Sprintf("L%d: %s", i+1, trimmed))
			}
		}
	}
	return strings.Join(out, "\n")
}

func writeNumberedLines(b *strings.Builder, lines []string, start, end int) {
	if start < 1 {
		start = 1
	}
	if end > len(lines) {
		end = len(lines)
	}
	for i := start; i <= end; i++ {
		fmt.Fprintf(b, "%4d: %s\n", i, lines[i-1])
	}
}

// filterTestsByEditLang keeps only tests whose language matches at least one Edit Target.
func filterTestsByEditLang(editPaths, tests []string) []string {
	if len(editPaths) == 0 || len(tests) == 0 {
		return nil
	}
	hasPy, hasGo, hasWeb, hasJava := false, false, false, false
	for _, p := range editPaths {
		switch strings.ToLower(filepath.Ext(p)) {
		case ".py":
			hasPy = true
		case ".go":
			hasGo = true
		case ".java":
			hasJava = true
		case ".js", ".mjs", ".cjs", ".ts", ".tsx", ".jsx", ".html", ".htm", ".css":
			hasWeb = true
		}
	}
	var out []string
	for _, t := range tests {
		ext := strings.ToLower(filepath.Ext(t))
		switch ext {
		case ".py":
			if hasPy {
				out = append(out, t)
			}
		case ".go":
			if hasGo {
				out = append(out, t)
			}
		case ".java":
			if hasJava {
				out = append(out, t)
			}
		case ".js", ".mjs", ".cjs", ".ts", ".tsx", ".jsx":
			if hasWeb {
				out = append(out, t)
			}
		default:
			out = append(out, t)
		}
	}
	return out
}

var docOrSkillTaskRe = regexp.MustCompile(`(?i)\b(?:docs?|documentation|markdown|readme|skills?|prompts?|blog|article)\b|\.md\b|\.mdx\b`)

// isNonCodeDocOrSkill reports whether rel is a documentation or agent-skill/prompt
// path that should be excluded from default code Edit Targets and fallback lists.
func isNonCodeDocOrSkill(rel string) bool {
	p := strings.ToLower(filepath.ToSlash(rel))
	if strings.HasSuffix(p, ".md") || strings.HasSuffix(p, ".mdx") || strings.HasSuffix(p, ".txt") {
		return true
	}
	for _, prefix := range []string{".cursor/", ".claude/"} {
		if strings.HasPrefix(p, prefix) || strings.Contains(p, "/"+prefix) {
			return true
		}
	}
	for _, prefix := range []string{"docs/", "skills/"} {
		if strings.HasPrefix(p, prefix) || strings.Contains(p, "/"+prefix) {
			return !isSourceCodeExt(filepath.Ext(p))
		}
	}
	return false
}

func isSourceCodeExt(ext string) bool {
	switch ext {
	case ".go", ".py", ".js", ".mjs", ".cjs", ".ts", ".tsx", ".jsx",
		".java", ".rs", ".rb", ".c", ".h", ".cc", ".cpp", ".hpp",
		".cs", ".php", ".swift", ".kt", ".kts", ".scala", ".sh",
		".sql", ".html", ".css", ".scss", ".vue", ".svelte":
		return true
	}
	return false
}

var nonProdPathSegments = map[string]bool{
	"test":            true,
	"tests":           true,
	"__tests__":       true,
	"testdata":        true,
	"test-data":       true,
	"fixtures":        true,
	"__fixtures__":    true,
	"benchmark":       true,
	"benchmarks":      true,
	"microbench":      true,
	"microbenchmarks": true,
	"example":         true,
	"examples":        true,
	"sample":          true,
	"samples":         true,
	"demo":            true,
	"demos":           true,
	"playground":      true,
	"playgrounds":     true,
}

// isNonProductionPath reports whether rel is a benchmark, example, playground,
// demo, fixture, or test-resource path that should not pollute default code
// candidates on normal production tasks.
func isNonProductionPath(rel string) bool {
	p := strings.ToLower(filepath.ToSlash(rel))
	if p == "" {
		return false
	}
	if strings.Contains(p, "src/test/") {
		return true
	}
	for _, seg := range strings.Split(strings.Trim(p, "/"), "/") {
		if nonProdPathSegments[seg] {
			return true
		}
	}
	base := path.Base(p)
	stem := strings.TrimSuffix(base, path.Ext(base))
	for _, suf := range []string{"benchmark", "benchmarks", "_bench", ".bench", "-bench"} {
		if strings.HasSuffix(stem, suf) {
			return true
		}
	}
	return false
}

var nonProdTaskRe = regexp.MustCompile(`(?i)\b(?:benchmarks?|microbenchmarks?|examples?|samples?|demos?|playgrounds?|fixtures?|testdata|test-data)\b`)

// taskMentionsNonProd reports whether the task explicitly asks about benchmarks,
// examples, playgrounds, demos, fixtures, or test data.
func taskMentionsNonProd(task string) bool {
	return nonProdTaskRe.MatchString(task)
}

func isForbiddenEditTargetBase(rel string) bool {
	p := strings.ToLower(filepath.ToSlash(rel))
	if coChangeNoiseNames[filepath.Base(p)] {
		return true
	}
	if (strings.HasSuffix(p, ".html") || strings.HasSuffix(p, ".htm")) &&
		(strings.HasPrefix(p, "engineering/") || strings.Contains(p, "/engineering/")) {
		return true
	}
	return false
}

// isForbiddenEditTargetForTask reports whether rel must stay out of edit/verify
// candidates for a task, respecting explicit docs or non-production requests.
func isForbiddenEditTargetForTask(rel string, allowDocs, allowNonProd bool) bool {
	if isTestFile(rel) || isForbiddenEditTargetBase(rel) {
		return true
	}
	if !allowDocs && isNonCodeDocOrSkill(rel) {
		return true
	}
	return !allowNonProd && isNonProductionPath(rel)
}

// isForbiddenEditTarget reports whether rel must stay out of files_to_edit on a
// normal code task: docs/blog HTML, skills, lockfiles, test files, and
// non-production benchmark/example/playground/fixture paths.
func isForbiddenEditTarget(rel string) bool {
	if isTestFile(rel) || isNonCodeDocOrSkill(rel) || isNonProductionPath(rel) {
		return true
	}
	return isForbiddenEditTargetBase(rel)
}

// taskMentionsDocsOrSkills reports whether the task explicitly asks about docs,
// markdown, READMEs, skills, or prompts.
func taskMentionsDocsOrSkills(task string) bool {
	return docOrSkillTaskRe.MatchString(task)
}

// filterDefaultCodeAnchors strips non-code doc/skill and non-production paths
// unless explicitly requested by the task, and caps the returned slice at
// maxKeep (when maxKeep > 0).
func filterDefaultCodeAnchors(anchors []FileAnchor, allowDocs, allowNonProd bool, maxKeep int) []FileAnchor {
	out := make([]FileAnchor, 0, len(anchors))
	for _, a := range anchors {
		if isTestFile(a.Path) || isForbiddenEditTargetForTask(a.Path, allowDocs, allowNonProd) {
			continue
		}
		out = append(out, a)
		if maxKeep > 0 && len(out) >= maxKeep {
			break
		}
	}
	return out
}
