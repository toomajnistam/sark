package agent

import (
	"errors"
	"fmt"
	"strings"

	"github.com/toomajnistam/sark/internal/llm"
)

const summarySystem = `You compress the history of a conversation between a user and a coding agent so the agent can continue the work with a much smaller context.
Write a dense, factual summary in the conversation's language. Keep: the user's goals and constraints, decisions made, files and paths touched and what changed, commands run and their important results/errors, remote servers involved, open problems, and the exact next steps. Drop pleasantries and verbose tool output. Use short bullet points.`

// summarize folds the older part of the conversation into chat.Summary,
// keeping roughly the most recent quarter of the context window verbatim.
func (a *Agent) summarize(r *Run, e *runEnv) error {
	rows, err := a.st.Messages(e.chat.ID, e.chat.SummarizedUpto)
	if err != nil {
		return err
	}
	if len(rows) < 4 {
		return errors.New("not enough messages to summarize")
	}
	keepBudget := e.price.Context / 4 // tokens kept verbatim
	if e.settings.SummarizeLevel == "lean" {
		keepBudget = min(keepBudget, leanKeep)
	}
	tokens := 0
	cut := len(rows)
	for i := len(rows) - 1; i >= 0; i-- {
		tokens += approxTokens(rows[i].Msg)
		if tokens > keepBudget {
			break
		}
		cut = i
	}
	// a valid cut starts at a user or assistant message (never splits a
	// tool call from its result); move forward to the next one
	for cut < len(rows) && rows[cut].Msg.Role == "tool" {
		cut++
	}
	if cut >= len(rows) {
		// the tail alone is bigger than the budget: keep only the last turn
		cut = len(rows) - 1
		for cut > 0 && rows[cut].Msg.Role == "tool" {
			cut--
		}
	}
	if cut <= 0 {
		// everything fits the budget (system prompt/tools dominate): keep
		// only the latest user turn verbatim
		for i := len(rows) - 1; i > 0; i-- {
			if rows[i].Msg.Role == "user" {
				cut = i
				break
			}
		}
	}
	if cut <= 0 {
		return errors.New("nothing old enough to summarize")
	}

	var tr strings.Builder
	for _, m := range rows[:cut] {
		tr.WriteString(render(m.Msg))
		tr.WriteString("\n")
	}
	text := tr.String()
	if limit := e.price.Context * 3; len(text) > limit { // ~0.75 of the window in tokens
		h := limit / 3
		text = text[:h] + "\n…[middle omitted]…\n" + text[len(text)-(limit-h):]
	}
	prompt := "Conversation to summarize:\n\n" + text
	if e.chat.Summary != "" {
		prompt = "Existing summary of even earlier history (merge it in):\n" + e.chat.Summary + "\n\n" + prompt
	}
	r.emit("notice", "Summarizing older context…")
	req := llm.Request{Model: e.chat.Model, System: summarySystem,
		Messages: []llm.Message{{Role: "user", Content: prompt}}, MaxTokens: 4096}
	resp, err := llm.Stream(r.ctx, e.pc, req, nil)
	if err != nil {
		return err
	}
	cost := Cost(e.price, resp.Usage)
	_ = a.st.AddChatCost(e.chat.ID, cost, e.chat.LastContextTokens, resp.Usage.InputTokens, resp.Usage.OutputTokens)
	sum := strings.TrimSpace(resp.Message.Content)
	if sum == "" {
		return errors.New("empty summary")
	}
	upto := rows[cut-1].ID
	if err := a.st.SetSummary(e.chat.ID, sum, upto); err != nil {
		return err
	}
	a.trace(r, "summary", map[string]any{"summary": sum, "summarized_upto_message": upto, "usage": resp.Usage, "cost": cost})
	r.emit("summary", map[string]any{"upto": upto, "cost": cost})
	if c, err := a.st.GetChat(e.chat.ID); err == nil {
		r.emit("cost", map[string]any{"total": c.Cost, "cap": c.CostCap, "priced": e.priced})
	}
	return nil
}

func approxTokens(m llm.Message) int {
	n := len(m.Content)
	for _, tc := range m.ToolCalls {
		n += len(tc.Args) + len(tc.Name)
	}
	return n/4 + 4
}

func render(m llm.Message) string {
	switch m.Role {
	case "user":
		return "USER: " + m.Content
	case "assistant":
		s := "ASSISTANT: " + m.Content
		for _, tc := range m.ToolCalls {
			s += fmt.Sprintf("\n  [tool call %s %s]", tc.Name, cut(string(tc.Args), 1500))
		}
		return s
	case "tool":
		prefix := "TOOL RESULT"
		if m.IsError {
			prefix = "TOOL ERROR"
		}
		return fmt.Sprintf("%s (%s): %s", prefix, m.ToolName, cut(m.Content, 2000))
	}
	return ""
}

func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
