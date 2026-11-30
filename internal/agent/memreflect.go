package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/toomajnistam/sark/internal/llm"
	"github.com/toomajnistam/sark/internal/store"
)

const memSystem = `You maintain a short list of long-term notes about one user of a coding agent, so future chats know them without asking again.
Read the new conversation and the existing notes. Return only JSON: {"add":["..."],"update":[{"id":1,"text":"..."}],"delete":[2]}
Save durable things: who they are, their languages, stack and tools, servers and what runs on them, projects and their purpose, conventions, how they like answers (language, length, tone), recurring decisions and rules they set.
Do not save: secrets, passwords, tokens, keys, IPs with credentials, one-off task details, temporary errors, things the agent did.
Each note is one short sentence in the user's own language. Prefer updating an existing note over adding a near-duplicate; delete notes the conversation proves wrong. If nothing is worth keeping return {"add":[],"update":[],"delete":[]}.`

const maxMemories = 80

// reflectMemory runs after a task ends and saves what is worth remembering
// from the new part of the chat. It never blocks the chat.
func (a *Agent) reflectMemory(chatID int64) {
	defer func() {
		if p := recover(); p != nil {
			log.Printf("memory reflect panic: %v", p)
		}
	}()
	e, err := a.env(chatID)
	if err != nil || !e.settings.MemoryEnabled || e.settings.MemoryAuto == "off" {
		return
	}
	key := "memscan:" + strconv.FormatInt(chatID, 10)
	last, _ := a.st.GetKV(key)
	after, _ := strconv.ParseInt(last, 10, 64)
	rows, err := a.st.Messages(chatID, after)
	if err != nil || len(rows) == 0 {
		return
	}
	var tr strings.Builder
	userChars := 0
	for _, m := range rows {
		switch m.Msg.Role {
		case "user":
			userChars += len(m.Msg.Content)
			tr.WriteString("USER: " + clipStr(m.Msg.Content, 4000) + "\n")
		case "assistant":
			if strings.TrimSpace(m.Msg.Content) != "" {
				tr.WriteString("AGENT: " + clipStr(m.Msg.Content, 600) + "\n")
			}
		}
	}
	newLast := strconv.FormatInt(rows[len(rows)-1].ID, 10)
	if userChars < 30 {
		_ = a.st.SetKV(key, newLast)
		return
	}
	mems, _ := a.st.ListMemories()
	var ex strings.Builder
	for _, m := range mems {
		fmt.Fprintf(&ex, "#%d %s\n", m.ID, m.Text)
	}
	if ex.Len() == 0 {
		ex.WriteString("(none)\n")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	req := llm.Request{Model: e.chat.Model, System: memSystem, MaxTokens: 1500,
		Messages: []llm.Message{{Role: "user", Content: "Existing notes:\n" + ex.String() + "\nNew conversation:\n" + tr.String()}}}
	resp, err := llm.Stream(ctx, e.pc, req, nil)
	if err != nil {
		log.Printf("memory reflect: %v", err)
		return
	}
	_ = a.st.AddChatCost(chatID, Cost(e.price, resp.Usage), e.chat.LastContextTokens, resp.Usage.InputTokens, resp.Usage.OutputTokens)
	n := applyMemoryJSON(a.st, chatID, resp.Message.Content, len(mems))
	_ = a.st.SetKV(key, newLast)
	if n > 0 {
		log.Printf("memory: %d change(s) from chat %d", n, chatID)
	}
}

type memOps struct {
	Add    []string `json:"add"`
	Update []struct {
		ID   int64  `json:"id"`
		Text string `json:"text"`
	} `json:"update"`
	Delete []int64 `json:"delete"`
}

func parseMemOps(s string) (memOps, bool) {
	var ops memOps
	i, j := strings.Index(s, "{"), strings.LastIndex(s, "}")
	if i < 0 || j <= i {
		return ops, false
	}
	return ops, json.Unmarshal([]byte(s[i:j+1]), &ops) == nil
}

type memStore interface {
	SaveMemory(*store.Memory) error
	DeleteMemory(int64) error
	ListMemories() ([]store.Memory, error)
}

func applyMemoryJSON(st memStore, chatID int64, out string, have int) int {
	ops, ok := parseMemOps(out)
	if !ok {
		return 0
	}
	cur, _ := st.ListMemories()
	known := map[int64]bool{}
	for _, m := range cur {
		known[m.ID] = true
	}
	n := 0
	for _, id := range ops.Delete {
		if known[id] && st.DeleteMemory(id) == nil {
			n++
			have--
		}
	}
	for _, u := range ops.Update {
		t := strings.TrimSpace(u.Text)
		if known[u.ID] && t != "" && !looksSecret(t) {
			if st.SaveMemory(&store.Memory{ID: u.ID, Text: clipStr(t, 300), ChatID: chatID}) == nil {
				n++
			}
		}
	}
	for _, t := range ops.Add {
		t = strings.TrimSpace(t)
		if t == "" || looksSecret(t) || have >= maxMemories {
			continue
		}
		if st.SaveMemory(&store.Memory{Text: clipStr(t, 300), ChatID: chatID}) == nil {
			n++
			have++
		}
	}
	return n
}

func looksSecret(t string) bool {
	l := strings.ToLower(t)
	for _, k := range []string{"password", "passwd", "token", "api key", "apikey", "secret", "-----begin", "sk-", "ghp_", "github_pat_", "رمز"} {
		if strings.Contains(l, k) {
			return true
		}
	}
	return false
}

func clipStr(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
