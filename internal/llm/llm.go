// Package llm talks to model providers (Anthropic native, OpenAI and any
// OpenAI-compatible endpoint) with streaming, using a provider-neutral
// message format so a conversation can switch models mid-way.
package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
	"time"
)

// Provider kinds.
const (
	KindAnthropic    = "anthropic"
	KindOpenAI       = "openai"
	KindOpenAICompat = "openai_compat"
	KindGemini       = "gemini"
)

// ToolCall is a model's request to run a tool.
type ToolCall struct {
	ID   string          `json:"id"`
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`
	// Extra is provider-specific data that must be echoed back with the call
	// (e.g. Gemini's thought_signature in extra_content).
	Extra json.RawMessage `json:"extra,omitempty"`
}

// Message is the neutral conversation message.
type Message struct {
	Role       string     `json:"role"` // user | assistant | tool
	Content    string     `json:"content,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	ToolName   string     `json:"tool_name,omitempty"`
	IsError    bool       `json:"is_error,omitempty"`
	Images     []Image    `json:"images,omitempty"` // screenshots in tool results, attachments in user messages
}

// Image is a base64-encoded picture attached to a tool result.
type Image struct {
	MIME string `json:"mime"`
	Data string `json:"data"` // base64
}

// ToolDef describes a tool with a JSON schema for its input.
type ToolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Schema      json.RawMessage `json:"input_schema"`
}

// Usage is token accounting for one model call.
type Usage struct {
	InputTokens  int `json:"input_tokens"` // all prompt tokens, cached ones included
	OutputTokens int `json:"output_tokens"`
	CacheRead    int `json:"cache_read,omitempty"`  // prompt tokens served from the provider's cache
	CacheWrite   int `json:"cache_write,omitempty"` // prompt tokens written to the cache (Anthropic)
	// Price of cached tokens relative to normal input, set by the provider code.
	ReadFactor  float64 `json:"-"`
	WriteFactor float64 `json:"-"`
}

// Request is one model call.
type Request struct {
	Model     string
	System    string
	Messages  []Message
	Tools     []ToolDef
	MaxTokens int
	// IdleTimeout aborts the call when the model sends nothing (no headers,
	// no stream data) for this long; 0 waits forever.
	IdleTimeout time.Duration
	// ReasoningEffort ("none", "low", "medium", "high") for thinking models on
	// OpenAI-style APIs; empty leaves the provider default.
	ReasoningEffort string
}

// ErrNoResponse is returned when IdleTimeout passes with no data.
var ErrNoResponse = errors.New("no response from the model")

type activityKey struct{}

// activityReader reports every successful read to the call's watchdog.
type activityReader struct {
	r  io.Reader
	fn func()
}

func (a activityReader) Read(p []byte) (int, error) {
	n, err := a.r.Read(p)
	if n > 0 {
		a.fn()
	}
	return n, err
}

func watched(ctx context.Context, r io.Reader) io.Reader {
	if fn, ok := ctx.Value(activityKey{}).(func()); ok {
		return activityReader{r, fn}
	}
	return r
}

// Response is the assembled result of a streamed call.
type Response struct {
	Message     Message         `json:"message"`
	Usage       Usage           `json:"usage"`
	StopReason  string          `json:"stop_reason"`
	RawRequest  json.RawMessage `json:"-"`
	RawResponse json.RawMessage `json:"-"`
}

// ProviderConfig is what's needed to reach a provider.
type ProviderConfig struct {
	Kind    string
	BaseURL string
	APIKey  string
}

// DefaultBaseURL returns the default endpoint per kind.
func DefaultBaseURL(kind string) string {
	switch kind {
	case KindAnthropic:
		return "https://api.anthropic.com"
	case KindOpenAI:
		return "https://api.openai.com/v1"
	case KindGemini:
		return "https://generativelanguage.googleapis.com/v1beta/openai"
	}
	return ""
}

func (p ProviderConfig) base() string {
	b := strings.TrimRight(p.BaseURL, "/")
	if b == "" {
		b = DefaultBaseURL(p.Kind)
	}
	return b
}

// httpClient has no overall timeout: slow models must never time out.
// Only connection establishment is bounded; cancellation is via context.
var httpClient = &http.Client{
	Transport: &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout: 30 * time.Second,
		IdleConnTimeout:     90 * time.Second,
		MaxIdleConns:        20,
		ForceAttemptHTTP2:   true,
		// ResponseHeaderTimeout intentionally unset (0 = wait forever).
	},
}

// Stream runs one model call, invoking onText for each text delta.
func Stream(ctx context.Context, p ProviderConfig, req Request, onText func(string)) (*Response, error) {
	if onText == nil {
		onText = func(string) {}
	}
	if req.IdleTimeout > 0 {
		cctx, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		t := time.AfterFunc(req.IdleTimeout, func() { cancel(ErrNoResponse) })
		defer t.Stop()
		ctx = context.WithValue(cctx, activityKey{}, func() { t.Reset(req.IdleTimeout) })
		resp, err := stream(ctx, p, req, onText)
		if err != nil && errors.Is(context.Cause(ctx), ErrNoResponse) {
			err = fmt.Errorf("%w for %s", ErrNoResponse, req.IdleTimeout)
		}
		return resp, err
	}
	return stream(ctx, p, req, onText)
}

func stream(ctx context.Context, p ProviderConfig, req Request, onText func(string)) (*Response, error) {
	switch p.Kind {
	case KindAnthropic:
		return streamAnthropic(ctx, p, req, onText)
	case KindOpenAI, KindOpenAICompat, KindGemini:
		return streamOpenAI(ctx, p, req, onText)
	}
	return nil, fmt.Errorf("unknown provider kind %q", p.Kind)
}

// ListModels is used by "Test connection".
func ListModels(ctx context.Context, p ProviderConfig) ([]string, error) {
	if p.Kind == KindGemini {
		return listGeminiModels(ctx, p)
	}
	var url string
	hdr := http.Header{}
	switch p.Kind {
	case KindAnthropic:
		url = p.base() + "/v1/models?limit=1000"
		hdr.Set("x-api-key", p.APIKey)
		hdr.Set("anthropic-version", "2023-06-01")
	default:
		url = p.base() + "/models"
		if p.APIKey != "" {
			hdr.Set("Authorization", "Bearer "+p.APIKey)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	r.Header = hdr
	resp, err := httpClient.Do(r)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncate(string(body), 500))
	}
	var out struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
		Models []struct { // Ollama native shape, just in case
			Name string `json:"name"`
		} `json:"models"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("unexpected response: %s", truncate(string(body), 300))
	}
	var ids []string
	for _, d := range out.Data {
		ids = append(ids, d.ID)
	}
	for _, m := range out.Models {
		ids = append(ids, m.Name)
	}
	if p.Kind == KindOpenAI {
		ids = filterChatModels(ids)
	}
	if p.Kind != KindAnthropic { // Anthropic already returns newest first
		sort.Strings(ids)
	}
	return ids, nil
}

func doStream(ctx context.Context, url string, hdr http.Header, body []byte) (*http.Response, error) {
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	r.Header = hdr
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "text/event-stream")
	resp, err := httpClient.Do(r)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return nil, &HTTPError{Status: resp.StatusCode, Body: string(b)}
	}
	return resp, nil
}

// HTTPError is a non-2xx provider response.
type HTTPError struct {
	Status int
	Body   string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("provider HTTP %d: %s", e.Status, truncate(e.Body, 1000))
}

// sseLines yields (event, data) pairs from an SSE body.
func sseLines(r io.Reader, fn func(event, data string) error) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	var event string
	var data strings.Builder
	flush := func() error {
		if data.Len() == 0 {
			event = ""
			return nil
		}
		d := data.String()
		data.Reset()
		e := event
		event = ""
		return fn(e, d)
	}
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "":
			if err := flush(); err != nil {
				return err
			}
		case strings.HasPrefix(line, ":"):
		case strings.HasPrefix(line, "event:"):
			event = strings.TrimSpace(line[6:])
		case strings.HasPrefix(line, "data:"):
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(strings.TrimPrefix(line[5:], " "))
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	return flush()
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func argsOrEmpty(a json.RawMessage) json.RawMessage {
	if len(bytes.TrimSpace(a)) == 0 || !json.Valid(a) {
		return json.RawMessage("{}")
	}
	return a
}
