package compiler

import (
	"strings"
	"testing"

	"github.com/aminmortezaie/contextcompiler/internal/state"
)

func TestKeywordPathHitBeatsBodyHit(t *testing.T) {
	c := TaskContract{Keywords: []string{"job"}}
	weights := keywordWeights([]state.Entity{
		{ID: "file:web/job_posting.html", Title: "web/job_posting.html"},
		{ID: "file:core/db.py", Title: "core/db.py", Text: strings.Repeat("job ", 20)},
	}, c.Keywords)

	pathScore, _ := keywordScore(state.Entity{ID: "file:web/job_posting.html"}, c, weights)
	bodyScore, _ := keywordScore(state.Entity{ID: "file:core/db.py", Text: strings.Repeat("job ", 20)}, c, weights)
	if pathScore <= bodyScore {
		t.Fatalf("path score %v should beat body score %v", pathScore, bodyScore)
	}
}

func TestKeywordIDFDownweightsCommon(t *testing.T) {
	ents := []state.Entity{
		{ID: "a", Text: "job job grid"},
		{ID: "b", Text: "job job other"},
		{ID: "c", Text: "job job more"},
		{ID: "d", Text: "grid gutters"},
	}
	w := keywordWeights(ents, []string{"job", "gutters"})
	if w["gutters"] <= w["job"] {
		t.Fatalf("rare keyword weight %v should exceed common %v", w["gutters"], w["job"])
	}
}

func TestKeywordBodyContributionCapped(t *testing.T) {
	kws := []string{"alpha", "bravo", "charlie", "delta", "echo", "foxtrot", "golf", "hotel"}
	e := state.Entity{ID: "file:core/db.py", Text: strings.Join(kws, " ")}
	weights := keywordWeights([]state.Entity{e}, kws)
	score, hits := keywordScore(e, TaskContract{Keywords: kws}, weights)
	if hits != len(kws) {
		t.Fatalf("hits = %d, want %d", hits, len(kws))
	}
	if score > keywordBodyCap {
		t.Fatalf("body-only score %v exceeds cap %v", score, keywordBodyCap)
	}
}

func TestKeywordPathContributionCapped(t *testing.T) {
	kws := []string{"alpha", "bravo", "charlie", "delta", "echo"}
	e := state.Entity{ID: "file:alpha/bravo/charlie/delta/echo.go"}
	weights := keywordWeights([]state.Entity{e}, kws)
	score, _ := keywordScore(e, TaskContract{Keywords: kws}, weights)
	if score > keywordTotalCap {
		t.Fatalf("path score %v exceeds total cap %v", score, keywordTotalCap)
	}
}

func TestPathTokensSplitCamelCase(t *testing.T) {
	got := pathTokens("static/js/boardJS.css")
	want := map[string]bool{"static": true, "board": true, "css": true}
	for _, tok := range got {
		if !want[tok] {
			t.Fatalf("unexpected token %q in %v", tok, got)
		}
		delete(want, tok)
	}
	if len(want) != 0 {
		t.Fatalf("missing tokens %v in %v", want, got)
	}
}
