package llm

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestAnthropicCacheMarks(t *testing.T) {
	msgs := []Message{
		{Role: "user", Content: "hi"},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "1", Name: "ls", Args: json.RawMessage("{}")}}},
		{Role: "tool", ToolCallID: "1", Content: "a b"},
		{Role: "assistant", Content: "done"},
		{Role: "user", Content: "next"},
	}
	ar := aReq{Messages: toAnthropic(msgs), System: []aBlock{{Type: "text", Text: "sys"}},
		Tools: []aTool{{Name: "ls", InputSchema: json.RawMessage(`{}`)}}}
	markCache(&ar)
	b, _ := json.Marshal(ar)
	if n := strings.Count(string(b), `"cache_control"`); n != 3 {
		t.Fatalf("want 3 breakpoints, got %d: %s", n, b)
	}
	if ar.Messages[len(ar.Messages)-1].Content[0].Cache == nil || ar.System[0].Cache == nil {
		t.Fatal("system or last message not marked")
	}
}
