package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

type aBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Content   any             `json:"content,omitempty"`
	IsError   bool            `json:"is_error,omitempty"`
	Source    *aSource        `json:"source,omitempty"`
}

type aSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
}

type aMsg struct {
	Role    string   `json:"role"`
	Content []aBlock `json:"content"`
}

type aTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
}

type aReq struct {
	Model     string  `json:"model"`
	MaxTokens int     `json:"max_tokens"`
	System    string  `json:"system,omitempty"`
	Messages  []aMsg  `json:"messages"`
	Tools     []aTool `json:"tools,omitempty"`
	Stream    bool    `json:"stream"`
}

func toAnthropic(msgs []Message) []aMsg {
	var out []aMsg
	add := func(role string, b aBlock) {
		if n := len(out); n > 0 && out[n-1].Role == role {
			out[n-1].Content = append(out[n-1].Content, b)
			return
		}
		out = append(out, aMsg{Role: role, Content: []aBlock{b}})
	}
	for _, m := range msgs {
		switch m.Role {
		case "user":
			add("user", aBlock{Type: "text", Text: nonEmpty(m.Content)})
		case "assistant":
			if m.Content != "" {
				add("assistant", aBlock{Type: "text", Text: m.Content})
			}
			for _, tc := range m.ToolCalls {
				add("assistant", aBlock{Type: "tool_use", ID: tc.ID, Name: tc.Name, Input: argsOrEmpty(tc.Args)})
			}
			if m.Content == "" && len(m.ToolCalls) == 0 {
				add("assistant", aBlock{Type: "text", Text: "(empty)"})
			}
		case "tool":
			var content any = nonEmpty(m.Content)
			if len(m.Images) > 0 {
				parts := []aBlock{{Type: "text", Text: nonEmpty(m.Content)}}
				for _, im := range m.Images {
					parts = append(parts, aBlock{Type: "image", Source: &aSource{Type: "base64", MediaType: im.MIME, Data: im.Data}})
				}
				content = parts
			}
			add("user", aBlock{Type: "tool_result", ToolUseID: m.ToolCallID, Content: content, IsError: m.IsError})
		}
	}
	// Tool results must come first in a user turn; move them ahead of text.
	for i := range out {
		if out[i].Role != "user" {
			continue
		}
		var tr, other []aBlock
		for _, b := range out[i].Content {
			if b.Type == "tool_result" {
				tr = append(tr, b)
			} else {
				other = append(other, b)
			}
		}
		out[i].Content = append(tr, other...)
	}
	return out
}

func nonEmpty(s string) string {
	if strings.TrimSpace(s) == "" {
		return "(empty)"
	}
	return s
}

func streamAnthropic(ctx context.Context, p ProviderConfig, req Request, onText func(string)) (*Response, error) {
	mt := req.MaxTokens
	if mt <= 0 {
		mt = 8192
	}
	ar := aReq{Model: req.Model, MaxTokens: mt, System: req.System, Messages: toAnthropic(req.Messages), Stream: true}
	for _, t := range req.Tools {
		ar.Tools = append(ar.Tools, aTool{Name: t.Name, Description: t.Description, InputSchema: t.Schema})
	}
	body, err := json.Marshal(ar)
	if err != nil {
		return nil, err
	}
	hdr := http.Header{}
	hdr.Set("x-api-key", p.APIKey)
	hdr.Set("anthropic-version", "2023-06-01")
	res := &Response{RawRequest: body}
	resp, err := doStream(ctx, p.base()+"/v1/messages", hdr, body)
	if err != nil {
		return res, err
	}
	defer resp.Body.Close()

	type block struct {
		typ, id, name string
		text, json    strings.Builder
	}
	var blocks []*block
	var cur *block
	msg := Message{Role: "assistant"}
	err = sseLines(watched(ctx, resp.Body), func(event, data string) error {
		var ev struct {
			Type    string `json:"type"`
			Message struct {
				Usage struct {
					InputTokens              int `json:"input_tokens"`
					CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
					CacheReadInputTokens     int `json:"cache_read_input_tokens"`
					OutputTokens             int `json:"output_tokens"`
				} `json:"usage"`
			} `json:"message"`
			ContentBlock struct {
				Type string `json:"type"`
				ID   string `json:"id"`
				Name string `json:"name"`
				Text string `json:"text"`
			} `json:"content_block"`
			Delta struct {
				Type        string `json:"type"`
				Text        string `json:"text"`
				PartialJSON string `json:"partial_json"`
				StopReason  string `json:"stop_reason"`
			} `json:"delta"`
			Usage struct {
				OutputTokens int `json:"output_tokens"`
			} `json:"usage"`
			Error struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			return nil
		}
		switch ev.Type {
		case "message_start":
			u := ev.Message.Usage
			res.Usage.InputTokens = u.InputTokens + u.CacheCreationInputTokens + u.CacheReadInputTokens
			res.Usage.OutputTokens = u.OutputTokens
		case "content_block_start":
			cur = &block{typ: ev.ContentBlock.Type, id: ev.ContentBlock.ID, name: ev.ContentBlock.Name}
			if ev.ContentBlock.Text != "" {
				cur.text.WriteString(ev.ContentBlock.Text)
				onText(ev.ContentBlock.Text)
			}
			blocks = append(blocks, cur)
		case "content_block_delta":
			if cur == nil {
				return nil
			}
			switch ev.Delta.Type {
			case "text_delta":
				cur.text.WriteString(ev.Delta.Text)
				onText(ev.Delta.Text)
			case "input_json_delta":
				cur.json.WriteString(ev.Delta.PartialJSON)
			}
		case "content_block_stop":
			cur = nil
		case "message_delta":
			if ev.Delta.StopReason != "" {
				res.StopReason = ev.Delta.StopReason
			}
			if ev.Usage.OutputTokens > 0 {
				res.Usage.OutputTokens = ev.Usage.OutputTokens
			}
		case "error":
			return fmt.Errorf("anthropic stream error: %s: %s", ev.Error.Type, ev.Error.Message)
		}
		return nil
	})
	var text strings.Builder
	for _, b := range blocks {
		switch b.typ {
		case "text":
			text.WriteString(b.text.String())
		case "tool_use":
			msg.ToolCalls = append(msg.ToolCalls, ToolCall{ID: b.id, Name: b.name, Args: argsOrEmpty(json.RawMessage(b.json.String()))})
		}
	}
	msg.Content = text.String()
	res.Message = msg
	res.RawResponse, _ = json.Marshal(map[string]any{"message": msg, "usage": res.Usage, "stop_reason": res.StopReason})
	if err != nil {
		// keep partial text but drop incomplete tool calls on error/cancel
		res.Message.ToolCalls = nil
		return res, err
	}
	return res, nil
}
