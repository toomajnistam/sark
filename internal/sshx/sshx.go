// Package sshx runs commands and transfers files on remote servers over SSH.
package sshx

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

// Target describes how to reach a server (secrets already decrypted).
type Target struct {
	ID         int64
	Host       string
	Port       int
	User       string
	AuthType   string // password | key
	Secret     string // password or PEM private key
	Passphrase string
	HostKey    string // base64 marshaled key; empty = trust on first use
}

// HostKeyLearned is called when a host key is seen for the first time.
type HostKeyLearned func(id int64, key string)

// Pool caches SSH clients per server id.
type Pool struct {
	mu      sync.Mutex
	clients map[int64]*ssh.Client
	OnLearn HostKeyLearned
}

// NewPool creates a pool.
func NewPool(onLearn HostKeyLearned) *Pool {
	return &Pool{clients: map[int64]*ssh.Client{}, OnLearn: onLearn}
}

func (p *Pool) dial(ctx context.Context, t Target) (*ssh.Client, error) {
	var auth []ssh.AuthMethod
	switch t.AuthType {
	case "key":
		var signer ssh.Signer
		var err error
		if t.Passphrase != "" {
			signer, err = ssh.ParsePrivateKeyWithPassphrase([]byte(t.Secret), []byte(t.Passphrase))
		} else {
			signer, err = ssh.ParsePrivateKey([]byte(t.Secret))
		}
		if err != nil {
			return nil, fmt.Errorf("parse private key: %w", err)
		}
		auth = append(auth, ssh.PublicKeys(signer))
	default:
		pw := t.Secret
		auth = append(auth, ssh.Password(pw),
			ssh.KeyboardInteractive(func(_, _ string, qs []string, _ []bool) ([]string, error) {
				ans := make([]string, len(qs))
				for i := range ans {
					ans[i] = pw
				}
				return ans, nil
			}))
	}
	expected := t.HostKey
	cfg := &ssh.ClientConfig{
		User:    t.User,
		Auth:    auth,
		Timeout: 30 * time.Second,
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			got := base64.StdEncoding.EncodeToString(key.Marshal())
			if expected == "" {
				if p.OnLearn != nil {
					p.OnLearn(t.ID, got)
				}
				return nil
			}
			if got != expected {
				return errors.New("host key mismatch: the server's key changed (possible MITM). Clear the stored host key in settings if this is expected")
			}
			return nil
		},
	}
	port := t.Port
	if port == 0 {
		port = 22
	}
	addr := net.JoinHostPort(t.Host, fmt.Sprint(port))
	d := net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	c, chans, reqs, err := ssh.NewClientConn(conn, addr, cfg)
	if err != nil {
		conn.Close()
		return nil, err
	}
	return ssh.NewClient(c, chans, reqs), nil
}

func (p *Pool) client(ctx context.Context, t Target) (*ssh.Client, error) {
	p.mu.Lock()
	c := p.clients[t.ID]
	p.mu.Unlock()
	if c != nil {
		if _, _, err := c.SendRequest("keepalive@openssh.com", true, nil); err == nil {
			return c, nil
		}
		c.Close()
	}
	c, err := p.dial(ctx, t)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	p.clients[t.ID] = c
	p.mu.Unlock()
	return c, nil
}

// Forget drops a cached client (after settings change).
func (p *Pool) Forget(id int64) {
	p.mu.Lock()
	if c := p.clients[id]; c != nil {
		c.Close()
	}
	delete(p.clients, id)
	p.mu.Unlock()
}

// Result of a remote command.
type Result struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// Exec runs a command with optional stdin; ctx cancel or timeout kills it.
func (p *Pool) Exec(ctx context.Context, t Target, cmd string, stdin io.Reader, timeout time.Duration) (Result, error) {
	var res Result
	c, err := p.client(ctx, t)
	if err != nil {
		return res, err
	}
	sess, err := c.NewSession()
	if err != nil {
		p.Forget(t.ID)
		return res, err
	}
	defer sess.Close()
	var so, se limitedBuf
	so.max, se.max = 1<<20, 256<<10
	sess.Stdout, sess.Stderr = &so, &se
	if stdin != nil {
		sess.Stdin = stdin
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	done := make(chan error, 1)
	go func() { done <- sess.Run(cmd) }()
	select {
	case err = <-done:
	case <-ctx.Done():
		_ = sess.Signal(ssh.SIGKILL)
		sess.Close()
		res.Stdout, res.Stderr, res.ExitCode = so.String(), se.String(), -1
		return res, ctx.Err()
	}
	res.Stdout, res.Stderr = so.String(), se.String()
	var ee *ssh.ExitError
	if errors.As(err, &ee) {
		res.ExitCode = ee.ExitStatus()
		return res, nil
	}
	if err != nil {
		return res, err
	}
	return res, nil
}

// Quote single-quotes a string for POSIX sh.
func Quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// ReadFile reads a remote file via cat (max 2 MiB).
func (p *Pool) ReadFile(ctx context.Context, t Target, path string) (string, error) {
	r, err := p.Exec(ctx, t, "head -c 2097152 -- "+Quote(path), nil, 2*time.Minute)
	if err != nil {
		return "", err
	}
	if r.ExitCode != 0 {
		return "", fmt.Errorf("read failed (exit %d): %s", r.ExitCode, strings.TrimSpace(r.Stderr))
	}
	return r.Stdout, nil
}

// WriteFile writes a remote file via stdin, creating parent dirs.
func (p *Pool) WriteFile(ctx context.Context, t Target, path, content string) error {
	q := Quote(path)
	cmd := "mkdir -p -- \"$(dirname -- " + q + ")\" && cat > " + q
	r, err := p.Exec(ctx, t, cmd, strings.NewReader(content), 5*time.Minute)
	if err != nil {
		return err
	}
	if r.ExitCode != 0 {
		return fmt.Errorf("write failed (exit %d): %s", r.ExitCode, strings.TrimSpace(r.Stderr))
	}
	return nil
}

type limitedBuf struct {
	bytes.Buffer
	max       int
	truncated bool
}

func (l *limitedBuf) Write(b []byte) (int, error) {
	n := len(b)
	if room := l.max - l.Buffer.Len(); room < len(b) {
		if room > 0 {
			l.Buffer.Write(b[:room])
		}
		l.truncated = true
		return n, nil
	}
	l.Buffer.Write(b)
	return n, nil
}

func (l *limitedBuf) String() string {
	s := l.Buffer.String()
	if l.truncated {
		s += "\n…[output truncated]"
	}
	return s
}

// Stream runs a command with stdin and/or stdout attached to the given
// reader/writer without size limits (for binary transfers).
func (p *Pool) Stream(ctx context.Context, t Target, cmd string, stdin io.Reader, stdout io.Writer, timeout time.Duration) (exit int, stderr string, err error) {
	c, err := p.client(ctx, t)
	if err != nil {
		return -1, "", err
	}
	sess, err := c.NewSession()
	if err != nil {
		p.Forget(t.ID)
		return -1, "", err
	}
	defer sess.Close()
	var se limitedBuf
	se.max = 64 << 10
	sess.Stderr = &se
	if stdin != nil {
		sess.Stdin = stdin
	}
	if stdout != nil {
		sess.Stdout = stdout
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	done := make(chan error, 1)
	go func() { done <- sess.Run(cmd) }()
	select {
	case err = <-done:
	case <-ctx.Done():
		_ = sess.Signal(ssh.SIGKILL)
		sess.Close()
		return -1, se.String(), ctx.Err()
	}
	var ee *ssh.ExitError
	if errors.As(err, &ee) {
		return ee.ExitStatus(), se.String(), nil
	}
	if err != nil {
		return -1, se.String(), err
	}
	return 0, se.String(), nil
}
