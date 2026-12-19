package initproj

import (
	"bytes"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/aminmortezaie/contextcompiler/internal/memory"
	"github.com/aminmortezaie/contextcompiler/internal/state"
)

// Graph relation names emitted by initproj. memory treats unknown rels as related.
const (
	RelImports  = "imports"
	RelCalls    = "calls"
	RelTests    = "tests"
	RelCoChange = "co_change"
)

// BuildGraph turns scanned files and parsed imports into entities and edges.
func BuildGraph(root string, scan *ScanResult, imports map[string][]string) ([]state.Entity, []memory.Edge) {
	root = filepath.Clean(root)
	entities := make([]state.Entity, 0, len(scan.Files)+len(scan.Modules)+1)
	moduleIDs := make([]string, 0, len(scan.Modules))
	var totalTokens int

	for _, m := range scan.Modules {
		id := moduleEntityID(m.Dir)
		moduleIDs = append(moduleIDs, id)
		totalTokens += m.Tokens
		title := m.Dir
		if title == "" {
			title = "."
		}
		entities = append(entities, state.Entity{
			ID:    id,
			Kind:  state.KindDocument,
			Title: title,
			Text:  moduleFallbackText(root, m),
			Meta: map[string]string{
				"tokens": strconv.Itoa(m.Tokens),
				"files":  strconv.Itoa(len(m.Files)),
			},
		})
	}

	for _, f := range scan.Files {
		text := ""
		words := ""
		if src, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(f.Path))); err == nil {
			text = headText(src)
			words = contentWordIndex(src, 1500)
		}
		meta := map[string]string{
			"lang":   f.Lang,
			"tokens": strconv.Itoa(f.Tokens),
			"hash":   f.Hash,
		}
		if words != "" {
			meta["words"] = words
		}
		entities = append(entities, state.Entity{
			ID:     "file:" + f.Path,
			Kind:   state.KindDocument,
			Title:  f.Path,
			Text:   text,
			RefIDs: []string{moduleEntityID(dirOf(f.Path))},
			Meta:   meta,
		})
	}

	base := filepath.Base(root)
	entities = append(entities, state.Entity{
		ID:     "project:" + base,
		Kind:   state.KindProject,
		Title:  root,
		RefIDs: append([]string(nil), moduleIDs...),
		Meta: map[string]string{
			"files":   strconv.Itoa(len(scan.Files)),
			"modules": strconv.Itoa(len(scan.Modules)),
			"tokens":  strconv.Itoa(totalTokens),
		},
	})

	edges := buildImportEdges(root, scan, imports)
	return entities, edges
}

func buildImportEdges(root string, scan *ScanResult, imports map[string][]string) []memory.Edge {
	res := newResolver(root, scan)
	seen := make(map[string]memory.Edge)
	for _, f := range scan.Files {
		from := "file:" + f.Path
		verb := " imports "
		if f.Lang == "html" {
			verb = " references "
		}
		for _, raw := range imports[f.Path] {
			to, ok := res.resolve(f.Path, strings.TrimSpace(raw))
			if !ok {
				continue
			}
			addEdge(seen, from, to, verb)
		}
	}
	return sortedEdges(seen)
}

func addEdge(seen map[string]memory.Edge, from, to, verb string) {
	id := "imp:" + from + ":" + to
	if _, ok := seen[id]; !ok {
		seen[id] = memory.Edge{ID: id, FromID: from, ToID: to, Rel: RelImports, Fact: from + verb + to}
	}
}

func sortedEdges(seen map[string]memory.Edge) []memory.Edge {
	edges := make([]memory.Edge, 0, len(seen))
	for _, e := range seen {
		edges = append(edges, e)
	}
	sort.Slice(edges, func(i, j int) bool { return edges[i].ID < edges[j].ID })
	return edges
}

func mergeEdges(base, extra []memory.Edge) []memory.Edge {
	if len(extra) == 0 {
		return base
	}
	seen := make(map[string]memory.Edge, len(base)+len(extra))
	for _, e := range base {
		seen[e.FromID+"->"+e.ToID+":"+e.Rel] = e
	}
	for _, e := range extra {
		k := e.FromID + "->" + e.ToID + ":" + e.Rel
		if _, ok := seen[k]; !ok {
			seen[k] = e
		}
	}
	return sortedEdges(seen)
}

// moduleFallbackText builds a deterministic, model-free summary from the
// leading source lines plus the module file list. It is replaced by a model
// summary when cc init runs with summarization enabled.
func moduleFallbackText(root string, m Module) string {
	var heads []string
	for _, f := range m.Files {
		if f.Lang != "go" && f.Lang != "python" {
			continue
		}
		src, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(f.Path)))
		if err != nil {
			continue
		}
		if h := headText(src); h != "" {
			heads = append(heads, h)
		}
		if len(heads) >= 2 {
			break
		}
	}
	var b strings.Builder
	if len(heads) > 0 {
		b.WriteString(strings.Join(heads, "\n"))
		b.WriteString("\n")
	}
	if len(m.Files) > 0 {
		names := make([]string, 0, len(m.Files))
		for _, f := range m.Files {
			names = append(names, f.Path)
		}
		b.WriteString("files: ")
		b.WriteString(strings.Join(names, ", "))
	}
	return truncateText(b.String(), 800)
}

func moduleEntityID(dir string) string {
	if dir == "" {
		return "module:."
	}
	return "module:" + dir
}

func dirOf(rel string) string {
	if i := strings.LastIndex(rel, "/"); i >= 0 {
		return rel[:i]
	}
	return ""
}

func headText(src []byte) string {
	s := strings.ReplaceAll(string(src), "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	lines := strings.Split(s, "\n")
	i := 0
	for i < len(lines) && strings.TrimSpace(lines[i]) == "" {
		i++
	}
	if i >= len(lines) {
		return ""
	}

	var out []string
	if isCommentLine(lines[i]) {
		for i < len(lines) {
			t := strings.TrimSpace(lines[i])
			if t == "" || !isCommentLine(lines[i]) {
				break
			}
			out = append(out, t)
			i++
		}
	} else {
		for i < len(lines) {
			t := strings.TrimSpace(lines[i])
			if t == "" {
				break
			}
			out = append(out, t)
			i++
			if len(out) >= 5 {
				break
			}
		}
	}
	return truncateText(strings.Join(out, "\n"), 480)
}

func isCommentLine(line string) bool {
	t := strings.TrimSpace(line)
	for _, prefix := range []string{"//", "#", "/*", "*", `"""`, `'''`} {
		if strings.HasPrefix(t, prefix) {
			return true
		}
	}
	return false
}

func truncateText(s string, n int) string {
	if len(s) <= n {
		return strings.TrimSpace(s)
	}
	r := []rune(s)
	if len(r) <= n {
		return strings.TrimSpace(s)
	}
	return strings.TrimSpace(string(r[:n]))
}

// contentWordIndex returns a compact, whitespace-joined set of unique words
// from a text file body. It is stored in entity metadata so the compiler
// can match task keywords against full file content without packing the whole
// file into the token budget.
func contentWordIndex(src []byte, maxWords int) string {
	if bytes.IndexByte(src, 0) >= 0 {
		return ""
	}
	seen := make(map[string]bool, maxWords)
	words := make([]string, 0, maxWords)
	for _, w := range strings.FieldsFunc(strings.ToLower(string(src)), func(r rune) bool {
		return !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9')
	}) {
		if len(w) < 3 || seen[w] {
			continue
		}
		seen[w] = true
		words = append(words, w)
		if len(words) >= maxWords {
			break
		}
	}
	return strings.Join(words, " ")
}
