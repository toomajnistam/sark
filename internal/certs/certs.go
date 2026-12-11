// Package certs obtains Let's Encrypt certificates with the ACME HTTP-01
// challenge using a short-lived standalone listener on port 80. If port 80
// is taken, the owning process is identified so the caller can stop it
// briefly and start it again afterwards.
package certs

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/acme"
)

// Port80Owner describes the process listening on :80.
type Port80Owner struct {
	PID     int
	Name    string
	Unit    string // systemd unit, if any
	Cmdline string
}

func (o Port80Owner) String() string {
	s := fmt.Sprintf("%s (pid %d)", o.Name, o.PID)
	if o.Unit != "" {
		s += " from " + o.Unit
	}
	return s
}

// Port80Free reports whether we can bind :80 right now.
func Port80Free() bool {
	l, err := net.Listen("tcp", ":80")
	if err != nil {
		return false
	}
	l.Close()
	return true
}

var ssUsers = regexp.MustCompile(`\("([^"]+)",pid=(\d+)`)

// FindPort80Owner uses `ss` and /proc to identify who holds port 80.
func FindPort80Owner() (*Port80Owner, error) {
	out, err := exec.Command("ss", "-Hltnp", "sport = :80").CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("ss: %v: %s", err, strings.TrimSpace(string(out)))
	}
	m := ssUsers.FindStringSubmatch(string(out))
	if m == nil {
		return nil, errors.New("port 80 is busy but the owning process could not be identified")
	}
	pid, _ := strconv.Atoi(m[2])
	o := &Port80Owner{PID: pid, Name: m[1]}
	if b, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid)); err == nil {
		o.Cmdline = strings.TrimSpace(strings.ReplaceAll(string(b), "\x00", " "))
	}
	if b, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid)); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			for _, part := range strings.Split(line, "/") {
				if strings.HasSuffix(part, ".service") {
					o.Unit = part
				}
			}
		}
	}
	return o, nil
}

// Result is an issued certificate.
type Result struct {
	CertPEM []byte
	KeyPEM  []byte
	NotAft  time.Time
}

// Options for Issue.
type Options struct {
	Domain     string
	Email      string
	AccountKey string // path; created if missing
	Staging    bool
	// OnPortReady is called right before binding :80 and must free it if
	// needed; the returned func is called as soon as the challenge is done.
	FreePort80 func() (restore func(), err error)
	Log        func(format string, a ...any)
}

// Issue runs the full ACME flow.
func Issue(ctx context.Context, o Options) (*Result, error) {
	logf := o.Log
	if logf == nil {
		logf = func(string, ...any) {}
	}
	acctKey, err := loadOrCreateKey(o.AccountKey)
	if err != nil {
		return nil, fmt.Errorf("account key: %w", err)
	}
	dir := acme.LetsEncryptURL
	if o.Staging {
		dir = "https://acme-staging-v02.api.letsencrypt.org/directory"
	}
	client := &acme.Client{Key: acctKey, DirectoryURL: dir}
	acct := &acme.Account{}
	if o.Email != "" {
		acct.Contact = []string{"mailto:" + o.Email}
	}
	logf("Registering ACME account…")
	if _, err := client.Register(ctx, acct, acme.AcceptTOS); err != nil && !errors.Is(err, acme.ErrAccountAlreadyExists) {
		return nil, fmt.Errorf("register: %w", err)
	}
	logf("Creating order for %s…", o.Domain)
	order, err := client.AuthorizeOrder(ctx, acme.DomainIDs(o.Domain))
	if err != nil {
		return nil, fmt.Errorf("order: %w", err)
	}

	type pending struct {
		authzURL string
		chal     *acme.Challenge
	}
	var todo []pending
	tokens := map[string]string{}
	for _, u := range order.AuthzURLs {
		z, err := client.GetAuthorization(ctx, u)
		if err != nil {
			return nil, err
		}
		if z.Status == acme.StatusValid {
			continue
		}
		var ch *acme.Challenge
		for _, c := range z.Challenges {
			if c.Type == "http-01" {
				ch = c
			}
		}
		if ch == nil {
			return nil, errors.New("no http-01 challenge offered")
		}
		resp, err := client.HTTP01ChallengeResponse(ch.Token)
		if err != nil {
			return nil, err
		}
		tokens[client.HTTP01ChallengePath(ch.Token)] = resp
		todo = append(todo, pending{u, ch})
	}

	if len(todo) > 0 {
		if err := runChallenges(ctx, o, logf, tokens, func(cctx context.Context) error {
			for _, p := range todo {
				if _, err := client.Accept(cctx, p.chal); err != nil {
					return fmt.Errorf("accept: %w", err)
				}
			}
			for _, p := range todo {
				if _, err := client.WaitAuthorization(cctx, p.authzURL); err != nil {
					return fmt.Errorf("authorization failed (is DNS for %s pointing to this server and port 80 open in the firewall?): %w", o.Domain, err)
				}
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}

	order, err = client.WaitOrder(ctx, order.URI)
	if err != nil {
		return nil, fmt.Errorf("order not ready: %w", err)
	}
	certKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: o.Domain}, DNSNames: []string{o.Domain}}, certKey)
	if err != nil {
		return nil, err
	}
	logf("Finalizing certificate…")
	ders, _, err := client.CreateCertFromOrder(ctx, order, csr, true)
	if err != nil {
		// Let's Encrypt can briefly answer 404 "Certificate not found" right
		// after issuing (the new certificate hasn't reached every server yet).
		// The order is still valid, so look it up again and fetch the cert.
		first := err
		for i := 0; i < 10 && err != nil; i++ {
			logf("Certificate not ready yet, retrying (%d/10)…", i+1)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(3 * time.Second):
			}
			wctx, cancel := context.WithTimeout(ctx, 60*time.Second)
			var o2 *acme.Order
			o2, err = client.WaitOrder(wctx, order.URI)
			cancel()
			if err != nil {
				continue
			}
			if o2.Status != acme.StatusValid || o2.CertURL == "" {
				err = fmt.Errorf("order is %s", o2.Status)
				continue
			}
			ders, err = client.FetchCert(ctx, o2.CertURL, true)
		}
		if err != nil {
			return nil, fmt.Errorf("finalize: %v (last try: %w)", first, err)
		}
	}
	var chain []byte
	for _, d := range ders {
		chain = append(chain, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: d})...)
	}
	kb, err := x509.MarshalECPrivateKey(certKey)
	if err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(ders[0])
	if err != nil {
		return nil, err
	}
	return &Result{CertPEM: chain, KeyPEM: pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), NotAft: leaf.NotAfter}, nil
}

// runChallenges frees port 80 (if needed), serves the tokens, runs fn with
// a ~60s budget, then always restores whatever was stopped.
func runChallenges(ctx context.Context, o Options, logf func(string, ...any), tokens map[string]string, fn func(context.Context) error) error {
	var restore func()
	if !Port80Free() {
		if o.FreePort80 == nil {
			return errors.New("port 80 is in use")
		}
		r, err := o.FreePort80()
		if err != nil {
			return err
		}
		restore = r
	}
	defer func() {
		if restore != nil {
			logf("Restarting the service that was using port 80…")
			restore()
		}
	}()
	var ln net.Listener
	var err error
	for i := 0; i < 20; i++ { // the stopped process may need a moment to release the port
		if ln, err = net.Listen("tcp", ":80"); err == nil {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if err != nil {
		return fmt.Errorf("cannot bind port 80: %w", err)
	}
	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if v, ok := tokens[r.URL.Path]; ok {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte(v))
			return
		}
		http.NotFound(w, r)
	})}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()
	logf("Serving HTTP-01 challenge on :80 (max 60s)…")
	cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	return fn(cctx)
}

func loadOrCreateKey(path string) (*ecdsa.PrivateKey, error) {
	if b, err := os.ReadFile(path); err == nil {
		blk, _ := pem.Decode(b)
		if blk == nil {
			return nil, errors.New("bad PEM")
		}
		return x509.ParseECPrivateKey(blk.Bytes)
	}
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	b, err := x509.MarshalECPrivateKey(k)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, err
	}
	return k, os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: b}), 0o600)
}

// Expiry returns the NotAfter of the first certificate in a PEM file.
func Expiry(certPath string) (time.Time, error) {
	b, err := os.ReadFile(certPath)
	if err != nil {
		return time.Time{}, err
	}
	blk, _ := pem.Decode(b)
	if blk == nil {
		return time.Time{}, errors.New("no PEM data")
	}
	c, err := x509.ParseCertificate(blk.Bytes)
	if err != nil {
		return time.Time{}, err
	}
	return c.NotAfter, nil
}
