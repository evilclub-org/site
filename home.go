package main

import (
	"html"
	"html/template"
	"net/http"
	"regexp"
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
	{"become", "hello intro", "above the three questions after someone picks a handle; @you is their handle", "Nice to meet you, @you. Three quick questions, all optional: they help us plan what the club does."},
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
	p := ui.Page{Refresh: true, Data: d}
	p.Fx.Text = true // the text types itself out, and connect scrambles, as on the old site
	a.render(w, r, "home", p)
}

// ---- hello: three optional questions, right after someone picks a handle

type helloData struct {
	Intro            template.HTML
	Evil             ui.Field
	Aspire, Comments ui.Field
	Sticker, Next    string
	Errors           bool
}

var evilLevels = []string{
	"i return shopping carts",
	"i hold doors open",
	"i fix typos in other people's READMEs",
	"i plant trees at 3am",
	"i open source everything",
}

// localPath keeps a ?next= on this site, or gives def.
func localPath(next, def string) string {
	if next == "" || next[0] != '/' || strings.HasPrefix(next, "//") || strings.ContainsAny(next, "\\\r\n") {
		return def
	}
	return next
}

func (a *app) helloPage(w http.ResponseWriter, r *http.Request, me evil.User) {
	p, err := a.db.profile(me.Handle)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	ans := p.Answers
	if ans == nil {
		ans = &answers{Evilness: 3}
	}
	a.helloForm(w, r, me, ans, map[string]string{})
}

func (a *app) helloForm(w http.ResponseWriter, r *http.Request, me evil.User, ans *answers, errs map[string]string) {
	d := helloData{
		Intro:   prose(a.textOr("become", me.Handle)),
		Errors:  len(errs) > 0,
		Sticker: ans.Sticker,
		Next:    localPath(r.FormValue("next"), "/events"),
		Evil: ui.Field{Name: "evilness", Label: "how evil are you?", Type: "range", Min: 1, Max: len(evilLevels),
			Value: strconv.Itoa(max(1, min(ans.Evilness, len(evilLevels)))), Labels: evilLevels},
		Aspire:   ui.Field{Name: "aspire", Label: "what do you want to make?", Type: "textarea", Rows: 3, Value: ans.Aspire, Err: errs["aspire"]},
		Comments: ui.Field{Name: "comments", Label: "anything for us?", Type: "textarea", Rows: 3, Value: ans.Comments, Hint: "ideas, wishes, complaints", Err: errs["comments"]},
	}
	a.render(w, r, "hello", ui.Page{Title: "hello", Path: "~/hello", Width: "narrow", Data: d})
}

func (a *app) helloSave(w http.ResponseWriter, r *http.Request, me evil.User) {
	next := localPath(r.FormValue("next"), "/events")
	if ui.Bot(r) {
		a.back(w, r, next)
		return
	}
	p, err := a.db.profile(me.Handle)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	first := p.Answers == nil
	ans := &answers{}
	if p.Answers != nil {
		*ans = *p.Answers // name and meeting days from an old sign-up stay
	}
	ans.Aspire = strings.TrimSpace(r.FormValue("aspire"))
	ans.Comments = strings.TrimSpace(r.FormValue("comments"))
	if st := r.FormValue("sticker"); regexp.MustCompile(`^\d{4}$`).MatchString(st) {
		ans.Sticker = st
	}
	ans.Evilness, _ = strconv.Atoi(r.FormValue("evilness"))
	ans.Evilness = max(1, min(ans.Evilness, len(evilLevels)))
	errs := map[string]string{}
	if len(ans.Aspire) > 1000 {
		errs["aspire"] = "1000 characters at most."
	}
	if len(ans.Comments) > 1000 {
		errs["comments"] = "1000 characters at most."
	}
	if len(errs) > 0 {
		a.helloForm(w, r, me, ans, errs)
		return
	}
	if err := a.db.saveAnswers(me.Handle, ans); err != nil {
		a.fail(w, r, err)
		return
	}
	if first {
		a.logAs(me, "answered the hello questions")
	}
	a.undo.did(me.Handle, "saved your answers, thanks", nil)
	a.back(w, r, next)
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
