// Package store is the SQLite persistence layer (pure Go driver).
package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/toomajnistam/sark/internal/llm"
)

// Store wraps the database.
type Store struct{ db *sql.DB }

// ErrNotFound is returned for missing rows.
var ErrNotFound = errors.New("not found")

const schema = `
CREATE TABLE IF NOT EXISTS settings (key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS providers (
  id INTEGER PRIMARY KEY, name TEXT NOT NULL, kind TEXT NOT NULL,
  base_url TEXT NOT NULL DEFAULT '', api_key_enc TEXT NOT NULL DEFAULT '',
  default_model TEXT NOT NULL DEFAULT '', created INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS provider_models (
  provider_id INTEGER NOT NULL REFERENCES providers(id) ON DELETE CASCADE,
  model TEXT NOT NULL, enabled INTEGER NOT NULL DEFAULT 0,
  status TEXT NOT NULL DEFAULT '', latency_ms INTEGER NOT NULL DEFAULT 0,
  error TEXT NOT NULL DEFAULT '', tested INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (provider_id, model));
CREATE TABLE IF NOT EXISTS servers (
  id INTEGER PRIMARY KEY, name TEXT NOT NULL UNIQUE, host TEXT NOT NULL, port INTEGER NOT NULL DEFAULT 22,
  username TEXT NOT NULL, auth_type TEXT NOT NULL, secret_enc TEXT NOT NULL DEFAULT '',
  passphrase_enc TEXT NOT NULL DEFAULT '', host_key TEXT NOT NULL DEFAULT '', created INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS projects (
  id INTEGER PRIMARY KEY, name TEXT NOT NULL, workdir TEXT NOT NULL DEFAULT '',
  server_id INTEGER NOT NULL DEFAULT 0, instructions TEXT NOT NULL DEFAULT '', created INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS chats (
  id INTEGER PRIMARY KEY, project_id INTEGER NOT NULL DEFAULT 0, title TEXT NOT NULL,
  provider_id INTEGER NOT NULL DEFAULT 0, model TEXT NOT NULL DEFAULT '',
  state TEXT NOT NULL DEFAULT 'idle', cost REAL NOT NULL DEFAULT 0, cost_cap REAL NOT NULL DEFAULT 2,
  summary TEXT NOT NULL DEFAULT '', summarized_upto INTEGER NOT NULL DEFAULT 0,
  last_context_tokens INTEGER NOT NULL DEFAULT 0, created INTEGER NOT NULL, updated INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS messages (
  id INTEGER PRIMARY KEY, chat_id INTEGER NOT NULL, role TEXT NOT NULL, data TEXT NOT NULL,
  model TEXT NOT NULL DEFAULT '', input_tokens INTEGER NOT NULL DEFAULT 0,
  output_tokens INTEGER NOT NULL DEFAULT 0, cost REAL NOT NULL DEFAULT 0, created INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS messages_chat ON messages(chat_id, id);
CREATE TABLE IF NOT EXISTS traces (
  id INTEGER PRIMARY KEY, chat_id INTEGER NOT NULL, kind TEXT NOT NULL, data TEXT NOT NULL, created INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS traces_chat ON traces(chat_id, id);
CREATE TABLE IF NOT EXISTS project_edits (
  id INTEGER PRIMARY KEY, project_id INTEGER NOT NULL, path TEXT NOT NULL, diff TEXT NOT NULL, created INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS memories (
  id INTEGER PRIMARY KEY, text TEXT NOT NULL, chat_id INTEGER NOT NULL DEFAULT 0,
  created INTEGER NOT NULL, updated INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS sessions (token_hash TEXT PRIMARY KEY, expires INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS file_snapshots (
  id INTEGER PRIMARY KEY, chat_id INTEGER NOT NULL, turn INTEGER NOT NULL, path TEXT NOT NULL,
  existed INTEGER NOT NULL, content BLOB, created INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS file_snapshots_chat ON file_snapshots(chat_id, turn);
`

// Open opens (and migrates) the database in dir.
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	dsn := "file:" + filepath.Join(dir, "data.db") + "?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // serialize access; simple and safe for SQLite
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	st := &Store{db: db}
	if err := st.migrate(); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	if err := st.initPersona(); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return st, nil
}

// addColumn adds a column if it is missing; reports whether it was added.
func (s *Store) addColumn(table, col, def string) (bool, error) {
	rows, err := s.db.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return false, err
		}
		if n == col {
			return false, nil
		}
	}
	rows.Close()
	_, err = s.db.Exec(`ALTER TABLE ` + table + ` ADD COLUMN ` + col + ` ` + def)
	return err == nil, err
}

func (s *Store) migrate() error {
	for _, c := range [][2]string{
		{"github_repo", "TEXT NOT NULL DEFAULT ''"},
		{"github_branch", "TEXT NOT NULL DEFAULT ''"},
		{"github_mode", "TEXT NOT NULL DEFAULT 'pr'"},
	} {
		if _, err := s.addColumn("projects", c[0], c[1]); err != nil {
			return err
		}
	}
	if _, err := s.addColumn("servers", "full_access", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return err
	}
	if _, err := s.addColumn("chats", "tokens_out", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return err
	}
	added, err := s.addColumn("chats", "tokens_in", "INTEGER NOT NULL DEFAULT 0")
	if err != nil {
		return err
	}
	if added { // backfill totals from saved messages
		_, err = s.db.Exec(`UPDATE chats SET
		  tokens_in=(SELECT COALESCE(SUM(input_tokens),0) FROM messages WHERE chat_id=chats.id),
		  tokens_out=(SELECT COALESCE(SUM(output_tokens),0) FROM messages WHERE chat_id=chats.id)`)
	}
	return err
}

// Close closes the DB.
func (s *Store) Close() error { return s.db.Close() }

func now() int64 { return time.Now().Unix() }

// ---------- settings ----------

// Price is per million tokens in USD, plus the model's context window.
type Price struct {
	Input   float64 `json:"input"`
	Output  float64 `json:"output"`
	Context int     `json:"context"`
}

// ModelRef names one model of one provider.
type ModelRef struct {
	ProviderID int64  `json:"provider_id"`
	Model      string `json:"model"`
}

// Settings are runtime settings editable in the web panel.
type Settings struct {
	ApprovalMode       string           `json:"approval_mode"`        // autonomous | safe | all  (host)
	RemoteApprovalMode string           `json:"remote_approval_mode"` // autonomous | safe | all  (SSH servers)
	AgentStyle         string           `json:"agent_style"`          // ask | autonomous
	AllowedDirs        []string         `json:"allowed_dirs"`
	SummarizeLevel     string           `json:"summarize_level"` // off | light | medium | aggressive
	DefaultCostCap     float64          `json:"default_cost_cap"`
	ShellTimeoutSec    int              `json:"shell_timeout_sec"`
	MaxSteps           int              `json:"max_steps"`
	MaxOutputTokens    int              `json:"max_output_tokens"`
	DefaultProviderID  int64            `json:"default_provider_id"`
	DefaultModel       string           `json:"default_model"`
	CustomInstructions string           `json:"custom_instructions"`
	ContextBudget      int              `json:"context_budget"`     // max tokens sent per request (0 = model window)
	FallbackModels     []ModelRef       `json:"fallback_models"`    // tried in order when a chat's model fails
	SwitchAfterSec     int              `json:"silence_switch_sec"` // with backups: switch when the model is silent this long (0 = never)
	MemoryEnabled      bool             `json:"memory_enabled"`     // agent may save/read memories
	MemoryAuto         string           `json:"memory_auto"`        // "" (on) | "off": review each finished task for things to remember
	BrowserEnabled     bool             `json:"browser_enabled"`    // browser_open tool (needs Chromium)
	Pricing            map[string]Price `json:"pricing"`
}

// DefaultPricing is a starting point; prices change, so it is editable.
func DefaultPricing() map[string]Price {
	return map[string]Price{
		"claude-opus-4-5":       {5, 25, 200000},
		"claude-opus-4":         {15, 75, 200000},
		"claude-sonnet-4":       {3, 15, 200000},
		"claude-haiku-4":        {1, 5, 200000},
		"claude-3-5-haiku":      {0.8, 4, 200000},
		"gpt-5":                 {1.25, 10, 400000},
		"gpt-5-mini":            {0.25, 2, 400000},
		"gpt-5-nano":            {0.05, 0.4, 400000},
		"gpt-4.1":               {2, 8, 1000000},
		"gpt-4.1-mini":          {0.4, 1.6, 1000000},
		"gpt-4o":                {2.5, 10, 128000},
		"gpt-4o-mini":           {0.15, 0.6, 128000},
		"o3":                    {2, 8, 200000},
		"o4-mini":               {1.1, 4.4, 200000},
		"gemini-3-pro":          {2, 12, 1048576},
		"gemini-3-flash":        {0.5, 3, 1048576},
		"gemini-2.5-pro":        {1.25, 10, 1048576},
		"gemini-2.5-flash":      {0.3, 2.5, 1048576},
		"gemini-2.5-flash-lite": {0.1, 0.4, 1048576},
		"gemini-2.0-flash":      {0.1, 0.4, 1048576},
		"deepseek-chat":         {0.27, 1.1, 64000},
		"deepseek-reasoner":     {0.55, 2.19, 64000},
	}
}

// DefaultSettings returns defaults.
func DefaultSettings() Settings {
	return Settings{SwitchAfterSec: 1800,
		ApprovalMode:       "safe",
		RemoteApprovalMode: "all",
		AgentStyle:         "ask",
		AllowedDirs:        []string{},
		SummarizeLevel:     "medium",
		DefaultCostCap:     2,
		ShellTimeoutSec:    1800,
		MaxSteps:           100,
		MaxOutputTokens:    8192,
		MemoryEnabled:      true,
		Pricing:            DefaultPricing(),
	}
}

// GetSettings loads settings merged over defaults.
func (s *Store) GetSettings() (Settings, error) {
	st := DefaultSettings()
	var v string
	err := s.db.QueryRow(`SELECT value FROM settings WHERE key='app'`).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	if err := json.Unmarshal([]byte(v), &st); err != nil {
		return DefaultSettings(), err
	}
	if st.Pricing == nil {
		st.Pricing = DefaultPricing()
	}
	// Settings saved before Gemini support: add its default prices once.
	hasGemini := false
	for k := range st.Pricing {
		if strings.HasPrefix(k, "gemini") {
			hasGemini = true
			break
		}
	}
	if !hasGemini {
		for k, v := range DefaultPricing() {
			if strings.HasPrefix(k, "gemini") {
				st.Pricing[k] = v
			}
		}
	}
	if st.AllowedDirs == nil {
		st.AllowedDirs = []string{}
	}
	return st, nil
}

// SaveSettings persists settings.
func (s *Store) SaveSettings(st Settings) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO settings(key,value) VALUES('app',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, string(b))
	return err
}

// ---------- providers ----------

// Provider is an LLM endpoint. APIKeyEnc is encrypted.
type Provider struct {
	ID           int64  `json:"id"`
	Name         string `json:"name"`
	Kind         string `json:"kind"`
	BaseURL      string `json:"base_url"`
	APIKeyEnc    string `json:"-"`
	HasKey       bool   `json:"has_key"`
	DefaultModel string `json:"default_model"`
}

// ListProviders returns all providers.
func (s *Store) ListProviders() ([]Provider, error) {
	rows, err := s.db.Query(`SELECT id,name,kind,base_url,api_key_enc,default_model FROM providers ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Provider{}
	for rows.Next() {
		var p Provider
		if err := rows.Scan(&p.ID, &p.Name, &p.Kind, &p.BaseURL, &p.APIKeyEnc, &p.DefaultModel); err != nil {
			return nil, err
		}
		p.HasKey = p.APIKeyEnc != ""
		out = append(out, p)
	}
	return out, rows.Err()
}

// GetProvider loads one provider.
func (s *Store) GetProvider(id int64) (Provider, error) {
	var p Provider
	err := s.db.QueryRow(`SELECT id,name,kind,base_url,api_key_enc,default_model FROM providers WHERE id=?`, id).
		Scan(&p.ID, &p.Name, &p.Kind, &p.BaseURL, &p.APIKeyEnc, &p.DefaultModel)
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrNotFound
	}
	p.HasKey = p.APIKeyEnc != ""
	return p, err
}

// SaveProvider inserts or updates (ID==0 inserts).
func (s *Store) SaveProvider(p *Provider) error {
	if p.ID == 0 {
		r, err := s.db.Exec(`INSERT INTO providers(name,kind,base_url,api_key_enc,default_model,created) VALUES(?,?,?,?,?,?)`,
			p.Name, p.Kind, p.BaseURL, p.APIKeyEnc, p.DefaultModel, now())
		if err != nil {
			return err
		}
		p.ID, _ = r.LastInsertId()
		return nil
	}
	_, err := s.db.Exec(`UPDATE providers SET name=?,kind=?,base_url=?,api_key_enc=?,default_model=? WHERE id=?`,
		p.Name, p.Kind, p.BaseURL, p.APIKeyEnc, p.DefaultModel, p.ID)
	return err
}

// DeleteProvider removes a provider.
func (s *Store) DeleteProvider(id int64) error {
	_, err := s.db.Exec(`DELETE FROM providers WHERE id=?`, id)
	return err
}

// ModelState is what's remembered about one model of a provider: whether
// the user activated it and the result of its last test.
type ModelState struct {
	Model     string `json:"model"`
	Enabled   bool   `json:"enabled"`
	Status    string `json:"status"` // "" (untested) | ok | fail
	LatencyMS int64  `json:"latency_ms"`
	Error     string `json:"error,omitempty"`
	Tested    int64  `json:"tested"`
	Listed    bool   `json:"listed"` // still offered by the provider's model list
}

// ModelStates returns the saved states of a provider's models.
func (s *Store) ModelStates(providerID int64) (map[string]ModelState, error) {
	rows, err := s.db.Query(`SELECT model,enabled,status,latency_ms,error,tested FROM provider_models WHERE provider_id=?`, providerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]ModelState{}
	for rows.Next() {
		var m ModelState
		var en int
		if err := rows.Scan(&m.Model, &en, &m.Status, &m.LatencyMS, &m.Error, &m.Tested); err != nil {
			return nil, err
		}
		m.Enabled = en != 0
		out[m.Model] = m
	}
	return out, rows.Err()
}

// SetModelEnabled activates or deactivates a model.
func (s *Store) SetModelEnabled(providerID int64, model string, enabled bool) error {
	en := 0
	if enabled {
		en = 1
	}
	_, err := s.db.Exec(`INSERT INTO provider_models(provider_id,model,enabled) VALUES(?,?,?)
		ON CONFLICT(provider_id,model) DO UPDATE SET enabled=excluded.enabled`, providerID, model, en)
	return err
}

// SaveModelTest records a model test result.
func (s *Store) SaveModelTest(providerID int64, m ModelState) error {
	_, err := s.db.Exec(`INSERT INTO provider_models(provider_id,model,status,latency_ms,error,tested) VALUES(?,?,?,?,?,?)
		ON CONFLICT(provider_id,model) DO UPDATE SET status=excluded.status,latency_ms=excluded.latency_ms,error=excluded.error,tested=excluded.tested`,
		providerID, m.Model, m.Status, m.LatencyMS, m.Error, m.Tested)
	return err
}

// ---------- servers ----------

// Server is a remote SSH host.
type Server struct {
	ID            int64  `json:"id"`
	Name          string `json:"name"`
	Host          string `json:"host"`
	Port          int    `json:"port"`
	Username      string `json:"username"`
	AuthType      string `json:"auth_type"` // password | key
	SecretEnc     string `json:"-"`
	PassphraseEnc string `json:"-"`
	HostKey       string `json:"host_key"`
	FullAccess    bool   `json:"full_access"` // shell/file actions never ask for approval
}

const serverCols = `id,name,host,port,username,auth_type,secret_enc,passphrase_enc,host_key,full_access`

func scanServer(sc interface{ Scan(...any) error }) (Server, error) {
	var v Server
	err := sc.Scan(&v.ID, &v.Name, &v.Host, &v.Port, &v.Username, &v.AuthType, &v.SecretEnc, &v.PassphraseEnc, &v.HostKey, &v.FullAccess)
	return v, err
}

// ListServers returns all servers.
func (s *Store) ListServers() ([]Server, error) {
	rows, err := s.db.Query(`SELECT ` + serverCols + ` FROM servers ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Server{}
	for rows.Next() {
		v, err := scanServer(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// GetServer by id.
func (s *Store) GetServer(id int64) (Server, error) {
	v, err := scanServer(s.db.QueryRow(`SELECT `+serverCols+` FROM servers WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return v, ErrNotFound
	}
	return v, err
}

// GetServerByName by unique name.
func (s *Store) GetServerByName(name string) (Server, error) {
	v, err := scanServer(s.db.QueryRow(`SELECT `+serverCols+` FROM servers WHERE name=?`, name))
	if errors.Is(err, sql.ErrNoRows) {
		return v, ErrNotFound
	}
	return v, err
}

// SaveServer inserts or updates.
func (s *Store) SaveServer(v *Server) error {
	if v.ID == 0 {
		r, err := s.db.Exec(`INSERT INTO servers(name,host,port,username,auth_type,secret_enc,passphrase_enc,host_key,full_access,created) VALUES(?,?,?,?,?,?,?,?,?,?)`,
			v.Name, v.Host, v.Port, v.Username, v.AuthType, v.SecretEnc, v.PassphraseEnc, v.HostKey, v.FullAccess, now())
		if err != nil {
			return err
		}
		v.ID, _ = r.LastInsertId()
		return nil
	}
	_, err := s.db.Exec(`UPDATE servers SET name=?,host=?,port=?,username=?,auth_type=?,secret_enc=?,passphrase_enc=?,host_key=?,full_access=? WHERE id=?`,
		v.Name, v.Host, v.Port, v.Username, v.AuthType, v.SecretEnc, v.PassphraseEnc, v.HostKey, v.FullAccess, v.ID)
	return err
}

// SetServerHostKey records a trusted host key (trust on first use).
func (s *Store) SetServerHostKey(id int64, key string) error {
	_, err := s.db.Exec(`UPDATE servers SET host_key=? WHERE id=?`, key, id)
	return err
}

// DeleteServer removes a server.
func (s *Store) DeleteServer(id int64) error {
	_, err := s.db.Exec(`DELETE FROM servers WHERE id=?`, id)
	return err
}

// ---------- projects ----------

// Project groups chats with a working directory and instructions.
type Project struct {
	ID           int64  `json:"id"`
	Name         string `json:"name"`
	Workdir      string `json:"workdir"`
	ServerID     int64  `json:"server_id"`
	Instructions string `json:"instructions"`
	GitHubRepo   string `json:"github_repo"`   // owner/name, empty = no GitHub
	GitHubBranch string `json:"github_branch"` // base branch, empty = repo default
	GitHubMode   string `json:"github_mode"`   // pr | push
}

const projectCols = `id,name,workdir,server_id,instructions,github_repo,github_branch,github_mode`

func scanProject(sc interface{ Scan(...any) error }) (Project, error) {
	var p Project
	err := sc.Scan(&p.ID, &p.Name, &p.Workdir, &p.ServerID, &p.Instructions, &p.GitHubRepo, &p.GitHubBranch, &p.GitHubMode)
	return p, err
}

// ListProjects returns all projects.
func (s *Store) ListProjects() ([]Project, error) {
	rows, err := s.db.Query(`SELECT ` + projectCols + ` FROM projects ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Project{}
	for rows.Next() {
		p, err := scanProject(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// GetProject by id.
func (s *Store) GetProject(id int64) (Project, error) {
	p, err := scanProject(s.db.QueryRow(`SELECT `+projectCols+` FROM projects WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrNotFound
	}
	return p, err
}

// SaveProject inserts or updates.
func (s *Store) SaveProject(p *Project) error {
	if p.ID == 0 {
		r, err := s.db.Exec(`INSERT INTO projects(name,workdir,server_id,instructions,github_repo,github_branch,github_mode,created) VALUES(?,?,?,?,?,?,?,?)`,
			p.Name, p.Workdir, p.ServerID, p.Instructions, p.GitHubRepo, p.GitHubBranch, p.GitHubMode, now())
		if err != nil {
			return err
		}
		p.ID, _ = r.LastInsertId()
		return nil
	}
	_, err := s.db.Exec(`UPDATE projects SET name=?,workdir=?,server_id=?,instructions=?,github_repo=?,github_branch=?,github_mode=? WHERE id=?`,
		p.Name, p.Workdir, p.ServerID, p.Instructions, p.GitHubRepo, p.GitHubBranch, p.GitHubMode, p.ID)
	return err
}

// DeleteProject removes a project; its chats move to "no project".
func (s *Store) DeleteProject(id int64) error {
	if _, err := s.db.Exec(`UPDATE chats SET project_id=0 WHERE project_id=?`, id); err != nil {
		return err
	}
	_, err := s.db.Exec(`DELETE FROM projects WHERE id=?`, id)
	return err
}

// ---------- chats ----------

// Chat is a conversation.
type Chat struct {
	ID                int64   `json:"id"`
	ProjectID         int64   `json:"project_id"`
	Title             string  `json:"title"`
	ProviderID        int64   `json:"provider_id"`
	Model             string  `json:"model"`
	State             string  `json:"state"` // idle | running | paused | stopped | error | capped
	Cost              float64 `json:"cost"`
	CostCap           float64 `json:"cost_cap"`
	Summary           string  `json:"summary"`
	SummarizedUpto    int64   `json:"summarized_upto"`
	LastContextTokens int     `json:"last_context_tokens"`
	TokensIn          int64   `json:"tokens_in"`
	TokensOut         int64   `json:"tokens_out"`
	Created           int64   `json:"created"`
	Updated           int64   `json:"updated"`
}

const chatCols = `id,project_id,title,provider_id,model,state,cost,cost_cap,summary,summarized_upto,last_context_tokens,tokens_in,tokens_out,created,updated`

func scanChat(sc interface{ Scan(...any) error }) (Chat, error) {
	var c Chat
	err := sc.Scan(&c.ID, &c.ProjectID, &c.Title, &c.ProviderID, &c.Model, &c.State, &c.Cost, &c.CostCap,
		&c.Summary, &c.SummarizedUpto, &c.LastContextTokens, &c.TokensIn, &c.TokensOut, &c.Created, &c.Updated)
	return c, err
}

// ListChats returns chats, newest first.
func (s *Store) ListChats() ([]Chat, error) {
	rows, err := s.db.Query(`SELECT ` + chatCols + ` FROM chats ORDER BY updated DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Chat{}
	for rows.Next() {
		c, err := scanChat(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// GetChat by id.
func (s *Store) GetChat(id int64) (Chat, error) {
	c, err := scanChat(s.db.QueryRow(`SELECT `+chatCols+` FROM chats WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrNotFound
	}
	return c, err
}

// CreateChat inserts a chat.
func (s *Store) CreateChat(c *Chat) error {
	t := now()
	r, err := s.db.Exec(`INSERT INTO chats(project_id,title,provider_id,model,state,cost,cost_cap,created,updated) VALUES(?,?,?,?,?,?,?,?,?)`,
		c.ProjectID, c.Title, c.ProviderID, c.Model, "idle", 0, c.CostCap, t, t)
	if err != nil {
		return err
	}
	c.ID, _ = r.LastInsertId()
	c.State, c.Created, c.Updated = "idle", t, t
	return nil
}

// UpdateChatMeta updates user-editable fields.
func (s *Store) UpdateChatMeta(c Chat) error {
	_, err := s.db.Exec(`UPDATE chats SET project_id=?,title=?,provider_id=?,model=?,cost_cap=?,updated=? WHERE id=?`,
		c.ProjectID, c.Title, c.ProviderID, c.Model, c.CostCap, now(), c.ID)
	return err
}

// SetChatState sets the run state.
func (s *Store) SetChatState(id int64, state string) error {
	_, err := s.db.Exec(`UPDATE chats SET state=?,updated=? WHERE id=?`, state, now(), id)
	return err
}

// AddChatCost adds to the running cost and token totals and records context size.
func (s *Store) AddChatCost(id int64, cost float64, ctxTokens, in, out int) error {
	_, err := s.db.Exec(`UPDATE chats SET cost=cost+?,tokens_in=tokens_in+?,tokens_out=tokens_out+?,last_context_tokens=?,updated=? WHERE id=?`, cost, in, out, ctxTokens, now(), id)
	return err
}

// SetSummary stores a rolling summary covering messages up to and including upto.
func (s *Store) SetSummary(id int64, summary string, upto int64) error {
	_, err := s.db.Exec(`UPDATE chats SET summary=?,summarized_upto=?,last_context_tokens=0 WHERE id=?`, summary, upto, id)
	return err
}

// ResetRunningStates marks chats left "running" by a crash as stopped.
func (s *Store) ResetRunningStates() error {
	_, err := s.db.Exec(`UPDATE chats SET state='stopped' WHERE state='running'`)
	return err
}

// DeleteChat removes a chat and its messages/traces.
func (s *Store) DeleteChat(id int64) error {
	for _, q := range []string{`DELETE FROM messages WHERE chat_id=?`, `DELETE FROM traces WHERE chat_id=?`, `DELETE FROM file_snapshots WHERE chat_id=?`, `DELETE FROM chats WHERE id=?`} {
		if _, err := s.db.Exec(q, id); err != nil {
			return err
		}
	}
	return nil
}

// ---------- messages ----------

// StoredMessage is a message row.
type StoredMessage struct {
	ID           int64       `json:"id"`
	ChatID       int64       `json:"chat_id"`
	Msg          llm.Message `json:"msg"`
	Model        string      `json:"model,omitempty"`
	InputTokens  int         `json:"input_tokens,omitempty"`
	OutputTokens int         `json:"output_tokens,omitempty"`
	Cost         float64     `json:"cost,omitempty"`
	Created      int64       `json:"created"`
}

// AddMessage appends a message.
func (s *Store) AddMessage(m *StoredMessage) error {
	b, err := json.Marshal(m.Msg)
	if err != nil {
		return err
	}
	m.Created = now()
	r, err := s.db.Exec(`INSERT INTO messages(chat_id,role,data,model,input_tokens,output_tokens,cost,created) VALUES(?,?,?,?,?,?,?,?)`,
		m.ChatID, m.Msg.Role, string(b), m.Model, m.InputTokens, m.OutputTokens, m.Cost, m.Created)
	if err != nil {
		return err
	}
	m.ID, _ = r.LastInsertId()
	_, _ = s.db.Exec(`UPDATE chats SET updated=? WHERE id=?`, m.Created, m.ChatID)
	return nil
}

// Messages returns messages of a chat with id > after.
func (s *Store) Messages(chatID, after int64) ([]StoredMessage, error) {
	rows, err := s.db.Query(`SELECT id,chat_id,data,model,input_tokens,output_tokens,cost,created FROM messages WHERE chat_id=? AND id>? ORDER BY id`, chatID, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []StoredMessage{}
	for rows.Next() {
		var m StoredMessage
		var data string
		if err := rows.Scan(&m.ID, &m.ChatID, &data, &m.Model, &m.InputTokens, &m.OutputTokens, &m.Cost, &m.Created); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(data), &m.Msg); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ---------- traces ----------

// Trace is a raw "behind the scenes" record.
type Trace struct {
	ID      int64           `json:"id"`
	ChatID  int64           `json:"chat_id"`
	Kind    string          `json:"kind"`
	Data    json.RawMessage `json:"data"`
	Created int64           `json:"created"`
}

const maxTraceBytes = 512 << 10

// AddTrace records a trace; data is any JSON-marshalable value or raw JSON.
func (s *Store) AddTrace(chatID int64, kind string, data any) (Trace, error) {
	var b []byte
	switch v := data.(type) {
	case json.RawMessage:
		b = v
	case []byte:
		b = v
	default:
		var err error
		if b, err = json.Marshal(v); err != nil {
			return Trace{}, err
		}
	}
	if len(b) > maxTraceBytes || !json.Valid(b) {
		trunc := string(b)
		if len(trunc) > maxTraceBytes {
			trunc = trunc[:maxTraceBytes] + "…[truncated]"
		}
		b, _ = json.Marshal(map[string]string{"truncated_raw": trunc})
	}
	t := Trace{ChatID: chatID, Kind: kind, Data: b, Created: now()}
	r, err := s.db.Exec(`INSERT INTO traces(chat_id,kind,data,created) VALUES(?,?,?,?)`, chatID, kind, string(b), t.Created)
	if err != nil {
		return t, err
	}
	t.ID, _ = r.LastInsertId()
	return t, nil
}

// Traces lists traces for chat ids with id > after (limit rows).
func (s *Store) Traces(chatIDs []int64, after int64, limit int) ([]Trace, error) {
	out := []Trace{}
	if len(chatIDs) == 0 {
		return out, nil
	}
	q := `SELECT id,chat_id,kind,data,created FROM traces WHERE id>? AND chat_id IN (`
	args := []any{after}
	for i, id := range chatIDs {
		if i > 0 {
			q += ","
		}
		q += "?"
		args = append(args, id)
	}
	q += `) ORDER BY id LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var t Trace
		var d string
		if err := rows.Scan(&t.ID, &t.ChatID, &t.Kind, &d, &t.Created); err != nil {
			return nil, err
		}
		t.Data = json.RawMessage(d)
		out = append(out, t)
	}
	return out, rows.Err()
}

// ---------- sessions ----------

// CreateSession stores a session token hash.
func (s *Store) CreateSession(hash string, ttl time.Duration) error {
	_, err := s.db.Exec(`INSERT INTO sessions(token_hash,expires) VALUES(?,?)`, hash, time.Now().Add(ttl).Unix())
	return err
}

// ValidSession reports whether the hash is a live session.
func (s *Store) ValidSession(hash string) bool {
	var exp int64
	if err := s.db.QueryRow(`SELECT expires FROM sessions WHERE token_hash=?`, hash).Scan(&exp); err != nil {
		return false
	}
	return exp > time.Now().Unix()
}

// DeleteSession logs out.
func (s *Store) DeleteSession(hash string) error {
	_, err := s.db.Exec(`DELETE FROM sessions WHERE token_hash=?`, hash)
	return err
}

// DeleteAllSessions invalidates every session (after password change).
func (s *Store) DeleteAllSessions() error {
	_, err := s.db.Exec(`DELETE FROM sessions`)
	return err
}

// PruneSessions removes expired sessions.
func (s *Store) PruneSessions() {
	_, _ = s.db.Exec(`DELETE FROM sessions WHERE expires<?`, now())
}

// SetModelForAllChats points every chat that is not running at one provider/model.
func (s *Store) SetModelForAllChats(providerID int64, model string) (int64, error) {
	r, err := s.db.Exec(`UPDATE chats SET provider_id=?,model=? WHERE state<>'running'`, providerID, model)
	if err != nil {
		return 0, err
	}
	return r.RowsAffected()
}

// GetKV reads a raw key from the settings table ("" when missing).
func (s *Store) GetKV(key string) (string, error) {
	var v string
	err := s.db.QueryRow(`SELECT value FROM settings WHERE key=?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// SetKV writes a raw key in the settings table; an empty value deletes it.
func (s *Store) SetKV(key, value string) error {
	if value == "" {
		_, err := s.db.Exec(`DELETE FROM settings WHERE key=?`, key)
		return err
	}
	_, err := s.db.Exec(`INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)
	return err
}

// ---------- memories ----------

// Memory is something the agent remembers about the user across chats.
type Memory struct {
	ID      int64  `json:"id"`
	Text    string `json:"text"`
	ChatID  int64  `json:"chat_id"`
	Created int64  `json:"created"`
	Updated int64  `json:"updated"`
}

// ListMemories returns all memories, oldest first.
func (s *Store) ListMemories() ([]Memory, error) {
	rows, err := s.db.Query(`SELECT id,text,chat_id,created,updated FROM memories ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Memory{}
	for rows.Next() {
		var m Memory
		if err := rows.Scan(&m.ID, &m.Text, &m.ChatID, &m.Created, &m.Updated); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// SaveMemory inserts (ID 0) or updates a memory.
func (s *Store) SaveMemory(m *Memory) error {
	t := now()
	if m.ID == 0 {
		r, err := s.db.Exec(`INSERT INTO memories(text,chat_id,created,updated) VALUES(?,?,?,?)`, m.Text, m.ChatID, t, t)
		if err != nil {
			return err
		}
		m.ID, _ = r.LastInsertId()
		m.Created, m.Updated = t, t
		return nil
	}
	r, err := s.db.Exec(`UPDATE memories SET text=?,updated=? WHERE id=?`, m.Text, t, m.ID)
	if err != nil {
		return err
	}
	if n, _ := r.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	m.Updated = t
	return nil
}

// DeleteMemory removes one memory (all when id is 0 and all is true).
func (s *Store) DeleteMemory(id int64) error {
	r, err := s.db.Exec(`DELETE FROM memories WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := r.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteAllMemories clears every memory.
func (s *Store) DeleteAllMemories() error {
	_, err := s.db.Exec(`DELETE FROM memories`)
	return err
}

// ---------- manual edits from the file editor ----------

// AddProjectEdit records a diff the user made in the editor. Successive edits
// of the same file are kept as separate entries (each is a step).
func (s *Store) AddProjectEdit(projectID int64, path, diff string) error {
	_, err := s.db.Exec(`INSERT INTO project_edits(project_id,path,diff,created) VALUES(?,?,?,?)`, projectID, path, diff, now())
	return err
}

// TakeProjectEdits returns and deletes the pending edits of a project.
func (s *Store) TakeProjectEdits(projectID int64) ([][2]string, error) {
	rows, err := s.db.Query(`SELECT id,path,diff FROM project_edits WHERE project_id=? ORDER BY id`, projectID)
	if err != nil {
		return nil, err
	}
	var out [][2]string
	var maxID int64
	for rows.Next() {
		var id int64
		var p, d string
		if err := rows.Scan(&id, &p, &d); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, [2]string{p, d})
		maxID = id
	}
	rows.Close()
	if maxID > 0 {
		_, err = s.db.Exec(`DELETE FROM project_edits WHERE project_id=? AND id<=?`, projectID, maxID)
	}
	return out, err
}

// PendingEditCount is the number of edits waiting for the agent.
func (s *Store) PendingEditCount(projectID int64) int {
	var n int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM project_edits WHERE project_id=?`, projectID).Scan(&n)
	return n
}

// ---------- file snapshots (undo) ----------

// Snapshot is a file's content before the agent first changed it in a turn
// (turn = id of the user message the run answered).
type Snapshot struct {
	Path    string
	Existed bool
	Content []byte
	Turn    int64
}

// HasSnapshot reports whether path was already saved for this turn.
func (s *Store) HasSnapshot(chatID, turn int64, path string) bool {
	var n int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM file_snapshots WHERE chat_id=? AND turn=? AND path=?`, chatID, turn, path).Scan(&n)
	return n > 0
}

// AddSnapshot saves a file's previous state.
func (s *Store) AddSnapshot(chatID int64, sn Snapshot) error {
	_, err := s.db.Exec(`INSERT INTO file_snapshots(chat_id,turn,path,existed,content,created) VALUES(?,?,?,?,?,?)`,
		chatID, sn.Turn, sn.Path, boolInt(sn.Existed), sn.Content, now())
	return err
}

// SnapshotsFrom returns, per path, the oldest snapshot taken in turn >= from.
func (s *Store) SnapshotsFrom(chatID, from int64) ([]Snapshot, error) {
	rows, err := s.db.Query(`SELECT path,existed,content,turn FROM file_snapshots WHERE chat_id=? AND turn>=? ORDER BY id`, chatID, from)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := map[string]bool{}
	var out []Snapshot
	for rows.Next() {
		var sn Snapshot
		var ex int
		if err := rows.Scan(&sn.Path, &ex, &sn.Content, &sn.Turn); err != nil {
			return nil, err
		}
		if seen[sn.Path] {
			continue
		}
		seen[sn.Path] = true
		sn.Existed = ex != 0
		out = append(out, sn)
	}
	return out, rows.Err()
}

// SnapshotTurns lists the turns of a chat that changed files, with file counts.
func (s *Store) SnapshotTurns(chatID int64) (map[int64]int, error) {
	rows, err := s.db.Query(`SELECT turn, COUNT(DISTINCT path) FROM file_snapshots WHERE chat_id=? GROUP BY turn`, chatID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]int{}
	for rows.Next() {
		var t int64
		var n int
		if err := rows.Scan(&t, &n); err != nil {
			return nil, err
		}
		out[t] = n
	}
	return out, rows.Err()
}

// DeleteSnapshotsFrom drops snapshots of turns >= from.
func (s *Store) DeleteSnapshotsFrom(chatID, from int64) error {
	_, err := s.db.Exec(`DELETE FROM file_snapshots WHERE chat_id=? AND turn>=?`, chatID, from)
	return err
}

// LastUserMessageID is the id of the chat's newest user message (0 if none).
func (s *Store) LastUserMessageID(chatID int64) int64 {
	var id int64
	_ = s.db.QueryRow(`SELECT COALESCE(MAX(id),0) FROM messages WHERE chat_id=? AND role='user'`, chatID).Scan(&id)
	return id
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
