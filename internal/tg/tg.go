// Package tg connects sark to a Telegram bot: chat with the agent from
// Telegram as in the web panel, answer approvals with buttons, and get told
// when a run ends. It uses long polling, so no public URL is needed.
package tg

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/toomajnistam/sark/internal/agent"
	"github.com/toomajnistam/sark/internal/llm"
	"github.com/toomajnistam/sark/internal/secret"
	"github.com/toomajnistam/sark/internal/store"
)

const (
	kToken  = "tg_token"  // encrypted bot token
	kOwner  = "tg_owner"  // paired Telegram chat id
	kPair   = "tg_pair"   // pairing code shown in Settings
	kActive = "tg_active" // sark chat the Telegram conversation is in
	kNotify = "tg_notify" // "off" disables run-end notices for other chats
	kProxy  = "tg_proxy"  // optional http(s):// or socks5:// proxy for api.telegram.org
)

// client returns an HTTP client that uses the saved proxy, if any.
func (b *Bot) client() *http.Client {
	p, _ := b.st.GetKV(kProxy)
	if p == "" {
		return http.DefaultClient
	}
	u, err := url.Parse(p)
	if err != nil {
		return http.DefaultClient
	}
	return &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(u), ForceAttemptHTTP2: true}}
}

// SetProxy saves the proxy ("" for none) and reconnects.
func (b *Bot) SetProxy(p string) error {
	p = strings.TrimSpace(p)
	if p != "" {
		u, err := url.Parse(p)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "socks5" && u.Scheme != "socks5h") {
			return errors.New("proxy must look like socks5://host:port or http://host:port")
		}
	}
	if err := b.st.SetKV(kProxy, p); err != nil {
		return err
	}
	b.Start()
	return nil
}

// Bot is the Telegram connection.
type Bot struct {
	st  *store.Store
	box *secret.Box
	ag  *agent.Agent
	api string

	mu       sync.Mutex
	cancel   context.CancelFunc
	username string
	lastErr  string
	approvs  map[string][2]string // short id -> chat id, call id
	nextAp   int
	watching map[int64]bool
}

// New creates the bot manager; call Start to connect.
func New(st *store.Store, box *secret.Box, ag *agent.Agent) *Bot {
	api := os.Getenv("SARK_TELEGRAM_API")
	if api == "" {
		api = "https://api.telegram.org"
	}
	b := &Bot{st: st, box: box, ag: ag, api: strings.TrimRight(api, "/"), approvs: map[string][2]string{}, watching: map[int64]bool{}}
	ag.OnStart = b.onRun
	return b
}

// Status is shown in Settings.
type Status struct {
	Connected bool   `json:"connected"`
	Username  string `json:"username,omitempty"`
	Paired    bool   `json:"paired"`
	PairCode  string `json:"pair_code,omitempty"`
	Notify    bool   `json:"notify"`
	Proxy     string `json:"proxy,omitempty"`
	Error     string `json:"error,omitempty"`
}

func (b *Bot) token() string {
	enc, _ := b.st.GetKV(kToken)
	if enc == "" {
		return ""
	}
	t, err := b.box.Decrypt(enc)
	if err != nil {
		return ""
	}
	return t
}

func (b *Bot) owner() int64 {
	v, _ := b.st.GetKV(kOwner)
	n, _ := strconv.ParseInt(v, 10, 64)
	return n
}

// Status reports the connection state.
func (b *Bot) Status() Status {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := Status{Connected: b.username != "", Username: b.username, Paired: b.owner() != 0, Error: b.lastErr}
	n, _ := b.st.GetKV(kNotify)
	s.Notify = n != "off"
	s.Proxy, _ = b.st.GetKV(kProxy)
	if !s.Paired && b.token() != "" {
		s.PairCode, _ = b.st.GetKV(kPair)
	}
	return s
}

// SetToken checks and saves a bot token ("" disconnects), then reconnects.
func (b *Bot) SetToken(ctx context.Context, tok string) error {
	tok = strings.TrimSpace(tok)
	if tok == "" {
		_ = b.st.SetKV(kToken, "")
		_ = b.st.SetKV(kOwner, "")
		b.Start()
		return nil
	}
	var me struct {
		Username string `json:"username"`
	}
	if err := b.call(ctx, tok, "getMe", nil, &me); err != nil {
		return fmt.Errorf("Telegram rejected the token: %v", err)
	}
	enc, err := b.box.Encrypt(tok)
	if err != nil {
		return err
	}
	if err := b.st.SetKV(kToken, enc); err != nil {
		return err
	}
	_ = b.st.SetKV(kOwner, "")
	_ = b.st.SetKV(kPair, newCode())
	b.Start()
	return nil
}

// SetNotify turns run-end notices on or off.
func (b *Bot) SetNotify(on bool) error {
	v := "off"
	if on {
		v = ""
	}
	return b.st.SetKV(kNotify, v)
}

// Unpair forgets the paired Telegram account and makes a new code.
func (b *Bot) Unpair() error {
	_ = b.st.SetKV(kOwner, "")
	return b.st.SetKV(kPair, newCode())
}

func newCode() string {
	n, _ := rand.Int(rand.Reader, big.NewInt(900000))
	return fmt.Sprintf("%06d", n.Int64()+100000)
}

// Start (re)connects with the saved token.
func (b *Bot) Start() {
	b.mu.Lock()
	if b.cancel != nil {
		b.cancel()
		b.cancel = nil
	}
	b.username, b.lastErr = "", ""
	b.mu.Unlock()
	tok := b.token()
	if tok == "" {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	b.mu.Lock()
	b.cancel = cancel
	b.mu.Unlock()
	go b.poll(ctx, tok)
}

// ---------- Telegram API ----------

func (b *Bot) call(ctx context.Context, tok, method string, params any, out any) error {
	var body io.Reader
	if params != nil {
		data, _ := json.Marshal(params)
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, "POST", b.api+"/bot"+tok+"/"+method, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.client().Do(req)
	if err != nil {
		return errors.New(strings.ReplaceAll(err.Error(), tok, "***"))
	}
	defer resp.Body.Close()
	var r struct {
		OK          bool            `json:"ok"`
		Result      json.RawMessage `json:"result"`
		Description string          `json:"description"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if !r.OK {
		return errors.New(r.Description)
	}
	if out != nil {
		return json.Unmarshal(r.Result, out)
	}
	return nil
}

func (b *Bot) send(chatID int64, text string, markup any) int64 {
	tok := b.token()
	if tok == "" || chatID == 0 {
		return 0
	}
	var last int64
	for _, part := range split(text, 4000) {
		p := map[string]any{"chat_id": chatID, "text": part, "disable_web_page_preview": true}
		if markup != nil {
			p["reply_markup"] = markup
		}
		var m struct {
			MessageID int64 `json:"message_id"`
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		if err := b.call(ctx, tok, "sendMessage", p, &m); err != nil {
			log.Printf("telegram: send: %v", err)
		}
		cancel()
		last = m.MessageID
	}
	return last
}

func split(s string, n int) []string {
	s = strings.TrimSpace(s)
	if s == "" {
		return []string{"(empty)"}
	}
	var out []string
	for len(s) > n {
		cut := strings.LastIndex(s[:n], "\n")
		if cut < n/2 {
			cut = n
			for cut > 0 && !utf8.RuneStart(s[cut]) {
				cut--
			}
		}
		out = append(out, s[:cut])
		s = strings.TrimLeft(s[cut:], "\n")
	}
	return append(out, s)
}

type update struct {
	UpdateID int64    `json:"update_id"`
	Message  *message `json:"message"`
	Callback *struct {
		ID      string   `json:"id"`
		Data    string   `json:"data"`
		Message *message `json:"message"`
	} `json:"callback_query"`
}

type message struct {
	MessageID int64 `json:"message_id"`
	Chat      struct {
		ID   int64  `json:"id"`
		Type string `json:"type"`
	} `json:"chat"`
	Text    string `json:"text"`
	Caption string `json:"caption"`
	Photo   []struct {
		FileID   string `json:"file_id"`
		FileSize int    `json:"file_size"`
	} `json:"photo"`
	Document *struct {
		FileID   string `json:"file_id"`
		FileName string `json:"file_name"`
		MIME     string `json:"mime_type"`
		FileSize int    `json:"file_size"`
	} `json:"document"`
}

func (b *Bot) poll(ctx context.Context, tok string) {
	var me struct {
		Username string `json:"username"`
	}
	for {
		if err := b.call(ctx, tok, "getMe", nil, &me); err == nil {
			break
		} else {
			b.setErr(err.Error())
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(30 * time.Second):
		}
	}
	b.mu.Lock()
	b.username, b.lastErr = me.Username, ""
	b.mu.Unlock()
	_ = b.call(ctx, tok, "setMyCommands", map[string]any{"commands": []map[string]string{
		{"command": "new", "description": "Start a new chat"},
		{"command": "chats", "description": "Switch to another chat"},
		{"command": "status", "description": "What is happening now"},
		{"command": "stop", "description": "Stop the running task"},
		{"command": "pause", "description": "Pause after the current step"},
		{"command": "resume", "description": "Continue a paused task"},
		{"command": "auto", "description": "Turn approvals off or back on"},
		{"command": "help", "description": "How to use this bot"},
	}}, nil)
	var offset int64
	for ctx.Err() == nil {
		var ups []update
		pctx, cancel := context.WithTimeout(ctx, 70*time.Second)
		err := b.call(pctx, tok, "getUpdates", map[string]any{"offset": offset, "timeout": 50, "allowed_updates": []string{"message", "callback_query"}}, &ups)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			b.setErr(err.Error())
			time.Sleep(5 * time.Second)
			continue
		}
		b.setErr("")
		for _, u := range ups {
			offset = u.UpdateID + 1
			b.handle(ctx, tok, u)
		}
	}
}

func (b *Bot) setErr(s string) {
	b.mu.Lock()
	b.lastErr = s
	b.mu.Unlock()
}

// ---------- incoming ----------

func (b *Bot) handle(ctx context.Context, tok string, u update) {
	if cb := u.Callback; cb != nil && cb.Message != nil {
		if cb.Message.Chat.ID != b.owner() {
			return
		}
		b.callback(ctx, tok, cb.ID, cb.Data, cb.Message)
		return
	}
	m := u.Message
	if m == nil || m.Chat.Type != "private" {
		return
	}
	text := strings.TrimSpace(m.Text)
	owner := b.owner()
	if owner == 0 {
		code, _ := b.st.GetKV(kPair)
		given := strings.TrimSpace(strings.TrimPrefix(text, "/start"))
		if code != "" && given == code {
			_ = b.st.SetKV(kOwner, strconv.FormatInt(m.Chat.ID, 10))
			_ = b.st.SetKV(kPair, "")
			b.send(m.Chat.ID, "Connected to sark ✅\nWrite to me here just like in the web panel. /help shows the commands.", nil)
			return
		}
		b.send(m.Chat.ID, "This bot belongs to a sark server. Send the pairing code shown in sark → Settings → Telegram.", nil)
		return
	}
	if m.Chat.ID != owner {
		b.send(m.Chat.ID, "This bot is private.", nil)
		return
	}
	if strings.HasPrefix(text, "/") {
		b.command(m.Chat.ID, text)
		return
	}
	if text == "" {
		text = strings.TrimSpace(m.Caption)
	}
	var images []llm.Image
	if len(m.Photo) > 0 {
		ph := m.Photo[len(m.Photo)-1]
		data, err := b.download(ctx, tok, ph.FileID, 10<<20)
		if err != nil {
			b.send(owner, "Could not get the photo: "+err.Error(), nil)
			return
		}
		images = append(images, llm.Image{MIME: "image/jpeg", Data: base64.StdEncoding.EncodeToString(data)})
	}
	if d := m.Document; d != nil {
		if d.FileSize > 5<<20 {
			b.send(owner, "That file is too big (5 MB max).", nil)
			return
		}
		data, err := b.download(ctx, tok, d.FileID, 5<<20)
		if err != nil {
			b.send(owner, "Could not get the file: "+err.Error(), nil)
			return
		}
		switch {
		case strings.HasPrefix(d.MIME, "image/"):
			images = append(images, llm.Image{MIME: d.MIME, Data: base64.StdEncoding.EncodeToString(data)})
		case utf8.Valid(data) && !bytes.ContainsRune(data, 0) && len(data) <= 300<<10:
			text += fmt.Sprintf("\n\n[Attached file: %s]\n```\n%s\n```", d.FileName, strings.TrimRight(string(data), "\n"))
		default:
			b.send(owner, "Only images and text/code files (up to 300 KB) can be sent.", nil)
			return
		}
	}
	if strings.TrimSpace(text) == "" && len(images) == 0 {
		return
	}
	if strings.TrimSpace(text) == "" {
		text = "(image attached)"
	}
	chatID, err := b.activeChat()
	if err != nil {
		b.send(owner, err.Error(), nil)
		return
	}
	if err := b.ag.Start(chatID, text, images...); err != nil {
		if errors.Is(err, agent.ErrBusy) {
			b.send(owner, "I'm still working on the last message. Wait, or /stop it first.", nil)
			return
		}
		b.send(owner, "Could not start: "+err.Error(), nil)
	}
}

func (b *Bot) download(ctx context.Context, tok, fileID string, limit int64) ([]byte, error) {
	var f struct {
		FilePath string `json:"file_path"`
	}
	if err := b.call(ctx, tok, "getFile", map[string]any{"file_id": fileID}, &f); err != nil {
		return nil, err
	}
	req, _ := http.NewRequestWithContext(ctx, "GET", b.api+"/file/bot"+tok+"/"+f.FilePath, nil)
	resp, err := b.client().Do(req)
	if err != nil {
		return nil, errors.New("download failed")
	}
	defer resp.Body.Close()
	return io.ReadAll(io.LimitReader(resp.Body, limit))
}

// activeChat returns the sark chat Telegram talks to, creating one if needed.
func (b *Bot) activeChat() (int64, error) {
	v, _ := b.st.GetKV(kActive)
	if id, _ := strconv.ParseInt(v, 10, 64); id != 0 {
		if _, err := b.st.GetChat(id); err == nil {
			return id, nil
		}
	}
	return b.newChat()
}

func (b *Bot) newChat() (int64, error) {
	set, _ := b.st.GetSettings()
	c := store.Chat{Title: "New chat", ProviderID: set.DefaultProviderID, Model: set.DefaultModel, CostCap: set.DefaultCostCap}
	if c.ProviderID == 0 {
		if ps, _ := b.st.ListProviders(); len(ps) > 0 {
			c.ProviderID, c.Model = ps[0].ID, ps[0].DefaultModel
		}
	}
	if c.ProviderID == 0 {
		return 0, errors.New("No model provider yet. Add one in the web panel → Settings → Providers.")
	}
	if c.Model == "" {
		if p, err := b.st.GetProvider(c.ProviderID); err == nil {
			c.Model = p.DefaultModel
		}
	}
	if err := b.st.CreateChat(&c); err != nil {
		return 0, err
	}
	_ = b.st.SetKV(kActive, strconv.FormatInt(c.ID, 10))
	return c.ID, nil
}

func (b *Bot) command(owner int64, text string) {
	cmd, arg, _ := strings.Cut(text, " ")
	cmd, _, _ = strings.Cut(cmd, "@")
	switch cmd {
	case "/start", "/help":
		b.send(owner, "Write here just like in the sark web panel; photos and text files work too. Replies come back here, and approvals come as buttons.\n\n/new — new chat\n/chats — switch chat\n/status — what is happening\n/stop — stop now\n/pause — pause after this step\n/resume — continue\n/auto — turn approvals off or back on", nil)
	case "/auto":
		b.send(owner, b.toggleAuto(), nil)
	case "/new":
		id, err := b.newChat()
		if err != nil {
			b.send(owner, err.Error(), nil)
			return
		}
		if t := strings.TrimSpace(arg); t != "" {
			if c, err := b.st.GetChat(id); err == nil {
				c.Title = t
				_ = b.st.UpdateChatMeta(c)
			}
		}
		b.send(owner, "New chat started. What should I do?", nil)
	case "/chats":
		cs, _ := b.st.ListChats()
		if len(cs) == 0 {
			b.send(owner, "No chats yet. Just write a message.", nil)
			return
		}
		cur, _ := b.st.GetKV(kActive)
		var rows [][]map[string]string
		for i, c := range cs {
			if i == 10 {
				break
			}
			mark := ""
			if strconv.FormatInt(c.ID, 10) == cur {
				mark = "● "
			}
			rows = append(rows, []map[string]string{{"text": mark + clip(c.Title, 40) + stateMark(c.State), "callback_data": fmt.Sprintf("c:%d", c.ID)}})
		}
		b.send(owner, "Pick a chat:", map[string]any{"inline_keyboard": rows})
	case "/status":
		id, err := b.activeChat()
		if err != nil {
			b.send(owner, err.Error(), nil)
			return
		}
		c, _ := b.st.GetChat(id)
		b.send(owner, fmt.Sprintf("Chat: %s\nState: %s\nModel: %s\nCost: $%.4f of $%g", c.Title, c.State, c.Model, c.Cost, c.CostCap), nil)
	case "/stop", "/pause", "/resume":
		id, err := b.activeChat()
		if err != nil {
			b.send(owner, err.Error(), nil)
			return
		}
		switch cmd {
		case "/stop":
			if !b.ag.Stop(id) {
				b.send(owner, "Nothing is running.", nil)
			}
		case "/pause":
			if !b.ag.Pause(id) {
				b.send(owner, "Nothing is running.", nil)
			}
		default:
			if err := b.ag.Start(id, ""); err != nil {
				b.send(owner, "Could not resume: "+err.Error(), nil)
			} else {
				b.send(owner, "Continuing…", nil)
			}
		}
	default:
		b.send(owner, "Unknown command. /help", nil)
	}
}

func stateMark(s string) string {
	switch s {
	case "running":
		return " ⏳"
	case "paused", "capped":
		return " ⏸"
	case "error":
		return " ⚠️"
	}
	return ""
}

func (b *Bot) callback(ctx context.Context, tok, id, data string, m *message) {
	answer := func(t string) {
		_ = b.call(ctx, tok, "answerCallbackQuery", map[string]any{"callback_query_id": id, "text": t}, nil)
	}
	edit := func(t string) {
		_ = b.call(ctx, tok, "editMessageText", map[string]any{"chat_id": m.Chat.ID, "message_id": m.MessageID, "text": t}, nil)
	}
	switch {
	case strings.HasPrefix(data, "c:"):
		cid, _ := strconv.ParseInt(data[2:], 10, 64)
		c, err := b.st.GetChat(cid)
		if err != nil {
			answer("Chat not found")
			return
		}
		_ = b.st.SetKV(kActive, strconv.FormatInt(cid, 10))
		answer("Switched")
		edit("Now in: " + c.Title)
		if r := b.ag.Get(cid); r != nil && !r.Finished() {
			b.onRun(r)
		}
	case strings.HasPrefix(data, "a:"):
		parts := strings.Split(data, ":")
		if len(parts) != 3 {
			return
		}
		b.mu.Lock()
		ap, ok := b.approvs[parts[1]]
		delete(b.approvs, parts[1])
		b.mu.Unlock()
		if !ok {
			answer("Already answered")
			return
		}
		cid, _ := strconv.ParseInt(ap[0], 10, 64)
		if parts[2] == "2" {
			b.mu.Lock()
			for k, v := range b.approvs {
				if v[0] == ap[0] {
					delete(b.approvs, k)
				}
			}
			b.mu.Unlock()
			if !b.ag.ApproveAll(cid) {
				answer("This request is no longer waiting")
				edit(m.Text + "\n\n(expired)")
				return
			}
			answer("Approved all")
			edit(m.Text + "\n\n✅ Approved all until this task ends")
			return
		}
		yes := parts[2] == "1"
		if !b.ag.Approve(cid, ap[1], yes) {
			answer("This request is no longer waiting")
			edit(m.Text + "\n\n(expired)")
			return
		}
		if yes {
			answer("Approved")
			edit(m.Text + "\n\n✅ Approved")
		} else {
			answer("Denied")
			edit(m.Text + "\n\n❌ Denied")
		}
	}
}

// ---------- outgoing: follow runs ----------

// onRun follows a run: the Telegram chat's runs are mirrored (replies,
// approvals, typing); other runs only send a notice when they end.
func (b *Bot) onRun(r *agent.Run) {
	owner := b.owner()
	if owner == 0 || b.token() == "" {
		return
	}
	b.mu.Lock()
	if b.watching[r.ChatID] {
		b.mu.Unlock()
		return
	}
	b.watching[r.ChatID] = true
	b.mu.Unlock()
	go func() {
		defer func() {
			b.mu.Lock()
			delete(b.watching, r.ChatID)
			b.mu.Unlock()
		}()
		replay, ch := r.Subscribe()
		active := func() bool {
			v, _ := b.st.GetKV(kActive)
			return v == strconv.FormatInt(r.ChatID, 10)
		}
		sentUpTo := len(replay) // do not resend history of a run we join late
		var lastReply string
		typing := time.NewTicker(4 * time.Second)
		defer typing.Stop()
		b.typing(owner)
		handle := func(e agent.Event, mirror bool) (done bool) {
			switch e.Type {
			case "message":
				if sm, ok := e.Data.(*store.StoredMessage); ok && sm.Msg.Role == "assistant" && strings.TrimSpace(sm.Msg.Content) != "" {
					lastReply = sm.Msg.Content
					if mirror {
						b.send(owner, sm.Msg.Content, nil)
					}
				}
			case "approval":
				d, _ := e.Data.(map[string]any)
				b.askApproval(owner, r.ChatID, d, mirror)
			case "end":
				d, _ := e.Data.(map[string]string)
				b.ended(owner, r.ChatID, d["state"], lastReply, mirror)
				return true
			case "error":
				if mirror {
					b.send(owner, "⚠️ "+fmt.Sprint(e.Data), nil)
				}
			}
			return false
		}
		for i, e := range replay {
			if e.Type == "approval" || (i >= sentUpTo) {
				if handle(e, active()) {
					return
				}
			} else if e.Type == "message" {
				if sm, ok := e.Data.(*store.StoredMessage); ok && sm.Msg.Role == "assistant" && sm.Msg.Content != "" {
					lastReply = sm.Msg.Content
				}
			}
		}
		if ch == nil {
			return
		}
		for {
			select {
			case e, ok := <-ch:
				if !ok {
					return
				}
				if handle(e, active()) {
					return
				}
			case <-typing.C:
				if active() {
					b.typing(owner)
				}
			}
		}
	}()
}

func (b *Bot) typing(owner int64) {
	tok := b.token()
	if tok == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = b.call(ctx, tok, "sendChatAction", map[string]any{"chat_id": owner, "action": "typing"}, nil)
}

func (b *Bot) askApproval(owner, chatID int64, d map[string]any, mirror bool) {
	callID, _ := d["call_id"].(string)
	name, _ := d["name"].(string)
	b.mu.Lock()
	b.nextAp++
	short := strconv.Itoa(b.nextAp)
	b.approvs[short] = [2]string{strconv.FormatInt(chatID, 10), callID}
	b.mu.Unlock()
	detail := ""
	if args, ok := d["args"].(map[string]any); ok {
		if c, ok := args["command"].(string); ok {
			detail = c
		} else if p, ok := args["path"].(string); ok {
			detail = p
		} else {
			raw, _ := json.Marshal(args)
			detail = string(raw)
		}
	}
	head := "Approve this?"
	if !mirror {
		if c, err := b.st.GetChat(chatID); err == nil {
			head = "Approve this? (chat: " + c.Title + ")"
		}
	}
	b.send(owner, fmt.Sprintf("🔐 %s\n%s: %s", head, name, clip(detail, 1500)), map[string]any{"inline_keyboard": [][]map[string]string{{
		{"text": "✅ Approve", "callback_data": "a:" + short + ":1"},
		{"text": "❌ Deny", "callback_data": "a:" + short + ":0"},
	}, {
		{"text": "✅✅ Approve all (until this task ends)", "callback_data": "a:" + short + ":2"},
	}}})
}

func (b *Bot) ended(owner, chatID int64, state, lastReply string, mirror bool) {
	var note string
	switch state {
	case "paused":
		note = "⏸ Paused. /resume to continue."
	case "capped":
		note = "⏸ Cost cap reached. Raise it in the web panel, then /resume."
	case "error":
		note = "⚠️ Stopped with an error."
	case "stopped":
		note = "⏹ Stopped."
	}
	if mirror {
		if note != "" {
			b.send(owner, note, nil)
		}
		return
	}
	if n, _ := b.st.GetKV(kNotify); n == "off" {
		return
	}
	title := fmt.Sprintf("chat %d", chatID)
	if c, err := b.st.GetChat(chatID); err == nil {
		title = c.Title
	}
	msg := "✅ Done: " + title
	if note != "" {
		msg = note + " — " + title
	}
	if lastReply != "" {
		msg += "\n\n" + clip(lastReply, 1200)
	}
	b.send(owner, msg, map[string]any{"inline_keyboard": [][]map[string]string{{{"text": "Continue this chat here", "callback_data": fmt.Sprintf("c:%d", chatID)}}}})
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

// toggleAuto switches both approval modes to autonomous, or back to what
// they were before.
func (b *Bot) toggleAuto() string {
	st, err := b.st.GetSettings()
	if err != nil {
		return err.Error()
	}
	if st.ApprovalMode == "autonomous" && st.RemoteApprovalMode == "autonomous" {
		prev, _ := b.st.GetKV("tg_prev_modes")
		h, r, _ := strings.Cut(prev, ",")
		if h == "" || h == "autonomous" {
			h = "safe"
		}
		if r == "" || r == "autonomous" {
			r = "all"
		}
		st.ApprovalMode, st.RemoteApprovalMode = h, r
		if err := b.st.SaveSettings(st); err != nil {
			return err.Error()
		}
		return "🔐 Approvals are back on (this server: " + h + ", remote servers: " + r + ")."
	}
	_ = b.st.SetKV("tg_prev_modes", st.ApprovalMode+","+st.RemoteApprovalMode)
	st.ApprovalMode, st.RemoteApprovalMode = "autonomous", "autonomous"
	if err := b.st.SaveSettings(st); err != nil {
		return err.Error()
	}
	return "⚡ Approvals are off: the agent acts without asking, here and on all servers. Send /auto again to turn them back on."
}
