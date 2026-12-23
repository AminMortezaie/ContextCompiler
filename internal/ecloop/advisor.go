package ecloop

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatRequest struct {
	Model       string        `json:"model"`
	Messages    []chatMessage `json:"messages"`
	Temperature float64       `json:"temperature"`
	MaxTokens   int           `json:"max_tokens"`
	Stream      bool          `json:"stream"`
}

type chatResponse struct {
	Choices []struct {
		FinishReason string `json:"finish_reason"`
		Message      struct {
			Content json.RawMessage `json:"content"`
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
		CachedTokens int `json:"cached_tokens"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// AdvisorResult is one chat-completion call result plus usage.
type AdvisorResult struct {
	Text  string
	Usage AdvisorUsage
}

// AdvisorEndpoint returns the advisor base URL and API key from the environment.
func AdvisorEndpoint() (baseURL, apiKey string) {
	return resolveBaseURL(""), resolveAPIKey("")
}

func resolveAPIKey(explicit string) string {
	if explicit != "" {
		return explicit
	}
	for _, k := range []string{"CC_ECLOOP_API_KEY", "OPENCODE_API_KEY", "OPENCODE_API_KEY_4", "OPENCODE_API_KEY_3", "OPENCODE_API_KEY_2"} {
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
	for _, k := range []string{"CC_ECLOOP_BASE_URL", "OPENCODE_GO_BASE_URL", "OPENCODE_BASE_URL"} {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return strings.TrimRight(v, "/")
		}
	}
	return DefaultBaseURL
}

// CallAdvisor performs exactly one chat-completions request and reports usage.
func CallAdvisor(ctx context.Context, baseURL, apiKey, model, system, prompt, sessionID string) (AdvisorResult, error) {
	if apiKey == "" {
		return AdvisorResult{}, fmt.Errorf("advisor API key is empty (set OPENCODE_API_KEY or CC_ECLOOP_API_KEY)")
	}
	if strings.TrimSpace(sessionID) == "" {
		sessionID = shortHash(system + "\x00" + prompt)
	}
	baseURL = strings.TrimRight(baseURL, "/")
	bodyObj := chatRequest{
		Model: model,
		Messages: []chatMessage{
			{Role: "system", Content: system},
			{Role: "user", Content: prompt},
		},
		Temperature: 0,
		MaxTokens:   8192,
		Stream:      false,
	}
	body, err := json.Marshal(bodyObj)
	if err != nil {
		return AdvisorResult{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return AdvisorResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("User-Agent", "cc-ecloop/1")
	req.Header.Set("x-opencode-session", sessionID)
	client := &http.Client{Timeout: 90 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return AdvisorResult{}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return AdvisorResult{}, err
	}
	if resp.StatusCode >= 300 {
		return AdvisorResult{}, fmt.Errorf("advisor HTTP %d: %s", resp.StatusCode, truncateStr(strings.TrimSpace(string(raw)), 300))
	}
	var parsed chatResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return AdvisorResult{}, fmt.Errorf("advisor decode: %w", err)
	}
	if parsed.Error != nil {
		return AdvisorResult{}, fmt.Errorf("advisor API: %s", parsed.Error.Message)
	}
	text := ""
	finishReason := ""
	if len(parsed.Choices) > 0 {
		text = decodeContent(parsed.Choices[0].Message.Content)
		finishReason = parsed.Choices[0].FinishReason
	}
	u := AdvisorUsage{Model: model, Endpoint: baseURL, CallCount: 1, Success: true, FinishReason: finishReason}
	if parsed.Usage != nil {
		promptTok := parsed.Usage.PromptTokens
		cached := parsed.Usage.CachedTokens
		if parsed.Usage.PromptTokensDetails != nil && parsed.Usage.PromptTokensDetails.CachedTokens > 0 {
			cached = parsed.Usage.PromptTokensDetails.CachedTokens
		}
		if cached > promptTok {
			cached = promptTok
		}
		if cached < 0 {
			cached = 0
		}
		u.InputTokens = promptTok - cached
		u.CachedTokens = cached
		u.OutputTokens = parsed.Usage.CompletionTokens
		if parsed.Usage.CompletionTokensDetails != nil {
			u.ReasoningTokens = parsed.Usage.CompletionTokensDetails.ReasoningTokens
		}
		u.TotalTokens = promptTok + parsed.Usage.CompletionTokens
	}
	if finishReason == "length" {
		u.Success = false
		return AdvisorResult{Text: text, Usage: u}, fmt.Errorf("advisor response truncated: finish_reason=length (output_tokens=%d, reasoning_tokens=%d)", u.OutputTokens, u.ReasoningTokens)
	}
	return AdvisorResult{Text: text, Usage: u}, nil
}

func decodeContent(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &parts); err == nil {
		var b strings.Builder
		for _, p := range parts {
			if p.Text != "" {
				b.WriteString(p.Text)
			}
		}
		return b.String()
	}
	return ""
}

func truncateStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
