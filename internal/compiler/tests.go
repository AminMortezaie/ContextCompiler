package compiler

import (
	"strings"

	"github.com/aminmortezaie/contextcompiler/internal/state"
)

// relatedTestCandidates pairs each retrieved source file with the test file
// that covers it and returns compact, signature-only packing candidates.
// Matching is stem based so the conventional schemes are covered without
// source parsing: tests/**/test_<feature>*.py, <feature>_test.go, and
// <feature>.test.ts|js (plus spec variants). A test already retrieved by the
// ranker is left untouched; only missing partners are added.
func relatedTestCandidates(sources []scoredEnt, allowed []state.Entity) []scoredEnt {
	present := make(map[string]bool, len(sources))
	var srcs []scoredEnt
	for _, s := range sources {
		if s.e.ID == "" || present[s.e.ID] {
			continue
		}
		present[s.e.ID] = true
		p := entityFilePath(s.e)
		if p == "" || isTestPath(p) {
			continue
		}
		if strings.TrimSpace(sourceStem(p)) == "" {
			continue
		}
		srcs = append(srcs, s)
	}
	if len(srcs) == 0 {
		return nil
	}

	type testFile struct {
		e    state.Entity
		stem string
	}
	var tests []testFile
	for _, e := range allowed {
		p := entityFilePath(e)
		if !strings.HasPrefix(e.ID, "file:") || !isTestPath(p) {
			continue
		}
		if present[e.ID] {
			continue
		}
		tests = append(tests, testFile{e: e, stem: strings.ToLower(testStem(p))})
	}
	if len(tests) == 0 {
		return nil
	}

	seen := make(map[string]bool, len(tests))
	var out []scoredEnt
	for _, s := range srcs {
		srcStem := strings.ToLower(sourceStem(entityFilePath(s.e)))
		best := -1
		bestRank := 0
		for i, t := range tests {
			if seen[t.e.ID] {
				continue
			}
			rank := stemMatchRank(srcStem, t.stem)
			if rank == 0 {
				continue
			}
			if best < 0 || rank > bestRank || (rank == bestRank && t.e.ID < tests[best].e.ID) {
				best, bestRank = i, rank
			}
		}
		if best < 0 {
			continue
		}
		test := tests[best]
		seen[test.e.ID] = true
		out = append(out, scoredEnt{
			e:      signatureOnly(test.e),
			score:  s.score * 0.85,
			source: SourceExpand,
			reason: "test-pair:" + entityFilePath(s.e),
			kwHits: 1,
		})
	}
	return out
}

// stemMatchRank scores how well a test stem covers a source stem. Exact and
// prefix matches rank highest; otherwise a shared underscore-separated word
// is enough (e.g. test_alpha_helpers.py for alpha.py).
func stemMatchRank(srcStem, testStem string) int {
	if srcStem == "" || testStem == "" {
		return 0
	}
	if srcStem == testStem {
		return 3
	}
	if strings.HasPrefix(testStem, srcStem+"_") || strings.HasPrefix(srcStem, testStem+"_") {
		return 2
	}
	for _, part := range strings.Split(testStem, "_") {
		if part == srcStem {
			return 1
		}
	}
	return 0
}

// signatureOnly keeps a single representative line so paired tests consume a
// compact slice of the budget instead of their full head text.
func signatureOnly(e state.Entity) state.Entity {
	text := strings.TrimSpace(e.Text)
	if text == "" {
		e.Text = ""
		return e
	}
	chosen := ""
	for _, line := range strings.Split(text, "\n") {
		t := strings.TrimSpace(line)
		if t == "" {
			continue
		}
		if chosen == "" {
			chosen = t
		}
		low := strings.ToLower(t)
		if strings.Contains(low, "def test") || strings.Contains(low, "func test") ||
			strings.Contains(low, "test(") || strings.Contains(low, "it(") ||
			strings.Contains(low, "describe(") {
			chosen = t
			break
		}
	}
	e.Text = truncateSignature(chosen, 160)
	return e
}

func truncateSignature(s string, max int) string {
	if max < 1 {
		return ""
	}
	rs := []rune(s)
	if len(rs) <= max {
		return s
	}
	return string(rs[:max])
}
