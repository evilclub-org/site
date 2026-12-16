package main

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// authAPI is what site asks auth. Site never sees an email address: it sends by handle.
type authAPI interface {
	members() ([]authMember, error)
	activity(limit int) ([]logEntry, error)
	send(handles []string, subject, text, link string) (sendResult, error)
}

type authMember struct {
	Handle string    `json:"handle"`
	Role   string    `json:"role"`
	Joined time.Time `json:"joined"`
	Seen   time.Time `json:"seen"`
}

type sendResult struct {
	Sent    int      `json:"sent"`
	Failed  []string `json:"failed"`
	Missing []string `json:"missing"`
}

type authClient struct {
	base, key string
	c         *http.Client

	mu     sync.Mutex
	cache  []authMember
	cached time.Time
}

func (c *authClient) do(method, path string, body, out any) error {
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.base+path, r)
	if err != nil {
		return err
	}
	req.Header.Set("X-Evil-Key", c.key)
	req.Header.Set("Content-Type", "application/json")
	res, err := c.c.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("auth %s: %s", path, res.Status)
	}
	return json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(out)
}

// stale makes the next members() ask auth again: someone joined or left.
func (c *authClient) stale() {
	c.mu.Lock()
	c.cached = time.Time{}
	c.mu.Unlock()
}

// members is cached for a minute: every members page needs it, and it changes rarely.
func (c *authClient) members() ([]authMember, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if time.Since(c.cached) < time.Minute {
		return c.cache, nil
	}
	var list []authMember
	if err := c.do("GET", "/_auth/members", nil, &list); err != nil {
		if c.cache != nil {
			log.Printf("members: %v (showing the last list)", err)
			return c.cache, nil
		}
		return nil, err
	}
	c.cache, c.cached = list, time.Now()
	return list, nil
}

func (c *authClient) activity(limit int) ([]logEntry, error) {
	var list []logEntry
	err := c.do("GET", fmt.Sprintf("/_auth/activity?limit=%d", limit), nil, &list)
	return list, err
}

func (c *authClient) send(handles []string, subject, text, link string) (sendResult, error) {
	var res sendResult
	err := c.do("POST", "/_auth/send", map[string]any{"handles": handles, "subject": subject, "text": text, "link": link}, &res)
	return res, err
}

// demoAuth stands in for auth in DEMO mode: a few members, and emails that only go to the log.
type demoAuth struct {
	mu   sync.Mutex
	list []authMember
}

// newDemoAuth starts with nobody: a member exists once someone logs in as them.
func newDemoAuth() *demoAuth { return &demoAuth{list: []authMember{}} }

func (d *demoAuth) add(handle, role string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := time.Now()
	for i, m := range d.list {
		if m.Handle == handle {
			d.list[i].Role, d.list[i].Seen = role, now
			return
		}
	}
	d.list = append(d.list, authMember{handle, role, now, now})
}

func (d *demoAuth) members() ([]authMember, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]authMember(nil), d.list...), nil
}

func (d *demoAuth) activity(int) ([]logEntry, error) {
	return []logEntry{}, nil
}

func (d *demoAuth) send(handles []string, subject, _, _ string) (sendResult, error) {
	log.Printf("demo email to %v: %s", handles, subject)
	return sendResult{Sent: len(handles), Failed: []string{}, Missing: []string{}}, nil
}

// memberMap is auth's member list by lowercased handle.
func (a *app) memberMap() (map[string]authMember, []authMember, error) {
	list, err := a.auth.members()
	if err != nil {
		return nil, nil, err
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Joined.Before(list[j].Joined) })
	m := make(map[string]authMember, len(list))
	for _, u := range list {
		m[strings.ToLower(u.Handle)] = u
	}
	return m, list, nil
}

// ---- the other direction: auth and events call site

// internal checks INTERNAL_KEY, for calls from auth.
func (a *app) internal(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		got := r.Header.Get("X-Evil-Key")
		if a.key == "" || subtle.ConstantTimeCompare([]byte(got), []byte(a.key)) != 1 {
			http.Error(w, "no", http.StatusForbidden)
			return
		}
		h(w, r)
	}
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(v); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

// hookJoined: someone picked a handle. Old become-evil answers move over, and the welcome
// email goes out.
func (a *app) hookJoined(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Handle    string `json:"handle"`
		EmailHash string `json:"email_hash"`
	}
	if !readJSON(w, r, &in) || in.Handle == "" {
		return
	}
	if c, ok := a.auth.(*authClient); ok {
		c.stale()
	}
	if _, err := a.db.profile(in.Handle); err != nil {
		a.fail(w, r, err)
		return
	}
	if err := a.db.own(in.EmailHash, in.Handle); err != nil {
		log.Printf("owner for @%s: %v", in.Handle, err)
	}
	old, err := a.db.claimSignup(in.Handle, in.EmailHash)
	if err != nil {
		log.Printf("claim sign-up for @%s: %v", in.Handle, err)
	}
	if old != nil {
		a.db.log("@" + in.Handle + " got their old sign-up answers back")
	}
	a.welcome(in.Handle, old)
	w.WriteHeader(http.StatusNoContent)
}

func (a *app) welcome(handle string, old *answers) {
	if a.set.get("WELCOME_EMAIL") != "on" {
		return
	}
	first := handle
	if old != nil && old.First != "" {
		first = old.First
	}
	subject := a.textOr("welcome_subject", handle)
	body := a.textOr("welcome", handle)
	body = strings.ReplaceAll(body, "{first}", first)
	go func() {
		if _, err := a.auth.send([]string{handle}, subject, body, "/hello"); err != nil {
			log.Printf("welcome @%s: %v", handle, err)
		}
	}()
}

// hookLogin: a member logged in somewhere. They hear about it if they asked to.
func (a *app) hookLogin(w http.ResponseWriter, r *http.Request) {
	var in struct{ Handle, Device string }
	if !readJSON(w, r, &in) || in.Handle == "" {
		return
	}
	a.notifyNow([]string{in.Handle}, "login", "new login", "@"+in.Handle+" logged in on "+in.Device+". Not you? Log it out on your account page.", "/me")
	w.WriteHeader(http.StatusNoContent)
}

// hookGone: auth deleted an account; site forgets the member too.
func (a *app) hookGone(w http.ResponseWriter, r *http.Request) {
	var in struct{ Handle string }
	if !readJSON(w, r, &in) || in.Handle == "" {
		return
	}
	if c, ok := a.auth.(*authClient); ok {
		c.stale()
	}
	if err := a.db.forget(in.Handle); err != nil {
		a.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// hookText serves site text other apps show, like the note under auth's login form.
func (a *app) hookText(w http.ResponseWriter, r *http.Request) {
	// a text that was never edited (or was reset) is its default, so auth doesn't keep an old one
	key := r.PathValue("key")
	t, err := a.db.text(key)
	if err != nil {
		http.Error(w, "text unavailable", http.StatusInternalServerError)
		return
	}
	body := ""
	if t != nil {
		body = t.Body
	} else if d := textDefFor(key); d != nil {
		body = d.Default
	} else {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	io.WriteString(w, body)
}

func keyHash(key string) string {
	h := sha256.Sum256([]byte(key))
	return hex.EncodeToString(h[:])
}

// eventReport takes placings from an event, sent with its own EVENT_KEY. They wait for an
// admin before they show anywhere, so a broken or naughty event can't hand out awards.
//
//	POST /_site/report  X-Event-Key: …  {"placings": [{"handle": "nyx", "title": "1st place", "note": "bot: minimax"}]}
func (a *app) eventReport(w http.ResponseWriter, r *http.Request) {
	name := a.eventFrom(w, r)
	if name == "" {
		return
	}
	var in struct {
		Placings []struct{ Handle, Title, Note string } `json:"placings"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	members, _, err := a.memberMap()
	if err != nil {
		http.Error(w, "try again", http.StatusServiceUnavailable)
		return
	}
	n := 0
	for _, p := range in.Placings {
		u, ok := members[strings.ToLower(strings.TrimPrefix(p.Handle, "@"))]
		title := clip(p.Title, 40)
		if !ok || title == "" || n >= 50 || a.db.hasAward(u.Handle, name, title) {
			continue
		}
		if _, err := a.db.addAward(award{Handle: u.Handle, Title: title, Event: name, Note: clip(p.Note, 120), State: "reported"}); err != nil {
			a.fail(w, r, err)
			return
		}
		n++
	}
	if n > 0 {
		a.db.log(fmt.Sprintf("event %s reported %d placings", name, n))
		a.alert("placings to check", fmt.Sprintf("%s reported %d placings", name, n), "/admin/awards")
	}
	writeJSON(w, map[string]int{"taken": n})
}

// eventFrom is the event whose EVENT_KEY came with the request, or "" (and a 403 sent).
func (a *app) eventFrom(w http.ResponseWriter, r *http.Request) string {
	key := r.Header.Get("X-Event-Key")
	name := ""
	if key != "" {
		name, _ = a.db.eventByKey(keyHash(key))
	}
	if name == "" {
		http.Error(w, "no", http.StatusForbidden)
	}
	return name
}

// eventClaims tells an event which of the email hashes it holds belong to members now, so
// entries from before the club had accounts (input) can show their owner. It answers only
// for hashes the event sends; it never lists anyone.
//
//	POST /_site/claims  X-Event-Key: …  {"hashes": ["<sha256 of the email>", …]} → {"<hash>": "nyx"}
func (a *app) eventClaims(w http.ResponseWriter, r *http.Request) {
	if a.eventFrom(w, r) == "" {
		return
	}
	var in struct {
		Hashes []string `json:"hashes"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if len(in.Hashes) > 2000 {
		http.Error(w, "at most 2000 at once", http.StatusRequestEntityTooLarge)
		return
	}
	out, err := a.db.owners(in.Hashes)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	writeJSON(w, out)
}

func clip(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}
