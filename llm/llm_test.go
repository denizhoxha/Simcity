package llm_test

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"corridor/llm"
)

func TestScriptedSequentialAndMatchOn(t *testing.T) {
	s := llm.NewScripted(llm.Config{Model: "test"},
		llm.ScriptedResponse{Content: `{"schema_version":1,"action":"say","text":"first"}`},
		llm.ScriptedResponse{Content: `{"schema_version":1,"action":"stop"}`},
		llm.ScriptedResponse{MatchOn: "PRIVATE-ANCHOR", Content: `{"schema_version":1,"action":"wait"}`},
	)
	ctx := context.Background()

	// Sequential path skips MatchOn-tagged responses.
	r1, err := s.Complete(ctx, "sys", "hello")
	if err != nil || !strings.Contains(r1.Content, "first") {
		t.Fatalf("call 1 = %v, %v", r1, err)
	}
	r2, err := s.Complete(ctx, "sys", "hello again")
	if err != nil || !strings.Contains(r2.Content, "stop") {
		t.Fatalf("call 2 = %v, %v", r2, err)
	}
	// Sequential exhausted.
	if _, err := s.Complete(ctx, "sys", "x"); err == nil || !llm.IsFatal(err) {
		t.Fatalf("call 3 err = %v, want fatal exhaustion", err)
	}
	// MatchOn path still works and does not consume sequential slots.
	r4, err := s.Complete(ctx, "sys", "contains PRIVATE-ANCHOR here")
	if err != nil || !strings.Contains(r4.Content, "wait") {
		t.Fatalf("call 4 = %v, %v", r4, err)
	}
	if s.CallCount() != 4 {
		t.Fatalf("CallCount = %d, want 4", s.CallCount())
	}
	calls := s.Calls()
	if calls[0].User != "hello" || calls[3].System != "sys" {
		t.Fatal("call recording wrong")
	}
}

func TestScriptedErrorClassification(t *testing.T) {
	s := llm.NewScripted(llm.Config{}, llm.ScriptedResponse{Err: llm.WrapRetryable(errors.New("boom"))})
	_, err := s.Complete(context.Background(), "s", "u")
	if !llm.IsRetryable(err) {
		t.Fatalf("err = %v, want retryable", err)
	}
}

func TestOpenAISuccessParsesUsage(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if auth := r.Header.Get("Authorization"); auth != "Bearer testkey123" {
			t.Errorf("authorization = %q", auth)
		}
		json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{
			"model": "test-model",
			"choices": [{"message": {"role": "assistant", "content": "{\"schema_version\":1,\"action\":\"stop\"}"}}],
			"usage": {"prompt_tokens": 11, "completion_tokens": 7}
		}`))
	}))
	defer srv.Close()

	t.Setenv("CORRIDOR_TEST_LLM_KEY", "testkey123")
	b := llm.NewOpenAI(llm.Config{
		BaseURL:   srv.URL + "/v1/chat/completions",
		Model:     "test-model",
		APIKeyEnv: "CORRIDOR_TEST_LLM_KEY",
	})
	res, err := b.Complete(context.Background(), "sys", "user")
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if !strings.Contains(res.Content, "stop") {
		t.Fatalf("content = %q", res.Content)
	}
	if res.Usage.InputTokens != 11 || res.Usage.OutputTokens != 7 {
		t.Fatalf("usage = %+v", res.Usage)
	}
	if gotBody["model"] != "test-model" {
		t.Fatalf("request model = %v", gotBody["model"])
	}
	// R6.5: the key is read from the named env var; it never appears in
	// config objects, logs or exports (verified by inspection of llm.go).
}

func TestOpenAIBoundedRetryThenSuccess(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if hits == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer srv.Close()

	b := llm.NewOpenAI(llm.Config{
		BaseURL:    srv.URL + "/v1/chat/completions",
		Model:      "m",
		MaxRetries: 2,
		Timeout:    2 * time.Second,
	})
	res, err := b.Complete(context.Background(), "s", "u")
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if res.Content != "ok" || hits != 2 {
		t.Fatalf("content=%q hits=%d", res.Content, hits)
	}
}

func TestOpenAIFatalNotRetried(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"bad request"}`))
	}))
	defer srv.Close()

	b := llm.NewOpenAI(llm.Config{
		BaseURL:    srv.URL + "/v1/chat/completions",
		Model:      "m",
		MaxRetries: 3,
	})
	_, err := b.Complete(context.Background(), "s", "u")
	if !llm.IsFatal(err) {
		t.Fatalf("err = %v, want fatal", err)
	}
	if hits != 1 {
		t.Fatalf("fatal error was retried: hits=%d", hits)
	}
}

func TestOpenAIBoundedRetriesExhaust(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	b := llm.NewOpenAI(llm.Config{
		BaseURL:    srv.URL + "/v1/chat/completions",
		Model:      "m",
		MaxRetries: 2,
	})
	_, err := b.Complete(context.Background(), "s", "u")
	if !llm.IsRetryable(err) {
		t.Fatalf("err = %v, want retryable", err)
	}
	if hits != 3 { // 1 + 2 retries
		t.Fatalf("hits = %d, want 3 (bounded retries)", hits)
	}
}

func TestReachable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	err := llm.Reachable(llm.Config{BaseURL: srv.URL + "/v1/chat/completions"}, time.Second)
	if err != nil {
		t.Fatalf("Reachable on live server: %v", err)
	}
	// Find a free port, then close the listener: connection must fail fast.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := l.Addr().String()
	l.Close()
	err = llm.Reachable(llm.Config{BaseURL: "http://" + dead + "/v1/chat/completions"}, time.Second)
	if err == nil {
		t.Fatal("Reachable on dead endpoint should fail (R6.4)")
	}
}
