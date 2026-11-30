package agent

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/toomajnistam/sark/internal/app"
	"github.com/toomajnistam/sark/internal/llm"
	"github.com/toomajnistam/sark/internal/sshx"
)

// Server-administration tools. Each one turns a small, validated set of
// arguments into one shell script that runs on the chosen server, so the model
// spends one call instead of many trial commands.

const sudoPfx = `SUDO=$( [ "$(id -u)" = 0 ] || echo "sudo -n" ); `

var (
	reName   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9@._+:-]*$`)
	reDomain = regexp.MustCompile(`^[A-Za-z0-9*][A-Za-z0-9.-]*\.[A-Za-z]{2,}$`)
	reUser   = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	reCron   = regexp.MustCompile(`^(@(reboot|hourly|daily|weekly|monthly|yearly)|(\S+\s+){4}\S+)$`)
	rePort   = regexp.MustCompile(`^[0-9]{1,5}(:[0-9]{1,5})?$`)
)

type adminSpec struct {
	def      llm.ToolDef
	readOnly map[string]bool // actions that change nothing
	build    func(args map[string]any) (string, time.Duration, error)
}

func ro(a ...string) map[string]bool {
	m := map[string]bool{}
	for _, s := range a {
		m[s] = true
	}
	return m
}

func names(args map[string]any, key string) ([]string, error) {
	var out []string
	switch v := args[key].(type) {
	case []any:
		for _, x := range v {
			s := fmt.Sprint(x)
			if !reName.MatchString(s) {
				return nil, fmt.Errorf("invalid name %q", s)
			}
			out = append(out, s)
		}
	case string:
		for _, s := range strings.Fields(v) {
			if !reName.MatchString(s) {
				return nil, fmt.Errorf("invalid name %q", s)
			}
			out = append(out, s)
		}
	}
	return out, nil
}

func need(args map[string]any, key string, re *regexp.Regexp) (string, error) {
	v := strings.TrimSpace(str(args, key))
	if v == "" {
		return "", fmt.Errorf("%s is required", key)
	}
	if re != nil && !re.MatchString(v) {
		return "", fmt.Errorf("invalid %s %q", key, v)
	}
	return v, nil
}

var adminSpecs = map[string]adminSpec{}

func init() {
	srv := `"server":{"type":"string"}`

	adminSpecs["packages"] = adminSpec{
		def: llm.ToolDef{Name: "packages", Description: "apt packages on a Debian/Ubuntu server: list_upgradable, search, installed (is a package installed), install, remove, update (refresh lists), upgrade (all).",
			Schema: schema(`{"type":"object","properties":{` + srv + `,"action":{"type":"string","enum":["list_upgradable","search","installed","install","remove","update","upgrade"]},"names":{"type":"array","items":{"type":"string"}}},"required":["server","action"]}`)},
		readOnly: ro("list_upgradable", "search", "installed"),
		build: func(a map[string]any) (string, time.Duration, error) {
			ns, err := names(a, "names")
			if err != nil {
				return "", 0, err
			}
			q := strings.Join(ns, " ")
			env := sudoPfx + "export DEBIAN_FRONTEND=noninteractive; "
			apt := `$SUDO env DEBIAN_FRONTEND=noninteractive apt-get -y -o Dpkg::Options::=--force-confold `
			switch str(a, "action") {
			case "list_upgradable":
				return "apt list --upgradable 2>/dev/null | tail -n +2 | head -200", time.Minute, nil
			case "search":
				if q == "" {
					return "", 0, errors.New("names is required")
				}
				return "apt-cache search --names-only " + q + " | head -50", time.Minute, nil
			case "installed":
				return "dpkg-query -W -f='${Package} ${Version} ${Status}\\n' " + q + " 2>&1", time.Minute, nil
			case "install", "remove":
				if q == "" {
					return "", 0, errors.New("names is required")
				}
				return env + apt + str(a, "action") + " " + q + " 2>&1 | tail -40", 30 * time.Minute, nil
			case "update":
				return env + "$SUDO apt-get update 2>&1 | tail -20", 10 * time.Minute, nil
			case "upgrade":
				return env + "$SUDO apt-get update -q 2>&1 | tail -3; " + apt + "upgrade 2>&1 | tail -40; [ -f /var/run/reboot-required ] && echo 'NOTE: reboot required'", time.Hour, nil
			}
			return "", 0, errors.New("unknown action")
		},
	}

	adminSpecs["docker"] = adminSpec{
		def: llm.ToolDef{Name: "docker", Description: "Docker and Docker Compose on a server. Actions: ps, images, stats, logs, inspect, start, stop, restart, rm, pull (image), compose_ps, compose_up, compose_down, compose_pull, compose_logs, prune (unused images, stopped containers, build cache). target = container or image; dir = folder with the compose file.",
			Schema: schema(`{"type":"object","properties":{` + srv + `,"action":{"type":"string","enum":["ps","images","stats","logs","inspect","start","stop","restart","rm","pull","compose_ps","compose_up","compose_down","compose_pull","compose_logs","prune"]},"target":{"type":"string"},"dir":{"type":"string"},"lines":{"type":"integer"}},"required":["server","action"]}`)},
		readOnly: ro("ps", "images", "stats", "logs", "inspect", "compose_ps", "compose_logs"),
		build: func(a map[string]any) (string, time.Duration, error) {
			d := sudoPfx + `D="$SUDO docker"; `
			n := strconv.Itoa(min(max(intArg(a, "lines", 100), 1), 2000))
			act := str(a, "action")
			tgt := str(a, "target")
			if strings.HasPrefix(act, "compose_") {
				dir, err := need(a, "dir", nil)
				if err != nil {
					return "", 0, err
				}
				c := d + "cd " + sshx.Quote(dir) + " || exit 1; if $D compose version >/dev/null 2>&1; then C=\"$D compose\"; else C=\"$SUDO docker-compose\"; fi; "
				switch act {
				case "compose_ps":
					return c + "$C ps 2>&1", time.Minute, nil
				case "compose_up":
					return c + "$C up -d --remove-orphans 2>&1 | tail -40; $C ps 2>&1", 30 * time.Minute, nil
				case "compose_down":
					return c + "$C down 2>&1 | tail -40", 10 * time.Minute, nil
				case "compose_pull":
					return c + "$C pull 2>&1 | tail -40", 30 * time.Minute, nil
				case "compose_logs":
					return c + "$C logs --no-color --tail " + n + " 2>&1", 2 * time.Minute, nil
				}
			}
			switch act {
			case "ps":
				return d + `$D ps -a --format 'table {{.Names}}\t{{.Image}}\t{{.Status}}\t{{.Ports}}' 2>&1`, time.Minute, nil
			case "images":
				return d + `$D images --format 'table {{.Repository}}:{{.Tag}}\t{{.Size}}\t{{.CreatedSince}}' 2>&1; $D system df 2>&1`, time.Minute, nil
			case "stats":
				return d + `$D stats --no-stream --format 'table {{.Name}}\t{{.CPUPerc}}\t{{.MemUsage}}\t{{.NetIO}}' 2>&1`, time.Minute, nil
			case "prune":
				return d + "$D system prune -af 2>&1 | tail -5; $D builder prune -af 2>&1 | tail -2; $D system df 2>&1", 30 * time.Minute, nil
			}
			if !reName.MatchString(tgt) {
				return "", 0, errors.New("target (container or image) is required")
			}
			q := sshx.Quote(tgt)
			switch act {
			case "logs":
				return d + "$D logs --tail " + n + " " + q + " 2>&1", 2 * time.Minute, nil
			case "inspect":
				return d + `$D inspect --format '{{.Name}} {{.State.Status}} restarts={{.RestartCount}} image={{.Config.Image}} ports={{json .NetworkSettings.Ports}} mounts={{range .Mounts}}{{.Source}}->{{.Destination}} {{end}}' ` + q + " 2>&1", time.Minute, nil
			case "start", "stop", "restart", "rm", "pull":
				return d + "$D " + act + " " + q + " 2>&1", 15 * time.Minute, nil
			}
			return "", 0, errors.New("unknown action")
		},
	}

	adminSpecs["web_server"] = adminSpec{
		def: llm.ToolDef{Name: "web_server", Description: "nginx / Apache / Caddy and HTTPS certificates. Actions: detect (which web server, sites, certificates), test (config syntax), reload (test, then reload only if valid), sites (enabled sites and server_names), cert_list, cert_issue (Let's Encrypt via certbot for domain; installs certbot if missing), cert_renew (renew all due).",
			Schema: schema(`{"type":"object","properties":{` + srv + `,"action":{"type":"string","enum":["detect","test","reload","sites","cert_list","cert_issue","cert_renew"]},"domain":{"type":"string","description":"cert_issue: one domain or several separated by spaces"},"email":{"type":"string"}},"required":["server","action"]}`)},
		readOnly: ro("detect", "test", "sites", "cert_list"),
		build: func(a map[string]any) (string, time.Duration, error) {
			det := sudoPfx + `W=; for w in nginx apache2 httpd caddy; do systemctl is-active --quiet $w 2>/dev/null && W=$w && break; done; [ -z "$W" ] && for w in nginx apache2 caddy; do command -v $w >/dev/null && W=$w && break; done; `
			test := `case $W in nginx) $SUDO nginx -t 2>&1;; apache2|httpd) $SUDO apachectl configtest 2>&1;; caddy) $SUDO caddy validate --config /etc/caddy/Caddyfile 2>&1;; *) echo "no web server found"; false;; esac`
			switch str(a, "action") {
			case "detect":
				return det + `echo "web server: ${W:-none}"; ` + test + `; echo; $SUDO ss -ltnp 2>/dev/null | grep -E ':(80|443) ' ; command -v certbot >/dev/null && $SUDO certbot certificates 2>/dev/null | grep -E 'Certificate Name|Domains|Expiry'`, time.Minute, nil
			case "test":
				return det + test, time.Minute, nil
			case "reload":
				return det + `if ` + test + `; then $SUDO systemctl reload $W 2>&1 && echo "reloaded $W"; else echo "config invalid; not reloaded"; fi`, 2 * time.Minute, nil
			case "sites":
				return det + `case $W in nginx) for f in /etc/nginx/sites-enabled/* /etc/nginx/conf.d/*.conf; do [ -e "$f" ] && echo "== $f" && grep -hE '^\s*(server_name|listen|root|proxy_pass)' "$f"; done;; apache2) $SUDO apachectl -S 2>&1;; caddy) cat /etc/caddy/Caddyfile;; esac`, time.Minute, nil
			case "cert_list":
				return sudoPfx + `command -v certbot >/dev/null || { echo "certbot not installed"; exit 0; }; $SUDO certbot certificates 2>&1`, 2 * time.Minute, nil
			case "cert_renew":
				return sudoPfx + `$SUDO certbot renew --non-interactive 2>&1 | tail -30`, 15 * time.Minute, nil
			case "cert_issue":
				var ds []string
				for _, d := range strings.Fields(str(a, "domain")) {
					if !reDomain.MatchString(d) {
						return "", 0, fmt.Errorf("invalid domain %q", d)
					}
					ds = append(ds, "-d "+d)
				}
				if len(ds) == 0 {
					return "", 0, errors.New("domain is required")
				}
				em := "--register-unsafely-without-email"
				if e := str(a, "email"); e != "" {
					if !strings.Contains(e, "@") || strings.ContainsAny(e, " '\"`$;") {
						return "", 0, errors.New("invalid email")
					}
					em = "-m " + e + " --agree-tos"
				} else {
					em += " --agree-tos"
				}
				plug := `case $W in nginx) P="--nginx"; PK=python3-certbot-nginx;; apache2) P="--apache"; PK=python3-certbot-apache;; caddy) echo "Caddy gets certificates by itself; just add the domain to the Caddyfile and reload"; exit 0;; *) P="--standalone"; PK=;; esac; `
				inst := `command -v certbot >/dev/null && { [ -z "$PK" ] || dpkg -s $PK >/dev/null 2>&1; } || { $SUDO env DEBIAN_FRONTEND=noninteractive apt-get install -y certbot $PK 2>&1 | tail -3; }; `
				return det + plug + inst + `$SUDO certbot $P --non-interactive --redirect ` + em + " " + strings.Join(ds, " ") + ` 2>&1 | tail -30`, 15 * time.Minute, nil
			}
			return "", 0, errors.New("unknown action")
		},
	}

	adminSpecs["firewall"] = adminSpec{
		def: llm.ToolDef{Name: "firewall", Description: "ufw firewall. Actions: status, allow, deny, delete (removes the matching allow/deny rule), enable (always keeps SSH allowed first), disable. port: 80, 443, 8000:8100, or a service name like OpenSSH; from: optional source IP/CIDR.",
			Schema: schema(`{"type":"object","properties":{` + srv + `,"action":{"type":"string","enum":["status","allow","deny","delete","enable","disable"]},"port":{"type":"string"},"proto":{"type":"string","enum":["tcp","udp","any"]},"from":{"type":"string"}},"required":["server","action"]}`)},
		readOnly: ro("status"),
		build: func(a map[string]any) (string, time.Duration, error) {
			u := sudoPfx + `command -v ufw >/dev/null || { echo "ufw is not installed (packages install ufw)"; exit 1; }; `
			act := str(a, "action")
			switch act {
			case "status":
				return u + "$SUDO ufw status verbose 2>&1", time.Minute, nil
			case "enable":
				return u + `SP=$(ss -ltnp 2>/dev/null | awk '/sshd/{split($4,a,":"); print a[length(a)]; exit}'); $SUDO ufw allow ${SP:-22}/tcp >/dev/null; $SUDO ufw --force enable 2>&1; $SUDO ufw status 2>&1`, time.Minute, nil
			case "disable":
				return u + "$SUDO ufw disable 2>&1", time.Minute, nil
			}
			p := strings.TrimSpace(str(a, "port"))
			if !rePort.MatchString(p) && !reName.MatchString(p) {
				return "", 0, errors.New("port is required (e.g. 443, 8000:8100, OpenSSH)")
			}
			rule := p
			if pr := str(a, "proto"); rePort.MatchString(p) && (pr == "tcp" || pr == "udp") {
				rule = p + "/" + pr
			}
			if f := str(a, "from"); f != "" {
				if net.ParseIP(f) == nil {
					if _, _, err := net.ParseCIDR(f); err != nil {
						return "", 0, errors.New("invalid from address")
					}
				}
				pr := str(a, "proto")
				if pr != "tcp" && pr != "udp" {
					pr = "any"
				}
				pp := strings.ReplaceAll(p, ":", ":")
				rule = "from " + f + " to any port " + pp
				if pr != "any" {
					rule += " proto " + pr
				}
			}
			switch act {
			case "allow", "deny":
				return u + "$SUDO ufw " + act + " " + rule + " 2>&1", time.Minute, nil
			case "delete":
				return u + "$SUDO ufw delete allow " + rule + " 2>&1 || $SUDO ufw delete deny " + rule + " 2>&1", time.Minute, nil
			}
			return "", 0, errors.New("unknown action")
		},
	}

	adminSpecs["scheduled_jobs"] = adminSpec{
		def: llm.ToolDef{Name: "scheduled_jobs", Description: "Cron jobs and systemd timers on a server. Actions: list (crontab of user + /etc/cron.d + timers), add (schedule like '0 3 * * *' or @daily, command; tagged with a name), remove (by name).",
			Schema: schema(`{"type":"object","properties":{` + srv + `,"action":{"type":"string","enum":["list","add","remove"]},"name":{"type":"string","description":"short id for the job"},"schedule":{"type":"string"},"command":{"type":"string"},"user":{"type":"string","description":"crontab owner (default: the SSH user)"}},"required":["server","action"]}`)},
		readOnly: ro("list"),
		build: func(a map[string]any) (string, time.Duration, error) {
			ct := sudoPfx + "CT=crontab; "
			if u := str(a, "user"); u != "" {
				if !reUser.MatchString(u) {
					return "", 0, errors.New("invalid user")
				}
				ct = sudoPfx + "CT=\"$SUDO crontab -u " + u + "\"; "
			}
			switch str(a, "action") {
			case "list":
				return ct + `echo "== crontab"; $CT -l 2>&1; echo "== /etc/cron.d"; for f in /etc/cron.d/*; do [ -f "$f" ] && echo "-- $f" && grep -vE '^\s*(#|$)' "$f"; done; echo "== timers"; systemctl list-timers --all --no-pager 2>&1 | head -40`, time.Minute, nil
			case "add":
				nm, err := need(a, "name", reName)
				if err != nil {
					return "", 0, err
				}
				sc, err := need(a, "schedule", reCron)
				if err != nil {
					return "", 0, err
				}
				cmd, err := need(a, "command", nil)
				if err != nil || strings.ContainsAny(cmd, "\n\r") {
					return "", 0, errors.New("command is required (one line)")
				}
				line := sc + " " + cmd + " # sark:" + nm
				return ct + `($CT -l 2>/dev/null | grep -v '# sark:` + nm + `$'; echo ` + sshx.Quote(line) + `) | $CT - && echo added && $CT -l | grep 'sark:` + nm + `$'`, time.Minute, nil
			case "remove":
				nm, err := need(a, "name", reName)
				if err != nil {
					return "", 0, err
				}
				return ct + `$CT -l 2>/dev/null | grep -q '# sark:` + nm + `$' || { echo "no job named ` + nm + ` (only jobs added by this tool can be removed by name)"; exit 1; }; $CT -l | grep -v '# sark:` + nm + `$' | $CT - && echo removed`, time.Minute, nil
			}
			return "", 0, errors.New("unknown action")
		},
	}

	adminSpecs["backup"] = adminSpec{
		def: llm.ToolDef{Name: "backup", Description: "Backups on a server, written as timestamped files into dest (default /var/backups/sark). Actions: files (tar.gz of source folder), mysql (dump of database, or all), postgres (pg_dump of database, or pg_dumpall), list (backups in dest), prune (keep only the newest `keep` files per kind). Copy a backup elsewhere with ssh_copy or ssh_download.",
			Schema: schema(`{"type":"object","properties":{` + srv + `,"action":{"type":"string","enum":["files","mysql","postgres","list","prune"]},"source":{"type":"string"},"database":{"type":"string"},"dest":{"type":"string"},"keep":{"type":"integer"}},"required":["server","action"]}`)},
		readOnly: ro("list"),
		build: func(a map[string]any) (string, time.Duration, error) {
			dest := str(a, "dest")
			if dest == "" {
				dest = "/var/backups/" + app.Name
			}
			qd := sshx.Quote(dest)
			pre := sudoPfx + "TS=$(date +%Y%m%d-%H%M%S); $SUDO mkdir -p " + qd + " || exit 1; "
			show := `; echo; ls -lh "$OUT" 2>&1`
			db := str(a, "database")
			if db != "" && !reName.MatchString(db) {
				return "", 0, errors.New("invalid database name")
			}
			switch str(a, "action") {
			case "files":
				src, err := need(a, "source", nil)
				if err != nil {
					return "", 0, err
				}
				base := strings.Trim(strings.ReplaceAll(strings.Trim(src, "/"), "/", "_"), "_")
				if base == "" {
					base = "root"
				}
				return pre + `OUT=` + qd + `/files-` + base + `-$TS.tar.gz; $SUDO tar -czf "$OUT" --exclude=` + qd + ` -C / ` + sshx.Quote(strings.TrimPrefix(src, "/")) + ` 2>&1 | grep -v 'Removing leading' | tail -5` + show, 3 * time.Hour, nil
			case "mysql":
				which := "--all-databases"
				nm := "all"
				if db != "" {
					which, nm = "--databases "+db, db
				}
				return pre + `OUT=` + qd + `/mysql-` + nm + `-$TS.sql.gz; M=$(command -v mariadb-dump || command -v mysqldump) || { echo "mysqldump not found"; exit 1; }; $SUDO $M --single-transaction --routines --events ` + which + ` 2>/tmp/.sarkbk | gzip | $SUDO tee "$OUT" >/dev/null; cat /tmp/.sarkbk; rm -f /tmp/.sarkbk` + show, 3 * time.Hour, nil
			case "postgres":
				cmd, nm := "pg_dumpall", "all"
				if db != "" {
					cmd, nm = "pg_dump "+db, db
				}
				return pre + `OUT=` + qd + `/postgres-` + nm + `-$TS.sql.gz; $SUDO -u postgres ` + cmd + ` 2>/tmp/.sarkbk | gzip | $SUDO tee "$OUT" >/dev/null; cat /tmp/.sarkbk; rm -f /tmp/.sarkbk` + show, 3 * time.Hour, nil
			case "list":
				return "ls -lht " + qd + " 2>&1 | head -60; du -sh " + qd + " 2>/dev/null", time.Minute, nil
			case "prune":
				k := intArg(a, "keep", 0)
				if k < 1 {
					return "", 0, errors.New("keep (how many newest backups of each kind to keep) is required")
				}
				return sudoPfx + "cd " + qd + ` || exit 1; for p in $(ls | sed -E 's/-[0-9]{8}-[0-9]{6}\..*//' | sort -u); do ls -t "$p"-2* 2>/dev/null | tail -n +` + strconv.Itoa(k+1) + ` | while read f; do $SUDO rm -f -- "$f" && echo "removed $f"; done; done; du -sh .`, 10 * time.Minute, nil
			}
			return "", 0, errors.New("unknown action")
		},
	}

	adminSpecs["disk_cleanup"] = adminSpec{
		def: llm.ToolDef{Name: "disk_cleanup", Description: "Free disk space on a server. report (what is using space: largest folders under path, logs, apt cache, journal, docker), apt_clean (apt cache + autoremove), journal_vacuum (keep the newest 200M of logs), old_logs (delete rotated *.gz / *.1 logs in /var/log older than 14 days), docker_prune.",
			Schema: schema(`{"type":"object","properties":{` + srv + `,"action":{"type":"string","enum":["report","apt_clean","journal_vacuum","old_logs","docker_prune"]},"path":{"type":"string","description":"report: where to look (default /)"}},"required":["server","action"]}`)},
		readOnly: ro("report"),
		build: func(a map[string]any) (string, time.Duration, error) {
			after := `; echo; df -h / 2>&1 | tail -1`
			switch str(a, "action") {
			case "report":
				p := str(a, "path")
				if p == "" {
					p = "/"
				}
				return sudoPfx + "df -h -x tmpfs -x devtmpfs 2>&1; echo; echo '== largest under " + strings.ReplaceAll(p, "'", "") + "'; $SUDO du -xh --max-depth=2 " + sshx.Quote(p) + ` 2>/dev/null | sort -rh | head -25; echo; echo "== journal: $(journalctl --disk-usage 2>/dev/null)"; echo "== apt cache: $(du -sh /var/cache/apt 2>/dev/null | cut -f1)"; echo "== /var/log: $($SUDO du -sh /var/log 2>/dev/null | cut -f1)"; command -v docker >/dev/null && $SUDO docker system df 2>/dev/null`, 5 * time.Minute, nil
			case "apt_clean":
				return sudoPfx + "$SUDO apt-get clean && $SUDO env DEBIAN_FRONTEND=noninteractive apt-get -y autoremove --purge 2>&1 | tail -5" + after, 10 * time.Minute, nil
			case "journal_vacuum":
				return sudoPfx + "$SUDO journalctl --vacuum-size=200M 2>&1 | tail -3" + after, 5 * time.Minute, nil
			case "old_logs":
				return sudoPfx + `$SUDO find /var/log -type f \( -name '*.gz' -o -name '*.[0-9]' -o -name '*.old' \) -mtime +14 -print -delete 2>&1 | tail -30` + after, 5 * time.Minute, nil
			case "docker_prune":
				return sudoPfx + "$SUDO docker system prune -af 2>&1 | tail -3" + after, 30 * time.Minute, nil
			}
			return "", 0, errors.New("unknown action")
		},
	}

	adminSpecs["users"] = adminSpec{
		def: llm.ToolDef{Name: "users", Description: "Linux users and SSH keys on a server. Actions: list (login users, sudoers, recent logins), add (create user, optional sudo=true), delete, keys (list a user's authorized_keys), add_key (append a public key), remove_key (remove keys containing match), sshd_status (password/root login settings).",
			Schema: schema(`{"type":"object","properties":{` + srv + `,"action":{"type":"string","enum":["list","add","delete","keys","add_key","remove_key","sshd_status"]},"user":{"type":"string"},"sudo":{"type":"boolean"},"key":{"type":"string","description":"add_key: full public key line"},"match":{"type":"string","description":"remove_key: unique part of the key (e.g. its comment)"}},"required":["server","action"]}`)},
		readOnly: ro("list", "keys", "sshd_status"),
		build: func(a map[string]any) (string, time.Duration, error) {
			act := str(a, "action")
			switch act {
			case "list":
				return `awk -F: '$7 !~ /(nologin|false|sync|halt|shutdown)$/ {print $1" uid="$3" home="$6" shell="$7}' /etc/passwd; echo "sudo group: $(getent group sudo | cut -d: -f4)"; echo; last -n 10 -w 2>/dev/null | head -12`, time.Minute, nil
			case "sshd_status":
				return sudoPfx + `$SUDO sshd -T 2>/dev/null | grep -Ei '^(port|permitrootlogin|passwordauthentication|pubkeyauthentication|maxauthtries) '`, time.Minute, nil
			}
			u, err := need(a, "user", reUser)
			if err != nil {
				return "", 0, err
			}
			home := `H=$(getent passwd ` + u + ` | cut -d: -f6); [ -n "$H" ] || { echo "no such user"; exit 1; }; `
			switch act {
			case "add":
				c := sudoPfx + "$SUDO useradd -m -s /bin/bash " + u + " 2>&1 && echo created " + u
				if b, _ := a["sudo"].(bool); b {
					c += " && $SUDO usermod -aG sudo " + u + " && echo 'added to sudo'"
				}
				return c, time.Minute, nil
			case "delete":
				if u == "root" {
					return "", 0, errors.New("refused: root")
				}
				return sudoPfx + "$SUDO userdel " + u + " 2>&1 && echo 'deleted (home folder kept)'", time.Minute, nil
			case "keys":
				return sudoPfx + home + `$SUDO cat "$H/.ssh/authorized_keys" 2>&1 | awk '{print NR": "$1" "substr($2,1,12)"... "$3}'`, time.Minute, nil
			case "add_key":
				k := strings.TrimSpace(str(a, "key"))
				if !regexp.MustCompile(`^(ssh-(rsa|ed25519|dss)|ecdsa-sha2-\S+|sk-\S+) [A-Za-z0-9+/=]+( [^\n'"]*)?$`).MatchString(k) {
					return "", 0, errors.New("key must be one public key line (ssh-ed25519 AAAA... comment)")
				}
				return sudoPfx + home + `$SUDO mkdir -p "$H/.ssh" && echo ` + sshx.Quote(k) + ` | $SUDO tee -a "$H/.ssh/authorized_keys" >/dev/null && $SUDO chmod 700 "$H/.ssh" && $SUDO chmod 600 "$H/.ssh/authorized_keys" && $SUDO chown -R ` + u + `: "$H/.ssh" && echo key added`, time.Minute, nil
			case "remove_key":
				m, err := need(a, "match", nil)
				if err != nil || len(m) < 6 || strings.ContainsAny(m, "\n") {
					return "", 0, errors.New("match must be a unique part of the key, at least 6 characters")
				}
				return sudoPfx + home + `F="$H/.ssh/authorized_keys"; N=$($SUDO grep -cF -- ` + sshx.Quote(m) + ` "$F"); [ "$N" = 1 ] || { echo "match found $N keys; must match exactly one"; exit 1; }; $SUDO cp "$F" "$F.bak" && $SUDO grep -vF -- ` + sshx.Quote(m) + ` "$F.bak" | $SUDO tee "$F" >/dev/null && echo "key removed (backup: $F.bak)"`, time.Minute, nil
			}
			return "", 0, errors.New("unknown action")
		},
	}
}

// AdminToolDefs lists the server-administration tools plus site_check.
func AdminToolDefs() []llm.ToolDef {
	order := []string{"packages", "docker", "web_server", "firewall", "scheduled_jobs", "backup", "disk_cleanup", "users"}
	var out []llm.ToolDef
	for _, n := range order {
		out = append(out, adminSpecs[n].def)
	}
	out = append(out, llm.ToolDef{Name: "site_check", Description: "Check a website or port from here: HTTP status, response time, redirects, and HTTPS certificate expiry for a URL; or whether host:port accepts TCP connections.",
		Schema: schema(`{"type":"object","properties":{"url":{"type":"string","description":"https://example.com or host:port"}},"required":["url"]}`)})
	return out
}

func isAdminTool(name string) bool { _, ok := adminSpecs[name]; return ok }

// adminReadOnly reports whether the call changes nothing on the server.
func adminReadOnly(name string, args map[string]any) bool {
	s, ok := adminSpecs[name]
	return ok && s.readOnly[str(args, "action")]
}

func (a *Agent) adminTool(ctx context.Context, name string, args map[string]any) (string, error) {
	s := adminSpecs[name]
	srv := str(args, "server")
	cmd, timeout, err := s.build(args)
	if err != nil {
		return "", err
	}
	if !s.readOnly[str(args, "action")] {
		if err := a.protectedLocal(srv, cmd, str(args, "source"), str(args, "dest"), str(args, "dir"), str(args, "command"), str(args, "target")); err != nil {
			return "", err
		}
		if name == "users" && srv == LocalServerName && str(args, "user") == "root" && str(args, "action") == "remove_key" {
			return "", errors.New("refused: root's keys include sark's own access key")
		}
	}
	t, err := a.target(srv)
	if err != nil {
		return "", err
	}
	res, err := a.Pool.Exec(ctx, t, cmd, nil, timeout)
	if err != nil {
		return "", err
	}
	out := strings.TrimSpace(res.Stdout + "\n" + res.Stderr)
	if strings.Contains(out, "sudo: a password is required") {
		out += "\n\nThis SSH user needs passwordless sudo (or connect as root) for this action."
	}
	if res.ExitCode != 0 {
		return out, fmt.Errorf("exit status %d", res.ExitCode)
	}
	if out == "" {
		out = "OK"
	}
	return out, nil
}

func siteCheck(ctx context.Context, target string) (string, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return "", errors.New("url is required")
	}
	if !strings.Contains(target, "://") {
		if _, _, err := net.SplitHostPort(target); err == nil {
			t0 := time.Now()
			c, err := (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "tcp", target)
			if err != nil {
				return "TCP " + target + ": closed or unreachable (" + err.Error() + ")", nil
			}
			c.Close()
			return fmt.Sprintf("TCP %s: open (%d ms)", target, time.Since(t0).Milliseconds()), nil
		}
		target = "https://" + target
	}
	var hops []string
	cl := &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(r *http.Request, via []*http.Request) error {
		hops = append(hops, r.URL.String())
		if len(via) > 10 {
			return errors.New("too many redirects")
		}
		return nil
	}}
	req, err := http.NewRequestWithContext(ctx, "GET", target, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", app.Name+"-site-check")
	t0 := time.Now()
	resp, err := cl.Do(req)
	if err != nil {
		var b strings.Builder
		fmt.Fprintf(&b, "%s: DOWN (%v)", target, err)
		if strings.HasPrefix(target, "https://") {
			b.WriteString(certInfo(req.URL.Host, true))
		}
		return b.String(), nil
	}
	resp.Body.Close()
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %s in %d ms", target, resp.Status, time.Since(t0).Milliseconds())
	if len(hops) > 0 {
		fmt.Fprintf(&b, "\nredirects: %s", strings.Join(hops, " -> "))
	}
	if s := resp.Header.Get("Server"); s != "" {
		fmt.Fprintf(&b, "\nserver: %s", s)
	}
	if resp.TLS != nil && len(resp.TLS.PeerCertificates) > 0 {
		c := resp.TLS.PeerCertificates[0]
		fmt.Fprintf(&b, "\ncertificate: %s, issuer %s, expires %s (%d days left)", strings.Join(c.DNSNames, " "), c.Issuer.CommonName, c.NotAfter.Format("2006-01-02"), int(time.Until(c.NotAfter).Hours()/24))
	}
	return b.String(), nil
}

// certInfo reads the certificate even when it does not verify, to explain why.
func certInfo(host string, _ bool) string {
	if !strings.Contains(host, ":") {
		host += ":443"
	}
	c, err := tls.DialWithDialer(&net.Dialer{Timeout: 10 * time.Second}, "tcp", host, &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		return ""
	}
	defer c.Close()
	cs := c.ConnectionState().PeerCertificates
	if len(cs) == 0 {
		return ""
	}
	x := cs[0]
	return fmt.Sprintf("\ncertificate presented: %s, issuer %s, valid %s to %s", strings.Join(x.DNSNames, " "), x.Issuer.CommonName, x.NotBefore.Format("2006-01-02"), x.NotAfter.Format("2006-01-02"))
}
