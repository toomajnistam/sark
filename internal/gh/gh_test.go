package gh

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func run(t *testing.T, dir string, args ...string) string {
	t.Helper()
	c := exec.Command("git", args...)
	c.Dir = dir
	c.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// fake GitHub: smart-HTTP git via git-http-backend + a tiny pulls API.
func fakeGitHub(t *testing.T, root string) (*httptest.Server, *[]map[string]any) {
	backend, err := exec.Command("git", "--exec-path").Output()
	if err != nil {
		t.Skip("git not available")
	}
	hb := filepath.Join(strings.TrimSpace(string(backend)), "git-http-backend")
	prs := &[]map[string]any{}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer TOKEN123" {
			w.WriteHeader(401)
			return
		}
		switch {
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/pulls"):
			var out []map[string]any
			for _, p := range *prs {
				if "me:"+p["head"].(string) == r.URL.Query().Get("head") {
					out = append(out, p)
				}
			}
			json.NewEncoder(w).Encode(out)
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/pulls"):
			var in map[string]any
			json.NewDecoder(r.Body).Decode(&in)
			in["html_url"] = "https://github.com/me/app/pull/1"
			*prs = append(*prs, in)
			json.NewEncoder(w).Encode(in)
		}
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Authorization"), "basic ") && !strings.Contains(r.Header.Get("Authorization"), "Basic ") {
			w.Header().Set("WWW-Authenticate", `Basic realm="x"`)
			w.WriteHeader(401)
			return
		}
		h := &cgi.Handler{Path: hb, Env: []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1", "REMOTE_USER=x"}}
		h.ServeHTTP(w, r)
	})
	return httptest.NewServer(mux), prs
}

func TestSyncPublish(t *testing.T) {
	root := t.TempDir()
	bare := filepath.Join(root, "me", "app.git")
	os.MkdirAll(bare, 0o755)
	run(t, bare, "init", "--bare", "-b", "main")
	run(t, bare, "config", "http.receivepack", "true")
	seed := t.TempDir()
	run(t, seed, "init", "-b", "main")
	os.WriteFile(filepath.Join(seed, "README.md"), []byte("hi\n"), 0o644)
	run(t, seed, "add", ".")
	run(t, seed, "commit", "-m", "init")
	run(t, seed, "push", bare, "main")

	srv, prs := fakeGitHub(t, root)
	defer srv.Close()
	WebBase, APIBase = srv.URL, srv.URL+"/api"
	ctx := context.Background()
	work := filepath.Join(t.TempDir(), "app")

	// PR mode
	r := &Repo{Slug: "me/app", Dir: work, Mode: "pr", Token: "TOKEN123", ChatID: 7}
	out, err := r.Sync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "sark/chat-7") {
		t.Fatalf("sync output: %s", out)
	}
	os.WriteFile(filepath.Join(work, "a.txt"), []byte("A\n"), 0o644)
	os.WriteFile(filepath.Join(work, ".env"), []byte("X=1\n"), 0o644)
	if _, err := r.Publish(ctx, "add a", "", ""); err == nil || !strings.Contains(err.Error(), ".env") {
		t.Fatalf("expected secret block, got %v", err)
	}
	os.WriteFile(filepath.Join(work, ".gitignore"), []byte(".env\n"), 0o644)
	res, err := r.Publish(ctx, "add a", "Add A", "body")
	if err != nil {
		t.Fatal(err)
	}
	if res.PRURL == "" || len(*prs) != 1 || (*prs)[0]["base"] != "main" {
		t.Fatalf("pr: %+v %v", res, *prs)
	}
	if b := run(t, bare, "log", "--format=%s", "sark/chat-7"); !strings.HasPrefix(b, "add a") {
		t.Fatalf("branch log: %s", b)
	}
	if m := run(t, bare, "log", "--format=%s", "main"); m != "init" {
		t.Fatalf("main changed: %s", m)
	}
	// second publish reuses PR
	os.WriteFile(filepath.Join(work, "b.txt"), []byte("B\n"), 0o644)
	if _, err := r.Publish(ctx, "add b", "", ""); err != nil || len(*prs) != 1 {
		t.Fatalf("second publish: %v prs=%d", err, len(*prs))
	}
	// token must not be on disk
	cfg, _ := os.ReadFile(filepath.Join(work, ".git", "config"))
	if strings.Contains(string(cfg), "TOKEN123") {
		t.Fatal("token written to .git/config")
	}

	// push mode on the same checkout (main has no .gitignore yet)
	os.Remove(filepath.Join(work, ".env"))
	p := &Repo{Slug: "me/app", Dir: work, Mode: "push", Token: "TOKEN123", ChatID: 7}
	if _, err := p.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	// someone else pushes to main meanwhile
	other := t.TempDir()
	run(t, other, "clone", bare, ".")
	os.WriteFile(filepath.Join(other, "c.txt"), []byte("C\n"), 0o644)
	run(t, other, "add", ".")
	run(t, other, "commit", "-m", "other")
	run(t, other, "push", "origin", "main")

	os.WriteFile(filepath.Join(work, "d.txt"), []byte("D\n"), 0o644)
	if _, err := p.Publish(ctx, "add d", "", ""); err == nil || !strings.Contains(err.Error(), "github_sync") {
		t.Fatalf("expected rejection, got %v", err)
	}
	if _, err := p.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if res, err := p.Publish(ctx, "add d", "", ""); err != nil || !strings.Contains(res.Message, "Pushed") {
		t.Fatalf("push: %v %+v", err, res)
	}
	if m := run(t, bare, "log", "--format=%s", "main"); !strings.HasPrefix(m, "add d\nother") {
		t.Fatalf("main log: %s", m)
	}
}

func TestNormalizeRepo(t *testing.T) {
	for in, want := range map[string]string{"a/b": "a/b", "https://github.com/a/b.git": "a/b", "git@github.com:a/b": "a/b"} {
		if got, err := NormalizeRepo(in); err != nil || got != want {
			t.Fatalf("%s -> %s %v", in, got, err)
		}
	}
	if _, err := NormalizeRepo("nope"); err == nil {
		t.Fatal("expected error")
	}
}
