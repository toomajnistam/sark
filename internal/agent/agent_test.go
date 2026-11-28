package agent

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/toomajnistam/sark/internal/llm"
	"github.com/toomajnistam/sark/internal/store"
)

func TestIsSafeCommand(t *testing.T) {
	safe := []string{"ls -la", "git status", "cat a.go | grep foo", "find . -name '*.go'", "git log --oneline && git diff", "ls 2>/dev/null", "go vet ./..."}
	unsafe := []string{"rm -rf /", "echo hi > f", "find . -delete", "git push", "ls; rm x", "cat $(whoami)", "sudo ls", "FOO=1 ls", "ls & rm x", "git branch -D main", "sed -i s/a/b/ f", "awk 'BEGIN{system(\"id\")}'", "curl http://x"}
	for _, c := range safe {
		if !IsSafeCommand(c) {
			t.Errorf("expected safe: %q", c)
		}
	}
	for _, c := range unsafe {
		if IsSafeCommand(c) {
			t.Errorf("expected unsafe: %q", c)
		}
	}
}

func TestConfine(t *testing.T) {
	root := t.TempDir()
	allowed := filepath.Join(root, "ws")
	outside := filepath.Join(root, "secret")
	os.MkdirAll(allowed, 0o755)
	os.MkdirAll(outside, 0o755)
	os.Symlink(outside, filepath.Join(allowed, "link"))
	c := newConfine([]string{allowed}, "")
	if _, err := c.resolve("a/b.txt"); err != nil {
		t.Errorf("relative inside: %v", err)
	}
	for _, p := range []string{"../secret/x", outside, "link/x", "/etc/passwd", allowed + "2/x"} {
		if _, err := c.resolve(p); err == nil {
			t.Errorf("expected escape to be blocked: %q", p)
		}
	}
	if _, err := newConfine(nil, "").resolve("/tmp"); err == nil {
		t.Error("no allowed dirs must deny")
	}
}

func TestSanitize(t *testing.T) {
	in := []llm.Message{
		{Role: "tool", ToolCallID: "orphan"},
		{Role: "user", Content: "hi"},
		{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "a", Name: "shell"}, {ID: "b", Name: "shell"}}},
		{Role: "tool", ToolCallID: "a", Content: "ok"},
		{Role: "user", Content: "next"},
	}
	out := sanitize(in)
	if len(out) != 5 || out[0].Role != "user" || out[3].ToolCallID != "b" || !out[3].IsError || out[4].Content != "next" {
		t.Fatalf("unexpected: %+v", out)
	}
}

func TestLookupPrice(t *testing.T) {
	p := store.DefaultPricing()
	if v, ok := LookupPrice(p, "anthropic/claude-sonnet-4-5"); !ok || v.Input != 3 {
		t.Errorf("sonnet: %v %v", v, ok)
	}
	if v, ok := LookupPrice(p, "gpt-4o-mini-2024"); !ok || v.Input != 0.15 {
		t.Errorf("4o-mini longest prefix: %v", v)
	}
	if _, ok := LookupPrice(p, "llama3:8b"); ok {
		t.Error("unexpected price for llama")
	}
}
