package main

import (
	"image"
	"image/color"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evilclub-org/kit/evil"
)

// fakeAuth is auth as site sees it: members, and every email it was asked to send.
type fakeAuth struct {
	mu    sync.Mutex
	list  []authMember
	mails []string // "handle: subject"
}

func (f *fakeAuth) members() ([]authMember, error) { return f.list, nil }
func (f *fakeAuth) activity(int) ([]logEntry, error) {
	return []logEntry{{time.Now(), "@nyx logged in on Firefox"}}, nil
}
func (f *fakeAuth) send(handles []string, subject, _, _ string) (sendResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, h := range handles {
		f.mails = append(f.mails, h+": "+subject)
	}
	return sendResult{Sent: len(handles), Failed: []string{}, Missing: []string{}}, nil
}

type testApp struct {
	*app
	fa    *fakeAuth
	h     http.Handler
	ntfys []string
}

func newTestApp(t *testing.T) *testApp {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("INTERNAL_KEY", "k3y")
	t.Setenv("SITE_URL", "https://evilclub.test")
	a, err := newApp(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.db.db.Close() })
	now := time.Now()
	fa := &fakeAuth{list: []authMember{
		{"boss", "admin", now.AddDate(-1, 0, 0), now},
		{"nyx", "member", now.AddDate(0, -2, 0), now},
		{"moth", "member", now.AddDate(0, -1, 0), now},
	}}
	ta := &testApp{app: a, fa: fa}
	a.auth = fa
	a.ntfy = func(topic, title, _, _ string) error {
		fa.mu.Lock()
		defer fa.mu.Unlock()
		ta.ntfys = append(ta.ntfys, title)
		return nil
	}
	ta.h = a.routes()
	return ta
}

// as makes a request as a member ("" for a stranger), the way Caddy would pass it on.
func (ta *testApp) as(handle, method, path string, form url.Values) *httptest.ResponseRecorder {
	var r *http.Request
	if form != nil {
		r = httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	} else {
		r = httptest.NewRequest(method, path, nil)
	}
	if handle != "" {
		r.Header.Set(evil.HeaderHandle, handle)
		if handle == "boss" {
			r.Header.Set(evil.HeaderRole, evil.RoleAdmin)
		}
	}
	w := httptest.NewRecorder()
	ta.h.ServeHTTP(w, r)
	return w
}

func TestWhoMayDoWhat(t *testing.T) {
	ta := newTestApp(t)
	for _, c := range []struct {
		who, method, path string
		want              int
	}{
		{"", "GET", "/", 200},
		{"", "GET", "/members/nyx", 200},
		{"", "GET", "/hello", http.StatusSeeOther},
		{"", "POST", "/join/x", http.StatusUnauthorized},
		{"nyx", "GET", "/me/profile", 200},
		{"nyx", "GET", "/admin", http.StatusForbidden},
		{"nyx", "POST", "/admin/notify", http.StatusForbidden},
		{"boss", "GET", "/admin", 200},
		{"", "POST", "/_site/joined", http.StatusForbidden},
		{"", "POST", "/_site/report", http.StatusForbidden},
		{"", "GET", "/members/ghost", 404},
	} {
		if w := ta.as(c.who, c.method, c.path, url.Values{}); w.Code != c.want {
			t.Errorf("%s %s as %q = %d, want %d", c.method, c.path, c.who, w.Code, c.want)
		}
	}
	// a forged cross-site form is refused even for an admin
	r := httptest.NewRequest("POST", "/admin/notify", nil)
	r.Header.Set(evil.HeaderHandle, "boss")
	r.Header.Set(evil.HeaderRole, evil.RoleAdmin)
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	w := httptest.NewRecorder()
	ta.h.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Errorf("cross-site POST = %d", w.Code)
	}
}

// Hidden fields stay hidden from who shouldn't see them, and the birth year from everyone.
func TestProfileVisibility(t *testing.T) {
	ta := newTestApp(t)
	w := ta.as("nyx", "POST", "/me/profile", url.Values{"name": {"Nyx"}, "place": {"Delft"}, "pronouns": {"she/her"},
		"bio": {"chess bots"}, "who-bio": {"members"}, "bday-d": {"31"}, "bday-m": {"07"}, "bday-y": {"2001"},
		"s-value-0": {"github.com/nyxgh"}, "s-who-0": {"members"}})
	if w.Code != http.StatusSeeOther {
		t.Fatalf("save = %d: %s", w.Code, w.Body)
	}
	stranger := ta.as("", "GET", "/members/nyx", nil).Body.String()
	member := ta.as("moth", "GET", "/members/nyx", nil).Body.String()
	self := ta.as("nyx", "GET", "/members/nyx", nil).Body.String()
	for _, c := range []struct {
		page, text string
		want       bool
	}{
		{stranger, "Nyx", true}, {stranger, "chess bots", false}, {stranger, "nyxgh", false},
		{member, "chess bots", true}, {member, "nyxgh", true},
		{self, "Delft", false}, {self, "she/her", false}, {self, "2001", false}, // dropped fields aren't kept
	} {
		if strings.Contains(c.page, c.text) != c.want {
			t.Errorf("%q shown = %v, want %v", c.text, !c.want, c.want)
		}
	}
	// bad input saves nothing and says what's wrong
	if p, _ := ta.db.findProfile("nyx"); p.Birthday != "07-31" || p.BirthYear != 2001 {
		t.Errorf("birthday saved as %q %d", p.Birthday, p.BirthYear)
	}
	w = ta.as("nyx", "POST", "/me/profile", url.Values{"name": {"Changed"}, "bday-d": {"31"}, "bday-m": {"02"}, "website": {"http://x.com"}})
	if !strings.Contains(w.Body.String(), "February has no 31") || !strings.Contains(w.Body.String(), "https only") {
		t.Error("errors not shown")
	}
	if p, _ := ta.db.findProfile("nyx"); p.Name != "Nyx" {
		t.Errorf("a bad form saved name %q", p.Name)
	}
}

func TestHello(t *testing.T) {
	ta := newTestApp(t)
	if w := ta.as("nyx", "GET", "/become-evil", nil); w.Header().Get("Location") != "/hello" {
		t.Errorf("old link goes to %q", w.Header().Get("Location"))
	}
	page := ta.as("nyx", "GET", "/hello?next=/events/chess", nil).Body.String()
	for _, want := range []string{"how evil are you?", "what do you want to make?", "anything for us?", `href="/events/chess">skip`} {
		if !strings.Contains(page, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if strings.Contains(page, "first name") || strings.Contains(page, "which days") {
		t.Error("name and days are no longer asked")
	}
	if strings.Contains(ta.as("nyx", "GET", "/me/profile", nil).Body.String(), "become-evil") {
		t.Error("the account menu still has become-evil")
	}
	// an old sign-up's name and days survive the new answers
	ta.db.saveAnswers("nyx", &answers{First: "Nyx", Days: []string{"thu-13"}, Evilness: 2})
	f := url.Values{"evilness": {"9"}, "aspire": {"a bot"}, "sticker": {"0042"}, "next": {"//evil.example"}}
	if w := ta.as("nyx", "POST", "/hello", f); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/events" {
		t.Fatalf("answer = %d %s", w.Code, w.Header().Get("Location"))
	}
	p, _ := ta.db.findProfile("nyx")
	if a := p.Answers; a == nil || a.First != "Nyx" || strings.Join(a.Days, ",") != "thu-13" || a.Evilness != 5 || a.Aspire != "a bot" || a.Sticker != "0042" {
		t.Fatalf("answers = %+v", p.Answers)
	}
	csv := ta.as("boss", "GET", "/admin/signups.csv", nil).Body.String()
	if !strings.Contains(csv, "nyx,Nyx,") || !strings.Contains(csv, "a bot") {
		t.Errorf("csv = %s", csv)
	}
}

// Old answers wait under the email's hash and move to the member when auth says they joined.
func TestImportAndWelcome(t *testing.T) {
	ta := newTestApp(t)
	dir := t.TempDir()
	file := filepath.Join(dir, "submissions.jsonl")
	os.WriteFile(file, []byte(`{"id":"a1","created_at":"2026-11-20T10:00:00Z","first_name":"Moth","last_name":"Lamp","email":"Moth@Example.com ","date_of_birth":"2004-01-01","day_prefs":["fri-18","wed-18","thu-13"],"evilness":4,"aspire":"lamps"}
not json
{"id":"a2","created_at":"2026-11-21T10:00:00Z","first_name":"Other","email":"other@example.com","day_prefs":[],"evilness":1}
`), 0o600)
	path := ta.db.path()
	ta.db.db.Close()
	if err := importSignups(filepath.Dir(path), []string{file}); err != nil {
		t.Fatal(err)
	}
	ta2 := reopen(t, ta, path)
	if n, _ := ta2.db.unclaimed(); n != 2 {
		t.Fatalf("waiting = %d", n)
	}
	r := httptest.NewRequest("POST", "/_site/joined", strings.NewReader(`{"handle":"moth","email_hash":"`+emailHash("moth@example.com")+`"}`))
	r.Header.Set("X-Evil-Key", "k3y")
	w := httptest.NewRecorder()
	ta2.h.ServeHTTP(w, r)
	if w.Code != http.StatusNoContent {
		t.Fatalf("joined = %d", w.Code)
	}
	p, _ := ta2.db.findProfile("moth")
	if p.Answers == nil || p.Answers.Aspire != "lamps" || p.Name != "Moth Lamp" {
		t.Fatalf("profile = %+v", p)
	}
	if n, _ := ta2.db.unclaimed(); n != 1 {
		t.Errorf("waiting after claim = %d", n)
	}
	time.Sleep(50 * time.Millisecond) // the welcome goes out in the background
	ta2.fa.mu.Lock()
	defer ta2.fa.mu.Unlock()
	if len(ta2.fa.mails) != 1 || ta2.fa.mails[0] != "moth: you're evil now, @moth" {
		t.Errorf("mails = %v", ta2.fa.mails)
	}
}

func (s *store) path() string {
	var file string
	s.db.QueryRow(`SELECT file FROM pragma_database_list WHERE name = 'main'`).Scan(&file)
	return file
}

func reopen(t *testing.T, old *testApp, path string) *testApp {
	db, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	old.app.db = db
	old.h = old.app.routes()
	t.Cleanup(func() { db.db.Close() })
	return old
}

// A quest is done once: one sticker owed, one message, and handing it out takes one from the box.
func TestQuestsAndStickers(t *testing.T) {
	ta := newTestApp(t)
	ta.db.addEvent(&event{Name: "show-up", Kind: "quest", Gives: "sticker", Rule: "manual"})
	ta.set.update(map[string]string{"STICKERS_IN_BOX": "10", "STICKERS_WARN": "10", "NTFY_TOPIC": "admin-topic-123456"})
	for i := 0; i < 2; i++ {
		ta.as("boss", "POST", "/admin/quests/show-up/done", url.Values{"handle": {"@nyx"}})
	}
	owed, _ := ta.db.owed()
	if len(owed) != 1 || owed[0].Handle != "nyx" {
		t.Fatalf("owed = %+v", owed)
	}
	if mails := len(ta.fa.mails); mails != 1 {
		t.Errorf("quest emails = %d", mails)
	}
	ta.as("boss", "POST", "/admin/stickers/1/give", url.Values{})
	if n := ta.set.int("STICKERS_IN_BOX"); n != 9 {
		t.Errorf("box = %d", n)
	}
	time.Sleep(50 * time.Millisecond)
	ta.fa.mu.Lock()
	if len(ta.ntfys) == 0 || !strings.Contains(ta.ntfys[len(ta.ntfys)-1], "stickers running low") {
		t.Errorf("admin alerts = %v", ta.ntfys)
	}
	ta.fa.mu.Unlock()
	// undo puts the sticker and the count back
	page := ta.as("boss", "GET", "/admin/quests", nil).Body.String()
	undo := regexpFind(page, `/undo/[A-Za-z0-9]+`)
	ta.as("boss", "POST", undo, url.Values{})
	if owed, _ := ta.db.owed(); len(owed) != 1 || ta.set.int("STICKERS_IN_BOX") != 10 {
		t.Errorf("after undo: owed %d, box %d", len(owed), ta.set.int("STICKERS_IN_BOX"))
	}
}

// Placings need the event's own key, and wait for an admin.
func TestEventReports(t *testing.T) {
	ta := newTestApp(t)
	w := ta.as("boss", "POST", "/admin/events", url.Values{"name": {"chess"}, "kind": {"event"}, "starts": {"2026-12-01"}, "ends": {"2026-12-31"}})
	key := regexpFind(w.Body.String(), `ev_[a-z0-9]+`)
	if key == "" {
		t.Fatal("no key shown")
	}
	report := func(k string) int {
		r := httptest.NewRequest("POST", "/_site/report", strings.NewReader(`{"placings":[{"handle":"@nyx","title":"1st place"},{"handle":"ghost","title":"2nd"}]}`))
		r.Header.Set("X-Event-Key", k)
		w := httptest.NewRecorder()
		ta.h.ServeHTTP(w, r)
		return w.Code
	}
	if c := report("ev_wrong"); c != http.StatusForbidden {
		t.Errorf("wrong key = %d", c)
	}
	if c := report(key); c != 200 {
		t.Fatalf("report = %d", c)
	}
	if strings.Contains(ta.as("", "GET", "/members/nyx", nil).Body.String(), "1st place") {
		t.Error("an unconfirmed placing shows")
	}
	rep, _ := ta.db.awards("state = 'reported'")
	if len(rep) != 1 {
		t.Fatalf("reported = %+v (ghost must be skipped)", rep)
	}
	ta.as("boss", "POST", "/admin/awards/"+itoa(rep[0].ID)+"/confirm", url.Values{})
	if !strings.Contains(ta.as("", "GET", "/members/nyx", nil).Body.String(), "1st place") {
		t.Error("a confirmed placing doesn't show")
	}
	// a new key retires the old one
	ta.as("boss", "POST", "/admin/events/chess/key", url.Values{})
	if c := report(key); c != http.StatusForbidden {
		t.Errorf("old key after a new one = %d", c)
	}
}

// Sends wait 10 seconds, skip who muted the topic, and undo stops them.
func TestNotify(t *testing.T) {
	ta := newTestApp(t)
	ta.as("moth", "POST", "/me/notify", url.Values{"email": {"on"}}) // mutes everything, news included
	ta.as("boss", "POST", "/admin/notify", url.Values{"to": {"everyone"}, "title": {"hello"}})
	ta.deliverDue()
	if len(ta.fa.mails) != 0 {
		t.Fatal("sent before the 10 seconds")
	}
	ta.db.now = func() time.Time { return time.Now().Add(11 * time.Second) }
	ta.deliverDue()
	if got := strings.Join(ta.fa.mails, "|"); got != "boss: hello|nyx: hello" {
		t.Errorf("mails = %s", got)
	}
	ta.db.now = time.Now
	ta.as("boss", "POST", "/admin/notify", url.Values{"to": {"members"}, "members": {"@moth"}, "title": {"direct"}})
	undo := regexpFind(ta.as("boss", "GET", "/admin/notify", nil).Body.String(), `/undo/[A-Za-z0-9]+`)
	ta.as("boss", "POST", undo, url.Values{})
	ta.db.now = func() time.Time { return time.Now().Add(11 * time.Second) }
	ta.deliverDue()
	if len(ta.fa.mails) != 2 {
		t.Errorf("an undone send went out: %v", ta.fa.mails)
	}
	if w := ta.as("boss", "POST", "/admin/notify", url.Values{"to": {"members"}, "members": {"@ghost"}, "title": {"x"}}); !strings.Contains(w.Body.String(), "no member @ghost") {
		t.Error("unknown handle not reported")
	}
}

func TestSettings(t *testing.T) {
	ta := newTestApp(t)
	t.Setenv("HEALTH_EVERY", "2m")
	if v, src := ta.set.source("HEALTH_EVERY"); v != "2m" || src != ".env" {
		t.Errorf("env = %s from %s", v, src)
	}
	w := ta.as("boss", "POST", "/admin/settings", url.Values{"HEALTH_EVERY": {"3m"}, "CHECK_EVERY": {"5s"}})
	if !strings.Contains(w.Body.String(), "Nothing saved") || ta.set.get("HEALTH_EVERY") != "2m" {
		t.Error("one bad value must save nothing")
	}
	ta.as("boss", "POST", "/admin/settings", url.Values{"HEALTH_EVERY": {"3m"}, "NTFY_TOPIC": {"secret-topic-0001"}})
	if v, src := ta.set.source("HEALTH_EVERY"); v != "3m" || src != "app" {
		t.Errorf("app = %s from %s", v, src)
	}
	if strings.Contains(ta.as("boss", "GET", "/admin/settings", nil).Body.String(), "secret-topic-0001") {
		t.Error("a secret was sent to the page")
	}
	ta.as("boss", "POST", "/admin/settings", url.Values{"NTFY_TOPIC": {""}}) // empty keeps it
	if ta.set.get("NTFY_TOPIC") != "secret-topic-0001" {
		t.Error("an empty secret field cleared it")
	}
	ta.as("boss", "POST", "/admin/settings/HEALTH_EVERY/reset", url.Values{})
	if v, _ := ta.set.source("HEALTH_EVERY"); v != "2m" {
		t.Errorf("after reset = %s", v)
	}
}

func TestProse(t *testing.T) {
	got := string(prose("Hi {there} <b>x</b>\n\n[ok](/events) [mail](mailto:a@b.c) [no](javascript:alert(1)) [no](http://x.com)"))
	for _, want := range []string{`<span class="k-accent">there</span>`, "&lt;b&gt;", `<a href="/events">ok</a>`, `<a href="mailto:a@b.c">mail</a>`, "[no](javascript:alert(1))", "[no](http://x.com)"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %s", want, got)
		}
	}
}

func TestFeeds(t *testing.T) {
	base, _ := url.Parse("https://nyx.example/feed.xml")
	rss := `<?xml version="1.0" encoding="UTF-8"?><rss version="2.0"><channel><title>nyx</title>
<item><title>how my bot thinks</title><link>https://nyx.example/minimax</link><pubDate>Tue, 08 Dec 2026 10:00:00 +0000</pubDate></item>
<item><title>no date</title><link>https://nyx.example/x</link></item>
<item><title>sneaky</title><link>javascript:alert(1)</link><pubDate>Tue, 08 Dec 2026 10:00:00 +0000</pubDate></item>
</channel></rss>`
	posts, err := parseFeed([]byte(rss), base)
	if err != nil || len(posts) != 1 || posts[0].Title != "how my bot thinks" {
		t.Fatalf("rss = %+v, %v", posts, err)
	}
	atom := `<?xml version="1.0" encoding="utf-8"?><feed xmlns="http://www.w3.org/2005/Atom"><title>moth</title>
<entry><title>lamps</title><link rel="alternate" href="/lamps"/><updated>2026-12-01T09:00:00Z</updated></entry>
<entry><title>newer</title><link href="https://moth.example/new"/><published>2026-12-10T09:00:00+01:00</published></entry>
</feed>`
	posts, err = parseFeed([]byte(atom), base)
	if err != nil || len(posts) != 2 || posts[0].Title != "newer" || posts[1].URL != "https://nyx.example/lamps" {
		t.Fatalf("atom = %+v, %v", posts, err)
	}
	if _, err := parseFeed([]byte("<html><body>hi</body></html>"), base); err == nil {
		t.Error("a web page passed as a feed")
	}
}

// Member-given addresses never reach the club's own network.
func TestOnlyPublicAddresses(t *testing.T) {
	for addr, want := range map[string]bool{
		"93.184.216.34": true, "2606:4700::1111": true,
		"127.0.0.1": false, "10.0.0.5": false, "172.18.0.3": false, "192.168.1.1": false, "169.254.169.254": false,
		"100.64.1.1": false, "::1": false, "fd00::1": false, "0.0.0.0": false, "::ffff:127.0.0.1": false,
	} {
		if got := public(netip.MustParseAddr(addr)); got != want {
			t.Errorf("public(%s) = %v", addr, got)
		}
	}
	if _, _, err := fetchOutside(t.Context(), "http://127.0.0.1:1/", 100); err == nil {
		t.Error("fetched a loopback address")
	}
}

func TestSquareDown(t *testing.T) {
	src := image.NewNRGBA(image.Rect(0, 0, 2000, 1000))
	for y := 0; y < 1000; y++ {
		for x := 0; x < 2000; x++ {
			src.Set(x, y, color.NRGBA{200, 100, 50, 255})
		}
	}
	out := squareDown(src, 512)
	if b := out.Bounds(); b.Dx() != 512 || b.Dy() != 512 {
		t.Fatalf("size = %v", b)
	}
	if c := color.NRGBAModel.Convert(out.At(100, 100)).(color.NRGBA); c != (color.NRGBA{200, 100, 50, 255}) {
		t.Errorf("colour = %v", c)
	}
	small := squareDown(image.NewNRGBA(image.Rect(0, 0, 40, 60)), 512)
	if small.Bounds().Dx() != 40 {
		t.Errorf("small pictures aren't blown up: %v", small.Bounds())
	}
}

func TestRing(t *testing.T) {
	ta := newTestApp(t)
	for _, h := range []string{"boss", "nyx", "moth"} {
		ta.as(h, "POST", "/me/profile", url.Values{"website": {h + ".example"}, "ring": {"on"}})
	}
	ta.as("moth", "POST", "/me/profile", url.Values{"website": {"moth.example"}, "ring": {"on"}, "who-website": {"members"}}) // not public: out of the ring
	for from, want := range map[string]string{"boss": "https://nyx.example", "nyx": "https://boss.example", "stranger": "https://boss.example"} {
		if w := ta.as("", "GET", "/ring/"+from+"/next", nil); w.Header().Get("Location") != want {
			t.Errorf("next from %s = %s", from, w.Header().Get("Location"))
		}
	}
}

func regexpFind(s, re string) string { return regexp.MustCompile(re).FindString(s) }

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// Events learn who owns an email hash only for hashes they send, with their own key, and
// a placing sent twice is kept once.
func TestClaimsAndRepeats(t *testing.T) {
	ta := newTestApp(t)
	key := regexpFind(ta.as("boss", "POST", "/admin/events", url.Values{"name": {"input"}, "kind": {"event"}, "starts": {"2025-10-16"}, "ends": {"2025-11-15"}}).Body.String(), `ev_[a-z0-9]+`)
	hash := emailHash("nyx@example.com")
	r := httptest.NewRequest("POST", "/_site/joined", strings.NewReader(`{"handle":"nyx","email_hash":"`+hash+`"}`))
	r.Header.Set("X-Evil-Key", "k3y")
	ta.h.ServeHTTP(httptest.NewRecorder(), r)

	post := func(path, k, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", path, strings.NewReader(body))
		r.Header.Set("X-Event-Key", k)
		w := httptest.NewRecorder()
		ta.h.ServeHTTP(w, r)
		return w
	}
	other := emailHash("someone@example.com")
	if w := post("/_site/claims", "ev_wrong", `{"hashes":["`+hash+`"]}`); w.Code != http.StatusForbidden {
		t.Errorf("wrong key = %d", w.Code)
	}
	w := post("/_site/claims", key, `{"hashes":["`+hash+`","`+other+`"]}`)
	if got := strings.TrimSpace(w.Body.String()); got != `{"`+hash+`":"nyx"}` {
		t.Errorf("claims = %s", got)
	}
	if w := post("/_site/claims", key, `{"hashes":[]}`); strings.TrimSpace(w.Body.String()) != "{}" {
		t.Errorf("nothing asked = %s", w.Body)
	}
	for range 2 {
		post("/_site/report", key, `{"placings":[{"handle":"nyx","title":"1st place","note":"input: knob"}]}`)
	}
	if rep, _ := ta.db.awards("handle = 'nyx'"); len(rep) != 1 {
		t.Errorf("placings kept = %d, want 1", len(rep))
	}
	// a member who leaves is no one's owner any more
	r = httptest.NewRequest("POST", "/_site/gone", strings.NewReader(`{"handle":"nyx"}`))
	r.Header.Set("X-Evil-Key", "k3y")
	ta.h.ServeHTTP(httptest.NewRecorder(), r)
	if w := post("/_site/claims", key, `{"hashes":["`+hash+`"]}`); strings.TrimSpace(w.Body.String()) != "{}" {
		t.Errorf("after leaving = %s", w.Body)
	}
}

func TestUndoNoteStaysOnItsPage(t *testing.T) {
	u := newUndos()
	u.did("ada", "saved your profile", func() error { return nil })
	if s := u.status("ada", "/me/profile"); s == nil || s.Undo == "" {
		t.Fatal("the page you land on shows the note, with undo")
	}
	if u.status("ada", "/me/profile") == nil {
		t.Error("refreshing that page keeps it")
	}
	if u.status("ada", "/members/ada") != nil || u.status("ada", "/me/profile") != nil {
		t.Error("another page clears it for good")
	}
}

func TestKindOf(t *testing.T) {
	heic := append([]byte{0, 0, 0, 24}, []byte("ftypheic")...)
	webp := append([]byte("RIFF\x00\x00\x00\x00WEBPVP8 "), make([]byte, 16)...)
	for raw, want := range map[string]string{string(heic): "HEIC photo", string(webp): "WebP picture", "hello": "file"} {
		if got := kindOf([]byte(raw)); got != want {
			t.Errorf("kindOf = %q, want %q", got, want)
		}
	}
}

func TestProseHoverWords(t *testing.T) {
	h := string(prose("compete and {connect}.\n\nWe're {evil}, really {evil}. {glow}"))
	for _, want := range []string{`class="k-scramble" tabindex="0" data-alt="conquer">connect<`, `id="def-evil-1"`, `id="def-evil-2"`,
		"alias for kind", `<span class="k-accent">glow</span>`} {
		if !strings.Contains(h, want) {
			t.Errorf("prose is missing %s in %s", want, h)
		}
	}
}

func TestImportTexts(t *testing.T) {
	dir := t.TempDir()
	db, err := openStore(filepath.Join(dir, "site.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.setText("welcome", "edited here", "admin"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "content.json")
	os.WriteFile(path, []byte(`{"home":"old {connect} text","home_note":"a note","welcome_subject":"subj","welcome_intro":"hi","welcome_outro":"bye"}`), 0o600)
	if err := importTexts(db, path); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{"home": "old {connect} text", "home_note": "a note", "welcome_subject": "subj", "welcome": "edited here"} {
		if got, _ := db.text(key); got == nil || got.Body != want {
			t.Errorf("%s = %v, want %q", key, got, want)
		}
	}
}

func TestBirthdayPicker(t *testing.T) {
	for _, c := range []struct {
		d, m, y string
		bday    string
		year    int
		problem bool
	}{
		{"", "", "", "", 0, false},
		{"5", "03", "", "03-05", 0, false},
		{"29", "02", "", "02-29", 0, false}, // fine without a year
		{"29", "02", "2023", "", 0, true},   // not in 2023
		{"29", "02", "2004", "02-29", 2004, false},
		{"12", "", "", "", 0, true},       // day without month
		{"", "", "2001", "", 0, true},     // a year alone
		{"12", "05", "1800", "", 0, true}, // not on the list
	} {
		bday, year, problem := birthday(c.d, c.m, c.y, 2026)
		if bday != c.bday || year != c.year || (problem != "") != c.problem {
			t.Errorf("birthday(%q, %q, %q) = %q %d %q", c.d, c.m, c.y, bday, year, problem)
		}
	}
}

func TestPhoneSetup(t *testing.T) {
	ta := newTestApp(t)
	if !strings.Contains(ta.as("nyx", "GET", "/me/notify", nil).Body.String(), "set up my phone") {
		t.Fatal("the page offers to set up the phone")
	}
	ta.as("nyx", "POST", "/me/notify/phone", url.Values{"on": {"1"}})
	p, _ := ta.db.findProfile("nyx")
	if !p.NtfyOn || p.NtfyTopic == "" {
		t.Fatal("setting up turns ntfy on with a topic")
	}
	page := ta.as("nyx", "GET", "/me/notify", nil).Body.String()
	if !strings.Contains(page, p.NtfyTopic) || !strings.Contains(page, "ntfy://ntfy.sh/"+p.NtfyTopic) || !strings.Contains(page, "send a test") {
		t.Error("the steps show the topic, the app link and the test")
	}
	// saving email and topics leaves the phone as it is
	ta.as("nyx", "POST", "/me/notify", url.Values{"email": {"on"}})
	if p, _ := ta.db.findProfile("nyx"); !p.NtfyOn {
		t.Error("the main save turned the phone off")
	}
	ta.as("nyx", "POST", "/me/notify/phone", url.Values{"on": {"0"}})
	if p, _ := ta.db.findProfile("nyx"); p.NtfyOn || p.NtfyTopic == "" {
		t.Error("turning off keeps the topic for next time")
	}
}

func TestEventDates(t *testing.T) {
	day := func(s string) time.Time { d, _ := time.Parse("2006-01-02", s); return d }
	for _, c := range []struct{ from, to, want string }{
		{"2026-11-25", "2026-11-25", "25 Nov 2026"},
		{"2026-12-12", "2026-12-20", "12 Dec – 20 Dec 2026"},
	} {
		if got := (event{Starts: day(c.from), Ends: day(c.to)}).Dates(); got != c.want {
			t.Errorf("Dates(%s, %s) = %q, want %q", c.from, c.to, got, c.want)
		}
	}
}

func TestSocialLink(t *testing.T) {
	for _, c := range []struct{ in, link, site string }{
		{"github.com/nyx", "https://github.com/nyx", "github"},
		{"https://www.linkedin.com/in/nyx/", "https://linkedin.com/in/nyx/", "linkedin"},
		{"nyx.itch.io", "https://nyx.itch.io", "itch"},
		{"https://bsky.app/profile/nyx", "https://bsky.app/profile/nyx", "bsky"},
		{"shop.example.co.uk/nyx", "https://shop.example.co.uk/nyx", "example"},
		{"@nyx", "", ""},
		{"javascript:alert(1)", "", ""},
		{"https://ev il.com", "", ""},
	} {
		link, site, err := socialLink(c.in)
		if link != c.link || site != c.site || (err != nil) != (c.link == "") {
			t.Errorf("socialLink(%q) = %q %q %v", c.in, link, site, err)
		}
	}
}

func TestSocialsOnPortfolio(t *testing.T) {
	ta := newTestApp(t)
	ta.as("nyx", "POST", "/me/profile", url.Values{"s-value-0": {"github.com/nyx"}, "s-value-1": {"https://nyx.itch.io/"}})
	page := ta.as("", "GET", "/members/nyx", nil).Body.String()
	if !strings.Contains(page, `<a href="https://github.com/nyx" rel="me noopener">github</a>`) || !strings.Contains(page, `>itch</a>`) {
		t.Error("links show by their site's name")
	}
	w := ta.as("nyx", "POST", "/me/profile", url.Values{"s-value-0": {"not a link"}})
	if !strings.Contains(w.Body.String(), "A link, like github.com/you.") {
		t.Error("a bad link says so")
	}
	if p, _ := ta.db.findProfile("nyx"); len(p.Socials) != 2 {
		t.Errorf("a bad form saved socials %+v", p.Socials)
	}
}

// A quest can be an online event: its own app at /quests/<name>/, with a key; one without an app
// is just a row on the events page.
func TestQuestWithItsOwnApp(t *testing.T) {
	ta := newTestApp(t)
	w := ta.as("boss", "POST", "/admin/events", url.Values{"name": {"website"}, "kind": {"quest"}, "gives": {"sticker"},
		"rule": {"ship-site"}, "upstream": {"ev-website:8080"}})
	if regexpFind(w.Body.String(), `ev_[a-z0-9]+`) == "" {
		t.Error("a quest with an app got no key")
	}
	ta.as("boss", "POST", "/admin/events", url.Values{"name": {"show-up"}, "kind": {"quest"}, "rule": {"manual"}})
	e, _ := ta.db.event("website")
	if e == nil || !e.Quest() || e.Upstream != "ev-website:8080" || e.Path() != "/quests/website/" {
		t.Fatalf("website = %+v", e)
	}
	if e, _ := ta.db.event("show-up"); e == nil || e.Upstream != "" || e.Path() != "/events#show-up" {
		t.Fatalf("show-up = %+v", e)
	}
	page := ta.as("", "GET", "/events", nil).Body.String()
	if !strings.Contains(page, `<a class="k-row-link k-w12" href="/quests/website/">website</a>`) || strings.Contains(page, `href="/events#show-up"`) {
		t.Error("the events page doesn't link the quest's own page (only)")
	}
	if w := ta.as("", "GET", "/quests", nil); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/events#quests" {
		t.Errorf("/quests = %d %s", w.Code, w.Header().Get("Location"))
	}
	if w := ta.as("boss", "POST", "/admin/events", url.Values{"name": {"bad"}, "kind": {"quest"}, "rule": {"manual"}, "upstream": {"no port"}}); !strings.Contains(w.Body.String(), "host:port") {
		t.Error("a bad container was taken")
	}
}

// A shipped site from the quest's own app finishes the quest (joining it if need be), once, and
// the portfolio shows it as one row.
func TestEntryFinishesQuest(t *testing.T) {
	ta := newTestApp(t)
	ta.as("boss", "POST", "/admin/events", url.Values{"name": {"website"}, "kind": {"quest"}, "gives": {"sticker"},
		"rule": {"ship-site"}, "upstream": {"ev-website:8080"}})
	ta.db.setEntries("website", []entry{{Handle: "nyx", Title: "nyx.dev", URL: "/quests/website/s/nyx", Note: "shipped Dec 2026"}})
	events, _ := ta.db.events()
	ta.finishFromEntries(events)
	ta.finishFromEntries(events)
	if k, _ := ta.db.stickers("handle = ?", "nyx"); len(k) != 1 {
		t.Fatalf("stickers = %d, want 1", len(k))
	}
	page := ta.as("", "GET", "/members/nyx", nil).Body.String()
	if !strings.Contains(page, "nyx.dev") || strings.Contains(page, ">quest<") {
		t.Error("the portfolio should show the site, not a second quest row")
	}
}

// auth asks site for the login note; a text that was reset comes back as its default, so auth
// doesn't keep the old one.
func TestTextForAuthFallsBackToDefault(t *testing.T) {
	ta := newTestApp(t)
	get := func(key string) (int, string) {
		r := httptest.NewRequest("GET", "/_site/text/"+key, nil)
		r.Header.Set("X-Evil-Key", "k3y")
		w := httptest.NewRecorder()
		ta.h.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	ta.db.setText("login", "an old note", "test")
	if c, b := get("login"); c != 200 || b != "an old note" {
		t.Errorf("saved = %d %q", c, b)
	}
	ta.db.setText("login", "", "test")
	if c, b := get("login"); c != 200 || b != textDefFor("login").Default {
		t.Errorf("reset = %d %q", c, b)
	}
	if c, _ := get("no-such-text"); c != 404 {
		t.Errorf("unknown = %d", c)
	}
}

// The tools page shows every tool as a card, and the top bar links to it.
func TestToolsPage(t *testing.T) {
	ta := newTestApp(t)
	page := ta.as("", "GET", "/tools", nil).Body.String()
	for _, want := range []string{`<a href="/tools/kit/">kit</a>`, `src="/static/tools/kit.png"`, `href="/tools"`} {
		if !strings.Contains(page, want) {
			t.Errorf("tools page lacks %s", want)
		}
	}
	if w := ta.as("", "GET", "/static/tools/kit.png", nil); w.Code != 200 {
		t.Errorf("kit picture = %d", w.Code)
	}
}
