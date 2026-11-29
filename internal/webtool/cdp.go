package webtool

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"golang.org/x/net/websocket"
)

// Action is one step of an interactive browser session.
type Action struct {
	Type     string `json:"type"` // click | type | press | wait | eval | navigate | scroll
	Selector string `json:"selector,omitempty"`
	Text     string `json:"text,omitempty"` // text to type, or visible text to click
	Key      string `json:"key,omitempty"`
	JS       string `json:"js,omitempty"`
	URL      string `json:"url,omitempty"`
	MS       int    `json:"ms,omitempty"`
	Y        int    `json:"y,omitempty"`
}

// SessionResult is what an interactive session saw.
type SessionResult struct {
	URL     string
	Title   string
	Log     []string // one line per action
	Console []string // console errors/warnings and uncaught exceptions
	Text    string   // visible text of the final page
	JPEG    []byte   // final screenshot, when asked
}

type cdp struct {
	ws     *websocket.Conn
	mu     sync.Mutex
	next   int
	wait   map[int]chan cdpMsg
	events chan cdpMsg
}

type cdpMsg struct {
	ID     int             `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func (c *cdp) loop() {
	for {
		var raw []byte
		if err := websocket.Message.Receive(c.ws, &raw); err != nil {
			c.mu.Lock()
			for id, ch := range c.wait {
				close(ch)
				delete(c.wait, id)
			}
			c.mu.Unlock()
			close(c.events)
			return
		}
		var m cdpMsg
		if json.Unmarshal(raw, &m) != nil {
			continue
		}
		if m.ID != 0 {
			c.mu.Lock()
			ch := c.wait[m.ID]
			delete(c.wait, m.ID)
			c.mu.Unlock()
			if ch != nil {
				ch <- m
			}
			continue
		}
		select {
		case c.events <- m:
		default: // drop when nobody listens
		}
	}
}

func (c *cdp) call(ctx context.Context, method string, params any, out any) error {
	c.mu.Lock()
	c.next++
	id := c.next
	ch := make(chan cdpMsg, 1)
	c.wait[id] = ch
	c.mu.Unlock()
	if params == nil {
		params = map[string]any{}
	}
	b, _ := json.Marshal(map[string]any{"id": id, "method": method, "params": params})
	if err := websocket.Message.Send(c.ws, string(b)); err != nil {
		return err
	}
	select {
	case m, ok := <-ch:
		if !ok {
			return errors.New("browser closed")
		}
		if m.Error != nil {
			return fmt.Errorf("%s: %s", method, m.Error.Message)
		}
		if out != nil {
			return json.Unmarshal(m.Result, out)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *cdp) eval(ctx context.Context, js string) (any, error) {
	var r struct {
		Result struct {
			Value any `json:"value"`
		} `json:"result"`
		Exception *struct {
			Text      string `json:"text"`
			Exception struct {
				Description string `json:"description"`
			} `json:"exception"`
		} `json:"exceptionDetails"`
	}
	if err := c.call(ctx, "Runtime.evaluate", map[string]any{"expression": js, "returnByValue": true, "awaitPromise": true}, &r); err != nil {
		return nil, err
	}
	if r.Exception != nil {
		d := r.Exception.Exception.Description
		if d == "" {
			d = r.Exception.Text
		}
		return nil, errors.New(d)
	}
	return r.Result.Value, nil
}

// Session opens url in headless Chromium, runs the actions in order and
// reports what happened, the console errors and the final page.
func Session(ctx context.Context, rawURL, device string, actions []Action, shot bool) (*SessionResult, error) {
	bin := Find()
	if bin == "" {
		return nil, errors.New("Chromium is not installed; enable it in Settings > General > Web access")
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "file") {
		return nil, errors.New("url must start with http://, https:// or file://")
	}
	if len(actions) > 40 {
		return nil, errors.New("at most 40 actions per call")
	}
	w, h, mobile, ua := 1366, 900, false, UserAgent
	switch device {
	case "phone", "mobile":
		w, h, mobile = 390, 844, true
		ua = "Mozilla/5.0 (iPhone; CPU iPhone OS 17_5 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.5 Mobile/15E148 Safari/604.1"
	case "tablet":
		w, h = 820, 1180
	}
	prof, err := os.MkdirTemp("", "sark-cdp-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(prof)
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	cmd := exec.Command(bin, "--headless", "--no-sandbox", "--disable-gpu", "--disable-dev-shm-usage", "--hide-scrollbars",
		"--no-first-run", "--no-default-browser-check", "--mute-audio", "--user-data-dir="+prof,
		"--remote-debugging-port=0", "--remote-allow-origins=*", fmt.Sprintf("--window-size=%d,%d", w, h), "--lang=en-US", "about:blank")
	cmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=" + prof, "LANG=C.UTF-8"}
	if v := os.Getenv("LD_LIBRARY_PATH"); v != "" {
		cmd.Env = append(cmd.Env, "LD_LIBRARY_PATH="+v)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	defer func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
	}()
	// DevToolsActivePort: first line is the port.
	var port string
	for i := 0; i < 100 && port == ""; i++ {
		if f, err := os.Open(filepath.Join(prof, "DevToolsActivePort")); err == nil {
			sc := bufio.NewScanner(f)
			if sc.Scan() {
				port = strings.TrimSpace(sc.Text())
			}
			f.Close()
		}
		if port == "" {
			time.Sleep(100 * time.Millisecond)
		}
	}
	if port == "" {
		return nil, errors.New("chromium did not start (no DevTools port)")
	}
	var targets []struct {
		Type string `json:"type"`
		WS   string `json:"webSocketDebuggerUrl"`
	}
	resp, err := http.Get("http://127.0.0.1:" + port + "/json/list")
	if err != nil {
		return nil, err
	}
	err = json.NewDecoder(resp.Body).Decode(&targets)
	resp.Body.Close()
	if err != nil {
		return nil, err
	}
	wsURL := ""
	for _, t := range targets {
		if t.Type == "page" {
			wsURL = t.WS
			break
		}
	}
	if wsURL == "" {
		return nil, errors.New("no browser page to control")
	}
	cfg, err := websocket.NewConfig(wsURL, "http://127.0.0.1/")
	if err != nil {
		return nil, err
	}
	ws, err := websocket.DialConfig(cfg)
	if err != nil {
		return nil, err
	}
	ws.MaxPayloadBytes = 64 << 20
	defer ws.Close()
	c := &cdp{ws: ws, wait: map[int]chan cdpMsg{}, events: make(chan cdpMsg, 256)}
	go c.loop()

	res := &SessionResult{}
	var cmu sync.Mutex
	loaded := make(chan struct{}, 8)
	go func() {
		for ev := range c.events {
			switch ev.Method {
			case "Page.loadEventFired":
				select {
				case loaded <- struct{}{}:
				default:
				}
			case "Runtime.consoleAPICalled":
				var p struct {
					Type string `json:"type"`
					Args []struct {
						Value       any    `json:"value"`
						Description string `json:"description"`
					} `json:"args"`
				}
				if json.Unmarshal(ev.Params, &p) == nil && (p.Type == "error" || p.Type == "warning" || p.Type == "assert") {
					var parts []string
					for _, a := range p.Args {
						if a.Value != nil {
							parts = append(parts, fmt.Sprint(a.Value))
						} else {
							parts = append(parts, a.Description)
						}
					}
					cmu.Lock()
					res.Console = append(res.Console, "console."+p.Type+": "+clipStr(strings.Join(parts, " "), 400))
					cmu.Unlock()
				}
			case "Runtime.exceptionThrown":
				var p struct {
					D struct {
						Text string `json:"text"`
						Ex   struct {
							Description string `json:"description"`
						} `json:"exception"`
					} `json:"exceptionDetails"`
				}
				if json.Unmarshal(ev.Params, &p) == nil {
					d := p.D.Ex.Description
					if d == "" {
						d = p.D.Text
					}
					cmu.Lock()
					res.Console = append(res.Console, "uncaught: "+clipStr(d, 400))
					cmu.Unlock()
				}
			case "Log.entryAdded":
				var p struct {
					Entry struct {
						Level, Text, URL string
					} `json:"entry"`
				}
				if json.Unmarshal(ev.Params, &p) == nil && p.Entry.Level == "error" {
					cmu.Lock()
					res.Console = append(res.Console, "error: "+clipStr(p.Entry.Text+" "+p.Entry.URL, 400))
					cmu.Unlock()
				}
			}
		}
	}()
	for _, m := range []string{"Page.enable", "Runtime.enable", "Log.enable"} {
		if err := c.call(ctx, m, nil, nil); err != nil {
			return nil, err
		}
	}
	_ = c.call(ctx, "Emulation.setDeviceMetricsOverride", map[string]any{"width": w, "height": h, "deviceScaleFactor": 1, "mobile": mobile}, nil)
	_ = c.call(ctx, "Emulation.setFocusEmulationEnabled", map[string]any{"enabled": true}, nil)
	_ = c.call(ctx, "Page.bringToFront", nil, nil)
	_ = c.call(ctx, "Network.setUserAgentOverride", map[string]any{"userAgent": ua}, nil)

	navigate := func(target string) error {
		for len(loaded) > 0 {
			<-loaded
		}
		var r struct {
			ErrorText string `json:"errorText"`
		}
		if err := c.call(ctx, "Page.navigate", map[string]any{"url": target}, &r); err != nil {
			return err
		}
		if r.ErrorText != "" {
			return errors.New(r.ErrorText)
		}
		select {
		case <-loaded:
		case <-time.After(20 * time.Second):
		case <-ctx.Done():
			return ctx.Err()
		}
		time.Sleep(800 * time.Millisecond)
		return nil
	}
	if err := navigate(u.String()); err != nil {
		return nil, fmt.Errorf("open %s: %v", u, err)
	}
	res.Log = append(res.Log, "opened "+u.String())

	for i, a := range actions {
		line, err := runAction(ctx, c, a, navigate)
		if err != nil {
			res.Log = append(res.Log, fmt.Sprintf("%d. %s FAILED: %v", i+1, a.Type, err))
			break
		}
		res.Log = append(res.Log, fmt.Sprintf("%d. %s", i+1, line))
	}
	if v, err := c.eval(ctx, "location.href"); err == nil {
		res.URL = fmt.Sprint(v)
	}
	if v, err := c.eval(ctx, "document.title"); err == nil {
		res.Title = fmt.Sprint(v)
	}
	if v, err := c.eval(ctx, "document.body ? document.body.innerText : ''"); err == nil {
		res.Text = clipStr(fmt.Sprint(v), 8000)
	}
	if shot {
		var r struct {
			Data string `json:"data"`
		}
		if err := c.call(ctx, "Page.captureScreenshot", map[string]any{"format": "jpeg", "quality": 72}, &r); err == nil {
			res.JPEG, _ = base64.StdEncoding.DecodeString(r.Data)
		}
	}
	cmu.Lock()
	if len(res.Console) > 30 {
		res.Console = append(res.Console[:30], fmt.Sprintf("… %d more", len(res.Console)-30))
	}
	cmu.Unlock()
	return res, nil
}

// findJS returns JS that yields the element for a selector or visible text.
func findJS(a Action) string {
	sel, _ := json.Marshal(a.Selector)
	txt, _ := json.Marshal(strings.TrimSpace(a.Text))
	return fmt.Sprintf(`(() => {
  const sel = %s, txt = %s;
  if (sel) return document.querySelector(sel);
  const cands = [...document.querySelectorAll('button, a, [role=button], input[type=submit], input[type=button], label, summary, [onclick], li, span, div')];
  const vis = el => { const r = el.getBoundingClientRect(); return r.width > 0 && r.height > 0; };
  const t = el => (el.innerText || el.value || '').trim();
  return cands.find(el => vis(el) && t(el) === txt) || cands.find(el => vis(el) && t(el).includes(txt) && t(el).length < txt.length + 40) || null;
})()`, sel, txt)
}

func describe(a Action) string {
	if a.Selector != "" {
		return a.Selector
	}
	return fmt.Sprintf("%q", a.Text)
}

func runAction(ctx context.Context, c *cdp, a Action, navigate func(string) error) (string, error) {
	switch a.Type {
	case "navigate":
		if err := navigate(a.URL); err != nil {
			return "", err
		}
		return "navigated to " + a.URL, nil
	case "wait":
		if a.Selector != "" || a.Text != "" {
			deadline := time.Now().Add(time.Duration(max(a.MS, 10000)) * time.Millisecond)
			for time.Now().Before(deadline) {
				if v, err := c.eval(ctx, findJS(a)+" !== null"); err == nil && v == true {
					return "found " + describe(a), nil
				}
				time.Sleep(250 * time.Millisecond)
			}
			return "", fmt.Errorf("%s did not appear", describe(a))
		}
		ms := min(max(a.MS, 100), 30000)
		time.Sleep(time.Duration(ms) * time.Millisecond)
		return fmt.Sprintf("waited %d ms", ms), nil
	case "eval":
		v, err := c.eval(ctx, a.JS)
		if err != nil {
			return "", err
		}
		b, _ := json.Marshal(v)
		return "eval → " + clipStr(string(b), 2000), nil
	case "scroll":
		_, err := c.eval(ctx, fmt.Sprintf("window.scrollBy(0, %d)", a.Y))
		return fmt.Sprintf("scrolled %d px", a.Y), err
	case "click", "type":
		// wait up to 5 s for the element to exist and be visible
		var pt []any
		for end := time.Now().Add(5 * time.Second); ; {
			v, err := c.eval(ctx, fmt.Sprintf(`(() => { const el = %s; if (!el) return null; el.scrollIntoView({block:'center'}); const r = el.getBoundingClientRect(); if (r.width === 0 || r.height === 0) return 'hidden'; if (%t) el.focus(); return [r.x + r.width/2, r.y + r.height/2]; })()`, findJS(a), a.Type == "type"))
			if err != nil {
				return "", err
			}
			if p, ok := v.([]any); ok && len(p) == 2 {
				pt = p
				break
			}
			if time.Now().After(end) {
				if v == "hidden" {
					return "", fmt.Errorf("element %s is not visible", describe(a))
				}
				return "", fmt.Errorf("no element %s", describe(a))
			}
			time.Sleep(250 * time.Millisecond)
		}
		x, y := pt[0], pt[1]
		if a.Type == "click" {
			for _, t := range []string{"mousePressed", "mouseReleased"} {
				if err := c.call(ctx, "Input.dispatchMouseEvent", map[string]any{"type": t, "x": x, "y": y, "button": "left", "clickCount": 1}, nil); err != nil {
					return "", err
				}
			}
			time.Sleep(700 * time.Millisecond)
			return "clicked " + describe(a), nil
		}
		// type: focus done above; replace the current value
		_, _ = c.eval(ctx, `(() => { const el = document.activeElement; if (el && 'value' in el) { el.select && el.select(); } })()`)
		if err := c.call(ctx, "Input.insertText", map[string]any{"text": a.Text}, nil); err != nil {
			return "", err
		}
		// fallback when the key events did not reach the field
		js, _ := json.Marshal(a.Text)
		_, _ = c.eval(ctx, fmt.Sprintf(`(() => { const el = document.activeElement, t = %s; if (!el || !('value' in el) || el.value === t) return;
  const proto = el.tagName === 'TEXTAREA' ? HTMLTextAreaElement.prototype : HTMLInputElement.prototype;
  Object.getOwnPropertyDescriptor(proto, 'value').set.call(el, t);
  el.dispatchEvent(new Event('input', {bubbles: true})); el.dispatchEvent(new Event('change', {bubbles: true})); })()`, js))
		time.Sleep(200 * time.Millisecond)
		return fmt.Sprintf("typed %q into %s", clipStr(a.Text, 60), describe(Action{Selector: a.Selector})), nil
	case "press":
		key := a.Key
		if key == "" {
			key = a.Text
		}
		codes := map[string]int{"Enter": 13, "Tab": 9, "Escape": 27, "Backspace": 8, "ArrowDown": 40, "ArrowUp": 38, "ArrowLeft": 37, "ArrowRight": 39, "Space": 32}
		vk, ok := codes[key]
		if !ok {
			return "", fmt.Errorf("unknown key %q (use Enter, Tab, Escape, Backspace, Space or an arrow key)", key)
		}
		text := ""
		if key == "Enter" {
			text = "\r"
		}
		k := key
		if key == "Space" {
			k, text = " ", " "
		}
		if err := c.call(ctx, "Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": k, "code": key, "windowsVirtualKeyCode": vk, "text": text}, nil); err != nil {
			return "", err
		}
		_ = c.call(ctx, "Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": k, "code": key, "windowsVirtualKeyCode": vk}, nil)
		time.Sleep(700 * time.Millisecond)
		return "pressed " + key, nil
	}
	return "", fmt.Errorf("unknown action %q", a.Type)
}

func clipStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}
