package cli

import (
	"context"
	"fmt"
	"github.com/toomajnistam/sark/internal/webtool"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"time"

	"github.com/toomajnistam/sark/internal/app"
	"github.com/toomajnistam/sark/internal/certs"
	"github.com/toomajnistam/sark/internal/config"
)

var publicIP string

func detectIP() string {
	if publicIP != "" {
		return publicIP
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()
	for _, u := range []string{"https://api.ipify.org", "https://ifconfig.me/ip"} {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 64))
			resp.Body.Close()
			if ip := net.ParseIP(strings.TrimSpace(string(b))); ip != nil {
				publicIP = ip.String()
				return publicIP
			}
		}
	}
	if c, err := net.Dial("udp", "1.1.1.1:80"); err == nil {
		publicIP = c.LocalAddr().(*net.UDPAddr).IP.String()
		c.Close()
		return publicIP
	}
	return "SERVER_IP"
}

func panelURL(cfg *config.Config) string {
	scheme, host := "http", cfg.Domain
	if cfg.TLSEnabled() {
		scheme = "https"
	}
	if host == "" {
		host = detectIP()
		if strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
	}
	if (scheme == "https" && cfg.Port == 443) || (scheme == "http" && cfg.Port == 80) {
		return scheme + "://" + host
	}
	return fmt.Sprintf("%s://%s:%d", scheme, host, cfg.Port)
}

func visibleLen(s string) int {
	n, esc := 0, false
	for _, r := range s {
		switch {
		case r == '\033':
			esc = true
		case esc && r == 'm':
			esc = false
		case !esc:
			n++
		}
	}
	return n
}

func box(lines []string) {
	w := 0
	for _, l := range lines {
		w = max(w, visibleLen(l))
	}
	w += 4
	fmt.Println(cBlue + "╭" + strings.Repeat("─", w) + "╮" + cReset)
	for _, l := range lines {
		fmt.Println(cBlue + "│" + cReset + "  " + l + strings.Repeat(" ", w-2-visibleLen(l)) + cBlue + "│" + cReset)
	}
	fmt.Println(cBlue + "╰" + strings.Repeat("─", w) + "╯" + cReset)
}

func header(cfg *config.Config) {
	fmt.Print("\033[H\033[2J")
	st := serviceActive()
	dot := cRed + "●" + cReset
	if st == "active" {
		dot = cGreen + "●" + cReset
	}
	tls := cDim + "off" + cReset
	if cfg.TLSEnabled() {
		tls = cGreen + "on" + cReset
		if exp, err := certs.Expiry(cfg.TLSCert); err == nil {
			tls += cDim + fmt.Sprintf(" (until %s)", exp.Format(time.DateOnly)) + cReset
		}
	}
	title := cBold + strings.ToUpper(app.Name) + cReset + cDim + "  self-hosted coding agent" + cReset
	box([]string{
		title,
		"",
		fmt.Sprintf("%-10s %s%s%s", "Panel", cCyan, panelURL(cfg), cReset),
		fmt.Sprintf("%-10s %s%s%s", "Menu", cBold, app.Name, cReset),
		fmt.Sprintf("%-10s %s", "Admin", cfg.AdminUser),
		fmt.Sprintf("%-10s %s", "Version", app.Version),
		fmt.Sprintf("%-10s %s %s", "Service", dot, st),
		fmt.Sprintf("%-10s %s", "HTTPS", tls),
	})
}

type item struct {
	key, label string
	fn         func(*config.Config) error
}

func runMenu() int {
	if !isRoot() {
		fmt.Fprintf(os.Stderr, "The menu must run as root: sudo %s\n", app.Name)
		return 1
	}
	items := []item{
		{"1", "Change admin username", menuUser},
		{"2", "Change admin password", menuPassword},
		{"3", "Change panel port", menuPort},
		{"4", "Issue SSL certificate (Let's Encrypt)", menuIssue},
		{"5", "Renew SSL certificate", func(*config.Config) error { return cmdRenewCert(nil) }},
		{"6", "Disable HTTPS (serve plain HTTP)", menuDisableTLS},
		{"7", "Update to latest release", func(*config.Config) error { return update(false) }},
		{"8", "Restart service", func(*config.Config) error { return systemctl("restart", app.UnitName()) }},
		{"9", "Stop service", func(*config.Config) error { return systemctl("stop", app.UnitName()) }},
		{"10", "Start service", func(*config.Config) error { return systemctl("start", app.UnitName()) }},
		{"11", "View logs", menuLogs},
		{"12", "Service status", func(*config.Config) error {
			_ = systemctl("--no-pager", "status", app.UnitName())
			return nil
		}},
		{"13", "Browser (Chromium): install or remove", menuBrowser},
		{"14", "Full access to this server (agent as root): on/off", menuThisServer},
		{"15", "Uninstall", menuUninstall},
	}
	if cfg, err := config.Load(); err == nil {
		_ = installBrowserUnits(cfg) // older versions did not set this up
	}
	for {
		cfg, err := config.Load()
		if err != nil {
			errf("config: %v (run `%s setup` first)", err, app.Name)
			return 1
		}
		header(cfg)
		fmt.Println()
		for _, it := range items {
			color := ""
			if it.key == "14" {
				color = cRed
			}
			fmt.Printf("  %s%3s%s  %s%s%s\n", cYel, it.key, cReset, color, it.label, cReset)
		}
		fmt.Printf("  %s%3s%s  %s\n\n", cYel, "0", cReset, "Exit")
		choice := ask("Select", "")
		if choice == "0" || choice == "q" || choice == "exit" {
			return 0
		}
		var sel *item
		for i := range items {
			if items[i].key == choice {
				sel = &items[i]
			}
		}
		if sel == nil {
			continue
		}
		fmt.Println()
		if err := sel.fn(cfg); err != nil {
			if err == errExit {
				return 0
			}
			errf("%v", err)
		}
		pause()
	}
}

var errExit = fmt.Errorf("exit")

func restartIfActive() {
	if serviceActive() == "active" {
		if err := systemctl("restart", app.UnitName()); err == nil {
			okf("Service restarted")
		}
	}
}

func menuUser(cfg *config.Config) error {
	u := ask("New admin username", cfg.AdminUser)
	if u == "" || strings.ContainsAny(u, " \t") {
		return fmt.Errorf("invalid username")
	}
	cfg.AdminUser = u
	if err := saveConfig(cfg); err != nil {
		return err
	}
	okf("Admin username set to %q (existing sessions are signed out)", u)
	return nil
}

func menuPassword(cfg *config.Config) error {
	if err := cfg.SetPassword(askNewPassword()); err != nil {
		return err
	}
	if err := saveConfig(cfg); err != nil {
		return err
	}
	okf("Password changed (existing sessions are signed out)")
	return nil
}

func menuPort(cfg *config.Config) error {
	p, err := strconv.Atoi(ask("New port", strconv.Itoa(cfg.Port)))
	if err != nil || p < 1 || p > 65535 {
		return fmt.Errorf("invalid port")
	}
	if p == cfg.Port {
		return nil
	}
	if l, err := net.Listen("tcp", fmt.Sprintf(":%d", p)); err != nil {
		return fmt.Errorf("port %d is not available: %v", p, err)
	} else {
		l.Close()
	}
	cfg.Port = p
	if err := saveConfig(cfg); err != nil {
		return err
	}
	if err := writeUnit(cfg); err != nil {
		return err
	}
	restartIfActive()
	okf("Port set to %d. Panel: %s", p, panelURL(cfg))
	if _, err := exec.LookPath("ufw"); err == nil {
		infof("If ufw is enabled, allow it: ufw allow %d/tcp", p)
	}
	return nil
}

func menuIssue(cfg *config.Config) error {
	fmt.Println(cDim + "The domain's DNS A/AAAA record must point to this server and port 80 must be reachable from the internet." + cReset)
	domain := strings.ToLower(ask("Domain", cfg.Domain))
	if domain == "" || !strings.Contains(domain, ".") {
		return fmt.Errorf("a valid domain is required")
	}
	email := ask("Email for expiry notices (optional)", cfg.ACMEEmail)
	if err := issue(cfg, domain, email, false, true); err != nil {
		return err
	}
	if cfg.Port != 443 {
		infof("Panel is now %s — you can switch the port to 443 from the menu if it is free.", panelURL(cfg))
	}
	return nil
}

func menuDisableTLS(cfg *config.Config) error {
	cfg.DisableTLS = true
	if err := saveConfig(cfg); err != nil {
		return err
	}
	restartIfActive()
	okf("HTTPS disabled. Panel: %s (certificates kept; re-issue/renew to enable again)", panelURL(cfg))
	return nil
}

func menuLogs(*config.Config) error {
	fmt.Println("  1) Last 200 lines\n  2) Follow live (Ctrl+C to return)")
	args := []string{"-u", app.UnitName(), "--no-pager", "-n", "200"}
	if ask("Choice", "1") == "2" {
		args = []string{"-u", app.UnitName(), "-f", "-n", "50"}
	}
	signal.Ignore(os.Interrupt)
	defer signal.Reset(os.Interrupt)
	cmd := exec.Command("journalctl", args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	_ = cmd.Run()
	return nil
}

func menuUninstall(cfg *config.Config) error {
	fmt.Println(cRed + "This removes the service, the renewal timer and the binary." + cReset)
	if ask(fmt.Sprintf("Type %q to confirm", app.Name), "") != app.Name {
		return fmt.Errorf("cancelled")
	}
	removeData := askYes(fmt.Sprintf("Also delete data (%s) and config (%s), including chats and saved keys?", cfg.DataDir, app.ConfigDir()), false)
	removeUser := askYes(fmt.Sprintf("Also delete the system user %q?", cfg.RunAsUser), removeData)

	_ = systemctl("disable", "--now", app.UnitName())
	_ = systemctl("disable", "--now", app.Name+"-renew.timer")
	_ = systemctl("disable", "--now", app.Name+"-browser.path")
	ps, pt := renewUnitPaths()
	for _, p := range []string{app.UnitPath(), ps, pt, webtool.PathUnitPath(), webtool.JobUnitPath()} {
		_ = os.Remove(p)
	}
	_ = systemctl("daemon-reload")
	okf("Service removed")
	if removeData {
		_ = os.RemoveAll(cfg.DataDir)
		_ = os.RemoveAll(app.ConfigDir())
		okf("Data and config removed")
	} else {
		infof("Kept %s and %s", cfg.DataDir, app.ConfigDir())
	}
	if removeUser {
		if out, err := exec.Command("userdel", cfg.RunAsUser).CombinedOutput(); err != nil {
			errf("userdel: %v %s", err, out)
		} else {
			okf("User %s removed", cfg.RunAsUser)
		}
	}
	if err := os.Remove(app.BinPath()); err != nil && !os.IsNotExist(err) {
		errf("remove binary: %v", err)
	} else {
		okf("Binary removed. Goodbye.")
	}
	return errExit
}

func menuBrowser(cfg *config.Config) error {
	if p := webtool.Find(); p != "" {
		okf("Chromium found: %s", p)
		if !askYes("Remove the downloaded Chromium?", false) {
			return nil
		}
		_ = os.WriteFile(webtool.RequestFile(), []byte("remove"), 0o660)
		return webtool.RunJob(func(f string, a ...any) { infof(f, a...) })
	}
	infof("Chromium lets the agent open pages that need JavaScript (about 200 MB).")
	if !askYes("Install it now?", true) {
		return nil
	}
	_ = os.WriteFile(webtool.RequestFile(), []byte("install"), 0o660)
	err := webtool.RunJob(func(f string, a ...any) { infof(f, a...) })
	_ = fixPerms(cfg)
	if err == nil {
		okf("Done. Turn it on in the panel: Settings > General > Web access.")
	}
	return err
}
