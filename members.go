package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	"image/png"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/evilclub-org/kit/evil"
	"github.com/evilclub-org/kit/ui"
)

// meSide is the menu on a member's own pages; /me itself is auth's.
var meSide = []ui.Link{
	{Text: "account", Href: "/me", Key: "a"},
	{Text: "profile", Href: "/me/profile", Key: "p"},
	{Text: "notifications", Href: "/me/notify", Key: "n"},
}

// Who sees a profile field: everyone, members, or only the member.
const (
	seeEveryone = "everyone"
	seeMembers  = "members"
	seeMe       = "me"
)

var fieldDefaults = map[string]string{"name": seeEveryone, "bio": seeEveryone,
	"website": seeEveryone, "birthday": seeMembers}

func (p *profile) who(field string) string {
	if v := p.Shown[field]; v == seeEveryone || v == seeMembers || v == seeMe {
		return v
	}
	return fieldDefaults[field]
}

// view is a profile as one visitor may see it: hidden fields come out empty.
func (p *profile) view(me evil.User) *profile {
	v := *p
	can := func(field, who string) bool {
		return strings.EqualFold(me.Handle, p.Handle) || who == seeEveryone || (who == seeMembers && me.LoggedIn())
	}
	for field, ptr := range map[string]*string{"name": &v.Name, "bio": &v.Bio,
		"website": &v.Website, "birthday": &v.Birthday} {
		if !can(field, p.who(field)) {
			*ptr = ""
		}
	}
	v.Socials = []social{}
	for _, s := range p.Socials {
		if can("", s.Who) {
			v.Socials = append(v.Socials, s)
		}
	}
	v.Ring = p.Ring && v.Website != "" && p.who("website") == seeEveryone
	v.BirthYear, v.NtfyTopic, v.Answers = 0, "", nil
	return &v
}

// Cake: it's their birthday (in the club's time zone).
func (p *profile) Cake(now time.Time) bool {
	return p.Birthday != "" && p.Birthday == now.Format("01-02")
}

// ---- the directory

type card struct {
	authMember
	P             *profile
	Awards, Posts int
	Stickers      int
	Since         string
}

type membersData struct {
	Cards  []card
	Total  int
	Find   ui.Field
	Filter string
	Tail   []logEntry
}

var filters = []string{"all", "awards", "writes", "ring"}

func (a *app) membersPage(w http.ResponseWriter, r *http.Request) {
	me := evil.UserFrom(r)
	_, all, err := a.memberMap()
	if err != nil {
		a.fail(w, r, err)
		return
	}
	profiles, err := a.db.profiles()
	if err != nil {
		a.fail(w, r, err)
		return
	}
	given, _ := a.db.awards("state = 'given'")
	stickers, _ := a.db.stickers("1 = 1")
	posts, _ := a.db.posts("", 2000)
	count := func(h string) (aw, st, po int) {
		for _, x := range given {
			if strings.EqualFold(x.Handle, h) {
				aw++
			}
		}
		for _, x := range stickers {
			if strings.EqualFold(x.Handle, h) {
				st++
			}
		}
		for _, x := range posts {
			if strings.EqualFold(x.Handle, h) {
				po++
			}
		}
		return
	}
	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	filter := r.URL.Query().Get("f")
	if !slices.Contains(filters, filter) {
		filter = "all"
	}
	d := membersData{Total: len(all), Filter: filter, Cards: []card{},
		Find: ui.Field{Name: "q", Label: "find", Type: "search", Value: q, Placeholder: "grep a handle or name", Key: "/", Autocomplete: "off"}}
	for i := len(all) - 1; i >= 0; i-- { // newest first
		u := all[i]
		p := profiles[strings.ToLower(u.Handle)]
		if p == nil {
			p = &profile{Handle: u.Handle, Avatar: "pink", Shown: map[string]string{}}
		}
		v := p.view(me)
		c := card{authMember: u, P: v, Since: u.Joined.Format("Jan 2006")}
		c.Awards, c.Stickers, c.Posts = count(u.Handle)
		if q != "" && !strings.Contains(strings.ToLower(u.Handle+" "+v.Name), q) {
			continue
		}
		if (filter == "awards" && c.Awards+c.Stickers == 0) || (filter == "writes" && c.Posts == 0) || (filter == "ring" && !v.Ring) {
			continue
		}
		d.Cards = append(d.Cards, c)
	}
	d.Tail = a.clubTail(all, given, posts, 12)
	a.render(w, r, "members", ui.Page{Title: "members", Path: "~/members", Here: "members", Width: "wide", Refresh: true, Data: d})
}

// clubTail is the public "what happened lately": new members, awards and posts.
func (a *app) clubTail(all []authMember, given []award, posts []post, n int) []logEntry {
	var out []logEntry
	for _, u := range all {
		out = append(out, logEntry{u.Joined, "@" + u.Handle + " joined"})
	}
	for _, x := range given {
		what := "@" + x.Handle + " got " + x.Title
		if x.Event != "" && x.Event != x.Title {
			what += " in " + x.Event
		}
		out = append(out, logEntry{x.At, what})
	}
	for i, p := range posts {
		if i >= 50 {
			break
		}
		out = append(out, logEntry{p.At, "@" + p.Handle + " wrote " + p.Title})
	}
	slices.SortFunc(out, func(x, y logEntry) int { return y.At.Compare(x.At) })
	return out[:min(n, len(out))]
}

// ---- a portfolio

type portfolio struct {
	authMember
	P          *profile
	Mine, Cake bool
	Awards     []award
	Stickers   []sticker
	Entries    []entry
	Quests     []join
	Posts      []post
	Prev, Next string
	RingSize   int
	Embed      string
}

func (a *app) memberPage(w http.ResponseWriter, r *http.Request) {
	me := evil.UserFrom(r)
	members, _, err := a.memberMap()
	if err != nil {
		a.fail(w, r, err)
		return
	}
	u, ok := members[strings.ToLower(r.PathValue("handle"))]
	if !ok {
		a.notFound(w, r)
		return
	}
	if u.Handle != r.PathValue("handle") { // one address per member
		http.Redirect(w, r, "/members/"+u.Handle, http.StatusMovedPermanently)
		return
	}
	p, err := a.db.findProfile(u.Handle)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	if p == nil {
		p = &profile{Handle: u.Handle, Avatar: "pink", Shown: map[string]string{}, Joined: u.Joined}
	}
	d := portfolio{authMember: u, P: p.view(me), Mine: strings.EqualFold(me.Handle, u.Handle)}
	d.Cake = d.P.Cake(a.now())
	d.Awards, _ = a.db.awards("handle = ? AND state = 'given'", u.Handle)
	d.Stickers, _ = a.db.stickers("handle = ?", u.Handle)
	d.Entries, _ = a.db.entriesOf(u.Handle)
	made := map[string]bool{} // a quest with an entry shows as that entry, once
	for _, e := range d.Entries {
		made[e.Event] = true
	}
	joins, _ := a.db.joinsOf(u.Handle)
	for _, j := range joins {
		if !j.Done.IsZero() && !made[j.Event] {
			d.Quests = append(d.Quests, j)
		}
	}
	if !p.FeedHide {
		d.Posts, _ = a.db.posts(u.Handle, 10)
	}
	if d.P.Ring {
		ring := a.ring()
		d.RingSize = len(ring)
		if i := slices.IndexFunc(ring, func(x *profile) bool { return strings.EqualFold(x.Handle, u.Handle) }); i >= 0 {
			d.Prev = ring[(i+len(ring)-1)%len(ring)].Handle
			d.Next = ring[(i+1)%len(ring)].Handle
		}
		d.Embed = fmt.Sprintf(`<p><a href="%[1]s/ring/%[2]s/prev">←</a> <a href="%[1]s/ring">evil ring</a> <a href="%[1]s/ring/%[2]s/next">→</a></p>`, a.site, u.Handle)
	}
	a.render(w, r, "member", ui.Page{Title: "@" + u.Handle, Path: "~/members/" + u.Handle, Here: "members", Data: d})
}

// picturePage is the member's upload, else their axolotl.
func (a *app) picturePage(w http.ResponseWriter, r *http.Request) {
	h := r.PathValue("handle")
	b, err := a.db.picture(h)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=300")
	if b != nil {
		w.Header().Set("Content-Type", "image/png")
		w.Write(b)
		return
	}
	kind := "pink"
	if p, _ := a.db.findProfile(h); p != nil {
		kind = p.Avatar
	}
	w.Header().Set("Content-Type", "image/svg+xml")
	io.WriteString(w, strings.Replace(string(ui.Avatar(kind, 256)), "<svg ", `<svg xmlns="http://www.w3.org/2000/svg" `, 1))
}

// ---- the evil ring: members' own sites, in joining order, linked in a circle

func (a *app) ring() []*profile {
	members, all, err := a.memberMap()
	if err != nil {
		return nil
	}
	profiles, _ := a.db.profiles()
	var out []*profile
	for _, u := range all {
		if p := profiles[strings.ToLower(u.Handle)]; p != nil {
			if _, ok := members[strings.ToLower(u.Handle)]; ok && p.view(evil.User{}).Ring {
				out = append(out, p)
			}
		}
	}
	return out
}

func (a *app) ringPage(w http.ResponseWriter, r *http.Request) {
	a.render(w, r, "ring", ui.Page{Title: "evil ring", Path: "~/ring", Here: "members", Data: struct {
		Sites []*profile
		Site  string
	}{a.ring(), a.site}})
}

// ringHop sends a visitor to the next, previous or a random site in the ring.
func (a *app) ringHop(w http.ResponseWriter, r *http.Request) {
	ring := a.ring()
	if len(ring) == 0 {
		a.back(w, r, "/ring")
		return
	}
	i := slices.IndexFunc(ring, func(p *profile) bool { return strings.EqualFold(p.Handle, r.PathValue("handle")) })
	switch r.PathValue("dir") {
	case "next":
		i = (i + 1) % len(ring) // a stranger (i = -1) lands on the first
	case "prev":
		if i < 0 {
			i = 0
		}
		i = (i + len(ring) - 1) % len(ring)
	case "random":
		j := rand.IntN(len(ring))
		if len(ring) > 1 && j == i {
			j = (j + 1) % len(ring)
		}
		i = j
	default:
		a.notFound(w, r)
		return
	}
	http.Redirect(w, r, "https://"+ring[i].Website, http.StatusFound)
}

// ---- editing your profile

type profileData struct {
	P                  *profile
	Name, Bio, Website shown
	Birthday           shown    // its "who sees this"; the picker is Day, Month and Year
	Day, Month, Year   ui.Field // three selects, so nobody has to guess a format
	Feed, Ring         ui.Field
	Socials            []socialRow
	Avatars            []string
	Problem            string
}

// shown is a field with its "who sees this" picker.
type shown struct {
	F       ui.Field
	WhoName string // form name of the picker
	Who     string // everyone, members or me
}

type socialRow struct {
	Value ui.Field
	Who   shown
}

func (p *profile) shown(f ui.Field) shown {
	return shown{F: f, WhoName: "who-" + f.Name, Who: p.who(f.Name)}
}

// socialLink reads any link someone pastes, "github.com/you" or "https://www.linkedin.com/in/you/",
// and names it by its domain's main word: github, linkedin, itch (for you.itch.io).
func socialLink(raw string) (link, site string, err error) {
	raw = strings.TrimSpace(raw)
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, perr := url.Parse(raw)
	host := ""
	if perr == nil {
		host = strings.ToLower(u.Hostname())
	}
	if perr != nil || (u.Scheme != "https" && u.Scheme != "http") || !strings.Contains(host, ".") || len(raw) > 200 ||
		strings.ContainsAny(raw, " <>\"") {
		return "", "", errors.New("A link, like github.com/you.")
	}
	labels := strings.Split(strings.TrimPrefix(host, "www."), ".")
	name := labels[0]
	if n := len(labels); n >= 2 {
		name = labels[n-2]
		// example.co.uk, example.com.au: the word before the country's own suffix
		if n >= 3 && len(labels[n-1]) == 2 && slices.Contains([]string{"co", "com", "org", "net", "ac", "gov", "edu", "ne", "or"}, labels[n-2]) {
			name = labels[n-3]
		}
	}
	u.Host = strings.TrimPrefix(u.Host, "www.")
	return u.String(), name, nil
}

func (a *app) profilePage(w http.ResponseWriter, r *http.Request, me evil.User) {
	p, err := a.db.profile(me.Handle)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	a.profileForm(w, r, p, map[string]string{}, "")
}

func (a *app) profileForm(w http.ResponseWriter, r *http.Request, p *profile, errs map[string]string, problem string) {
	month, day, _ := strings.Cut(p.Birthday, "-")
	d := profileData{P: p, Avatars: ui.AvatarNames(), Problem: problem,
		Name:     p.shown(ui.Field{Name: "name", Label: "name", Value: p.Name, Placeholder: "what people call you", Autocomplete: "name", Err: errs["name"]}),
		Bio:      p.shown(ui.Field{Name: "bio", Label: "bio", Type: "textarea", Rows: 3, Value: p.Bio, Placeholder: "what you make, what you're into", Hint: "280 characters", Err: errs["bio"]}),
		Website:  p.shown(ui.Field{Name: "website", Label: "website", Value: p.Website, Placeholder: "example.com", Hint: "your main one, https only", Err: errs["website"]}),
		Feed:     ui.Field{Name: "feed", Label: "blog feed", Value: p.Feed, Placeholder: "example.com/feed.xml", Hint: "RSS or Atom; your posts show on your portfolio. Leave empty to keep them off.", Err: errs["feed"]},
		Birthday: p.shown(ui.Field{Name: "birthday"}),
		Day:      ui.Field{Name: "bday-d", Label: "day", Type: "select", Options: dayOptions(day), Err: errs["birthday"]},
		Month:    ui.Field{Name: "bday-m", Label: "month", Type: "select", Options: monthOptions(month)},
		Year:     ui.Field{Name: "bday-y", Label: "year", Type: "select", Options: yearOptions(p.BirthYear, a.now().Year())},
		Ring: ui.Field{Name: "ring", Type: "checkbox", Label: "put my site in the evil ring: a ← prev · next → strip links it to other members' sites",
			Value: map[bool]string{true: "on"}[p.Ring]},
	}
	if p.FeedErr != "" && d.Feed.Err == "" {
		d.Feed.Err = "last check: " + p.FeedErr
	}
	rows := append(slices.Clone(p.Socials), social{Who: seeEveryone}) // always one empty row to add another
	for i, s := range rows {
		n := strconv.Itoa(i)
		label := "link"
		if s.Site != "" {
			label = s.Site
		}
		d.Socials = append(d.Socials, socialRow{
			Value: ui.Field{Name: "s-value-" + n, Label: label, Value: s.Value, Placeholder: "github.com/you", Err: errs["s-"+n]},
			Who:   shown{WhoName: "s-who-" + n, Who: s.Who},
		})
	}
	a.render(w, r, "profile", ui.Page{Title: "your profile", Path: "~/me/profile", Side: meSide, Current: "profile", Data: d})
}

// The birthday picker: day, month and an optional year, each a select ("" is not set).
func dayOptions(cur string) []ui.Option {
	opts := []ui.Option{{Value: "", Text: "—", Selected: cur == ""}}
	for d := 1; d <= 31; d++ {
		v := fmt.Sprintf("%02d", d)
		opts = append(opts, ui.Option{Value: v, Text: strconv.Itoa(d), Selected: v == cur})
	}
	return opts
}

func monthOptions(cur string) []ui.Option {
	opts := []ui.Option{{Value: "", Text: "—", Selected: cur == ""}}
	for m := time.January; m <= time.December; m++ {
		v := fmt.Sprintf("%02d", int(m))
		opts = append(opts, ui.Option{Value: v, Text: m.String(), Selected: v == cur})
	}
	return opts
}

func yearOptions(cur, now int) []ui.Option {
	opts := []ui.Option{{Value: "", Text: "—", Selected: cur == 0}}
	for y := now; y >= 1940; y-- {
		opts = append(opts, ui.Option{Value: strconv.Itoa(y), Text: strconv.Itoa(y), Selected: y == cur})
	}
	return opts
}

// birthday reads the picker: "MM-DD" and the year (0 if not given), or what's wrong.
func birthday(day, month, year string, now int) (string, int, string) {
	y := 0
	if year != "" {
		var err error
		if y, err = strconv.Atoi(year); err != nil || y < 1900 || y > now {
			return "", 0, "Pick a year from the list, or none."
		}
	}
	if day == "" && month == "" {
		if y != 0 {
			return "", 0, "Pick the day and month too, or no year."
		}
		return "", 0, ""
	}
	if day == "" || month == "" {
		return "", 0, "Pick both the day and the month, or neither."
	}
	d, err1 := strconv.Atoi(day)
	m, err2 := strconv.Atoi(month)
	if err1 != nil || err2 != nil || m < 1 || m > 12 || d < 1 {
		return "", 0, "Pick the day and month from the lists."
	}
	leap := 2024 // any leap year, so 29 February is fine without a year
	if y != 0 {
		leap = y
	}
	if time.Date(leap, time.Month(m), d, 0, 0, 0, 0, time.UTC).Day() != d {
		return "", 0, fmt.Sprintf("%s has no %d.", time.Month(m), d)
	}
	return fmt.Sprintf("%02d-%02d", m, d), y, ""
}

var (
	hostRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+(/[^\s]*)?$`)
)

// siteAddress cleans "https://Example.com/" to "example.com", or says what's wrong.
func siteAddress(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	if strings.HasPrefix(s, "http://") {
		return "", errors.New("https only")
	}
	s = strings.TrimSuffix(strings.TrimPrefix(s, "https://"), "/")
	host, path, _ := strings.Cut(s, "/")
	s = strings.ToLower(host)
	if path != "" {
		s += "/" + path
	}
	if !hostRE.MatchString(s) || len(s) > 200 {
		return "", errors.New("that doesn't look like a web address")
	}
	return s, nil
}

func (a *app) profileSave(w http.ResponseWriter, r *http.Request, me evil.User) {
	p, err := a.db.profile(me.Handle)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	before := *p
	errs := map[string]string{}
	p.Name = clip(r.FormValue("name"), 60)
	p.Bio = strings.TrimSpace(strings.ReplaceAll(r.FormValue("bio"), "\r", ""))
	if len([]rune(p.Bio)) > 280 {
		errs["bio"] = fmt.Sprintf("%d characters; 280 at most.", len([]rune(p.Bio)))
	}
	if p.Website, err = siteAddress(r.FormValue("website")); err != nil {
		errs["website"] = err.Error() + "."
	}
	var bdayErr string
	if p.Birthday, p.BirthYear, bdayErr = birthday(r.FormValue("bday-d"), r.FormValue("bday-m"), r.FormValue("bday-y"), a.now().Year()); bdayErr != "" {
		errs["birthday"] = bdayErr
		p.Birthday, p.BirthYear = before.Birthday, before.BirthYear
	}
	if av := r.FormValue("avatar"); slices.Contains(ui.AvatarNames(), av) {
		p.Avatar = av
	}
	p.Ring = r.FormValue("ring") == "on"
	for _, f := range []string{"name", "bio", "website", "birthday"} {
		if v := r.FormValue("who-" + f); v == seeEveryone || v == seeMembers || v == seeMe {
			p.Shown[f] = v
		}
	}
	p.Socials = []social{}
	for i := 0; i < 20; i++ {
		n := strconv.Itoa(i)
		raw := strings.TrimSpace(r.FormValue("s-value-" + n))
		if raw == "" {
			continue
		}
		who := r.FormValue("s-who-" + n)
		if who != seeMembers && who != seeMe {
			who = seeEveryone
		}
		link, site, err := socialLink(raw)
		if err != nil {
			errs["s-"+strconv.Itoa(len(p.Socials))] = err.Error()
			link = raw
		}
		p.Socials = append(p.Socials, social{site, link, who})
	}
	feed := strings.TrimSpace(r.FormValue("feed"))
	if feed != "" && !strings.Contains(feed, "://") {
		feed = "https://" + feed
	}
	if feed != "" {
		if u, err := url.Parse(feed); err != nil || (u.Scheme != "https" && u.Scheme != "http") || !strings.Contains(u.Host, ".") {
			errs["feed"] = "That doesn't look like a feed address."
		}
	}
	if len(errs) > 0 {
		p.Feed = feed
		a.profileForm(w, r, p, errs, "Nothing saved yet: fix the fields marked below.")
		return
	}
	if err := a.db.saveProfile(p); err != nil {
		a.fail(w, r, err)
		return
	}
	text := "saved your profile"
	if feed != before.Feed {
		if feed != "" { // check it now, so a typo shows at once rather than in an hour
			p.Feed = feed
			ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
			b, final, err := fetchOutside(ctx, feed, 2<<20)
			cancel()
			if err == nil {
				_, err = parseFeed(b, final)
			}
			if err != nil {
				a.profileForm(w, r, p, map[string]string{"feed": "Couldn't read it: " + err.Error() + "."}, "The rest is saved; the feed isn't.")
				return
			}
		}
		a.db.setFeed(me.Handle, feed)
		if feed != "" {
			cur, _ := a.db.findProfile(me.Handle)
			if cur != nil {
				a.fetchFeed(cur)
			}
			a.alert("new feed to look at", "@"+me.Handle+" connected a feed.", "/admin/quests")
			text = "saved; your feed is connected"
		}
	}
	a.undo.did(me.Handle, text, func() error {
		if err := a.db.saveProfile(&before); err != nil {
			return err
		}
		return a.db.setFeed(me.Handle, before.Feed)
	})
	a.back(w, r, "/me/profile")
}

// pictureSave takes an upload, crops it square from the middle, and keeps it at 512px at most.
func (a *app) pictureSave(w http.ResponseWriter, r *http.Request, me evil.User) {
	// The page's script shrinks pictures to 512 px before sending; this limit is for browsers
	// without it, sending a phone photo as it is.
	r.Body = http.MaxBytesReader(w, r.Body, 25<<20)
	f, _, err := r.FormFile("picture")
	if err != nil {
		a.pictureProblem(w, r, me, "Pick a picture first (20 MB at most).")
		return
	}
	defer f.Close()
	raw, err := io.ReadAll(f)
	if err != nil {
		a.pictureProblem(w, r, me, "That upload broke off. Try again?")
		return
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		a.pictureProblem(w, r, me, "This reads PNG, JPEG and GIF, and that "+kindOf(raw)+" isn't one. A screenshot of it works.")
		return
	}
	if cfg.Width*cfg.Height > 40_000_000 {
		a.pictureProblem(w, r, me, "That picture is over 40 megapixels. A smaller copy or a screenshot works.")
		return
	}
	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		a.pictureProblem(w, r, me, "That picture didn't decode.")
		return
	}
	var out bytes.Buffer
	if err := png.Encode(&out, squareDown(img, 512)); err != nil {
		a.fail(w, r, err)
		return
	}
	old, _ := a.db.picture(me.Handle)
	if err := a.db.setPicture(me.Handle, out.Bytes()); err != nil {
		a.fail(w, r, err)
		return
	}
	a.undo.did(me.Handle, "your new picture is up", func() error { return a.db.setPicture(me.Handle, old) })
	a.back(w, r, "/me/profile")
}

func (a *app) pictureProblem(w http.ResponseWriter, r *http.Request, me evil.User, msg string) {
	p, err := a.db.profile(me.Handle)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	a.profileForm(w, r, p, map[string]string{}, msg)
}

func (a *app) pictureRemove(w http.ResponseWriter, r *http.Request, me evil.User) {
	old, _ := a.db.picture(me.Handle)
	if err := a.db.setPicture(me.Handle, nil); err != nil {
		a.fail(w, r, err)
		return
	}
	a.undo.did(me.Handle, "back to your axolotl", func() error { return a.db.setPicture(me.Handle, old) })
	a.back(w, r, "/me/profile")
}

// kindOf names an upload the decoders refused, for the error message.
func kindOf(raw []byte) string {
	switch {
	case len(raw) >= 12 && string(raw[4:12]) == "ftypheic", len(raw) >= 12 && string(raw[4:12]) == "ftypheix", len(raw) >= 12 && string(raw[4:12]) == "ftypmif1":
		return "HEIC photo"
	case len(raw) >= 12 && string(raw[4:12]) == "ftypavif":
		return "AVIF picture"
	case http.DetectContentType(raw) == "image/webp":
		return "WebP picture"
	case strings.HasPrefix(http.DetectContentType(raw), "image/"):
		return strings.TrimPrefix(http.DetectContentType(raw), "image/") + " picture"
	}
	return "file"
}

// squareDown crops the middle square and shrinks it to at most size, averaging pixels.
func squareDown(src image.Image, size int) image.Image {
	b := src.Bounds()
	side := min(b.Dx(), b.Dy())
	x0, y0 := b.Min.X+(b.Dx()-side)/2, b.Min.Y+(b.Dy()-side)/2
	n := min(side, size)
	dst := image.NewNRGBA(image.Rect(0, 0, n, n))
	for y := 0; y < n; y++ {
		sy0, sy1 := y0+y*side/n, y0+(y+1)*side/n
		for x := 0; x < n; x++ {
			sx0, sx1 := x0+x*side/n, x0+(x+1)*side/n
			var r, g, bl, al, c uint64
			for sy := sy0; sy < max(sy1, sy0+1); sy++ {
				for sx := sx0; sx < max(sx1, sx0+1); sx++ {
					cr, cg, cb, ca := src.At(sx, sy).RGBA()
					r, g, bl, al, c = r+uint64(cr), g+uint64(cg), bl+uint64(cb), al+uint64(ca), c+1
				}
			}
			i := dst.PixOffset(x, y)
			if al == 0 {
				continue
			}
			// premultiplied sums back to straight alpha
			dst.Pix[i+0] = uint8(r * 255 / al)
			dst.Pix[i+1] = uint8(g * 255 / al)
			dst.Pix[i+2] = uint8(bl * 255 / al)
			dst.Pix[i+3] = uint8(al / c >> 8)
		}
	}
	return dst
}
