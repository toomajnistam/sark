// Package app holds the application identity. The name lives here only;
// release builds may override Name, Repo and Version via -ldflags -X.
package app

import (
	"os"
	"path/filepath"
)

var (
	// Name is the binary, command, systemd unit, system user and directory name.
	Name = "sark"
	// Repo is the GitHub "owner/repo" used for self-update.
	Repo = "toomajnistam/sark"
	// Version is injected at build time.
	Version = "dev"
)

// ConfigDir returns /etc/<name>, or $<NAME>_CONFIG_DIR when set (dev use).
func ConfigDir() string {
	if v := os.Getenv(envPrefix() + "_CONFIG_DIR"); v != "" {
		return v
	}
	return filepath.Join("/etc", Name)
}

// DataDir returns /var/lib/<name>, or $<NAME>_DATA_DIR when set.
func DataDir() string {
	if v := os.Getenv(envPrefix() + "_DATA_DIR"); v != "" {
		return v
	}
	return filepath.Join("/var/lib", Name)
}

// ConfigFile is the bootstrap config JSON path.
func ConfigFile() string { return filepath.Join(ConfigDir(), "config.json") }

// KeyFile is the AES-256 key used for encrypting secrets at rest.
func KeyFile() string { return filepath.Join(ConfigDir(), "secret.key") }

// TLSDir holds issued certificates.
func TLSDir() string { return filepath.Join(ConfigDir(), "tls") }

// BinPath is where the installed binary lives.
func BinPath() string { return filepath.Join("/usr/local/bin", Name) }

// UnitName is the systemd service unit.
func UnitName() string { return Name + ".service" }

// UnitPath is the systemd unit file location.
func UnitPath() string { return filepath.Join("/etc/systemd/system", UnitName()) }

func envPrefix() string {
	b := []byte(Name)
	for i, c := range b {
		switch {
		case c >= 'a' && c <= 'z':
			b[i] = c - 32
		case (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9'):
		default:
			b[i] = '_'
		}
	}
	return string(b)
}
