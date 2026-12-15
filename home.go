package main

import (
	"html"
	"html/template"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/evilclub-org/kit/evil"
	"github.com/evilclub-org/kit/ui"
)

// Site text is what admins can rewrite without a deploy. The format is small on purpose:
// blank lines split paragraphs, {word} glows, [text](link) links, and @you is the reader.
// Two words are special, as on the old site: {connect} scrambles into "conquer" on hover, and
// {evil} opens its definition.
type textDef struct {
	Key, Name, Help, Default string
}

var textList = []textDef{
	{"home", "homepage", "the homepage, under the logo",
		"Evil club is for people who love to create, compete and {connect}.\n\n" +
			"We're {evil}: we help elderly people cross roads, plant trees, open-source our code, and are generally kind.\n\n" +
			"Work on your own project, at your own pace. Then ship it: put it somewhere real people can use it.\n\n" +
			"Every so often we run a themed event. The next one is below."},
	{"home_note", "homepage note", "a dim line under the homepage text, for news; empty hides it", ""},
	{"contact", "contact line", "the line at the bottom of the homepage", "[axolotl@evilclub.org](mailto:axolotl@evilclub.org)"},
	{"become", "become-evil intro", "above the questions", "A few questions, so we can plan meetings around you. You can change your answers later."},
	{"become_done", "become-evil thanks", "after someone answers", "You're evil now. We'll email you the time and place of the first meeting."},
	{"login", "login note", "the line under the login form", "New here? Same form: your account is made the first time you log in."},
	{"welcome_subject", "welcome email subject", "", "you're evil now, @you"},
	{"welcome", "welcome email", "sent after someone picks a handle; {first} is their first name if we know it",
		"hi {first},\n\nwelcome to evil club. you're officially evil (the kind kind).\n\n" +
			"if you haven't yet, tell us which days suit you, so we can plan the first meeting.\n\nquestions? just reply to this email."},
}

func textDefFor(key string) *textDef {
	for i := range textList {
		if textList[i].Key == key {
			return &textList[i]
		}
	}
	return nil
}

// textOr is the saved text, or the default, with @you filled in.
func (a *app) textOr(key, handle string) string {
	body := ""
	if t, _ := a.db.text(key); t != nil {
		body = t.Body
	} else if d := textDefFor(key); d != nil {
		body = d.Default
	}
	if handle == "" {
		handle = "you"
	}
	return strings.ReplaceAll(body, "@you", "@"+handle)
}

var (
	linkRE = regexp.MustCompile(`\[([^\]]+)\]\(([^)\s]+)\)`)
	glowRE = regexp.MustCompile(`\{([^{}]+)\}`)
)

// prose renders site text as HTML: escape first, then the few marks it knows.
func prose(s string) template.HTML {
	var b strings.Builder
	defs := 0
	for _, para := range strings.Split(strings.ReplaceAll(s, "\r", ""), "\n\n") {
		if para = strings.TrimSpace(para); para == "" {
			continue
		}
		p := html.EscapeString(para)
		p = linkRE.ReplaceAllStringFunc(p, func(m string) string {
			sub := linkRE.FindStringSubmatch(m)
			href := html.UnescapeString(sub[2])
			if !strings.HasPrefix(href, "/") && !strings.HasPrefix(href, "https://") && !strings.HasPrefix(href, "mailto:") {
				return m
			}
			return `<a href="` + html.EscapeString(href) + `">` + sub[1] + `</a>`
		})
		p = strings.ReplaceAll(p, "{connect}", `<span class="k-scramble" tabindex="0" data-alt="conquer">connect</span>`)
		for strings.Contains(p, "{evil}") {
			defs++
			id := "def-evil-" + strconv.Itoa(defs)
			p = strings.Replace(p, "{evil}", `<span class="k-def"><button type="button" class="k-def-term" aria-describedby="`+id+
				`">evil</button><span class="k-def-card" role="tooltip" id="`+id+`"><b>evil</b> <i>adj.</i> alias for kind.</span></span>`, 1)
		}
		p = glowRE.ReplaceAllString(p, `<span class="k-accent">$1</span>`)
		b.WriteString("<p>" + strings.ReplaceAll(p, "\n", "<br>") + "</p>\n")
	}
	return template.HTML(b.String())
}

// ---- homepage

type homeData struct {
	Intro, Note, Contact template.HTML
	Next                 *event
	Answered             bool
}

func (a *app) home(w http.ResponseWriter, r *http.Request) {
	me := evil.UserFrom(r)
	d := homeData{Intro: prose(a.textOr("home", me.Handle)), Note: prose(a.textOr("home_note", me.Handle)), Contact: prose(a.textOr("contact", me.Handle))}
	events, err := a.db.events()
	if err != nil {
		a.fail(w, r, err)
		return
	}
	now := a.now()
	for i, e := range events { // the open one, else the next to start
		if e.Quest() {
			continue
		}
		if s := e.State(now); s == "open" || (s == "soon" && (d.Next == nil || d.Next.State(now) != "open")) {
			d.Next = &events[i]
			if s == "open" {
				break
			}
		}
	}
	if me.LoggedIn() {
		if p, _ := a.db.findProfile(me.Handle); p != nil && p.Answers != nil {
			d.Answered = true
		}
	}
	p := ui.Page{Refresh: true, Data: d}
	p.Fx.Text = true // the text types itself out, and connect scrambles, as on the old site
	a.render(w, r, "home", p)
}

// ---- become-evil: the questions, once you have an account

type becomeData struct {
	Intro, Thanks    template.HTML
	First, Last      ui.Field
	Days, Evil       ui.Field
	Aspire, Comments ui.Field
	Sticker          string
	Done             bool
	Errors           bool
}

var evilLevels = []string{
	"i return shopping carts",
	"i hold doors open",
	"i fix typos in other people's READMEs",
	"i plant trees at 3am",
	"i open source everything",
}

func (a *app) becomePage(w http.ResponseWriter, r *http.Request, me evil.User) {
	p, err := a.db.profile(me.Handle)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	ans := p.Answers
	if ans == nil {
		first, last, _ := strings.Cut(p.Name, " ")
		ans = &answers{First: first, Last: last, Evilness: 3}
	}
	a.becomeForm(w, r, me, ans, map[string]string{}, r.URL.Query().Has("done"))
}

func (a *app) becomeForm(w http.ResponseWriter, r *http.Request, me evil.User, ans *answers, errs map[string]string, done bool) {
	days := parseDays(a.set.get("MEETING_DAYS"))
	order := ans.Days
	for _, d := range days { // days added since they answered go last
		if !slices.Contains(order, d.Key) {
			order = append(order, d.Key)
		}
	}
	var opts []ui.Option
	for _, k := range order {
		for _, d := range days {
			if d.Key == k {
				opts = append(opts, ui.Option{Value: d.Key, Text: d.Label})
			}
		}
	}
	d := becomeData{
		Intro:   prose(a.textOr("become", me.Handle)),
		Thanks:  prose(a.textOr("become_done", me.Handle)),
		Done:    done,
		Errors:  len(errs) > 0,
		Sticker: ans.Sticker,
		First:   ui.Field{Name: "first", Label: "first name", Value: ans.First, Autocomplete: "given-name", Required: true, Err: errs["first"]},
		Last:    ui.Field{Name: "last", Label: "last name", Value: ans.Last, Autocomplete: "family-name", Err: errs["last"], Hint: "optional"},
		Days:    ui.Field{Name: "day", Label: "which days suit you, best first?", Type: "rank", Options: opts},
		Evil: ui.Field{Name: "evilness", Label: "how evil are you?", Type: "range", Min: 1, Max: len(evilLevels),
			Value: strconv.Itoa(max(1, min(ans.Evilness, len(evilLevels)))), Labels: evilLevels},
		Aspire:   ui.Field{Name: "aspire", Label: "what do you want to make?", Type: "textarea", Rows: 3, Value: ans.Aspire, Hint: "optional", Err: errs["aspire"]},
		Comments: ui.Field{Name: "comments", Label: "anything for us?", Type: "textarea", Rows: 3, Value: ans.Comments, Hint: "optional: ideas, wishes, complaints", Err: errs["comments"]},
	}
	a.render(w, r, "become", ui.Page{Title: "become evil", Path: "~/become-evil", Width: "narrow", Side: meSide, Current: "become-evil", Data: d})
}

func (a *app) becomeSave(w http.ResponseWriter, r *http.Request, me evil.User) {
	if ui.Bot(r) {
		a.back(w, r, "/become-evil?done")
		return
	}
	ans := &answers{
		First:    clip(r.FormValue("first"), 50),
		Last:     clip(r.FormValue("last"), 50),
		Aspire:   strings.TrimSpace(r.FormValue("aspire")),
		Comments: strings.TrimSpace(r.FormValue("comments")),
		Sticker:  r.FormValue("sticker"),
	}
	if !regexp.MustCompile(`^\d{4}$`).MatchString(ans.Sticker) {
		ans.Sticker = ""
	}
	ans.Evilness, _ = strconv.Atoi(r.FormValue("evilness"))
	ans.Evilness = max(1, min(ans.Evilness, len(evilLevels)))
	known := map[string]bool{}
	for _, d := range parseDays(a.set.get("MEETING_DAYS")) {
		known[d.Key] = true
	}
	for _, k := range r.Form["day"] {
		if known[k] && !slices.Contains(ans.Days, k) {
			ans.Days = append(ans.Days, k)
		}
	}
	if ui.Moved(r, "day") { // the ↑/↓ buttons without JavaScript: move, and show the form again
		ans.Days = ui.Move(ans.Days, r.FormValue("day-move"))
		a.becomeForm(w, r, me, ans, map[string]string{}, false)
		return
	}
	errs := map[string]string{}
	if ans.First == "" {
		errs["first"] = "What should we call you?"
	}
	if len(ans.Aspire) > 1000 {
		errs["aspire"] = "1000 characters at most."
	}
	if len(ans.Comments) > 1000 {
		errs["comments"] = "1000 characters at most."
	}
	if len(errs) > 0 {
		a.becomeForm(w, r, me, ans, errs, false)
		return
	}
	p, err := a.db.profile(me.Handle)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	first := p.Answers == nil
	if err := a.db.saveAnswers(me.Handle, ans); err != nil {
		a.fail(w, r, err)
		return
	}
	if p.Name == "" {
		p.Name = strings.TrimSpace(ans.First + " " + ans.Last)
		a.db.saveProfile(p)
	}
	if first {
		a.logAs(me, "answered become-evil")
	}
	a.back(w, r, "/become-evil?done")
}

// ---- admin: site text

type textData struct {
	Tabs    []ui.Link
	Def     *textDef
	Body    ui.Field
	Saved   *text
	Preview template.HTML
}

func (a *app) adminText(w http.ResponseWriter, r *http.Request, me evil.User) {
	def := textDefFor(r.URL.Query().Get("k"))
	if def == nil {
		def = &textList[0]
	}
	saved, err := a.db.text(def.Key)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	d := textData{Def: def, Saved: saved}
	for _, t := range textList {
		d.Tabs = append(d.Tabs, ui.Link{Text: t.Name, Href: "/admin/text?k=" + t.Key})
	}
	body := def.Default
	if saved != nil {
		body = saved.Body
	}
	d.Body = ui.Field{Name: "body", Label: def.Name, Type: "textarea", Rows: 12, Value: body,
		Hint: strings.TrimPrefix(def.Help+" · ", " · ") + "blank lines split paragraphs, {word} glows, [text](link) links, @you is the reader"}
	d.Preview = prose(strings.ReplaceAll(body, "@you", "@"+me.Handle))
	a.render(w, r, "admin_text", ui.Page{Title: "site text · admin", Path: "~/admin/text", Side: a.adminSide(), Current: "site text", Width: "wide", Data: d})
}

func (a *app) saveText(w http.ResponseWriter, r *http.Request, me evil.User) {
	def := textDefFor(r.FormValue("k"))
	if def == nil {
		a.notFound(w, r)
		return
	}
	body := strings.TrimSpace(strings.ReplaceAll(r.FormValue("body"), "\r", ""))
	if body == def.Default {
		body = "" // back to the default: store nothing, so a better default later still applies
	}
	old, _ := a.db.text(def.Key)
	if err := a.db.setText(def.Key, body, me.Handle); err != nil {
		a.fail(w, r, err)
		return
	}
	a.logAs(me, "changed the %s", def.Name)
	a.undo.did(me.Handle, "saved the "+def.Name, func() error {
		if old == nil {
			return a.db.setText(def.Key, "", me.Handle)
		}
		return a.db.setText(def.Key, old.Body, old.By)
	})
	a.back(w, r, "/admin/text?k="+def.Key)
}
