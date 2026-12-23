package ecloop

import (
	"context"
	"net/http"
	"net/http/httptest"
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
