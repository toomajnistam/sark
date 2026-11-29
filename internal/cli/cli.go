// Package cli implements the command-line interface: serve, setup, the
// interactive admin menu, certificate management and self-update.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"github.com/toomajnistam/sark/internal/webtool"
	"io"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/toomajnistam/sark/internal/app"
	"github.com/toomajnistam/sark/internal/certs"
	"github.com/toomajnistam/sark/internal/config"
	"github.com/toomajnistam/sark/internal/secret"
	"github.com/toomajnistam/sark/internal/server"
)

// Main dispatches subcommands and returns the exit code.
func Main(args []string) int {
	if len(args) == 0 {
		if isRoot() {
			return runMenu()
		}
		usage()
		return 0
	}
	var err error
	switch args[0] {
	case "serve":
		err = cmdServe()
	case "menu":
		return runMenu()
	case "setup":
		err = cmdSetup(args[1:])
	case "issue-cert":
		err = cmdIssueCert(args[1:])
	case "renew-cert":
		err = cmdRenewCert(args[1:])
	case "update":
		err = cmdUpdate(args[1:])
	case "browser-job":
		err = webtool.RunJob(func(f string, a ...any) { infof(f, a...) })
	case "post-update":
		if cfg, cerr := config.Load(); cerr == nil {
			err = installBrowserUnits(cfg)
		}
		ensureGit()
	case "version", "--version", "-v":
		fmt.Printf("%s %s\n", app.Name, app.Version)
	case "help", "--help", "-h":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", args[0])
		usage()
		return 2
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", app.Name, err)
		return 1
	}
	return 0
}

func usage() {
	n := app.Name
	fmt.Printf(`%[1]s %[2]s — self-hosted coding agent

Usage:
  %[1]s                 open the admin menu (as root)
  %[1]s menu            open the admin menu
  %[1]s serve           run the web panel (used by systemd)
  %[1]s setup           first-time setup (used by the installer)
  %[1]s issue-cert      obtain a Let's Encrypt certificate
  %[1]s renew-cert      renew the certificate (--if-needed for timers)
  %[1]s update          update to the latest GitHub release
  %[1]s version         print version
`, n, app.Version)
}

func cmdServe() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log.SetFlags(log.LstdFlags)
	return server.Run(ctx)
}

// cmdSetup writes config, key file and systemd unit. Idempotent.
func cmdSetup(args []string) error {
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	user := fs.String("admin-user", "", "admin username")
	port := fs.Int("port", 0, "panel port")
	pwStdin := fs.Bool("password-stdin", false, "read admin password from stdin")
	noUnit := fs.Bool("no-systemd", false, "do not write the systemd unit")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !isRoot() && !*noUnit {
		return errors.New("setup must run as root")
	}
	cfg, err := config.Load()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if *user != "" {
		cfg.AdminUser = *user
	}
	if *port != 0 {
		if *port < 1 || *port > 65535 {
			return errors.New("invalid port")
		}
		cfg.Port = *port
	}
	if *pwStdin {
		b, err := io.ReadAll(io.LimitReader(os.Stdin, 1024))
		if err != nil {
			return err
		}
		if err := cfg.SetPassword(strings.TrimRight(string(b), "\r\n")); err != nil {
			return err
		}
	} else if cfg.AdminHash == "" {
		fmt.Printf("Set a password for admin user %q\n", cfg.AdminUser)
		if err := cfg.SetPassword(askNewPassword()); err != nil {
			return err
		}
	}
	if isRoot() {
		if err := ensureUser(cfg.RunAsUser, cfg.DataDir); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(cfg.DataDir+"/workspace", 0o750); err != nil {
		return err
	}
	if err := secret.GenerateKeyFile(app.KeyFile()); err != nil {
		return fmt.Errorf("key file: %w", err)
	}
	if err := saveConfig(cfg); err != nil {
		return err
	}
	if !*noUnit {
		if err := installBrowserUnits(cfg); err != nil {
			errf("browser helper: %v", err)
		}
		if err := writeUnit(cfg); err != nil {
			return err
		}
		_ = systemctl("enable", app.UnitName())
	}
	fmt.Printf("Setup complete. Config: %s, data: %s, port %d, admin %q\n", app.ConfigFile(), cfg.DataDir, cfg.Port, cfg.AdminUser)
	return nil
}

// ---------- certificates ----------

func cmdIssueCert(args []string) error {
	fs := flag.NewFlagSet("issue-cert", flag.ContinueOnError)
	domain := fs.String("domain", "", "domain name pointing to this server")
	email := fs.String("email", "", "contact email for Let's Encrypt")
	staging := fs.Bool("staging", false, "use Let's Encrypt staging")
	yes := fs.Bool("yes", false, "stop the process on port 80 without asking")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, _ := config.Load()
	if *domain == "" {
		*domain = cfg.Domain
	}
	if *email == "" {
		*email = cfg.ACMEEmail
	}
	if *domain == "" {
		return errors.New("--domain is required")
	}
	return issue(cfg, *domain, *email, *staging, !*yes)
}

func cmdRenewCert(args []string) error {
	fs := flag.NewFlagSet("renew-cert", flag.ContinueOnError)
	ifNeeded := fs.Bool("if-needed", false, "only renew when expiring within 30 days")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if cfg.Domain == "" {
		return errors.New("no domain configured; issue a certificate first")
	}
	certPath, _ := config.DefaultCertPaths()
	if *ifNeeded {
		if exp, err := certs.Expiry(certPath); err == nil && time.Until(exp) > 30*24*time.Hour {
			fmt.Printf("Certificate valid until %s; no renewal needed.\n", exp.Format(time.DateOnly))
			return nil
		}
	}
	return issue(cfg, cfg.Domain, cfg.ACMEEmail, false, false)
}

// issue obtains a certificate. When interactive, the user confirms stopping
// whatever holds port 80; non-interactive runs only stop systemd units.
func issue(cfg *config.Config, domain, email string, staging, interactive bool) error {
	if !isRoot() {
		return errors.New("must run as root (port 80 and /etc access needed)")
	}
	freePort80 := func() (func(), error) {
		o, err := certs.FindPort80Owner()
		if err != nil {
			return nil, err
		}
		infof("Port 80 is in use by %s", o)
		if o.Unit != "" {
			if interactive && !askYes(fmt.Sprintf("Temporarily stop %s (about 60s max) and start it again afterwards?", o.Unit), true) {
				return nil, errors.New("cancelled: port 80 is required for the HTTP-01 challenge")
			}
			if err := systemctl("stop", o.Unit); err != nil {
				return nil, fmt.Errorf("stop %s: %w", o.Unit, err)
			}
			unit := o.Unit
			return func() {
				if err := systemctl("start", unit); err != nil {
					errf("could not restart %s: %v — start it manually: systemctl start %s", unit, err, unit)
				} else {
					okf("%s started again", unit)
				}
			}, nil
		}
		if !interactive || !askYes(fmt.Sprintf("%s is not a systemd service. Terminate it? It will NOT be restarted automatically (command: %s)", o.Name, o.Cmdline), false) {
			return nil, fmt.Errorf("port 80 is held by %s; free it and retry", o)
		}
		if p, err := os.FindProcess(o.PID); err == nil {
			_ = p.Signal(syscall.SIGTERM)
		}
		cmdline := o.Cmdline
		return func() { infof("Remember to restart: %s", cmdline) }, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	res, err := certs.Issue(ctx, certs.Options{
		Domain: domain, Email: email, Staging: staging,
		AccountKey: app.TLSDir() + "/account.key",
		FreePort80: freePort80,
		Log:        func(f string, a ...any) { infof(f, a...) },
	})
	if err != nil {
		return err
	}
	certPath, keyPath := config.DefaultCertPaths()
	if err := os.MkdirAll(app.TLSDir(), 0o750); err != nil {
		return err
	}
	if err := writeAtomic(keyPath, res.KeyPEM, 0o640); err != nil {
		return err
	}
	if err := writeAtomic(certPath, res.CertPEM, 0o640); err != nil {
		return err
	}
	cfg.Domain, cfg.ACMEEmail, cfg.TLSCert, cfg.TLSKey, cfg.DisableTLS = domain, email, certPath, keyPath, false
	if err := saveConfig(cfg); err != nil {
		return err
	}
	okf("Certificate for %s issued, valid until %s", domain, res.NotAft.Format(time.DateOnly))
	if err := installRenewTimer(); err != nil {
		errf("renewal timer: %v", err)
	} else {
		okf("Automatic renewal enabled (%s-renew.timer)", app.Name)
	}
	if serviceActive() == "active" {
		_ = systemctl("restart", app.UnitName())
	}
	return nil
}

func writeAtomic(path string, b []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
