package agent

// Server management tools: binary file transfer between the host and remote
// servers (and between two servers), archives, system info and services.

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/toomajnistam/sark/internal/app"
	"github.com/toomajnistam/sark/internal/llm"
	"github.com/toomajnistam/sark/internal/sshx"
)

// LocalServerName is the server entry sark creates for "full access to this server".
const LocalServerName = "this-server"

// ArchiveToolDef works on the host (and on servers when they exist).
func ArchiveToolDef() llm.ToolDef {
	return llm.ToolDef{Name: "archive", Description: "Create or extract a .zip, .tar.gz/.tgz or .tar archive. Without `server` it works on the host (allowed directories); with `server` it runs on that remote server. Use this instead of hand-written zip/unzip commands.",
		Schema: schema(`{"type":"object","properties":{"action":{"type":"string","enum":["create","extract","list"]},"archive":{"type":"string","description":"Archive path; the format comes from its extension"},"paths":{"type":"array","items":{"type":"string"},"description":"create: files/directories to include"},"dest":{"type":"string","description":"extract: target directory (created if missing)"},"server":{"type":"string","description":"Optional remote server name"}},"required":["action","archive"]}`)}
}

// ServerToolDefs are added when at least one server is configured.
func ServerToolDefs() []llm.ToolDef {
	return []llm.ToolDef{
		{Name: "ssh_upload", Description: "Copy a file (any size, binary-safe) from the host to a remote server. Use for zips, images, binaries; never paste file contents through ssh_write_file.",
			Schema: schema(`{"type":"object","properties":{"server":{"type":"string"},"local_path":{"type":"string","description":"Host path inside allowed directories"},"remote_path":{"type":"string"}},"required":["server","local_path","remote_path"]}`)},
		{Name: "ssh_download", Description: "Copy a file (any size, binary-safe) from a remote server to the host.",
			Schema: schema(`{"type":"object","properties":{"server":{"type":"string"},"remote_path":{"type":"string"},"local_path":{"type":"string","description":"Host path inside allowed directories"}},"required":["server","remote_path","local_path"]}`)},
		{Name: "ssh_copy", Description: "Copy a file or a whole directory directly from one server to another (streamed, binary-safe; directories are sent as tar). The two servers do not need to reach each other.",
			Schema: schema(`{"type":"object","properties":{"from_server":{"type":"string"},"from_path":{"type":"string"},"to_server":{"type":"string"},"to_path":{"type":"string","description":"Target file path, or target parent directory when copying a directory"}},"required":["from_server","from_path","to_server","to_path"]}`)},
		{Name: "server_info", Description: "One-shot overview of a server: OS, uptime, CPU and load, memory, disks, top processes, listening ports, failed services. Use this before reaching for many separate commands.",
			Schema: schema(`{"type":"object","properties":{"server":{"type":"string"}},"required":["server"]}`)},
		{Name: "service", Description: "Manage a systemd service on a server: status, start, stop, restart, reload, enable, disable, or logs (recent journal lines).",
			Schema: schema(`{"type":"object","properties":{"server":{"type":"string"},"name":{"type":"string","description":"Unit name, e.g. nginx or nginx.service"},"action":{"type":"string","enum":["status","start","stop","restart","reload","enable","disable","logs"]},"lines":{"type":"integer","description":"logs: how many lines (default 100, max 1000)"}},"required":["server","name","action"]}`)},
	}
}

// protectedLocal refuses actions on the local server that touch sark itself.
// It is a guard against mistakes, not a security boundary (the user is root).
func (a *Agent) protectedLocal(server string, texts ...string) error {
	if server != LocalServerName {
		return nil
	}
	guard := []string{app.ConfigDir(), app.DataDir(), app.BinPath(), "/etc/systemd/system/" + app.Name}
	for _, t := range texts {
		for _, g := range guard {
			if g != "" && strings.Contains(t, g) {
				return fmt.Errorf("refused: %s belongs to %s itself and is protected on this server", g, app.Name)
			}
		}
		if regexp.MustCompile(`(?i)\b(stop|disable|mask|kill|restart)\b[^;&|\n]*\b` + regexp.QuoteMeta(app.Name) + `(\.service)?\b`).MatchString(t) {
			return fmt.Errorf("refused: stopping or restarting %s itself from inside %s is not allowed", app.Name, app.Name)
		}
		if strings.Contains(t, "authorized_keys") && strings.Contains(t, "/root/") {
			return errors.New("refused: root's authorized_keys holds sark's own access key; edit it over SSH yourself")
		}
	}
	return nil
}

func (a *Agent) serverTool(ctx context.Context, e *runEnv, name string, args map[string]any) (string, error) {
	switch name {
	case "ssh_upload":
		srv := str(args, "server")
		if err := a.protectedLocal(srv, str(args, "remote_path")); err != nil {
			return "", err
		}
		t, err := a.target(srv)
		if err != nil {
			return "", err
		}
		lp, err := e.conf.resolve(str(args, "local_path"))
		if err != nil {
			return "", err
		}
		f, err := os.Open(lp)
		if err != nil {
			return "", err
		}
		defer f.Close()
		st, _ := f.Stat()
		if st.IsDir() {
			return "", errors.New("local_path is a directory; make an archive first with the archive tool")
		}
		rp := str(args, "remote_path")
		q := sshx.Quote(rp)
		code, se, err := a.Pool.Stream(ctx, t, "mkdir -p -- \"$(dirname -- "+q+")\" && cat > "+q, f, nil, 2*time.Hour)
		if err != nil {
			return "", err
		}
		if code != 0 {
			return "", fmt.Errorf("upload failed (exit %d): %s", code, strings.TrimSpace(se))
		}
		return fmt.Sprintf("Uploaded %s (%s) to %s:%s", lp, human(st.Size()), srv, rp), nil

	case "ssh_download":
		srv := str(args, "server")
		if err := a.protectedLocal(srv, str(args, "remote_path")); err != nil {
			return "", err
		}
		t, err := a.target(srv)
		if err != nil {
			return "", err
		}
		lp, err := e.conf.resolve(str(args, "local_path"))
		if err != nil {
			return "", err
		}
		if err := os.MkdirAll(filepath.Dir(lp), 0o755); err != nil {
			return "", err
		}
		tmp := lp + ".part"
		f, err := os.Create(tmp)
		if err != nil {
			return "", err
		}
		cw := &countWriter{w: f}
		code, se, err := a.Pool.Stream(ctx, t, "cat -- "+sshx.Quote(str(args, "remote_path")), nil, cw, 2*time.Hour)
		f.Close()
		if err == nil && code != 0 {
			err = fmt.Errorf("download failed (exit %d): %s", code, strings.TrimSpace(se))
		}
		if err != nil {
			os.Remove(tmp)
			return "", err
		}
		if err := os.Rename(tmp, lp); err != nil {
			return "", err
		}
		return fmt.Sprintf("Downloaded %s:%s to %s (%s)", srv, str(args, "remote_path"), lp, human(cw.n)), nil

	case "ssh_copy":
		from, to := str(args, "from_server"), str(args, "to_server")
		if err := a.protectedLocal(from, str(args, "from_path")); err != nil {
			return "", err
		}
		if err := a.protectedLocal(to, str(args, "to_path")); err != nil {
			return "", err
		}
		ft, err := a.target(from)
		if err != nil {
			return "", err
		}
		tt, err := a.target(to)
		if err != nil {
			return "", err
		}
		fp, tp := str(args, "from_path"), str(args, "to_path")
		chk, err := a.Pool.Exec(ctx, ft, "if [ -d "+sshx.Quote(fp)+" ]; then echo dir; elif [ -f "+sshx.Quote(fp)+" ]; then echo file; else echo none; fi", nil, time.Minute)
		if err != nil {
			return "", err
		}
		kind := strings.TrimSpace(chk.Stdout)
		var readCmd, writeCmd string
		switch kind {
		case "file":
			readCmd = "cat -- " + sshx.Quote(fp)
			writeCmd = "mkdir -p -- \"$(dirname -- " + sshx.Quote(tp) + ")\" && cat > " + sshx.Quote(tp)
		case "dir":
			readCmd = "tar -C " + sshx.Quote(filepath.Dir(strings.TrimRight(fp, "/"))) + " -cf - -- " + sshx.Quote(filepath.Base(strings.TrimRight(fp, "/")))
			writeCmd = "mkdir -p -- " + sshx.Quote(tp) + " && tar -C " + sshx.Quote(tp) + " -xf -"
		default:
			return "", fmt.Errorf("%s:%s does not exist", from, fp)
		}
		pr, pw := io.Pipe()
		cw := &countWriter{w: pw}
		rerr := make(chan error, 1)
		go func() {
			code, se, err := a.Pool.Stream(ctx, ft, readCmd, nil, cw, 6*time.Hour)
			if err == nil && code != 0 {
				err = fmt.Errorf("reading on %s failed (exit %d): %s", from, code, strings.TrimSpace(se))
			}
			pw.CloseWithError(err)
			rerr <- err
		}()
		code, se, err := a.Pool.Stream(ctx, tt, writeCmd, pr, nil, 6*time.Hour)
		pr.Close()
		if e1 := <-rerr; e1 != nil {
			return "", e1
		}
		if err == nil && code != 0 {
			err = fmt.Errorf("writing on %s failed (exit %d): %s", to, code, strings.TrimSpace(se))
		}
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Copied %s %s:%s to %s:%s (%s)", kind, from, fp, to, tp, human(cw.n)), nil

	case "server_info":
		srv := str(args, "server")
		t, err := a.target(srv)
		if err != nil {
			return "", err
		}
		res, err := a.Pool.Exec(ctx, t, serverInfoScript, nil, 2*time.Minute)
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(res.Stdout + "\n" + res.Stderr), nil

	case "service":
		srv, unit, act := str(args, "server"), str(args, "name"), str(args, "action")
		if !regexp.MustCompile(`^[A-Za-z0-9@._:-]+$`).MatchString(unit) {
			return "", errors.New("invalid unit name")
		}
		if act != "status" && act != "logs" {
			if err := a.protectedLocal(srv, act+" "+unit); err != nil {
				return "", err
			}
		}
		t, err := a.target(srv)
		if err != nil {
			return "", err
		}
		sudo := "$( [ \"$(id -u)\" = 0 ] || echo sudo -n ) "
		q := sshx.Quote(unit)
		var cmd string
		switch act {
		case "status":
			cmd = "systemctl status --no-pager --lines=20 -- " + q + " 2>&1; true"
		case "logs":
			n := min(max(intArg(args, "lines", 100), 1), 1000)
			cmd = sudo + "journalctl --no-pager -n " + strconv.Itoa(n) + " -u " + q + " 2>&1"
		case "start", "stop", "restart", "reload", "enable", "disable":
			cmd = sudo + "systemctl " + act + " -- " + q + " 2>&1 && echo OK && systemctl is-active -- " + q + " 2>&1; true"
		default:
			return "", fmt.Errorf("unknown action %q", act)
		}
		res, err := a.Pool.Exec(ctx, t, cmd, nil, 3*time.Minute)
		if err != nil {
			return "", err
		}
		out := strings.TrimSpace(res.Stdout + "\n" + res.Stderr)
		if out == "" {
			out = "(no output)"
		}
		return out, nil
	}
	return "", fmt.Errorf("unknown tool %q", name)
}

const serverInfoScript = `export LC_ALL=C
echo "== System"; (. /etc/os-release 2>/dev/null; echo "OS: ${PRETTY_NAME:-unknown}"); echo "Kernel: $(uname -r) $(uname -m)"; echo "Host: $(hostname)"; uptime
echo; echo "== CPU"; echo "Cores: $(nproc 2>/dev/null)"; grep -m1 'model name' /proc/cpuinfo 2>/dev/null | cut -d: -f2-
echo; echo "== Memory"; free -h 2>/dev/null
echo; echo "== Disks"; df -h -x tmpfs -x devtmpfs -x squashfs -x overlay 2>/dev/null
echo; echo "== Top processes (CPU)"; ps -eo pid,user,%cpu,%mem,etime,comm --sort=-%cpu 2>/dev/null | head -8
echo; echo "== Top processes (memory)"; ps -eo pid,user,%cpu,%mem,rss,comm --sort=-%mem 2>/dev/null | head -8
echo; echo "== Listening ports"; (ss -tulpn 2>/dev/null || netstat -tulpn 2>/dev/null) | head -40
echo; echo "== Failed services"; systemctl --failed --no-legend --no-pager 2>/dev/null || true
command -v docker >/dev/null 2>&1 && { echo; echo "== Docker"; docker ps --format '{{.Names}}\t{{.Status}}\t{{.Ports}}' 2>&1 | head -20; }
true`

type countWriter struct {
	w io.Writer
	n int64
}

func (c *countWriter) Write(b []byte) (int, error) {
	n, err := c.w.Write(b)
	c.n += int64(n)
	return n, err
}

func human(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.2f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

// ---------- archives ----------

func archiveKind(p string) string {
	l := strings.ToLower(p)
	switch {
	case strings.HasSuffix(l, ".zip"):
		return "zip"
	case strings.HasSuffix(l, ".tar.gz"), strings.HasSuffix(l, ".tgz"):
		return "tgz"
	case strings.HasSuffix(l, ".tar"):
		return "tar"
	}
	return ""
}

func (a *Agent) archiveTool(ctx context.Context, e *runEnv, args map[string]any) (string, error) {
	act, arc := str(args, "action"), str(args, "archive")
	kind := archiveKind(arc)
	if kind == "" {
		return "", errors.New("archive must end in .zip, .tar.gz, .tgz or .tar")
	}
	var paths []string
	if ps, ok := args["paths"].([]any); ok {
		for _, p := range ps {
			if s, ok := p.(string); ok && s != "" {
				paths = append(paths, s)
			}
		}
	}
	dest := str(args, "dest")
	if srv := str(args, "server"); srv != "" {
		return a.remoteArchive(ctx, srv, act, kind, arc, paths, dest)
	}
	ap, err := e.conf.resolve(arc)
	if err != nil {
		return "", err
	}
	switch act {
	case "create":
		if len(paths) == 0 {
			return "", errors.New("paths is required for create")
		}
		var abs []string
		for _, p := range paths {
			rp, err := e.conf.resolve(p)
			if err != nil {
				return "", err
			}
			abs = append(abs, rp)
		}
		n, err := createArchive(ctx, kind, ap, abs)
		if err != nil {
			os.Remove(ap)
			return "", err
		}
		st, _ := os.Stat(ap)
		return fmt.Sprintf("Created %s with %d files (%s)", ap, n, human(st.Size())), nil
	case "extract":
		if dest == "" {
			dest = filepath.Dir(ap)
		}
		dp, err := e.conf.resolve(dest)
		if err != nil {
			return "", err
		}
		n, err := extractArchive(ctx, kind, ap, dp, e.conf)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Extracted %d files into %s", n, dp), nil
	case "list":
		return listArchive(kind, ap)
	}
	return "", fmt.Errorf("unknown action %q", act)
}

func (a *Agent) remoteArchive(ctx context.Context, srv, act, kind, arc string, paths []string, dest string) (string, error) {
	if err := a.protectedLocal(srv, append([]string{arc, dest}, paths...)...); err != nil {
		return "", err
	}
	t, err := a.target(srv)
	if err != nil {
		return "", err
	}
	q := sshx.Quote(arc)
	var qs []string
	for _, p := range paths {
		qs = append(qs, sshx.Quote(p))
	}
	if dest == "" {
		dest = filepath.Dir(arc)
	}
	qd := sshx.Quote(dest)
	py := "PY=$(command -v python3 || command -v python); "
	var cmd string
	switch act + ":" + kind {
	case "create:zip":
		if len(qs) == 0 {
			return "", errors.New("paths is required for create")
		}
		cmd = py + "if command -v zip >/dev/null; then zip -qr " + q + " " + strings.Join(qs, " ") + "; elif [ -n \"$PY\" ]; then \"$PY\" -m zipfile -c " + q + " " + strings.Join(qs, " ") + "; else echo 'neither zip nor python3 is installed' >&2; exit 1; fi"
	case "create:tgz", "create:tar":
		if len(qs) == 0 {
			return "", errors.New("paths is required for create")
		}
		z := map[string]string{"tgz": "z", "tar": ""}[kind]
		cmd = "tar -c" + z + "f " + q + " -- " + strings.Join(qs, " ")
	case "extract:zip":
		cmd = py + "mkdir -p -- " + qd + " && if command -v unzip >/dev/null; then unzip -oq " + q + " -d " + qd + "; elif [ -n \"$PY\" ]; then \"$PY\" -m zipfile -e " + q + " " + qd + "; else echo 'neither unzip nor python3 is installed' >&2; exit 1; fi"
	case "extract:tgz", "extract:tar":
		cmd = "mkdir -p -- " + qd + " && tar -xf " + q + " -C " + qd
	case "list:zip":
		cmd = py + "if command -v unzip >/dev/null; then unzip -l " + q + "; else \"$PY\" -m zipfile -l " + q + "; fi | head -300"
	case "list:tgz", "list:tar":
		cmd = "tar -tvf " + q + " | head -300"
	default:
		return "", fmt.Errorf("unknown action %q", act)
	}
	res, err := a.Pool.Exec(ctx, t, cmd, nil, time.Hour)
	if err != nil {
		return "", err
	}
	if res.ExitCode != 0 {
		return "", fmt.Errorf("archive %s failed (exit %d): %s", act, res.ExitCode, strings.TrimSpace(res.Stderr+res.Stdout))
	}
	out := strings.TrimSpace(res.Stdout)
	if act != "list" {
		out = strings.TrimSpace(fmt.Sprintf("Done: %s %s on %s. %s", act, arc, srv, out))
	}
	return out, nil
}

func createArchive(ctx context.Context, kind, dst string, srcs []string) (int, error) {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return 0, err
	}
	f, err := os.Create(dst)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	var zw *zip.Writer
	var tw *tar.Writer
	var gz *gzip.Writer
	switch kind {
	case "zip":
		zw = zip.NewWriter(f)
	case "tgz":
		gz = gzip.NewWriter(f)
		tw = tar.NewWriter(gz)
	default:
		tw = tar.NewWriter(f)
	}
	n := 0
	for _, src := range srcs {
		base := filepath.Dir(src)
		err := filepath.Walk(src, func(p string, fi os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if p == dst {
				return nil
			}
			rel, _ := filepath.Rel(base, p)
			rel = filepath.ToSlash(rel)
			if fi.IsDir() && (fi.Name() == ".git" || fi.Name() == "node_modules") && p != src {
				return filepath.SkipDir
			}
			if zw != nil {
				if fi.IsDir() {
					_, err := zw.Create(rel + "/")
					return err
				}
				if !fi.Mode().IsRegular() {
					return nil
				}
				h, _ := zip.FileInfoHeader(fi)
				h.Name, h.Method = rel, zip.Deflate
				w, err := zw.CreateHeader(h)
				if err != nil {
					return err
				}
				n++
				return copyFile(w, p)
			}
			link := ""
			if fi.Mode()&os.ModeSymlink != 0 {
				link, _ = os.Readlink(p)
			} else if !fi.IsDir() && !fi.Mode().IsRegular() {
				return nil
			}
			h, err := tar.FileInfoHeader(fi, link)
			if err != nil {
				return err
			}
			h.Name = rel
			if fi.IsDir() {
				h.Name += "/"
			}
			if err := tw.WriteHeader(h); err != nil {
				return err
			}
			if fi.Mode().IsRegular() {
				n++
				return copyFile(tw, p)
			}
			return nil
		})
		if err != nil {
			return n, err
		}
	}
	if zw != nil {
		return n, zw.Close()
	}
	if err := tw.Close(); err != nil {
		return n, err
	}
	if gz != nil {
		return n, gz.Close()
	}
	return n, nil
}

func copyFile(w io.Writer, p string) error {
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(w, f)
	return err
}

// safeJoin keeps archive entries inside dest (no zip-slip).
func safeJoin(dest, name string) (string, error) {
	p := filepath.Join(dest, filepath.FromSlash(name))
	if !within(p, filepath.Clean(dest)) {
		return "", fmt.Errorf("unsafe path in archive: %s", name)
	}
	return p, nil
}

func extractArchive(ctx context.Context, kind, src, dest string, c *confine) (int, error) {
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return 0, err
	}
	n := 0
	if kind == "zip" {
		zr, err := zip.OpenReader(src)
		if err != nil {
			return 0, err
		}
		defer zr.Close()
		for _, f := range zr.File {
			if ctx.Err() != nil {
				return n, ctx.Err()
			}
			p, err := safeJoin(dest, f.Name)
			if err != nil {
				return n, err
			}
			if f.FileInfo().IsDir() {
				_ = os.MkdirAll(p, 0o755)
				continue
			}
			if !f.Mode().IsRegular() {
				continue
			}
			_ = os.MkdirAll(filepath.Dir(p), 0o755)
			rc, err := f.Open()
			if err != nil {
				return n, err
			}
			err = writeOut(p, rc, f.Mode().Perm())
			rc.Close()
			if err != nil {
				return n, err
			}
			n++
		}
		return n, nil
	}
	f, err := os.Open(src)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	var r io.Reader = f
	if kind == "tgz" {
		gz, err := gzip.NewReader(f)
		if err != nil {
			return 0, err
		}
		defer gz.Close()
		r = gz
	}
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return n, nil
		}
		if err != nil {
			return n, err
		}
		if ctx.Err() != nil {
			return n, ctx.Err()
		}
		p, err := safeJoin(dest, h.Name)
		if err != nil {
			return n, err
		}
		switch h.Typeflag {
		case tar.TypeDir:
			_ = os.MkdirAll(p, 0o755)
		case tar.TypeReg:
			_ = os.MkdirAll(filepath.Dir(p), 0o755)
			if err := writeOut(p, tr, os.FileMode(h.Mode).Perm()); err != nil {
				return n, err
			}
			n++
		case tar.TypeSymlink:
			target := h.Linkname
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(p), target)
			}
			if within(filepath.Clean(target), filepath.Clean(dest)) {
				_ = os.Remove(p)
				_ = os.Symlink(h.Linkname, p)
			}
		}
	}
}

func writeOut(p string, r io.Reader, mode os.FileMode) error {
	if mode == 0 {
		mode = 0o644
	}
	w, err := os.OpenFile(p, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode|0o200)
	if err != nil {
		return err
	}
	_, err = io.Copy(w, r)
	if cerr := w.Close(); err == nil {
		err = cerr
	}
	return err
}

func listArchive(kind, src string) (string, error) {
	var b strings.Builder
	n := 0
	if kind == "zip" {
		zr, err := zip.OpenReader(src)
		if err != nil {
			return "", err
		}
		defer zr.Close()
		for _, f := range zr.File {
			if n < 300 {
				fmt.Fprintf(&b, "%10d  %s\n", f.UncompressedSize64, f.Name)
			}
			n++
		}
	} else {
		f, err := os.Open(src)
		if err != nil {
			return "", err
		}
		defer f.Close()
		var r io.Reader = f
		if kind == "tgz" {
			gz, err := gzip.NewReader(f)
			if err != nil {
				return "", err
			}
			r = gz
		}
		tr := tar.NewReader(r)
		for {
			h, err := tr.Next()
			if err != nil {
				break
			}
			if n < 300 {
				fmt.Fprintf(&b, "%10d  %s\n", h.Size, h.Name)
			}
			n++
		}
	}
	if n > 300 {
		fmt.Fprintf(&b, "… %d entries in total\n", n)
	}
	return b.String(), nil
}
