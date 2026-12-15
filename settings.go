package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Settings change live from the admin page. Each value comes from the first of: set in the app
// (data/settings.json), the environment (.env), the default. Secrets are never sent to a page.
type setting struct {
	Key, Help, Default string
	Secret             bool
	Check              func(string) error
}

var settingList = []setting{
	{Key: "NTFY_SERVER", Help: "where phone notifications go", Default: "https://ntfy.sh", Check: checkURL},
	{Key: "NTFY_TOPIC", Help: "admin alerts: low stickers, events down, new feeds", Secret: true, Check: checkTopic},
	{Key: "CHECK_EVERY", Help: "how often feeds, quests and event entries are checked", Default: "1h", Check: checkEvery(10 * time.Minute)},
	{Key: "HEALTH_EVERY", Help: "how often events are pinged", Default: "5m", Check: checkEvery(time.Minute)},
	{Key: "STICKERS_IN_BOX", Help: "stickers left to hand out; each hand-out takes one", Default: "0", Check: checkCount},
	{Key: "STICKERS_WARN", Help: "below this, admins get a nudge to order more", Default: "10", Check: checkCount},
	{Key: "WELCOME_EMAIL", Help: "send the welcome email when someone joins: on or off", Default: "on", Check: checkOnOff},
	{Key: "MEETING_DAYS", Help: "labels for the meeting days old sign-ups ranked, as key=label, comma-separated",
		Default: "wed-18=Wednesday 6 PM, thu-13=Thursday 1 PM, fri-18=Friday 6 PM", Check: checkDays},
}

type settings struct {
	mu   sync.Mutex
	path string
	app  map[string]string
}

func loadSettings(path string) (*settings, error) {
	s := &settings{path: path, app: map[string]string{}}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &s.app); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return s, nil
}

func settingDef(key string) *setting {
	for i := range settingList {
		if settingList[i].Key == key {
			return &settingList[i]
		}
	}
	return nil
}

// get returns the value and where it came from: "app", ".env" or "default".
func (s *settings) source(key string) (string, string) {
	s.mu.Lock()
	v, ok := s.app[key]
	s.mu.Unlock()
	if ok {
		return v, "app"
	}
	if v := os.Getenv(key); v != "" {
		return v, ".env"
	}
	if d := settingDef(key); d != nil {
		return d.Default, "default"
	}
	return "", "default"
}

func (s *settings) get(key string) string { v, _ := s.source(key); return v }

func (s *settings) int(key string) int { n, _ := strconv.Atoi(s.get(key)); return n }

func (s *settings) duration(key string) time.Duration {
	d, err := time.ParseDuration(s.get(key))
	if err != nil || d <= 0 {
		d, _ = time.ParseDuration(settingDef(key).Default)
	}
	return d
}

// update checks every change first and saves all or none. An empty secret means "keep it".
func (s *settings) update(changes map[string]string) (map[string]string, error) {
	problems := map[string]string{}
	clean := map[string]string{}
	for k, v := range changes {
		d := settingDef(k)
		if d == nil {
			continue
		}
		v = strings.TrimSpace(v)
		if d.Secret && v == "" {
			continue
		}
		if cur, _ := s.source(k); cur == v {
			continue
		}
		if d.Check != nil {
			if err := d.Check(v); err != nil {
				problems[k] = err.Error()
				continue
			}
		}
		clean[k] = v
	}
	if len(problems) > 0 {
		return problems, errors.New("nothing saved")
	}
	if len(clean) == 0 {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := map[string]string{}
	for k, v := range s.app {
		next[k] = v
	}
	for k, v := range clean {
		next[k] = v
	}
	if err := s.write(next); err != nil {
		return nil, err
	}
	s.app = next
	changed := map[string]string{}
	for k := range clean {
		changed[k] = ""
	}
	return changed, nil
}

// reset forgets the app's value, so .env or the default applies again. It returns the old value.
func (s *settings) reset(key string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	old, ok := s.app[key]
	if !ok {
		return "", false, nil
	}
	next := map[string]string{}
	for k, v := range s.app {
		if k != key {
			next[k] = v
		}
	}
	if err := s.write(next); err != nil {
		return "", false, err
	}
	s.app = next
	return old, true, nil
}

// restore puts a value back as it was (undo of reset).
func (s *settings) restore(key, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := map[string]string{key: value}
	for k, v := range s.app {
		if k != key {
			next[k] = v
		}
	}
	if err := s.write(next); err != nil {
		return err
	}
	s.app = next
	return nil
}

func (s *settings) write(m map[string]string) error {
	b, _ := json.MarshalIndent(m, "", "  ")
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

// ---- checks

func checkURL(v string) error {
	u, err := url.Parse(v)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return errors.New("needs a full address, like https://ntfy.sh")
	}
	return nil
}

func checkTopic(v string) error {
	if len(v) < 12 || strings.Trim(v, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_") != "" {
		return errors.New("12 or more letters, digits, - or _; anyone who knows it can read it")
	}
	return nil
}

func checkEvery(least time.Duration) func(string) error {
	return func(v string) error {
		d, err := time.ParseDuration(v)
		if err != nil || d < least {
			return fmt.Errorf("a duration like 1h or 30m, at least %s", strings.TrimSuffix(least.String(), "0s"))
		}
		return nil
	}
}

func checkCount(v string) error {
	if n, err := strconv.Atoi(v); err != nil || n < 0 {
		return errors.New("a whole number, 0 or more")
	}
	return nil
}

func checkOnOff(v string) error {
	if v != "on" && v != "off" {
		return errors.New("on or off")
	}
	return nil
}

type day struct{ Key, Label string }

func parseDays(v string) []day {
	var out []day
	for _, part := range strings.Split(v, ",") {
		k, l, ok := strings.Cut(strings.TrimSpace(part), "=")
		if ok && strings.TrimSpace(k) != "" && strings.TrimSpace(l) != "" {
			out = append(out, day{strings.TrimSpace(k), strings.TrimSpace(l)})
		}
	}
	return out
}

func checkDays(v string) error {
	days := parseDays(v)
	if len(days) < 2 || len(days) != len(strings.Split(v, ",")) {
		return errors.New("two or more, like wed-18=Wednesday 6 PM, thu-13=Thursday 1 PM")
	}
	return nil
}
