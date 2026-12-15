# evil club site

The evilclub.org homepage and everything around it that isn't logging in:

- **For everyone:** the homepage, the event and quest list, member portfolios (`/members/<handle>`), the evil ring (members' own sites, linked in a loop), an Atom feed of members' posts.
- **For members:** their profile (picture, links, a birthday, who sees each field), become-evil (the old sign-up questions), joining events and quests, and how they get notified: email, ntfy, or both, topic by topic.
- **For admins:** an overview, sign-up answers, events and quests, stickers to hand out, awards and placings, sending a message to everyone or a group, the site's own text, live settings, and one activity log across auth and site.

Logins are [auth](https://github.com/evilclub-org/auth)'s. Like every app here, site learns who's visiting from the `X-Evil-Handle` and `X-Evil-Role` headers Caddy adds (missing = a stranger), and it never sees an email address.

## Quick start

```bash
DEMO=1 go run .    # http://localhost:8080, empty: no made-up data
```

In demo mode there's no auth: `/login` lets you be any handle, as a member or an admin, and that handle then counts as a member. Nothing is emailed, and ntfy messages are only logged. Nothing is made up: events, profiles and awards are whatever you add. On the server it runs from `infra/docker-compose.yml`, behind Caddy.

## Pages

| path | who | what |
|---|---|---|
| `/` | everyone | the homepage; its text is edited in admin → site text |
| `/events` | everyone | events (open, soon, ended) and quests; members join from here |
| `/members`, `/members/<handle>` | everyone | the directory and portfolios. Fields a member hid don't leave the server |
| `/ring`, `/ring/<handle>/next` | everyone | the evil ring; members put the prev/next links on their sites |
| `/feed.xml` | everyone | members' posts, from the feeds they connected (an admin approves each feed once) |
| `/become-evil` | members | the sign-up questions; answers from the old site are already filled in |
| `/me/profile`, `/me/notify` | members | your profile; how and about what you're notified. `/me` itself is auth's |
| `/admin/…` | admins | overview, sign-ups, events, quests, awards, notify, site text, settings, activity. Members (and bans) are auth's |

Undo for the last thing you did sits in the status bar for 10 minutes. Destructive buttons take two clicks.

## Settings

Every setting can be changed in admin → settings without a restart. A value comes from the first of: changed there (`data/settings.json`), `.env`, the default. The page shows where each one comes from and has a reset button; all changes are checked together, so one bad value saves nothing.

| setting | default | what |
|---|---|---|
| `NTFY_SERVER` | `https://ntfy.sh` | where phone notifications go |
| `NTFY_TOPIC` | | admin alerts: low stickers, an event down, new feeds to approve. Secret: never shown again once saved |
| `CHECK_EVERY` | `1h` | how often feeds, quests and event entries are checked (at least 10m) |
| `HEALTH_EVERY` | `5m` | how often events are pinged (at least 1m) |
| `STICKERS_IN_BOX` | `0` | stickers left; each hand-out takes one. Until someone sets it, the box counts as "not counted yet", not empty |
| `STICKERS_WARN` | `10` | below this, admins get a nudge to order more |
| `WELCOME_EMAIL` | `on` | send the welcome email when someone joins |
| `MEETING_DAYS` | `wed-18=Wednesday 6 PM, …` | the days become-evil asks people to rank |

Only in `.env` (they're needed before the settings page exists):

| setting | default | what |
|---|---|---|
| `INTERNAL_KEY` | (required, except in demo) | shared with auth; see below |
| `SITE_URL` | `https://evilclub.org` | origin for links in emails and the feed |
| `AUTH_URL` | `http://auth:8080` | where auth listens |
| `DATA_DIR` | `data` (`/data` in Docker) | `site.db`, `settings.json`, pictures |
| `PORT` | `8080` | |
| `DEMO` | | `1` = no auth and no email, for trying it locally. Never on the server |

## Talking to auth

Over the internal network only; Caddy answers 404 for `/_site/*` and `/_auth/*` from outside. Every call carries `X-Evil-Key: INTERNAL_KEY`.

- Site asks auth for the member list (handles and roles, never emails), auth's activity, and to email a list of handles. Auth looks up the addresses and sends.
- Auth tells site when someone joins (`/_site/joined`, with a SHA-256 of their email so old sign-up answers and old event entries can follow them), logs in (`/_site/login`), or is deleted (`/_site/gone`: their profile, picture, answers, joins, entries, awards and posts go too).
- Auth shows site's login note (`/_site/text/login`).

## Events

An event is its own container. Site pings it every `HEALTH_EVERY` and asks it for entries every `CHECK_EVERY`:

```
GET http://<container>:8080/_event/entries
→ [{"handle": "nyx", "title": "minimax bot", "note": "1840 elo", "url": "/events/chess/bots/nyx"}]
```

Titles are cut to 80 characters, notes to 40, and only `/…` or `https://` links are kept. An event that doesn't answer keeps what it said last.

When an event ends it reports placings with the key admin → events showed once when it was added (only a hash is stored; "new key" retires the old one):

```
POST http://site:8080/_site/report   (the internal network only; Caddy answers 404 from outside)
X-Event-Key: ev_…
{"placings": [{"handle": "nyx", "title": "1st place", "note": "chess bots"}]}
```

Placings wait in admin → awards until an admin confirms them. An event may send the same list again; repeats are ignored.

An event with entries from before the club had accounts (input) keeps a hash of each maker's email, the same one auth sends site when someone joins. It asks who those are now:

```
POST http://site:8080/_site/claims   X-Event-Key: ev_…
{"hashes": ["<sha256 of the email>", …]}  →  {"<hash>": "nyx"}
```

Site answers only for hashes the event sends, so an event never learns about anyone it didn't already have.

## Notifications

Each member picks email, ntfy (a random topic site makes for them), or both, and mutes topics they don't want: events, quests, club news, logins. Admin messages go out 10 seconds after "send", so undo can still stop them. ntfy headers are kept ASCII.

## Safety

- Addresses members give (feeds, websites) are fetched with a client that refuses private, loopback and link-local addresses, so a member can't point site at another container.
- Uploaded pictures are checked by their header first, then cropped square and scaled down to 512 px, and saved as PNG. SVG is never accepted from members.
- Cross-site form posts are refused; every page has a strict CSP; `/me` and `/admin` pages aren't cached.
- CSV exports escape cells that a spreadsheet would run as a formula.

## Data and backups

Everything is in `DATA_DIR`: `site.db` (SQLite) and `settings.json`. Back up the folder; `sqlite3 site.db ".backup copy.db"` is safe while it runs. Activity older than 6 months is cleared once a day.

Old sign-ups (`submissions.jsonl` from the old site) are imported once:

```bash
docker compose run --rm site import /data/submissions.jsonl
```

They wait under their email's hash and move to a member the moment that person joins.

## Files

```
main.go       settings from .env, routes, who's visiting, guards, upkeep timers
store.go      the SQLite schema and every query
settings.go   live settings: app → .env → default
authapi.go    asking auth; what auth tells site; event reports
home.go       homepage, become-evil, the site text
events.go     events and quests, joining, stickers, health and entries
members.go    the directory, portfolios, the ring, the profile form, pictures
feeds.go      fetching outside addresses safely; RSS and Atom
notify.go     email and ntfy, the send queue, members' choices, admin notify
admin.go      overview, sign-ups, awards, settings, activity
undo.go       the status bar's undo
extra.go      feed.xml, robots, sitemap, demo mode, the old sign-up import
templates/    pages, on the kit's layout
static/       site.css
```
