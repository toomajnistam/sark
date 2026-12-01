package pbot

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand"
	"mime/multipart"
	"net/http"
	"net/url"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/toomajnistam/sark/internal/agent"
	"github.com/toomajnistam/sark/internal/llm"
)

const kStickers = "pb_stickers" // JSON []Sticker: stickers the owner sent to the bot

// Sticker is one Telegram sticker the bot may send.
type Sticker struct {
	FileID   string `json:"file_id"`
	UniqueID string `json:"unique_id"`
	Emoji    string `json:"emoji"`
	Set      string `json:"set,omitempty"`
}

type tgSticker struct {
	FileID       string `json:"file_id"`
	FileUniqueID string `json:"file_unique_id"`
	Emoji        string `json:"emoji"`
	SetName      string `json:"set_name"`
}

// normEmoji drops variation selectors so ❤️ and ❤ match.
func normEmoji(s string) string {
	return strings.TrimSpace(strings.NewReplacer("\ufe0f", "", "\ufe0e", "").Replace(s))
}

// learnSticker remembers a sticker the owner sent (max 300, newest kept).
func (b *Bot) learnSticker(s *tgSticker) {
	if s == nil || s.FileID == "" || s.Emoji == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	list := b.ownStickers()
	out := []Sticker{{FileID: s.FileID, UniqueID: s.FileUniqueID, Emoji: s.Emoji, Set: s.SetName}}
	for _, x := range list {
		if x.UniqueID != s.FileUniqueID {
			out = append(out, x)
		}
	}
	if len(out) > 300 {
		out = out[:300]
	}
	raw, _ := json.Marshal(out)
	_ = b.st.SetKV(kStickers, string(raw))
}

func (b *Bot) ownStickers() []Sticker {
	var list []Sticker
	if v, _ := b.st.GetKV(kStickers); v != "" {
		_ = json.Unmarshal([]byte(v), &list)
	}
	return list
}

// StickerCount is how many stickers the bot learned from the owner.
func (b *Bot) StickerCount() int { return len(b.ownStickers()) }

// ClearStickers forgets the learned stickers.
func (b *Bot) ClearStickers() error { return b.st.SetKV(kStickers, "") }

// stickers returns every sticker the bot may send: the owner's own, then the
// configured sticker packs (cached for an hour).
func (b *Bot) stickers(ctx context.Context, tok string, cfg Config) []Sticker {
	all := b.ownStickers()
	for _, name := range strings.FieldsFunc(cfg.StickerSets, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' }) {
		name = strings.TrimPrefix(strings.TrimSpace(name), "https://t.me/addstickers/")
		if name == "" {
			continue
		}
		b.mu.Lock()
		c, ok := b.setCache[name]
		b.mu.Unlock()
		if !ok || time.Since(c.at) > time.Hour {
			var set struct {
				Stickers []tgSticker `json:"stickers"`
			}
			cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			err := b.call(cctx, tok, "getStickerSet", map[string]any{"name": name}, &set)
			cancel()
			if err != nil {
				log.Printf("persona bot: sticker set %s: %v", name, err)
			} else {
				c = setCache{at: time.Now()}
				for _, s := range set.Stickers {
					c.list = append(c.list, Sticker{FileID: s.FileID, UniqueID: s.FileUniqueID, Emoji: s.Emoji, Set: name})
				}
				b.mu.Lock()
				b.setCache[name] = c
				b.mu.Unlock()
			}
		}
		all = append(all, c.list...)
	}
	return all
}

type setCache struct {
	at   time.Time
	list []Sticker
}

// stickerList names up to 80 stickers as "id=emoji", the owner's own first.
func stickerList(list []Sticker) string {
	seen := map[string]bool{}
	var out []string
	for _, s := range list {
		if s.UniqueID == "" || seen[s.UniqueID] || len(out) >= 80 {
			continue
		}
		seen[s.UniqueID] = true
		out = append(out, s.UniqueID+"="+normEmoji(s.Emoji))
	}
	return strings.Join(out, ", ")
}

var stickerTag = regexp.MustCompile(`\[sticker:\s*([^\]\s]+)\s*\]`)

// sendReply sends text and [sticker:EMOJI] tags in order.
func (b *Bot) sendReply(ctx context.Context, tok string, uid int64, reply string, list []Sticker, cfg Config) usage {
	var use usage
	if m := voiceTag.FindStringSubmatchIndex(reply); m != nil {
		spoken := strings.TrimSpace(stickerTag.ReplaceAllString(reply[m[2]:m[3]], ""))
		rest := strings.TrimSpace(reply[:m[0]] + "\n" + reply[m[1]:])
		if spoken != "" && cfg.TTSProviderID != 0 {
			_ = b.call(ctx, tok, "sendChatAction", map[string]any{"chat_id": uid, "action": "record_voice"}, nil)
			ogg, u, err := b.speak(ctx, cfg, spoken)
			use = u
			if err == nil {
				err = b.sendVoice(ctx, tok, uid, ogg)
			}
			if err == nil {
				spoken = ""
			} else {
				log.Printf("persona bot: speak: %v", err)
			}
		}
		reply = strings.TrimSpace(spoken + "\n" + rest) // on failure the words go as text
	}
	pos := 0
	for _, m := range stickerTag.FindAllStringSubmatchIndex(reply, -1) {
		if t := strings.TrimSpace(reply[pos:m[0]]); t != "" {
			b.send(tok, uid, t)
		}
		pos = m[1]
		key := normEmoji(reply[m[2]:m[3]])
		var pick []Sticker
		for _, s := range list { // by id first
			if s.UniqueID == key {
				pick = []Sticker{s}
				break
			}
		}
		for _, s := range list { // else any sticker with that emoji
			if len(pick) == 0 && normEmoji(s.Emoji) == key {
				pick = append(pick, s)
			}
		}
		emoji := key
		if len(pick) == 0 {
			if len([]rune(emoji)) <= 3 { // an emoji with no sticker: send it as text
				b.send(tok, uid, emoji)
			}
			continue
		}
		s := pick[rand.Intn(len(pick))]
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		if err := b.call(cctx, tok, "sendSticker", map[string]any{"chat_id": uid, "sticker": s.FileID}, nil); err != nil {
			log.Printf("persona bot: sendSticker: %v", err)
		}
		cancel()
	}
	if t := strings.TrimSpace(reply[pos:]); t != "" {
		b.send(tok, uid, t)
	}
	return use
}

// ---------- voice ----------

// download fetches a Telegram file (bots may download up to 20 MB).
func (b *Bot) download(ctx context.Context, tok, fileID string) ([]byte, error) {
	var f struct {
		FilePath string `json:"file_path"`
		FileSize int64  `json:"file_size"`
	}
	if err := b.call(ctx, tok, "getFile", map[string]any{"file_id": fileID}, &f); err != nil {
		return nil, err
	}
	if f.FileSize > 20<<20 {
		return nil, errors.New("file too large")
	}
	req, err := http.NewRequestWithContext(ctx, "GET", b.api+"/file/bot"+tok+"/"+f.FilePath, nil)
	if err != nil {
		return nil, err
	}
	resp, err := b.client().Do(req)
	if err != nil {
		return nil, errors.New(strings.ReplaceAll(err.Error(), tok, "***"))
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("download: HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 21<<20))
}

// transcribe turns a voice message into text with the provider chosen under
// "Voice messages": Gemini models listen to the audio directly; OpenAI-style
// providers (OpenAI, Groq…) use their /audio/transcriptions endpoint.
func (b *Bot) transcribe(ctx context.Context, cfg Config, audio []byte, mime string) (string, usage, error) {
	var use usage
	prov, err := b.st.GetProvider(cfg.VoiceProviderID)
	if err != nil {
		return "", use, errors.New("voice provider not found")
	}
	key, err := b.box.Decrypt(prov.APIKeyEnc)
	if err != nil {
		return "", use, err
	}
	model := strings.TrimSpace(cfg.VoiceModel)
	base := strings.TrimRight(prov.BaseURL, "/")
	if base == "" {
		base = llm.DefaultBaseURL(prov.Kind)
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	switch prov.Kind {
	case llm.KindGemini:
		if model == "" {
			model = "gemini-2.5-flash"
		}
		root := strings.TrimSuffix(base, "/openai")
		body, _ := json.Marshal(map[string]any{
			"contents": []any{map[string]any{"role": "user", "parts": []any{
				map[string]any{"text": "Transcribe this voice message word for word in its own language (usually Persian). Keep the informal spoken forms as they are said. Output only the transcript, nothing else. If there is no speech, output [no speech]."},
				map[string]any{"inline_data": map[string]any{"mime_type": mime, "data": base64.StdEncoding.EncodeToString(audio)}},
			}}},
		})
		u := root + "/models/" + url.PathEscape(strings.TrimPrefix(model, "models/")) + ":generateContent"
		req, _ := http.NewRequestWithContext(ctx, "POST", u, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-goog-api-key", key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return "", use, err
		}
		defer resp.Body.Close()
		var r struct {
			Candidates []struct {
				Content struct {
					Parts []struct {
						Text    string `json:"text"`
						Thought bool   `json:"thought"`
					} `json:"parts"`
				} `json:"content"`
			} `json:"candidates"`
			UsageMetadata struct {
				Prompt     int `json:"promptTokenCount"`
				Candidates int `json:"candidatesTokenCount"`
				Thoughts   int `json:"thoughtsTokenCount"`
			} `json:"usageMetadata"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
			return "", use, fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		if r.Error != nil {
			return "", use, errors.New(r.Error.Message)
		}
		use.in, use.out = r.UsageMetadata.Prompt, r.UsageMetadata.Candidates+r.UsageMetadata.Thoughts
		if s, err := b.st.GetSettings(); err == nil {
			if pr, ok := agent.LookupPrice(s.Pricing, model); ok {
				use.cost = agent.Cost(pr, llm.Usage{InputTokens: use.in, OutputTokens: use.out})
			}
		}
		var t strings.Builder
		if len(r.Candidates) > 0 {
			for _, p := range r.Candidates[0].Content.Parts {
				if !p.Thought {
					t.WriteString(p.Text)
				}
			}
		}
		return strings.TrimSpace(t.String()), use, nil
	case llm.KindAnthropic:
		return "", use, errors.New("Anthropic can't transcribe audio; choose a Gemini, OpenAI or Groq provider")
	default:
		if model == "" {
			model = "whisper-1"
		}
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		_ = w.WriteField("model", model)
		fw, _ := w.CreateFormFile("file", "voice.ogg")
		_, _ = fw.Write(audio)
		_ = w.Close()
		req, _ := http.NewRequestWithContext(ctx, "POST", base+"/audio/transcriptions", &buf)
		req.Header.Set("Content-Type", w.FormDataContentType())
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return "", use, err
		}
		defer resp.Body.Close()
		var r struct {
			Text  string `json:"text"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
			return "", use, fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		if r.Error != nil {
			return "", use, errors.New(r.Error.Message)
		}
		return strings.TrimSpace(r.Text), use, nil
	}
}

// ---------- speaking (text to speech) ----------

var voiceTag = regexp.MustCompile(`(?s)\[voice\](.*?)(\[/voice\]|$)`)

// speak turns text into an OGG/Opus voice note. OpenAI-style providers return
// Opus directly; Gemini returns raw PCM, which ffmpeg converts (it must be installed).
func (b *Bot) speak(ctx context.Context, cfg Config, text string) ([]byte, usage, error) {
	var use usage
	prov, err := b.st.GetProvider(cfg.TTSProviderID)
	if err != nil {
		return nil, use, errors.New("speech provider not found")
	}
	key, err := b.box.Decrypt(prov.APIKeyEnc)
	if err != nil {
		return nil, use, err
	}
	model, voice := strings.TrimSpace(cfg.TTSModel), strings.TrimSpace(cfg.TTSVoice)
	base := strings.TrimRight(prov.BaseURL, "/")
	if base == "" {
		base = llm.DefaultBaseURL(prov.Kind)
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	switch prov.Kind {
	case llm.KindGemini:
		if model == "" {
			model = "gemini-2.5-flash-preview-tts"
		}
		if voice == "" {
			voice = "Puck"
		}
		ff, err := exec.LookPath("ffmpeg")
		if err != nil {
			return nil, use, errors.New("Gemini speech needs ffmpeg on the server: sudo apt install ffmpeg")
		}
		body, _ := json.Marshal(map[string]any{
			"contents": []any{map[string]any{"parts": []any{map[string]any{"text": text}}}},
			"generationConfig": map[string]any{"responseModalities": []string{"AUDIO"},
				"speechConfig": map[string]any{"voiceConfig": map[string]any{"prebuiltVoiceConfig": map[string]any{"voiceName": voice}}}},
		})
		u := strings.TrimSuffix(base, "/openai") + "/models/" + url.PathEscape(model) + ":generateContent"
		req, _ := http.NewRequestWithContext(ctx, "POST", u, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-goog-api-key", key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, use, err
		}
		defer resp.Body.Close()
		var r struct {
			Candidates []struct {
				Content struct {
					Parts []struct {
						InlineData *struct {
							Data string `json:"data"`
						} `json:"inlineData"`
					} `json:"parts"`
				} `json:"content"`
			} `json:"candidates"`
			UsageMetadata struct {
				Prompt     int `json:"promptTokenCount"`
				Candidates int `json:"candidatesTokenCount"`
			} `json:"usageMetadata"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
			return nil, use, fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		if r.Error != nil {
			return nil, use, errors.New(r.Error.Message)
		}
		use.in, use.out = r.UsageMetadata.Prompt, r.UsageMetadata.Candidates
		if s, err := b.st.GetSettings(); err == nil {
			if pr, ok := agent.LookupPrice(s.Pricing, model); ok {
				use.cost = agent.Cost(pr, llm.Usage{InputTokens: use.in, OutputTokens: use.out})
			}
		}
		var pcm []byte
		for _, c := range r.Candidates {
			for _, p := range c.Content.Parts {
				if p.InlineData != nil {
					d, _ := base64.StdEncoding.DecodeString(p.InlineData.Data)
					pcm = append(pcm, d...)
				}
			}
		}
		if len(pcm) == 0 {
			return nil, use, errors.New("no audio returned")
		}
		cmd := exec.CommandContext(ctx, ff, "-hide_banner", "-loglevel", "error", "-f", "s16le", "-ar", "24000", "-ac", "1", "-i", "pipe:0", "-c:a", "libopus", "-b:a", "32k", "-f", "ogg", "pipe:1")
		cmd.Stdin = bytes.NewReader(pcm)
		var out, errb bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errb
		if err := cmd.Run(); err != nil {
			return nil, use, fmt.Errorf("ffmpeg: %v %s", err, strings.TrimSpace(errb.String()))
		}
		return out.Bytes(), use, nil
	case llm.KindAnthropic:
		return nil, use, errors.New("Anthropic can't make speech; choose a Gemini or OpenAI provider")
	default:
		if model == "" {
			model = "gpt-4o-mini-tts"
		}
		if voice == "" {
			voice = "alloy"
		}
		body, _ := json.Marshal(map[string]any{"model": model, "voice": voice, "input": text, "response_format": "opus"})
		req, _ := http.NewRequestWithContext(ctx, "POST", base+"/audio/speech", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, use, err
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 20<<20))
		if resp.StatusCode != 200 {
			return nil, use, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(data[:min(len(data), 300)])))
		}
		return data, use, nil
	}
}

// sendVoice uploads an OGG/Opus voice note.
func (b *Bot) sendVoice(ctx context.Context, tok string, uid int64, ogg []byte) error {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	_ = w.WriteField("chat_id", fmt.Sprint(uid))
	fw, _ := w.CreateFormFile("voice", "voice.ogg")
	_, _ = fw.Write(ogg)
	_ = w.Close()
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", b.api+"/bot"+tok+"/sendVoice", &buf)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", w.FormDataContentType())
	resp, err := b.client().Do(req)
	if err != nil {
		return errors.New(strings.ReplaceAll(err.Error(), tok, "***"))
	}
	defer resp.Body.Close()
	var r struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&r)
	if !r.OK {
		return errors.New(r.Description)
	}
	return nil
}
