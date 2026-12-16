package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// site.db holds everything about members except the account itself, which is auth's: profiles,
// answers, events, quests, stickers, awards, feeds and notifications. Members are keyed by
// handle, which never changes.
const schema = `
CREATE TABLE IF NOT EXISTS profiles (
  handle     TEXT PRIMARY KEY COLLATE NOCASE,
  name       TEXT NOT NULL DEFAULT '',
  pronouns   TEXT NOT NULL DEFAULT '',
  bio        TEXT NOT NULL DEFAULT '',
  website    TEXT NOT NULL DEFAULT '',
  birthday   TEXT NOT NULL DEFAULT '',   -- MM-DD
  birthyear  INTEGER NOT NULL DEFAULT 0, -- kept, never shown
  place      TEXT NOT NULL DEFAULT '',
  socials    TEXT NOT NULL DEFAULT '[]', -- [{site, value, who}]
  shown      TEXT NOT NULL DEFAULT '{}', -- field -> everyone | members | me
  avatar     TEXT NOT NULL DEFAULT 'pink',
  picture    BLOB,                       -- an upload, as PNG; wins over avatar
  feed       TEXT NOT NULL DEFAULT '',   -- RSS or Atom; connecting one is opting in
  feed_ok    INTEGER NOT NULL DEFAULT 0, -- admin looked at it
  feed_hide  INTEGER NOT NULL DEFAULT 0,
  feed_err   TEXT NOT NULL DEFAULT '',
  ring       INTEGER NOT NULL DEFAULT 0, -- website is in the evil ring
  email_on   INTEGER NOT NULL DEFAULT 1,
  ntfy_on    INTEGER NOT NULL DEFAULT 0,
  ntfy_topic TEXT NOT NULL DEFAULT '',
  muted      TEXT NOT NULL DEFAULT '["login"]',
  answers    TEXT NOT NULL DEFAULT '',   -- become-evil answers, JSON
  answered   INTEGER,
  joined     INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS owners (    -- who an email hash belongs to, so events can match old entries
  email_hash TEXT PRIMARY KEY,
  handle     TEXT NOT NULL COLLATE NOCASE
);
CREATE TABLE IF NOT EXISTS signups (   -- old become-evil answers, waiting for their owner
  email_hash TEXT PRIMARY KEY,
  answers    TEXT NOT NULL,
  at         INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS events (
  name       TEXT PRIMARY KEY,
  title      TEXT NOT NULL DEFAULT '',
  blurb      TEXT NOT NULL DEFAULT '',
  kind       TEXT NOT NULL,              -- event | quest
  starts     INTEGER,
  ends       INTEGER,
  upstream   TEXT NOT NULL DEFAULT '',   -- its container, host:port; optional for quests
  organizers TEXT NOT NULL DEFAULT '',
  gives      TEXT NOT NULL DEFAULT '',   -- quests: sticker | badge
  rule       TEXT NOT NULL DEFAULT '',   -- quests: ship-site | first-post | manual
  paused     INTEGER NOT NULL DEFAULT 0,
  key_hash   TEXT NOT NULL DEFAULT '',   -- events report placings with their own key
  health     TEXT NOT NULL DEFAULT '',
  checked    INTEGER,
  created    INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS joins (
  event  TEXT NOT NULL REFERENCES events(name) ON DELETE CASCADE ON UPDATE CASCADE,
  handle TEXT NOT NULL COLLATE NOCASE,
  at     INTEGER NOT NULL,
  done   INTEGER,
  PRIMARY KEY (event, handle)
);
CREATE TABLE IF NOT EXISTS entries (   -- what events say members made, refreshed hourly
  event  TEXT NOT NULL,
  handle TEXT NOT NULL COLLATE NOCASE,
  title  TEXT NOT NULL,
  url    TEXT NOT NULL DEFAULT '',
  note   TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS stickers (
  id     INTEGER PRIMARY KEY,
  handle TEXT NOT NULL COLLATE NOCASE,
  quest  TEXT NOT NULL,
  owed   INTEGER NOT NULL,
  given  INTEGER,
  UNIQUE (handle, quest)
);
CREATE TABLE IF NOT EXISTS awards (
  id     INTEGER PRIMARY KEY,
  handle TEXT NOT NULL COLLATE NOCASE,
  title  TEXT NOT NULL,
  event  TEXT NOT NULL DEFAULT '',
  note   TEXT NOT NULL DEFAULT '',
  state  TEXT NOT NULL,                  -- reported | given
  at     INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS posts (
  handle TEXT NOT NULL COLLATE NOCASE,
  url    TEXT NOT NULL,
  title  TEXT NOT NULL,
  at     INTEGER NOT NULL,
  PRIMARY KEY (handle, url)
);
CREATE TABLE IF NOT EXISTS lists (
  name    TEXT PRIMARY KEY,
  handles TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS sends (
  id      INTEGER PRIMARY KEY,
  title   TEXT NOT NULL,
  body    TEXT NOT NULL,
  link    TEXT NOT NULL DEFAULT '',
  topic   TEXT NOT NULL,                 -- what a member mutes to skip it; '' = always arrives
  label   TEXT NOT NULL,                 -- who, in words
  handles TEXT NOT NULL,                 -- JSON, fixed when sent
  by      TEXT NOT NULL,
  due     INTEGER NOT NULL,
  state   TEXT NOT NULL,                 -- waiting | sent | cancelled
  result  TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS texts (
  key  TEXT PRIMARY KEY,
  body TEXT NOT NULL,
  at   INTEGER NOT NULL,
  by   TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS activity (
  id   INTEGER PRIMARY KEY,
  at   INTEGER NOT NULL,
  what TEXT NOT NULL
);`

type store struct {
	db  *sql.DB
	now func() time.Time
}

func openStore(path string) (*store, error) {
	db, err := sql.Open("sqlite", "file:"+path+
		"?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=temp_store(memory)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	// Pronouns and "where" were dropped from profiles (2026-12-15): nothing shows or edits
	// them any more, so nothing keeps them either. The columns stay, empty.
	if _, err := db.Exec(`UPDATE profiles SET pronouns = '', place = '' WHERE pronouns <> '' OR place <> ''`); err != nil {
		db.Close()
		return nil, err
	}
	return &store{db: db, now: time.Now}, nil
}

// unix and when turn times into columns and back; zero time is NULL.
func unix(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.Unix()
}

func when(n sql.NullInt64) time.Time {
	if !n.Valid {
		return time.Time{}
	}
	return time.Unix(n.Int64, 0)
}

func (s *store) log(what string) {
	s.db.Exec(`INSERT INTO activity (at, what) VALUES (?, ?)`, s.now().Unix(), what)
}

// ---- profiles

type social struct {
	Site  string `json:"site"`  // the link's name: its domain's main word
	Value string `json:"value"` // the link; older rows may hold a bare handle
	Who   string `json:"who"`
}

// Href is the link to open, or "" for an older row that holds a bare handle.
func (s social) Href() string {
	if strings.HasPrefix(s.Value, "https://") || strings.HasPrefix(s.Value, "http://") {
		return s.Value
	}
	return ""
}

type profile struct {
	Handle, Name, Bio, Website, Birthday string
	BirthYear                            int
	Socials                              []social
	Shown                                map[string]string
	Avatar                               string
	HasPicture                           bool
	Feed, FeedErr                        string
	FeedOK, FeedHide, Ring               bool
	EmailOn, NtfyOn                      bool
	NtfyTopic                            string
	Muted                                []string
	Answers                              *answers
	Answered, Joined                     time.Time
}

const profileCols = `handle, name, bio, website, birthday, birthyear, socials, shown, avatar,
  picture IS NOT NULL, feed, feed_ok, feed_hide, feed_err, ring, email_on, ntfy_on, ntfy_topic, muted, answers, answered, joined`

func scanProfile(row interface{ Scan(...any) error }) (*profile, error) {
	var p profile
	var socials, shown, muted, ans string
	var answered sql.NullInt64
	var joined int64
	err := row.Scan(&p.Handle, &p.Name, &p.Bio, &p.Website, &p.Birthday, &p.BirthYear,
		&socials, &shown, &p.Avatar, &p.HasPicture, &p.Feed, &p.FeedOK, &p.FeedHide, &p.FeedErr, &p.Ring,
		&p.EmailOn, &p.NtfyOn, &p.NtfyTopic, &muted, &ans, &answered, &joined)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	json.Unmarshal([]byte(socials), &p.Socials)
	json.Unmarshal([]byte(shown), &p.Shown)
	json.Unmarshal([]byte(muted), &p.Muted)
	if p.Socials == nil {
		p.Socials = []social{}
	}
	if p.Shown == nil {
		p.Shown = map[string]string{}
	}
	if ans != "" {
		p.Answers = &answers{}
		json.Unmarshal([]byte(ans), p.Answers)
	}
	p.Answered, p.Joined = when(answered), time.Unix(joined, 0)
	return &p, nil
}

// profile returns the member's profile, making an empty one the first time.
func (s *store) profile(handle string) (*profile, error) {
	if _, err := s.db.Exec(`INSERT OR IGNORE INTO profiles (handle, joined) VALUES (?, ?)`, handle, s.now().Unix()); err != nil {
		return nil, err
	}
	return scanProfile(s.db.QueryRow(`SELECT `+profileCols+` FROM profiles WHERE handle = ?`, handle))
}

// findProfile is profile without making one.
func (s *store) findProfile(handle string) (*profile, error) {
	return scanProfile(s.db.QueryRow(`SELECT `+profileCols+` FROM profiles WHERE handle = ?`, handle))
}

func (s *store) profiles() (map[string]*profile, error) {
	rows, err := s.db.Query(`SELECT ` + profileCols + ` FROM profiles`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]*profile{}
	for rows.Next() {
		p, err := scanProfile(rows)
		if err != nil {
			return nil, err
		}
		out[strings.ToLower(p.Handle)] = p
	}
	return out, rows.Err()
}

func (s *store) saveProfile(p *profile) error {
	socials, _ := json.Marshal(p.Socials)
	shown, _ := json.Marshal(p.Shown)
	muted, _ := json.Marshal(p.Muted)
	_, err := s.db.Exec(`UPDATE profiles SET name=?, bio=?, website=?, birthday=?, birthyear=?,
	  socials=?, shown=?, avatar=?, ring=?, email_on=?, ntfy_on=?, ntfy_topic=?, muted=? WHERE handle=?`,
		p.Name, p.Bio, p.Website, p.Birthday, p.BirthYear, string(socials), string(shown),
		p.Avatar, p.Ring, p.EmailOn, p.NtfyOn, p.NtfyTopic, string(muted), p.Handle)
	return err
}

func (s *store) setPicture(handle string, png []byte) error {
	var v any
	if png != nil {
		v = png
	}
	_, err := s.db.Exec(`UPDATE profiles SET picture = ? WHERE handle = ?`, v, handle)
	return err
}

func (s *store) picture(handle string) ([]byte, error) {
	var b []byte
	err := s.db.QueryRow(`SELECT picture FROM profiles WHERE handle = ?`, handle).Scan(&b)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return b, err
}

// setFeed connects (or with "" disconnects) a feed. A new address needs an admin's look again.
func (s *store) setFeed(handle, url string) error {
	_, err := s.db.Exec(`UPDATE profiles SET feed = ?, feed_ok = CASE WHEN feed = ? THEN feed_ok ELSE 0 END,
	  feed_hide = CASE WHEN feed = ? THEN feed_hide ELSE 0 END, feed_err = '' WHERE handle = ?`, url, url, url, handle)
	if err == nil && url == "" {
		_, err = s.db.Exec(`DELETE FROM posts WHERE handle = ?`, handle)
	}
	return err
}

func (s *store) judgeFeed(handle string, ok bool) error {
	_, err := s.db.Exec(`UPDATE profiles SET feed_ok = 1, feed_hide = ? WHERE handle = ?`, !ok, handle)
	return err
}

func (s *store) feedError(handle, msg string) {
	s.db.Exec(`UPDATE profiles SET feed_err = ? WHERE handle = ?`, msg, handle)
}

// ---- become-evil answers

type answers struct {
	First    string   `json:"first,omitempty"`
	Last     string   `json:"last,omitempty"`
	Days     []string `json:"days"`
	Evilness int      `json:"evilness"`
	Aspire   string   `json:"aspire,omitempty"`
	Comments string   `json:"comments,omitempty"`
	Sticker  string   `json:"sticker,omitempty"`
	Imported bool     `json:"imported,omitempty"`
}

func (s *store) saveAnswers(handle string, a *answers) error {
	b, _ := json.Marshal(a)
	_, err := s.db.Exec(`UPDATE profiles SET answers = ?, answered = ? WHERE handle = ?`, string(b), s.now().Unix(), handle)
	return err
}

func (s *store) addSignup(emailHash string, a *answers, at time.Time) (bool, error) {
	b, _ := json.Marshal(a)
	res, err := s.db.Exec(`INSERT OR IGNORE INTO signups (email_hash, answers, at) VALUES (?, ?, ?)`, emailHash, string(b), at.Unix())
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// claimSignup moves old answers, found by the email's hash, onto a new member's profile.
func (s *store) claimSignup(handle, emailHash string) (*answers, error) {
	var raw string
	var at int64
	err := s.db.QueryRow(`DELETE FROM signups WHERE email_hash = ? RETURNING answers, at`, emailHash).Scan(&raw, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var a answers
	json.Unmarshal([]byte(raw), &a)
	_, err = s.db.Exec(`UPDATE profiles SET answers = ?, answered = ?, name = CASE WHEN name = '' THEN ? ELSE name END
	  WHERE handle = ?`, raw, at, strings.TrimSpace(a.First+" "+a.Last), handle)
	return &a, err
}

func (s *store) unclaimed() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM signups`).Scan(&n)
	return n, err
}

// ---- events and quests

type event struct {
	Name, Title, Blurb, Kind string
	Starts, Ends             time.Time
	Upstream, Organizers     string
	Gives, Rule              string
	Paused                   bool
	HasKey                   bool
	Health                   string
	Checked, Created         time.Time
	Members, Finished        int // how many joined, and finished (quests)
}

func (e event) Quest() bool { return e.Kind == "quest" }

// State is how the event stands now: soon, open, ended (quests: always, paused).
func (e event) State(now time.Time) string {
	switch {
	case e.Quest() && e.Paused:
		return "paused"
	case e.Quest():
		return "always"
	case !e.Starts.IsZero() && now.Before(e.Starts):
		return "soon"
	case !e.Ends.IsZero() && now.After(e.Ends):
		return "ended"
	}
	return "open"
}

// Path is where it lives: an event's app at /events/<name>/, a quest's at /quests/<name>/.
// A quest with no app of its own is a row on the events page.
func (e event) Path() string {
	switch {
	case e.Quest() && e.Upstream == "":
		return "/events#" + e.Name
	case e.Quest():
		return "/quests/" + e.Name + "/"
	}
	return "/events/" + e.Name + "/"
}

func (e event) Name_() string { return e.Name }

const eventCols = `name, title, blurb, kind, starts, ends, upstream, organizers, gives, rule, paused, key_hash != '',
  health, checked, created,
  (SELECT count(*) FROM joins j WHERE j.event = e.name), (SELECT count(*) FROM joins j WHERE j.event = e.name AND done IS NOT NULL)`

func scanEvent(row interface{ Scan(...any) error }) (*event, error) {
	var e event
	var starts, ends, checked sql.NullInt64
	var created int64
	err := row.Scan(&e.Name, &e.Title, &e.Blurb, &e.Kind, &starts, &ends, &e.Upstream, &e.Organizers, &e.Gives,
		&e.Rule, &e.Paused, &e.HasKey, &e.Health, &checked, &created, &e.Members, &e.Finished)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	e.Starts, e.Ends, e.Checked, e.Created = when(starts), when(ends), when(checked), time.Unix(created, 0)
	return &e, err
}

// events lists events, newest first; quests after them.
func (s *store) events() ([]event, error) {
	rows, err := s.db.Query(`SELECT ` + eventCols + ` FROM events e ORDER BY kind = 'quest', coalesce(starts, created) DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []event{}
	for rows.Next() {
		e, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *e)
	}
	return out, rows.Err()
}

func (s *store) event(name string) (*event, error) {
	return scanEvent(s.db.QueryRow(`SELECT `+eventCols+` FROM events e WHERE name = ?`, name))
}

var errExists = errors.New("that name is taken")

func (s *store) addEvent(e *event) error {
	_, err := s.db.Exec(`INSERT INTO events (name, title, blurb, kind, starts, ends, upstream, organizers, gives, rule, created)
	  VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, e.Name, e.Title, e.Blurb, e.Kind, unix(e.Starts), unix(e.Ends),
		e.Upstream, e.Organizers, e.Gives, e.Rule, s.now().Unix())
	if err != nil && strings.Contains(err.Error(), "UNIQUE") {
		return errExists
	}
	return err
}

func (s *store) updateEvent(e *event) error {
	_, err := s.db.Exec(`UPDATE events SET title=?, blurb=?, starts=?, ends=?, upstream=?, organizers=?, gives=?, rule=?, paused=?
	  WHERE name=?`, e.Title, e.Blurb, unix(e.Starts), unix(e.Ends), e.Upstream, e.Organizers, e.Gives, e.Rule, e.Paused, e.Name)
	return err
}

func (s *store) deleteEvent(name string) error {
	_, err := s.db.Exec(`DELETE FROM events WHERE name = ?`, name)
	return err
}

func (s *store) setEventKey(name, hash string) error {
	_, err := s.db.Exec(`UPDATE events SET key_hash = ? WHERE name = ?`, hash, name)
	return err
}

// eventByKey finds the event a report came from.
func (s *store) eventByKey(hash string) (string, error) {
	var name string
	err := s.db.QueryRow(`SELECT name FROM events WHERE key_hash = ? AND key_hash != ''`, hash).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return name, err
}

func (s *store) setHealth(name, health string) {
	s.db.Exec(`UPDATE events SET health = ?, checked = ? WHERE name = ?`, health, s.now().Unix(), name)
}

// ---- joining

type join struct {
	Event, Handle string
	At, Done      time.Time
}

func (s *store) join(eventName, handle string) error {
	_, err := s.db.Exec(`INSERT OR IGNORE INTO joins (event, handle, at) VALUES (?, ?, ?)`, eventName, handle, s.now().Unix())
	return err
}

func (s *store) leave(eventName, handle string) error {
	_, err := s.db.Exec(`DELETE FROM joins WHERE event = ? AND handle = ?`, eventName, handle)
	return err
}

func (s *store) joins(where string, arg any) ([]join, error) {
	rows, err := s.db.Query(`SELECT event, handle, at, done FROM joins WHERE `+where+` ORDER BY at`, arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []join{}
	for rows.Next() {
		var j join
		var at int64
		var done sql.NullInt64
		if err := rows.Scan(&j.Event, &j.Handle, &at, &done); err != nil {
			return nil, err
		}
		j.At, j.Done = time.Unix(at, 0), when(done)
		out = append(out, j)
	}
	return out, rows.Err()
}

func (s *store) joinsOf(handle string) ([]join, error)    { return s.joins("handle = ?", handle) }
func (s *store) joinsTo(eventName string) ([]join, error) { return s.joins("event = ?", eventName) }

// finish marks a quest done for the member, once. It reports whether this call did it.
func (s *store) finish(quest, handle string) (bool, error) {
	res, err := s.db.Exec(`UPDATE joins SET done = ? WHERE event = ? AND handle = ? AND done IS NULL`, s.now().Unix(), quest, handle)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

func (s *store) unfinish(quest, handle string) error {
	_, err := s.db.Exec(`UPDATE joins SET done = NULL WHERE event = ? AND handle = ?`, quest, handle)
	return err
}

// ---- event entries

type entry struct {
	Event  string `json:"-"`
	Handle string `json:"handle"`
	Title  string `json:"title"`
	URL    string `json:"url"`
	Note   string `json:"note"`
}

func (s *store) setEntries(eventName string, list []entry) error {
	return s.tx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`DELETE FROM entries WHERE event = ?`, eventName); err != nil {
			return err
		}
		for _, e := range list {
			if _, err := tx.Exec(`INSERT INTO entries (event, handle, title, url, note) VALUES (?, ?, ?, ?, ?)`,
				eventName, e.Handle, e.Title, e.URL, e.Note); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *store) entryHandles(eventName string) ([]string, error) {
	rows, err := s.db.Query(`SELECT DISTINCT handle FROM entries WHERE event = ?`, eventName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

func (s *store) entriesOf(handle string) ([]entry, error) {
	rows, err := s.db.Query(`SELECT n.event, n.handle, n.title, n.url, n.note FROM entries n
	  LEFT JOIN events e ON e.name = n.event WHERE n.handle = ? ORDER BY coalesce(e.starts, e.created) DESC`, handle)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []entry{}
	for rows.Next() {
		var e entry
		if err := rows.Scan(&e.Event, &e.Handle, &e.Title, &e.URL, &e.Note); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ---- stickers

type sticker struct {
	ID          int64
	Handle      string
	Quest       string
	Owed, Given time.Time
}

func (s *store) owe(handle, quest string) error {
	_, err := s.db.Exec(`INSERT OR IGNORE INTO stickers (handle, quest, owed) VALUES (?, ?, ?)`, handle, quest, s.now().Unix())
	return err
}

func (s *store) stickers(where string, args ...any) ([]sticker, error) {
	rows, err := s.db.Query(`SELECT id, handle, quest, owed, given FROM stickers WHERE `+where+` ORDER BY owed`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []sticker{}
	for rows.Next() {
		var k sticker
		var owed int64
		var given sql.NullInt64
		if err := rows.Scan(&k.ID, &k.Handle, &k.Quest, &owed, &given); err != nil {
			return nil, err
		}
		k.Owed, k.Given = time.Unix(owed, 0), when(given)
		out = append(out, k)
	}
	return out, rows.Err()
}

func (s *store) owed() ([]sticker, error) { return s.stickers("given IS NULL") }

func (s *store) giveSticker(id int64, given bool) (*sticker, error) {
	var at any
	if given {
		at = s.now().Unix()
	}
	if _, err := s.db.Exec(`UPDATE stickers SET given = ? WHERE id = ?`, at, id); err != nil {
		return nil, err
	}
	list, err := s.stickers("id = ?", id)
	if err != nil || len(list) == 0 {
		return nil, err
	}
	return &list[0], nil
}

// ---- awards

type award struct {
	ID                         int64
	Handle, Title, Event, Note string
	State                      string
	At                         time.Time
}

func (s *store) addAward(a award) (int64, error) {
	res, err := s.db.Exec(`INSERT INTO awards (handle, title, event, note, state, at) VALUES (?, ?, ?, ?, ?, ?)`,
		a.Handle, a.Title, a.Event, a.Note, a.State, s.now().Unix())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *store) awards(where string, args ...any) ([]award, error) {
	rows, err := s.db.Query(`SELECT id, handle, title, event, note, state, at FROM awards WHERE `+where+` ORDER BY at DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []award{}
	for rows.Next() {
		var a award
		var at int64
		if err := rows.Scan(&a.ID, &a.Handle, &a.Title, &a.Event, &a.Note, &a.State, &at); err != nil {
			return nil, err
		}
		a.At = time.Unix(at, 0)
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *store) award(id int64) (*award, error) {
	list, err := s.awards("id = ?", id)
	if err != nil || len(list) == 0 {
		return nil, err
	}
	return &list[0], nil
}

func (s *store) setAwardState(id int64, state string) error {
	_, err := s.db.Exec(`UPDATE awards SET state = ? WHERE id = ?`, state, id)
	return err
}

// ---- feed posts

type post struct {
	Handle, URL, Title string
	At                 time.Time
}

func (s *store) addPosts(handle string, list []post) error {
	return s.tx(func(tx *sql.Tx) error {
		for _, p := range list {
			if _, err := tx.Exec(`INSERT INTO posts (handle, url, title, at) VALUES (?, ?, ?, ?)
			  ON CONFLICT (handle, url) DO UPDATE SET title = excluded.title`, handle, p.URL, p.Title, p.At.Unix()); err != nil {
				return err
			}
		}
		return nil
	})
}

// posts are the newest posts; handle "" means everyone's, skipping feeds an admin hid.
func (s *store) posts(handle string, limit int) ([]post, error) {
	rows, err := s.db.Query(`SELECT p.handle, p.url, p.title, p.at FROM posts p JOIN profiles f ON f.handle = p.handle
	  WHERE (? = '' OR p.handle = ?) AND f.feed_hide = 0 ORDER BY p.at DESC LIMIT ?`, handle, handle, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []post{}
	for rows.Next() {
		var p post
		var at int64
		if err := rows.Scan(&p.Handle, &p.URL, &p.Title, &at); err != nil {
			return nil, err
		}
		p.At = time.Unix(at, 0)
		out = append(out, p)
	}
	return out, rows.Err()
}

// ---- notify lists and sends

func (s *store) lists() (map[string][]string, error) {
	rows, err := s.db.Query(`SELECT name, handles FROM lists ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var name, handles string
		if err := rows.Scan(&name, &handles); err != nil {
			return nil, err
		}
		out[name] = strings.Fields(handles)
	}
	return out, rows.Err()
}

func (s *store) setList(name string, handles []string) error {
	if len(handles) == 0 {
		_, err := s.db.Exec(`DELETE FROM lists WHERE name = ?`, name)
		return err
	}
	_, err := s.db.Exec(`INSERT INTO lists (name, handles) VALUES (?, ?) ON CONFLICT (name) DO UPDATE SET handles = excluded.handles`,
		name, strings.Join(handles, " "))
	return err
}

type send struct {
	ID                       int64
	Title, Body, Link, Topic string
	Label, By, State, Result string
	Handles                  []string
	Due                      time.Time
}

func (s *store) queue(m send) (int64, error) {
	h, _ := json.Marshal(m.Handles)
	res, err := s.db.Exec(`INSERT INTO sends (title, body, link, topic, label, handles, by, due, state) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'waiting')`,
		m.Title, m.Body, m.Link, m.Topic, m.Label, string(h), m.By, m.Due.Unix())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *store) sends(where string, args ...any) ([]send, error) {
	rows, err := s.db.Query(`SELECT id, title, body, link, topic, label, handles, by, due, state, result FROM sends WHERE `+where+` ORDER BY due DESC LIMIT 50`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []send{}
	for rows.Next() {
		var m send
		var h string
		var due int64
		if err := rows.Scan(&m.ID, &m.Title, &m.Body, &m.Link, &m.Topic, &m.Label, &h, &m.By, &due, &m.State, &m.Result); err != nil {
			return nil, err
		}
		json.Unmarshal([]byte(h), &m.Handles)
		m.Due = time.Unix(due, 0)
		out = append(out, m)
	}
	return out, rows.Err()
}

// take claims a waiting send that's due, so it goes out exactly once.
func (s *store) take() (*send, error) {
	var id int64
	err := s.db.QueryRow(`UPDATE sends SET state = 'sending' WHERE id = (SELECT id FROM sends WHERE state = 'waiting' AND due <= ? ORDER BY due LIMIT 1) RETURNING id`, s.now().Unix()).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	list, err := s.sends("id = ?", id)
	if err != nil || len(list) == 0 {
		return nil, err
	}
	return &list[0], nil
}

func (s *store) sent(id int64, result string) {
	s.db.Exec(`UPDATE sends SET state = 'sent', result = ? WHERE id = ?`, result, id)
}

// cancel stops a send that hasn't gone out yet.
func (s *store) cancel(id int64) (bool, error) {
	res, err := s.db.Exec(`UPDATE sends SET state = 'cancelled' WHERE id = ? AND state = 'waiting'`, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

func (s *store) uncancel(id int64) error {
	_, err := s.db.Exec(`UPDATE sends SET state = 'waiting', due = ? WHERE id = ? AND state = 'cancelled'`, s.now().Add(10*time.Second).Unix(), id)
	return err
}

// ---- site text

type text struct {
	Body string
	At   time.Time
	By   string
}

func (s *store) text(key string) (*text, error) {
	var t text
	var at int64
	err := s.db.QueryRow(`SELECT body, at, by FROM texts WHERE key = ?`, key).Scan(&t.Body, &at, &t.By)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	t.At = time.Unix(at, 0)
	return &t, err
}

func (s *store) setText(key, body, by string) error {
	if body == "" {
		_, err := s.db.Exec(`DELETE FROM texts WHERE key = ?`, key)
		return err
	}
	_, err := s.db.Exec(`INSERT INTO texts (key, body, at, by) VALUES (?, ?, ?, ?)
	  ON CONFLICT (key) DO UPDATE SET body = excluded.body, at = excluded.at, by = excluded.by`, key, body, s.now().Unix(), by)
	return err
}

// ---- activity

type logEntry struct {
	At   time.Time `json:"at"`
	What string    `json:"what"`
}

func (s *store) activity(limit int) ([]logEntry, error) {
	rows, err := s.db.Query(`SELECT at, what FROM activity ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []logEntry{}
	for rows.Next() {
		var e logEntry
		var at int64
		if err := rows.Scan(&at, &e.What); err != nil {
			return nil, err
		}
		e.At = time.Unix(at, 0)
		out = append(out, e)
	}
	return out, rows.Err()
}

// forget removes what site keeps about a member whose account auth deleted.
func (s *store) forget(handle string) error {
	return s.tx(func(tx *sql.Tx) error {
		for _, q := range []string{
			`DELETE FROM profiles WHERE handle = ?`, `DELETE FROM joins WHERE handle = ?`, `DELETE FROM entries WHERE handle = ?`,
			`DELETE FROM stickers WHERE handle = ?`, `DELETE FROM awards WHERE handle = ?`, `DELETE FROM posts WHERE handle = ?`,
			`DELETE FROM owners WHERE handle = ?`,
		} {
			if _, err := tx.Exec(q, handle); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *store) sweep() {
	s.db.Exec(`DELETE FROM activity WHERE at < ?`, s.now().AddDate(0, -6, 0).Unix())
	s.db.Exec(`DELETE FROM sends WHERE due < ? AND state != 'waiting'`, s.now().AddDate(-1, 0, 0).Unix())
}

func (s *store) tx(fn func(*sql.Tx) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// RuleText says when a quest counts as done.
func (e event) RuleText() string { return quests[e.Rule] }

// Dates is "12 Dec – 20 Dec 2026", "25 Nov 2026" for one day, or what's known of it.
func (e event) Dates() string {
	switch {
	case e.Starts.IsZero() && e.Ends.IsZero():
		return ""
	case e.Ends.IsZero():
		return "from " + e.Starts.Format("2 Jan")
	case e.Starts.IsZero():
		return "until " + e.Ends.Format("2 Jan")
	}
	if e.Starts.Format("2006-01-02") == e.Ends.Format("2006-01-02") {
		return e.Ends.Format("2 Jan 2006") // a one-day event
	}
	return e.Starts.Format("2 Jan") + " – " + e.Ends.Format("2 Jan 2006")
}

// Shows is who sees a field: everyone, members or me.
func (p *profile) Shows(field string) string { return p.who(field) }

// Pic is the picture's address; it changes when the picture does, so caches never show an old one.
func (p *profile) Pic() string {
	v := p.Avatar
	if p.HasPicture {
		v = "up"
	}
	return "/members/" + p.Handle + "/picture?v=" + v
}

func (p *profile) Muting(key string) bool { return slices.Contains(p.Muted, key) }

// own records that an email hash is this member's. A hash is 64 hex characters or nothing.
func (s *store) own(hash, handle string) error {
	if len(hash) != 64 {
		return nil
	}
	_, err := s.db.Exec(`INSERT INTO owners (email_hash, handle) VALUES (?, ?)
		ON CONFLICT (email_hash) DO UPDATE SET handle = excluded.handle`, hash, handle)
	return err
}

// owners answers which of these hashes belong to a member: hash -> handle.
func (s *store) owners(hashes []string) (map[string]string, error) {
	out := map[string]string{}
	for _, h := range hashes {
		var handle string
		err := s.db.QueryRow(`SELECT handle FROM owners WHERE email_hash = ?`, h).Scan(&handle)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out[h] = handle
	}
	return out, nil
}

// hasAward: an event already reported this placing (events may send the same list again).
func (s *store) hasAward(handle, event, title string) bool {
	var n int
	s.db.QueryRow(`SELECT count(*) FROM awards WHERE handle = ? AND event = ? AND title = ?`, handle, event, title).Scan(&n)
	return n > 0
}
