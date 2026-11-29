# Build notes

## Renaming
The name lives in one place per artifact:
- Go: `internal/app/app.go` (`Name`, `Repo`; release builds also inject them via `-ldflags -X`)
- `install.sh`: `APP_NAME`, `REPO` at the top
- `.github/workflows/release.yml`: `APP_NAME` env (repo comes from `github.repository`)
- Module path `github.com/toomajnistam/sark` (go.mod + imports) if the repo itself moves.
Paths, unit name, system user, env overrides (`SARK_CONFIG_DIR`, `SARK_DATA_DIR`) are derived from `app.Name`.

## Done
- Single static binary (CGO_ENABLED=0, pure-Go SQLite `modernc.org/sqlite`), web UI embedded with `go:embed`.
- `go vet` + `go build` pass for linux/amd64 and linux/arm64 (Go 1.27.4). Unit tests: safe-command classifier, path confinement (incl. symlink escape), history repair, pricing lookup.
- Web panel: login (bcrypt, session cookie, CSRF header, per-IP lockout), chats + projects sidebar, chat with streaming, "behind the scenes" trace panel (system prompt, raw requests/responses, tool calls/results; per chat or per project), dark/light/auto theme, RTL toggle, `dir=auto` text.
- Settings: providers (Anthropic native / OpenAI / OpenAI-compatible) with encrypted keys (AES-256-GCM, key file at install) and Test connection (lists models); per-chat provider/model; approval modes (host and remote separately: autonomous / safe-auto / approve all); ask-vs-autonomous behaviour; allowed directories; summarization level (off / light 85% / medium 70% / aggressive 55%); default cost cap ($2); shell timeout; max steps; editable pricing table with context sizes.
- SSH servers (password or private key + passphrase), host-key TOFU pinning, Test connection; tools `ssh_exec`, `ssh_read_file`, `ssh_write_file`.
- Agent loop with tools `read_file`, `write_file`, `edit_file`, `list_dir`, `shell` + ssh tools; approvals inline in chat; runs outlive the HTTP request and replay on reconnect; SSE keepalive every 15 s; no client/response-header timeouts on model calls.
- Stop (immediate context cancel, kills shell process group / SSH session), Pause (after current step) → switch model → Resume. Interrupted histories are repaired automatically.
- Per-message tokens + cost, chat total, cost cap stop + notice; auto-summarization + retry on context-overflow errors.
- CLI: `serve`, `menu` (default as root), `setup`, `issue-cert`, `renew-cert [--if-needed]`, `update [--force]`, `version`.
- Menu: header (panel URL, `sark`, admin, version, service, HTTPS); change admin user/password (signs out all sessions via config watch), port (rewrites unit), issue/renew/disable SSL, update from GitHub release (SHA256 verified), restart/stop/start, logs (tail/follow), status, uninstall (optional data + user).
- Let's Encrypt via `golang.org/x/crypto/acme` HTTP-01 standalone; if :80 is busy the owner is found (`ss` + `/proc/<pid>/cgroup`), a systemd unit is stopped ≤ ~60 s and restarted; daily `sark-renew.timer`. Cert hot-reloads in the server.
- install.sh with % steps, arch detection, release download + checksum, user/dirs/unit, prompts, starts service, opens menu. Release workflow builds both arches with ldflags + SHA256SUMS.

- GitHub (v0.1.5): token in settings KV `github_token` (encrypted); project columns github_repo/github_branch/github_mode (pr|push). Package internal/gh runs git with token via GIT_CONFIG_* extraheader env (not on disk). Tools github_sync (clone/fetch/rebase --autostash onto the right branch) and github_publish (add -A, secret guard, commit, push without force, open/reuse PR via REST). PR mode branch sark/chat-<id>. Push mode publish asks approval unless host approval mode is autonomous. Checkout = project workdir, or <DataDir>/workspace/<owner>-<repo> (added to allowed dirs). Test with a local git-http-backend fake GitHub (internal/gh/gh_test.go).
- Enter sends, Shift+Enter newline (v0.1.5).

## Tested in sandbox
Mock OpenAI-compatible and Anthropic streaming servers: full tool loop, approval round-trip, stop mid-stream, pause/resume, cost cap, summarization, provider test. Real OpenSSH server: password auth, TOFU, all three ssh tools. Headless Chromium: login, chat streaming, trace panel, settings, dark + RTL. Menu header and password change via menu.

## Not tested / limitations
- No real systemd, Let's Encrypt, GitHub release or real Anthropic/OpenAI endpoint was available in the sandbox: `setup` unit install, `issue-cert`, `update` and install.sh were checked for syntax/logic only. Do a first run on a throwaway Ubuntu 22.04 VM and tag a release (`git tag v0.1.0 && git push --tags`) before using the one-liner — the installer needs a published release.
- Shell confinement is strong only with bubblewrap (installed by install.sh). Works on Ubuntu 22.04; on 24.04+ AppArmor may block unprivileged user namespaces → automatic fallback to unsandboxed `sh` (restricted user + cwd check only). Without bwrap, commands can read anything world-readable and the service user's files, including `/etc/sark/secret.key`.
- File tools can only reach directories the `sark` user has OS permissions for; adding a dir in Settings does not grant permissions (chown/setfacl it).
- Safe-command list is conservative; anything with redirection (`>`), `$(…)`, or unknown commands needs approval in "safe" mode.
- Costs use the editable pricing table (defaults may be outdated); unknown models cost $0 so the cap can't trigger for them. Anthropic prompt caching is not used.
- Context fill uses the last call's token count; context window comes from the pricing table (default 128k when unknown).
- GitHub: host only (not on SSH servers); one checkout per project shared by its chats (PR mode refuses to switch branch while another chat's branch has uncommitted changes); no fork workflow; not tested against real github.com push/PR (fake server in tests).
- Single admin user; no multi-user support. Images/attachments not supported.
- `ssh_read_file` is capped at 2 MiB; tool outputs sent to the model are clipped at ~30 KB.
- go.mod declares `go 1.27.4` (the toolchain used here); setup-go in the workflow reads it from go.mod.
- Web: `web_fetch` always on (GET, 8 MiB cap, HTML→text, paged 24k chars). Chromium: panel writes `<data>/browser/request`; `sark-browser.path` starts root oneshot `sark browser-job` (apt deps + Chrome for Testing headless shell on amd64; apt `chromium` or existing binary elsewhere; snap is skipped). Units are created by setup, by `sark post-update` after Update, or when the menu opens. Real install not tested on a server (Render tested with Playwright's headless shell).
- Memory: table `memories`; tools `memory_save`/`memory_delete`; injected into the system prompt; Settings → Memory to view/edit/delete; `memory_enabled` setting.
- Chromium install order: Chrome for Testing zip (amd64+arm64; Google storage is blocked in some regions -> 403) -> existing non-snap binary / apt chromium -> Ubuntu xtradeb PPA (pinned: only chromium*) . SARK_CHROME_URL overrides the zip URL.
- Files tab: API GET/PUT /api/projects/{id}/files|file, root = workdir or GitHub checkout, symlink-safe, 2 MB cap, mtime conflict check (409). Diffs (internal/textdiff, LCS) stored in project_edits and prepended to the next user message between [Editor changes] markers; UI shows them as a collapsible note. Plain textarea editor (no syntax highlighting).
- Context: settings.context_budget (tokens) caps e.price.Context; history clips all but the newest 8 tool results to 2000 chars.
- Chat hides tool steps/usage by default (Behind the scenes > 'steps in chat' toggle, localStorage sark.showSteps); a 'working' pill shows progress.
- xtradeb PPA now added by hand: key from keyserver.ubuntu.com over HTTPS with retries (fingerprint via Launchpad API, fallback constant), signed-by source, apt update retries; skipped if a source already mentions xtradeb/apps.
- v0.1.9: working status button in chat header (step count, opens Behind the scenes); Backup models queue (Settings>General, up to 10; settings.fallback_models; on model error: one retry for network/5xx, then switch chat to next untried model, notice + model_switch event); phone layout pass (compact chat header with ⋯ toggle for model bar/cap, full-screen settings with scrolling tabs, wrapped forms, pricing table scroll, 16px inputs, touch: Enter = newline).
- v0.1.10: browser_screenshot tool (phone 390x844 / tablet / desktop, optional height up to 4000, JPEG q72) attached to the tool result as llm.Image; Anthropic: image block inside tool_result; OpenAI/Gemini: user message with image_url parts after the tool batch; only the newest 2 screenshots kept in history; 400 mentioning image -> resend without images. Screenshot shown in the tool block (steps in chat) .
- v0.1.11: with backup models, any error switches at once (no same-model retry); idle watchdog (settings.switch_after_sec, default 60, 0=never; llm.Request.IdleTimeout resets on every byte read) -> ErrNoResponse -> switch; when every model failed, wait 1 min and go through the list again (2 extra rounds). Summarization level 'lean': summarize once a request reaches 12k tokens and >8 unsummarized messages, keep ~4k tokens verbatim, old tool output clipped to 800 chars (newest 4 kept).
- v0.1.12: model error -> wait 1 min, then switch to next backup. Silence watchdog now settings.silence_switch_sec (default 1800 = 30 min; options 10/20/30/60 min/never) so slow thinking models (GLM etc.) are not dropped. Fixed: server rejected summarize level 'lean'.
- v0.1.13: model cards sorted 'Working first' by default (select, saved in localStorage sark.modelSort), 'Working only' filter, 'Activate working' button. Model dropdowns (chat, default, backups) list active + tested-working models, working first, marked with ✓ (GET /api/providers/{id}/models?detail=1 -> {models, ok}).
- v0.1.14: prompt caching. Anthropic: cache_control breakpoints on system, newest message and previous user turn (markCache); usage cache_read/cache_write, cost = normal input + 0.1x reads + 1.25x writes. OpenAI-compatible (OpenAI, Gemini, DeepSeek): automatic prefix caching, cached_tokens/prompt_cache_hit_tokens parsed, billed at 0.5x (conservative). Old tool output now clipped in batches so the sent prefix stays identical between steps. Trace shows 'N cached'. RTL: each paragraph/list/heading gets its own direction (Persian if >=~23% RTL letters), fixes Persian text that starts with an English word.
