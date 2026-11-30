package cli

import (
	"bufio"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/crypto/ssh"

	"github.com/toomajnistam/sark/internal/agent"
	"github.com/toomajnistam/sark/internal/app"
	"github.com/toomajnistam/sark/internal/config"
	"github.com/toomajnistam/sark/internal/secret"
	"github.com/toomajnistam/sark/internal/store"
)

// Full access to this server: the agent reaches the machine it runs on as
// root over SSH to localhost, with a key that only works from 127.0.0.1.
// It is opt-in and can only be switched on here, as root.

var localKeyTag = app.Name + "-this-server"

func menuThisServer(cfg *config.Config) error {
	st, err := store.Open(cfg.DataDir)
	if err != nil {
		return err
	}
	defer func() {
		st.Close()
		fixDataOwner(cfg)
	}()
	if s, err := st.GetServerByName(agent.LocalServerName); err == nil {
		okf("Full access to this server is ON (the agent sees it as %q).", agent.LocalServerName)
		if !askYes("Turn it off and remove the key?", false) {
			return nil
		}
		if err := st.DeleteServer(s.ID); err != nil {
			return err
		}
		if err := removeRootKey(); err != nil {
			return err
		}
		okf("Turned off. The agent can no longer act on this server as root.")
		return nil
	}
	infof("This lets the agent manage THIS server as root: packages, services, Docker, firewall, files, backups.")
	infof(app.Name + "'s own config, data, binary and service stay protected, but a model mistake or a malicious web page")
	infof("read by the agent could still damage the server. Use it only on a server dedicated to this work.")
	if !askYes("Give the agent full root access to this server?", false) {
		return nil
	}
	if out, _ := exec.Command("sshd", "-T").Output(); strings.Contains(string(out), "permitrootlogin no") {
		errf("sshd has PermitRootLogin no; set it to prohibit-password (key only) and restart ssh first.")
		return nil
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	blk, err := ssh.MarshalPrivateKey(priv, localKeyTag)
	if err != nil {
		return err
	}
	sp, err := ssh.NewPublicKey(pub)
	if err != nil {
		return err
	}
	line := `from="127.0.0.1,::1" ` + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sp))) + " " + localKeyTag
	if err := os.MkdirAll("/root/.ssh", 0o700); err != nil {
		return err
	}
	_ = removeRootKey()
	f, err := os.OpenFile("/root/.ssh/authorized_keys", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(f, line)
	f.Close()
	if err != nil {
		return err
	}
	box, err := secret.Load(app.KeyFile())
	if err != nil {
		return err
	}
	enc, err := box.Encrypt(string(pem.EncodeToMemory(blk)))
	if err != nil {
		return err
	}
	s := store.Server{Name: agent.LocalServerName, Host: "127.0.0.1", Port: sshdPort(), Username: "root", AuthType: "key", SecretEnc: enc, FullAccess: true}
	if err := st.SaveServer(&s); err != nil {
		return err
	}
	okf("Done. In chats the agent can now use the server %q (no approvals needed on it).", agent.LocalServerName)
	return nil
}

func sshdPort() int {
	out, _ := exec.Command("sshd", "-T").Output()
	for _, l := range strings.Split(string(out), "\n") {
		if p, ok := strings.CutPrefix(l, "port "); ok {
			if n, err := strconv.Atoi(strings.TrimSpace(p)); err == nil {
				return n
			}
		}
	}
	return 22
}

func removeRootKey() error {
	p := "/root/.ssh/authorized_keys"
	f, err := os.Open(p)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var keep []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		if !strings.HasSuffix(strings.TrimSpace(sc.Text()), " "+localKeyTag) {
			keep = append(keep, sc.Text())
		}
	}
	f.Close()
	out := strings.Join(keep, "\n")
	if out != "" {
		out += "\n"
	}
	return os.WriteFile(p, []byte(out), 0o600)
}

// fixDataOwner gives database files touched by root back to the service user.
func fixDataOwner(cfg *config.Config) {
	u, err := user.Lookup(cfg.RunAsUser)
	if err != nil {
		return
	}
	uid, _ := strconv.Atoi(u.Uid)
	gid, _ := strconv.Atoi(u.Gid)
	m, _ := filepath.Glob(filepath.Join(cfg.DataDir, "data.db*"))
	for _, f := range m {
		_ = os.Chown(f, uid, gid)
	}
}
