package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/evilclub-org/kit/evil"
	"github.com/evilclub-org/kit/ui"
)

// ---- what the club says to other machines

// atom is the club's feed: events as they're announced, and awards as they're given.
func (a *app) atom(w http.ResponseWriter, r *http.Request) {
	type link struct {
		Href string `xml:"href,attr"`
	}
	type item struct {
		Title   string `xml:"title"`
		Link    link   `xml:"link"`
		ID      string `xml:"id"`
		Updated string `xml:"updated"`
		Summary string `xml:"summary,omitempty"`
	}
	feed := struct {
		XMLName xml.Name `xml:"http://www.w3.org/2005/Atom feed"`
		Title   string   `xml:"title"`
		Link    link     `xml:"link"`
		ID      string   `xml:"id"`
		Updated string   `xml:"updated"`
		Items   []item   `xml:"entry"`
	}{Title: "evil club", Link: link{a.site + "/"}, ID: a.site + "/"}
	events, _ := a.db.events()
	var items []item
	var newest time.Time
	for _, e := range events {
		if e.Quest() {
			continue
		}
		items = append(items, item{Title: "event: " + e.Name, Link: link{a.site + e.Path()}, ID: a.site + "/events#" + e.Name,
			Updated: e.Created.UTC().Format(time.RFC3339), Summary: strings.TrimSpace(e.Title + ". " + e.Blurb)})
		if e.Created.After(newest) {
			newest = e.Created
		}
	}
	given, _ := a.db.awards("state = 'given'")
	for _, x := range given {
		if p, _ := a.db.findProfile(x.Handle); p == nil {
			continue
		}
		items = append(items, item{Title: "@" + x.Handle + " got " + x.Title, Link: link{a.site + "/members/" + x.Handle},
			ID: fmt.Sprintf("%s/awards/%d", a.site, x.ID), Updated: x.At.UTC().Format(time.RFC3339), Summary: x.Note})
		if x.At.After(newest) {
			newest = x.At
		}
	}
	slices.SortFunc(items, func(x, y item) int { return strings.Compare(y.Updated, x.Updated) })
	feed.Items = items[:min(40, len(items))]
	if newest.IsZero() {
		newest = time.Unix(0, 0)
	}
	feed.Updated = newest.UTC().Format(time.RFC3339)
	w.Header().Set("Content-Type", "application/atom+xml; charset=utf-8")
	w.Write([]byte(xml.Header))
	xml.NewEncoder(w).Encode(feed)
}

// wellKnown describes the club for other tools: its events and the evil ring.
func (a *app) wellKnown(w http.ResponseWriter, r *http.Request) {
	type ev struct {
		Name   string `json:"name"`
		Title  string `json:"title"`
		URL    string `json:"url"`
		State  string `json:"state"`
		Starts string `json:"starts,omitempty"`
		Ends   string `json:"ends,omitempty"`
	}
	out := struct {
		Name   string   `json:"name"`
		URL    string   `json:"url"`
		Feed   string   `json:"feed"`
		Events []ev     `json:"events"`
		Ring   []string `json:"ring"`
	}{Name: "evil club", URL: a.site, Feed: a.site + "/feed.xml", Events: []ev{}, Ring: []string{}}
	events, _ := a.db.events()
	for _, e := range events {
		x := ev{Name: e.Name, Title: e.Title, URL: a.site + e.Path(), State: e.State(a.now())}
		if !e.Starts.IsZero() {
			x.Starts = e.Starts.Format("2006-01-02")
		}
		if !e.Ends.IsZero() {
			x.Ends = e.Ends.Format("2006-01-02")
		}
		out.Events = append(out.Events, x)
	}
	for _, p := range a.ring() {
		out.Ring = append(out.Ring, "https://"+p.Website)
	}
	w.Header().Set("Access-Control-Allow-Origin", "*")
	writeJSON(w, out)
}

func (a *app) robots(w http.ResponseWriter, r *http.Request) {
	fmt.Fprintf(w, "User-agent: *\nDisallow: /admin\nDisallow: /me\nDisallow: /login\nSitemap: %s/sitemap.xml\n", a.site)
}

func (a *app) sitemap(w http.ResponseWriter, r *http.Request) {
	urls := []string{"/", "/events", "/members", "/ring"}
	if _, all, err := a.memberMap(); err == nil {
		for _, u := range all {
			urls = append(urls, "/members/"+u.Handle)
		}
	}
	w.Header().Set("Content-Type", "application/xml")
	fmt.Fprint(w, xml.Header+`<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">`)
	for _, u := range urls {
		fmt.Fprintf(w, "<url><loc>%s%s</loc></url>", a.site, u)
	}
	fmt.Fprint(w, "</urlset>\n")
}

// ---- DEMO=1: no Caddy and no auth, so the visitor is whoever the demo bar says

func (a *app) demoVisitor(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if as := r.URL.Query().Get("demo-as"); as != "" {
			http.SetCookie(w, &http.Cookie{Name: "demo_as", Value: as, Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode})
			q := r.URL.Query()
			q.Del("demo-as")
			r.URL.RawQuery = q.Encode()
			http.Redirect(w, r, r.URL.RequestURI(), http.StatusSeeOther)
			return
		}
		as := "axo"
		if c, err := r.Cookie("demo_as"); err == nil {
			as = c.Value
		}
		r.Header.Del(evil.HeaderHandle)
		r.Header.Del(evil.HeaderRole)
		if as != "stranger" {
			r.Header.Set(evil.HeaderHandle, as)
			if as == "axo" {
				r.Header.Set(evil.HeaderRole, evil.RoleAdmin)
			}
		}
		switch r.URL.Path { // auth's pages, faked just enough to click around
		case "/login":
			a.demoLogin(w, r)
			return
		case "/me":
			http.Redirect(w, r, "/me/profile", http.StatusSeeOther)
			return
		case "/admin/members":
			http.Redirect(w, r, "/admin/signups", http.StatusSeeOther)
			return
		}
		h.ServeHTTP(w, r)
	})
}

func (a *app) demoLogin(w http.ResponseWriter, r *http.Request) {
	a.render(w, r, "demo_login", ui.Page{Title: "demo", Path: "~/login", Width: "narrow", Data: struct {
		Who  []string
		Next string
	}{[]string{"axo", "nyx", "moth", "pixel", "tern", "stranger"}, r.URL.Query().Get("next")}})
}

// seedDemo fills an empty demo database with a little club.
func seedDemo(a *app) error {
	if evs, _ := a.db.events(); len(evs) > 0 {
		return nil
	}
	now := a.now()
	day := 24 * time.Hour
	for _, e := range []event{
		{Name: "chess", Kind: "event", Title: "build a chess bot", Blurb: "bots play each other every night; best one by friday wins", Starts: now.Add(-5 * day), Ends: now.Add(9 * day), Upstream: "localhost:1", Organizers: "@nyx"},
		{Name: "input", Kind: "event", Title: "the input gallery", Blurb: "weird ways to type", Starts: now.Add(-60 * day), Ends: now.Add(-30 * day), Upstream: "localhost:1", Organizers: "@axo"},
		{Name: "ship-site", Kind: "quest", Gives: "sticker", Rule: "ship-site", Organizers: "@axo"},
		{Name: "first-post", Kind: "quest", Gives: "badge", Rule: "first-post", Organizers: "@axo"},
		{Name: "show-up", Kind: "quest", Gives: "sticker", Rule: "manual", Blurb: "come to a meeting", Organizers: "@axo"},
	} {
		if err := a.db.addEvent(&e); err != nil {
			return err
		}
	}
	people := []profile{
		{Handle: "axo", Name: "the axolotl", Pronouns: "it/its", Bio: "Runs the club. Mostly harmless.", Website: "evilclub.org", Avatar: "gold", Ring: true, Birthday: now.Format("01-02")},
		{Handle: "nyx", Name: "Nyx", Pronouns: "she/her", Bio: "Chess bots and synthesizers.", Website: "nyx.example", Avatar: "dark", Ring: true, Place: "Delft",
			Socials: []social{{"github", "nyx", seeEveryone}, {"bluesky", "nyx.bsky.social", seeMembers}}},
		{Handle: "moth", Name: "Moth", Bio: "Lamps, mostly.", Avatar: "pink"},
		{Handle: "pixel", Avatar: "pink"},
		{Handle: "tern", Name: "Tern", Avatar: "dark"},
	}
	for _, p := range people {
		cur, err := a.db.profile(p.Handle)
		if err != nil {
			return err
		}
		p.Shown, p.EmailOn, p.Muted, p.Joined = map[string]string{}, true, []string{"login"}, cur.Joined
		if p.Socials == nil {
			p.Socials = []social{}
		}
		if err := a.db.saveProfile(&p); err != nil {
			return err
		}
	}
	for _, j := range [][2]string{{"chess", "nyx"}, {"chess", "moth"}, {"ship-site", "nyx"}, {"ship-site", "tern"}, {"first-post", "nyx"}, {"show-up", "moth"}, {"show-up", "pixel"}} {
		a.db.join(j[0], j[1])
	}
	a.db.finish("ship-site", "nyx")
	a.db.owe("nyx", "ship-site")
	a.db.addAward(award{Handle: "nyx", Title: "1st place", Event: "input", Note: "a keyboard made of bananas", State: "given"})
	a.db.addAward(award{Handle: "moth", Title: "2nd place", Event: "chess", Note: "bot: lampbot", State: "reported"})
	a.db.setEntries("chess", []entry{{Handle: "nyx", Title: "minimax-9000", URL: "/events/chess/bots/1", Note: "4–1"}, {Handle: "moth", Title: "lampbot", Note: "3–2"}})
	a.db.setEntries("input", []entry{{Handle: "nyx", Title: "banana keys", Note: "1st"}})
	a.db.addPosts("nyx", []post{{URL: "https://nyx.example/minimax", Title: "how my bot thinks", At: now.Add(-3 * day)}, {URL: "https://nyx.example/hello", Title: "hello, world", At: now.Add(-40 * day)}})
	a.db.db.Exec(`UPDATE profiles SET feed = 'https://nyx.example/feed.xml' WHERE handle = 'nyx'`)
	a.db.saveAnswers("moth", &answers{First: "Moth", Days: []string{"thu-13", "wed-18", "fri-18"}, Evilness: 4, Aspire: "a lamp that tweets"})
	a.db.saveAnswers("nyx", &answers{First: "Nyx", Days: []string{"wed-18", "fri-18", "thu-13"}, Evilness: 5, Comments: "more chess", Sticker: "0042"})
	a.db.setList("organizers", []string{"nyx", "axo"})
	a.db.log("@nyx finished ship-site")
	return nil
}

// ---- importing old become-evil answers

// importSignups reads the old site's submissions.jsonl. Each answer waits, keyed by a hash of
// the email, until its owner joins; then it moves onto their profile. It prints counts only.
//
//	site import data/submissions.jsonl
func importSignups(dir string, files []string) error {
	if len(files) == 0 {
		return fmt.Errorf("usage: site import <submissions.jsonl>")
	}
	db, err := openStore(filepath.Join(dir, "site.db"))
	if err != nil {
		return err
	}
	added, seen := 0, 0
	for _, path := range files {
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			var s struct {
				CreatedAt time.Time `json:"created_at"`
				FirstName string    `json:"first_name"`
				LastName  string    `json:"last_name"`
				Email     string    `json:"email"`
				DayPrefs  []string  `json:"day_prefs"`
				Evilness  int       `json:"evilness"`
				Sticker   string    `json:"sticker"`
				Aspire    string    `json:"aspire"`
				Comments  string    `json:"comments"`
			}
			if json.Unmarshal(sc.Bytes(), &s) != nil || s.Email == "" {
				continue
			}
			seen++
			ok, err := db.addSignup(emailHash(s.Email), &answers{First: s.FirstName, Last: s.LastName, Days: s.DayPrefs,
				Evilness: s.Evilness, Aspire: s.Aspire, Comments: s.Comments, Sticker: s.Sticker, Imported: true}, s.CreatedAt)
			if err != nil {
				f.Close()
				return err
			}
			if ok {
				added++
			}
		}
		f.Close()
		if err := sc.Err(); err != nil {
			return err
		}
	}
	fmt.Printf("read %d sign-ups, %d new; they wait for their owners to join\n", seen, added)
	return nil
}

// emailHash matches auth's: sha256 of the trimmed, lowercased address.
func emailHash(email string) string {
	h := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(email))))
	return hex.EncodeToString(h[:])
}
