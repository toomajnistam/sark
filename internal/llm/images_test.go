package llm

import (
	"encoding/json"
	"strings"
	"testing"
)

func imgMsgs() []Message {
	return []Message{
		{Role: "user", Content: "look"},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "a", Name: "browser_screenshot", Args: json.RawMessage(`{}`)}, {ID: "b", Name: "shell", Args: json.RawMessage(`{}`)}}},
		{Role: "tool", ToolCallID: "a", ToolName: "browser_screenshot", Content: "shot", Images: []Image{{MIME: "image/jpeg", Data: "QUJD"}}},
		{Role: "tool", ToolCallID: "b", ToolName: "shell", Content: "ok"},
	}
}

func TestOpenAIImagesAfterToolBatch(t *testing.T) {
	out := toOpenAI("openai_compat", "", imgMsgs())
	roles := []string{}
	for _, m := range out {
		roles = append(roles, m.Role)
	}
	if strings.Join(roles, ",") != "user,assistant,tool,tool,user" {
		t.Fatalf("roles %v", roles)
	}
	b, _ := json.Marshal(out[4])
	if !strings.Contains(string(b), `"url":"data:image/jpeg;base64,QUJD"`) {
		t.Fatalf("no image: %s", b)
	}
}

func TestAnthropicImageInToolResult(t *testing.T) {
	out := toAnthropic(imgMsgs())
	b, _ := json.Marshal(out)
	if !strings.Contains(string(b), `"type":"image","source":{"type":"base64","media_type":"image/jpeg","data":"QUJD"}`) {
		t.Fatalf("no image block: %s", b)
	}
}
