package compiler

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/aminmortezaie/contextcompiler/internal/state"
	"github.com/aminmortezaie/contextcompiler/internal/tokens"
)

var docHeaderRe = regexp.MustCompile(`(?m)^\[document:[^\]]*\]`)

// packedDocBlocks splits packed text at intact document headers.
func packedDocBlocks(text string) []string {
	locs := docHeaderRe.FindAllStringIndex(text, -1)
	out := make([]string, 0, len(locs))
	for i, loc := range locs {
		end := len(text)
		if i+1 < len(locs) {
			end = locs[i+1][0]
		}
		out = append(out, text[loc[0]:end])
	}
	return out
}

func docEntity(id, text string) state.Entity {
	return state.Entity{ID: id, Kind: state.KindDocument, Title: id, Text: text}
}

func TestTruncateCandKeepsHeaderIntact(t *testing.T) {
	header := "[document:file:homepage/components/ui/Button.tsx] homepage/components/ui/Button.tsx"
	body := strings.Repeat("const label = \"primary\";\n", 200)
	c := packCand{text: header + "\n" + body, tok: tokens.Estimate(header + "\n" + body)}

	for _, maxTok := range []int{1, 2, 5, 10, 40, 200} {
		got := truncateCand(c, maxTok)
		if !strings.HasPrefix(got.text, header+"\n") {
			t.Fatalf("maxTok=%d broke the header: %q", maxTok, got.text)
		}
		// A second, harsher shrink must still preserve the header (guards the
		// old repeated-shrink path that produced "[doc" fragments).
		again := truncateCand(got, 1)
		if !strings.HasPrefix(again.text, header+"\n") {
			t.Fatalf("maxTok=%d second shrink broke the header: %q", maxTok, again.text)
		}
	}
}

func TestBudgetPackTopFileFloor(t *testing.T) {
	const budget = 2000
	top := docEntity("file:src/top.go", strings.Repeat("top line content here\n", 200))
	ranked := []scoredEnt{{e: top, score: 100, kwHits: 1}}
	for i := 0; i < 20; i++ {
		e := docEntity(fmt.Sprintf("file:src/filler%02d.go", i), strings.Repeat("filler line\n", 20))
		ranked = append(ranked, scoredEnt{e: e, score: 10 - float64(i), kwHits: 1})
	}

	res := budgetPack(ranked, nil, nil, budget, false)
	blocks := packedDocBlocks(res.text)
	if len(blocks) == 0 {
		t.Fatal("nothing packed")
	}
	if !strings.HasPrefix(blocks[0], "[document:file:src/top.go]") {
		t.Fatalf("top file is not the first packed block: %q", blocks[0][:80])
	}
	if got := tokens.Estimate(blocks[0]); got < 150 {
		t.Fatalf("top file got only %d tokens, want >=150", got)
	}
}

func TestBudgetPackTopReserveFileNotDropped(t *testing.T) {
	const budget = 2000
	// A top-ranked frontend file has no keyword hit, so it is not a reserve
	// must-keep. It must still be packed first at full floor, not summarised
	// below the floor or dropped by the min-size rule.
	top := docEntity("file:web/components/Top.tsx", strings.Repeat("top line content\n", 300))
	ranked := []scoredEnt{{e: top, score: 100, kwHits: 0}}
	for i := 0; i < 20; i++ {
		e := docEntity(fmt.Sprintf("file:src/filler%02d.go", i), strings.Repeat("filler line\n", 20))
		ranked = append(ranked, scoredEnt{e: e, score: 10 - float64(i), kwHits: 1})
	}

	res := budgetPack(ranked, nil, nil, budget, false)
	blocks := packedDocBlocks(res.text)
	if len(blocks) == 0 || !strings.HasPrefix(blocks[0], "[document:file:web/components/Top.tsx]") {
		t.Fatalf("top reserve file is not the first packed block: %v", blocks)
	}
	if got := tokens.Estimate(blocks[0]); got < 150 {
		t.Fatalf("top reserve file got only %d tokens, want >=150", got)
	}
}

func TestBudgetPackNoItemBelowMinimum(t *testing.T) {
	const budget = 2000
	ranked := []scoredEnt{
		{e: docEntity("file:src/primary.go", strings.Repeat("primary line\n", 150)), score: 100, kwHits: 1},
	}
	// Near-empty micro files must be skipped, not packed as stubs.
	for i := 0; i < 10; i++ {
		e := docEntity(fmt.Sprintf("file:src/tiny%02d.go", i), "x")
		ranked = append(ranked, scoredEnt{e: e, score: 50 - float64(i), kwHits: 1})
	}
	// Medium files should be kept at or above the minimum size. Enough of them
	// are supplied that the pack is contended and the sparse fallback that
	// rescues tiny files for otherwise-empty packs does not kick in.
	for i := 0; i < 15; i++ {
		e := docEntity(fmt.Sprintf("file:src/medium%02d.go", i), strings.Repeat("medium line\n", 10))
		ranked = append(ranked, scoredEnt{e: e, score: 40 - float64(i), kwHits: 1})
	}

	res := budgetPack(ranked, nil, nil, budget, false)
	blocks := packedDocBlocks(res.text)
	if len(blocks) != len(res.selected) {
		t.Fatalf("parsed %d intact blocks for %d selected items (broken headers?)", len(blocks), len(res.selected))
	}
	for _, b := range blocks {
		if got := tokens.Estimate(b); got < minFileItemTokens {
			t.Fatalf("packed item is below the %d-token minimum (%d): %q", minFileItemTokens, got, b)
		}
	}
}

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
