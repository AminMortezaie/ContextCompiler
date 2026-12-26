package rederive

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aminmortezaie/contextcompiler/internal/pricing"
)

// AskMode selects how context is fed to the question-synthesis model.
type AskMode string

const (
	ModePromptOnly  AskMode = "prompt-only"  // Approach A: README + top-level layout only
	ModeStaticGraph AskMode = "static-graph" // Approach B: deterministic static graph + churn
	ModeHybrid      AskMode = "hybrid"       // Approach C: blind-spot dossier + falsifiable hypotheses
)

const (
	DefaultBaseURL      = "https://opencode.ai/inference/go/openai/v1"
	DefaultAPIModel     = "deepseek-v4.1-flash"
	DefaultPricingModel = "opencode-go/deepseek-v4.1-flash"
)

// Question is one architectural "why" question generated for the developer.
type Question struct {
	ID           string   `json:"id"`
	Tier         string   `json:"tier"`
	Category     string   `json:"category"`
	Files        []string `json:"files,omitempty"`
	Symbols      []string `json:"symbols,omitempty"`
	Question     string   `json:"question"`
	Hypothesis   string   `json:"hypothesis,omitempty"`
	WhyItMatters string   `json:"why_it_matters,omitempty"`
}

// LLMUsage records real measured tokens and USD cost from one API call.
type LLMUsage struct {
	Model            string  `json:"model"`
	PricingModel     string  `json:"pricing_model"`
	PromptTokens     int     `json:"prompt_tokens"`
	CompletionTokens int     `json:"completion_tokens"`
	CachedTokens     int     `json:"cached_tokens"`
	ReasoningTokens  int     `json:"reasoning_tokens"`
	EstimatedUSD     float64 `json:"estimated_usd"`
	ProviderListCost float64 `json:"provider_list_cost,omitempty"`
	DurationMS       int64   `json:"duration_ms"`
}

// AskResult is the output of cc rederive ask.
type AskResult struct {
	RepoName       string     `json:"repo_name"`
	Mode           AskMode    `json:"mode"`
	DossierTokens  int        `json:"dossier_tokens"`
	Questions      []Question `json:"questions"`
	AnchoredCount  int        `json:"anchored_count"`
	GenericCount   int        `json:"generic_count"`
	WithHypothesis int        `json:"with_hypothesis"`
	Usage          LLMUsage   `json:"usage"`
	RawResponse    string     `json:"raw_response,omitempty"`
}

// AskOptions configures Ask.
type AskOptions struct {
	Mode         AskMode
	BaseURL      string
	APIKey       string
	Model        string
	PricingModel string
	MaxQuestions int
}

// Ask generates architectural "why" questions using the selected mode.
func Ask(ctx context.Context, repoRoot string, opts AskOptions) (AskResult, error) {
	if opts.Mode == "" {
		opts.Mode = ModeHybrid
	}
	if opts.MaxQuestions <= 0 {
		if opts.Mode == ModePromptOnly {
			opts.MaxQuestions = 10
		} else {
			opts.MaxQuestions = 12
		}
	}
	if opts.Model == "" {
		opts.Model = DefaultAPIModel
	}
	if opts.PricingModel == "" {
		opts.PricingModel = DefaultPricingModel
	}
	baseURL := resolveBaseURL(opts.BaseURL)
	apiKey := resolveAPIKey(opts.APIKey)
	if apiKey == "" {
		return AskResult{}, fmt.Errorf("no API key found (set OPENCODE_API_KEY)")
	}

	var systemPrompt, userPrompt string
	var dossierTokens int
	repoName := filepath.Base(repoRoot)

	switch opts.Mode {
	case ModePromptOnly:
		readme, layout := buildPromptOnlyContext(repoRoot)
		systemPrompt = `You are a senior software architect reviewing a repository. Return ONLY valid JSON matching {"questions":[{"id":"Q1","tier":"P0|P1|P2","category":"...","files":[...],"symbols":[...],"question":"...","why_it_matters":"..."}]}.`
		userPrompt = fmt.Sprintf("Inspect this repository overview and pick 5 to 10 key design decisions to ask the developer about (like Rederive).\n\n# Repo: %s\n\n## Top-level layout\n%s\n\n## README excerpt\n%s\n", repoName, layout, readme)
		dossierTokens = (len(userPrompt) + 3) / 4

	case ModeStaticGraph:
		d, err := Scan(repoRoot, ScanOptions{MaxBlindSpots: 20})
		if err != nil {
			return AskResult{}, err
		}
		md := d.FormatStaticGraphOnly()
		dossierTokens = (len(md) + 3) / 4
		systemPrompt = `You are a principal engineer extracting undocumented architectural decisions ('why', not 'what') so AI coding agents stop making wrong assumptions. Return ONLY valid JSON matching {"questions":[{"id":"Q1","tier":"P0|P1|P2","category":"...","files":["exact/path"],"symbols":["Symbol"],"question":"...","why_it_matters":"..."}]}.`
		userPrompt = fmt.Sprintf("Using the deterministic static-graph dossier below, generate up to %d concrete, file-anchored architectural 'why' questions for the repository owner.\n\n%s\n", opts.MaxQuestions, md)

	case ModeHybrid:
		d, err := Scan(repoRoot, ScanOptions{MaxBlindSpots: 24})
		if err != nil {
			return AskResult{}, err
		}
		md := d.FormatMarkdown()
		dossierTokens = d.DossierTokens
		systemPrompt = `You are a principal engineer running ContextCompiler Rederive. Given a deterministic blind-spot dossier (undocumented hubs, dependency cycles, cross-boundary co-changes, parallel implementations, resilience/fallback policies, env surfaces), generate high-signal architectural 'why' questions for the repo owner. Every question MUST anchor to exact file paths and symbols from the dossier AND include a concrete falsifiable 'hypothesis' the owner can quickly confirm or correct in 1 sentence to become a compact ADR invariant. Return ONLY valid JSON matching {"questions":[{"id":"Q1","tier":"P0|P1|P2","category":"...","files":["exact/path"],"symbols":["Symbol"],"question":"...","hypothesis":"...","why_it_matters":"..."}]}.`
		userPrompt = fmt.Sprintf("Generate %d tiered (P0 critical invariants, P1 boundary/resilience tradeoffs, P2 cleanup/parallel impls) symbol-anchored questions with falsifiable hypotheses from this blind-spot dossier. Do NOT ask generic textbook questions.\n\n%s\n", opts.MaxQuestions, md)

	default:
		return AskResult{}, fmt.Errorf("unknown mode %q (want prompt-only|static-graph|hybrid)", opts.Mode)
	}

	raw, usage, err := callChatJSON(ctx, baseURL, apiKey, opts.Model, opts.PricingModel, systemPrompt, userPrompt)
	if err != nil {
		return AskResult{}, err
	}

	questions, parseErr := parseQuestionsJSON(raw)
	res := AskResult{
		RepoName:      repoName,
		Mode:          opts.Mode,
		DossierTokens: dossierTokens,
		Questions:     questions,
		Usage:         usage,
	}
	if parseErr != nil {
		res.RawResponse = raw
		return res, fmt.Errorf("parse questions JSON: %w", parseErr)
	}

	for _, q := range questions {
		if hasExistingAnchor(repoRoot, q.Files) {
			res.AnchoredCount++
		} else {
			res.GenericCount++
		}
		if strings.TrimSpace(q.Hypothesis) != "" {
			res.WithHypothesis++
		}
	}
	return res, nil
}

func buildPromptOnlyContext(repoRoot string) (readme, layout string) {
	entries, _ := os.ReadDir(repoRoot)
	var names []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		n := e.Name()
		if e.IsDir() {
			n += "/"
		}
		names = append(names, n)
	}
	layout = strings.Join(names, "\n")

	for _, cand := range []string{"README.md", "readme.md"} {
		if b, err := os.ReadFile(filepath.Join(repoRoot, cand)); err == nil {
			s := string(b)
			if len(s) > 4000 {
				s = s[:4000]
			}
			readme = s
			break
		}
	}
	if readme == "" {
		readme = "(no README.md found)"
	}
	return readme, layout
}

func hasExistingAnchor(repoRoot string, files []string) bool {
	for _, f := range files {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		if info, err := os.Stat(filepath.Join(repoRoot, f)); err == nil && !info.IsDir() && detectLang(f) != "" {
			return true
		}
	}
	return false
}

type chatReq struct {
	Model       string        `json:"model"`
	Messages    []chatMessage `json:"messages"`
	Temperature float64       `json:"temperature"`
	MaxTokens   int           `json:"max_tokens"`
	Stream      bool          `json:"stream"`
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatResp struct {
	Choices []struct {
		FinishReason string `json:"finish_reason"`
		Message      struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens        int `json:"prompt_tokens"`
		CompletionTokens    int `json:"completion_tokens"`
		PromptTokensDetails *struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
		CompletionTokensDetails *struct {
			ReasoningTokens int `json:"reasoning_tokens"`
		} `json:"completion_tokens_details"`
		Opencode *struct {
			ListCost float64 `json:"list_cost"`
		} `json:"opencode"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func callChatJSON(ctx context.Context, baseURL, apiKey, model, pricingModel, system, user string) (string, LLMUsage, error) {
	start := time.Now()
	payload, err := json.Marshal(chatReq{
		Model: model,
		Messages: []chatMessage{
			{Role: "system", Content: system},
			{Role: "user", Content: user},
		},
		Temperature: 0,
		MaxTokens:   12000,
		Stream:      false,
	})
	if err != nil {
		return "", LLMUsage{}, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(baseURL, "/")+"/chat/completions", bytes.NewReader(payload))
	if err != nil {
		return "", LLMUsage{}, err
	}
	h := sha256.Sum256([]byte(system + "\x00" + user))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-opencode-session", "cc-rederive-"+hex.EncodeToString(h[:8]))

	client := &http.Client{Timeout: 120 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", LLMUsage{}, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", LLMUsage{}, err
	}
	if resp.StatusCode >= 300 {
		return "", LLMUsage{}, fmt.Errorf("LLM HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var parsed chatResp
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", LLMUsage{}, fmt.Errorf("decode chat response: %w", err)
	}
	if parsed.Error != nil && parsed.Error.Message != "" {
		return "", LLMUsage{}, fmt.Errorf("LLM error: %s", parsed.Error.Message)
	}
	if len(parsed.Choices) == 0 {
		return "", LLMUsage{}, fmt.Errorf("LLM returned no choices")
	}

	usage := LLMUsage{
		Model:        model,
		PricingModel: pricingModel,
		DurationMS:   time.Since(start).Milliseconds(),
	}
	if parsed.Usage != nil {
		usage.PromptTokens = parsed.Usage.PromptTokens
		usage.CompletionTokens = parsed.Usage.CompletionTokens
		if parsed.Usage.PromptTokensDetails != nil {
			usage.CachedTokens = parsed.Usage.PromptTokensDetails.CachedTokens
		}
		if parsed.Usage.CompletionTokensDetails != nil {
			usage.ReasoningTokens = parsed.Usage.CompletionTokensDetails.ReasoningTokens
		}
		if parsed.Usage.Opencode != nil {
			usage.ProviderListCost = parsed.Usage.Opencode.ListCost
		}
		if tbl, err := pricing.LoadDefault(); err == nil {
			uncached := usage.PromptTokens - usage.CachedTokens
			if uncached < 0 {
				uncached = 0
			}
			if usd, ok := tbl.CostWithCached(pricingModel, int64(uncached), int64(usage.CompletionTokens), int64(usage.CachedTokens)); ok {
				usage.EstimatedUSD = usd
			}
		}
	}
	return strings.TrimSpace(parsed.Choices[0].Message.Content), usage, nil
}

func parseQuestionsJSON(raw string) ([]Question, error) {
	clean := strings.TrimSpace(raw)
	if idx := strings.Index(clean, "{"); idx >= 0 {
		if end := strings.LastIndex(clean, "}"); end > idx {
			clean = clean[idx : end+1]
		}
	}
	var wrap struct {
		Questions []Question `json:"questions"`
	}
	if err := json.Unmarshal([]byte(clean), &wrap); err != nil {
		return nil, err
	}
	return wrap.Questions, nil
}

func resolveAPIKey(explicit string) string {
	if strings.TrimSpace(explicit) != "" {
		return strings.TrimSpace(explicit)
	}
	for _, k := range []string{"OPENCODE_API_KEY", "OPENCODE_API_KEY_4", "OPENCODE_API_KEY_3", "OPENCODE_API_KEY_2"} {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

func resolveBaseURL(explicit string) string {
	if strings.TrimSpace(explicit) != "" {
		return strings.TrimRight(strings.TrimSpace(explicit), "/")
	}
	for _, k := range []string{"OPENCODE_GO_BASE_URL", "OPENCODE_BASE_URL"} {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return strings.TrimRight(v, "/")
		}
	}
	return DefaultBaseURL
}
