// Site is evilclub.org itself: the homepage, events and quests, members and their portfolios,
// the evil ring, notifications, and every admin section except members, which is auth's.
//
// Who's visiting comes from Caddy's X-Evil-* headers (see the kit). Site and auth talk over the
// internal network with INTERNAL_KEY; events report placings with a key of their own.
package main

import (
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/evilclub-org/kit/evil"
	"github.com/evilclub-org/kit/ui"
)

//go:embed all:templates
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

type app struct {
	db    *store
	ui    *ui.Site
	set   *settings
	auth  authAPI
	site  string // public origin
	key   string // INTERNAL_KEY
	demo  bool
	undo  *undos
	web   *http.Client // for feeds, members' sites and events
	ntfy  func(topic, title, body, link string) error
	clock func() time.Time
}

func main() {
	dir := evil.Env("DATA_DIR", "data")
	if len(os.Args) > 1 && os.Args[1] == "import" {
		if err := importSignups(dir, os.Args[2:]); err != nil {
			log.Fatal(err)
		}
		return
	}
	if len(os.Args) > 1 && strings.TrimLeft(os.Args[1], "-") == "healthcheck" {
		os.Exit(evil.Healthcheck(":" + evil.Env("PORT", "8080")))
	}
	a, err := newApp(dir)
	if err != nil {
		log.Fatal(err)
	}
	go a.upkeep()
	evil.Run(a.routes())
}

func newApp(dir string) (*app, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	db, err := openStore(filepath.Join(dir, "site.db"))
	if err != nil {
		return nil, err
	}
	a := &app{
		db:    db,
		demo:  evil.Env("DEMO", "") == "1",
		key:   evil.Env("INTERNAL_KEY", ""),
		undo:  newUndos(),
		web:   &http.Client{Timeout: 15 * time.Second},
		clock: time.Now,
	}
	a.site = strings.TrimSuffix(evil.Env("SITE_URL", "https://evilclub.org"), "/")
	if a.demo && os.Getenv("SITE_URL") == "" {
		a.site = "http://localhost:" + evil.Env("PORT", "8080")
	}
	if a.set, err = loadSettings(filepath.Join(dir, "settings.json")); err != nil {
		return nil, err
	}
	switch {
	case a.demo:
		a.auth = newDemoAuth()
		a.ntfy = func(topic, title, _, _ string) error {
			log.Printf("demo ntfy to a %d-char topic: %s", len(topic), title)
			return nil
		}
	case a.key == "":
		return nil, errors.New("INTERNAL_KEY is not set: site needs it to ask auth about members (DEMO=1 to try it without)")
	default:
		a.auth = &authClient{base: strings.TrimSuffix(evil.Env("AUTH_URL", "http://auth:8080"), "/"), key: a.key,
			c: &http.Client{Timeout: 20 * time.Second}}
		a.ntfy = a.ntfyPost
	}
	tmpl, _ := fs.Sub(templateFS, "templates")
	a.ui, err = ui.New(ui.Config{SiteURL: a.site}, tmpl, "*.html")
	if err != nil {
		return nil, err
	}
	return a, nil
}

func (a *app) routes() http.Handler {
	mux := http.NewServeMux()
	a.ui.Mount(mux)
	static, _ := fs.Sub(staticFS, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))

	// everyone
	mux.HandleFunc("GET /{$}", a.home)
	mux.HandleFunc("GET /events", a.eventsPage)
	mux.HandleFunc("GET /tools", a.toolsPage)
	mux.HandleFunc("GET /quests", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/events#quests", http.StatusSeeOther)
	})
	mux.HandleFunc("GET /members", a.membersPage)
	mux.HandleFunc("GET /members/{handle}", a.memberPage)
	mux.HandleFunc("GET /members/{handle}/picture", a.picturePage)
	mux.HandleFunc("GET /ring", a.ringPage)
	mux.HandleFunc("GET /ring/{handle}/{dir}", a.ringHop)
	mux.HandleFunc("GET /feed.xml", a.atom)
	mux.HandleFunc("GET /.well-known/evilclub.json", a.wellKnown)
	mux.HandleFunc("GET /robots.txt", a.robots)
	mux.HandleFunc("GET /sitemap.xml", a.sitemap)

	// members
	mux.HandleFunc("GET /hello", a.member(a.helloPage))
	mux.HandleFunc("POST /hello", a.member(a.helloSave))
	mux.HandleFunc("GET /become-evil", func(w http.ResponseWriter, r *http.Request) { a.back(w, r, "/hello") }) // old welcome emails
	mux.HandleFunc("POST /join/{name}", a.member(a.joinEvent))
	mux.HandleFunc("POST /join/{name}/leave", a.member(a.leaveEvent))
	mux.HandleFunc("GET /me/profile", a.member(a.profilePage))
	mux.HandleFunc("POST /me/profile", a.member(a.profileSave))
	mux.HandleFunc("POST /me/profile/picture", a.member(a.pictureSave))
	mux.HandleFunc("POST /me/profile/picture/remove", a.member(a.pictureRemove))
	mux.HandleFunc("GET /me/notify", a.member(a.notifyPage))
	mux.HandleFunc("POST /me/notify", a.member(a.notifySave))
	mux.HandleFunc("POST /me/notify/phone", a.member(a.notifyPhone))
	mux.HandleFunc("POST /me/notify/test", a.member(a.notifyTest))
	mux.HandleFunc("POST /me/notify/topic", a.member(a.notifyTopic))
	mux.HandleFunc("POST /undo/{token}", a.member(a.undoDo))

	// admins
	mux.HandleFunc("GET /admin", a.admin(a.overview))
	mux.HandleFunc("GET /admin/signups", a.admin(a.signupsPage))
	mux.HandleFunc("GET /admin/signups.csv", a.admin(a.signupsCSV))
	mux.HandleFunc("GET /admin/events", a.admin(a.adminEvents))
	mux.HandleFunc("POST /admin/events", a.admin(a.addEvent))
	mux.HandleFunc("POST /admin/events/{name}", a.admin(a.editEvent))
	mux.HandleFunc("POST /admin/events/{name}/key", a.admin(a.eventKey))
	mux.HandleFunc("POST /admin/events/{name}/delete", a.admin(a.deleteEvent))
	mux.HandleFunc("GET /admin/quests", a.admin(a.adminQuests))
	mux.HandleFunc("POST /admin/quests/{name}/done", a.admin(a.questDone))
	mux.HandleFunc("POST /admin/stickers/{id}/give", a.admin(a.giveSticker))
	mux.HandleFunc("POST /admin/feeds/{handle}/{verdict}", a.admin(a.judgeFeed))
	mux.HandleFunc("GET /admin/awards", a.admin(a.adminAwards))
	mux.HandleFunc("POST /admin/awards", a.admin(a.giveAward))
	mux.HandleFunc("POST /admin/awards/{id}/{do}", a.admin(a.awardDo))
	mux.HandleFunc("GET /admin/notify", a.admin(a.adminNotify))
	mux.HandleFunc("POST /admin/notify", a.admin(a.notifySend))
	mux.HandleFunc("POST /admin/lists", a.admin(a.saveList))
	mux.HandleFunc("GET /admin/text", a.admin(a.adminText))
	mux.HandleFunc("POST /admin/text", a.admin(a.saveText))
	mux.HandleFunc("GET /admin/settings", a.admin(a.adminSettings))
	mux.HandleFunc("POST /admin/settings", a.admin(a.saveSettings))
	mux.HandleFunc("POST /admin/settings/{key}/reset", a.admin(a.resetSetting))
	mux.HandleFunc("POST /admin/settings/ntfy-test", a.admin(a.ntfyTest))
	mux.HandleFunc("GET /admin/activity", a.admin(a.adminActivity))

	// auth and events, over the internal network
	mux.HandleFunc("POST /_site/joined", a.internal(a.hookJoined))
	mux.HandleFunc("POST /_site/login", a.internal(a.hookLogin))
	mux.HandleFunc("POST /_site/gone", a.internal(a.hookGone))
	mux.HandleFunc("GET /_site/text/{key}", a.internal(a.hookText))
	mux.HandleFunc("POST /_site/claims", a.eventClaims)
	mux.HandleFunc("POST /_site/report", a.eventReport)

	var h http.Handler = mux
	h = http.NewCrossOriginProtection().Handler(h)
	if a.demo {
		h = a.demoVisitor(h)
	}
	return a.guard(h)
}

// guard sets the headers every page wants.
func (a *app) guard(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hd := w.Header()
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("Referrer-Policy", "strict-origin-when-cross-origin")
		hd.Set("Content-Security-Policy", "frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		if r.Method != http.MethodGet || strings.HasPrefix(r.URL.Path, "/me/") || strings.HasPrefix(r.URL.Path, "/admin") {
			hd.Set("Cache-Control", "no-store")
		}
		h.ServeHTTP(w, r)
	})
}

type handler func(w http.ResponseWriter, r *http.Request, me evil.User)

// member needs a logged-in visitor; strangers go to the login page and come back.
func (a *app) member(h handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		me := evil.UserFrom(r)
		if !me.LoggedIn() {
			if r.Method != http.MethodGet {
				http.Error(w, "log in first", http.StatusUnauthorized)
				return
			}
			http.Redirect(w, r, "/login?next="+urlQuery(r.URL.RequestURI()), http.StatusSeeOther)
			return
		}
		h(w, r, me)
	}
}

func (a *app) admin(h handler) http.HandlerFunc {
	return a.member(func(w http.ResponseWriter, r *http.Request, me evil.User) {
		if !me.IsAdmin() {
			a.ui.Error(w, r, http.StatusForbidden, ui.Page{})
			return
		}
		h(w, r, me)
	})
}

// render draws a page; a member's own pages get the undo status from their last action.
func (a *app) render(w http.ResponseWriter, r *http.Request, name string, p ui.Page) {
	// Like the old site: stars, fire and the axolotl everywhere but admin, where they'd
	// only get in the way of work.
	if !strings.HasPrefix(r.URL.Path, "/admin") {
		p.Fx.Stars, p.Fx.Fire, p.Fx.Axolotl, p.Fx.Sound, p.Fx.Eggs = true, true, true, true, true
	}
	if p.Status == nil {
		if me := evil.UserFrom(r); me.LoggedIn() {
			p.Status = a.undo.status(me.Handle, r.URL.Path)
		}
	}
	a.ui.Render(w, r, name, p)
}

func (a *app) fail(w http.ResponseWriter, r *http.Request, err error) {
	log.Printf("%s %s: %v", r.Method, r.URL.Path, err)
	a.ui.Error(w, r, http.StatusInternalServerError, ui.Page{})
}

func (a *app) notFound(w http.ResponseWriter, r *http.Request) {
	a.ui.Error(w, r, http.StatusNotFound, ui.Page{})
}

func (a *app) back(w http.ResponseWriter, r *http.Request, to string) {
	http.Redirect(w, r, to, http.StatusSeeOther)
}

func (a *app) now() time.Time { return a.db.now() }

// logAs writes to the activity log, saying who did it.
func (a *app) logAs(me evil.User, format string, args ...any) {
	a.db.log("@" + me.Handle + " " + fmt.Sprintf(format, args...))
}

func pathID(r *http.Request, name string) int64 {
	n, _ := strconv.ParseInt(r.PathValue(name), 10, 64)
	return n
}

func urlQuery(s string) string {
	return strings.NewReplacer("%", "%25", "&", "%26", "+", "%2B", "#", "%23", "?", "%3F", " ", "%20").Replace(s)
}

// upkeep runs the club's clockwork: sends go out within seconds, events are checked every few
// minutes, feeds and quests every hour or so.
func (a *app) upkeep() {
	var health, hourly, daily time.Time
	for tick := time.NewTicker(2 * time.Second); ; <-tick.C {
		a.deliverDue()
		now := a.clock()
		if now.Sub(health) >= a.set.duration("HEALTH_EVERY") {
			health = now
			go a.checkHealth()
		}
		if now.Sub(hourly) >= a.set.duration("CHECK_EVERY") {
			hourly = now
			go a.checkAll()
		}
		if now.Sub(daily) >= 24*time.Hour {
			daily = now
			a.db.sweep()
		}
	}
}
