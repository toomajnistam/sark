package store

import (
	"strings"
	"time"
)

// Persona bot: a second, public Telegram bot that talks like the owner.
// Its users and messages live only in these tables, never in the main chats.

const personaSchema = `
CREATE TABLE IF NOT EXISTS pb_users (
  tg_id INTEGER PRIMARY KEY, name TEXT NOT NULL DEFAULT '', username TEXT NOT NULL DEFAULT '',
  first_seen INTEGER NOT NULL, last_seen INTEGER NOT NULL, blocked INTEGER NOT NULL DEFAULT 0,
  noticed INTEGER NOT NULL DEFAULT 0, reset_after INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS pb_messages (
  id INTEGER PRIMARY KEY, tg_id INTEGER NOT NULL, role TEXT NOT NULL, content TEXT NOT NULL,
  cost REAL NOT NULL DEFAULT 0, created INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS pb_messages_user ON pb_messages(tg_id, id);
`

// PBUser is one person who talked to the persona bot.
type PBUser struct {
	TgID         int64   `json:"tg_id"`
	Name         string  `json:"name"`
	Username     string  `json:"username"`
	FirstSeen    int64   `json:"first_seen"`
	LastSeen     int64   `json:"last_seen"`
	Blocked      bool    `json:"blocked"`
	IsOwner      bool    `json:"is_owner"`
	TokensIn     int64   `json:"tokens_in"`
	TokensOut    int64   `json:"tokens_out"`
	TokensCached int64   `json:"tokens_cached"`
	Noticed      bool    `json:"-"`
	Messages     int     `json:"messages"`
	Cost         float64 `json:"cost"`
	LastText     string  `json:"last_text"`
}

// PBMessage is one line of a persona-bot conversation.
type PBMessage struct {
	ID           int64   `json:"id"`
	TgID         int64   `json:"tg_id"`
	Role         string  `json:"role"` // user | assistant
	Content      string  `json:"content"`
	Cost         float64 `json:"cost"`
	TokensIn     int     `json:"tokens_in"`
	TokensOut    int     `json:"tokens_out"`
	TokensCached int     `json:"tokens_cached"`
	Created      int64   `json:"created"`
}

func (s *Store) initPersona() error {
	if _, err := s.db.Exec(personaSchema); err != nil {
		return err
	}
	for _, c := range [][3]string{
		{"pb_messages", "tokens_in", "INTEGER NOT NULL DEFAULT 0"},
		{"pb_messages", "tokens_out", "INTEGER NOT NULL DEFAULT 0"},
		{"pb_users", "is_owner", "INTEGER NOT NULL DEFAULT 0"},
		{"pb_messages", "tokens_cached", "INTEGER NOT NULL DEFAULT 0"},
	} {
		if _, err := s.addColumn(c[0], c[1], c[2]); err != nil {
			return err
		}
	}
	return nil
}

// PBSetOwner marks a user as the owner: their own messages teach the bot's voice.
func (s *Store) PBSetOwner(id int64, b bool) error {
	_, err := s.db.Exec(`UPDATE pb_users SET is_owner=? WHERE tg_id=?`, b, id)
	return err
}

// PBIsOwner reports whether a user is marked as the owner.
func (s *Store) PBIsOwner(id int64) bool {
	var b bool
	_ = s.db.QueryRow(`SELECT is_owner FROM pb_users WHERE tg_id=?`, id).Scan(&b)
	return b
}

// PBOwnerLines returns the newest messages the owner wrote to the bot, oldest
// first, up to about maxChars characters in total. A sticker the owner sent
// carries the bot line it answered, so the bot learns when each one fits.
func (s *Store) PBOwnerLines(maxChars int) ([]string, error) {
	rows, err := s.db.Query(`SELECT m.tg_id,m.role,m.content FROM pb_messages m JOIN pb_users u ON u.tg_id=m.tg_id
		WHERE u.is_owner=1 ORDER BY m.id DESC LIMIT 6000`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type row struct {
		chat          int64
		role, content string
	}
	var all []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.chat, &r.role, &r.content); err != nil {
			return nil, err
		}
		all = append(all, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []string
	n := 0
	for i, r := range all { // newest first
		if r.role != "user" {
			continue
		}
		line := r.content
		if strings.HasPrefix(line, "[sticker ") && i+1 < len(all) && all[i+1].chat == r.chat && all[i+1].role == "assistant" {
			prev := []rune(strings.ReplaceAll(all[i+1].content, "\n", " "))
			if len(prev) > 120 {
				prev = append(prev[:120], '…')
			}
			line = "(after bot said: " + string(prev) + ") " + line
		}
		n += len([]rune(line)) + 1
		if n > maxChars {
			break
		}
		out = append(out, line)
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

// PBTouchUser records a user (creating them on first contact) and returns
// whether they are blocked and whether they already got the notice.
func (s *Store) PBTouchUser(id int64, name, username string) (blocked, noticed bool, err error) {
	now := time.Now().Unix()
	if _, err = s.db.Exec(`INSERT INTO pb_users(tg_id,name,username,first_seen,last_seen) VALUES(?,?,?,?,?)
		ON CONFLICT(tg_id) DO UPDATE SET name=excluded.name, username=excluded.username, last_seen=excluded.last_seen`,
		id, name, username, now, now); err != nil {
		return
	}
	err = s.db.QueryRow(`SELECT blocked, noticed FROM pb_users WHERE tg_id=?`, id).Scan(&blocked, &noticed)
	return
}

func (s *Store) PBSetNoticed(id int64) error {
	_, err := s.db.Exec(`UPDATE pb_users SET noticed=1 WHERE tg_id=?`, id)
	return err
}

func (s *Store) PBSetBlocked(id int64, b bool) error {
	_, err := s.db.Exec(`UPDATE pb_users SET blocked=? WHERE tg_id=?`, b, id)
	return err
}

// PBResetContext makes the bot forget earlier messages of a user (they stay stored).
func (s *Store) PBResetContext(id int64) error {
	var last int64
	_ = s.db.QueryRow(`SELECT COALESCE(MAX(id),0) FROM pb_messages WHERE tg_id=?`, id).Scan(&last)
	_, err := s.db.Exec(`UPDATE pb_users SET reset_after=? WHERE tg_id=?`, last, id)
	return err
}

func (s *Store) PBAddMessage(m *PBMessage) error {
	m.Created = time.Now().Unix()
	r, err := s.db.Exec(`INSERT INTO pb_messages(tg_id,role,content,cost,tokens_in,tokens_out,tokens_cached,created) VALUES(?,?,?,?,?,?,?,?)`, m.TgID, m.Role, m.Content, m.Cost, m.TokensIn, m.TokensOut, m.TokensCached, m.Created)
	if err != nil {
		return err
	}
	m.ID, _ = r.LastInsertId()
	return nil
}

// PBHistory returns the latest n messages of a user since their last reset, oldest first.
func (s *Store) PBHistory(id int64, n int) ([]PBMessage, error) {
	rows, err := s.db.Query(`SELECT id,tg_id,role,content,cost,tokens_in,tokens_out,tokens_cached,created FROM (
		SELECT * FROM pb_messages WHERE tg_id=? AND id > (SELECT reset_after FROM pb_users WHERE tg_id=?) ORDER BY id DESC LIMIT ?) ORDER BY id`, id, id, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PBMessage
	for rows.Next() {
		var m PBMessage
		if err := rows.Scan(&m.ID, &m.TgID, &m.Role, &m.Content, &m.Cost, &m.TokensIn, &m.TokensOut, &m.TokensCached, &m.Created); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// PBMessages returns every stored message of a user, oldest first (for the owner).
func (s *Store) PBMessages(id int64, limit int) ([]PBMessage, error) {
	rows, err := s.db.Query(`SELECT id,tg_id,role,content,cost,tokens_in,tokens_out,tokens_cached,created FROM (
		SELECT * FROM pb_messages WHERE tg_id=? ORDER BY id DESC LIMIT ?) ORDER BY id`, id, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PBMessage
	for rows.Next() {
		var m PBMessage
		if err := rows.Scan(&m.ID, &m.TgID, &m.Role, &m.Content, &m.Cost, &m.TokensIn, &m.TokensOut, &m.TokensCached, &m.Created); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// PBUsage reports a user's messages and cost since t (id 0 = everyone).
func (s *Store) PBUsage(id int64, since int64) (msgs int, cost float64, err error) {
	q := `SELECT COUNT(CASE WHEN role='user' THEN 1 END), COALESCE(SUM(cost),0) FROM pb_messages WHERE created>=?`
	args := []any{since}
	if id != 0 {
		q += ` AND tg_id=?`
		args = append(args, id)
	}
	err = s.db.QueryRow(q, args...).Scan(&msgs, &cost)
	return
}

// PBUsers lists everyone who talked to the bot, most recent first.
func (s *Store) PBUsers() ([]PBUser, error) {
	rows, err := s.db.Query(`SELECT u.tg_id,u.name,u.username,u.first_seen,u.last_seen,u.blocked,u.is_owner,
		(SELECT COALESCE(SUM(tokens_in),0) FROM pb_messages m WHERE m.tg_id=u.tg_id),
		(SELECT COALESCE(SUM(tokens_out),0) FROM pb_messages m WHERE m.tg_id=u.tg_id),
		(SELECT COALESCE(SUM(tokens_cached),0) FROM pb_messages m WHERE m.tg_id=u.tg_id),
		(SELECT COUNT(*) FROM pb_messages m WHERE m.tg_id=u.tg_id AND m.role='user'),
		(SELECT COALESCE(SUM(cost),0) FROM pb_messages m WHERE m.tg_id=u.tg_id),
		COALESCE((SELECT content FROM pb_messages m WHERE m.tg_id=u.tg_id AND m.role='user' ORDER BY id DESC LIMIT 1),'')
		FROM pb_users u ORDER BY u.last_seen DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PBUser
	for rows.Next() {
		var u PBUser
		if err := rows.Scan(&u.TgID, &u.Name, &u.Username, &u.FirstSeen, &u.LastSeen, &u.Blocked, &u.IsOwner, &u.TokensIn, &u.TokensOut, &u.TokensCached, &u.Messages, &u.Cost, &u.LastText); err != nil {
			return nil, err
		}
		if r := []rune(u.LastText); len(r) > 80 {
			u.LastText = string(r[:80]) + "…"
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// PBDeleteUser removes a user and all their messages.
func (s *Store) PBDeleteUser(id int64) error {
	if _, err := s.db.Exec(`DELETE FROM pb_messages WHERE tg_id=?`, id); err != nil {
		return err
	}
	_, err := s.db.Exec(`DELETE FROM pb_users WHERE tg_id=?`, id)
	return err
}
