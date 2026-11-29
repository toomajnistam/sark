package cli

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/toomajnistam/sark/internal/app"
)

type ghRelease struct {
	TagName string `json:"tag_name"`
	Assets  []struct {
		Name string `json:"name"`
		URL  string `json:"browser_download_url"`
	} `json:"assets"`
}

func latestRelease(ctx context.Context) (*ghRelease, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.github.com/repos/"+app.Repo+"/releases/latest", nil)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", app.Name+"/"+app.Version)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("GitHub API HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var r ghRelease
	return &r, json.NewDecoder(resp.Body).Decode(&r)
}

func assetName() string { return fmt.Sprintf("%s-linux-%s", app.Name, runtime.GOARCH) }

func cmdUpdate(args []string) error {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	force := fs.Bool("force", false, "reinstall even if already on the latest version")
	if err := fs.Parse(args); err != nil {
		return err
	}
	return update(*force)
}

func update(force bool) error {
	if !isRoot() {
		return errors.New("update must run as root")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	infof("Checking latest release of %s…", app.Repo)
	rel, err := latestRelease(ctx)
	if err != nil {
		return err
	}
	if rel.TagName == app.Version && !force {
		okf("Already on the latest version (%s).", app.Version)
		return nil
	}
	var binURL, sumURL string
	for _, a := range rel.Assets {
		switch a.Name {
		case assetName():
			binURL = a.URL
		case "SHA256SUMS":
			sumURL = a.URL
		}
	}
	if binURL == "" {
		return fmt.Errorf("release %s has no asset %s", rel.TagName, assetName())
	}
	infof("Downloading %s %s…", assetName(), rel.TagName)
	tmp := app.BinPath() + ".new"
	sum, err := download(ctx, binURL, tmp)
	if err != nil {
		return err
	}
	if sumURL != "" {
		want, err := expectedSum(ctx, sumURL, assetName())
		if err != nil {
			os.Remove(tmp)
			return err
		}
		if !strings.EqualFold(want, sum) {
			os.Remove(tmp)
			return errors.New("checksum mismatch; update aborted")
		}
		okf("Checksum verified")
	} else {
		infof("No SHA256SUMS in release; skipping checksum verification")
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		return err
	}
	if err := os.Rename(tmp, app.BinPath()); err != nil {
		return err
	}
	okf("Installed %s %s", app.Name, rel.TagName)
	// let the new binary finish anything it needs as root (units, packages)
	if out, err := exec.Command(app.BinPath(), "post-update").CombinedOutput(); err != nil {
		infof("post-update: %v %s", err, strings.TrimSpace(string(out)))
	}
	if err := systemctl("restart", app.UnitName()); err != nil {
		return fmt.Errorf("restart service: %w", err)
	}
	okf("Service restarted")
	return nil
}

func download(ctx context.Context, url, dst string) (string, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	req.Header.Set("User-Agent", app.Name+"/"+app.Version)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("download HTTP %d", resp.StatusCode)
	}
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(f, h), resp.Body); err != nil {
		f.Close()
		os.Remove(dst)
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func expectedSum(ctx context.Context, url, name string) (string, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	req.Header.Set("User-Agent", app.Name+"/"+app.Version)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 2 && strings.TrimPrefix(f[1], "*") == name {
			return f[0], nil
		}
	}
	return "", fmt.Errorf("no checksum for %s in SHA256SUMS", name)
}

// ensureGit installs git (needed for GitHub projects) on apt systems.
func ensureGit() {
	if _, err := exec.LookPath("git"); err == nil {
		return
	}
	if _, err := exec.LookPath("apt-get"); err != nil {
		infof("git is not installed; install it to use GitHub projects")
		return
	}
	infof("Installing git (for GitHub projects)…")
	cmd := exec.Command("apt-get", "install", "-y", "-qq", "git")
	cmd.Env = append(os.Environ(), "DEBIAN_FRONTEND=noninteractive")
	if err := cmd.Run(); err != nil {
		infof("Could not install git (%v); run: apt-get install -y git", err)
		return
	}
	okf("git installed")
}
