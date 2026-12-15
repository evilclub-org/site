package main

import (
	"crypto/rand"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/evilclub-org/kit/evil"
	"github.com/evilclub-org/kit/ui"
)

// A message reaches each member the way they chose on /me/notify: email (through auth, which
// knows the address), ntfy on their phone, or both. Each message has a topic; a member who
// muted it doesn't get it. Topic "" is an admin writing to them directly, and always arrives.

type topic struct{ Key, Name, Note string }

var baseTopics = []topic{
	{"events", "new events", "when one is announced"},
	{"awards", "awards and stickers", "when you get one"},
	{"news", "club news", "from admins, a few a term"},
	{"login", "login alerts", "a new device logs in"},
}

// topicsFor is the base topics plus one per event or quest the member joined.
func (a *app) topicsFor(handle string) []topic {
	out := slices.Clone(baseTopics)
	joins, _ := a.db.joinsOf(handle)
	for _, j := range joins {
		kind := "event you joined"
		if e, _ := a.db.event(j.Event); e != nil && e.Quest() {
			kind = "quest you joined"
		}
		out = append(out, topic{"event:" + j.Event, j.Event, kind})
	}
	return out
}

// notifyNow sends at once, skipping the queue: for things that happen to one member.
func (a *app) notifyNow(handles []string, topic, title, body, link string) string {
	return a.deliver(send{Handles: handles, Topic: topic, Title: title, Body: body, Link: link})
}

// queue sends after a short wait, so undo in the status bar can still stop it.
func (a *app) queue(m send, wait time.Duration) (int64, error) {
	m.Due = a.now().Add(wait)
	return a.db.queue(m)
}

func (a *app) deliverDue() {
	for {
		m, err := a.db.take()
		if err != nil {
			log.Printf("send queue: %v", err)
			return
		}
		if m == nil {
			return
		}
		a.db.sent(m.ID, a.deliver(*m))
	}
}

// deliver sends one message to each member their way, and says how it went.
func (a *app) deliver(m send) string {
	profiles, err := a.db.profiles()
	if err != nil {
		return "failed: " + err.Error()
	}
	var mail []string
	phones, muted, failed := 0, 0, 0
	for _, h := range m.Handles {
		p := profiles[strings.ToLower(h)]
		if p == nil {
			p = &profile{Handle: h, EmailOn: true, Muted: []string{"login"}} // never opened their settings
		}
		if m.Topic != "" && slices.Contains(p.Muted, m.Topic) {
			muted++
			continue
		}
		if p.EmailOn {
			mail = append(mail, p.Handle)
		}
		if p.NtfyOn && p.NtfyTopic != "" {
			if err := a.ntfy(p.NtfyTopic, m.Title, m.Body, m.Link); err != nil {
				log.Printf("ntfy @%s: %v", p.Handle, err)
				failed++
			} else {
				phones++
			}
		}
	}
	emailed := 0
	if len(mail) > 0 {
		res, err := a.auth.send(mail, m.Title, m.Body, m.Link)
		if err != nil {
			log.Printf("email: %v", err)
			failed += len(mail)
		} else {
			emailed = res.Sent
			failed += len(res.Failed)
		}
	}
	out := fmt.Sprintf("%d by email, %d by ntfy", emailed, phones)
	if muted > 0 {
		out += fmt.Sprintf(", %d muted it", muted)
	}
	if failed > 0 {
		out += fmt.Sprintf(", %d failed", failed)
	}
	return out
}

// ntfyPost sends to an ntfy topic. Header values must be ASCII, so the title is cleaned and
// everything else goes in the body.
func (a *app) ntfyPost(topic, title, body, link string) error {
	req, err := http.NewRequest("POST", strings.TrimSuffix(a.set.get("NTFY_SERVER"), "/")+"/"+url.PathEscape(topic), strings.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Title", ascii(title))
	if link != "" {
		req.Header.Set("Click", ascii(a.site+link))
	}
	res, err := a.web.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("ntfy: %s", res.Status)
	}
	return nil
}

func ascii(s string) string {
	return strings.Map(func(r rune) rune {
		if r > unicode.MaxASCII || unicode.IsControl(r) {
			return '?'
		}
		return r
	}, s)
}

// alert tells the admins on their shared ntfy topic, if one is set.
func (a *app) alert(title, body, link string) {
	if t := a.set.get("NTFY_TOPIC"); t != "" {
		go func() {
			if err := a.ntfy(t, "evil club: "+title, body, link); err != nil {
				log.Printf("admin alert: %v", err)
			}
		}()
	}
}

func newTopic() string { return "evilclub-" + strings.ToLower(rand.Text()[:16]) }

// ---- a member's own settings: /me/notify

type notifyData struct {
	P      *profile
	Topics []topicRow
	Server string // the ntfy server, https://ntfy.sh unless NTFY_SERVER says otherwise
	Host   string // its host, for the ntfy:// link that opens the app
	Tested bool
}

type topicRow struct {
	topic
	On bool
}

func (a *app) notifyPage(w http.ResponseWriter, r *http.Request, me evil.User) {
	p, err := a.db.profile(me.Handle)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	d := notifyData{P: p, Server: strings.TrimSuffix(a.set.get("NTFY_SERVER"), "/"), Tested: r.URL.Query().Has("tested")}
	if d.Server == "" {
		d.Server = "https://ntfy.sh"
	}
	d.Host = strings.TrimPrefix(strings.TrimPrefix(d.Server, "https://"), "http://")
	for _, t := range a.topicsFor(me.Handle) {
		d.Topics = append(d.Topics, topicRow{t, !slices.Contains(p.Muted, t.Key)})
	}
	a.render(w, r, "notify", ui.Page{Title: "notifications", Path: "~/me/notify", Width: "narrow", Side: meSide, Current: "notifications", Data: d})
}

func (a *app) notifySave(w http.ResponseWriter, r *http.Request, me evil.User) {
	p, err := a.db.profile(me.Handle)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	before := *p
	p.EmailOn = r.FormValue("email") == "on" // the phone has its own switch: notifyPhone
	p.Muted = []string{}
	for _, t := range a.topicsFor(me.Handle) {
		if r.FormValue("t-"+t.Key) != "on" {
			p.Muted = append(p.Muted, t.Key)
		}
	}
	if err := a.db.saveProfile(p); err != nil {
		a.fail(w, r, err)
		return
	}
	a.undo.did(me.Handle, "saved how you hear from the club", func() error {
		cur, err := a.db.profile(me.Handle)
		if err != nil {
			return err
		}
		cur.EmailOn, cur.NtfyOn, cur.Muted = before.EmailOn, before.NtfyOn, before.Muted
		return a.db.saveProfile(cur)
	})
	a.back(w, r, "/me/notify")
}

// notifyPhone turns phone notifications on (making a private topic the first time) or off.
func (a *app) notifyPhone(w http.ResponseWriter, r *http.Request, me evil.User) {
	p, err := a.db.profile(me.Handle)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	was := p.NtfyOn
	p.NtfyOn = r.FormValue("on") == "1"
	if p.NtfyOn && p.NtfyTopic == "" {
		p.NtfyTopic = newTopic()
	}
	if err := a.db.saveProfile(p); err != nil {
		a.fail(w, r, err)
		return
	}
	text := "phone notifications are on: follow the steps below"
	if !p.NtfyOn {
		text = "phone notifications are off"
	}
	a.undo.did(me.Handle, text, func() error {
		cur, err := a.db.profile(me.Handle)
		if err != nil {
			return err
		}
		cur.NtfyOn = was
		return a.db.saveProfile(cur)
	})
	a.back(w, r, "/me/notify")
}

func (a *app) notifyTest(w http.ResponseWriter, r *http.Request, me evil.User) {
	p, err := a.db.profile(me.Handle)
	if err != nil || p.NtfyTopic == "" {
		a.back(w, r, "/me/notify")
		return
	}
	if err := a.ntfy(p.NtfyTopic, "evil club test", "If you can read this, your phone will hear from the club.", "/me/notify"); err != nil {
		a.undo.did(me.Handle, "the test didn't go out: "+err.Error(), nil)
		a.back(w, r, "/me/notify")
		return
	}
	a.undo.did(me.Handle, "sent a test to your phone", nil)
	a.back(w, r, "/me/notify?tested")
}

// notifyTopic retires the topic, for when someone else may know it.
func (a *app) notifyTopic(w http.ResponseWriter, r *http.Request, me evil.User) {
	p, err := a.db.profile(me.Handle)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	old := p.NtfyTopic
	p.NtfyTopic = newTopic()
	if err := a.db.saveProfile(p); err != nil {
		a.fail(w, r, err)
		return
	}
	a.undo.did(me.Handle, "new topic: subscribe to it in ntfy, the old one is retired", func() error {
		cur, err := a.db.profile(me.Handle)
		if err != nil {
			return err
		}
		cur.NtfyTopic = old
		return a.db.saveProfile(cur)
	})
	a.back(w, r, "/me/notify")
}

// ---- admins: /admin/notify

type notifyAdmin struct {
	Mode                                         string
	Who, Event, Members, List, Title, Body, Link ui.Field
	Modes                                        []ui.Option
	Lists                                        []listRow
	Sent                                         []send
	NewList                                      ui.Field
	NewHandles                                   ui.Field
	Problem                                      string
}

type listRow struct {
	Name, Note string
	Handles    string
	Live       bool
}

func (a *app) adminNotify(w http.ResponseWriter, r *http.Request, me evil.User) {
	a.notifyForm(w, r, me, "")
}

func (a *app) notifyForm(w http.ResponseWriter, r *http.Request, me evil.User, problem string) {
	events, _ := a.db.events()
	lists, _ := a.db.lists()
	sent, _ := a.db.sends("1 = 1")
	to := r.FormValue("to")
	if !slices.Contains([]string{"everyone", "event", "list", "members"}, to) {
		to = "everyone"
	}
	d := notifyAdmin{Problem: problem, Sent: sent, Mode: to}
	for _, m := range [][2]string{{"everyone", "everyone"}, {"event", "an event or quest"}, {"list", "a list"}, {"members", "members"}} {
		d.Modes = append(d.Modes, ui.Option{Value: m[0], Text: m[1], Selected: m[0] == to})
	}
	var evOpts []ui.Option
	for _, e := range events {
		evOpts = append(evOpts, ui.Option{Value: e.Name, Text: e.Name, Selected: e.Name == r.FormValue("event")})
	}
	d.Event = ui.Field{Name: "event", Label: "event or quest", Type: "select", Options: evOpts}
	who := r.FormValue("who")
	d.Who = ui.Field{Name: "who", Label: "who in it", Type: "select", Options: []ui.Option{
		{Value: "joined", Text: "everyone who joined", Selected: who == "joined"},
		{Value: "notdone", Text: "joined, not done yet", Selected: who == "notdone"},
		{Value: "done", Text: "done", Selected: who == "done"},
	}}
	var listOpts []ui.Option
	listOpts = append(listOpts, ui.Option{Value: "@owed", Text: "owed a sticker (live)"}, ui.Option{Value: "@admins", Text: "admins (live)"})
	d.Lists = append(d.Lists, listRow{Name: "owed a sticker", Note: "live, from quests", Live: true}, listRow{Name: "admins", Note: "live, from roles", Live: true})
	for name, hs := range lists {
		listOpts = append(listOpts, ui.Option{Value: name, Text: name, Selected: name == r.FormValue("list")})
		d.Lists = append(d.Lists, listRow{Name: name, Note: fmt.Sprintf("%d members, kept by hand", len(hs)), Handles: "@" + strings.Join(hs, " @")})
	}
	d.List = ui.Field{Name: "list", Label: "list", Type: "select", Options: listOpts}
	d.Members = ui.Field{Name: "members", Label: "members", Value: r.FormValue("members"), Placeholder: "@handle @handle", Hint: "they always get it, even if they muted club news"}
	d.Title = ui.Field{Name: "title", Label: "title", Value: r.FormValue("title"), Placeholder: "chess bots are due friday", Required: true}
	d.Body = ui.Field{Name: "body", Label: "message", Type: "textarea", Rows: 4, Value: r.FormValue("body"), Placeholder: "one or two lines; phones cut the rest"}
	d.Link = ui.Field{Name: "link", Label: "link, opens on tap", Value: r.FormValue("link"), Placeholder: "/events/chess/"}
	d.NewList = ui.Field{Name: "name", Label: "list name", Placeholder: "organizers"}
	d.NewHandles = ui.Field{Name: "handles", Label: "members", Placeholder: "@handle @handle", Hint: "save an empty list to delete it"}
	a.render(w, r, "admin_notify", ui.Page{Title: "notify · admin", Path: "~/admin/notify", Side: a.adminSide(), Current: "notify", Width: "wide", Data: d})
}

// recipients works out who a message goes to, its topic, and how to say it.
func (a *app) recipients(r *http.Request) (handles []string, topic, label string, err error) {
	members, all, err := a.memberMap()
	if err != nil {
		return nil, "", "", err
	}
	switch r.FormValue("to") {
	case "everyone":
		for _, u := range all {
			handles = append(handles, u.Handle)
		}
		return handles, "news", "everyone", nil
	case "event":
		name := r.FormValue("event")
		joins, err := a.db.joinsTo(name)
		if err != nil {
			return nil, "", "", err
		}
		who := r.FormValue("who")
		for _, j := range joins {
			if who == "joined" || (who == "done") == !j.Done.IsZero() {
				handles = append(handles, j.Handle)
			}
		}
		return handles, "event:" + name, name + ", " + map[string]string{"joined": "joined", "notdone": "not done", "done": "done"}[who], nil
	case "list":
		name := r.FormValue("list")
		switch name {
		case "@owed":
			owed, err := a.db.owed()
			if err != nil {
				return nil, "", "", err
			}
			for _, k := range owed {
				handles = append(handles, k.Handle)
			}
			return dedupe(handles), "", "owed a sticker", nil
		case "@admins":
			for _, u := range all {
				if u.Role == "admin" {
					handles = append(handles, u.Handle)
				}
			}
			return handles, "", "admins", nil
		}
		lists, err := a.db.lists()
		if err != nil {
			return nil, "", "", err
		}
		return lists[name], "", "list " + name, nil
	case "members":
		for _, h := range handleList(r.FormValue("members")) {
			u, ok := members[strings.ToLower(h)]
			if !ok {
				return nil, "", "", fmt.Errorf("no member @%s", h)
			}
			handles = append(handles, u.Handle)
		}
		return handles, "", "@" + strings.Join(handles, " @"), nil
	}
	return nil, "", "", fmt.Errorf("pick who it goes to")
}

func (a *app) notifySend(w http.ResponseWriter, r *http.Request, me evil.User) {
	title := clip(r.FormValue("title"), 120)
	body := strings.TrimSpace(r.FormValue("body"))
	link := strings.TrimSpace(r.FormValue("link"))
	if title == "" {
		a.notifyForm(w, r, me, "It needs a title.")
		return
	}
	if link != "" && !strings.HasPrefix(link, "/") {
		a.notifyForm(w, r, me, "The link is a path on this site, starting with /.")
		return
	}
	if r.FormValue("first") != "" { // send to me first: no queue, no topic, just a look at it
		a.undo.did(me.Handle, "sent to you: "+a.notifyNow([]string{me.Handle}, "", title, body, link), nil)
		a.notifyForm(w, r, me, "")
		return
	}
	handles, topic, label, err := a.recipients(r)
	if err != nil {
		a.notifyForm(w, r, me, err.Error()+".")
		return
	}
	if len(handles) == 0 {
		a.notifyForm(w, r, me, "Nobody matches, so nothing was sent.")
		return
	}
	id, err := a.queue(send{Title: title, Body: body, Link: link, Topic: topic, Label: label, Handles: handles, By: me.Handle}, 10*time.Second)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	a.logAs(me, "sent %q to %s (%d)", title, label, len(handles))
	a.undo.did(me.Handle, fmt.Sprintf("sending %q to %d in 10 seconds", title, len(handles)), func() error {
		ok, err := a.db.cancel(id)
		if err == nil && !ok {
			return fmt.Errorf("it already went out")
		}
		return err
	})
	a.back(w, r, "/admin/notify")
}

func (a *app) saveList(w http.ResponseWriter, r *http.Request, me evil.User) {
	name := clip(strings.ToLower(r.FormValue("name")), 30)
	if name == "" || strings.HasPrefix(name, "@") {
		a.notifyForm(w, r, me, "A list needs a name.")
		return
	}
	members, _, err := a.memberMap()
	if err != nil {
		a.fail(w, r, err)
		return
	}
	var handles []string
	for _, h := range handleList(r.FormValue("handles")) {
		u, ok := members[strings.ToLower(h)]
		if !ok {
			a.notifyForm(w, r, me, "No member @"+h+".")
			return
		}
		handles = append(handles, u.Handle)
	}
	lists, _ := a.db.lists()
	old := lists[name]
	if err := a.db.setList(name, dedupe(handles)); err != nil {
		a.fail(w, r, err)
		return
	}
	a.undo.did(me.Handle, "saved list "+name, func() error { return a.db.setList(name, old) })
	a.back(w, r, "/admin/notify")
}

// handleList reads "@nyx, moth @pixel" as handles.
func handleList(s string) []string {
	var out []string
	for _, f := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || unicode.IsSpace(r) }) {
		if h := strings.TrimPrefix(f, "@"); h != "" {
			out = append(out, h)
		}
	}
	return out
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, s := range in {
		if k := strings.ToLower(s); !seen[k] {
			seen[k] = true
			out = append(out, s)
		}
	}
	return out
}
