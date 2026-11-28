// Package config handles the bootstrap configuration file (port, TLS,
// admin credentials). Runtime settings live in the database instead.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/crypto/bcrypt"

	"github.com/toomajnistam/sark/internal/app"
)

// Config is persisted as JSON at app.ConfigFile().
type Config struct {
	Port       int    `json:"port"`
	Bind       string `json:"bind"`        // listen address, default all interfaces
	Domain     string `json:"domain"`      // used for TLS and panel URL
	TLSCert    string `json:"tls_cert"`    // PEM cert path; empty = plain HTTP
	TLSKey     string `json:"tls_key"`     // PEM key path
	ACMEEmail  string `json:"acme_email"`  // Let's Encrypt account email
	AdminUser  string `json:"admin_user"`  // single admin account
	AdminHash  string `json:"admin_hash"`  // bcrypt hash
	DataDir    string `json:"data_dir"`    // database location
	RunAsUser  string `json:"run_as_user"` // restricted service user
	DisableTLS bool   `json:"disable_tls,omitempty"`
}

// Default returns a config with sensible defaults.
func Default() *Config {
	return &Config{
		Port:      8686,
		AdminUser: "admin",
		DataDir:   app.DataDir(),
		RunAsUser: app.Name,
	}
}

// Load reads the config file. A missing file yields defaults and os.ErrNotExist.
func Load() (*Config, error) {
	c := Default()
	b, err := os.ReadFile(app.ConfigFile())
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(b, c); err != nil {
		return c, fmt.Errorf("parse %s: %w", app.ConfigFile(), err)
	}
	if c.DataDir == "" {
		c.DataDir = app.DataDir()
	}
	if c.Port == 0 {
		c.Port = 8686
	}
	return c, nil
}

// Save writes the config atomically with mode 0640.
func (c *Config) Save() error {
	if err := os.MkdirAll(app.ConfigDir(), 0o750); err != nil {
		return err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp := app.ConfigFile() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o640); err != nil {
		return err
	}
	return os.Rename(tmp, app.ConfigFile())
}

// SetPassword stores a bcrypt hash of pw.
func (c *Config) SetPassword(pw string) error {
	if len(pw) < 8 {
		return errors.New("password must be at least 8 characters")
	}
	h, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	c.AdminHash = string(h)
	return nil
}

// CheckLogin verifies credentials.
func (c *Config) CheckLogin(user, pw string) bool {
	if c.AdminHash == "" || user != c.AdminUser {
		// still spend time to avoid user enumeration by timing
		dummyOnce.Do(func() { dummyHash, _ = bcrypt.GenerateFromPassword([]byte("dummy-password"), bcrypt.DefaultCost) })
		_ = bcrypt.CompareHashAndPassword(dummyHash, []byte(pw))
		return false
	}
	return bcrypt.CompareHashAndPassword([]byte(c.AdminHash), []byte(pw)) == nil
}

var (
	dummyOnce sync.Once
	dummyHash []byte
)

// TLSEnabled reports whether cert and key are configured and present.
func (c *Config) TLSEnabled() bool {
	if c.DisableTLS || c.TLSCert == "" || c.TLSKey == "" {
		return false
	}
	if _, err := os.Stat(c.TLSCert); err != nil {
		return false
	}
	_, err := os.Stat(c.TLSKey)
	return err == nil
}

// DefaultCertPaths returns where issued certs are stored.
func DefaultCertPaths() (cert, key string) {
	return filepath.Join(app.TLSDir(), "fullchain.pem"), filepath.Join(app.TLSDir(), "privkey.pem")
}
