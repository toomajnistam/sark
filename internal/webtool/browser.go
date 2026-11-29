package webtool

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/toomajnistam/sark/internal/app"
)

// The panel runs as an unprivileged user, so installing Chromium (which needs
// root for its system libraries) goes through a systemd path unit: the panel
// writes BrowserDir()/request ("install" or "remove"), systemd starts a root
// oneshot that runs `sark browser-job`, and the job writes status.json.

// BrowserDir holds the browser, the request file and the status file.
func BrowserDir() string { return filepath.Join(app.DataDir(), "browser") }

// RequestFile is watched by the path unit.
func RequestFile() string { return filepath.Join(BrowserDir(), "request") }

// StatusFile is written by the root job.
func StatusFile() string { return filepath.Join(BrowserDir(), "status.json") }

// PathUnitPath is the systemd path unit file.
func PathUnitPath() string { return "/etc/systemd/system/" + app.Name + "-browser.path" }

// JobUnitPath is the systemd service the path unit starts.
func JobUnitPath() string { return "/etc/systemd/system/" + app.Name + "-browser.service" }

// UnitsReady reports whether the root helper units are installed.
func UnitsReady() bool {
	_, err := os.Stat(PathUnitPath())
	return err == nil
}

// Status is the browser install state.
type Status struct {
	State   string `json:"state"` // "", installing, removing, installed, removed, error
	Message string `json:"message"`
	Path    string `json:"path"`
	Version string `json:"version"`
	Updated int64  `json:"updated"`
}

// ReadStatus loads status.json (zero value when missing).
func ReadStatus() Status {
	var s Status
	if b, err := os.ReadFile(StatusFile()); err == nil {
		_ = json.Unmarshal(b, &s)
	}
	return s
}

// WriteStatus saves status.json readable by the service user.
func WriteStatus(s Status) {
	s.Updated = time.Now().Unix()
	b, _ := json.MarshalIndent(s, "", "  ")
	tmp := StatusFile() + ".tmp"
	if os.WriteFile(tmp, b, 0o644) == nil {
		_ = os.Rename(tmp, StatusFile())
	}
}

// RequestJob asks the root helper to install or remove the browser.
func RequestJob(action string) error {
	if action != "install" && action != "remove" {
		return errors.New("action must be install or remove")
	}
	if !UnitsReady() {
		return fmt.Errorf("the installer helper is not set up yet: open the menu once over SSH (sudo %s) and it sets itself up, or choose \"Browser (Chromium)\" there", app.Name)
	}
	if err := os.WriteFile(RequestFile(), []byte(action), 0o660); err != nil {
		return fmt.Errorf("could not write %s: %w", RequestFile(), err)
	}
	st := ReadStatus()
	st.State, st.Message = map[string]string{"install": "installing", "remove": "removing"}[action], "Queued…"
	WriteStatus(st)
	return nil
}

// managedBinary is where the downloaded headless shell lives.
func cftPlatform() string {
	if runtime.GOARCH == "arm64" {
		return "linux-arm64"
	}
	return "linux64"
}

func managedDir() string { return filepath.Join(BrowserDir(), "chrome-headless-shell-"+cftPlatform()) }

func managedBinary() string { return filepath.Join(managedDir(), "chrome-headless-shell") }

// Find returns a usable Chromium/Chrome binary, or "".
func Find() string {
	if fi, err := os.Stat(managedBinary()); err == nil && !fi.IsDir() {
		return managedBinary()
	}
	for _, n := range []string{"chrome-headless-shell", "chromium", "google-chrome", "google-chrome-stable", "chromium-browser"} {
		if p, err := exec.LookPath(n); err == nil && !strings.HasPrefix(p, "/snap/") {
			if n == "chromium-browser" && isSnapWrapper(p) {
				continue
			}
			return p
		}
	}
	return ""
}

func isSnapWrapper(p string) bool {
	b, err := os.ReadFile(p)
	return err == nil && len(b) < 4096 && bytes.Contains(b, []byte("snap"))
}

// Render loads a page in headless Chromium (JavaScript runs) and returns the
// rendered text.
func Render(ctx context.Context, rawURL string, waitMS int) (*FetchResult, error) {
	bin := Find()
	if bin == "" {
		return nil, errors.New("Chromium is not installed; enable it in Settings > General > Web access")
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, errors.New("url must start with http:// or https://")
	}
	if waitMS <= 0 {
		waitMS = 3000
	}
	waitMS = min(waitMS, 30000)
	prof, err := os.MkdirTemp("", "sark-chrome-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(prof)
	ctx, cancel := context.WithTimeout(ctx, time.Duration(waitMS)*time.Millisecond+60*time.Second)
	defer cancel()
	args := []string{"--headless", "--no-sandbox", "--disable-gpu", "--disable-dev-shm-usage", "--hide-scrollbars",
		"--no-first-run", "--no-default-browser-check", "--mute-audio", "--user-data-dir=" + prof,
		"--user-agent=" + UserAgent, "--window-size=1366,900", "--lang=en-US",
		fmt.Sprintf("--virtual-time-budget=%d", waitMS), "--dump-dom", u.String()}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=" + prof, "LANG=C.UTF-8"}
	if v := os.Getenv("LD_LIBRARY_PATH"); v != "" {
		cmd.Env = append(cmd.Env, "LD_LIBRARY_PATH="+v)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil && out.Len() == 0 {
		msg := strings.TrimSpace(errb.String())
		if len(msg) > 1500 {
			msg = msg[len(msg)-1500:]
		}
		return nil, fmt.Errorf("chromium failed: %v %s", err, msg)
	}
	res := &FetchResult{URL: u.String(), Status: 0, ContentType: "text/html"}
	res.Title, res.Text = HTMLToText(out.String(), u.String())
	return res, nil
}

// Screenshot loads a page in headless Chromium at a phone, tablet or desktop
// size and returns a JPEG of what is visible (height up to 4000 px).
func Screenshot(ctx context.Context, rawURL, device string, height, waitMS int) ([]byte, string, error) {
	bin := Find()
	if bin == "" {
		return nil, "", errors.New("Chromium is not installed; enable it in Settings > General > Web access")
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "file") {
		return nil, "", errors.New("url must start with http://, https:// or file://")
	}
	w, h, ua := 1366, 900, UserAgent
	switch device {
	case "phone", "mobile":
		w, h = 390, 844
		ua = "Mozilla/5.0 (iPhone; CPU iPhone OS 17_5 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.5 Mobile/15E148 Safari/604.1"
	case "tablet":
		w, h = 820, 1180
	default:
		device = "desktop"
	}
	if height > 0 {
		h = min(max(height, 300), 4000)
	}
	if waitMS <= 0 {
		waitMS = 2500
	}
	waitMS = min(waitMS, 30000)
	prof, err := os.MkdirTemp("", "sark-chrome-")
	if err != nil {
		return nil, "", err
	}
	defer os.RemoveAll(prof)
	shot := filepath.Join(prof, "shot.png")
	ctx, cancel := context.WithTimeout(ctx, time.Duration(waitMS)*time.Millisecond+60*time.Second)
	defer cancel()
	args := []string{"--headless", "--no-sandbox", "--disable-gpu", "--disable-dev-shm-usage", "--hide-scrollbars",
		"--no-first-run", "--no-default-browser-check", "--mute-audio", "--user-data-dir=" + prof,
		"--user-agent=" + ua, fmt.Sprintf("--window-size=%d,%d", w, h), "--force-device-scale-factor=1", "--lang=en-US",
		fmt.Sprintf("--virtual-time-budget=%d", waitMS), "--screenshot=" + shot, u.String()}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=" + prof, "LANG=C.UTF-8"}
	if v := os.Getenv("LD_LIBRARY_PATH"); v != "" {
		cmd.Env = append(cmd.Env, "LD_LIBRARY_PATH="+v)
	}
	out, runErr := cmd.CombinedOutput()
	raw, err := os.ReadFile(shot)
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if len(msg) > 1500 {
			msg = msg[len(msg)-1500:]
		}
		return nil, "", fmt.Errorf("chromium failed: %v %s", runErr, msg)
	}
	img, err := png.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, "", err
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 72}); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), fmt.Sprintf("%s %dx%d", device, w, h), nil
}

// ---------- root job ----------

// Units returns the path unit and job service contents.
func Units() (pathUnit, jobUnit string) {
	pathUnit = fmt.Sprintf(`[Unit]
Description=%[1]s browser install requests

[Path]
PathExists=%[2]s
Unit=%[1]s-browser.service

[Install]
WantedBy=multi-user.target
`, app.Name, RequestFile())
	jobUnit = fmt.Sprintf(`[Unit]
Description=%[1]s browser install/remove job

[Service]
Type=oneshot
ExecStart=%[2]s browser-job
TimeoutStartSec=30min
`, app.Name, app.BinPath())
	return
}

// chromium shared-library dependencies (Ubuntu/Debian package names; the
// second name is the 24.04+ variant).
var deps = [][]string{
	{"libnss3"}, {"libnspr4"}, {"libatk1.0-0", "libatk1.0-0t64"}, {"libatk-bridge2.0-0", "libatk-bridge2.0-0t64"},
	{"libcups2", "libcups2t64"}, {"libdrm2"}, {"libxkbcommon0"}, {"libxcomposite1"}, {"libxdamage1"}, {"libxfixes3"},
	{"libxrandr2"}, {"libgbm1"}, {"libpango-1.0-0"}, {"libcairo2"}, {"libasound2", "libasound2t64"}, {"libdbus-1-3"},
	{"libexpat1"}, {"libx11-6"}, {"libxcb1"}, {"libxext6"}, {"fonts-liberation"}, {"fonts-noto-core"}, {"fonts-dejavu-core"},
}

// RunJob processes a pending request. It must run as root.
func RunJob(logf func(string, ...any)) error {
	b, err := os.ReadFile(RequestFile())
	_ = os.Remove(RequestFile()) // always clear it, or the path unit retriggers
	action := strings.TrimSpace(string(b))
	if err != nil || action == "" {
		action = "install"
	}
	switch action {
	case "remove":
		WriteStatus(Status{State: "removing", Message: "Removing Chromium…"})
		_ = os.RemoveAll(managedDir())
		WriteStatus(Status{State: "removed", Message: "Chromium removed. (System libraries were left in place.)"})
		return nil
	default:
		st := Status{State: "installing"}
		step := func(m string) {
			st.Message = m
			WriteStatus(st)
			logf("%s", m)
		}
		path, ver, err := install(step)
		if err != nil {
			WriteStatus(Status{State: "error", Message: err.Error()})
			return err
		}
		WriteStatus(Status{State: "installed", Message: "Chromium is ready.", Path: path, Version: ver})
		logf("Chromium ready: %s %s", path, ver)
		return nil
	}
}

func install(step func(string)) (string, string, error) {
	if _, err := exec.LookPath("apt-get"); err == nil {
		step("Installing system libraries for Chromium…")
		aptDeps()
	}
	var errs []string
	bin := ""
	// 1. Chrome for Testing headless shell (Google storage; blocked in some regions).
	if runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64" {
		step("Downloading Chrome headless shell…")
		if err := downloadHeadlessShell(step, os.Getenv("SARK_CHROME_URL")); err != nil {
			errs = append(errs, "Google download: "+err.Error())
		} else {
			bin = managedBinary()
		}
	}
	// 2. An existing non-snap Chromium, or apt (Debian ships a real package).
	if bin == "" {
		bin = Find()
	}
	if bin == "" {
		if _, err := exec.LookPath("apt-get"); err == nil {
			step("Trying chromium from apt…")
			if out, err := aptInstall("chromium"); err == nil {
				bin = Find()
			} else {
				errs = append(errs, "apt chromium: "+lastLine(out))
			}
		}
	}
	// 3. Ubuntu: chromium as a real .deb from the xtradeb PPA (Launchpad), pinned
	// so that only chromium comes from it.
	if bin == "" && isUbuntu() {
		step("Installing chromium from the xtradeb PPA (Launchpad)…")
		if err := xtradeb(step); err != nil {
			errs = append(errs, "PPA: "+err.Error())
		} else {
			bin = Find()
		}
	}
	if bin == "" {
		return "", "", fmt.Errorf("could not install Chromium. %s", strings.Join(errs, " | "))
	}
	step("Checking that Chromium starts…")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "--headless", "--no-sandbox", "--disable-gpu", "--dump-dom", "data:text/html,<p>ok</p>").CombinedOutput()
	if err != nil || !bytes.Contains(out, []byte("ok")) {
		return "", "", fmt.Errorf("Chromium was installed but does not start: %v %s", err, lastLine(string(out)))
	}
	ver, _ := exec.Command(bin, "--version").Output()
	return bin, strings.TrimSpace(string(ver)), nil
}

func aptInstall(pkgs ...string) (string, error) {
	cmd := exec.Command("apt-get", append([]string{"install", "-y", "-qq", "--no-install-recommends"}, pkgs...)...)
	cmd.Env = append(os.Environ(), "DEBIAN_FRONTEND=noninteractive")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func aptDeps() {
	var names []string
	for _, d := range deps {
		names = append(names, d[0])
	}
	if _, err := aptInstall(names...); err == nil {
		return
	}
	cmd := exec.Command("apt-get", "update", "-qq")
	_ = cmd.Run()
	for _, d := range deps { // one by one, trying the alternative name
		for _, n := range d {
			if _, err := aptInstall(n); err == nil {
				break
			}
		}
	}
}

func lastLine(s string) string {
	l := strings.Split(strings.TrimSpace(s), "\n")
	return l[len(l)-1]
}

const cftURL = "https://googlechromelabs.github.io/chrome-for-testing/last-known-good-versions-with-downloads.json"

func isUbuntu() bool {
	b, _ := os.ReadFile("/etc/os-release")
	return bytes.Contains(b, []byte("ID=ubuntu"))
}

// xtradebFingerprint is the PPA's signing key, used when the Launchpad API
// cannot be reached.
const xtradebFingerprint = "5301FA4FD93244FBC6F6149982BB6851C64F6880"

// xtradeb adds the xtradeb/apps PPA by hand (key over HTTPS with retries,
// instead of add-apt-repository's keyserver import, which fails on flaky
// networks), pins it so only chromium comes from it, and installs chromium.
func xtradeb(step func(string)) error {
	pin := "Package: *\nPin: release o=LP-PPA-xtradeb-apps\nPin-Priority: 1\n\nPackage: chromium*\nPin: release o=LP-PPA-xtradeb-apps\nPin-Priority: 700\n"
	_ = os.WriteFile("/etc/apt/preferences.d/sark-chromium", []byte(pin), 0o644)
	if !ppaPresent() {
		codename := osRelease("VERSION_CODENAME")
		if codename == "" {
			return errors.New("unknown Ubuntu codename")
		}
		key, err := xtradebKey(step)
		if err != nil {
			return err
		}
		_ = os.MkdirAll("/etc/apt/keyrings", 0o755)
		if err := os.WriteFile("/etc/apt/keyrings/sark-xtradeb.asc", key, 0o644); err != nil {
			return err
		}
		src := "deb [signed-by=/etc/apt/keyrings/sark-xtradeb.asc] https://ppa.launchpadcontent.net/xtradeb/apps/ubuntu " + codename + " main\n"
		if err := os.WriteFile("/etc/apt/sources.list.d/sark-xtradeb.list", []byte(src), 0o644); err != nil {
			return err
		}
	}
	var last string
	for i := 0; i < 3; i++ {
		step("Updating package lists…")
		out, err := exec.Command("apt-get", "update", "-qq").CombinedOutput()
		if err == nil {
			last = ""
			break
		}
		last = lastLine(string(out))
		time.Sleep(time.Duration(3*(i+1)) * time.Second)
	}
	if last != "" {
		return errors.New("apt-get update: " + last)
	}
	step("Installing chromium…")
	if out, err := aptInstall("chromium"); err != nil {
		return errors.New(lastLine(out))
	}
	return nil
}

func ppaPresent() bool {
	files, _ := filepath.Glob("/etc/apt/sources.list.d/*")
	for _, f := range files {
		if b, err := os.ReadFile(f); err == nil && bytes.Contains(b, []byte("xtradeb/apps")) {
			return true
		}
	}
	return false
}

func osRelease(key string) string {
	b, _ := os.ReadFile("/etc/os-release")
	for _, l := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(l, key+"="); ok {
			return strings.Trim(v, `"`)
		}
	}
	return ""
}

func xtradebKey(step func(string)) ([]byte, error) {
	c := &http.Client{Timeout: 30 * time.Second}
	fp := xtradebFingerprint
	if resp, err := c.Get("https://api.launchpad.net/1.0/~xtradeb/+archive/ubuntu/apps"); err == nil {
		var v struct {
			FP string `json:"signing_key_fingerprint"`
		}
		if json.NewDecoder(resp.Body).Decode(&v) == nil && len(v.FP) >= 16 {
			fp = v.FP
		}
		resp.Body.Close()
	}
	var lastErr error
	for i := 0; i < 4; i++ {
		step(fmt.Sprintf("Fetching the PPA signing key (try %d)…", i+1))
		resp, err := c.Get("https://keyserver.ubuntu.com/pks/lookup?op=get&options=mr&search=0x" + fp)
		if err == nil {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			resp.Body.Close()
			if resp.StatusCode == 200 && bytes.Contains(b, []byte("BEGIN PGP PUBLIC KEY BLOCK")) {
				return b, nil
			}
			err = fmt.Errorf("keyserver: %s", resp.Status)
		}
		lastErr = err
		time.Sleep(time.Duration(3*(i+1)) * time.Second)
	}
	return nil, fmt.Errorf("could not fetch the PPA signing key: %v", lastErr)
}

func downloadHeadlessShell(step func(string), custom string) error {
	c := &http.Client{Timeout: 15 * time.Minute}
	if custom != "" {
		return fetchZip(c, custom, step)
	}
	resp, err := c.Get(cftURL)
	if err != nil {
		return err
	}
	var v struct {
		Channels map[string]struct {
			Version   string `json:"version"`
			Downloads map[string][]struct {
				Platform string `json:"platform"`
				URL      string `json:"url"`
			} `json:"downloads"`
		} `json:"channels"`
	}
	err = json.NewDecoder(resp.Body).Decode(&v)
	resp.Body.Close()
	if err != nil {
		return fmt.Errorf("read Chrome for Testing index: %w", err)
	}
	ch := v.Channels["Stable"]
	zipURL := ""
	for _, d := range ch.Downloads["chrome-headless-shell"] {
		if d.Platform == cftPlatform() {
			zipURL = d.URL
		}
	}
	if zipURL == "" {
		return errors.New("no " + cftPlatform() + " headless shell in the Chrome for Testing index")
	}
	step("Downloading Chrome headless shell " + ch.Version + "…")
	return fetchZip(c, zipURL, step)
}

func fetchZip(c *http.Client, zipURL string, step func(string)) error {
	resp, err := c.Get(zipURL)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("download: %s", resp.Status)
	}
	tmp, err := os.CreateTemp(BrowserDir(), "dl-*.zip")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := io.Copy(tmp, resp.Body); err != nil {
		tmp.Close()
		return err
	}
	tmp.Close()
	step("Unpacking…")
	_ = os.RemoveAll(managedDir())
	zr, err := zip.OpenReader(tmp.Name())
	if err != nil {
		return err
	}
	defer zr.Close()
	for _, f := range zr.File {
		p := filepath.Join(BrowserDir(), f.Name)
		if !strings.HasPrefix(p, BrowserDir()+string(filepath.Separator)) {
			continue
		}
		if f.FileInfo().IsDir() {
			_ = os.MkdirAll(p, 0o755)
			continue
		}
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		rc, err := f.Open()
		if err != nil {
			return err
		}
		mode := f.Mode().Perm() | 0o444
		if mode&0o100 != 0 {
			mode |= 0o111
		}
		w, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
		if err != nil {
			rc.Close()
			return err
		}
		_, err = io.Copy(w, rc)
		rc.Close()
		w.Close()
		if err != nil {
			return err
		}
	}
	return nil
}
