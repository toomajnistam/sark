// Package gh connects a project directory to a GitHub repository: clone,
// sync, commit, push, and open pull requests. Git runs as a subprocess and
// the token is passed through the environment, never written to disk.
package gh

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// APIBase and WebBase can be overridden in tests.
var (
	APIBase = "https://api.github.com"
	WebBase = "https://github.com"
)

var slugRe = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

// NormalizeRepo accepts owner/name or a github.com URL and returns owner/name.
func NormalizeRepo(s string) (string, error) {
	s = strings.TrimSpace(s)
	s = strings.TrimSuffix(s, "/")
	s = strings.TrimSuffix(s, ".git")
	for _, p := range []string{"https://github.com/", "http://github.com/", "github.com/", "git@github.com:"} {
		s = strings.TrimPrefix(s, p)
	}
	if !slugRe.MatchString(s) {
		return "", errors.New("repository must look like owner/name")
	}
	return s, nil
}

// Repo is one project's connection.
type Repo struct {
	Slug   string // owner/name
	Dir    string // local checkout
	Base   string // base branch; "" = repository default
	Mode   string // pr | push
	Token  string
	ChatID int64
	Author string // commit author name
	Email  string // commit author email
}

// WorkBranch is the branch a chat works on in PR mode.
func (r *Repo) WorkBranch() string { return fmt.Sprintf("sark/chat-%d", r.ChatID) }

func (r *Repo) env() []string {
	auth := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + r.Token))
	home := os.Getenv("HOME")
	if home == "" {
		home = os.TempDir()
	}
	name, email := r.Author, r.Email
	if name == "" {
		name = "sark"
	}
	if email == "" {
		email = "sark@users.noreply.github.com"
	}
	return []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME=" + home,
		"LANG=C.UTF-8",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=" + name, "GIT_AUTHOR_EMAIL=" + email,
		"GIT_COMMITTER_NAME=" + name, "GIT_COMMITTER_EMAIL=" + email,
		"GIT_CONFIG_COUNT=3",
		"GIT_CONFIG_KEY_0=http." + WebBase + "/.extraheader",
		"GIT_CONFIG_VALUE_0=AUTHORIZATION: basic " + auth,
		"GIT_CONFIG_KEY_1=safe.directory", "GIT_CONFIG_VALUE_1=*",
		"GIT_CONFIG_KEY_2=init.defaultBranch", "GIT_CONFIG_VALUE_2=main",
	}
}

// git runs a git command in dir and returns combined output.
func (r *Repo) git(ctx context.Context, dir string, args ...string) (string, error) {
	if _, err := exec.LookPath("git"); err != nil {
		return "", errors.New("git is not installed on this server; run: apt-get install -y git (or update sark from the menu, which installs it)")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = r.env()
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	s := r.scrub(strings.TrimSpace(out.String()))
	if err != nil {
		if s == "" {
			s = err.Error()
		}
		return s, fmt.Errorf("git %s: %s", args[0], lastLines(s, 8))
	}
	return s, nil
}

func (r *Repo) scrub(s string) string {
	if r.Token != "" {
		s = strings.ReplaceAll(s, r.Token, "***")
	}
	return s
}

func lastLines(s string, n int) string {
	l := strings.Split(s, "\n")
	if len(l) > n {
		l = l[len(l)-n:]
	}
	return strings.Join(l, "\n")
}

func (r *Repo) remoteURL() string { return WebBase + "/" + r.Slug + ".git" }

func isRepo(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, ".git"))
	return err == nil
}

// ensureClone clones the repository into Dir when needed.
func (r *Repo) ensureClone(ctx context.Context) (bool, error) {
	if isRepo(r.Dir) {
		// make sure origin points at the configured repo
		if u, _ := r.git(ctx, r.Dir, "remote", "get-url", "origin"); u != r.remoteURL() {
			if _, err := r.git(ctx, r.Dir, "remote", "set-url", "origin", r.remoteURL()); err != nil {
				if _, err := r.git(ctx, r.Dir, "remote", "add", "origin", r.remoteURL()); err != nil {
					return false, err
				}
			}
		}
		return false, nil
	}
	if ents, err := os.ReadDir(r.Dir); err == nil && len(ents) > 0 {
		// existing files without git: initialise in place and attach origin
		if _, err := r.git(ctx, r.Dir, "init"); err != nil {
			return false, err
		}
		if _, err := r.git(ctx, r.Dir, "remote", "add", "origin", r.remoteURL()); err != nil {
			return false, err
		}
		_, _ = r.git(ctx, r.Dir, "fetch", "origin")
		base, _ := r.baseBranch(ctx)
		if r.hasRef(ctx, "refs/remotes/origin/"+base) {
			// keep local files; point HEAD at the remote branch so a diff shows the changes
			if _, err := r.git(ctx, r.Dir, "reset", "--mixed", "origin/"+base); err != nil {
				return false, err
			}
			_, _ = r.git(ctx, r.Dir, "checkout", "-B", base)
			_, _ = r.git(ctx, r.Dir, "branch", "--set-upstream-to=origin/"+base)
		} else {
			_, _ = r.git(ctx, r.Dir, "checkout", "-B", base)
		}
		return true, nil
	}
	if err := os.MkdirAll(filepath.Dir(r.Dir), 0o755); err != nil {
		return false, err
	}
	if _, err := r.git(ctx, filepath.Dir(r.Dir), "clone", r.remoteURL(), r.Dir); err != nil {
		return false, err
	}
	return true, nil
}

func (r *Repo) hasRef(ctx context.Context, ref string) bool {
	_, err := r.git(ctx, r.Dir, "rev-parse", "--verify", "--quiet", ref)
	return err == nil
}

// baseBranch returns the configured base or the remote's default branch.
func (r *Repo) baseBranch(ctx context.Context) (string, error) {
	if r.Base != "" {
		return r.Base, nil
	}
	if out, err := r.git(ctx, r.Dir, "symbolic-ref", "--short", "refs/remotes/origin/HEAD"); err == nil {
		return strings.TrimPrefix(out, "origin/"), nil
	}
	if out, err := r.git(ctx, r.Dir, "ls-remote", "--symref", "origin", "HEAD"); err == nil {
		for _, l := range strings.Split(out, "\n") {
			if strings.HasPrefix(l, "ref: refs/heads/") {
				f := strings.Fields(strings.TrimPrefix(l, "ref: refs/heads/"))
				if len(f) > 0 {
					return f[0], nil
				}
			}
		}
	}
	return "main", nil
}

func (r *Repo) current(ctx context.Context) string {
	out, _ := r.git(ctx, r.Dir, "rev-parse", "--abbrev-ref", "HEAD")
	return out
}

func (r *Repo) dirty(ctx context.Context) string {
	out, _ := r.git(ctx, r.Dir, "status", "--porcelain")
	return out
}

// Sync clones if needed, fetches, and puts the checkout on the right branch
// (the chat's work branch in PR mode, the base branch in push mode), bringing
// it up to date with the remote without discarding local changes.
func (r *Repo) Sync(ctx context.Context) (string, error) {
	var log []string
	cloned, err := r.ensureClone(ctx)
	if err != nil {
		return "", err
	}
	if cloned {
		log = append(log, "Cloned "+r.Slug+" into "+r.Dir)
	}
	if _, err := r.git(ctx, r.Dir, "fetch", "--prune", "origin"); err != nil {
		return "", err
	}
	base, _ := r.baseBranch(ctx)
	want := base
	if r.Mode != "push" {
		want = r.WorkBranch()
	}
	cur := r.current(ctx)
	if cur != want {
		if d := r.dirty(ctx); d != "" && strings.HasPrefix(cur, "sark/chat-") && r.Mode != "push" {
			return "", fmt.Errorf("the checkout is on %s (another chat) and has uncommitted changes:\n%s\nPublish or discard them first, or work in that chat", cur, lastLines(d, 20))
		}
		switch {
		case r.hasRef(ctx, "refs/heads/"+want):
			_, err = r.git(ctx, r.Dir, "checkout", want)
		case r.hasRef(ctx, "refs/remotes/origin/"+want):
			_, err = r.git(ctx, r.Dir, "checkout", "-b", want, "--track", "origin/"+want)
		case r.hasRef(ctx, "refs/remotes/origin/"+base):
			_, err = r.git(ctx, r.Dir, "checkout", "-b", want, "origin/"+base)
		default: // empty repository
			_, err = r.git(ctx, r.Dir, "checkout", "-B", want)
		}
		if err != nil {
			return "", err
		}
		log = append(log, "On branch "+want)
	}
	upstream := "origin/" + want
	if !r.hasRef(ctx, "refs/remotes/"+upstream) {
		upstream = "origin/" + base
	}
	if r.hasRef(ctx, "refs/remotes/"+upstream) && r.hasRef(ctx, "HEAD") {
		out, err := r.git(ctx, r.Dir, "rebase", "--autostash", upstream)
		if err != nil {
			_, _ = r.git(ctx, r.Dir, "rebase", "--abort")
			return "", fmt.Errorf("could not bring %s up to date with %s (conflict). Nothing was lost; resolve it manually with git or ask the user.\n%s", want, upstream, lastLines(out, 10))
		}
		if !strings.Contains(out, "is up to date") && out != "" {
			log = append(log, "Updated from "+upstream)
		}
	}
	st, _ := r.git(ctx, r.Dir, "status", "-sb")
	last, _ := r.git(ctx, r.Dir, "log", "-1", "--format=%h %s (%cr)")
	log = append(log, "", st)
	if last != "" {
		log = append(log, "Last commit: "+last)
	}
	return strings.TrimSpace(strings.Join(log, "\n")), nil
}

// ---------- secret guard ----------

var (
	secretNameRe = regexp.MustCompile(`(?i)(^|/)(\.env(\.[^/]*)?|id_rsa[^/]*|id_ed25519[^/]*|id_ecdsa[^/]*|[^/]*\.pem|[^/]*\.key|[^/]*\.p12|[^/]*\.pfx|credentials\.json|service-account[^/]*\.json|\.npmrc|\.pypirc|\.netrc)$`)
	secretOKRe   = regexp.MustCompile(`(?i)\.env\.(example|sample|template|dist)$`)
	secretBodyRe = regexp.MustCompile(`ghp_[A-Za-z0-9]{36}|github_pat_[A-Za-z0-9_]{60,}|gho_[A-Za-z0-9]{36}|sk-ant-[A-Za-z0-9_-]{20,}|sk-proj-[A-Za-z0-9_-]{20,}|sk-[A-Za-z0-9]{40,}|AKIA[0-9A-Z]{16}|AIza[0-9A-Za-z_-]{35}|xox[baprs]-[A-Za-z0-9-]{10,}|-----BEGIN [A-Z ]*PRIVATE KEY-----`)
)

// checkSecrets inspects the staged changes and reports likely secrets.
func (r *Repo) checkSecrets(ctx context.Context) ([]string, error) {
	var hits []string
	names, err := r.git(ctx, r.Dir, "diff", "--cached", "--name-only", "--diff-filter=ACMR")
	if err != nil {
		return nil, err
	}
	for _, n := range strings.Split(names, "\n") {
		if n != "" && secretNameRe.MatchString(n) && !secretOKRe.MatchString(n) {
			hits = append(hits, n+" (file name looks like a secret)")
		}
	}
	diff, err := r.git(ctx, r.Dir, "diff", "--cached", "-U0", "--no-color", "--diff-filter=ACMR")
	if err != nil {
		return nil, err
	}
	file := ""
	for _, l := range strings.Split(diff, "\n") {
		if strings.HasPrefix(l, "+++ b/") {
			file = strings.TrimPrefix(l, "+++ b/")
			continue
		}
		if strings.HasPrefix(l, "+") && !strings.HasPrefix(l, "+++") {
			if secretBodyRe.MatchString(l) {
				hits = append(hits, file+" (contains something that looks like a key or token)")
			}
		}
	}
	return dedupe(hits), nil
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// ---------- publish ----------

// PublishResult describes what Publish did.
type PublishResult struct {
	Branch  string
	Commit  string
	PRURL   string
	Message string
}

// Publish commits every change in the checkout and pushes it: to the chat's
// work branch with a pull request (PR mode) or straight to the base branch
// (push mode). It never force-pushes.
func (r *Repo) Publish(ctx context.Context, message, title, body string) (*PublishResult, error) {
	if !isRepo(r.Dir) {
		return nil, errors.New("the repository is not cloned yet; run github_sync first")
	}
	message = strings.TrimSpace(message)
	if message == "" {
		return nil, errors.New("a commit message is required")
	}
	base, _ := r.baseBranch(ctx)
	branch := base
	if r.Mode != "push" {
		branch = r.WorkBranch()
	}
	cur := r.current(ctx)
	if cur != branch {
		if r.Mode == "push" {
			return nil, fmt.Errorf("the checkout is on %s, not %s; run github_sync first", cur, base)
		}
		// carry the working-tree changes onto this chat's branch
		args := []string{"checkout", "-b", branch}
		if r.hasRef(ctx, "refs/heads/"+branch) {
			args = []string{"checkout", branch}
		}
		if _, err := r.git(ctx, r.Dir, args...); err != nil {
			return nil, fmt.Errorf("could not switch to %s: %w", branch, err)
		}
	}
	if _, err := r.git(ctx, r.Dir, "add", "-A"); err != nil {
		return nil, err
	}
	hits, err := r.checkSecrets(ctx)
	if err != nil {
		return nil, err
	}
	if len(hits) > 0 {
		_, _ = r.git(ctx, r.Dir, "reset", "-q")
		return nil, fmt.Errorf("publish blocked: these changes look like secrets and were not committed:\n- %s\nAdd them to .gitignore (or remove the secret) and publish again. If one is a false alarm, tell the user so they can commit it manually", strings.Join(hits, "\n- "))
	}
	res := &PublishResult{Branch: branch}
	if staged, _ := r.git(ctx, r.Dir, "diff", "--cached", "--name-only"); staged != "" {
		if _, err := r.git(ctx, r.Dir, "commit", "-q", "-m", message); err != nil {
			return nil, err
		}
	}
	res.Commit, _ = r.git(ctx, r.Dir, "log", "-1", "--format=%h %s")
	if !r.hasRef(ctx, "HEAD") {
		return nil, errors.New("nothing to publish: there are no changes and no commits")
	}
	if r.hasRef(ctx, "refs/remotes/origin/"+branch) {
		if ahead, _ := r.git(ctx, r.Dir, "rev-list", "--count", "origin/"+branch+"..HEAD"); ahead == "0" {
			res.Message = "Nothing new to push; " + branch + " is already on GitHub."
			if r.Mode != "push" {
				res.PRURL, _ = r.ensurePR(ctx, branch, base, title, body, message)
			}
			return res, nil
		}
	}
	if out, err := r.git(ctx, r.Dir, "push", "-u", "origin", "HEAD:refs/heads/"+branch); err != nil {
		if strings.Contains(out, "rejected") || strings.Contains(out, "fetch first") || strings.Contains(out, "non-fast-forward") {
			return nil, fmt.Errorf("GitHub rejected the push because %s has new commits. Run github_sync (it rebases your commit on top), then publish again", branch)
		}
		if strings.Contains(out, "403") || strings.Contains(out, "denied") {
			return nil, errors.New("GitHub refused the push (403). The token needs Contents: Read and write on this repository, or the branch is protected")
		}
		return nil, err
	}
	if r.Mode == "push" {
		res.Message = fmt.Sprintf("Pushed %s to %s.", res.Commit, branch)
		return res, nil
	}
	url, err := r.ensurePR(ctx, branch, base, title, body, message)
	if err != nil {
		res.Message = fmt.Sprintf("Pushed %s to branch %s, but the pull request could not be opened: %v", res.Commit, branch, err)
		return res, nil
	}
	res.PRURL = url
	res.Message = fmt.Sprintf("Pushed %s to %s. Pull request: %s", res.Commit, branch, url)
	return res, nil
}

// ---------- REST API ----------

func (r *Repo) api(ctx context.Context, method, path string, in, out any) (int, error) {
	return Call(ctx, r.Token, method, path, in, out)
}

// Call makes a GitHub REST call with the token.
func Call(ctx context.Context, token, method, path string, in, out any) (int, error) {
	var rd io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, APIBase+path, rd)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	c := &http.Client{Timeout: 30 * time.Second}
	resp, err := c.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode >= 300 {
		var e struct {
			Message string `json:"message"`
			Errors  []struct {
				Message string `json:"message"`
			} `json:"errors"`
		}
		_ = json.Unmarshal(b, &e)
		msg := e.Message
		for _, x := range e.Errors {
			if x.Message != "" {
				msg += ": " + x.Message
			}
		}
		if msg == "" {
			msg = resp.Status
		}
		return resp.StatusCode, fmt.Errorf("GitHub %d: %s", resp.StatusCode, msg)
	}
	if out != nil && len(b) > 0 {
		if err := json.Unmarshal(b, out); err != nil {
			return resp.StatusCode, err
		}
	}
	return resp.StatusCode, nil
}

func (r *Repo) ensurePR(ctx context.Context, branch, base, title, body, message string) (string, error) {
	owner := strings.SplitN(r.Slug, "/", 2)[0]
	var open []struct {
		HTMLURL string `json:"html_url"`
	}
	if _, err := r.api(ctx, "GET", fmt.Sprintf("/repos/%s/pulls?state=open&head=%s:%s", r.Slug, owner, branch), nil, &open); err != nil {
		return "", err
	}
	if len(open) > 0 {
		return open[0].HTMLURL, nil
	}
	if strings.TrimSpace(title) == "" {
		title = strings.SplitN(message, "\n", 2)[0]
	}
	if strings.TrimSpace(body) == "" {
		body = "Opened by sark."
	}
	var pr struct {
		HTMLURL string `json:"html_url"`
	}
	if _, err := r.api(ctx, "POST", "/repos/"+r.Slug+"/pulls", map[string]any{"title": title, "head": branch, "base": base, "body": body}, &pr); err != nil {
		return "", err
	}
	return pr.HTMLURL, nil
}

// TokenInfo checks a token and returns the account login.
func TokenInfo(ctx context.Context, token string) (string, error) {
	var u struct {
		Login string `json:"login"`
	}
	if _, err := Call(ctx, token, "GET", "/user", nil, &u); err != nil {
		return "", err
	}
	return u.Login, nil
}

// RepoInfo checks that a token can see a repository.
type RepoInfo struct {
	FullName      string `json:"full_name"`
	DefaultBranch string `json:"default_branch"`
	Private       bool   `json:"private"`
	Permissions   struct {
		Push bool `json:"push"`
	} `json:"permissions"`
}

// GetRepo fetches repository details.
func GetRepo(ctx context.Context, token, slug string) (*RepoInfo, error) {
	var ri RepoInfo
	if code, err := Call(ctx, token, "GET", "/repos/"+slug, nil, &ri); err != nil {
		if code == 404 {
			return nil, fmt.Errorf("repository %s not found, or the token has no access to it", slug)
		}
		return nil, err
	}
	return &ri, nil
}
