package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/toomajnistam/sark/internal/app"
	"github.com/toomajnistam/sark/internal/store"
)

// ---------- search tools ----------

var skipDirs = map[string]bool{".git": true, "node_modules": true, "vendor": true, "dist": true, "build": true,
	"target": true, ".next": true, "__pycache__": true, ".venv": true, "venv": true, ".cache": true}

func toolGrep(ctx context.Context, c *confine, args map[string]any) (string, error) {
	pat := str(args, "pattern")
	if pat == "" {
		return "", errors.New("pattern is required")
	}
	if b, _ := args["ignore_case"].(bool); b {
		pat = "(?i)" + pat
	}
	re, err := regexp.Compile(pat)
	if err != nil {
		return "", fmt.Errorf("bad pattern: %v", err)
	}
	root, err := c.resolve(str(args, "path"))
	if err != nil {
		return "", err
	}
	include := str(args, "include")
	maxN := intArg(args, "max_results", 100)
	if maxN <= 0 || maxN > 500 {
		maxN = 100
	}
	var out []string
	files, more := 0, false
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || ctx.Err() != nil {
			return nil
		}
		if d.IsDir() {
			if p != root && skipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if include != "" {
			if ok, _ := filepath.Match(include, d.Name()); !ok {
				return nil
			}
		}
		if info, err := d.Info(); err != nil || info.Size() > 2<<20 || !info.Mode().IsRegular() {
			return nil
		}
		f, err := os.Open(p)
		if err != nil {
			return nil
		}
		defer f.Close()
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64*1024), 1<<20)
		n, hit := 0, false
		for sc.Scan() {
			n++
			line := sc.Text()
			if n == 1 && strings.ContainsRune(line, 0) {
				return nil // binary
			}
			if re.MatchString(line) {
				if len(out) >= maxN {
					more = true
					return filepath.SkipAll
				}
				if len(line) > 300 {
					line = line[:300] + "…"
				}
				rel, _ := filepath.Rel(root, p)
				out = append(out, fmt.Sprintf("%s:%d: %s", rel, n, line))
				hit = true
			}
		}
		if hit {
			files++
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if len(out) == 0 {
		return "No matches in " + root, nil
	}
	res := fmt.Sprintf("%d matches in %d files (paths relative to %s):\n%s", len(out), files, root, strings.Join(out, "\n"))
	if more {
		res += fmt.Sprintf("\n[stopped at %d results; narrow the pattern or path]", maxN)
	}
	return res, nil
}

// globRe turns a ** glob into a regexp over slash paths.
func globRe(pat string) (*regexp.Regexp, error) {
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(pat); i++ {
		ch := pat[i]
		switch {
		case ch == '*' && i+1 < len(pat) && pat[i+1] == '*':
			i++
			if i+1 < len(pat) && pat[i+1] == '/' {
				i++
				b.WriteString("(?:.*/)?")
			} else {
				b.WriteString(".*")
			}
		case ch == '*':
			b.WriteString("[^/]*")
		case ch == '?':
			b.WriteString("[^/]")
		default:
			b.WriteString(regexp.QuoteMeta(string(ch)))
		}
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}

func toolGlob(ctx context.Context, c *confine, args map[string]any) (string, error) {
	pat := strings.TrimPrefix(str(args, "pattern"), "./")
	if pat == "" {
		return "", errors.New("pattern is required")
	}
	if !strings.Contains(pat, "/") {
		pat = "**/" + pat
	}
	re, err := globRe(pat)
	if err != nil {
		return "", err
	}
	root, err := c.resolve(str(args, "path"))
	if err != nil {
		return "", err
	}
	type hit struct {
		p string
		t time.Time
	}
	var hits []hit
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || ctx.Err() != nil {
			return nil
		}
		if d.IsDir() {
			if p != root && skipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		if re.MatchString(filepath.ToSlash(rel)) {
			var t time.Time
			if info, err := d.Info(); err == nil {
				t = info.ModTime()
			}
			hits = append(hits, hit{rel, t})
		}
		if len(hits) > 2000 {
			return filepath.SkipAll
		}
		return nil
	})
	if len(hits) == 0 {
		return "No files match " + pat + " in " + root, nil
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].t.After(hits[j].t) })
	var b strings.Builder
	fmt.Fprintf(&b, "%d files (relative to %s):\n", len(hits), root)
	for i, h := range hits {
		if i == 300 {
			fmt.Fprintf(&b, "… and %d more\n", len(hits)-300)
			break
		}
		b.WriteString(h.p + "\n")
	}
	return b.String(), nil
}

// ---------- background jobs ----------

type job struct {
	ID      int
	Command string
	Log     string
	Started time.Time
	done    chan struct{}
	exit    int
	pid     int
}

var jobs = struct {
	sync.Mutex
	next int
	m    map[int]*job
}{m: map[int]*job{}}

func startJob(c *confine, cwd, command string) (string, error) {
	dir := filepath.Join(app.DataDir(), "jobs")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", err
	}
	jobs.Lock()
	jobs.next++
	id := jobs.next
	jobs.Unlock()
	logPath := filepath.Join(dir, fmt.Sprintf("job-%d-%d.log", os.Getpid(), id))
	f, err := os.Create(logPath)
	if err != nil {
		return "", err
	}
	cmd, _ := shellCmd(context.Background(), c, cwd, command)
	cmd.Stdout, cmd.Stderr = f, f
	if err := cmd.Start(); err != nil {
		f.Close()
		return "", err
	}
	j := &job{ID: id, Command: command, Log: logPath, Started: time.Now(), done: make(chan struct{}), pid: cmd.Process.Pid}
	jobs.Lock()
	jobs.m[id] = j
	jobs.Unlock()
	go func() {
		_ = cmd.Wait()
		f.Close()
		if cmd.ProcessState != nil {
			j.exit = cmd.ProcessState.ExitCode()
		}
		close(j.done)
	}()
	time.Sleep(1500 * time.Millisecond) // catch immediate failures
	return fmt.Sprintf("Started background job %d: %s\n%s", id, command, jobStatus(j, 30)), nil
}

func (j *job) running() bool {
	select {
	case <-j.done:
		return false
	default:
		return true
	}
}

func jobStatus(j *job, lines int) string {
	state := fmt.Sprintf("running for %s", time.Since(j.Started).Round(time.Second))
	if !j.running() {
		state = fmt.Sprintf("finished, exit code %d", j.exit)
	}
	data, _ := os.ReadFile(j.Log)
	text := string(data)
	ls := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if len(ls) > lines {
		ls = ls[len(ls)-lines:]
	}
	tail := strings.Join(ls, "\n")
	if len(tail) > 16000 {
		tail = tail[len(tail)-16000:]
	}
	if strings.TrimSpace(tail) == "" {
		tail = "(no output yet)"
	}
	return fmt.Sprintf("[job %d: %s]\n%s", j.ID, state, tail)
}

func toolJobOutput(args map[string]any) (string, error) {
	jobs.Lock()
	defer jobs.Unlock()
	id := intArg(args, "id", 0)
	if id == 0 {
		if len(jobs.m) == 0 {
			return "No background jobs.", nil
		}
		var ids []int
		for k := range jobs.m {
			ids = append(ids, k)
		}
		sort.Ints(ids)
		var b strings.Builder
		for _, k := range ids {
			j := jobs.m[k]
			st := "running"
			if !j.running() {
				st = fmt.Sprintf("exit %d", j.exit)
			}
			fmt.Fprintf(&b, "%d  %s  %s\n", j.ID, st, j.Command)
		}
		return b.String(), nil
	}
	j := jobs.m[id]
	if j == nil {
		return "", fmt.Errorf("no job %d", id)
	}
	return jobStatus(j, max(intArg(args, "lines", 80), 1)), nil
}

func toolJobStop(args map[string]any) (string, error) {
	jobs.Lock()
	j := jobs.m[intArg(args, "id", 0)]
	jobs.Unlock()
	if j == nil {
		return "", errors.New("no such job")
	}
	if j.running() {
		_ = syscall.Kill(-j.pid, syscall.SIGTERM)
		select {
		case <-j.done:
		case <-time.After(3 * time.Second):
			_ = syscall.Kill(-j.pid, syscall.SIGKILL)
			<-j.done
		}
	}
	return jobStatus(j, 20), nil
}

// StopJobs kills every background job (on shutdown).
func StopJobs() {
	jobs.Lock()
	defer jobs.Unlock()
	for _, j := range jobs.m {
		if j.running() {
			_ = syscall.Kill(-j.pid, syscall.SIGKILL)
		}
	}
}

// ---------- plan ----------

// PlanItem is one step of the agent's visible plan.
type PlanItem struct {
	Text   string `json:"text"`
	Status string `json:"status"`
}

func planKey(chatID int64) string { return fmt.Sprintf("plan:%d", chatID) }

// Plan returns a chat's current plan.
func (a *Agent) Plan(chatID int64) []PlanItem {
	var p []PlanItem
	if v, _ := a.st.GetKV(planKey(chatID)); v != "" {
		_ = json.Unmarshal([]byte(v), &p)
	}
	return p
}

func (a *Agent) toolUpdatePlan(r *Run, chatID int64, args map[string]any) (string, error) {
	raw, _ := json.Marshal(args["items"])
	var items []PlanItem
	if err := json.Unmarshal(raw, &items); err != nil || len(items) == 0 {
		return "", errors.New("items must be a non-empty list of {text, status}")
	}
	done := 0
	var b strings.Builder
	for i := range items {
		switch items[i].Status {
		case "done":
			done++
			b.WriteString("[x] ")
		case "in_progress":
			b.WriteString("[>] ")
		default:
			items[i].Status = "pending"
			b.WriteString("[ ] ")
		}
		b.WriteString(items[i].Text + "\n")
	}
	data, _ := json.Marshal(items)
	if err := a.st.SetKV(planKey(chatID), string(data)); err != nil {
		return "", err
	}
	if r != nil {
		r.emit("plan", items)
	}
	return fmt.Sprintf("Plan saved (%d/%d done):\n%s", done, len(items), b.String()), nil
}

// ---------- checkpoints / undo ----------

const maxSnapshot = 5 << 20

// snapshot saves a file's state before the first change in this turn.
func (a *Agent) snapshot(e *runEnv, path string) {
	full, err := e.conf.resolve(path)
	if err != nil || e.turn == 0 || a.st.HasSnapshot(e.chat.ID, e.turn, full) {
		return
	}
	sn := store.Snapshot{Path: full, Turn: e.turn}
	if info, err := os.Stat(full); err == nil {
		if info.Size() > maxSnapshot || !info.Mode().IsRegular() {
			return
		}
		data, err := os.ReadFile(full)
		if err != nil {
			return
		}
		sn.Existed, sn.Content = true, data
	}
	_ = a.st.AddSnapshot(e.chat.ID, sn)
}

func noteKey(chatID int64) string { return fmt.Sprintf("chatnote:%d", chatID) }

// Undo restores every file the agent changed with its file tools since the
// user message fromMsg (inclusive). Shell commands are not tracked.
func (a *Agent) Undo(chatID, fromMsg int64) ([]string, error) {
	if r := a.Get(chatID); r != nil && !r.Finished() {
		return nil, ErrBusy
	}
	snaps, err := a.st.SnapshotsFrom(chatID, fromMsg)
	if err != nil {
		return nil, err
	}
	if len(snaps) == 0 {
		return nil, errors.New("no file changes to undo from this message on")
	}
	var done []string
	var errs []string
	for _, sn := range snaps {
		if sn.Existed {
			_ = os.MkdirAll(filepath.Dir(sn.Path), 0o755)
			if err := os.WriteFile(sn.Path, sn.Content, 0o644); err != nil {
				errs = append(errs, err.Error())
				continue
			}
			done = append(done, sn.Path)
		} else {
			if err := os.Remove(sn.Path); err != nil && !os.IsNotExist(err) {
				errs = append(errs, err.Error())
				continue
			}
			done = append(done, sn.Path+" (deleted, it was new)")
		}
	}
	_ = a.st.DeleteSnapshotsFrom(chatID, fromMsg)
	prev, _ := a.st.GetKV(noteKey(chatID))
	note := prev + "[Undo] I reverted the file changes you made from one of my earlier messages on. These files are back to their earlier state: " + strings.Join(done, ", ") + ". Read them again before editing.\n"
	_ = a.st.SetKV(noteKey(chatID), note)
	if len(errs) > 0 {
		return done, errors.New(strings.Join(errs, "; "))
	}
	return done, nil
}

// UndoTurns lists user message ids whose turn changed files (id -> file count).
func (a *Agent) UndoTurns(chatID int64) map[int64]int {
	m, _ := a.st.SnapshotTurns(chatID)
	return m
}

// withNote prepends a pending note (from Undo) to the next user message.
func (a *Agent) withNote(chatID int64, text string) string {
	note, _ := a.st.GetKV(noteKey(chatID))
	if note == "" {
		return text
	}
	_ = a.st.SetKV(noteKey(chatID), "")
	return note + "\n" + text
}

// ---------- AGENTS.md ----------

// projectRules reads AGENTS.md (or CLAUDE.md) from the working directory.
func projectRules(workdir string) (name, text string) {
	if workdir == "" {
		return "", ""
	}
	for _, n := range []string{"AGENTS.md", "CLAUDE.md", ".sark.md"} {
		data, err := os.ReadFile(filepath.Join(workdir, n))
		if err != nil {
			continue
		}
		t := string(data)
		if len(t) > 12000 {
			t = t[:12000] + "\n…[truncated]"
		}
		return n, t
	}
	return "", ""
}
