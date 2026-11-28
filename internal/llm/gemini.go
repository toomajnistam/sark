package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// Gemini is reached through Google's OpenAI-compatible endpoint for chat
// (streaming + tool calls), and its native API for the model list, which
// says which models can generate content.

func listGeminiModels(ctx context.Context, p ProviderConfig) ([]string, error) {
	native := strings.TrimSuffix(p.base(), "/openai") // .../v1beta
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var ids []string
	token := ""
	for page := 0; page < 20; page++ {
		u := native + "/models?pageSize=1000"
		if token != "" {
			u += "&pageToken=" + url.QueryEscape(token)
		}
		r, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		r.Header.Set("x-goog-api-key", p.APIKey)
		resp, err := httpClient.Do(r)
		if err != nil {
			return nil, err
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncate(string(body), 500))
		}
		var out struct {
			Models []struct {
				Name    string   `json:"name"`
				Methods []string `json:"supportedGenerationMethods"`
			} `json:"models"`
			Next string `json:"nextPageToken"`
		}
		if err := json.Unmarshal(body, &out); err != nil {
			return nil, fmt.Errorf("unexpected response: %s", truncate(string(body), 300))
		}
		for _, m := range out.Models {
			if !contains(m.Methods, "generateContent") {
				continue
			}
			id := strings.TrimPrefix(m.Name, "models/")
			if skipModel(id, "embedding", "aqa", "imagen", "veo", "tts", "-image", "native-audio", "live", "robotics", "computer-use") {
				continue
			}
			ids = append(ids, id)
		}
		if out.Next == "" {
			break
		}
		token = out.Next
	}
	sort.Sort(sort.Reverse(sort.StringSlice(ids))) // newest families first
	return ids, nil
}

// filterChatModels drops OpenAI models that can't chat (audio, images,
// embeddings…), so the picker only offers usable ones.
func filterChatModels(ids []string) []string {
	var out []string
	for _, id := range ids {
		if skipModel(id, "embedding", "whisper", "tts", "dall-e", "image", "moderation", "audio", "realtime", "transcribe", "davinci", "babbage", "search", "sora") {
			continue
		}
		out = append(out, id)
	}
	return out
}

func skipModel(id string, words ...string) bool {
	l := strings.ToLower(id)
	for _, w := range words {
		if strings.Contains(l, w) {
			return true
		}
	}
	return false
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}
