package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

type oFunc struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type oToolCall struct {
	ID           string          `json:"id"`
	Type         string          `json:"type"`
	Function     oFunc           `json:"function"`
	ExtraContent json.RawMessage `json:"extra_content,omitempty"`
}

// geminiSkipSignature is Google's documented placeholder for tool calls that
// carry no thought signature (e.g. made earlier by another model).
var geminiSkipSignature = json.RawMessage(`{"google":{"thought_signature":"skip_thought_signature_validator"}}`)

type oMsg struct {
	Role       string      `json:"role"`
	Content    any         `json:"content"` // *string, or []oPart for images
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
	Effort        string         `json:"reasoning_effort,omitempty"`
}

func strp(s string) *string { return &s }

type oPart struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	ImageURL *struct {
		URL string `json:"url"`
	} `json:"image_url,omitempty"`
}

func toOpenAI(kind, system string, msgs []Message) []oMsg {
	var out []oMsg
	if system != "" {
		out = append(out, oMsg{Role: "system", Content: strp(system)})
	}
	var pending []Message
	for i, m := range msgs {
		switch m.Role {
		case "user":
			if len(m.Images) == 0 {
				out = append(out, oMsg{Role: "user", Content: strp(nonEmpty(m.Content))})
				break
			}
			parts := []oPart{{Type: "text", Text: nonEmpty(m.Content)}}
			for _, im := range m.Images {
				ip := oPart{Type: "image_url"}
				ip.ImageURL = &struct {
					URL string `json:"url"`
				}{URL: "data:" + im.MIME + ";base64," + im.Data}
				parts = append(parts, ip)
			}
			out = append(out, oMsg{Role: "user", Content: parts})
		case "assistant":
			om := oMsg{Role: "assistant"}
			if m.Content != "" || len(m.ToolCalls) == 0 {
				om.Content = strp(m.Content)
			}
			for i, tc := range m.ToolCalls {
				otc := oToolCall{ID: tc.ID, Type: "function",
					Function: oFunc{Name: tc.Name, Arguments: string(argsOrEmpty(tc.Args))}}
				if kind == KindGemini {
					// Only the first call of a parallel batch carries the signature.
					if len(tc.Extra) > 0 {
						otc.ExtraContent = tc.Extra
					} else if i == 0 {
						otc.ExtraContent = geminiSkipSignature
					}
				}
				om.ToolCalls = append(om.ToolCalls, otc)
			}
			out = append(out, om)
		case "tool":
			c := nonEmpty(m.Content)
			if m.IsError {
				c = "ERROR: " + c
			}
			out = append(out, oMsg{Role: "tool", ToolCallID: m.ToolCallID, Content: strp(c)})
			if len(m.Images) > 0 {
				pending = append(pending, m)
			}
		}
		// Tool messages cannot carry images here, so screenshots follow the
		// batch of tool results as a user message.
		if len(pending) > 0 && (i+1 == len(msgs) || msgs[i+1].Role != "tool") {
			parts := []oPart{}
			for _, pm := range pending {
				parts = append(parts, oPart{Type: "text", Text: "Image from tool " + pm.ToolName + " (" + pm.ToolCallID + "):"})
				for _, im := range pm.Images {
					ip := oPart{Type: "image_url"}
					ip.ImageURL = &struct {
						URL string `json:"url"`
					}{URL: "data:" + im.MIME + ";base64," + im.Data}
					parts = append(parts, ip)
				}
			}
			out = append(out, oMsg{Role: "user", Content: parts})
			pending = nil
		}
	}
	return out
}

func streamOpenAI(ctx context.Context, p ProviderConfig, req Request, onText func(string)) (*Response, error) {
	or := oReq{Model: req.Model, Messages: toOpenAI(p.Kind, req.System, req.Messages), Stream: true,
		StreamOptions: map[string]any{"include_usage": true}, Effort: req.ReasoningEffort}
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
		extra    json.RawMessage
	}
	var calls []*tcAcc          // in arrival order
	byIndex := map[int]*tcAcc{} // stream index -> current accumulator
	var text strings.Builder
	err = sseLines(watched(ctx, resp.Body), func(_, data string) error {
		if data == "[DONE]" {
			return nil
		}
		var ch struct {
			Choices []struct {
				Delta struct {
					Content   string `json:"content"`
					ToolCalls []struct {
						Index        *int            `json:"index"`
						ID           string          `json:"id"`
						Function     oFunc           `json:"function"`
						ExtraContent json.RawMessage `json:"extra_content"`
					} `json:"tool_calls"`
				} `json:"delta"`
				FinishReason string `json:"finish_reason"`
			} `json:"choices"`
			Usage *struct {
				PromptTokens        int `json:"prompt_tokens"`
				CompletionTokens    int `json:"completion_tokens"`
				PromptCacheHit      int `json:"prompt_cache_hit_tokens"` // DeepSeek
				PromptTokensDetails *struct {
					CachedTokens int `json:"cached_tokens"`
				} `json:"prompt_tokens_details"`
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
			// OpenAI, Gemini and DeepSeek cache repeated prompt prefixes on
			// their own; the history is kept stable so the prefix matches.
			res.Usage.CacheRead = ch.Usage.PromptCacheHit
			if d := ch.Usage.PromptTokensDetails; d != nil && d.CachedTokens > 0 {
				res.Usage.CacheRead = d.CachedTokens
			}
			res.Usage.ReadFactor = 0.5 // conservative: most models bill 10–50%
		}
		for _, c := range ch.Choices {
			if c.Delta.Content != "" {
				text.WriteString(c.Delta.Content)
				onText(c.Delta.Content)
			}
			for j, t := range c.Delta.ToolCalls {
				idx := j
				if t.Index != nil {
					idx = *t.Index
				}
				a := byIndex[idx]
				// A new id at a known index means a new call (some servers,
				// e.g. Gemini, send each call whole without distinct indexes).
				if a == nil || (t.ID != "" && a.id != "" && t.ID != a.id) {
					a = &tcAcc{}
					byIndex[idx] = a
					calls = append(calls, a)
				}
				if len(t.ExtraContent) > 0 && string(t.ExtraContent) != "null" {
					a.extra = t.ExtraContent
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
	for n, a := range calls {
		id := a.id
		if id == "" {
			id = fmt.Sprintf("call_%d", n)
		}
		msg.ToolCalls = append(msg.ToolCalls, ToolCall{ID: id, Name: a.name, Args: argsOrEmpty(json.RawMessage(a.args.String())), Extra: a.extra})
	}
	res.Message = msg
	res.RawResponse, _ = json.Marshal(map[string]any{"message": msg, "usage": res.Usage, "finish_reason": res.StopReason})
	if err != nil {
		res.Message.ToolCalls = nil
		return res, err
	}
	return res, nil
}
