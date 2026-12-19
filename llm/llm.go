// Package llm provides the LLM backend interface (R4.6): any
// OpenAI-compatible endpoint (Splash/Qwen4 local, Ollama, OpenAI, Azure)
// behind ONE small interface with capability detection. Cognition
// implementations are per-provider, never per-use-case. Secrets come from
// environment variables named in config — never embedded in objects, logs
// or exports (R6.5).
package llm

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"
)

// Config configures one LLM backend. APIKeyEnv names the environment
// variable holding the key (R6.5: the value never appears in config
// objects, logs or exports).
type Config struct {
	BaseURL         string // full OpenAI-compatible chat completions URL
	Model           string // e.g. "Duckets/Qwen4-35B-A3B-Splash-8bit"
	APIKeyEnv       string // env var NAME; empty = no auth header
	Temperature     float64
	Timeout         time.Duration // per-attempt request timeout
	MaxRetries      int           // bounded retries on retryable errors
	MaxTokens       int           // 0 = unset
	CostPer1KInput  float64       // estimated cost (R5.6); 0 = unknown
	CostPer1KOutput float64
}

// Usage reports token counts for cost/latency tracking (R5.6).
type Usage struct {
	InputTokens  int
	OutputTokens int
}

// Result is one successful completion.
type Result struct {
	Content string
	Usage   Usage
	Latency time.Duration
	Model   string
}

// EstimatedCost computes estimated USD cost from usage (R5.6).
func (c Config) EstimatedCost(u Usage) float64 {
	return float64(u.InputTokens)/1000.0*c.CostPer1KInput +
		float64(u.OutputTokens)/1000.0*c.CostPer1KOutput
}

// Capabilities describes optional backend features (R4.6 capability
// detection).
type Capabilities struct {
	StructuredOutput bool // native JSON-schema enforcement (unused in v1)
	Streaming        bool
	UsageReporting   bool
}

// Backend is the one small LLM interface (R4.6).
type Backend interface {
	// Complete sends one chat-completion request. Errors are classified:
	// wrap llm.ErrRetryable for transient failures, llm.ErrFatal for
	// permanent ones (R4.6).
	Complete(ctx context.Context, system, user string) (*Result, error)

	// Capabilities reports backend feature detection.
	Capabilities() Capabilities

	// Config returns the backend configuration (model name for records).
	Config() Config
}

// Error classification (R4.6: retryable vs fatal).
var (
	ErrRetryable = errors.New("llm: retryable error")
	ErrFatal     = errors.New("llm: fatal error")
)

// IsRetryable reports whether err should be retried (bounded).
func IsRetryable(err error) bool {
	return errors.Is(err, ErrRetryable)
}

// IsFatal reports whether err is a permanent failure.
func IsFatal(err error) bool {
	return errors.Is(err, ErrFatal)
}

// Scripted is a deterministic, offline backend for tests and dry runs:
// responses are matched by prompt substring (MatchOn) or served in
// sequence. It records every call for assertions.
type Scripted struct {
	mu        sync.Mutex
	cfg       Config
	responses []ScriptedResponse
	calls     []CallRecord
	seqCount  int
}

// sequentialCount counts the untagged (sequential) responses.
func (s *Scripted) sequentialCount() int {
	n := 0
	for _, r := range s.responses {
		if r.MatchOn == "" {
			n++
		}
	}
	return n
}

// sequentialAt returns the i-th untagged response.
func (s *Scripted) sequentialAt(i int) *ScriptedResponse {
	n := 0
	for j := range s.responses {
		if s.responses[j].MatchOn == "" {
			if n == i {
				return &s.responses[j]
			}
			n++
		}
	}
	return nil
}

// ScriptedResponse is one canned response. MatchOn selects it when the
// user prompt contains the substring; empty MatchOn means sequential.
type ScriptedResponse struct {
	MatchOn string
	Content string
	Err     error // if non-nil, Complete returns this error (wrapped)
}

// CallRecord captures one Complete invocation for test assertions.
type CallRecord struct {
	System string
	User   string
}

// NewScripted returns a scripted backend.
func NewScripted(cfg Config, responses ...ScriptedResponse) *Scripted {
	return &Scripted{cfg: cfg, responses: responses}
}

// Complete implements Backend deterministically.
func (s *Scripted) Complete(ctx context.Context, system, user string) (*Result, error) {
	s.mu.Lock()
	s.calls = append(s.calls, CallRecord{System: system, User: user})

	var resp *ScriptedResponse
	// MatchOn responses are checked first, in order; the sequential path
	// uses only responses WITHOUT MatchOn, so tagged responses never leak
	// into the sequential flow.
	for i := range s.responses {
		if s.responses[i].MatchOn != "" && contains(user, s.responses[i].MatchOn) {
			resp = &s.responses[i]
			break
		}
	}
	if resp == nil {
		if s.seqCount >= s.sequentialCount() {
			s.mu.Unlock()
			return nil, wrapFatal(errors.New("scripted: responses exhausted"))
		}
		resp = s.sequentialAt(s.seqCount)
		s.seqCount++
	}
	err := resp.Err
	content := resp.Content
	model := s.cfg.Model
	s.mu.Unlock()

	if err != nil {
		return nil, err
	}
	// Deterministic pseudo-token accounting so budgets/metrics are testable.
	in := len(system)/4 + len(user)/4
	out := len(content) / 4
	return &Result{
		Content: content,
		Usage:   Usage{InputTokens: in, OutputTokens: out},
		Latency: time.Millisecond,
		Model:   model,
	}, nil
}

// Calls returns a copy of the recorded calls.
func (s *Scripted) Calls() []CallRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]CallRecord, len(s.calls))
	copy(out, s.calls)
	return out
}

// CallCount returns the number of Complete invocations.
func (s *Scripted) CallCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.calls)
}

func (s *Scripted) Capabilities() Capabilities {
	return Capabilities{StructuredOutput: false, Streaming: false, UsageReporting: true}
}

func (s *Scripted) Config() Config { return s.cfg }

func contains(s, sub string) bool {
	return strings.Contains(s, sub)
}

func wrapFatal(err error) error {
	return errors.Join(ErrFatal, err)
}

func wrapRetryable(err error) error {
	return errors.Join(ErrRetryable, err)
}

// WrapRetryable classifies an error as retryable.
func WrapRetryable(err error) error { return errors.Join(ErrRetryable, err) }

// WrapFatal classifies an error as fatal.
func WrapFatal(err error) error { return wrapFatal(err) }
