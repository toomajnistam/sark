package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/toomajnistam/sark/internal/agent"
	"github.com/toomajnistam/sark/internal/app"
	"github.com/toomajnistam/sark/internal/gh"
	"github.com/toomajnistam/sark/internal/llm"
	"github.com/toomajnistam/sark/internal/store"
	"github.com/toomajnistam/sark/internal/webtool"
)

func pathID(r *http.Request) int64 {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	return id
}

func notFoundOr500(w http.ResponseWriter, err error) {
	if errors.Is(err, store.ErrNotFound) {
		httpError(w, http.StatusNotFound, "not found")
		return
	}
	httpError(w, http.StatusInternalServerError, err.Error())
}

// ---------- settings ----------

func (s *Server) getSettings(w http.ResponseWriter, r *http.Request) {
	st, err := s.st.GetSettings()
	if err != nil {
		httpError(w, 500, err.Error())
		return
	}
	writeJSON(w, st)
}

func validMode(m string) bool { return m == "autonomous" || m == "safe" || m == "all" }

func (s *Server) putSettings(w http.ResponseWriter, r *http.Request) {
	var in store.Settings
	if !readJSON(w, r, &in) {
		return
	}
	if !validMode(in.ApprovalMode) || !validMode(in.RemoteApprovalMode) {
		httpError(w, 400, "approval mode must be autonomous, safe or all")
		return
	}
	switch in.SummarizeLevel {
	case "off", "light", "medium", "aggressive", "lean":
	default:
		httpError(w, 400, "invalid summarize level")
		return
	}
	if in.AgentStyle != "autonomous" {
		in.AgentStyle = "ask"
	}
	dirs := []string{}
	for _, d := range in.AllowedDirs {
		d = trim(d)
		if d == "" {
			continue
		}
		if !filepath.IsAbs(d) {
			httpError(w, 400, "allowed directories must be absolute paths: "+d)
			return
		}
		dirs = append(dirs, filepath.Clean(d))
	}
	in.AllowedDirs = dirs
	if in.DefaultCostCap < 0 {
		in.DefaultCostCap = 0
	}
	if in.ShellTimeoutSec <= 0 {
		in.ShellTimeoutSec = 1800
	}
	if in.MaxSteps <= 0 {
		in.MaxSteps = 100
	}
	if in.MaxOutputTokens <= 0 {
		in.MaxOutputTokens = 8192
	}
	if len(in.FallbackModels) > 10 {
		in.FallbackModels = in.FallbackModels[:10]
	}
	if in.Pricing == nil {
		in.Pricing = store.DefaultPricing()
	}
	if err := s.st.SaveSettings(in); err != nil {
		httpError(w, 500, err.Error())
		return
	}
	writeJSON(w, in)
}

// ---------- providers ----------

func (s *Server) listProviders(w http.ResponseWriter, r *http.Request) {
	ps, err := s.st.ListProviders()
	if err != nil {
		httpError(w, 500, err.Error())
		return
	}
	writeJSON(w, ps)
}

func (s *Server) saveProvider(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name         string `json:"name"`
		Kind         string `json:"kind"`
		BaseURL      string `json:"base_url"`
		APIKey       string `json:"api_key"`
		ClearKey     bool   `json:"clear_key"`
		DefaultModel string `json:"default_model"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	switch in.Kind {
	case llm.KindAnthropic, llm.KindOpenAI, llm.KindOpenAICompat, llm.KindGemini:
	default:
		httpError(w, 400, "kind must be anthropic, openai, gemini or openai_compat")
		return
	}
	if trim(in.Name) == "" {
		httpError(w, 400, "name is required")
		return
	}
	if in.Kind == llm.KindOpenAICompat && trim(in.BaseURL) == "" {
		httpError(w, 400, "base URL is required for OpenAI-compatible providers")
		return
	}
	p := store.Provider{}
	if id := pathID(r); id != 0 {
		var err error
		if p, err = s.st.GetProvider(id); err != nil {
			notFoundOr500(w, err)
			return
		}
	}
	p.Name, p.Kind, p.BaseURL, p.DefaultModel = trim(in.Name), in.Kind, trim(in.BaseURL), trim(in.DefaultModel)
	if in.ClearKey {
		p.APIKeyEnc = ""
	}
	if k := trim(in.APIKey); k != "" {
		enc, err := s.box.Encrypt(k)
		if err != nil {
			httpError(w, 500, err.Error())
			return
		}
		p.APIKeyEnc = enc
	}
	if err := s.st.SaveProvider(&p); err != nil {
		httpError(w, 500, err.Error())
		return
	}
	modelCache.Delete(p.ID)
	p.HasKey = p.APIKeyEnc != ""
	writeJSON(w, p)
}

func (s *Server) deleteProvider(w http.ResponseWriter, r *http.Request) {
	if err := s.st.DeleteProvider(pathID(r)); err != nil {
		httpError(w, 500, err.Error())
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) providerConfig(id int64) (llm.ProviderConfig, error) {
	p, err := s.st.GetProvider(id)
	if err != nil {
		return llm.ProviderConfig{}, err
	}
	key, err := s.box.Decrypt(p.APIKeyEnc)
	if err != nil {
		return llm.ProviderConfig{}, err
	}
	return llm.ProviderConfig{Kind: p.Kind, BaseURL: p.BaseURL, APIKey: key}, nil
}

type cachedModels struct {
	at     time.Time
	models []string
}

var modelCache sync.Map // provider id -> cachedModels

func (s *Server) testProvider(w http.ResponseWriter, r *http.Request) {
	pc, err := s.providerConfig(pathID(r))
	if err != nil {
		notFoundOr500(w, err)
		return
	}
	start := time.Now()
	models, err := llm.ListModels(r.Context(), pc)
	if err != nil {
		writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	modelCache.Store(pathID(r), cachedModels{time.Now(), models})
	writeJSON(w, map[string]any{"ok": true, "models": models, "latency_ms": time.Since(start).Milliseconds()})
}

// listedModels returns the provider's model list, cached for 10 minutes.
func (s *Server) listedModels(ctx context.Context, id int64, fresh bool) ([]string, error) {
	if v, ok := modelCache.Load(id); ok && !fresh && time.Since(v.(cachedModels).at) < 10*time.Minute {
		return v.(cachedModels).models, nil
	}
	pc, err := s.providerConfig(id)
	if err != nil {
		return nil, err
	}
	models, err := llm.ListModels(ctx, pc)
	if err != nil {
		return nil, err
	}
	modelCache.Store(id, cachedModels{time.Now(), models})
	return models, nil
}

// providerModels feeds the model dropdowns: the active models when the user
// activated any, otherwise everything the provider lists (?all=1 forces all).
func (s *Server) providerModels(w http.ResponseWriter, r *http.Request) {
	id := pathID(r)
	states, _ := s.st.ModelStates(id)
	// Offered in dropdowns: active models plus every model that passed its
	// test, working ones first.
	var picked, ok []string
	for m, st := range states {
		if st.Status == "ok" {
			ok = append(ok, m)
		}
		if st.Enabled || st.Status == "ok" {
			picked = append(picked, m)
		}
	}
	rank := func(m string) int {
		st := states[m]
		switch {
		case st.Status == "ok" && st.Enabled:
			return 0
		case st.Status == "ok":
			return 1
		}
		return 2
	}
	sort.Slice(picked, func(i, j int) bool {
		if a, b := rank(picked[i]), rank(picked[j]); a != b {
			return a < b
		}
		return picked[i] < picked[j]
	})
	sort.Strings(ok)
	detail := r.URL.Query().Get("detail") != ""
	reply := func(models []string) {
		if models == nil {
			models = []string{}
		}
		if detail {
			if ok == nil {
				ok = []string{}
			}
			writeJSON(w, map[string]any{"models": models, "ok": ok})
			return
		}
		writeJSON(w, models)
	}
	if len(picked) > 0 && r.URL.Query().Get("all") == "" {
		reply(picked)
		return
	}
	models, err := s.listedModels(r.Context(), id, false)
	if err != nil {
		reply(nil)
		return
	}
	reply(models)
}

// modelCards lists every model with its active flag and last test result.
func (s *Server) modelCards(w http.ResponseWriter, r *http.Request) {
	id := pathID(r)
	if _, err := s.st.GetProvider(id); err != nil {
		notFoundOr500(w, err)
		return
	}
	states, err := s.st.ModelStates(id)
	if err != nil {
		httpError(w, 500, err.Error())
		return
	}
	listed, lerr := s.listedModels(r.Context(), id, r.URL.Query().Get("refresh") != "")
	out := []store.ModelState{}
	seen := map[string]bool{}
	for _, m := range listed {
		st := states[m]
		st.Model, st.Listed = m, true
		out = append(out, st)
		seen[m] = true
	}
	for m, st := range states { // saved models the provider no longer lists
		if !seen[m] && (st.Enabled || st.Status != "") {
			out = append(out, st)
		}
	}
	res := map[string]any{"models": out}
	if lerr != nil {
		res["error"] = lerr.Error()
	}
	writeJSON(w, res)
}

// testModel sends a tiny real request to one model and records the result.
func (s *Server) testModel(w http.ResponseWriter, r *http.Request) {
	id := pathID(r)
	var in struct {
		Model string `json:"model"`
	}
	if !readJSON(w, r, &in) || trim(in.Model) == "" {
		if trim(in.Model) == "" {
			httpError(w, 400, "model is required")
		}
		return
	}
	pc, err := s.providerConfig(id)
	if err != nil {
		notFoundOr500(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
	defer cancel()
	start := time.Now()
	res, err := llm.Stream(ctx, pc, llm.Request{Model: trim(in.Model), MaxTokens: 64,
		Messages: []llm.Message{{Role: "user", Content: "Reply with just: OK"}}}, nil)
	st := store.ModelState{Model: trim(in.Model), LatencyMS: time.Since(start).Milliseconds(), Tested: time.Now().Unix(), Status: "ok"}
	reply := ""
	if err != nil {
		st.Status, st.Error = "fail", err.Error()
		if len(st.Error) > 500 {
			st.Error = st.Error[:500] + "…"
		}
	} else if res != nil {
		reply = res.Message.Content
	}
	if serr := s.st.SaveModelTest(id, st); serr != nil {
		httpError(w, 500, serr.Error())
		return
	}
	states, _ := s.st.ModelStates(id)
	st.Enabled = states[st.Model].Enabled
	writeJSON(w, map[string]any{"model": st, "reply": reply})
}

// setModelEnabled activates or deactivates one model.
func (s *Server) setModelEnabled(w http.ResponseWriter, r *http.Request) {
	id := pathID(r)
	var in struct {
		Model   string `json:"model"`
		Enabled bool   `json:"enabled"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if trim(in.Model) == "" {
		httpError(w, 400, "model is required")
		return
	}
	if _, err := s.st.GetProvider(id); err != nil {
		notFoundOr500(w, err)
		return
	}
	if err := s.st.SetModelEnabled(id, trim(in.Model), in.Enabled); err != nil {
		httpError(w, 500, err.Error())
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

// previewModels lists models for a provider form that may not be saved yet.
// An empty api_key with an id falls back to that provider's saved key.
func (s *Server) previewModels(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ID      int64  `json:"id"`
		Kind    string `json:"kind"`
		BaseURL string `json:"base_url"`
		APIKey  string `json:"api_key"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	pc := llm.ProviderConfig{Kind: in.Kind, BaseURL: trim(in.BaseURL), APIKey: trim(in.APIKey)}
	if pc.APIKey == "" && in.ID != 0 {
		if saved, err := s.providerConfig(in.ID); err == nil {
			pc.APIKey = saved.APIKey
		}
	}
	if pc.Kind == llm.KindOpenAICompat && pc.BaseURL == "" {
		writeJSON(w, map[string]any{"ok": false, "error": "base URL is required"})
		return
	}
	models, err := llm.ListModels(r.Context(), pc)
	if err != nil {
		writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, map[string]any{"ok": true, "models": models})
}

// ---------- servers ----------

func (s *Server) listServers(w http.ResponseWriter, r *http.Request) {
	v, err := s.st.ListServers()
	if err != nil {
		httpError(w, 500, err.Error())
		return
	}
	writeJSON(w, v)
}

func (s *Server) saveServer(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name         string `json:"name"`
		Host         string `json:"host"`
		Port         int    `json:"port"`
		Username     string `json:"username"`
		AuthType     string `json:"auth_type"`
		Password     string `json:"password"`
		PrivateKey   string `json:"private_key"`
		Passphrase   string `json:"passphrase"`
		ResetHostKey bool   `json:"reset_host_key"`
		FullAccess   bool   `json:"full_access"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	in.Name = trim(in.Name)
	if in.Name == "" || trim(in.Host) == "" || trim(in.Username) == "" {
		httpError(w, 400, "name, host and username are required")
		return
	}
	if strings.ContainsAny(in.Name, " \t\n\"'") {
		httpError(w, 400, "server name must not contain spaces or quotes")
		return
	}
	if in.Name == agent.LocalServerName {
		httpError(w, 400, "\""+agent.LocalServerName+"\" is reserved; turn full access to this server on or off from the server menu (sudo "+app.Name+", item 14)")
		return
	}
	if in.AuthType != "key" {
		in.AuthType = "password"
	}
	if in.Port <= 0 || in.Port > 65535 {
		in.Port = 22
	}
	v := store.Server{}
	if id := pathID(r); id != 0 {
		var err error
		if v, err = s.st.GetServer(id); err != nil {
			notFoundOr500(w, err)
			return
		}
		if v.Name == agent.LocalServerName {
			httpError(w, 400, "this server's entry is managed from the server menu (sudo "+app.Name+", item 14)")
			return
		}
		if v.Host != trim(in.Host) || v.Port != in.Port {
			v.HostKey = ""
		}
	}
	v.Name, v.Host, v.Port, v.Username = in.Name, trim(in.Host), in.Port, trim(in.Username)
	v.FullAccess = in.FullAccess
	authChanged := v.AuthType != in.AuthType
	v.AuthType = in.AuthType
	sec := in.Password
	if in.AuthType == "key" {
		sec = strings.TrimSpace(in.PrivateKey)
		if sec != "" {
			sec += "\n"
		}
	}
	if sec != "" || authChanged {
		enc, err := s.box.Encrypt(sec)
		if err != nil {
			httpError(w, 500, err.Error())
			return
		}
		v.SecretEnc = enc
		pp, _ := s.box.Encrypt(in.Passphrase)
		v.PassphraseEnc = pp
	}
	if v.SecretEnc == "" {
		httpError(w, 400, "a password or private key is required")
		return
	}
	if in.ResetHostKey {
		v.HostKey = ""
	}
	if err := s.st.SaveServer(&v); err != nil {
		httpError(w, 400, err.Error())
		return
	}
	s.ag.Pool.Forget(v.ID)
	writeJSON(w, v)
}

func (s *Server) deleteServer(w http.ResponseWriter, r *http.Request) {
	s.ag.Pool.Forget(pathID(r))
	if err := s.st.DeleteServer(pathID(r)); err != nil {
		httpError(w, 500, err.Error())
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) testServer(w http.ResponseWriter, r *http.Request) {
	v, err := s.st.GetServer(pathID(r))
	if err != nil {
		notFoundOr500(w, err)
		return
	}
	t, err := s.ag.TargetFor(v)
	if err != nil {
		writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	s.ag.Pool.Forget(v.ID)
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	res, err := s.ag.Pool.Exec(ctx, t, "uname -a; whoami", nil, 30*time.Second)
	if err != nil {
		writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, map[string]any{"ok": res.ExitCode == 0, "output": strings.TrimSpace(res.Stdout + res.Stderr)})
}

// ---------- projects ----------

func (s *Server) listProjects(w http.ResponseWriter, r *http.Request) {
	v, err := s.st.ListProjects()
	if err != nil {
		httpError(w, 500, err.Error())
		return
	}
	writeJSON(w, v)
}

func (s *Server) saveProject(w http.ResponseWriter, r *http.Request) {
	var in store.Project
	if !readJSON(w, r, &in) {
		return
	}
	in.ID = pathID(r)
	in.Name = trim(in.Name)
	in.Workdir = trim(in.Workdir)
	if in.GitHubRepo = trim(in.GitHubRepo); in.GitHubRepo != "" {
		slug, err := gh.NormalizeRepo(in.GitHubRepo)
		if err != nil {
			httpError(w, 400, err.Error())
			return
		}
		in.GitHubRepo = slug
	}
	in.GitHubBranch = trim(in.GitHubBranch)
	if in.GitHubMode != "push" {
		in.GitHubMode = "pr"
	}
	if in.Name == "" {
		httpError(w, 400, "name is required")
		return
	}
	if in.Workdir != "" {
		if !filepath.IsAbs(in.Workdir) {
			httpError(w, 400, "working directory must be an absolute path")
			return
		}
		set, _ := s.st.GetSettings()
		ok := false
		for _, d := range agent.EffectiveAllowedDirs(set.AllowedDirs) {
			if c := filepath.Clean(in.Workdir); c == d || strings.HasPrefix(c, d+"/") || d == "/" {
				ok = true
			}
		}
		if !ok {
			httpError(w, 400, "working directory must be inside an allowed directory (see Settings)")
			return
		}
	}
	if err := s.st.SaveProject(&in); err != nil {
		httpError(w, 500, err.Error())
		return
	}
	writeJSON(w, in)
}

func (s *Server) deleteProject(w http.ResponseWriter, r *http.Request) {
	if err := s.st.DeleteProject(pathID(r)); err != nil {
		httpError(w, 500, err.Error())
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

// ---------- chats ----------

func (s *Server) listChats(w http.ResponseWriter, r *http.Request) {
	v, err := s.st.ListChats()
	if err != nil {
		httpError(w, 500, err.Error())
		return
	}
	writeJSON(w, v)
}

func (s *Server) createChat(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ProjectID  int64  `json:"project_id"`
		ProviderID int64  `json:"provider_id"`
		Model      string `json:"model"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	set, _ := s.st.GetSettings()
	c := store.Chat{Title: "New chat", ProjectID: in.ProjectID, ProviderID: in.ProviderID, Model: trim(in.Model), CostCap: set.DefaultCostCap}
	if c.ProviderID == 0 {
		c.ProviderID = set.DefaultProviderID
		if c.Model == "" {
			c.Model = set.DefaultModel
		}
	}
	if c.ProviderID == 0 {
		if ps, _ := s.st.ListProviders(); len(ps) > 0 {
			c.ProviderID = ps[0].ID
		}
	}
	if c.Model == "" && c.ProviderID != 0 {
		if p, err := s.st.GetProvider(c.ProviderID); err == nil {
			c.Model = p.DefaultModel
		}
	}
	if err := s.st.CreateChat(&c); err != nil {
		httpError(w, 500, err.Error())
		return
	}
	writeJSON(w, c)
}

func (s *Server) getChat(w http.ResponseWriter, r *http.Request) {
	c, err := s.st.GetChat(pathID(r))
	if err != nil {
		notFoundOr500(w, err)
		return
	}
	msgs, err := s.st.Messages(c.ID, 0)
	if err != nil {
		httpError(w, 500, err.Error())
		return
	}
	run := s.ag.Get(c.ID)
	set, _ := s.st.GetSettings()
	_, priced := agent.LookupPrice(set.Pricing, c.Model)
	writeJSON(w, map[string]any{"chat": c, "messages": msgs, "running": run != nil && !run.Finished(), "priced": priced,
		"plan": s.ag.Plan(c.ID), "undo_turns": s.ag.UndoTurns(c.ID)})
}

func (s *Server) updateChat(w http.ResponseWriter, r *http.Request) {
	c, err := s.st.GetChat(pathID(r))
	if err != nil {
		notFoundOr500(w, err)
		return
	}
	var in struct {
		Title      *string  `json:"title"`
		ProjectID  *int64   `json:"project_id"`
		ProviderID *int64   `json:"provider_id"`
		Model      *string  `json:"model"`
		CostCap    *float64 `json:"cost_cap"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if in.Title != nil && trim(*in.Title) != "" {
		c.Title = trim(*in.Title)
	}
	if in.ProjectID != nil {
		c.ProjectID = *in.ProjectID
	}
	if in.ProviderID != nil {
		c.ProviderID = *in.ProviderID
	}
	if in.Model != nil {
		c.Model = trim(*in.Model)
	}
	if in.CostCap != nil && *in.CostCap >= 0 {
		c.CostCap = *in.CostCap
	}
	if err := s.st.UpdateChatMeta(c); err != nil {
		httpError(w, 500, err.Error())
		return
	}
	writeJSON(w, c)
}

func (s *Server) deleteChat(w http.ResponseWriter, r *http.Request) {
	id := pathID(r)
	s.ag.Stop(id)
	if err := s.st.DeleteChat(id); err != nil {
		httpError(w, 500, err.Error())
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) startRun(w http.ResponseWriter, id int64, text string, images ...llm.Image) {
	if _, err := s.st.GetChat(id); err != nil {
		notFoundOr500(w, err)
		return
	}
	if err := s.ag.Start(id, text, images...); err != nil {
		code := 500
		if errors.Is(err, agent.ErrBusy) {
			code = http.StatusConflict
		}
		httpError(w, code, err.Error())
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) sendMessage(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Text  string `json:"text"`
		Files []struct {
			Name string `json:"name"`
			MIME string `json:"mime"`
			Data string `json:"data"` // base64
		} `json:"files"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 40<<20)).Decode(&in); err != nil {
		httpError(w, 400, "invalid JSON (attachments are limited to about 25 MB in total): "+err.Error())
		return
	}
	if len(in.Files) > 10 {
		httpError(w, 400, "at most 10 attachments per message")
		return
	}
	var images []llm.Image
	var texts strings.Builder
	for _, f := range in.Files {
		raw, err := base64.StdEncoding.DecodeString(f.Data)
		if err != nil {
			httpError(w, 400, "bad attachment "+f.Name)
			return
		}
		switch {
		case f.MIME == "image/png" || f.MIME == "image/jpeg" || f.MIME == "image/webp" || f.MIME == "image/gif":
			if len(raw) > 5<<20 {
				httpError(w, 400, f.Name+" is larger than 5 MB")
				return
			}
			images = append(images, llm.Image{MIME: f.MIME, Data: f.Data})
		case utf8.Valid(raw) && !bytes.ContainsRune(raw, 0):
			if len(raw) > 300<<10 {
				httpError(w, 400, f.Name+" is larger than 300 KB; put it in the project folder instead")
				return
			}
			fmt.Fprintf(&texts, "\n\n[Attached file: %s]\n```\n%s\n```", f.Name, strings.TrimRight(string(raw), "\n"))
		default:
			httpError(w, 400, f.Name+": only images and text/code files can be attached")
			return
		}
	}
	text := in.Text + texts.String()
	if trim(text) == "" && len(images) == 0 {
		httpError(w, 400, "empty message")
		return
	}
	if trim(in.Text) == "" && len(images) > 0 && texts.Len() == 0 {
		text = "(image attached)"
	}
	s.startRun(w, pathID(r), text, images...)
}

func (s *Server) resumeChat(w http.ResponseWriter, r *http.Request) {
	s.startRun(w, pathID(r), "")
}

// undoChat restores files the agent changed from a user message on.
func (s *Server) undoChat(w http.ResponseWriter, r *http.Request) {
	var in struct {
		From int64 `json:"from"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.From == 0 {
		httpError(w, 400, "from (user message id) is required")
		return
	}
	files, err := s.ag.Undo(pathID(r), in.From)
	if err != nil && len(files) == 0 {
		httpError(w, 409, err.Error())
		return
	}
	res := map[string]any{"files": files}
	if err != nil {
		res["error"] = err.Error()
	}
	writeJSON(w, res)
}

func (s *Server) stopChat(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]bool{"ok": s.ag.Stop(pathID(r))})
}

func (s *Server) pauseChat(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]bool{"ok": s.ag.Pause(pathID(r))})
}

func (s *Server) approve(w http.ResponseWriter, r *http.Request) {
	var in struct {
		CallID   string `json:"call_id"`
		Approved bool   `json:"approved"`
		All      bool   `json:"all"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if in.All {
		writeJSON(w, map[string]bool{"ok": s.ag.ApproveAll(pathID(r))})
		return
	}
	writeJSON(w, map[string]bool{"ok": s.ag.Approve(pathID(r), in.CallID, in.Approved)})
}

// stream is the SSE endpoint. It replays the current run's events, then
// follows live, with keepalive comments so proxies never time out.
func (s *Server) stream(w http.ResponseWriter, r *http.Request) {
	id := pathID(r)
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	send := func(e agent.Event) error {
		b, err := json.Marshal(e)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
			return err
		}
		return rc.Flush()
	}
	run := s.ag.Get(id)
	if run == nil {
		state := "idle"
		if c, err := s.st.GetChat(id); err == nil {
			state = c.State
		}
		_ = send(agent.Event{Type: "end", Data: map[string]string{"state": state}})
		return
	}
	replay, ch := run.Subscribe()
	for _, e := range replay {
		if send(e) != nil {
			if ch != nil {
				run.Unsubscribe(ch)
			}
			return
		}
	}
	if ch == nil {
		return
	}
	defer run.Unsubscribe(ch)
	ping := time.NewTicker(15 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case e, ok := <-ch:
			if !ok {
				return
			}
			if send(e) != nil {
				return
			}
		case <-ping.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			if rc.Flush() != nil {
				return
			}
		}
	}
}

func (s *Server) traces(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	after, _ := strconv.ParseInt(q.Get("after"), 10, 64)
	var ids []int64
	if v := q.Get("chat_id"); v != "" {
		id, _ := strconv.ParseInt(v, 10, 64)
		ids = append(ids, id)
	} else if v := q.Get("project_id"); v != "" {
		pid, _ := strconv.ParseInt(v, 10, 64)
		chats, _ := s.st.ListChats()
		for _, c := range chats {
			if c.ProjectID == pid {
				ids = append(ids, c.ID)
			}
		}
	}
	t, err := s.st.Traces(ids, after, 500)
	if err != nil {
		httpError(w, 500, err.Error())
		return
	}
	writeJSON(w, t)
}

// hostInfo explains where the agent works on this machine and what it may do.
func (s *Server) hostInfo(w http.ResponseWriter, r *http.Request) {
	set, _ := s.st.GetSettings()
	out := map[string]any{
		"workspace":     agent.DefaultWorkspace(),
		"allowed_dirs":  agent.EffectiveAllowedDirs(set.AllowedDirs),
		"data_dir":      app.DataDir(),
		"config_dir":    app.ConfigDir(),
		"sandbox":       agent.SandboxAvailable(),
		"approval_mode": set.ApprovalMode,
		"is_root":       os.Geteuid() == 0,
	}
	if u, err := user.Current(); err == nil {
		out["user"], out["uid"], out["home"] = u.Username, u.Uid, u.HomeDir
		var groups []string
		if ids, err := u.GroupIds(); err == nil {
			for _, id := range ids {
				if g, err := user.LookupGroupId(id); err == nil {
					groups = append(groups, g.Name)
				}
			}
		}
		out["groups"] = groups
	}
	if h, err := os.Hostname(); err == nil {
		out["hostname"] = h
	}
	writeJSON(w, out)
}

// applyDefaultModel sets the default provider/model and, optionally, moves
// every chat that is not running onto it.
func (s *Server) applyDefaultModel(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ProviderID int64  `json:"provider_id"`
		Model      string `json:"model"`
		AllChats   bool   `json:"all_chats"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	in.Model = trim(in.Model)
	if _, err := s.st.GetProvider(in.ProviderID); err != nil {
		httpError(w, 400, "unknown provider")
		return
	}
	if in.Model == "" {
		httpError(w, 400, "model is required")
		return
	}
	set, err := s.st.GetSettings()
	if err != nil {
		httpError(w, 500, err.Error())
		return
	}
	set.DefaultProviderID, set.DefaultModel = in.ProviderID, in.Model
	if err := s.st.SaveSettings(set); err != nil {
		httpError(w, 500, err.Error())
		return
	}
	var n int64
	if in.AllChats {
		if n, err = s.st.SetModelForAllChats(in.ProviderID, in.Model); err != nil {
			httpError(w, 500, err.Error())
			return
		}
	}
	writeJSON(w, map[string]any{"ok": true, "chats_updated": n})
}

// ---------- GitHub ----------

func (s *Server) githubStatus(w http.ResponseWriter, r *http.Request) {
	tok, err := s.ag.GitHubToken()
	if err != nil {
		writeJSON(w, map[string]any{"connected": false, "error": err.Error()})
		return
	}
	out := map[string]any{"connected": tok != ""}
	if tok != "" && r.URL.Query().Get("check") == "1" {
		if login, err := gh.TokenInfo(r.Context(), tok); err != nil {
			out["error"] = err.Error()
		} else {
			out["login"] = login
		}
	}
	writeJSON(w, out)
}

func (s *Server) putGitHubToken(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Token string `json:"token"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	in.Token = trim(in.Token)
	login := ""
	if in.Token != "" {
		l, err := gh.TokenInfo(r.Context(), in.Token)
		if err != nil {
			httpError(w, 400, "token check failed: "+err.Error())
			return
		}
		login = l
	}
	if err := s.ag.SetGitHubToken(in.Token); err != nil {
		httpError(w, 500, err.Error())
		return
	}
	writeJSON(w, map[string]any{"ok": true, "connected": in.Token != "", "login": login})
}

// testProjectGitHub checks that the saved token can reach the project's repository.
func (s *Server) testProjectGitHub(w http.ResponseWriter, r *http.Request) {
	p, err := s.st.GetProject(pathID(r))
	if err != nil {
		notFoundOr500(w, err)
		return
	}
	if p.GitHubRepo == "" {
		httpError(w, 400, "this project has no GitHub repository")
		return
	}
	tok, err := s.ag.GitHubToken()
	if err != nil || tok == "" {
		httpError(w, 400, "add a GitHub token in Settings > GitHub first")
		return
	}
	ri, err := gh.GetRepo(r.Context(), tok, p.GitHubRepo)
	if err != nil {
		httpError(w, 400, err.Error())
		return
	}
	dir := p.Workdir
	if dir == "" {
		dir = agent.RepoDir(p.GitHubRepo)
	}
	writeJSON(w, map[string]any{"ok": true, "repo": ri.FullName, "default_branch": ri.DefaultBranch, "private": ri.Private, "can_push": ri.Permissions.Push, "checkout": dir})
}

// ---------- memory ----------

func (s *Server) listMemories(w http.ResponseWriter, r *http.Request) {
	v, err := s.st.ListMemories()
	if err != nil {
		httpError(w, 500, err.Error())
		return
	}
	writeJSON(w, v)
}

func (s *Server) saveMemory(w http.ResponseWriter, r *http.Request) {
	var in store.Memory
	if !readJSON(w, r, &in) {
		return
	}
	in.ID = pathID(r)
	if in.Text = trim(in.Text); in.Text == "" {
		httpError(w, 400, "text is required")
		return
	}
	if err := s.st.SaveMemory(&in); err != nil {
		notFoundOr500(w, err)
		return
	}
	writeJSON(w, in)
}

func (s *Server) deleteMemory(w http.ResponseWriter, r *http.Request) {
	if err := s.st.DeleteMemory(pathID(r)); err != nil {
		notFoundOr500(w, err)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) deleteAllMemories(w http.ResponseWriter, r *http.Request) {
	if err := s.st.DeleteAllMemories(); err != nil {
		httpError(w, 500, err.Error())
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

// ---------- browser ----------

func (s *Server) browserStatus(w http.ResponseWriter, r *http.Request) {
	set, _ := s.st.GetSettings()
	writeJSON(w, map[string]any{
		"enabled":    set.BrowserEnabled,
		"path":       webtool.Find(),
		"unit_ready": webtool.UnitsReady(),
		"status":     webtool.ReadStatus(),
	})
}

func (s *Server) browserAction(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Action string `json:"action"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if err := webtool.RequestJob(in.Action); err != nil {
		httpError(w, 400, err.Error())
		return
	}
	s.browserStatus(w, r)
}

// ---------- Telegram ----------

func (s *Server) telegramStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.tg.Status())
}

func (s *Server) putTelegram(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Token  *string `json:"token"`
		Notify *bool   `json:"notify"`
		Proxy  *string `json:"proxy"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if in.Proxy != nil {
		if err := s.tg.SetProxy(*in.Proxy); err != nil {
			httpError(w, 400, err.Error())
			return
		}
		s.pb.Start()
	}
	if in.Token != nil {
		if err := s.tg.SetToken(r.Context(), *in.Token); err != nil {
			httpError(w, 400, err.Error())
			return
		}
	}
	if in.Notify != nil {
		if err := s.tg.SetNotify(*in.Notify); err != nil {
			httpError(w, 500, err.Error())
			return
		}
	}
	// give the poller a moment to connect so the status is meaningful
	for i := 0; i < 20 && in.Token != nil && *in.Token != "" && !s.tg.Status().Connected; i++ {
		time.Sleep(100 * time.Millisecond)
	}
	writeJSON(w, s.tg.Status())
}

func (s *Server) unpairTelegram(w http.ResponseWriter, r *http.Request) {
	if err := s.tg.Unpair(); err != nil {
		httpError(w, 500, err.Error())
		return
	}
	writeJSON(w, s.tg.Status())
}
