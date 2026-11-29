package cli

import (
	"bufio"
	"fmt"
	"github.com/toomajnistam/sark/internal/webtool"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/term"

	"github.com/toomajnistam/sark/internal/app"
	"github.com/toomajnistam/sark/internal/config"
)

// ---------- terminal helpers ----------

const (
	cReset = "\033[0m"
	cBold  = "\033[1m"
	cDim   = "\033[2m"
	cRed   = "\033[31m"
	cGreen = "\033[32m"
	cYel   = "\033[33m"
	cBlue  = "\033[34m"
	cCyan  = "\033[36m"
)

var stdin = bufio.NewReader(os.Stdin)

func ask(prompt, def string) string {
	if def != "" {
		fmt.Printf("%s %s[%s]%s: ", prompt, cDim, def, cReset)
	} else {
		fmt.Printf("%s: ", prompt)
	}
	line, _ := stdin.ReadString('\n')
	line = strings.TrimSpace(line)
	if line == "" {
		return def
	}
	return line
}

func askYes(prompt string, def bool) bool {
	d := "y/N"
	if def {
		d = "Y/n"
	}
	a := strings.ToLower(ask(prompt+" ("+d+")", ""))
	if a == "" {
		return def
	}
	return a == "y" || a == "yes"
}

func askPassword(prompt string) string {
	fmt.Print(prompt + ": ")
	if term.IsTerminal(int(os.Stdin.Fd())) {
		b, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Println()
		if err == nil {
			return string(b)
		}
	}
	line, _ := stdin.ReadString('\n')
	return strings.TrimRight(line, "\r\n")
}

func askNewPassword() string {
	for {
		p1 := askPassword("New password (min 8 chars)")
		if len(p1) < 8 {
			fmt.Println(cRed + "Too short." + cReset)
			continue
		}
		if p2 := askPassword("Repeat password"); p1 != p2 {
			fmt.Println(cRed + "Passwords do not match." + cReset)
			continue
		}
		return p1
	}
}

func okf(format string, a ...any)   { fmt.Printf(cGreen+"✔ "+cReset+format+"\n", a...) }
func errf(format string, a ...any)  { fmt.Printf(cRed+"✘ "+cReset+format+"\n", a...) }
func infof(format string, a ...any) { fmt.Printf(cCyan+"› "+cReset+format+"\n", a...) }

func pause() {
	fmt.Print(cDim + "\nPress Enter to continue…" + cReset)
	_, _ = stdin.ReadString('\n')
}

func isRoot() bool { return os.Geteuid() == 0 }

// ---------- systemd ----------

func systemctl(args ...string) error {
	cmd := exec.Command("systemctl", args...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

func serviceActive() string {
	out, _ := exec.Command("systemctl", "is-active", app.UnitName()).Output()
	s := strings.TrimSpace(string(out))
	if s == "" {
		return "unknown"
	}
	return s
}

func unitContent(cfg *config.Config) string {
	caps := ""
	if cfg.Port < 1024 {
		caps = "AmbientCapabilities=CAP_NET_BIND_SERVICE\nCapabilityBoundingSet=CAP_NET_BIND_SERVICE\n"
	}
	return fmt.Sprintf(`[Unit]
Description=%[1]s self-hosted coding agent
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=%[2]s
Group=%[2]s
ExecStart=%[3]s serve
WorkingDirectory=%[4]s
Restart=on-failure
RestartSec=3
%[5]sNoNewPrivileges=true
PrivateTmp=true
ProtectSystem=full
ProtectKernelTunables=true
ProtectKernelModules=true
ProtectControlGroups=true
RestrictSUIDSGID=true
LockPersonality=true
UMask=0027
LimitNOFILE=65536

[Install]
WantedBy=multi-user.target
`, app.Name, cfg.RunAsUser, app.BinPath(), cfg.DataDir, caps)
}

func writeUnit(cfg *config.Config) error {
	if err := os.WriteFile(app.UnitPath(), []byte(unitContent(cfg)), 0o644); err != nil {
		return err
	}
	return systemctl("daemon-reload")
}

func renewUnits() (svc, timer string) {
	svc = fmt.Sprintf(`[Unit]
Description=%[1]s TLS certificate renewal

[Service]
Type=oneshot
ExecStart=%[2]s renew-cert --if-needed
`, app.Name, app.BinPath())
	timer = fmt.Sprintf(`[Unit]
Description=Daily %[1]s TLS certificate renewal check

[Timer]
OnCalendar=daily
RandomizedDelaySec=3h
Persistent=true

[Install]
WantedBy=timers.target
`, app.Name)
	return
}

func renewUnitPaths() (string, string) {
	return "/etc/systemd/system/" + app.Name + "-renew.service", "/etc/systemd/system/" + app.Name + "-renew.timer"
}

func installRenewTimer() error {
	svc, timer := renewUnits()
	ps, pt := renewUnitPaths()
	if err := os.WriteFile(ps, []byte(svc), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(pt, []byte(timer), 0o644); err != nil {
		return err
	}
	_ = systemctl("daemon-reload")
	return systemctl("enable", "--now", app.Name+"-renew.timer")
}

// ---------- users and permissions ----------

func lookupIDs(name string) (uid, gid int, err error) {
	u, err := user.Lookup(name)
	if err != nil {
		return 0, 0, err
	}
	uid, _ = strconv.Atoi(u.Uid)
	gid, _ = strconv.Atoi(u.Gid)
	return uid, gid, nil
}

func ensureUser(name, home string) error {
	if _, err := user.Lookup(name); err == nil {
		return nil
	}
	nologin := "/usr/sbin/nologin"
	if _, err := os.Stat(nologin); err != nil {
		nologin = "/bin/false"
	}
	out, err := exec.Command("useradd", "--system", "--home-dir", home, "--no-create-home", "--shell", nologin, "--user-group", name).CombinedOutput()
	if err != nil {
		return fmt.Errorf("useradd: %v: %s", err, out)
	}
	return nil
}

// fixPerms enforces: config dir root:<svc> 0750 (files 0640), data dir
// <svc>:<svc> 0750. The ACME account key stays root-only.
func fixPerms(cfg *config.Config) error {
	_, gid, err := lookupIDs(cfg.RunAsUser)
	if err != nil {
		return err
	}
	uid, _, _ := lookupIDs(cfg.RunAsUser)
	cd := app.ConfigDir()
	_ = os.MkdirAll(cd, 0o750)
	_ = filepath.Walk(cd, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		_ = os.Lchown(p, 0, gid)
		switch {
		case fi.IsDir():
			_ = os.Chmod(p, 0o750)
		case filepath.Base(p) == "account.key":
			_ = os.Chown(p, 0, 0)
			_ = os.Chmod(p, 0o600)
		default:
			_ = os.Chmod(p, 0o640)
		}
		return nil
	})
	_ = os.MkdirAll(cfg.DataDir, 0o750)
	_ = os.Chmod(cfg.DataDir, 0o750)
	return filepath.Walk(cfg.DataDir, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		return os.Lchown(p, uid, gid)
	})
}

func saveConfig(cfg *config.Config) error {
	if err := cfg.Save(); err != nil {
		return err
	}
	if isRoot() {
		return fixPerms(cfg)
	}
	return nil
}

// installBrowserUnits sets up the root helper that installs Chromium when the
// panel asks for it (a systemd path unit watching a request file).
func installBrowserUnits(cfg *config.Config) error {
	if !isRoot() {
		return nil
	}
	uid, gid, err := lookupIDs(cfg.RunAsUser)
	if err != nil {
		return err
	}
	dir := webtool.BrowserDir()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	_ = os.Chown(dir, uid, gid)
	pathUnit, jobUnit := webtool.Units()
	old, _ := os.ReadFile(webtool.PathUnitPath())
	oldJob, _ := os.ReadFile(webtool.JobUnitPath())
	if string(old) == pathUnit && string(oldJob) == jobUnit {
		return nil
	}
	if err := os.WriteFile(webtool.JobUnitPath(), []byte(jobUnit), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(webtool.PathUnitPath(), []byte(pathUnit), 0o644); err != nil {
		return err
	}
	_ = systemctl("daemon-reload")
	return systemctl("enable", "--now", app.Name+"-browser.path")
}
