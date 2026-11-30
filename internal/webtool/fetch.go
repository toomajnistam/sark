// Package webtool gives the agent read access to the web: a plain HTTP fetch
// with HTML-to-text conversion, and an optional headless Chromium renderer.
package webtool

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/html/charset"
)

// UserAgent is sent with every request.
const UserAgent = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Safari/537.36 sark"

const maxBody = 8 << 20

// FetchResult is the outcome of Fetch.
type FetchResult struct {
	URL         string
	Status      int
	ContentType string
	Title       string
	Text        string
}

// Fetch downloads a URL. HTML is turned into readable text with links;
// text/JSON is returned as is; binary content is refused.
func Fetch(ctx context.Context, rawURL string, raw bool) (*FetchResult, error) {
	return fetch(ctx, &http.Client{}, rawURL, raw)
}

// FetchPublic is Fetch for untrusted callers: it refuses to connect to
// loopback, private, link-local or otherwise non-public addresses, also after
// redirects and DNS tricks, and does not use a proxy.
func FetchPublic(ctx context.Context, rawURL string, raw bool) (*FetchResult, error) {
	d := &net.Dialer{Timeout: 20 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return err
		}
		ip := net.ParseIP(host)
		if ip == nil || !IsPublicIP(ip) {
			return errors.New("address not allowed")
		}
		return nil
	}}
	c := &http.Client{Transport: &http.Transport{DialContext: d.DialContext, TLSHandshakeTimeout: 15 * time.Second}}
	return fetch(ctx, c, rawURL, raw)
}

// IsPublicIP reports whether ip is a globally routable unicast address.
func IsPublicIP(ip net.IP) bool {
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() || ip.IsInterfaceLocalMulticast() {
		return false
	}
	if v4 := ip.To4(); v4 != nil {
		if v4[0] == 0 || v4[0] >= 240 || (v4[0] == 100 && v4[1]&0xc0 == 64) || (v4[0] == 198 && (v4[1] == 18 || v4[1] == 19)) || (v4[0] == 192 && v4[1] == 0 && v4[2] == 0) {
			return false
		}
	}
	return true
}

func fetch(ctx context.Context, client *http.Client, rawURL string, raw bool) (*FetchResult, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("url must start with http:// or https://")
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", u.String(), nil)
	req.Header.Set("User-Agent", UserAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/json,text/plain;q=0.9,*/*;q=0.5")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9,fa;q=0.8")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	ct := resp.Header.Get("Content-Type")
	mt, _, _ := mime.ParseMediaType(ct)
	res := &FetchResult{URL: resp.Request.URL.String(), Status: resp.StatusCode, ContentType: mt}
	body := io.LimitReader(resp.Body, maxBody)
	isHTML := mt == "text/html" || mt == "application/xhtml+xml"
	if !isHTML && !strings.HasPrefix(mt, "text/") && !strings.Contains(mt, "json") && !strings.Contains(mt, "xml") && !strings.Contains(mt, "javascript") && mt != "" {
		return nil, fmt.Errorf("content type %s is not text (status %d)", mt, resp.StatusCode)
	}
	r, err := charset.NewReader(body, ct)
	if err != nil {
		r = body
	}
	b, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	if !utf8.Valid(b) {
		b = []byte(strings.ToValidUTF8(string(b), "�"))
	}
	if isHTML && !raw {
		res.Title, res.Text = HTMLToText(string(b), res.URL)
	} else {
		res.Text = string(b)
	}
	return res, nil
}

var skipTags = map[string]bool{"script": true, "style": true, "noscript": true, "svg": true, "template": true, "iframe": true, "title": true, "canvas": true}
var blockTags = map[string]bool{"p": true, "div": true, "section": true, "article": true, "header": true, "footer": true, "nav": true, "main": true, "aside": true,
	"ul": true, "ol": true, "table": true, "tr": true, "form": true, "blockquote": true, "figure": true, "figcaption": true, "dl": true, "dt": true, "dd": true, "br": true, "hr": true}

// HTMLToText converts an HTML document to compact Markdown-like text.
func HTMLToText(src, base string) (title, text string) {
	doc, err := html.Parse(strings.NewReader(src))
	if err != nil {
		return "", src
	}
	bu, _ := url.Parse(base)
	var b strings.Builder
	nl := func(n int) {
		s := b.String()
		have := len(s) - len(strings.TrimRight(s, "\n"))
		for ; have < n && b.Len() > 0; have++ {
			b.WriteByte('\n')
		}
	}
	var walk func(n *html.Node, pre bool)
	walk = func(n *html.Node, pre bool) {
		switch n.Type {
		case html.TextNode:
			t := n.Data
			if !pre {
				t = strings.Join(strings.Fields(t), " ")
				if t == "" {
					if strings.TrimSpace(n.Data) == "" && len(n.Data) > 0 && b.Len() > 0 && !strings.HasSuffix(b.String(), " ") && !strings.HasSuffix(b.String(), "\n") {
						b.WriteByte(' ')
					}
					return
				}
				if (unicodeSpaceStart(n.Data)) && b.Len() > 0 && !strings.HasSuffix(b.String(), " ") && !strings.HasSuffix(b.String(), "\n") {
					b.WriteByte(' ')
				}
				b.WriteString(t)
				if unicodeSpaceEnd(n.Data) {
					b.WriteByte(' ')
				}
				return
			}
			b.WriteString(t)
			return
		case html.ElementNode:
			tag := n.Data
			if tag == "title" && title == "" && n.FirstChild != nil {
				title = strings.TrimSpace(n.FirstChild.Data)
			}
			if skipTags[tag] {
				return
			}
			attr := func(k string) string {
				for _, a := range n.Attr {
					if a.Key == k {
						return a.Val
					}
				}
				return ""
			}
			hidden := false
			for _, a := range n.Attr {
				if a.Key == "hidden" {
					hidden = true
				}
			}
			if hidden || strings.Contains(strings.ReplaceAll(attr("style"), " ", ""), "display:none") || attr("aria-hidden") == "true" {
				return
			}
			switch {
			case len(tag) == 2 && tag[0] == 'h' && tag[1] >= '1' && tag[1] <= '6':
				nl(2)
				b.WriteString(strings.Repeat("#", int(tag[1]-'0')) + " ")
				children(n, pre, walk)
				nl(2)
				return
			case tag == "li":
				nl(1)
				b.WriteString("- ")
				children(n, pre, walk)
				nl(1)
				return
			case tag == "pre":
				nl(2)
				b.WriteString("```\n")
				children(n, true, walk)
				nl(1)
				b.WriteString("```")
				nl(2)
				return
			case tag == "code" && !pre:
				b.WriteString("`")
				children(n, pre, walk)
				b.WriteString("`")
				return
			case tag == "a":
				href := attr("href")
				start := b.Len()
				children(n, pre, walk)
				label := strings.TrimSpace(b.String()[start:])
				if href != "" && !strings.HasPrefix(href, "javascript:") && !strings.HasPrefix(href, "#") && label != "" {
					if bu != nil {
						if ru, err := bu.Parse(href); err == nil {
							href = ru.String()
						}
					}
					b.WriteString(" (" + href + ")")
				}
				return
			case tag == "img":
				if alt := strings.TrimSpace(attr("alt")); alt != "" {
					b.WriteString("[image: " + alt + "]")
				}
				return
			case tag == "td" || tag == "th":
				b.WriteString(" | ")
				children(n, pre, walk)
				return
			case tag == "input" || tag == "button" || tag == "select" || tag == "textarea":
				if tag == "button" {
					b.WriteString("[")
					children(n, pre, walk)
					b.WriteString("]")
				}
				return
			}
			if blockTags[tag] {
				nl(1)
				children(n, pre, walk)
				nl(1)
				return
			}
		}
		children(n, pre, walk)
	}
	walk(doc, false)
	// tidy: trim lines, collapse blank runs
	var out []string
	blank := 0
	for _, l := range strings.Split(b.String(), "\n") {
		l = strings.TrimRight(l, " \t")
		if strings.TrimSpace(l) == "" {
			blank++
			if blank > 1 {
				continue
			}
			l = ""
		} else {
			blank = 0
		}
		out = append(out, l)
	}
	return title, strings.TrimSpace(strings.Join(out, "\n"))
}

func children(n *html.Node, pre bool, walk func(*html.Node, bool)) {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		walk(c, pre)
	}
}

func unicodeSpaceStart(s string) bool { return s != "" && strings.TrimLeft(s, " \t\n\r") != s }
func unicodeSpaceEnd(s string) bool   { return s != "" && strings.TrimRight(s, " \t\n\r") != s }

// Page cuts text into a window starting at offset (in characters).
func Page(text string, offset, max int) (string, string) {
	r := []rune(text)
	if offset < 0 {
		offset = 0
	}
	if offset > len(r) {
		offset = len(r)
	}
	end := min(len(r), offset+max)
	note := ""
	if end < len(r) {
		note = fmt.Sprintf("\n\n… (%d more characters; call again with offset=%d)", len(r)-end, end)
	}
	return string(r[offset:end]), note
}
