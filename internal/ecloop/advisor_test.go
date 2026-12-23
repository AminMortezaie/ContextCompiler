package ecloop

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestCallAdvisorSetsSessionHeader(t *testing.T) {
	var gotSession string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSession = r.Header.Get("x-opencode-session")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{}"}}]}`))
	}))
	defer srv.Close()

	if _, err := CallAdvisor(context.Background(), srv.URL, "test-key", "test-model", "system", "prompt", "issue-hash-123"); err != nil {
		t.Fatalf("CallAdvisor: %v", err)
	}
	if gotSession == "" {
		t.Fatal("x-opencode-session header is absent or empty")
	}
	if gotSession != "issue-hash-123" {
		t.Fatalf("x-opencode-session = %q, want issue-hash-123", gotSession)
	}
}

func TestCompileRequests8192AndRecordsTruncation(t *testing.T) {
	var gotMaxTokens int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req chatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
		}
		gotMaxTokens = req.MaxTokens
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"length","message":{"content":"{\"required_files\":[\"a.go\""}}],"usage":{"prompt_tokens":3512,"completion_tokens":1600,"completion_tokens_details":{"reasoning_tokens":1373}}}`))
	}))
	defer srv.Close()

	stateDir := filepath.Join(t.TempDir(), "state")
	_, err := Compile(context.Background(), CompileOptions{
		Repo:     t.TempDir(),
		Issue:    "fix grpc issue",
		StateDir: stateDir,
		BaseURL:  srv.URL,
		APIKey:   "test-key",
	})
	if err == nil {
		t.Fatal("Compile succeeded on truncated response")
	}
	if !strings.Contains(err.Error(), "finish_reason=length") {
		t.Fatalf("Compile error = %q, want finish_reason=length", err)
	}
	if gotMaxTokens != 8192 {
		t.Fatalf("request max_tokens = %d, want 8192", gotMaxTokens)
	}
	usage, err := LoadAdvisor(stateDir)
	if err != nil {
		t.Fatalf("LoadAdvisor: %v", err)
	}
	if usage.FinishReason != "length" {
		t.Fatalf("advisor finish_reason = %q, want length", usage.FinishReason)
	}
	if usage.ReasoningTokens != 1373 {
		t.Fatalf("advisor reasoning_tokens = %d, want 1373", usage.ReasoningTokens)
	}
	if usage.CallCount != 1 || usage.Success {
		t.Fatalf("advisor call_count=%d success=%v, want 1/false", usage.CallCount, usage.Success)
	}
}
