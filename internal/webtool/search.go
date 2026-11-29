package webtool

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/net/html"
)

// SearchHit is one web search result.
type SearchHit struct {
	Title, URL, Snippet string
}

// Search queries DuckDuckGo's HTML endpoint (no API key needed).
func Search(ctx context.Context, query string, n int) ([]SearchHit, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, errors.New("query is required")
	}
	if n <= 0 || n > 20 {
		n = 8
	}
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	var lastErr error
	for _, endpoint := range []string{"https://html.duckduckgo.com/html/", "https://lite.duckduckgo.com/lite/"} {
		req, _ := http.NewRequestWithContext(ctx, "POST", endpoint, strings.NewReader(url.Values{"q": {query}, "kl": {"wt-wt"}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Safari/537.36")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		doc, err := html.Parse(resp.Body)
		resp.Body.Close()
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode != 200 {
			lastErr = fmt.Errorf("search returned HTTP %d", resp.StatusCode)
			continue
		}
		hits := parseDDG(doc, n)
		if len(hits) > 0 {
			return hits, nil
		}
		lastErr = errors.New("no results (the search engine may be limiting requests)")
	}
	return nil, lastErr
}

func attr(n *html.Node, k string) string {
	for _, a := range n.Attr {
		if a.Key == k {
			return a.Val
		}
	}
	return ""
}

func nodeText(n *html.Node) string {
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.TextNode {
			b.WriteString(n.Data)
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return strings.Join(strings.Fields(b.String()), " ")
}

// realURL unwraps DuckDuckGo's /l/?uddg= redirect links.
func realURL(href string) string {
	if strings.HasPrefix(href, "//") {
		href = "https:" + href
	}
	if u, err := url.Parse(href); err == nil && strings.HasSuffix(u.Host, "duckduckgo.com") && u.Path == "/l/" {
		if t := u.Query().Get("uddg"); t != "" {
			return t
		}
	}
	return href
}

func parseDDG(doc *html.Node, n int) []SearchHit {
	var hits []SearchHit
	var cur *SearchHit
	var walk func(*html.Node)
	walk = func(nd *html.Node) {
		if len(hits) >= n {
			return
		}
		if nd.Type == html.ElementNode {
			cls := attr(nd, "class")
			switch {
			case nd.Data == "a" && (strings.Contains(cls, "result__a") || strings.Contains(cls, "result-link")):
				u := realURL(attr(nd, "href"))
				if strings.Contains(u, "duckduckgo.com/y.js") { // ads
					return
				}
				hits = append(hits, SearchHit{Title: nodeText(nd), URL: u})
				cur = &hits[len(hits)-1]
				return
			case strings.Contains(cls, "result__snippet") || strings.Contains(cls, "result-snippet"):
				if cur != nil && cur.Snippet == "" {
					cur.Snippet = nodeText(nd)
				}
				return
			}
		}
		for c := nd.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	return hits
}
