package main

import (
	"encoding/csv"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/evilclub-org/kit/evil"
	"github.com/evilclub-org/kit/ui"
)

// adminSide is the club's one admin menu; auth draws the same one on its members page.
func (a *app) adminSide() []ui.Link {
	side := []ui.Link{
		{Text: "overview", Href: "/admin", Key: "1"},
		{Text: "members", Href: "/admin/members", Key: "2"},
		{Text: "sign-ups", Href: "/admin/signups", Key: "3"},
		{Text: "events", Href: "/admin/events", Key: "4"},
		{Text: "quests", Href: "/admin/quests", Key: "5"},
		{Text: "awards", Href: "/admin/awards", Key: "6"},
		{Text: "notify", Href: "/admin/notify", Key: "7"},
		{Text: "letters", Href: "/admin/letters"}, // auth's: big emails to everyone with an address
		{Text: "site text", Href: "/admin/text", Key: "8"},
		{Text: "settings", Href: "/admin/settings", Key: "9"},
		{Text: "activity", Href: "/admin/activity", Key: "0"},
	}
	if owed, _ := a.db.owed(); len(owed) > 0 {
		side[4].Badge = strconv.Itoa(len(owed))
	}
	if rep, _ := a.db.awards("state = 'reported'"); len(rep) > 0 {
		side[5].Badge = strconv.Itoa(len(rep))
	}
	return side
}

// ---- overview

type overviewData struct {
	Members, Online, Unclaimed, Stock int
	Owed                              []sticker
	Feeds                             []*profile
	Events                            []eventRow
	Reported                          []award
	Waiting                           []send
	Tail                              []logEntry
}

func (a *app) overview(w http.ResponseWriter, r *http.Request, me evil.User) {
	_, all, err := a.memberMap()
	if err != nil {
		a.fail(w, r, err)
		return
	}
	ev, err := a.eventRows(me)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	d := overviewData{Members: len(all), Stock: a.set.int("STICKERS_IN_BOX"), Events: ev.Events}
	for _, e := range ev.Events {
		if e.Health == "up" {
			d.Online++
		}
	}
	d.Unclaimed, _ = a.db.unclaimed()
	d.Owed, _ = a.db.owed()
	d.Feeds = a.newFeeds()
	d.Reported, _ = a.db.awards("state = 'reported'")
	d.Waiting, _ = a.db.sends("state = 'waiting'")
	d.Tail, _ = a.mergedActivity(8)
	a.render(w, r, "admin_overview", ui.Page{Title: "admin", Path: "~/admin", Side: a.adminSide(), Current: "overview", Width: "wide", Refresh: true, Data: d})
}

// newFeeds are connected feeds no admin has looked at yet.
func (a *app) newFeeds() []*profile {
	profiles, _ := a.db.profiles()
	var out []*profile
	for _, p := range profiles {
		if p.Feed != "" && !p.FeedOK {
			out = append(out, p)
		}
	}
	slices.SortFunc(out, func(x, y *profile) int { return strings.Compare(x.Handle, y.Handle) })
	return out
}

func (a *app) judgeFeed(w http.ResponseWriter, r *http.Request, me evil.User) {
	h, ok := r.PathValue("handle"), r.PathValue("verdict") == "ok"
	p, err := a.db.findProfile(h)
	if err != nil || p == nil {
		a.notFound(w, r)
		return
	}
	if err := a.db.judgeFeed(h, ok); err != nil {
		a.fail(w, r, err)
		return
	}
	what := map[bool]string{true: "okayed", false: "hid"}[ok] + " @" + h + "'s feed"
	a.logAs(me, "%s", what)
	a.undo.did(me.Handle, what, func() error {
		_, err := a.db.db.Exec(`UPDATE profiles SET feed_ok = ?, feed_hide = ? WHERE handle = ?`, p.FeedOK, p.FeedHide, h)
		return err
	})
	a.back(w, r, backTo(r, "/admin"))
}

// ---- sign-ups: the become-evil answers

type signupRow struct {
	Handle, Name string
	A            *answers
	At           time.Time
	Days         []string
}

func (a *app) signups() ([]signupRow, error) {
	profiles, err := a.db.profiles()
	if err != nil {
		return nil, err
	}
	labels := map[string]string{}
	for _, d := range parseDays(a.set.get("MEETING_DAYS")) {
		labels[d.Key] = d.Label
	}
	out := []signupRow{}
	for _, p := range profiles {
		if p.Answers == nil {
			continue
		}
		row := signupRow{Handle: p.Handle, Name: strings.TrimSpace(p.Answers.First + " " + p.Answers.Last), A: p.Answers, At: p.Answered}
		for _, k := range p.Answers.Days {
			if l := labels[k]; l != "" {
				row.Days = append(row.Days, l)
			} else {
				row.Days = append(row.Days, k)
			}
		}
		out = append(out, row)
	}
	slices.SortFunc(out, func(x, y signupRow) int { return y.At.Compare(x.At) })
	return out, nil
}

type signupsData struct {
	Rows      []signupRow
	Unclaimed int
	Firsts    []dayCount
	Levels    []string
}

type dayCount struct {
	Label string
	N     int
}

func (a *app) signupsPage(w http.ResponseWriter, r *http.Request, me evil.User) {
	rows, err := a.signups()
	if err != nil {
		a.fail(w, r, err)
		return
	}
	d := signupsData{Rows: rows, Levels: evilLevels}
	d.Unclaimed, _ = a.db.unclaimed()
	for _, day := range parseDays(a.set.get("MEETING_DAYS")) { // how many put each day first
		n := 0
		for _, row := range rows {
			if len(row.A.Days) > 0 && row.A.Days[0] == day.Key {
				n++
			}
		}
		d.Firsts = append(d.Firsts, dayCount{day.Label, n})
	}
	a.render(w, r, "admin_signups", ui.Page{Title: "sign-ups · admin", Path: "~/admin/signups", Side: a.adminSide(), Current: "sign-ups", Width: "wide", Refresh: true, Data: d})
}

func (a *app) signupsCSV(w http.ResponseWriter, r *http.Request, me evil.User) {
	rows, err := a.signups()
	if err != nil {
		a.fail(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="evilclub-signups.csv"`)
	c := csv.NewWriter(w)
	c.Write([]string{"handle", "name", "answered", "days, best first", "evilness", "aspire", "comments", "sticker"})
	for _, s := range rows {
		c.Write([]string{s.Handle, csvSafe(s.Name), s.At.Format("2006-01-02"), strings.Join(s.Days, " > "),
			strconv.Itoa(s.A.Evilness), csvSafe(s.A.Aspire), csvSafe(s.A.Comments), s.A.Sticker})
	}
	c.Flush()
}

// csvSafe stops a spreadsheet from running a cell as a formula.
func csvSafe(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

// ---- awards

type awardsData struct {
	Reported, Given            []award
	Member, Title, Event, Note ui.Field
	Problem                    string
}

func (a *app) adminAwards(w http.ResponseWriter, r *http.Request, me evil.User) {
	a.awardsForm(w, r, me, "")
}

func (a *app) awardsForm(w http.ResponseWriter, r *http.Request, me evil.User, problem string) {
	d := awardsData{Problem: problem}
	d.Reported, _ = a.db.awards("state = 'reported'")
	d.Given, _ = a.db.awards("state = 'given'")
	events, _ := a.db.events()
	opts := []ui.Option{{Value: "", Text: "none (a club award)"}}
	for _, e := range events {
		opts = append(opts, ui.Option{Value: e.Name, Text: e.Name, Selected: e.Name == r.FormValue("event")})
	}
	d.Member = ui.Field{Name: "member", Label: "member", Value: r.FormValue("member"), Placeholder: "@handle", Required: true}
	d.Title = ui.Field{Name: "title", Label: "award", Value: r.FormValue("title"), Placeholder: "best demo", Required: true}
	d.Event = ui.Field{Name: "event", Label: "for event", Type: "select", Options: opts}
	d.Note = ui.Field{Name: "note", Label: "note, shown on the portfolio", Value: r.FormValue("note"), Placeholder: "optional, one line"}
	a.render(w, r, "admin_awards", ui.Page{Title: "awards · admin", Path: "~/admin/awards", Side: a.adminSide(), Current: "awards", Width: "wide", Data: d})
}

func (a *app) giveAward(w http.ResponseWriter, r *http.Request, me evil.User) {
	members, _, err := a.memberMap()
	if err != nil {
		a.fail(w, r, err)
		return
	}
	u, ok := members[strings.ToLower(strings.TrimPrefix(strings.TrimSpace(r.FormValue("member")), "@"))]
	title := clip(r.FormValue("title"), 40)
	switch {
	case !ok:
		a.awardsForm(w, r, me, "No member by that handle.")
		return
	case title == "":
		a.awardsForm(w, r, me, "The award needs a name.")
		return
	}
	id, err := a.db.addAward(award{Handle: u.Handle, Title: title, Event: r.FormValue("event"), Note: clip(r.FormValue("note"), 120), State: "given"})
	if err != nil {
		a.fail(w, r, err)
		return
	}
	a.logAs(me, "gave @%s %q", u.Handle, title)
	a.notifyNow([]string{u.Handle}, "awards", "you got an award: "+title, "It's on your portfolio now.", "/members/"+u.Handle)
	a.undo.did(me.Handle, "gave @"+u.Handle+" "+title, func() error { return a.db.setAwardState(id, "taken") })
	a.back(w, r, "/admin/awards")
}

// awardDo confirms a reported placing, or takes an award back.
func (a *app) awardDo(w http.ResponseWriter, r *http.Request, me evil.User) {
	x, err := a.db.award(pathID(r, "id"))
	if err != nil || x == nil {
		a.notFound(w, r)
		return
	}
	next := map[string]string{"confirm": "given", "take": "taken"}[r.PathValue("do")]
	if next == "" {
		a.notFound(w, r)
		return
	}
	if err := a.db.setAwardState(x.ID, next); err != nil {
		a.fail(w, r, err)
		return
	}
	what := "confirmed " + x.Title + " for @" + x.Handle
	if next == "taken" {
		what = "took back " + x.Title + " from @" + x.Handle
	} else {
		a.notifyNow([]string{x.Handle}, "awards", "you got "+x.Title+" in "+x.Event, "It's on your portfolio now.", "/members/"+x.Handle)
	}
	a.logAs(me, "%s", what)
	a.undo.did(me.Handle, what, func() error { return a.db.setAwardState(x.ID, x.State) })
	a.back(w, r, backTo(r, "/admin/awards"))
}

// ---- settings

type settingRow struct {
	setting
	Field  ui.Field
	Source string
}

func (a *app) adminSettings(w http.ResponseWriter, r *http.Request, me evil.User) {
	a.settingsForm(w, r, map[string]string{}, "")
}

func (a *app) settingsForm(w http.ResponseWriter, r *http.Request, problems map[string]string, problem string) {
	var rows []settingRow
	for _, s := range settingList {
		v, src := a.set.source(s.Key)
		f := ui.Field{Name: s.Key, Label: s.Key, Value: v, Hint: s.Help, Err: problems[s.Key]}
		if r.Method == http.MethodPost && !s.Secret {
			f.Value = r.FormValue(s.Key)
		}
		if s.Secret {
			f.Type, f.Value, f.Saved, f.Autocomplete = "password", "", v != "", "off"
			if v == "" {
				f.Placeholder = "not set"
			}
		}
		rows = append(rows, settingRow{s, f, src})
	}
	a.render(w, r, "admin_settings", ui.Page{Title: "settings · admin", Path: "~/admin/settings", Side: a.adminSide(), Current: "settings", Width: "wide",
		Data: struct {
			Rows    []settingRow
			Problem string
		}{rows, problem}})
}

func (a *app) saveSettings(w http.ResponseWriter, r *http.Request, me evil.User) {
	r.ParseForm()
	changes := map[string]string{}
	before := map[string]string{}
	for _, s := range settingList {
		if _, ok := r.Form[s.Key]; ok {
			changes[s.Key] = r.FormValue(s.Key)
			if v, src := a.set.source(s.Key); src == "app" {
				before[s.Key] = v
			}
		}
	}
	changed, err := a.set.update(changes)
	if err != nil {
		if len(changed) > 0 { // changed holds the problems here
			a.settingsForm(w, r, changed, "Nothing saved: one or more values need fixing.")
			return
		}
		a.fail(w, r, err)
		return
	}
	if len(changed) == 0 {
		a.undo.did(me.Handle, "nothing changed", nil)
		a.back(w, r, "/admin/settings")
		return
	}
	var keys []string
	for k := range changed {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	a.logAs(me, "changed %s", strings.Join(keys, ", "))
	a.undo.did(me.Handle, "saved "+strings.Join(keys, ", "), func() error {
		for _, k := range keys {
			if v, ok := before[k]; ok {
				if err := a.set.restore(k, v); err != nil {
					return err
				}
			} else if _, _, err := a.set.reset(k); err != nil {
				return err
			}
		}
		return nil
	})
	a.back(w, r, "/admin/settings")
}

func (a *app) resetSetting(w http.ResponseWriter, r *http.Request, me evil.User) {
	key := r.PathValue("key")
	if settingDef(key) == nil {
		a.notFound(w, r)
		return
	}
	old, ok, err := a.set.reset(key)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	if ok {
		_, src := a.set.source(key)
		a.logAs(me, "reset %s", key)
		a.undo.did(me.Handle, "reset "+key+"; it comes from "+src+" now", func() error { return a.set.restore(key, old) })
	}
	a.back(w, r, "/admin/settings")
}

func (a *app) ntfyTest(w http.ResponseWriter, r *http.Request, me evil.User) {
	t := a.set.get("NTFY_TOPIC")
	if t == "" {
		a.undo.did(me.Handle, "set NTFY_TOPIC first", nil)
	} else if err := a.ntfy(t, "evil club: test", "Admin alerts will arrive here.", "/admin"); err != nil {
		a.undo.did(me.Handle, "the test didn't go out: "+err.Error(), nil)
	} else {
		a.undo.did(me.Handle, "sent a test to the admin topic", nil)
	}
	a.back(w, r, "/admin/settings")
}

// ---- activity: auth's and site's, together

func (a *app) mergedActivity(n int) ([]logEntry, error) {
	mine, err := a.db.activity(n)
	if err != nil {
		return nil, err
	}
	theirs, err := a.auth.activity(n)
	if err != nil {
		theirs = []logEntry{{a.now(), "(auth didn't answer, so its side is missing: " + err.Error() + ")"}}
	}
	all := append(mine, theirs...)
	slices.SortStableFunc(all, func(x, y logEntry) int { return y.At.Compare(x.At) })
	return all[:min(n, len(all))], nil
}

func (a *app) adminActivity(w http.ResponseWriter, r *http.Request, me evil.User) {
	list, err := a.mergedActivity(400)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	if q != "" {
		list = slices.DeleteFunc(list, func(e logEntry) bool { return !strings.Contains(strings.ToLower(e.What), q) })
	}
	a.render(w, r, "admin_activity", ui.Page{Title: "activity · admin", Path: "~/admin/activity", Side: a.adminSide(), Current: "activity", Width: "wide", Refresh: true,
		Data: struct {
			List []logEntry
			Find ui.Field
		}{list, ui.Field{Name: "q", Label: "find", Type: "search", Value: q, Placeholder: "grep who or what", Key: "/", Autocomplete: "off"}}})
}

func plural(n int, one, many string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, one)
	}
	return fmt.Sprintf("%d %s", n, many)
}
