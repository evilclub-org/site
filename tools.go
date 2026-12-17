package main

import (
	"net/http"

	"github.com/evilclub-org/kit/ui"
)

// A tool is something the club made and runs for everyone, like the kit's docs. Each one is its
// own container under /tools/<name>/ (see infra), so adding one is a code change anyway.
type tool struct {
	Name, Href, Blurb, Picture, Source string
}

var tools = []tool{
	{Name: "kit", Href: "/tools/kit/", Picture: "/static/tools/kit.png", Source: "https://github.com/evilclub-org/kit",
		Blurb: "Every piece of the evil club look, with the code that draws it. Every club app is built with it."},
	{Name: "evil timer", Href: "/tools/timer/", Picture: "/static/tools/timer.png", Source: "https://github.com/evilclub-org/timer",
		Blurb: "A countdown for talks and hackathons, for the projector. It lies, taunts and sets the room on fire as time runs out."},
}

func (a *app) toolsPage(w http.ResponseWriter, r *http.Request) {
	a.render(w, r, "tools", ui.Page{Title: "tools", Path: "~/tools", Here: "tools", Data: tools})
}
