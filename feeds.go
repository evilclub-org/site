package main

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"syscall"
	"time"
)

// Members give us addresses (their site, their feed) and site fetches them. Those requests go
// through outside, which only dials public internet addresses: a feed URL can't reach auth, an
// event or anything else on the club's network.
var outside = &http.Client{
	Timeout: 15 * time.Second,
	Transport: &http.Transport{
		Proxy: nil,
		DialContext: (&net.Dialer{Timeout: 5 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(address)
			if err != nil || !public(ap.Addr()) {
				return errors.New("not a public address")
			}
			return nil
		}}).DialContext,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
		MaxIdleConns:          10,
	},
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("too many redirects")
		}
		return nil
	},
}

func public(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.IsGlobalUnicast() && !ip.IsPrivate() && !ip.IsLoopback() && !ip.IsLinkLocalUnicast() &&
		!netip.MustParsePrefix("100.64.0.0/10").Contains(ip) && !netip.MustParsePrefix("fc00::/7").Contains(ip)
}

// fetchOutside gets a member-given URL, at most limit bytes.
func fetchOutside(ctx context.Context, raw string, limit int64) ([]byte, *url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, nil, errors.New("not a web address")
	}
	req, err := http.NewRequestWithContext(ctx, "GET", u.String(), nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("User-Agent", "evilclub.org (feeds and the evil ring)")
	res, err := outside.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("it answered %s", res.Status)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, limit))
	return b, res.Request.URL, err
}

// ---- RSS and Atom, the parts we need

type feedDoc struct {
	Channel struct {
		Items []struct {
			Title string `xml:"title"`
			Link  string `xml:"link"`
			Date  string `xml:"pubDate"`
		} `xml:"item"`
	} `xml:"channel"`
	Entries []struct {
		Title string `xml:"title"`
		Links []struct {
			Href string `xml:"href,attr"`
			Rel  string `xml:"rel,attr"`
		} `xml:"link"`
		Published string `xml:"published"`
		Updated   string `xml:"updated"`
	} `xml:"entry"`
}

var dateForms = []string{time.RFC1123Z, time.RFC1123, time.RFC3339, "Mon, 2 Jan 2006 15:04:05 -0700", "Mon, 2 Jan 2006 15:04:05 MST", "2006-01-02T15:04:05Z07:00", "2006-01-02"}

func parseDate(s string) time.Time {
	s = strings.TrimSpace(s)
	for _, f := range dateForms {
		if t, err := time.Parse(f, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

// parseFeed reads RSS 2.0 or Atom. Posts without a date or a web link are left out.
func parseFeed(b []byte, base *url.URL) ([]post, error) {
	var doc feedDoc
	d := xml.NewDecoder(strings.NewReader(string(b)))
	d.Strict = false
	d.CharsetReader = func(_ string, r io.Reader) (io.Reader, error) { return r, nil }
	if err := d.Decode(&doc); err != nil {
		return nil, errors.New("that isn't an RSS or Atom feed")
	}
	var out []post
	add := func(title, link string, at time.Time) {
		u, err := base.Parse(strings.TrimSpace(link))
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || at.IsZero() {
			return
		}
		if title = clip(title, 120); title == "" {
			title = u.Path
		}
		out = append(out, post{URL: u.String(), Title: title, At: at})
	}
	for _, it := range doc.Channel.Items {
		add(it.Title, it.Link, parseDate(it.Date))
	}
	for _, e := range doc.Entries {
		link := ""
		for _, l := range e.Links {
			if l.Rel == "" || l.Rel == "alternate" {
				link = l.Href
				break
			}
		}
		at := parseDate(e.Published)
		if at.IsZero() {
			at = parseDate(e.Updated)
		}
		add(e.Title, link, at)
	}
	if len(out) == 0 && len(doc.Channel.Items)+len(doc.Entries) == 0 {
		return nil, errors.New("that feed has no posts, or isn't a feed")
	}
	slices.SortFunc(out, func(x, y post) int { return y.At.Compare(x.At) })
	if len(out) > 30 {
		out = out[:30]
	}
	return out, nil
}

func (a *app) fetchFeed(p *profile) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	b, final, err := fetchOutside(ctx, p.Feed, 2<<20)
	if err != nil {
		return err
	}
	posts, err := parseFeed(b, final)
	if err != nil {
		return err
	}
	now := a.now()
	keep := posts[:0]
	for _, x := range posts {
		if x.At.After(now.Add(24 * time.Hour)) { // dated in the future: clamp, don't let it sit on top forever
			x.At = now
		}
		keep = append(keep, x)
	}
	return a.db.addPosts(p.Handle, keep)
}

func (a *app) fetchFeeds() {
	profiles, err := a.db.profiles()
	if err != nil {
		return
	}
	for _, p := range profiles {
		if p.Feed == "" {
			continue
		}
		msg := ""
		if err := a.fetchFeed(p); err != nil {
			msg = err.Error()
		}
		if msg != p.FeedErr {
			a.db.feedError(p.Handle, msg)
		}
	}
}

// ---- quests

func (a *app) checkQuest(e event, handle string) {
	p, err := a.db.findProfile(handle)
	if err != nil || p == nil {
		return
	}
	done := false
	switch e.Rule {
	case "ship-site":
		done = p.Website != "" && a.linksBack(p.Website)
	case "first-post":
		posts, _ := a.db.posts(handle, 30)
		joins, _ := a.db.joinsOf(handle)
		since := p.Joined
		for _, j := range joins {
			if j.Event == e.Name && j.At.Before(since) {
				since = j.At
			}
		}
		for _, x := range posts {
			if x.At.After(since) {
				done = true
				break
			}
		}
	}
	if done {
		if _, err := a.complete(e, handle); err != nil {
			log.Printf("quest %s for @%s: %v", e.Name, handle, err)
		}
	}
}

// linksBack: the site answers over https and mentions evilclub.org somewhere in its page.
func (a *app) linksBack(site string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	b, final, err := fetchOutside(ctx, "https://"+strings.TrimPrefix(site, "https://"), 2<<20)
	if err != nil || final.Scheme != "https" {
		return false
	}
	host := strings.TrimPrefix(strings.TrimPrefix(a.site, "https://"), "http://")
	return strings.Contains(string(b), "evilclub.org") || strings.Contains(string(b), host)
}
