package sshx

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// testServer runs exec requests through bash, enough to test transfers.
func testServer(t *testing.T) int {
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	hk, _ := ssh.NewSignerFromKey(priv)
	cfg := &ssh.ServerConfig{PasswordCallback: func(c ssh.ConnMetadata, p []byte) (*ssh.Permissions, error) { return nil, nil }}
	cfg.AddHostKey(hk)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				_, chans, reqs, err := ssh.NewServerConn(c, cfg)
				if err != nil {
					return
				}
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					ch, rq, _ := nc.Accept()
					go func() {
						for r := range rq {
							if r.Type != "exec" {
								r.Reply(false, nil)
								continue
							}
							n := binary.BigEndian.Uint32(r.Payload[:4])
							cmd := exec.Command("bash", "-c", string(r.Payload[4:4+n]))
							cmd.Stdin, cmd.Stdout, cmd.Stderr = ch, ch, ch.Stderr()
							r.Reply(true, nil)
							code := 0
							if err := cmd.Run(); err != nil {
								code = 1
								if ee, ok := err.(*exec.ExitError); ok {
									code = ee.ExitCode()
								}
							}
							ch.SendRequest("exit-status", false, binary.BigEndian.AppendUint32(nil, uint32(code)))
							ch.Close()
						}
					}()
				}
			}()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

func TestStreamTransfer(t *testing.T) {
	port := testServer(t)
	p := NewPool(nil)
	tg := Target{ID: 1, Host: "127.0.0.1", Port: port, User: "x", AuthType: "password", Secret: "x"}
	data := make([]byte, 5<<20)
	rand.Read(data)
	dst := t.TempDir() + "/d/up.bin"
	q := Quote(dst)
	code, se, err := p.Stream(context.Background(), tg, "mkdir -p -- \"$(dirname -- "+q+")\" && cat > "+q, bytes.NewReader(data), nil, time.Minute)
	if err != nil || code != 0 {
		t.Fatalf("upload: %d %s %v", code, se, err)
	}
	got, _ := os.ReadFile(dst)
	if !bytes.Equal(got, data) {
		t.Fatalf("upload mismatch: %d bytes", len(got))
	}
	var buf bytes.Buffer
	code, _, err = p.Stream(context.Background(), tg, "cat -- "+q, nil, &buf, time.Minute)
	if err != nil || code != 0 || !bytes.Equal(buf.Bytes(), data) {
		t.Fatalf("download: %d %v %d", code, err, buf.Len())
	}
	code, _, _ = p.Stream(context.Background(), tg, "exit 7", nil, io.Discard, time.Minute)
	if code != 7 {
		t.Fatalf("exit code %s", strconv.Itoa(code))
	}
}
