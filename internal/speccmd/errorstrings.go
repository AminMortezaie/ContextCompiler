package speccmd

import (
	"path/filepath"
	"regexp"
	"strings"

	"github.com/aminmortezaie/contextcompiler/internal/initproj"
)

const errorStringSeedBoost = 50.0

var (
	errorPlaceholderRe = regexp.MustCompile(`\$\{[^}]*\}|\{[^}]*\}|%[-+#0-9.]*[a-zA-Z]`)
	errorWordRe        = regexp.MustCompile(`[a-z0-9]+`)
)

var errorMatchStopWords = map[string]bool{
	"the": true, "and": true, "for": true, "with": true, "from": true,
	"that": true, "this": true, "are": true, "was": true, "not": true,
	"has": true, "have": true, "can": true, "fail": true, "failed": true,
	"error": true,
}

// errorStringMatchScore returns > 0 when the task strongly matches one of the
// file's indexed diagnostic/error string literals. Format placeholders are
// stripped before tokenization so templates match runtime error messages.
func errorStringMatchScore(task string, errorStrings []string) float64 {
	taskSeq := errorTokenSequence(task)
	taskRaw := errorRawTokenSequence(task)
	if len(taskSeq) == 0 || len(errorStrings) == 0 {
		return 0
	}
	taskSet := make(map[string]bool, len(taskSeq))
	for _, tok := range taskSeq {
		taskSet[tok] = true
	}
	best := 0.0
	for _, raw := range errorStrings {
		litSeq := errorTokenSequence(raw)
		if len(litSeq) == 0 {
			continue
		}
		seen := make(map[string]bool, len(litSeq))
		uniq := make([]string, 0, len(litSeq))
		for _, tok := range litSeq {
			if !seen[tok] {
				seen[tok] = true
				uniq = append(uniq, tok)
			}
		}
		matched := 0
		for _, tok := range uniq {
			if taskSet[tok] {
				matched++
			}
		}
		total := len(uniq)
		strong := false
		if total == 2 {
			strong = matched == 2 && adjacentTokensInOrder(taskRaw, uniq)
		} else if total >= 3 && matched >= 3 {
			strong = float64(matched)/float64(total) >= 0.5
		}
		if !strong {
			continue
		}
		score := float64(matched) * float64(matched) / float64(total)
		if score > best {
			best = score
		}
	}
	return best
}

func errorTokenSequence(s string) []string {
	raw := errorRawTokenSequence(s)
	out := make([]string, 0, len(raw))
	for _, tok := range raw {
		if errorMatchStopWords[tok] {
			continue
		}
		out = append(out, tok)
	}
	return out
}

func errorRawTokenSequence(s string) []string {
	low := strings.ToLower(s)
	low = errorPlaceholderRe.ReplaceAllString(low, " ")
	return errorWordRe.FindAllString(low, -1)
}

func adjacentTokensInOrder(taskSeq, pair []string) bool {
	if len(pair) != 2 || len(taskSeq) < 2 {
		return false
	}
	for i := 0; i+1 < len(taskSeq); i++ {
		if taskSeq[i] == pair[0] && taskSeq[i+1] == pair[1] {
			return true
		}
	}
	return false
}

func collectErrorStrings(cf *initproj.ContextFile) map[string][]string {
	if cf == nil {
		return nil
	}
	out := make(map[string][]string)
	for _, fi := range cf.Files {
		if len(fi.ErrorStrings) == 0 {
			continue
		}
		rel := filepath.ToSlash(fi.Path)
		if rel == "" {
			continue
		}
		out[rel] = append([]string(nil), fi.ErrorStrings...)
	}
	return out
}

func errorMatchedSourceFiles(task string, errorStringsByFile map[string][]string, srcSet map[string]bool) []string {
	if len(errorStringsByFile) == 0 {
		return nil
	}
	scores := make(map[string]float64)
	for rel, strs := range errorStringsByFile {
		rel = filepath.ToSlash(rel)
		if srcSet != nil && !srcSet[rel] {
			continue
		}
		if s := errorStringMatchScore(task, strs); s > 0 {
			scores[rel] = s
		}
	}
	if len(scores) == 0 {
		return nil
	}
	return topScoredKeys(scores, len(scores))
}

func injectErrorMatchedSources(matched, pool []string, capN int) []string {
	if len(matched) == 0 {
		return pool
	}
	out := make([]string, 0, len(pool)+len(matched))
	seen := make(map[string]bool, len(pool)+len(matched))
	add := func(f string) {
		if f == "" || seen[f] {
			return
		}
		seen[f] = true
		out = append(out, f)
	}
	for _, f := range matched {
		add(f)
		if capN > 0 && len(out) >= capN {
			break
		}
	}
	for _, f := range pool {
		add(f)
	}
	if capN > 0 && len(out) > capN {
		out = out[:capN]
	}
	return out
}
