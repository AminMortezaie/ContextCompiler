package initproj

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTestTree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for rel, body := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestBuildGraphJSAndHTMLAssets(t *testing.T) {
	root := writeTestTree(t, map[string]string{
		"index.js":                 `const app = require('./src/app');`,
		"src/app.ts":               "import { util } from './util';\nimport '../lib/x.js';\nimport React from 'react';\n",
		"src/util.ts":              "import type { X } from './types';\nexport const util = 1;\n",
		"src/types.ts":             "export type X = string;\n",
		"src/lazy.js":              "const m = import('./dyn');\n",
		"src/dyn.mjs":              "export default 1;\n",
		"src/components/index.tsx": "export const C = () => null;\n",
		"src/use.tsx":              "import { C } from './components';\n",
		"lib/x.js":                 "module.exports = 1;\n",
		"styles.css":               "body { color: red; }\n",
		"about.html":               "<p>about</p>\n",
		"page.html":                `<link rel="stylesheet" href="styles.css"><link rel="canonical" href="about.html"><script src="index.js"></script><script src="https://cdn.example/x.js"></script>`,
	})

	scan, err := Scan(root)
	if err != nil {
		t.Fatal(err)
	}
	imports, err := ParseAll(root, scan)
	if err != nil {
		t.Fatal(err)
	}
	_, edges := BuildGraph(root, scan, imports)

	want := map[string]bool{
		"file:index.js->file:src/app.ts":                  true,
		"file:src/app.ts->file:src/util.ts":               true,
		"file:src/app.ts->file:lib/x.js":                  true,
		"file:src/util.ts->file:src/types.ts":             true,
		"file:src/lazy.js->file:src/dyn.mjs":              true,
		"file:src/use.tsx->file:src/components/index.tsx": true,
		"file:page.html->file:index.js":                   true,
		"file:page.html->file:styles.css":                 true,
	}
	got := make(map[string]bool, len(edges))
	factByKey := make(map[string]string, len(edges))
	for _, e := range edges {
		key := e.FromID + "->" + e.ToID
		got[key] = true
		factByKey[key] = e.Fact
	}
	for key := range want {
		if !got[key] {
			t.Fatalf("missing edge %s; got %v", key, got)
		}
	}
	for key := range got {
		if !want[key] {
			t.Fatalf("unexpected edge %s", key)
		}
	}
	if f := factByKey["file:page.html->file:index.js"]; !strings.Contains(f, " references ") {
		t.Fatalf("html edge fact = %q, want references", f)
	}
	if f := factByKey["file:index.js->file:src/app.ts"]; !strings.Contains(f, " imports ") {
		t.Fatalf("js edge fact = %q, want imports", f)
	}
}

func TestBuildGraphRootRelativeAssetsAndESExports(t *testing.T) {
	root := writeTestTree(t, map[string]string{
		"pkg/web/templates/company.html": `<link rel="stylesheet" href="/static/theme.css?v=9"><script type="module" src="/static/js/company-page.js?v=16"></script><script src="//cdn.example/lib.js"></script>`,
		"pkg/static/theme.css":           "body { margin: 0; }\n",
		"pkg/static/js/company-page.js":  "export { initDetail } from './detail.js?v=3';\nimport '/static/js/boot.js?v=1';\n",
		"pkg/static/js/detail.js":        "export function initDetail() {}\n",
		"pkg/static/js/boot.js":          "console.log('boot');\n",
	})

	scan, err := Scan(root)
	if err != nil {
		t.Fatal(err)
	}
	imports, err := ParseAssetImports(root, scan)
	if err != nil {
		t.Fatal(err)
	}
	_, edges := BuildGraph(root, scan, imports)

	want := map[string]bool{
		"file:pkg/web/templates/company.html->file:pkg/static/theme.css":          true,
		"file:pkg/web/templates/company.html->file:pkg/static/js/company-page.js": true,
		"file:pkg/static/js/company-page.js->file:pkg/static/js/detail.js":        true,
		"file:pkg/static/js/company-page.js->file:pkg/static/js/boot.js":          true,
	}
	got := make(map[string]bool, len(edges))
	for _, e := range edges {
		got[e.FromID+"->"+e.ToID] = true
	}
	for k := range want {
		if !got[k] {
			t.Fatalf("missing asset edge %s; got=%v", k, got)
		}
	}
	if len(got) != len(want) {
		t.Fatalf("got %d edges (%v), want %d (%v)", len(got), got, len(want), want)
	}
}
