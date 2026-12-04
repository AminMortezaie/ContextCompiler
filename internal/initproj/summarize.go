package initproj

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/aminmortezaie/contextcompiler/internal/llm"
)

const deterministicName = "cc/deterministic"

// Summarizer produces a short natural-language summary for one module.
type Summarizer interface {
	Name() string
	Summarize(ctx context.Context, dir, head string) (string, error)
}

type deterministicSummarizer struct{}

// NewDeterministic returns a summarizer that never calls a model.
func NewDeterministic() Summarizer { return deterministicSummarizer{} }

func (deterministicSummarizer) Name() string { return deterministicName }

func (deterministicSummarizer) Summarize(_ context.Context, _ string, head string) (string, error) {
	return deterministicSummary(head), nil
}

type openCodeSummarizer struct {
	client llm.Client
}

// NewOpenCodeSummarizer adapts an OpenAI-compatible client to a Summarizer.
func NewOpenCodeSummarizer(client llm.Client) Summarizer {
	return openCodeSummarizer{client: client}
}

func (s openCodeSummarizer) Name() string {
	if s.client == nil {
		return deterministicName
	}
	name := s.client.Name()
	return strings.TrimPrefix(name, "openai:")
}

func (s openCodeSummarizer) Summarize(ctx context.Context, dir, head string) (string, error) {
	if s.client == nil {
		return "", fmt.Errorf("summarizer: nil client")
	}
	dir = strings.TrimSpace(dir)
	if dir == "" {
		dir = "."
	}
	prompt := fmt.Sprintf("Directory: %s\n\nSummarize this module in two short sentences.\n\n%s", dir, head)
	resp, err := s.client.Generate(ctx, llm.Request{
		System: "You summarize source modules concisely for a project context file.",
		Prompt: prompt,
	})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(resp.Text), nil
}

// SummarizerFromEnv returns a live OpenCode summarizer when a key and base URL
// are configured, otherwise the deterministic summarizer. Key values are never
// logged or stored.
func SummarizerFromEnv() Summarizer {
	base := os.Getenv("OPENCODE_BASE_URL")
	if base != "" {
		if key := os.Getenv("OPENCODE_API_KEY"); key != "" {
			return NewOpenCodeSummarizer(llm.NewOpenAI(key, base, "opencode/deepseek-v4.1-flash-free"))
		}
		if key := os.Getenv("OPENCODE_API_KEY_3"); key != "" {
			return NewOpenCodeSummarizer(llm.NewOpenAI(key, base, "opencode-go/deepseek-v4.1-flash"))
		}
	}
	return NewDeterministic()
}

func deterministicSummary(head string) string {
	lines := strings.Split(strings.ReplaceAll(head, "\r\n", "\n"), "\n")
	cleaned := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		for _, prefix := range []string{"//", "#", "/*", "*", `"""`, `'''`} {
			if strings.HasPrefix(line, prefix) {
				line = strings.TrimSpace(strings.TrimPrefix(line, prefix))
			}
		}
		line = strings.TrimSpace(strings.TrimSuffix(line, "*/"))
		if line != "" {
			cleaned = append(cleaned, line)
		}
	}
	s := strings.Join(strings.Fields(strings.Join(cleaned, " ")), " ")
	r := []rune(s)
	if len(r) > 240 {
		s = string(r[:240])
	}
	return strings.TrimSpace(s)
}
