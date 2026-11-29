package server

import (
	"bytes"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/toomajnistam/sark/internal/agent"
	"github.com/toomajnistam/sark/internal/textdiff"
)

const maxEditFile = 2 << 20

var hiddenDirs = map[string]bool{".git": true, "node_modules": true, "__pycache__": true, ".venv": true, "venv": true, ".cache": true, "dist": true, "build": true, "target": true, ".next": true}

// projectRoot is the folder the file explorer works in.
func (s *Server) projectRoot(id int64) (string, error) {
	p, err := s.st.GetProject(id)
	if err != nil {
		return "", err
	}
	root := p.Workdir
	if root == "" && p.GitHubRepo != "" {
		root = agent.RepoDir(p.GitHubRepo)
	}
	if root == "" {
		return "", errors.New("this project has no working directory; set one in the project settings")
	}
	if r, err := filepath.EvalSymlinks(root); err == nil {
		root = r
	}
	if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
		return "", errors.New("working directory " + root + " does not exist yet")
	}
	return root, nil
}

// resolve maps a relative path to an absolute one inside root.
func resolveIn(root, rel string) (string, error) {
	rel = filepath.Clean("/" + strings.TrimSpace(rel))
	p := filepath.Join(root, rel)
	real := p
	if r, err := filepath.EvalSymlinks(p); err == nil {
		real = r
	} else if r, err := filepath.EvalSymlinks(filepath.Dir(p)); err == nil {
		real = filepath.Join(r, filepath.Base(p))
	}
	if real != root && !strings.HasPrefix(real, root+string(filepath.Separator)) {
		return "", errors.New("path is outside the project")
	}
	return p, nil
}

func (s *Server) listFiles(w http.ResponseWriter, r *http.Request) {
	root, err := s.projectRoot(pathID(r))
	if err != nil {
		httpError(w, 400, err.Error())
		return
	}
	dir, err := resolveIn(root, r.URL.Query().Get("path"))
	if err != nil {
		httpError(w, 400, err.Error())
		return
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		httpError(w, 400, err.Error())
		return
	}
	type ent struct {
		Name   string `json:"name"`
		Dir    bool   `json:"dir"`
		Size   int64  `json:"size"`
		Hidden bool   `json:"hidden,omitempty"`
	}
	out := []ent{}
	for _, e := range ents {
		fi, err := e.Info()
		if err != nil {
			continue
		}
		isDir := fi.IsDir()
		if fi.Mode()&os.ModeSymlink != 0 {
			if st, err := os.Stat(filepath.Join(dir, e.Name())); err == nil {
				isDir = st.IsDir()
			}
		}
		out = append(out, ent{Name: e.Name(), Dir: isDir, Size: fi.Size(), Hidden: isDir && hiddenDirs[e.Name()]})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Dir != out[j].Dir {
			return out[i].Dir
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	writeJSON(w, map[string]any{"root": root, "entries": out, "pending_edits": s.st.PendingEditCount(pathID(r))})
}

func (s *Server) readFile(w http.ResponseWriter, r *http.Request) {
	root, err := s.projectRoot(pathID(r))
	if err != nil {
		httpError(w, 400, err.Error())
		return
	}
	rel := r.URL.Query().Get("path")
	p, err := resolveIn(root, rel)
	if err != nil {
		httpError(w, 400, err.Error())
		return
	}
	fi, err := os.Stat(p)
	if err != nil {
		httpError(w, 404, err.Error())
		return
	}
	if fi.Size() > maxEditFile {
		httpError(w, 413, "file is larger than 2 MB")
		return
	}
	b, err := os.ReadFile(p)
	if err != nil {
		httpError(w, 400, err.Error())
		return
	}
	if bytes.IndexByte(b, 0) >= 0 || !utf8.Valid(b) {
		writeJSON(w, map[string]any{"path": rel, "binary": true, "size": fi.Size()})
		return
	}
	writeJSON(w, map[string]any{"path": rel, "content": string(b), "size": fi.Size(), "mtime": fi.ModTime().UnixNano()})
}

func (s *Server) writeFile(w http.ResponseWriter, r *http.Request) {
	id := pathID(r)
	root, err := s.projectRoot(id)
	if err != nil {
		httpError(w, 400, err.Error())
		return
	}
	var in struct {
		Path    string `json:"path"`
		Content string `json:"content"`
		Mtime   int64  `json:"mtime"` // what the editor loaded; 0 = new file
		Force   bool   `json:"force"`
		Dir     bool   `json:"dir"` // create a folder instead
	}
	if !readJSON(w, r, &in) {
		return
	}
	if strings.Trim(in.Path, "/ ") == "" {
		httpError(w, 400, "path is required")
		return
	}
	p, err := resolveIn(root, in.Path)
	if err != nil {
		httpError(w, 400, err.Error())
		return
	}
	if in.Dir {
		if err := os.MkdirAll(p, 0o755); err != nil {
			httpError(w, 400, err.Error())
			return
		}
		writeJSON(w, map[string]bool{"ok": true})
		return
	}
	if len(in.Content) > maxEditFile {
		httpError(w, 413, "file is larger than 2 MB")
		return
	}
	old := ""
	mode := os.FileMode(0o644)
	if fi, err := os.Stat(p); err == nil {
		if fi.IsDir() {
			httpError(w, 400, "that path is a folder")
			return
		}
		if !in.Force && in.Mtime != fi.ModTime().UnixNano() {
			httpError(w, 409, "the file changed on disk since you opened it (probably the agent edited it); reload it, or save anyway")
			return
		}
		b, _ := os.ReadFile(p)
		old = string(b)
		mode = fi.Mode().Perm()
	} else if in.Mtime != 0 && !in.Force {
		httpError(w, 409, "the file was deleted on disk since you opened it")
		return
	}
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	tmp := p + ".sark-tmp"
	if err := os.WriteFile(tmp, []byte(in.Content), mode); err != nil {
		httpError(w, 400, err.Error())
		return
	}
	if err := os.Rename(tmp, p); err != nil {
		os.Remove(tmp)
		httpError(w, 400, err.Error())
		return
	}
	rel := strings.TrimPrefix(filepath.Clean("/"+in.Path), "/")
	if d := textdiff.Unified(rel, old, in.Content); d != "" {
		_ = s.st.AddProjectEdit(id, rel, d)
	}
	fi, _ := os.Stat(p)
	writeJSON(w, map[string]any{"ok": true, "mtime": fi.ModTime().UnixNano(), "pending_edits": s.st.PendingEditCount(id)})
}
