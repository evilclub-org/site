package main

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/evilclub-org/kit/evil"
	"github.com/evilclub-org/kit/ui"
)

// An event is its own container at /events/<name>/; site keeps its listing, who joined, and
// what it reported. A quest is always open, and site checks hourly whether each member did it;
// it may have its own container too, at /quests/<name>/ (an online event).

var quests = map[string]string{
	"ship-site":  "your website is on your profile and answers over https",
	"first-post": "your connected feed has a post from after you joined",
	"manual":     "an admin ticks it off",
}

type eventsData struct {
	Events, Quests []eventRow
	Me             evil.User
}

type eventRow struct {
	event
	State    string
	Joined   bool
	Done     bool
	LoggedIn bool
}

func (a *app) eventRows(me evil.User) (eventsData, error) {
	list, err := a.db.events()
	if err != nil {
		return eventsData{}, err
	}
	mine := map[string]join{}
	if me.LoggedIn() {
		joins, _ := a.db.joinsOf(me.Handle)
		for _, j := range joins {
			mine[j.Event] = j
		}
	}
	d := eventsData{Me: me, Events: []eventRow{}, Quests: []eventRow{}}
	now := a.now()
	for _, e := range list {
		j, ok := mine[e.Name]
		row := eventRow{event: e, State: e.State(now), Joined: ok, Done: ok && !j.Done.IsZero(), LoggedIn: me.LoggedIn()}
		if e.Quest() {
			d.Quests = append(d.Quests, row)
		} else {
			d.Events = append(d.Events, row)
		}
	}
	// open first, then coming, then ended
	rank := map[string]int{"open": 0, "soon": 1, "ended": 2}
	slices.SortStableFunc(d.Events, func(x, y eventRow) int { return rank[x.State] - rank[y.State] })
	return d, nil
}

func (a *app) eventsPage(w http.ResponseWriter, r *http.Request) {
	d, err := a.eventRows(evil.UserFrom(r))
	if err != nil {
		a.fail(w, r, err)
		return
	}
	a.render(w, r, "events", ui.Page{Title: "events", Path: "~/events", Here: "events", Refresh: true, Data: d})
}

func (a *app) joinEvent(w http.ResponseWriter, r *http.Request, me evil.User) {
	e, err := a.db.event(r.PathValue("name"))
	if err != nil || e == nil {
		a.notFound(w, r)
		return
	}
	if e.State(a.now()) == "ended" || e.Paused {
		a.undo.did(me.Handle, e.Name+" isn't taking anyone right now", nil)
		a.back(w, r, "/events")
		return
	}
	if err := a.db.join(e.Name, me.Handle); err != nil {
		a.fail(w, r, err)
		return
	}
	a.logAs(me, "joined %s", e.Name)
	a.undo.did(me.Handle, "joined "+e.Name, func() error { return a.db.leave(e.Name, me.Handle) })
	if e.Quest() && e.Rule != "manual" {
		go a.checkQuest(*e, me.Handle)
	}
	a.back(w, r, backTo(r, "/events"))
}

func (a *app) leaveEvent(w http.ResponseWriter, r *http.Request, me evil.User) {
	name := r.PathValue("name")
	joins, err := a.db.joinsOf(me.Handle)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	i := slices.IndexFunc(joins, func(j join) bool { return j.Event == name })
	if i < 0 {
		a.back(w, r, "/events")
		return
	}
	old := joins[i]
	if err := a.db.leave(name, me.Handle); err != nil {
		a.fail(w, r, err)
		return
	}
	a.logAs(me, "left %s", name)
	a.undo.did(me.Handle, "left "+name+"; its messages stop too", func() error {
		_, err := a.db.db.Exec(`INSERT OR IGNORE INTO joins (event, handle, at, done) VALUES (?, ?, ?, ?)`,
			old.Event, old.Handle, old.At.Unix(), unix(old.Done))
		return err
	})
	a.back(w, r, backTo(r, "/events"))
}

// ---- admin: events

type adminEventsData struct {
	Events                                       []eventRow
	Name, Title, Blurb, Kind, Starts, Ends, Orgs ui.Field
	Upstream, Gives, Rule                        ui.Field
	NewKey                                       string
	NewKeyFor                                    string
	Problem                                      string
}

func (a *app) adminEvents(w http.ResponseWriter, r *http.Request, me evil.User) {
	a.eventsForm(w, r, me, "", "", "")
}

func (a *app) eventsForm(w http.ResponseWriter, r *http.Request, me evil.User, problem, newKey, keyFor string) {
	d, err := a.eventRows(me)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	kind := r.FormValue("kind")
	f := adminEventsData{Events: append(d.Events, d.Quests...), Problem: problem, NewKey: newKey, NewKeyFor: keyFor,
		Name:  ui.Field{Name: "name", Label: "name", Value: r.FormValue("name"), Placeholder: "hackathon", Hint: "lowercase; becomes /events/<name>/, or /quests/<name>/", Required: true},
		Title: ui.Field{Name: "title", Label: "title", Value: r.FormValue("title"), Placeholder: "build a chess bot"},
		Blurb: ui.Field{Name: "blurb", Label: "one line about it", Value: r.FormValue("blurb"), Placeholder: "bots play each other every night"},
		Kind: ui.Field{Name: "kind", Label: "kind", Type: "select", Options: []ui.Option{
			{Value: "event", Text: "dated event, its own container", Selected: kind != "quest"},
			{Value: "quest", Text: "always open (quest), done is checked by site", Selected: kind == "quest"}}},
		Starts:   ui.Field{Name: "starts", Label: "starts", Type: "date", Value: r.FormValue("starts"), Hint: "events only"},
		Ends:     ui.Field{Name: "ends", Label: "ends", Type: "date", Value: r.FormValue("ends"), Hint: "events only; it stays online after"},
		Orgs:     ui.Field{Name: "organizers", Label: "organizers", Value: r.FormValue("organizers"), Placeholder: "@handle @handle"},
		Upstream: ui.Field{Name: "upstream", Label: "container", Value: r.FormValue("upstream"), Placeholder: "ev-<name>:8080", Hint: "site pings it and asks for entries; quests may leave it empty"},
		Gives: ui.Field{Name: "gives", Label: "gives", Type: "select", Hint: "quests only", Options: []ui.Option{
			{Value: "sticker", Text: "a sticker", Selected: r.FormValue("gives") != "badge"},
			{Value: "badge", Text: "a badge", Selected: r.FormValue("gives") == "badge"}}},
	}
	var rules []ui.Option
	for _, k := range []string{"ship-site", "first-post", "manual"} {
		rules = append(rules, ui.Option{Value: k, Text: k + ": " + quests[k], Selected: r.FormValue("rule") == k})
	}
	f.Rule = ui.Field{Name: "rule", Label: "done when", Type: "select", Options: rules, Hint: "quests only"}
	a.render(w, r, "admin_events", ui.Page{Title: "events · admin", Path: "~/admin/events", Side: a.adminSide(), Current: "events", Width: "wide", Refresh: newKey == "", Data: f})
}

var nameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,22}[a-z0-9])?$`)

var upstreamRE = regexp.MustCompile(`^[a-z0-9.-]+:\d{2,5}$`)

var reservedEvents = map[string]bool{"quests": true, "new": true, "admin": true, "feed": true, "join": true}

func parseDay(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	return time.ParseInLocation("2006-01-02", s, time.Local)
}

// eventFromForm reads the form shared by add and edit.
func eventFromForm(r *http.Request, e *event) string {
	e.Title = clip(r.FormValue("title"), 60)
	e.Blurb = clip(r.FormValue("blurb"), 160)
	e.Organizers = "@" + strings.Join(handleList(r.FormValue("organizers")), " @")
	if e.Organizers == "@" {
		e.Organizers = ""
	}
	var err error
	if e.Quest() {
		e.Gives, e.Rule = r.FormValue("gives"), r.FormValue("rule")
		if e.Gives != "badge" {
			e.Gives = "sticker"
		}
		if _, ok := quests[e.Rule]; !ok {
			return "Pick when the quest counts as done."
		}
		e.Starts, e.Ends = time.Time{}, time.Time{}
		e.Upstream = strings.TrimSpace(r.FormValue("upstream"))
		if e.Upstream != "" && !upstreamRE.MatchString(e.Upstream) {
			return "The container is host:port, like ev-chess:8080."
		}
		return ""
	}
	if e.Starts, err = parseDay(r.FormValue("starts")); err != nil {
		return "Starts needs a date."
	}
	if e.Ends, err = parseDay(r.FormValue("ends")); err != nil {
		return "Ends needs a date."
	}
	if !e.Ends.IsZero() {
		e.Ends = e.Ends.Add(24*time.Hour - time.Second) // the whole last day
	}
	if !e.Starts.IsZero() && !e.Ends.IsZero() && e.Ends.Before(e.Starts) {
		return "It ends before it starts."
	}
	e.Upstream = strings.TrimSpace(r.FormValue("upstream"))
	if e.Upstream == "" {
		e.Upstream = "ev-" + e.Name + ":8080"
	}
	if !upstreamRE.MatchString(e.Upstream) {
		return "The container is host:port, like ev-chess:8080."
	}
	return ""
}

func (a *app) addEvent(w http.ResponseWriter, r *http.Request, me evil.User) {
	e := &event{Name: strings.ToLower(strings.TrimSpace(r.FormValue("name"))), Kind: r.FormValue("kind")}
	if e.Kind != "quest" {
		e.Kind = "event"
	}
	if !nameRE.MatchString(e.Name) || reservedEvents[e.Name] {
		a.eventsForm(w, r, me, "The name is lowercase letters, digits and dashes, up to 24.", "", "")
		return
	}
	if p := eventFromForm(r, e); p != "" {
		a.eventsForm(w, r, me, p, "", "")
		return
	}
	if err := a.db.addEvent(e); err == errExists {
		a.eventsForm(w, r, me, "There's already one called "+e.Name+".", "", "")
		return
	} else if err != nil {
		a.fail(w, r, err)
		return
	}
	a.logAs(me, "added %s %s", e.Kind, e.Name)
	a.undo.did(me.Handle, "added "+e.Name, func() error { return a.db.deleteEvent(e.Name) })
	if e.Upstream != "" {
		if !e.Quest() && e.State(a.now()) != "ended" {
			members, _ := a.allHandles()
			a.queue(send{Title: "new event: " + e.Name, Body: strings.TrimSpace(e.Title + "\n" + e.Blurb), Link: e.Path(),
				Topic: "events", Label: "everyone (new event)", Handles: members, By: me.Handle}, time.Minute)
		}
		a.eventsKey(w, r, me, e.Name)
		return
	}
	a.back(w, r, "/admin/events")
}

func (a *app) editEvent(w http.ResponseWriter, r *http.Request, me evil.User) {
	e, err := a.db.event(r.PathValue("name"))
	if err != nil || e == nil {
		a.notFound(w, r)
		return
	}
	old := *e
	if r.Form == nil {
		r.ParseForm()
	}
	if _, ok := r.Form["paused"]; ok {
		e.Paused = r.FormValue("paused") == "1"
	} else if p := eventFromForm(r, e); p != "" {
		a.eventsForm(w, r, me, p, "", "")
		return
	}
	if err := a.db.updateEvent(e); err != nil {
		a.fail(w, r, err)
		return
	}
	what := "changed " + e.Name
	if e.Paused != old.Paused {
		what = map[bool]string{true: "paused ", false: "resumed "}[e.Paused] + e.Name
	}
	a.logAs(me, "%s", what)
	a.undo.did(me.Handle, what, func() error { return a.db.updateEvent(&old) })
	a.back(w, r, backTo(r, "/admin/events"))
}

func (a *app) deleteEvent(w http.ResponseWriter, r *http.Request, me evil.User) {
	name := r.PathValue("name")
	e, err := a.db.event(name)
	if err != nil || e == nil {
		a.notFound(w, r)
		return
	}
	joins, _ := a.db.joinsTo(name)
	if err := a.db.deleteEvent(name); err != nil {
		a.fail(w, r, err)
		return
	}
	a.logAs(me, "removed %s", name)
	a.undo.did(me.Handle, "removed "+name+" and its "+strconv.Itoa(len(joins))+" joins", func() error {
		if err := a.db.addEvent(e); err != nil {
			return err
		}
		a.db.updateEvent(e)
		for _, j := range joins {
			a.db.db.Exec(`INSERT OR IGNORE INTO joins (event, handle, at, done) VALUES (?, ?, ?, ?)`, j.Event, j.Handle, j.At.Unix(), unix(j.Done))
		}
		return nil
	})
	a.back(w, r, "/admin/events")
}

// eventKey makes a new EVENT_KEY for an event, shown once; the old one stops working.
func (a *app) eventKey(w http.ResponseWriter, r *http.Request, me evil.User) {
	a.eventsKey(w, r, me, r.PathValue("name"))
}

func (a *app) eventsKey(w http.ResponseWriter, r *http.Request, me evil.User, name string) {
	key := "ev_" + strings.ToLower(rand.Text())
	if err := a.db.setEventKey(name, keyHash(key)); err != nil {
		a.fail(w, r, err)
		return
	}
	a.logAs(me, "made a new key for %s", name)
	a.eventsForm(w, r, me, "", key, name)
}

// ---- admin: quests and stickers

type questsData struct {
	Quests      []eventRow
	Owed, Given []sticker
	Stock, Warn int
	Counted     bool // someone set STICKERS_IN_BOX
	Feeds       []*profile
	Done        map[string][]join
	Rules       map[string]string
}

func (a *app) adminQuests(w http.ResponseWriter, r *http.Request, me evil.User) {
	d, err := a.eventRows(me)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	q := questsData{Quests: d.Quests, Stock: a.set.int("STICKERS_IN_BOX"), Warn: a.set.int("STICKERS_WARN"), Counted: a.counted(),
		Done: map[string][]join{}, Rules: quests}
	if q.Owed, err = a.db.owed(); err != nil {
		a.fail(w, r, err)
		return
	}
	q.Feeds = a.newFeeds()
	q.Given, _ = a.db.stickers("given IS NOT NULL AND given > ?", a.now().AddDate(0, -1, 0).Unix())
	for _, e := range d.Quests {
		if e.Rule == "manual" {
			joins, _ := a.db.joinsTo(e.Name)
			q.Done[e.Name] = joins
		}
	}
	a.render(w, r, "admin_quests", ui.Page{Title: "quests · admin", Path: "~/admin/quests", Side: a.adminSide(), Current: "quests", Width: "wide", Refresh: true, Data: q})
}

// questDone ticks off a manual quest for a member, or with undo=1 takes it back.
func (a *app) questDone(w http.ResponseWriter, r *http.Request, me evil.User) {
	e, err := a.db.event(r.PathValue("name"))
	if err != nil || e == nil || !e.Quest() {
		a.notFound(w, r)
		return
	}
	handle := strings.TrimPrefix(r.FormValue("handle"), "@")
	if err := a.db.join(e.Name, handle); err != nil {
		a.fail(w, r, err)
		return
	}
	ok, err := a.complete(*e, handle)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	if ok {
		a.logAs(me, "ticked off %s for @%s", e.Name, handle)
		a.undo.did(me.Handle, "ticked off "+e.Name+" for @"+handle, func() error { return a.db.unfinish(e.Name, handle) })
	}
	a.back(w, r, "/admin/quests")
}

// complete marks a quest done and owes the sticker or gives the badge, once.
func (a *app) complete(e event, handle string) (bool, error) {
	ok, err := a.db.finish(e.Name, handle)
	if err != nil || !ok {
		return false, err
	}
	a.db.log("@" + handle + " finished " + e.Name)
	what := "a badge"
	if e.Gives == "sticker" {
		what = "a sticker, at the next meeting"
		if err := a.db.owe(handle, e.Name); err != nil {
			return true, err
		}
	} else if _, err := a.db.addAward(award{Handle: handle, Title: e.Name, Event: e.Name, State: "given"}); err != nil {
		return true, err
	}
	a.notifyNow([]string{handle}, "awards", "quest done: "+e.Name, "You finished "+e.Name+". You get "+what+".", "/members/"+handle)
	return true, nil
}

func (a *app) giveSticker(w http.ResponseWriter, r *http.Request, me evil.User) {
	id := pathID(r, "id")
	k, err := a.db.giveSticker(id, true)
	if err != nil || k == nil {
		a.notFound(w, r)
		return
	}
	stock := a.set.int("STICKERS_IN_BOX")
	if stock > 0 {
		a.set.update(map[string]string{"STICKERS_IN_BOX": strconv.Itoa(stock - 1)})
	}
	a.logAs(me, "handed a %s sticker to @%s", k.Quest, k.Handle)
	if left := a.set.int("STICKERS_IN_BOX"); a.counted() && stock > 0 && left < a.set.int("STICKERS_WARN") {
		a.alert("stickers running low", fmt.Sprintf("%d left in the box. Time to order more.", left), "/admin/quests")
	}
	a.undo.did(me.Handle, "sticker handed out to @"+k.Handle, func() error {
		if stock > 0 {
			a.set.update(map[string]string{"STICKERS_IN_BOX": strconv.Itoa(stock)})
		}
		_, err := a.db.giveSticker(id, false)
		return err
	})
	a.back(w, r, backTo(r, "/admin/quests"))
}

// ---- background checks

func (a *app) checkHealth() {
	events, err := a.db.events()
	if err != nil {
		return
	}
	for _, e := range events {
		if e.Upstream == "" {
			continue
		}
		health := "down"
		if res, err := a.web.Get("http://" + e.Upstream + "/healthz"); err == nil {
			res.Body.Close()
			if res.StatusCode == http.StatusOK {
				health = "up"
			}
		}
		if health != e.Health {
			if e.Health == "up" && health == "down" {
				a.db.log("event " + e.Name + " stopped answering")
				a.alert(e.Name+" is down", "The "+e.Name+" container stopped answering.", "/admin/events")
			} else if health == "up" && e.Health == "down" {
				a.db.log("event " + e.Name + " is back up")
			}
		}
		a.setHealth(e.Name, health)
	}
}

func (a *app) setHealth(name, health string) { a.db.setHealth(name, health) }

// checkAll is the hourly round: event entries, member feeds, quests.
func (a *app) checkAll() {
	a.fetchEntries()
	a.fetchFeeds()
	events, err := a.db.events()
	if err != nil {
		return
	}
	a.finishFromEntries(events)
	for _, e := range events {
		if !e.Quest() || e.Paused || e.Rule == "manual" {
			continue
		}
		joins, _ := a.db.joinsTo(e.Name)
		for _, j := range joins {
			if j.Done.IsZero() {
				a.checkQuest(e, j.Handle)
			}
		}
	}
}

// finishFromEntries: a quest with its own app lists what members finished there (a shipped
// website, say). Being on that list joins the quest and finishes it, whatever its rule.
func (a *app) finishFromEntries(events []event) {
	for _, e := range events {
		if !e.Quest() || e.Upstream == "" || e.Paused {
			continue
		}
		handles, err := a.db.entryHandles(e.Name)
		if err != nil {
			continue
		}
		for _, h := range handles {
			if err := a.db.join(e.Name, h); err != nil {
				continue
			}
			if _, err := a.complete(e, h); err != nil {
				log.Printf("quest %s for @%s: %v", e.Name, h, err)
			}
		}
	}
}

// fetchEntries asks each event what members made: GET /_event/entries →
// [{"handle":"nyx","title":"minimax bot","url":"/events/chess/bots/12","note":"3rd"}].
// An event that doesn't answer keeps what it said last.
func (a *app) fetchEntries() {
	events, err := a.db.events()
	if err != nil {
		return
	}
	for _, e := range events {
		if e.Upstream == "" {
			continue
		}
		res, err := a.web.Get("http://" + e.Upstream + "/_event/entries")
		if err != nil {
			continue
		}
		var list []entry
		if res.StatusCode == http.StatusOK {
			err = json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(&list)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusOK || err != nil {
			continue
		}
		clean := []entry{}
		for _, n := range list {
			n.Title, n.Note = clip(n.Title, 80), clip(n.Note, 40)
			if n.URL != "" && !strings.HasPrefix(n.URL, "/") && !strings.HasPrefix(n.URL, "https://") {
				n.URL = ""
			}
			if n.Handle = strings.TrimPrefix(n.Handle, "@"); n.Handle != "" && n.Title != "" {
				clean = append(clean, n)
			}
		}
		if err := a.db.setEntries(e.Name, clean); err != nil {
			log.Printf("entries for %s: %v", e.Name, err)
		}
	}
}

func (a *app) allHandles() ([]string, error) {
	_, all, err := a.memberMap()
	out := make([]string, 0, len(all))
	for _, u := range all {
		out = append(out, u.Handle)
	}
	return out, err
}

// counted: the sticker stock was set somewhere, so a low number means something.
func (a *app) counted() bool {
	_, src := a.set.source("STICKERS_IN_BOX")
	return src != "default"
}
