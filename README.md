# sark

A self-hosted, minimal, coding-only AI agent with a web panel — a single static Go binary for Linux servers (amd64 / arm64).

> Inspired by Hark; not affiliated with Hark.

[English](#english) · [فارسی](#فارسی)

---

## English

### What it does
- **Web panel** (plain HTML/CSS/JS, embedded in the binary): chats and projects in the left sidebar, chat in the middle, and a **“Behind the scenes”** panel on the right that shows the raw system prompt, model requests/responses, tool calls and tool outputs. Dark/light themes and an RTL toggle (good for Persian).
- **Agent loop with tools**: `read_file`, `write_file`, `edit_file` (exact replace), `list_dir`, `shell` on the host, plus `ssh_exec`, `ssh_read_file`, `ssh_write_file` on your own remote servers.
- **Providers**: Anthropic (native API), OpenAI, Google Gemini, and any OpenAI-compatible base URL (OpenRouter, Ollama, vLLM, …). Several providers at once, API keys encrypted at rest, a *Test connection* button, and a model dropdown filled from each provider's model list (plus "Other…" for any id). A *Models* view shows every model as a card: test each one (green when it works, red with the error) and mark it Active; active models are the ones offered in the chat dropdown.
- **Streaming** over SSE with keep-alive pings. No client timeouts on model calls — slow models never time out.
- **Control**: *Stop* cancels immediately; *Pause* stops after the current step, lets you switch model, and *Resume* continues the same conversation.
- **Cost**: token usage and cost under every assistant message, total at the top of each chat, a per-chat **cost cap** (default $2) and an editable pricing table.
- **Auto-summarization** of old context: off / light (85%) / medium (70%, default) / aggressive (55%) of the model’s context window.
- **GitHub**: save a fine-grained token in Settings → GitHub, then give a project a repository. The agent clones it, edits it, and publishes either as a **pull request** on its own branch (`sark/chat-N`) or by **pushing straight to the base branch** — chosen per project. Never force-pushes; refuses to commit files that look like secrets; the token is passed to git through the environment and never written to disk or shown to the model.
- **Web**: the agent reads pages with `web_fetch` (no JavaScript). Tick **Chromium browser** in Settings → General → Web access and sark installs a headless Chromium by itself (via a small root helper, `sark-browser.path`), adding `browser_open` for pages that need JavaScript.
- **Memory**: sark keeps short notes about you across chats (your stack, conventions, how you like answers). See, edit, add or delete them in Settings → Memory, or turn memory off.
- **Delete chats** from the sidebar (✕) or the chat header (🗑).
- **Project files**: each project has a Files tab (VS Code-style tree + editor, Ctrl+S to save). Edits you save are sent to the agent as a diff with your next message in that project, and saving refuses to overwrite a file the agent changed meanwhile.
- **Context budget**: Settings → General → "Max context sent per request" caps what each request carries (summarization and the verbatim tail are sized to it); old tool outputs are trimmed automatically.
- **Screenshots**: with Chromium enabled, the agent can take phone, tablet and desktop screenshots of pages (`browser_screenshot`) and look at them to check layout and mobile responsiveness (needs a model that can see images, e.g. Claude, Gemini, GPT-4o).
- **Backup models**: Settings → General → Backup models. If a chat's model fails (quota, credit, key, server), sark switches to the next one (up to 10) and keeps working. It waits 1 minute after an error before switching, and also switches when a model sends nothing at all for 30 minutes (adjustable), so slow thinking models get their time.
- **Lean context**: Settings → General → Auto-summarization → Lean sends only a summary plus the last few messages, which keeps requests small and cheap.
- **Prompt caching**: repeated parts of each request (instructions, tools, earlier messages) are read from the provider's cache, which cuts input cost by up to ~90% on Anthropic and ~50% or more on OpenAI, Gemini and DeepSeek.
- **Undo**: every user message that led to file changes gets an Undo button that puts those files back.
- **Plan, code search, background jobs**: a visible checklist for multi-step tasks, fast grep/glob tools, and dev servers or long builds running in the background.
- **AGENTS.md**: project rules in AGENTS.md (or CLAUDE.md) are read automatically, and sark keeps the file up to date.
- **Web search and real browser testing**: searches the web without an API key, and can click, type and read console errors in a headless browser to test the apps it builds.
- **Attachments**: attach, paste or drop images and text files into the chat.
- **Telegram**: chat with sark from a private Telegram bot (messages, photos, files, approval buttons) and get notified when tasks finish. Works with long polling, optional proxy.
- **Approvals**: autonomous / safe commands automatic, others need approval / approve every command — separately for the host and for remote servers. Plus an “ask me vs. autonomous” behaviour setting.

### Install (Ubuntu/Debian with systemd)
```bash
bash <(curl -Ls https://raw.githubusercontent.com/toomajnistam/sark/main/install.sh)
```
The installer shows step-by-step progress, detects your architecture, downloads the prebuilt binary from the latest GitHub release (no compiling on the server), verifies its checksum, creates the restricted system user `sark`, creates `/var/lib/sark` (data) and `/etc/sark` (config), asks for the admin username, password and port, installs and starts `sark.service`, then opens the menu.

Pin a version: `VERSION=v0.1.0 bash <(curl -Ls …/install.sh)`.

### The menu
Run `sark` as root (or `sudo sark`). The header shows the panel URL, the command to open the menu, the admin username, the version, the service state and HTTPS status.

Menu items: change admin username / password · change port · issue SSL certificate (Let’s Encrypt) · renew SSL · disable HTTPS · update to latest release · restart / stop / start service · view logs · service status · uninstall (optionally with data and the system user).

**SSL**: uses the ACME HTTP-01 challenge on port 80. The domain must point to the server. If port 80 is busy, the menu shows which process holds it; a systemd service (e.g. nginx) is stopped for at most ~60 seconds and started again automatically. A daily `sark-renew.timer` renews certificates within 30 days of expiry.

### CLI
```
sark                 # admin menu (as root)
sark serve           # run the panel (systemd uses this)
sark setup           # first-time setup (installer uses this)
sark issue-cert --domain example.com --email you@example.com
sark renew-cert [--if-needed]
sark update [--force]
sark version
```

### Security notes
- The panel has a single admin account (bcrypt password hash). Sessions use random tokens in an HttpOnly, SameSite=Strict cookie (Secure over HTTPS); state-changing API calls also require a custom header (CSRF protection). Repeated failed logins are rate-limited per IP. Changing the admin user or password from the menu signs out every session.
- **Use HTTPS** (menu → Issue SSL certificate) or put the panel behind a VPN/SSH tunnel; over plain HTTP your password and API keys travel unencrypted.
- API keys and SSH passwords/keys are encrypted with AES-256-GCM. The key file `/etc/sark/secret.key` is created at install time; whoever can read it and the database can decrypt them. Back both up together.
- The service runs as the unprivileged user `sark` with systemd hardening (`NoNewPrivileges`, `ProtectSystem=full`, `PrivateTmp`, …). Host file tools are confined to the **allowed directories** (symlinks are resolved). Shell commands run inside a **bubblewrap** sandbox when available: the whole filesystem is read-only except the allowed directories, and the config and data directories are hidden. Without bubblewrap, commands only rely on the `sark` user’s permissions.
- The agent can only touch host paths the `sark` user may access. To let it work on a directory, add it in Settings and give the user access, e.g. `chown -R sark:sark /srv/myproject` or `setfacl -R -m u:sark:rwX /srv/myproject`.
- Remote servers: the agent has whatever rights the SSH account has. Prefer a dedicated non-root user and the “approve every command” mode for production servers. Host keys are pinned on first connection (trust on first use); a changed key is refused.
- GitHub: give the token access to only the repositories sark needs (Contents + Pull requests, read/write). Anyone who controls the server or the model's instructions can push with it. Prefer PR mode, and protect the base branch on GitHub if you want every change reviewed.
- “Safe commands” are a conservative allow-list of read-only commands (`ls`, `cat`, `grep`, `git status`, …) without redirections or command substitution. Everything else asks you first in that mode.

### Build from source
```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w -X github.com/toomajnistam/sark/internal/app.Version=v0.1.0" -o sark .
```
Releases are built by `.github/workflows/release.yml` when a `v*` tag is pushed.

---

## فارسی

<div dir="rtl">

### این برنامه چیست؟
یک ایجنت هوش مصنوعی برنامه‌نویسیِ سبک و خودمیزبان با پنل وب؛ یک فایل اجرایی واحد برای سرورهای لینوکس (amd64 و arm64).

> الهام‌گرفته از Hark؛ وابسته به Hark نیست.

### امکانات
- **پنل وب** سبک (HTML/CSS/JS ساده، داخل خود باینری): فهرست چت‌ها و پروژه‌ها در نوار سمت چپ، چت در وسط، و پنل **«پشت صحنه»** در سمت راست که پرامپت سیستم، درخواست‌ها و پاسخ‌های خام مدل، و فراخوانی ابزارها با ورودی و خروجی‌شان را نشان می‌دهد. تم تیره و روشن و دکمهٔ راست‌به‌چپ (RTL) برای فارسی.
- **ابزارهای ایجنت**: خواندن، نوشتن و ویرایش فایل، فهرست پوشه، اجرای فرمان روی سرور اصلی، و اجرای فرمان یا خواندن و نوشتن فایل روی سرورهای شخصی از طریق SSH.
- **ارائه‌دهنده‌ها**: Anthropic (API اصلی)، OpenAI، Google Gemini و هر سرویس سازگار با OpenAI (مثل OpenRouter و Ollama). کلیدها رمزنگاری‌شده ذخیره می‌شوند، دکمهٔ «تست اتصال» دارند، و مدل هر چت از لیست کشویی مدل‌های همان ارائه‌دهنده انتخاب می‌شود.
- **استریم زنده** با SSE و بدون محدودیت زمانی؛ مدل‌های کند هیچ‌وقت تایم‌اوت نمی‌شوند.
- **کنترل اجرا**: دکمهٔ «توقف» فوراً متوقف می‌کند؛ «مکث» بعد از مرحلهٔ جاری می‌ایستد تا بتوانید مدل را عوض کنید و با «ادامه» همان گفتگو را ادامه دهید.
- **هزینه**: تعداد توکن و هزینه زیر هر پاسخ، جمع هزینه بالای هر چت، **سقف هزینه** برای هر چت (پیش‌فرض ۲ دلار) و جدول قیمت قابل ویرایش.
- **خلاصه‌سازی خودکار** متن‌های قدیمی: خاموش / سبک (۸۵٪) / متوسط (۷۰٪، پیش‌فرض) / شدید (۵۵٪) از ظرفیت مدل.
- **تأیید فرمان‌ها**: کاملاً خودکار / فرمان‌های امن خودکار و بقیه با تأیید / تأیید همهٔ فرمان‌ها؛ جداگانه برای سرور اصلی و سرورهای شخصی.

### نصب (Ubuntu/Debian با systemd)
```bash
bash <(curl -Ls https://raw.githubusercontent.com/toomajnistam/sark/main/install.sh)
```
نصب‌کننده مراحل را با درصد پیشرفت نشان می‌دهد، معماری سرور را تشخیص می‌دهد، باینری آماده را از آخرین ریلیز گیت‌هاب دانلود و چک‌سام آن را بررسی می‌کند (روی سرور چیزی کامپایل نمی‌شود)، کاربر سیستمیِ محدود `sark` را می‌سازد، پوشه‌های `/var/lib/sark` و `/etc/sark` را ایجاد می‌کند، نام کاربری و رمز مدیر و پورت را می‌پرسد، سرویس را راه می‌اندازد و در پایان منو را باز می‌کند.

### منو
با دستور `sark` (به‌عنوان root) منو باز می‌شود. بالای منو آدرس پنل، دستور باز کردن منو، نام کاربری مدیر، نسخه، وضعیت سرویس و HTTPS نمایش داده می‌شود.

گزینه‌ها: تغییر نام کاربری و رمز مدیر، تغییر پورت، دریافت گواهی SSL از Let’s Encrypt، تمدید SSL، غیرفعال کردن HTTPS، به‌روزرسانی به آخرین نسخه، ری‌استارت / توقف / شروع سرویس، مشاهدهٔ لاگ‌ها، وضعیت سرویس، و حذف کامل (با امکان حذف داده‌ها و کاربر سیستمی).

**SSL**: دامنه باید به IP سرور اشاره کند و پورت ۸۰ از اینترنت در دسترس باشد. اگر پورت ۸۰ اشغال باشد، منو برنامهٔ اشغال‌کننده را نشان می‌دهد، آن را حداکثر حدود ۶۰ ثانیه متوقف می‌کند و دوباره راه می‌اندازد. تمدید خودکار هر روز بررسی می‌شود.

### نکات امنیتی
- حتماً **HTTPS** را فعال کنید یا پنل را پشت VPN/تونل SSH قرار دهید؛ در HTTP ساده رمز و کلیدها رمزنگاری نمی‌شوند.
- کلیدهای API و رمزها/کلیدهای SSH با AES-256-GCM رمزنگاری می‌شوند. فایل کلید `/etc/sark/secret.key` هنگام نصب ساخته می‌شود؛ از آن همراه با دیتابیس نسخهٔ پشتیبان بگیرید.
- سرویس با کاربر بدون دسترسی `sark` و با محدودیت‌های systemd اجرا می‌شود. ابزارهای فایل فقط در **پوشه‌های مجاز** کار می‌کنند. فرمان‌های شل در صورت نصب بودن **bubblewrap** داخل سندباکس اجرا می‌شوند؛ کل فایل‌سیستم فقط‌خواندنی است جز پوشه‌های مجاز، و پوشه‌های تنظیمات و داده پنهان‌اند.
- برای اینکه ایجنت روی یک پوشه کار کند، آن را در تنظیمات اضافه کنید و به کاربر `sark` دسترسی بدهید، مثلاً: `chown -R sark:sark /srv/myproject`
- روی سرورهای شخصی، ایجنت همان دسترسی حساب SSH را دارد. برای سرورهای حساس از کاربر غیر root و حالت «تأیید همهٔ فرمان‌ها» استفاده کنید. کلید میزبان در اولین اتصال ذخیره می‌شود و تغییر آن رد می‌شود.

</div>
