package compiler

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/aminmortezaie/contextcompiler/internal/state"
	"github.com/aminmortezaie/contextcompiler/internal/tokens"
)

type sliceContext struct {
	repoRoot string
	keywords []string
	byFile   map[string][]state.Symbol
}

func newSliceContext(repoRoot string, keywords []string, symbols []state.Symbol) sliceContext {
	if repoRoot == "" || len(symbols) == 0 {
		return sliceContext{}
	}
	byFile := make(map[string][]state.Symbol)
	for _, s := range symbols {
		if s.File != "" && s.StartLine > 0 && s.EndLine >= s.StartLine {
			byFile[s.File] = append(byFile[s.File], s)
		}
	}
	return sliceContext{
		repoRoot: repoRoot,
		keywords: normalizeSliceKeywords(keywords),
		byFile:   byFile,
	}
}

func (sc sliceContext) enabled() bool {
	return sc.repoRoot != "" && len(sc.byFile) > 0
}

// ExtractSymbolSlices reads relPath under repoRoot and returns compact slices
// of the CBM symbols in that file that best match keywords, within maxTokens.
// Returns "" if no symbols exist, the file cannot be read, or nothing fits.
func ExtractSymbolSlices(repoRoot, relPath string, keywords []string, fileSymbols []state.Symbol, maxTokens int) string {
	if repoRoot == "" || relPath == "" || len(fileSymbols) == 0 || maxTokens <= 0 {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(relPath)))
	if err != nil {
		return ""
	}
	src := strings.ReplaceAll(string(data), "\r\n", "\n")
	lines := strings.Split(src, "\n")
	if len(lines) == 0 {
		return ""
	}

	kws := normalizeSliceKeywords(keywords)
	type rankedSym struct {
		sym   state.Symbol
		score float64
	}
	ranked := make([]rankedSym, 0, len(fileSymbols))
	for _, s := range fileSymbols {
		if s.StartLine <= 0 || s.EndLine < s.StartLine || s.StartLine > len(lines) {
			continue
		}
		ranked = append(ranked, rankedSym{
			sym:   s,
			score: scoreSymbol(s, lines, kws),
		})
	}
	if len(ranked) == 0 {
		return ""
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].score != ranked[j].score {
			return ranked[i].score > ranked[j].score
		}
		return ranked[i].sym.StartLine < ranked[j].sym.StartLine
	})

	// Keep matched symbols first; if none matched keywords, fall back to the
	// first 2 symbols in the file so we still emit real signatures/code.
	chosen := make([]state.Symbol, 0, 4)
	for _, r := range ranked {
		if r.score > 0 {
			chosen = append(chosen, r.sym)
			if len(chosen) >= 4 {
				break
			}
		}
	}
	if len(chosen) == 0 {
		for i := 0; i < len(ranked) && i < 2; i++ {
			chosen = append(chosen, ranked[i].sym)
		}
	}

	var out strings.Builder
	remaining := maxTokens
	for _, sym := range chosen {
		if remaining < 10 {
			break
		}
		block := renderSymbolSlice(sym, lines, kws, remaining)
		if block == "" {
			continue
		}
		if out.Len() > 0 {
			out.WriteByte('\n')
		}
		out.WriteString(block)
		remaining = maxTokens - tokens.Estimate(out.String())
	}
	return strings.TrimSpace(out.String())
}

func normalizeSliceKeywords(keywords []string) []string {
	seen := make(map[string]bool, len(keywords))
	out := make([]string, 0, len(keywords))
	for _, kw := range keywords {
		w := strings.ToLower(strings.TrimSpace(kw))
		if len(w) < 2 || seen[w] {
			continue
		}
		seen[w] = true
		out = append(out, w)
	}
	return out
}

func scoreSymbol(sym state.Symbol, lines []string, kws []string) float64 {
	if len(kws) == 0 {
		return 0
	}
	nameLow := strings.ToLower(sym.Name)
	nameToks := make(map[string]bool)
	for _, part := range strings.FieldsFunc(sym.Name, func(r rune) bool {
		return r == '_' || r == '-' || r == '.' || r == ':'
	}) {
		for _, seg := range splitCamel(part) {
			if len(seg) >= 2 {
				nameToks[strings.ToLower(seg)] = true
			}
		}
	}
	score := 0.0
	for _, kw := range kws {
		if nameToks[kw] {
			score += 3.0
		} else if strings.Contains(nameLow, kw) {
			score += 1.5
		}
	}
	start := sym.StartLine - 1
	end := sym.EndLine
	if end > len(lines) {
		end = len(lines)
	}
	// Cap body scan to first 120 lines of a symbol for speed.
	if end-start > 120 {
		end = start + 120
	}
	body := strings.ToLower(strings.Join(lines[start:end], "\n"))
	for _, kw := range kws {
		if strings.Contains(body, kw) {
			score += 1.0
		}
	}
	return score
}

func renderSymbolSlice(sym state.Symbol, lines []string, kws []string, maxTokens int) string {
	start := sym.StartLine - 1
	end := sym.EndLine
	if start < 0 {
		start = 0
	}
	if end > len(lines) {
		end = len(lines)
	}
	if start >= end {
		return ""
	}
	header := fmt.Sprintf("// %s %s (L%d-L%d)", sym.Kind, sym.Name, sym.StartLine, end)
	if tokens.Estimate(header) >= maxTokens {
		return ""
	}

	// Fast path: whole symbol fits inside maxTokens.
	full := header + "\n" + strings.Join(lines[start:end], "\n")
	if tokens.Estimate(full) <= maxTokens {
		return full
	}

	// Otherwise keep the signature (first 2 lines) plus keyword-matching lines
	// inside the symbol body, bounded strictly to maxTokens.
	var b strings.Builder
	b.WriteString(header)
	sigEnd := start + 2
	if sigEnd > end {
		sigEnd = end
	}
	added := make(map[int]bool, end-start)
	appendLine := func(idx int) bool {
		if added[idx] {
			return true
		}
		cand := "\n" + lines[idx]
		if tokens.Estimate(b.String()+cand) > maxTokens {
			return false
		}
		b.WriteString(cand)
		added[idx] = true
		return true
	}
	for i := start; i < sigEnd; i++ {
		if !appendLine(i) {
			break
		}
	}
	for i := sigEnd; i < end; i++ {
		if lineMatchesAny(lines[i], kws) {
			if !appendLine(i) {
				break
			}
		}
	}
	// If no body lines matched keywords, fill sequentially from sigEnd.
	for i := sigEnd; i < end; i++ {
		if !appendLine(i) {
			break
		}
	}
	if len(added) == 0 {
		return ""
	}
	return b.String()
}

func lineMatchesAny(line string, kws []string) bool {
	if len(kws) == 0 {
		return false
	}
	low := strings.ToLower(line)
	for _, kw := range kws {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}
