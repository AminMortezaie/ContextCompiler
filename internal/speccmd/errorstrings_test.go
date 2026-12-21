package speccmd

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aminmortezaie/contextcompiler/internal/initproj"
	"github.com/aminmortezaie/contextcompiler/internal/llm"
)

func TestErrorStringMatchScorePlaceholderAndCoverage(t *testing.T) {
	if s := errorStringMatchScore("large boards fail with response body exceeds 8 MiB", []string{"response body exceeds %d MiB"}); s <= 0 {
		t.Fatalf("expected placeholder template to match runtime error, score=%v", s)
	}
	if s := errorStringMatchScore("large boards fail with response body exceeds 8 MiB", []string{"invalid session token"}); s != 0 {
		t.Fatalf("expected unrelated literal not to match, score=%v", s)
	}
	if s := errorStringMatchScore("connection reset by peer", []string{"connection reset"}); s <= 0 {
		t.Fatalf("expected two-token adjacent literal to match, score=%v", s)
	}
	if s := errorStringMatchScore("connection was reset by peer", []string{"connection reset"}); s != 0 {
		t.Fatalf("expected non-adjacent two-token literal not to match, score=%v", s)
	}
}

func TestErrorStringsBoostPolyglotGraphSeedsAndVerifyPool(t *testing.T) {
	root := t.TempDir()
	mustWrite := func(rel, body string) {
		t.Helper()
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("app/board_service.py", "def list_boards():\n    return []\n")
	mustWrite("app/board_routes.py", "from app.board_service import list_boards\ndef boards():\n    return list_boards()\n")
	mustWrite("app/board_repo.py", "def load_board_rows():\n    return []\n")
	mustWrite("app/board_controller.py", "def boards_controller():\n    return load_board_rows()\n")
	mustWrite("proxy/client.go", "package proxy\nimport \"fmt\"\nfunc read(n int) error {\n    return fmt.Errorf(\"response body exceeds %d MiB\", n)\n}\n")

	outDir := filepath.Join(root, ".cc")
	if err := initproj.Run(context.Background(), root, initproj.Options{Out: outDir, NoSummarize: true, NoCBM: true}); err != nil {
		t.Fatal(err)
	}
	cf, err := initproj.ReadContext(filepath.Join(outDir, "context.json"))
	if err != nil {
		t.Fatal(err)
	}
	foundIndexed := false
	for _, f := range cf.Files {
		if f.Path == "proxy/client.go" {
			foundIndexed = len(f.ErrorStrings) == 1 && f.ErrorStrings[0] == "response body exceeds %d MiB"
		}
	}
	if !foundIndexed {
		t.Fatalf("proxy/client.go error_strings not indexed in context.json")
	}

	task := "large boards fail with response body exceeds 8 MiB"
	pkt, err := Build(context.Background(), Options{Repo: root, Task: task, Budget: 4000})
	if err != nil {
		t.Fatal(err)
	}
	if len(pkt.FilesToEdit) == 0 || pkt.FilesToEdit[0].Path != "proxy/client.go" {
		t.Fatalf("expected proxy/client.go as #1 Layer-1 candidate, got %+v", pkt.FilesToEdit)
	}

	stub := &recordingStubLLM{fn: func(call int, req llm.Request) (llm.Response, error) {
		if call == 1 {
			return llm.Response{Text: `{"grep_terms":["boards"],"target_modules":["app"]}`}, nil
		}
		return llm.Response{Text: `{"edit":[{"path":"proxy/client.go","reason":"response limit"}],"read_only":[]}`}, nil
	}}
	pktVerify, err := Build(context.Background(), Options{
		Repo:         root,
		Task:         task,
		Budget:       4000,
		Verify:       true,
		VerifyClient: stub,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(stub.prompts) < 2 || !strings.Contains(stub.prompts[1], "proxy/client.go") {
		t.Fatalf("expected proxy/client.go in Stage-2 verification pool dossier prompt")
	}
	if len(pktVerify.FilesToEdit) != 1 || pktVerify.FilesToEdit[0].Path != "proxy/client.go" {
		t.Fatalf("expected proxy/client.go verified edit target, got %+v", pktVerify.FilesToEdit)
	}
}
