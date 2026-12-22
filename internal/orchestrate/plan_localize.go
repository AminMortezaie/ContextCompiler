package orchestrate

import (
	"math"
	"path/filepath"
	"sort"
	"strings"
	"unicode"

	"github.com/aminmortezaie/contextcompiler/internal/initproj"
	"github.com/aminmortezaie/contextcompiler/internal/state"
)

const (
	relevanceFloor      = 4.0
	relevanceTailRatio  = 0.35
	maxRelevantPackages = 5 // up to 4 parallel sibling packages + parent package/out-hub
	maxSiblingPackages  = 4 // Law 3 Pareto cap: at most 4 parallel sibling slices
	maxSinglePkgHints   = 3
	defaultTaskMaxFiles = 20
)

var taskStopwords = map[string]bool{
	"the": true, "and": true, "for": true, "with": true, "from": true,
	"into": true, "about": true, "this": true, "that": true, "these": true,
	"those": true, "when": true, "where": true, "which": true, "what": true,
	"why": true, "how": true, "does": true, "did": true, "are": true,
	"was": true, "were": true, "will": true, "would": true, "should": true,
	"can": true, "could": true, "add": true, "adds": true, "added": true,
	"adding": true, "support": true, "supports": true, "supported": true,
	"feature": true, "feat": true, "fix": true, "fixes": true, "fixed": true,
	"implement": true, "implements": true, "implementation": true,
	"make": true, "makes": true, "update": true, "updates": true,
	"change": true, "changes": true, "new": true, "use": true, "using": true,
	"used": true, "option": true, "options": true, "both": true,
	"all": true, "only": true, "not": true, "without": true, "via": true,
	"per": true, "to": true, "of": true, "in": true, "on": true, "is": true,
	"it": true, "be": true, "as": true, "by": true, "or": true, "if": true,
	"then": true, "than": true, "more": true, "less": true, "some": true,
	"any": true, "allow": true, "allows": true, "allowing": true,
	"enable": true, "enables": true, "enabled": true, "function": true,
	"functions": true, "method": true, "methods": true, "file": true,
	"files": true, "code": true, "package": true, "packages": true,
	"repo": true, "repository": true, "issue": true, "issues": true,
}

var genericSymbolParts = map[string]bool{
	"get": true, "set": true, "new": true, "with": true, "from": true,
	"to": true, "of": true, "the": true, "and": true, "test": true,
	"tests": true, "main": true, "init": true, "func": true, "type": true,
	"must": true, "should": true, "can": true, "all": true, "any": true,
	"string": true, "bool": true, "int": true, "byte": true,
}

type packageScore struct {
	Dir          string
	Files        []string
	Score        float64
	Strong       bool
	ExplicitPath bool
	ExactIdent   bool
	BaseMatched  bool
	Distinct     int
}

// isNoisePath reports whether p is non-code or fixture/documentation noise that
// must never participate in candidate code localization.
func isNoisePath(p string) bool {
	p = cleanRepoPath(p)
	if p == "" {
		return true
	}
	lower := strings.ToLower(p)
	for _, ext := range []string{".md", ".txt", ".json", ".yml", ".yaml"} {
		if strings.HasSuffix(lower, ext) {
			return true
		}
	}
	for _, seg := range strings.Split(lower, "/") {
		switch seg {
		case "testdata", "fixtures", "docs", "vendor", "node_modules", ".git", ".cc":
			return true
		}
	}
	return false
}

func isCodeFile(p string) bool {
	p = cleanRepoPath(p)
	if p == "" || isNoisePath(p) {
		return false
	}
	lower := strings.ToLower(p)
	for _, ext := range []string{
		".go", ".py", ".ts", ".tsx", ".js", ".jsx", ".java", ".kt",
		".rs", ".c", ".cc", ".cpp", ".h", ".hpp", ".cs", ".rb", ".php",
		".scala", ".swift",
	} {
		if strings.HasSuffix(lower, ext) {
			return true
		}
	}
	return false
}

func isGoFile(p string) bool {
	return strings.HasSuffix(strings.ToLower(cleanRepoPath(p)), ".go") && !isNoisePath(p)
}

func fileBasenameTokens(p string) []string {
	base := filepath.Base(cleanRepoPath(p))
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	return splitLowerWords(stem)
}

func splitLowerWords(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9')
	})
}

func splitIdentifierParts(s string) []string {
	runes := []rune(s)
	var out []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			out = append(out, strings.ToLower(string(cur)))
			cur = cur[:0]
		}
	}
	for i, r := range runes {
		if r == '_' || r == '-' || !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush()
			continue
		}
		if unicode.IsLetter(r) && unicode.IsUpper(r) && len(cur) > 0 {
			prev := runes[i-1]
			nextLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
			if unicode.IsLower(prev) || unicode.IsDigit(prev) || nextLower {
				flush()
			}
		}
		cur = append(cur, r)
	}
	flush()
	return out
}

func recordTaskToken(set map[string]bool, freq map[string]int, tok string) {
	tok = strings.ToLower(strings.TrimSpace(tok))
	if len(tok) < 3 || taskStopwords[tok] {
		return
	}
	set[tok] = true
	freq[tok]++
	if strings.HasSuffix(tok, "ies") && len(tok) > 4 {
		v := tok[:len(tok)-3] + "y"
		set[v] = true
		freq[v]++
	} else if strings.HasSuffix(tok, "s") && len(tok) > 3 {
		v := tok[:len(tok)-1]
		set[v] = true
		freq[v]++
	}
}

func looksCodeIdentifier(ident string) bool {
	hasLower := false
	for _, r := range ident {
		if unicode.IsLower(r) {
			hasLower = true
			break
		}
	}
	if !hasLower {
		return false
	}
	if strings.ContainsRune(ident, '_') {
		return true
	}
	for i, r := range ident {
		if i > 0 && unicode.IsUpper(r) {
			return true
		}
	}
	return false
}

func recordIdentParts(dst, idents map[string]bool, freq map[string]int, ident string) {
	for _, part := range splitIdentifierParts(ident) {
		if len(part) < 5 {
			continue
		}
		recordTaskToken(dst, freq, part)
	}
}

func addTextTokens(dst, idents map[string]bool, freq map[string]int, text string) {
	for _, w := range splitLowerWords(text) {
		recordTaskToken(dst, freq, w)
	}
	var cur []rune
	flushIdent := func() {
		if len(cur) == 0 {
			return
		}
		ident := string(cur)
		cur = cur[:0]
		if len(ident) < 3 {
			return
		}
		lower := strings.ToLower(ident)
		if looksCodeIdentifier(ident) {
			idents[lower] = true
		}
		recordTaskToken(dst, freq, lower)
		recordIdentParts(dst, idents, freq, ident)
	}
	for _, r := range text {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' && len(cur) > 0 {
			cur = append(cur, r)
			continue
		}
		flushIdent()
	}
	flushIdent()
}

func addBacktickTokens(primary, idents map[string]bool, freq map[string]int, span string) {
	span = strings.TrimSpace(span)
	if span == "" || strings.ContainsAny(span, "\n\r") || len(span) > 160 {
		return
	}
	words := splitLowerWords(span)
	if len(words) == 1 {
		w := words[0]
		recordTaskToken(primary, freq, w)
		if looksCodeIdentifier(span) {
			idents[strings.ToLower(span)] = true
			recordIdentParts(primary, idents, freq, span)
		}
		return
	}
	for _, chunk := range strings.FieldsFunc(span, func(r rune) bool {
		return unicode.IsSpace(r) || r == ',' || r == ';' || r == '|' || r == '&' || r == '(' || r == ')' || r == '[' || r == ']' || r == '{' || r == '}' || r == '<' || r == '>' || r == '"' || r == '\''
	}) {
		chunk = strings.TrimSpace(chunk)
		if chunk == "" {
			continue
		}
		if strings.HasPrefix(chunk, "--") && len(chunk) > 2 {
			recordTaskToken(primary, freq, strings.TrimLeft(chunk, "-"))
			continue
		}
		if strings.Contains(chunk, "/") && !strings.Contains(chunk, "://") && !strings.HasPrefix(chunk, "//") {
			for _, part := range strings.Split(chunk, "/") {
				part = strings.Trim(part, ".:`")
				recordTaskToken(primary, freq, part)
			}
			continue
		}
		if looksCodeIdentifier(chunk) {
			idents[strings.ToLower(chunk)] = true
			recordTaskToken(primary, freq, chunk)
			recordIdentParts(primary, idents, freq, chunk)
		}
	}
}

func extractTaskFeaturesDetailed(task string) (map[string]bool, map[string]bool, map[string]bool, map[string]int) {
	primary := map[string]bool{}
	body := map[string]bool{}
	idents := map[string]bool{}
	freq := map[string]int{}
	lines := strings.Split(task, "\n")
	title := ""
	for _, line := range lines {
		if strings.TrimSpace(line) != "" {
			title = line
			break
		}
	}
	if title != "" {
		addTextTokens(primary, idents, freq, title)
	}
	// Preserve explicit code-shaped terms, paths, and backticked tokens anywhere
	// in the task even when the body is long.
	for i := 0; i < len(task); i++ {
		if task[i] != '`' {
			continue
		}
		j := strings.IndexByte(task[i+1:], '`')
		if j < 0 {
			break
		}
		span := task[i+1 : i+1+j]
		addBacktickTokens(primary, idents, freq, span)
		i += j + 1
	}
	// Remaining lines feed only low-specificity body keywords (filtered later
	// against package term DF so common prose terms cannot flood localization).
	if title != "" {
		rest := strings.Replace(task, title, "", 1)
		addTextTokens(body, idents, freq, rest)
	} else {
		addTextTokens(body, idents, freq, task)
	}
	return primary, body, idents, freq
}

func extractTaskFeatures(task string) (map[string]bool, map[string]bool, map[string]int) {
	primary, body, idents, freq := extractTaskFeaturesDetailed(task)
	tokens := map[string]bool{}
	for t := range primary {
		tokens[t] = true
	}
	for t := range body {
		tokens[t] = true
	}
	return tokens, idents, freq
}

func normalizeTokenVariant(tok string) string {
	tok = strings.ToLower(tok)
	if strings.HasSuffix(tok, "ies") && len(tok) > 4 {
		return tok[:len(tok)-3] + "y"
	}
	if strings.HasSuffix(tok, "s") && len(tok) > 3 {
		return tok[:len(tok)-1]
	}
	return tok
}

func tokenMatchesExact(tokenSet map[string]bool, word string) bool {
	word = strings.ToLower(word)
	if tokenSet[word] {
		return true
	}
	return tokenSet[normalizeTokenVariant(word)]
}

func commonPrefixLen(a, b string) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	i := 0
	for i < n && a[i] == b[i] {
		i++
	}
	return i
}

func tokenPrefixMatch(tokenSet map[string]bool, word string) bool {
	word = strings.ToLower(word)
	if len(word) < 3 {
		return false
	}
	for tok := range tokenSet {
		if len(tok) < 3 {
			continue
		}
		if commonPrefixLen(tok, word) >= 3 {
			if strings.HasPrefix(word, tok) || strings.HasPrefix(tok, word) {
				return true
			}
		}
	}
	return false
}

func isToolingDir(dir string) bool {
	lower := strings.ToLower(cleanRepoPath(dir))
	for _, seg := range strings.Split(lower, "/") {
		switch seg {
		case "tools", "tool", "examples", "example", "scripts", "script", "hack", "benchmarks", "benchmark":
			return true
		}
	}
	return false
}

func segmentWeight(seg string, df map[string]int, total int) float64 {
	if total <= 0 {
		return 1
	}
	return 1 + math.Log(float64(total+1)/float64(df[seg]+1))
}

// localizeTaskPackages ranks Go package directories by explicit task path,
// identifier/package-name, and symbol signals. Noise files are excluded and
// low-relevance tail packages are pruned.
func localizeTaskPackages(cf *initproj.ContextFile, sf *initproj.SymbolsFile, task string) []packageScore {
	if cf == nil {
		return nil
	}
	allGoByDir := map[string][]string{}
	allGoSet := map[string]bool{}
	for _, f := range cf.Files {
		p := cleanRepoPath(f.Path)
		if !isGoFile(p) {
			continue
		}
		d := dirOf(p)
		allGoByDir[d] = append(allGoByDir[d], p)
		allGoSet[p] = true
	}
	if len(allGoByDir) == 0 {
		return nil
	}
	dirs := make([]string, 0, len(allGoByDir))
	for d := range allGoByDir {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)
	for d := range allGoByDir {
		allGoByDir[d] = sortedStrings(allGoByDir[d])
	}

	symbolsByFile := map[string][]state.Symbol{}
	if sf != nil {
		for _, s := range sf.Symbols {
			f := cleanRepoPath(s.File)
			if allGoSet[f] {
				symbolsByFile[f] = append(symbolsByFile[f], s)
			}
		}
	}

	termDF := map[string]int{}
	for _, d := range dirs {
		terms := map[string]bool{}
		for _, seg := range strings.Split(strings.ToLower(d), "/") {
			if seg != "" && seg != "." {
				terms[seg] = true
			}
		}
		for _, f := range allGoByDir[d] {
			for _, bt := range fileBasenameTokens(f) {
				if len(bt) >= 3 && !genericSymbolParts[bt] {
					terms[bt] = true
				}
			}
			for _, s := range symbolsByFile[f] {
				for _, part := range splitIdentifierParts(s.Name) {
					pl := strings.ToLower(part)
					if len(pl) >= 3 && !genericSymbolParts[pl] {
						terms[pl] = true
					}
				}
			}
		}
		for term := range terms {
			termDF[term]++
		}
	}
	primaryTokens, bodyTokens, identSet, freq := extractTaskFeaturesDetailed(task)
	taskLower := strings.ToLower(task)
	totalPkgs := len(dirs)
	tokenSet := map[string]bool{}
	for tok := range primaryTokens {
		tokenSet[tok] = true
	}
	_ = bodyTokens
	termWeight := func(term string) float64 {
		if totalPkgs <= 0 {
			return 1
		}
		df := termDF[term]
		if df < 1 {
			df = 1
		}
		return 1 + math.Log(float64(totalPkgs+1)/float64(df+1))
	}
	freqFactor := func(n int) float64 {
		if n <= 1 {
			return 1
		}
		f := 1 + math.Log(float64(n))/2
		if f > 2.5 {
			f = 2.5
		}
		return f
	}
	tokenFreq := func(match func(tok string) bool) int {
		best := 0
		for tok := range tokenSet {
			if match(tok) && freq[tok] > best {
				best = freq[tok]
			}
		}
		return best
	}

	var scores []packageScore
	for _, d := range dirs {
		files := allGoByDir[d]
		base := d
		if i := strings.LastIndex(base, "/"); i >= 0 {
			base = base[i+1:]
		}
		baseLower := strings.ToLower(base)
		score := 0.0
		strong := false
		explicitPath := false
		exactIdent := false
		baseMatched := false
		matchedTokens := map[string]bool{}

		// Explicit task path/subpath mention (e.g. pkg/cmd/repo/autolink).
		segs := strings.Split(d, "/")
		for start := 0; start < len(segs); start++ {
			suffix := strings.Join(segs[start:], "/")
			if len(suffix) < 4 || !strings.Contains(suffix, "/") {
				continue
			}
			if strings.Contains(taskLower, suffix) {
				score += 12
				strong = true
				explicitPath = true
				for _, part := range splitLowerWords(suffix) {
					matchedTokens[part] = true
				}
				break
			}
		}

		seenSeg := map[string]bool{}
		for _, segRaw := range segs {
			seg := strings.ToLower(segRaw)
			if seg == "" || seg == "." || seenSeg[seg] {
				continue
			}
			seenSeg[seg] = true
			w := termWeight(seg)
			segFreq := tokenFreq(func(tok string) bool {
				return tok == seg || normalizeTokenVariant(tok) == normalizeTokenVariant(seg)
			})
			ff := freqFactor(segFreq)
			if tokenMatchesExact(tokenSet, seg) {
				score += 1.5 * w * ff
				if seg == baseLower {
					score += 2.5 * w * ff
					baseMatched = true
				}
				strong = true
				matchedTokens[normalizeTokenVariant(seg)] = true
			} else if tokenPrefixMatch(tokenSet, seg) {
				pf := tokenFreq(func(tok string) bool {
					return len(tok) >= 3 && commonPrefixLen(tok, seg) >= 3 &&
						(strings.HasPrefix(seg, tok) || strings.HasPrefix(tok, seg))
				})
				pff := freqFactor(pf)
				score += 0.6 * w * pff
				if seg == baseLower {
					// A prefix match on the package directory name (logs -> logx)
					// is a strong package-name signal.
					score += 1.2 * w * pff
					strong = true
					baseMatched = true
				}
				matchedTokens[seg] = true
			}
		}

		seenBaseTok := map[string]bool{}
		for _, f := range files {
			for _, bt := range fileBasenameTokens(f) {
				if len(bt) < 3 || genericSymbolParts[bt] || seenBaseTok[bt] {
					continue
				}
				if tokenMatchesExact(tokenSet, bt) {
					seenBaseTok[bt] = true
					ff := freqFactor(tokenFreq(func(tok string) bool {
						return tok == bt || normalizeTokenVariant(tok) == normalizeTokenVariant(bt)
					}))
					score += 1.5 * termWeight(bt) * ff
					matchedTokens[bt] = true
					strong = true
				} else if tokenPrefixMatch(tokenSet, bt) {
					seenBaseTok[bt] = true
					pf := tokenFreq(func(tok string) bool {
						return len(tok) >= 3 && commonPrefixLen(tok, bt) >= 3 &&
							(strings.HasPrefix(bt, tok) || strings.HasPrefix(tok, bt))
					})
					score += 0.6 * termWeight(bt) * freqFactor(pf)
					matchedTokens[bt] = true
				}
			}
		}

		symTokenOcc := map[string]int{}
		for _, f := range files {
			for _, s := range symbolsByFile[f] {
				nameLower := strings.ToLower(s.Name)
				if len(nameLower) >= 4 && identSet[nameLower] {
					score += 8 * freqFactor(freq[nameLower])
					strong = true
					exactIdent = true
					matchedTokens[normalizeTokenVariant(nameLower)] = true
					symTokenOcc[nameLower]++
					continue
				}
				for _, part := range splitIdentifierParts(s.Name) {
					pl := strings.ToLower(part)
					if len(pl) < 3 || genericSymbolParts[pl] {
						continue
					}
					if tokenMatchesExact(tokenSet, pl) {
						matchedTokens[normalizeTokenVariant(pl)] = true
						symTokenOcc[pl]++
					}
				}
			}
		}
		distinctSymTokens := len(symTokenOcc)
		for tok, n := range symTokenOcc {
			capped := n
			if capped > 6 {
				capped = 6
			}
			tfreq := freq[tok]
			if tfreq == 0 {
				tfreq = freq[normalizeTokenVariant(tok)]
			}
			score += termWeight(tok) * (0.6 + 0.25*float64(capped)) * freqFactor(tfreq)
			if n >= 4 {
				strong = true
			}
		}
		if distinctSymTokens >= 2 {
			strong = true
		}
		if len(matchedTokens) == 0 {
			continue
		}
		if !explicitPath && isToolingDir(d) {
			score *= 0.35
		}
		scores = append(scores, packageScore{
			Dir:          d,
			Files:        files,
			Score:        score,
			Strong:       strong,
			ExplicitPath: explicitPath,
			ExactIdent:   exactIdent,
			BaseMatched:  baseMatched,
			Distinct:     len(matchedTokens),
		})
	}

	sort.Slice(scores, func(i, j int) bool {
		if scores[i].Score != scores[j].Score {
			return scores[i].Score > scores[j].Score
		}
		return scores[i].Dir < scores[j].Dir
	})
	var eligible []packageScore
	for _, s := range scores {
		if s.Strong && s.Score >= relevanceFloor {
			eligible = append(eligible, s)
		}
	}
	if len(eligible) == 0 {
		return nil
	}
	top := eligible[0].Score
	var pruned []packageScore
	for i, s := range eligible {
		if i > 0 && s.Score < top*relevanceTailRatio {
			continue
		}
		if i > 0 {
			genuine := s.ExplicitPath || s.Distinct >= 2 ||
				(s.BaseMatched && s.Score >= top*0.65)
			if !genuine || s.Score < top*0.6 {
				continue
			}
		}
		pruned = append(pruned, s)
		if len(pruned) >= maxRelevantPackages {
			break
		}
	}
	return pruned
}

func filesFromPackageScores(scores []packageScore, maxFiles int) []string {
	if maxFiles < 1 {
		maxFiles = defaultTaskMaxFiles
	}
	seen := map[string]bool{}
	var out []string
	for _, s := range scores {
		if len(out) > 0 && len(out)+len(s.Files) > maxFiles {
			break
		}
		for _, f := range s.Files {
			if !seen[f] {
				seen[f] = true
				out = append(out, f)
			}
		}
	}
	sort.Strings(out)
	return out
}

func packageHintsFromScores(scores []packageScore, limit int) []string {
	if limit < 1 {
		limit = maxSinglePkgHints
	}
	var out []string
	for _, s := range scores {
		if s.Dir == "" || s.Dir == "." {
			continue
		}
		out = append(out, s.Dir)
		if len(out) >= limit {
			break
		}
	}
	return out
}

func topPackageHintsFromFiles(files []string, limit int) []string {
	if limit < 1 {
		limit = maxSinglePkgHints
	}
	counts := map[string]int{}
	for _, f := range files {
		if !isCodeFile(f) {
			continue
		}
		counts[dirOf(f)]++
	}
	type pair struct {
		dir string
		n   int
	}
	var pairs []pair
	for d, n := range counts {
		if d == "." || d == "" {
			continue
		}
		pairs = append(pairs, pair{dir: d, n: n})
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].n != pairs[j].n {
			return pairs[i].n > pairs[j].n
		}
		return pairs[i].dir < pairs[j].dir
	})
	var out []string
	for _, p := range pairs {
		out = append(out, p.dir)
		if len(out) >= limit {
			break
		}
	}
	return out
}

type siblingSubsystem struct {
	ParentDir      string
	SiblingDirs    []string
	ParentIncluded bool
	ParentOutHub   bool
	Files          []string
}

// detectSiblingSubsystem recognizes a task-localized subsystem made of 2..4
// independent sibling Go packages under one parent package. The sibling
// packages must have low or zero direct cross-import coupling; a localized
// parent package that imports them becomes an out-hub, while a parent imported
// by the siblings becomes an in-hub. When the task explicitly names a new
// sibling package (for example a new subcommand in a backticked CLI example),
// a virtual sibling slice is synthesized from the existing sibling file layout
// up to the N<=4 Pareto cap.
func detectSiblingSubsystem(cf *initproj.ContextFile, sf *initproj.SymbolsFile, scores []packageScore, task ...string) (siblingSubsystem, bool) {
	if cf == nil || len(scores) < 2 {
		return siblingSubsystem{}, false
	}
	allGoByDir := map[string][]string{}
	for _, f := range cf.Files {
		p := cleanRepoPath(f.Path)
		if !isGoFile(p) {
			continue
		}
		d := dirOf(p)
		allGoByDir[d] = append(allGoByDir[d], p)
	}
	for d := range allGoByDir {
		allGoByDir[d] = sortedStrings(allGoByDir[d])
	}
	scoreDirs := map[string]bool{}
	scoreOrder := map[string]float64{}
	for _, s := range scores {
		if s.Dir == "" {
			continue
		}
		scoreDirs[s.Dir] = true
		if s.Score > scoreOrder[s.Dir] {
			scoreOrder[s.Dir] = s.Score
		}
	}
	byParent := map[string][]string{}
	for d := range scoreDirs {
		p := dirOf(d)
		if p == "" || p == "." || p == d {
			continue
		}
		byParent[p] = append(byParent[p], d)
	}
	var parents []string
	for p, children := range byParent {
		if len(children) < 2 {
			continue
		}
		allUnder := true
		for d := range scoreDirs {
			if d == p || dirOf(d) == p {
				continue
			}
			allUnder = false
			break
		}
		if allUnder {
			parents = append(parents, p)
		}
	}
	sort.Slice(parents, func(i, j int) bool {
		pi, pj := parents[i], parents[j]
		var si, sj float64
		for _, d := range byParent[pi] {
			si += scoreOrder[d]
		}
		for _, d := range byParent[pj] {
			sj += scoreOrder[d]
		}
		if si != sj {
			return si > sj
		}
		return pi < pj
	})

	dirEdge := map[string]map[string]int{}
	addDirEdge := func(from, to, rel string) {
		if from == "" || to == "" || rel == initproj.RelCoChange {
			return
		}
		if dirEdge[from] == nil {
			dirEdge[from] = map[string]int{}
		}
		dirEdge[from][to] += relationWeight(rel)
	}
	entityDir := func(id string) string {
		id = strings.TrimSpace(id)
		if strings.HasPrefix(id, "module:") {
			return cleanRepoPath(strings.TrimPrefix(id, "module:"))
		}
		if strings.HasPrefix(id, "file:") {
			id = strings.TrimPrefix(id, "file:")
		}
		p := cleanRepoPath(id)
		if p == "" {
			return ""
		}
		return dirOf(p)
	}
	for _, e := range cf.Edges {
		addDirEdge(entityDir(e.FromID), entityDir(e.ToID), e.Rel)
	}
	if sf != nil {
		for _, e := range sf.Edges {
			addDirEdge(dirOf(cleanRepoPath(e.FromFile)), dirOf(cleanRepoPath(e.ToFile)), e.Rel)
		}
	}

	for _, parent := range parents {
		children := append([]string(nil), byParent[parent]...)
		sort.Strings(children)
		if len(children) < 2 {
			continue
		}
		// Drop package-local shared dependencies imported by multiple siblings;
		// they are foundation hubs, not independent sibling work slices.
		inSources := map[string]map[string]bool{}
		for _, a := range children {
			for _, b := range children {
				if a == b || dirEdge[a][b] == 0 {
					continue
				}
				if inSources[b] == nil {
					inSources[b] = map[string]bool{}
				}
				inSources[b][a] = true
			}
		}
		var sibs []string
		for _, c := range children {
			if len(inSources[c]) >= 2 {
				continue
			}
			if len(allGoByDir[c]) == 0 {
				continue
			}
			sibs = append(sibs, c)
		}
		taskText := ""
		if len(task) > 0 {
			taskText = task[0]
		}
		existingSibs := append([]string(nil), sibs...)
		if len(sibs) < maxSiblingPackages {
			for _, nd := range inferMissingSiblingDirs(taskText, parent, allGoByDir) {
				if len(sibs) >= maxSiblingPackages {
					break
				}
				sibs = append(sibs, nd)
			}
		}
		if len(sibs) < 2 || len(sibs) > maxSiblingPackages {
			continue
		}
		internalW, crossW := 0, 0
		for _, a := range sibs {
			internalW += dirEdge[a][a]
			for _, b := range sibs {
				if a != b {
					crossW += dirEdge[a][b]
				}
			}
		}
		if crossW > 0 {
			total := crossW + internalW
			if total == 0 || float64(crossW)/float64(total) > sparseCutRatio {
				continue
			}
		}
		parentFiles := allGoByDir[parent]
		parentIncluded := false
		parentOut := false
		if scoreDirs[parent] && len(parentFiles) > 0 {
			parentOutW, parentInW := 0, 0
			for _, s := range sibs {
				parentOutW += dirEdge[parent][s]
				parentInW += dirEdge[s][parent]
			}
			if parentOutW > 0 || parentInW > 0 {
				parentIncluded = true
				parentOut = parentOutW >= parentInW
			}
		}
		var files []string
		sibSet := map[string]bool{}
		for _, s := range existingSibs {
			sibSet[s] = true
		}
		for _, s := range sibs {
			if len(allGoByDir[s]) > 0 {
				files = append(files, allGoByDir[s]...)
			} else if !sibSet[s] {
				files = append(files, inferredSiblingFiles(s, existingSibs, allGoByDir)...)
			}
		}
		if parentIncluded {
			files = append(files, parentFiles...)
		}
		files = sortedStrings(files)
		if len(files) == 0 {
			continue
		}
		return siblingSubsystem{
			ParentDir:      parent,
			SiblingDirs:    append([]string(nil), sibs...),
			ParentIncluded: parentIncluded,
			ParentOutHub:   parentOut,
			Files:          files,
		}, true
	}
	return siblingSubsystem{}, false
}

// inferMissingSiblingDirs finds a missing direct child package named by the
// task in a backticked command example right after the parent package name,
// e.g. `gh repo autolink delete <id>` -> pkg/cmd/repo/autolink/delete.
func inferMissingSiblingDirs(task, parentDir string, allGoByDir map[string][]string) []string {
	task = strings.TrimSpace(task)
	if task == "" || parentDir == "" {
		return nil
	}
	parentBase := strings.ToLower(filepath.Base(parentDir))
	if parentBase == "" || parentBase == "." || parentBase == "/" {
		return nil
	}
	var spans []string
	for i := 0; i < len(task); i++ {
		if task[i] != '`' {
			continue
		}
		j := strings.IndexByte(task[i+1:], '`')
		if j < 0 {
			break
		}
		spans = append(spans, task[i+1:i+1+j])
		i += j + 1
	}
	seen := map[string]bool{}
	var out []string
	for _, span := range spans {
		fields := strings.FieldsFunc(span, func(r rune) bool {
			switch r {
			case ' ', '\t', '\n', '\r', ',', ';', '|', '&', '(', ')', '[', ']', '{', '}', '<', '>', '\'', '"':
				return true
			}
			return false
		})
		for i := 0; i+1 < len(fields); i++ {
			tok := strings.ToLower(strings.Trim(fields[i], ".:/`"))
			if tok != parentBase {
				continue
			}
			cand := strings.ToLower(strings.Trim(fields[i+1], ".:/`"))
			if !isPlausibleSiblingName(cand) || seen[cand] {
				continue
			}
			dir := parentDir + "/" + cand
			if len(allGoByDir[dir]) > 0 {
				continue
			}
			seen[cand] = true
			out = append(out, dir)
			break
		}
	}
	return out
}

func isPlausibleSiblingName(name string) bool {
	if len(name) < 2 || len(name) > 24 {
		return false
	}
	if taskStopwords[name] || genericSymbolParts[name] {
		return false
	}
	switch name {
	case "help", "repo", "command", "subcommand", "flag", "flags", "arg", "args",
		"option", "options", "reference", "references", "example", "examples",
		"bin", "gh", "api", "cli", "http", "https", "usage", "exit":
		return false
	}
	for i, r := range name {
		if r >= 'a' && r <= 'z' {
			continue
		}
		if i > 0 && (r >= '0' && r <= '9' || r == '_' || r == '-') {
			continue
		}
		return false
	}
	return true
}

func inferredSiblingFiles(newDir string, existingSibs []string, allGoByDir map[string][]string) []string {
	newBase := filepath.Base(newDir)
	common := map[string]int{}
	fileSet := map[string]bool{}
	for _, sib := range existingSibs {
		sibBase := filepath.Base(sib)
		for _, f := range allGoByDir[sib] {
			b := filepath.Base(f)
			var nb string
			if strings.Contains(b, sibBase) {
				nb = strings.ReplaceAll(b, sibBase, newBase)
			} else {
				common[b]++
				continue
			}
			if nb != "" {
				fileSet[newDir+"/"+nb] = true
			}
		}
	}
	for b, n := range common {
		if n >= 2 && b != "" {
			fileSet[newDir+"/"+b] = true
		}
	}
	if len(fileSet) == 0 {
		fileSet[newDir+"/"+newBase+".go"] = true
	}
	out := make([]string, 0, len(fileSet))
	for f := range fileSet {
		out = append(out, f)
	}
	sort.Strings(out)
	if len(out) > 8 {
		out = out[:8]
	}
	return out
}

func packageScoresForCandidateDirs(cf *initproj.ContextFile, sf *initproj.SymbolsFile, task string, candidates []string) []packageScore {
	relevant := localizeTaskPackages(cf, sf, task)
	if len(relevant) == 0 {
		return nil
	}
	candDirs := map[string]bool{}
	for _, f := range candidates {
		candDirs[dirOf(f)] = true
	}
	var out []packageScore
	for _, s := range relevant {
		if candDirs[s.Dir] {
			out = append(out, s)
		}
	}
	return out
}
