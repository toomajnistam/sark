package webtool

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

const page = `<html><head><title>Hello Page</title><style>.x{}</style><script>var a=1</script></head>
<body><nav><a href="/docs">Docs</a></nav><h1>Main title</h1><p>Some <b>bold</b> text and <a href="https://x.dev/y">a link</a>.</p>
<ul><li>one</li><li>two</li></ul><pre>code  line
second</pre><p hidden>secret</p><p>سلام دنیا</p>
<div id="app"></div><script>document.getElementById('app').textContent='rendered by js'</script></body></html>`

func TestHTMLToText(t *testing.T) {
	title, text := HTMLToText(page, "https://site.test/a/b")
	if title != "Hello Page" {
		t.Fatalf("title %q", title)
	}
	for _, want := range []string{"# Main title", "Some bold text and a link (https://x.dev/y).", "- one\n- two", "```\ncode  line\nsecond", "Docs (https://site.test/docs)", "سلام دنیا"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in:\n%s", want, text)
		}
	}
	if strings.Contains(text, "var a") || strings.Contains(text, "secret") {
		t.Fatalf("script/hidden leaked:\n%s", text)
	}
}

func TestFetchAndRender(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/bin" {
			w.Header().Set("Content-Type", "image/png")
			w.Write([]byte{0x89, 'P', 'N', 'G'})
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write([]byte(page))
	}))
	defer srv.Close()
	res, err := Fetch(context.Background(), srv.URL, false)
	if err != nil || res.Title != "Hello Page" || strings.Contains(res.Text, "rendered by js") {
		t.Fatalf("fetch: %v %+v", err, res)
	}
	if _, err := Fetch(context.Background(), srv.URL+"/bin", false); err == nil {
		t.Fatal("binary should be refused")
	}
	if _, err := Fetch(context.Background(), "file:///etc/passwd", false); err == nil {
		t.Fatal("file:// should be refused")
	}
	if os.Getenv("SARK_TEST_CHROME") == "" {
		t.Skip("set SARK_TEST_CHROME=1 with chrome-headless-shell on PATH")
	}
	r2, err := Render(context.Background(), srv.URL, 1000)
	if err != nil || !strings.Contains(r2.Text, "rendered by js") {
		t.Fatalf("render: %v %+v", err, r2)
	}
}

func TestPage(t *testing.T) {
	body, more := Page("abcdef", 2, 3)
	if body != "cde" || !strings.Contains(more, "offset=5") {
		t.Fatalf("%q %q", body, more)
	}
}
