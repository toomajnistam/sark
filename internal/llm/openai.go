package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
)

type oFunc struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type oToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function oFunc  `json:"function"`
}

type oMsg struct {
	Role       string      `json:"role"`
	Content    *string     `json:"content"`
	ToolCalls  []oToolCall `json:"tool_calls,omitempty"`
	ToolCallID string      `json:"tool_call_id,omitempty"`
}

type oToolDef struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

type oReq struct {
	Model         string         `json:"model"`
	Messages      []oMsg         `json:"messages"`
	Tools         []oToolDef     `json:"tools,omitempty"`
	Stream        bool           `json:"stream"`
	StreamOptions map[string]any `json:"stream_options,omitempty"`
}

func strp(s string) *string { return &s }

func toOpenAI(system string, msgs []Message) []oMsg {
	var out []oMsg
	if system != "" {
		out = append(out, oMsg{Role: "system", Content: strp(system)})
	}
	for _, m := range msgs {
		switch m.Role {
		case "user":
			out = append(out, oMsg{Role: "user", Content: strp(nonEmpty(m.Content))})
		case "assistant":
			om := oMsg{Role: "assistant"}
			if m.Content != "" || len(m.ToolCalls) == 0 {
				om.Content = strp(m.Content)
			}
			for _, tc := range m.ToolCalls {
				om.ToolCalls = append(om.ToolCalls, oToolCall{ID: tc.ID, Type: "function",
					Function: oFunc{Name: tc.Name, Arguments: string(argsOrEmpty(tc.Args))}})
			}
			out = append(out, om)
		case "tool":
			c := nonEmpty(m.Content)
			if m.IsError {
				c = "ERROR: " + c
			}
			out = append(out, oMsg{Role: "tool", ToolCallID: m.ToolCallID, Content: strp(c)})
		}
	}
	return out
}

func streamOpenAI(ctx context.Context, p ProviderConfig, req Request, onText func(string)) (*Response, error) {
	or := oReq{Model: req.Model, Messages: toOpenAI(req.System, req.Messages), Stream: true,
		StreamOptions: map[string]any{"include_usage": true}}
	for _, t := range req.Tools {
		var d oToolDef
		d.Type = "function"
		d.Function.Name = t.Name
		d.Function.Description = t.Description
		d.Function.Parameters = t.Schema
		or.Tools = append(or.Tools, d)
	}
	hdr := http.Header{}
	if p.APIKey != "" {
		hdr.Set("Authorization", "Bearer "+p.APIKey)
	}
	hdr.Set("HTTP-Referer", "https://github.com/toomajnistam/sark") // OpenRouter attribution, harmless elsewhere
	body, err := json.Marshal(or)
	if err != nil {
		return nil, err
	}
	res := &Response{RawRequest: body}
	resp, err := doStream(ctx, p.base()+"/chat/completions", hdr, body)
	var he *HTTPError
	if err != nil && errors.As(err, &he) && he.Status == 400 && strings.Contains(he.Body, "stream_options") {
		// Some compatible servers reject stream_options; retry without it.
		or.StreamOptions = nil
		body, _ = json.Marshal(or)
		res.RawRequest = body
		resp, err = doStream(ctx, p.base()+"/chat/completions", hdr, body)
	}
	if err != nil {
		return res, err
	}
	defer resp.Body.Close()

	type tcAcc struct {
		id, name string
		args     strings.Builder
	}
	calls := map[int]*tcAcc{}
	var text strings.Builder
	err = sseLines(resp.Body, func(_, data string) error {
		if data == "[DONE]" {
			return nil
		}
		var ch struct {
			Choices []struct {
				Delta struct {
					Content   string `json:"content"`
					ToolCalls []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Function oFunc  `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
				FinishReason string `json:"finish_reason"`
			} `json:"choices"`
			Usage *struct {
				PromptTokens     int `json:"prompt_tokens"`
				CompletionTokens int `json:"completion_tokens"`
			} `json:"usage"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(data), &ch); err != nil {
			return nil
		}
		if ch.Error != nil {
			return fmt.Errorf("provider stream error: %s", ch.Error.Message)
		}
		if ch.Usage != nil {
			res.Usage.InputTokens = ch.Usage.PromptTokens
			res.Usage.OutputTokens = ch.Usage.CompletionTokens
		}
		for _, c := range ch.Choices {
			if c.Delta.Content != "" {
				text.WriteString(c.Delta.Content)
				onText(c.Delta.Content)
			}
			for _, t := range c.Delta.ToolCalls {
				a := calls[t.Index]
				if a == nil {
					a = &tcAcc{}
					calls[t.Index] = a
				}
				if t.ID != "" {
					a.id = t.ID
				}
				if t.Function.Name != "" {
					a.name += t.Function.Name
				}
				a.args.WriteString(t.Function.Arguments)
			}
			if c.FinishReason != "" {
				res.StopReason = c.FinishReason
			}
		}
		return nil
	})
	msg := Message{Role: "assistant", Content: text.String()}
	idx := make([]int, 0, len(calls))
	for i := range calls {
		idx = append(idx, i)
	}
	sort.Ints(idx)
	for n, i := range idx {
		a := calls[i]
		id := a.id
		if id == "" {
			id = fmt.Sprintf("call_%d", n)
		}
		msg.ToolCalls = append(msg.ToolCalls, ToolCall{ID: id, Name: a.name, Args: argsOrEmpty(json.RawMessage(a.args.String()))})
	}
	res.Message = msg
	res.RawResponse, _ = json.Marshal(map[string]any{"message": msg, "usage": res.Usage, "finish_reason": res.StopReason})
	if err != nil {
		res.Message.ToolCalls = nil
		return res, err
	}
	return res, nil
}
