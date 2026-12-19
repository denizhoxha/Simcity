package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// OpenAIBackend talks to any OpenAI-compatible /chat/completions endpoint
// (R4.6): Splash/Qwen4 local, Ollama, OpenAI, Azure. One implementation
// for all cognition uses; no per-provider cognition forks.
type OpenAIBackend struct {
	cfg    Config
	client *http.Client
}

// NewOpenAI returns a backend for cfg. The API key (if APIKeyEnv is set)
// is read from the environment at request time and never logged (R6.5).
func NewOpenAI(cfg Config) *OpenAIBackend {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	return &OpenAIBackend{cfg: cfg, client: &http.Client{Timeout: timeout}}
}

func (o *OpenAIBackend) Capabilities() Capabilities {
	return Capabilities{StructuredOutput: false, Streaming: false, UsageReporting: true}
}

func (o *OpenAIBackend) Config() Config { return o.cfg }

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatRequest struct {
	Model       string        `json:"model"`
	Messages    []chatMessage `json:"messages"`
	Temperature float64       `json:"temperature,omitempty"`
	MaxTokens   int           `json:"max_tokens,omitempty"`
}

type chatResponse struct {
	Choices []struct {
		Message chatMessage `json:"message"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
	Model string `json:"model"`
}

// Complete performs one chat completion with bounded retries and explicit
// error classification (R4.6).
func (o *OpenAIBackend) Complete(ctx context.Context, system, user string) (*Result, error) {
	body, err := json.Marshal(chatRequest{
		Model:       o.cfg.Model,
		Messages:    []chatMessage{{Role: "system", Content: system}, {Role: "user", Content: user}},
		Temperature: o.cfg.Temperature,
		MaxTokens:   o.cfg.MaxTokens,
	})
	if err != nil {
		return nil, wrapFatal(err)
	}
	if err := validateURL(o.cfg.BaseURL); err != nil {
		return nil, err
	}

	attempts := 1 + o.cfg.MaxRetries
	if attempts < 1 {
		attempts = 1
	}
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			backoff := time.Duration(100*(1<<uint(attempt-1))) * time.Millisecond
			if backoff > 2*time.Second {
				backoff = 2 * time.Second
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(backoff):
			}
		}
		res, rerr := o.doAttempt(ctx, body)
		if rerr == nil {
			return res, nil
		}
		lastErr = rerr
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !IsRetryable(rerr) {
			return nil, rerr // fatal: stop immediately
		}
	}
	return nil, lastErr
}

func (o *OpenAIBackend) doAttempt(ctx context.Context, body []byte) (*Result, error) {
	reqCtx := ctx
	if o.cfg.Timeout > 0 {
		var cancel context.CancelFunc
		reqCtx, cancel = context.WithTimeout(ctx, o.cfg.Timeout)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, o.cfg.BaseURL, bytes.NewReader(body))
	if err != nil {
		return nil, wrapFatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if o.cfg.APIKeyEnv != "" {
		key := os.Getenv(o.cfg.APIKeyEnv) // value never logged (R6.5)
		if key == "" {
			return nil, wrapFatal(fmt.Errorf("llm: environment variable %s is not set", o.cfg.APIKeyEnv))
		}
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := o.client.Do(req)
	if err != nil {
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return nil, wrapRetryable(fmt.Errorf("llm: request timeout: %w", err))
		}
		return nil, wrapRetryable(fmt.Errorf("llm: transport error: %w", err))
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, wrapRetryable(fmt.Errorf("llm: read response: %w", err))
	}
	switch {
	case resp.StatusCode == http.StatusRequestTimeout,
		resp.StatusCode == http.StatusTooManyRequests,
		resp.StatusCode >= 500:
		return nil, wrapRetryable(fmt.Errorf("llm: server returned %d", resp.StatusCode))
	case resp.StatusCode >= 400:
		return nil, wrapFatal(fmt.Errorf("llm: server returned %d: %s", resp.StatusCode, truncate(string(data), 300)))
	}
	var cr chatResponse
	if err := json.Unmarshal(data, &cr); err != nil {
		return nil, wrapFatal(fmt.Errorf("llm: malformed response JSON: %w", err))
	}
	if len(cr.Choices) == 0 {
		return nil, wrapFatal(errors.New("llm: response contained no choices"))
	}
	res := &Result{Content: cr.Choices[0].Message.Content, Latency: 0, Model: cr.Model}
	if res.Model == "" {
		res.Model = o.cfg.Model
	}
	if cr.Usage != nil {
		res.Usage = Usage{InputTokens: cr.Usage.PromptTokens, OutputTokens: cr.Usage.CompletionTokens}
	}
	return res, nil
}

func validateURL(raw string) error {
	if raw == "" {
		return wrapFatal(errors.New("llm: empty BaseURL"))
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return wrapFatal(fmt.Errorf("llm: invalid BaseURL %q", raw))
	}
	return nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.TrimSpace(s[:n]) + "..."
}

// Reachable reports whether the backend's endpoint accepts TCP connections.
// It is a startup diagnostic (R6.4): the runner fails fast with a clear
// error if the endpoint is unavailable. It consumes no inference capacity.
func Reachable(cfg Config, timeout time.Duration) error {
	if err := validateURL(cfg.BaseURL); err != nil {
		return err
	}
	u, _ := url.Parse(cfg.BaseURL)
	conn, err := net.DialTimeout("tcp", u.Host, timeout)
	if err != nil {
		return fmt.Errorf("llm: endpoint %s unreachable: %w", u.Host, err)
	}
	conn.Close()
	return nil
}
