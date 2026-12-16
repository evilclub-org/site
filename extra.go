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
	"regexp"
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
	urls := []string{"/", "/events", "/members", "/tools", "/diary", "/ring"}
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
		if q := r.URL.Query(); q.Has("demo-as") {
			as := ""
			if h := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(q.Get("demo-as")), "@")); demoHandleRE.MatchString(h) {
				as = h
				if q.Get("admin") == "on" {
					as += "." + evil.RoleAdmin
				}
			}
			http.SetCookie(w, &http.Cookie{Name: "demo_as", Value: as, Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode})
			q.Del("demo-as")
			q.Del("admin")
			r.URL.RawQuery = q.Encode()
			http.Redirect(w, r, r.URL.RequestURI(), http.StatusSeeOther)
			return
		}
		r.Header.Del(evil.HeaderHandle)
		r.Header.Del(evil.HeaderRole)
		if c, err := r.Cookie("demo_as"); err == nil && c.Value != "" {
			handle, role, _ := strings.Cut(c.Value, ".")
			if role != evil.RoleAdmin {
				role = "member"
			}
			r.Header.Set(evil.HeaderHandle, handle)
			r.Header.Set(evil.HeaderRole, role)
			a.auth.(*demoAuth).add(handle, role)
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
	next := r.URL.Query().Get("next")
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") {
		next = "/"
	}
	a.render(w, r, "demo_login", ui.Page{Title: "demo", Path: "~/login", Width: "narrow", Data: struct {
		Handle, Admin ui.Field
		Next          string
	}{
		ui.Field{Name: "demo-as", Label: "handle", Placeholder: "handle", Hint: "Anyone you like; leave empty to be a stranger."},
		ui.Field{Name: "admin", Label: "admin", Type: "checkbox"},
		next,
	}})
}

// ---- importing old become-evil answers

// importTexts takes the old site's content.json: the homepage text and its note, and the
// welcome email. A text already edited here is kept; it prints which ones it set.
func importTexts(db *store, path string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var c struct {
		Home           string `json:"home"`
		HomeNote       string `json:"home_note"`
		WelcomeSubject string `json:"welcome_subject"`
		WelcomeIntro   string `json:"welcome_intro"`
		WelcomeOutro   string `json:"welcome_outro"`
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	welcome := strings.TrimSpace(c.WelcomeIntro + "\n\n" + c.WelcomeOutro)
	for _, t := range []struct{ key, body string }{
		{"home", c.Home}, {"home_note", c.HomeNote}, {"welcome_subject", c.WelcomeSubject}, {"welcome", welcome},
	} {
		body := strings.TrimSpace(strings.ReplaceAll(t.body, "\r", ""))
		if body == "" {
			continue
		}
		if have, err := db.text(t.key); err != nil {
			return err
		} else if have != nil {
			fmt.Printf("text %s: kept, it was already edited here\n", t.key)
			continue
		}
		if err := db.setText(t.key, body, "import"); err != nil {
			return err
		}
		fmt.Printf("text %s: set from the old site\n", t.key)
	}
	return nil
}

// importSignups reads the old site's submissions.jsonl. Each answer waits, keyed by a hash of
// the email, until its owner joins; then it moves onto their profile. It prints counts only.
//
//	site import data/submissions.jsonl data/content.json
func importSignups(dir string, files []string) error {
	if len(files) == 0 {
		return fmt.Errorf("usage: site import <submissions.jsonl> [content.json]")
	}
	db, err := openStore(filepath.Join(dir, "site.db"))
	if err != nil {
		return err
	}
	added, seen := 0, 0
	for _, path := range files {
		if strings.HasSuffix(path, ".json") { // the old site's content.json: its texts
			if err := importTexts(db, path); err != nil {
				return err
			}
			continue
		}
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

// demoHandleRE is auth's rule for handles.
var demoHandleRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,18}[a-z0-9])$`)
