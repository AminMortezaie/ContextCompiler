package initproj

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReadContextFileInfoKeys(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{"legacy", `{"files":[{"Path":"main.go","Lang":"go","Tokens":12,"Hash":"abc"}]}`},
		{"snake", `{"files":[{"path":"main.go","lang":"go","tokens":12,"hash":"abc"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "context.json")
			if err := os.WriteFile(p, []byte(tc.body), 0o644); err != nil {
				t.Fatal(err)
			}
			cf, err := ReadContext(p)
			if err != nil {
				t.Fatal(err)
			}
			if len(cf.Files) != 1 {
				t.Fatalf("files = %d, want 1", len(cf.Files))
			}
			f := cf.Files[0]
			if f.Path != "main.go" || f.Lang != "go" || f.Tokens != 12 || f.Hash != "abc" {
				t.Fatalf("file = %+v", f)
			}
		})
	}
}

func TestWriteReadContextRoundTrip(t *testing.T) {
	root := filepath.Join("testdata", "repo1")
	scan, err := Scan(root)
	if err != nil {
		t.Fatal(err)
	}
	imports, err := ParseAll(root, scan)
	if err != nil {
		t.Fatal(err)
	}
	entities, edges := BuildGraph(root, scan, imports)

	summaries := make(map[string]string)
	for _, m := range scan.Modules {
		if moduleHasSource(m) {
			summaries[m.Dir] = "summary of " + m.Dir
		}
	}
	applyModuleSummaries(entities, summaries)

	out := t.TempDir()
	if err := WriteContext(out, scan, entities, edges, "internal"); err != nil {
		t.Fatal(err)
	}
	cf, err := ReadContext(filepath.Join(out, "context.json"))
	if err != nil {
		t.Fatal(err)
	}

	if len(cf.Entities) != len(entities) {
		t.Fatalf("entities=%d want %d", len(cf.Entities), len(entities))
	}
	textByID := make(map[string]string, len(entities))
	for i, e := range entities {
		if cf.Entities[i].ID != e.ID {
			t.Fatalf("entity[%d].ID=%q want %q", i, cf.Entities[i].ID, e.ID)
		}
		textByID[e.ID] = e.Text
	}
	if len(cf.Edges) != len(edges) {
		t.Fatalf("edges=%d want %d", len(cf.Edges), len(edges))
	}
	for _, m := range cf.Modules {
		want := textByID[moduleEntityID(m.Dir)]
		if m.Summary != want {
			t.Fatalf("module %q summary=%q want %q", m.Dir, m.Summary, want)
		}
	}
}
