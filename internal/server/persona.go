package server

import (
	"net/http"
	"time"

	"github.com/toomajnistam/sark/internal/pbot"
)

func (s *Server) getPersona(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{"config": s.pb.Config(), "status": s.pb.Status(), "stickers": s.pb.StickerCount()})
}

func (s *Server) personaClearStickers(w http.ResponseWriter, r *http.Request) {
	if err := s.pb.ClearStickers(); err != nil {
		httpError(w, 500, err.Error())
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) putPersona(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Token  *string      `json:"token"`
		Config *pbot.Config `json:"config"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if in.Config != nil {
		if err := s.pb.SaveConfig(*in.Config); err != nil {
			httpError(w, 400, err.Error())
			return
		}
	}
	if in.Token != nil {
		if err := s.pb.SetToken(r.Context(), *in.Token); err != nil {
			httpError(w, 400, err.Error())
			return
		}
	}
	for i := 0; i < 20 && s.pb.Config().Enabled && s.pb.Status().HasToken && !s.pb.Status().Connected; i++ {
		time.Sleep(100 * time.Millisecond)
	}
	s.getPersona(w, r)
}

func (s *Server) personaUsers(w http.ResponseWriter, r *http.Request) {
	u, err := s.st.PBUsers()
	if err != nil {
		httpError(w, 500, err.Error())
		return
	}
	if u == nil {
		writeJSON(w, []any{})
		return
	}
	writeJSON(w, u)
}

func (s *Server) personaMessages(w http.ResponseWriter, r *http.Request) {
	m, err := s.st.PBMessages(pathID(r), 2000)
	if err != nil {
		httpError(w, 500, err.Error())
		return
	}
	if m == nil {
		writeJSON(w, []any{})
		return
	}
	writeJSON(w, m)
}

func (s *Server) personaBlock(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Blocked bool `json:"blocked"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if err := s.st.PBSetBlocked(pathID(r), in.Blocked); err != nil {
		httpError(w, 500, err.Error())
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) personaDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.st.PBDeleteUser(pathID(r)); err != nil {
		httpError(w, 500, err.Error())
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) personaOwner(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Owner bool `json:"owner"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if err := s.st.PBSetOwner(pathID(r), in.Owner); err != nil {
		httpError(w, 500, err.Error())
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}
