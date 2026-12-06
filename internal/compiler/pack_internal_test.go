package compiler

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/aminmortezaie/contextcompiler/internal/state"
	"github.com/aminmortezaie/contextcompiler/internal/tokens"
)

func reserveCand(id string, score float64, kwHits, tok int) packCand {
	return packCand{
		scoredEnt: scoredEnt{e: state.Entity{ID: id}, score: score, kwHits: kwHits},
		tok:       tok,
		density:   score / float64(tok),
		kind:      "node",
	}
}

func TestSelectReserveMustKeepByScorePerClass(t *testing.T) {
	reserved := []packCand{
		// test class: highest scores win even when density is lowest.
		reserveCand("file:tests/test_a.py", 1, 1, 100),
		reserveCand("file:tests/test_b.py", 9, 1, 1000),
		reserveCand("file:tests/test_c.py", 5, 0, 1), // no keyword hit
		// each frontend flavour has its own quota.
		reserveCand("file:web/a.css", 2, 1, 100),
		reserveCand("file:web/b.css", 7, 1, 1000),
		reserveCand("file:web/c.css", 3, 1, 100),
		reserveCand("file:web/d.html", 3, 0, 1), // no keyword hit
		reserveCand("file:web/templates/page.html", 4, 1, 100),
		reserveCand("file:static/c.js", 8, 1, 1000),
		// unrelated classes are never selected.
		reserveCand("file:src/main.py", 20, 1, 1),
	}

	got := selectReserveMustKeep(reserved, 2)
	ids := make(map[string]bool, len(got))
	for _, c := range got {
		ids[c.e.ID] = true
	}

	want := []string{
		"file:tests/test_b.py", "file:tests/test_a.py",
		"file:web/b.css", "file:web/c.css",
		"file:web/templates/page.html",
		"file:static/c.js",
	}
	if len(got) != len(want) {
		t.Fatalf("selected %d reserve candidates, want %d: %v", len(got), len(want), ids)
	}
	for _, id := range want {
		if !ids[id] {
			t.Fatalf("missing %s from reserve selection: %v", id, ids)
		}
	}
	for _, bad := range []string{"file:tests/test_c.py", "file:web/d.html", "file:src/main.py"} {
		if ids[bad] {
			t.Fatalf("selected no-keyword/non-reserve file %s: %v", bad, ids)
		}
	}
}

func TestBudgetPackNeverExceedsBudgetWithLargeFirstNode(t *testing.T) {
	const tokenBudget = 640
	src := state.Entity{ID: "file:src/main.py", Kind: state.KindDocument}
	// Fill the first normal node to just under the whole budget so phase 1
	// keeps it via the used == 0 escape, leaving almost no room for the
	// guaranteed reserve file that follows.
	bodyLen := (tokenBudget-10)*tokens.CharsPerToken - len(src.PackText())
	src.Text = strings.Repeat("x", bodyLen)
	test := state.Entity{
		ID:   "file:tests/test_main.py",
		Kind: state.KindDocument,
		Text: strings.Repeat("y", tokens.CharsPerToken*400),
	}
	ranked := []scoredEnt{
		{e: src, score: 100, kwHits: 1},
		{e: test, score: 5, kwHits: 1},
	}

	res := budgetPack(ranked, nil, nil, tokenBudget, false)
	if got := tokens.Estimate(res.text); got > tokenBudget {
		t.Fatalf("packed tokens %d exceed budget %d", got, tokenBudget)
	}
}

func TestTruncateCandKeepsValidUTF8(t *testing.T) {
	text := strings.Repeat("日", 100)
	c := packCand{text: text, tok: tokens.Estimate(text)}
	got := truncateCand(c, 2) // byte limit 8 falls inside the third rune.
	if !utf8.ValidString(got.text) {
		t.Fatalf("truncated text is not valid UTF-8: %q", got.text)
	}
	if len(got.text) == 0 || len(got.text) >= len(text) {
		t.Fatalf("unexpected truncated length %d (original %d)", len(got.text), len(text))
	}

	wide := packCand{text: strings.Repeat("😀", 50), tok: 200}
	got = truncateCand(wide, 1) // byte limit 4 falls inside the first rune.
	if !utf8.ValidString(got.text) {
		t.Fatalf("truncated wide text is not valid UTF-8: %q", got.text)
	}
}

func TestBudgetPackTruncatesGuaranteedReserve(t *testing.T) {
	body := strings.Repeat("x", tokens.CharsPerToken*400)
	css := state.Entity{ID: "file:static/big.css", Kind: state.KindDocument, Title: "file:static/big.css", Text: body}
	source := state.Entity{ID: "file:src/main.py", Kind: state.KindDocument, Title: "file:src/main.py", Text: "source"}
	ranked := []scoredEnt{
		{e: source, score: 10, kwHits: 1},
		{e: css, score: 3.5, kwHits: 1},
	}

	res := budgetPack(ranked, nil, nil, 640, false)
	selected := make(map[string]bool, len(res.selected))
	for _, id := range res.selected {
		selected[id] = true
	}
	if !selected[css.ID] {
		t.Fatalf("low-density keyword-hit reserve file was dropped: %v", res.selected)
	}
	if len(res.text) >= len(body) {
		t.Fatalf("reserve file was not truncated: packed %d chars, body %d chars", len(res.text), len(body))
	}
}
