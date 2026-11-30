package agent

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestAdminScriptsParse(t *testing.T) {
	cases := map[string][]map[string]any{
		"packages":       {{"action": "list_upgradable"}, {"action": "search", "names": []any{"curl"}}, {"action": "installed", "names": []any{"bash"}}, {"action": "install", "names": []any{"htop"}}, {"action": "remove", "names": "htop"}, {"action": "update"}, {"action": "upgrade"}},
		"docker":         {{"action": "ps"}, {"action": "images"}, {"action": "stats"}, {"action": "prune"}, {"action": "logs", "target": "web"}, {"action": "inspect", "target": "web"}, {"action": "restart", "target": "web"}, {"action": "compose_up", "dir": "/srv/app"}, {"action": "compose_logs", "dir": "/srv/app"}},
		"web_server":     {{"action": "detect"}, {"action": "test"}, {"action": "reload"}, {"action": "sites"}, {"action": "cert_list"}, {"action": "cert_renew"}, {"action": "cert_issue", "domain": "a.example.com www.example.com", "email": "me@example.com"}},
		"firewall":       {{"action": "status"}, {"action": "enable"}, {"action": "allow", "port": "443", "proto": "tcp"}, {"action": "allow", "port": "5432", "from": "10.0.0.0/8", "proto": "tcp"}, {"action": "delete", "port": "OpenSSH"}},
		"scheduled_jobs": {{"action": "list"}, {"action": "add", "name": "bk", "schedule": "0 3 * * *", "command": "echo 'hi' > /tmp/x"}, {"action": "remove", "name": "bk"}},
		"backup":         {{"action": "files", "source": "/var/www"}, {"action": "mysql"}, {"action": "postgres", "database": "app"}, {"action": "list"}, {"action": "prune", "keep": 3.0}},
		"disk_cleanup":   {{"action": "report"}, {"action": "apt_clean"}, {"action": "journal_vacuum"}, {"action": "old_logs"}, {"action": "docker_prune"}},
		"users":          {{"action": "list"}, {"action": "sshd_status"}, {"action": "add", "user": "deploy", "sudo": true}, {"action": "keys", "user": "deploy"}, {"action": "add_key", "user": "deploy", "key": "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIA me@laptop"}, {"action": "remove_key", "user": "deploy", "match": "me@laptop"}},
	}
	for name, list := range cases {
		for _, a := range list {
			cmd, _, err := adminSpecs[name].build(a)
			if err != nil {
				t.Fatalf("%s %v: %v", name, a, err)
			}
			if out, err := exec.Command("bash", "-n", "-c", cmd).CombinedOutput(); err != nil {
				t.Errorf("%s %v: syntax: %v %s\n%s", name, a, err, out, cmd)
			}
		}
	}
}

func TestAdminRejectsBadInput(t *testing.T) {
	bad := map[string]map[string]any{
		"packages":       {"action": "install", "names": []any{"x; rm -rf /"}},
		"docker":         {"action": "logs", "target": "$(id)"},
		"web_server":     {"action": "cert_issue", "domain": "a.com;id"},
		"firewall":       {"action": "allow", "port": "22; id"},
		"scheduled_jobs": {"action": "add", "name": "x", "schedule": "bad", "command": "id"},
		"users":          {"action": "add", "user": "Root;id"},
	}
	for n, a := range bad {
		if _, _, err := adminSpecs[n].build(a); err == nil {
			t.Errorf("%s accepted %v", n, a)
		}
	}
}

func TestAdminReadOnlyRun(t *testing.T) {
	for _, c := range []struct {
		n string
		a map[string]any
	}{{"disk_cleanup", map[string]any{"action": "report", "path": "/tmp"}}, {"users", map[string]any{"action": "list"}}, {"scheduled_jobs", map[string]any{"action": "list"}}} {
		cmd, _, _ := adminSpecs[c.n].build(c.a)
		out, _ := exec.Command("bash", "-c", cmd).CombinedOutput()
		if len(strings.TrimSpace(string(out))) == 0 {
			t.Errorf("%s: empty output", c.n)
		}
		t.Logf("%s:\n%s", c.n, out)
	}
}

func TestProtectedLocal(t *testing.T) {
	a := &Agent{}
	if err := a.protectedLocal(LocalServerName, "systemctl stop sark"); err == nil {
		t.Error("stop sark allowed")
	}
	if err := a.protectedLocal("other", "systemctl stop sark"); err != nil {
		t.Error("remote blocked")
	}
}

func TestArchiveRoundTrip(t *testing.T) {
	for _, kind := range []string{"zip", "tar.gz", "tar"} {
		d := t.TempDir()
		src := d + "/src"
		os.MkdirAll(src+"/sub", 0o755)
		os.WriteFile(src+"/a.txt", []byte("hello"), 0o644)
		os.WriteFile(src+"/sub/b.bin", []byte{0, 1, 2, 255}, 0o644)
		arc := d + "/out." + kind
		n, err := createArchive(context.Background(), kind, arc, []string{src})
		if err != nil || n < 2 {
			t.Fatalf("%s create: %d %v", kind, n, err)
		}
		c := newConfine([]string{d}, d)
		m, err := extractArchive(context.Background(), kind, arc, d+"/x", c)
		if err != nil || m < 2 {
			t.Fatalf("%s extract: %d %v", kind, m, err)
		}
		if l, err := listArchive(kind, arc); err != nil || !strings.Contains(l, "b.bin") {
			t.Fatalf("%s list: %v %s", kind, err, l)
		}
	}
}
