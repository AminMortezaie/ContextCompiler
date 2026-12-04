package initproj

import (
	"context"
	"strings"
	"testing"

	"github.com/aminmortezaie/contextcompiler/internal/llm"
)

func TestDeterministicSummarizer(t *testing.T) {
	s := NewDeterministic()
	if s.Name() != "cc/deterministic" {
		t.Fatalf("name = %q", s.Name())
	}
	head := "// Package demo exposes a tiny API.\n// It has two useful helpers.\n"
	got, err := s.Summarize(context.Background(), "pkg", head)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "Package demo") {
		t.Fatalf("summary = %q", got)
	}
	if strings.Contains(got, "//") {
		t.Fatalf("comment markers not stripped: %q", got)
	}
	if n := len([]rune(got)); n > 240 {
		t.Fatalf("summary length = %d, want <= 240", n)
	}

	long := strings.Repeat("word ", 100)
	got, err = s.Summarize(context.Background(), "pkg", long)
	if err != nil {
		t.Fatal(err)
	}
	if n := len([]rune(got)); n > 240 {
		t.Fatalf("long summary length = %d, want <= 240", n)
	}

	got, err = s.Summarize(context.Background(), "pkg", "")
	if err != nil || got != "" {
		t.Fatalf("empty head: got %q, err %v", got, err)
	}
}

type fakeClient struct {
	name string
	text string
}

func (c fakeClient) Generate(context.Context, llm.Request) (llm.Response, error) {
	return llm.Response{Text: c.text}, nil
}

func (c fakeClient) Name() string { return c.name }

func TestOpenCodeSummarizerAdapter(t *testing.T) {
	s := NewOpenCodeSummarizer(fakeClient{name: "openai:opencode/deepseek-v4.1-flash", text: " concise summary "})
	if s.Name() != "opencode/deepseek-v4.1-flash" {
		t.Fatalf("name = %q", s.Name())
	}
	got, err := s.Summarize(context.Background(), "pkg", "package pkg")
	if err != nil {
		t.Fatal(err)
	}
	if got != "concise summary" {
		t.Fatalf("summary = %q", got)
	}
}
