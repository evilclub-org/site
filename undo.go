package main

import (
	"crypto/rand"
	"net/http"
	"sync"
	"time"

	"github.com/evilclub-org/kit/evil"
	"github.com/evilclub-org/kit/ui"
)

// Instead of "are you sure?", every change says what it did in the status bar, with undo.
// Each member has one last action; undo runs its inverse once, within 10 minutes. It lives in
// memory: a restart forgets it, which is fine for a button that says "just now".
type undos struct {
	mu   sync.Mutex
	last map[string]*undoable
}

type undoable struct {
	text, token string
	at          time.Time
	page        string       // where it was first shown; any other page means it's been seen
	undo        func() error // nil: nothing to undo, just say what happened
	undone      bool
}

func newUndos() *undos { return &undos{last: map[string]*undoable{}} }

const undoLife = 10 * time.Minute

// did records what the member just did and how to take it back.
func (u *undos) did(handle, text string, undo func() error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.last[handle] = &undoable{text: text, token: rand.Text()[:16], at: time.Now(), undo: undo}
}

// status is the bar for the page at path: what the member just did, with undo. It shows on
// the page they land on after doing it (and that page's own refreshes), and goes away once
// they move to another page, so it doesn't follow them around.
func (u *undos) status(handle, path string) *ui.Status {
	u.mu.Lock()
	defer u.mu.Unlock()
	l := u.last[handle]
	if l == nil || time.Since(l.at) > undoLife {
		return nil
	}
	if l.page == "" {
		l.page = path
	} else if l.page != path {
		delete(u.last, handle)
		return nil
	}
	s := &ui.Status{Text: l.text}
	if l.undo != nil && !l.undone {
		s.Undo = "/undo/" + l.token
	}
	return s
}

func (a *app) undoDo(w http.ResponseWriter, r *http.Request, me evil.User) {
	a.undo.mu.Lock()
	l := a.undo.last[me.Handle]
	ok := l != nil && l.token == r.PathValue("token") && !l.undone && l.undo != nil && time.Since(l.at) <= undoLife
	if ok {
		l.undone = true
	}
	a.undo.mu.Unlock()
	if !ok {
		a.undo.did(me.Handle, "too late to undo that", nil)
	} else if err := l.undo(); err != nil {
		a.fail(w, r, err)
		return
	} else {
		a.undo.did(me.Handle, "undone: "+l.text, nil)
		a.logAs(me, "undid: %s", l.text)
	}
	a.back(w, r, backTo(r, "/"))
}

// backTo is the page the form came from, if it's on this site.
func backTo(r *http.Request, def string) string {
	if ref := r.Header.Get("Referer"); ref != "" {
		if i := len(r.Host); i > 0 {
			for _, scheme := range []string{"https://", "http://"} {
				if p := scheme + r.Host; len(ref) > len(p) && ref[:len(p)] == p && ref[len(p)] == '/' {
					return ref[len(p):]
				}
			}
		}
	}
	return def
}
