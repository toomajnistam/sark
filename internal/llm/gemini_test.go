package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGeminiToolCallsAndModels(t *testing.T) {
	var lastBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1beta/models":
			if r.Header.Get("x-goog-api-key") != "k" {
				w.WriteHeader(401)
				return
			}
			io.WriteString(w, `{"models":[{"name":"models/gemini-2.5-pro","supportedGenerationMethods":["generateContent"]},{"name":"models/text-embedding-004","supportedGenerationMethods":["embedContent"]},{"name":"models/gemini-3-pro-preview","supportedGenerationMethods":["generateContent"]}]}`)
		case "/v1beta/openai/chat/completions":
			b, _ := io.ReadAll(r.Body)
			lastBody = string(b)
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, `data: {"choices":[{"delta":{"tool_calls":[{"id":"a","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"x\"}"},"extra_content":{"google":{"thought_signature":"SIG"}}},{"id":"b","type":"function","function":{"name":"list_dir","arguments":"{}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":5,"completion_tokens":7}}`+"\n\ndata: [DONE]\n\n")
		}
	}))
	defer srv.Close()
	p := ProviderConfig{Kind: KindGemini, BaseURL: srv.URL + "/v1beta/openai", APIKey: "k"}
	ms, err := ListModels(context.Background(), p)
	if err != nil || len(ms) != 2 || ms[0] != "gemini-3-pro-preview" {
		t.Fatalf("models %v %v", ms, err)
	}
	res, err := Stream(context.Background(), p, Request{Model: "gemini-2.5-pro", Messages: []Message{{Role: "user", Content: "hi"}}}, nil)
	if err != nil || len(res.Message.ToolCalls) != 2 || res.Usage.OutputTokens != 7 {
		t.Fatalf("res %+v %v", res, err)
	}
	if !strings.Contains(string(res.Message.ToolCalls[0].Extra), "SIG") {
		t.Fatal("signature lost")
	}
	// echo back
	msgs := []Message{{Role: "user", Content: "hi"}, res.Message,
		{Role: "tool", ToolCallID: "a", Content: "ok"}, {Role: "tool", ToolCallID: "b", Content: "ok"}}
	if _, err := Stream(context.Background(), p, Request{Model: "m", Messages: msgs}, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(lastBody, `"thought_signature":"SIG"`) {
		t.Fatalf("signature not echoed: %s", lastBody)
	}
	// non-gemini must not send extra_content
	b, _ := json.Marshal(toOpenAI(KindOpenAI, "", msgs))
	if strings.Contains(string(b), "extra_content") {
		t.Fatal("extra_content leaked to openai")
	}
}
