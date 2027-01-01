package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// One message for all FLEET events. The blocked, question, ClickUp and idle
// loops find events and queue them; only this sender types them. It joins what
// waits in the four queues into one line, at most one per window
// (event-batch.json, 60 s).
//
// The window opens when the first event starts to wait. A message leaves when
// that event has waited a window and the last message is a window old. Both
// times are in memory only: a restart opens a new window, so it can delay an
// event but never send two messages close together.
//
// A kind is committed only when its line was in the message, with the code of
// that one delivery. So a refusal keeps every queue, and no kind is sent again
// because another one did not go.
//
// Lock order: blocked.mu, idle.mu (the question loop's state too), clickup.mu,
// then sayMu inside the delivery. clickup.mu is only tried: clickupTick holds
// it during a cu call, and the other kinds do not wait for that.

const (
	eventBatchTickEvery = 5 * time.Second
	eventBatchDefault   = 60
	eventBatchSep       = " | "
)

type eventBatchConfig struct {
	Seconds int `json:"seconds"`
}

func (c eventBatchConfig) window() time.Duration { return time.Duration(c.Seconds) * time.Second }

func defaultEventBatchConfig() eventBatchConfig { return eventBatchConfig{Seconds: eventBatchDefault} }

func parseEventBatchConfig(data []byte) (eventBatchConfig, error) {
	c := defaultEventBatchConfig()
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return eventBatchConfig{}, fmt.Errorf("not valid JSON: %v", err)
	}
	if dec.More() {
		return eventBatchConfig{}, errors.New("trailing data after the JSON object")
	}
	if c.Seconds < 10 || c.Seconds > 600 {
		return eventBatchConfig{}, errors.New("seconds must be 10..600")
	}
	return c, nil
}

// eventBatchDeps is the sender's seams and state. The zero value is
// production. Only the sender's goroutine uses the state.
type eventBatchDeps struct {
	configPath string                                        // "" → ~/.config/claude-sessions/event-batch.json
	logPath    string                                        // "" → <state dir>/event-batch.log
	now        func() time.Time                              // nil → time.Now
	sleep      func(time.Duration)                           // nil → time.Sleep
	deliver    func(target, text string) (code, tmux string) // nil → idleDeliver

	cfg        eventBatchConfig
	cfgSeen    bool
	cfgMissing bool
	cfgMod     time.Time
	cfgSize    int64
	opened     map[string]time.Time // kind → when its queue was first seen not empty
	skipped    map[string]bool      // kinds the last message had no room for: they go first in the next one
	lastSent   time.Time
}

func eventBatchConfigPathDefault() string {
	if dir := ConfigDir(); dir != "" {
		return filepath.Join(dir, "event-batch.json")
	}
	return ""
}

func (b *eventBatchDeps) paths() (cfg, log string) {
	cfg, log = b.configPath, b.logPath
	if cfg == "" {
		cfg = eventBatchConfigPathDefault()
	}
	if dir := claudeSessionsStateDir(); log == "" && dir != "" {
		log = filepath.Join(dir, "event-batch.log")
	}
	return
}

func (b *eventBatchDeps) clock() time.Time {
	if b.now != nil {
		return b.now()
	}
	return time.Now()
}

// logf appends one line (0600, rotated at 1 MiB): kinds and codes only.
func (b *eventBatchDeps) logf(format string, args ...any) {
	if _, path := b.paths(); path != "" {
		appendFleetSayLog(path, b.clock().UTC().Format(time.RFC3339)+" "+fmt.Sprintf(format, args...)+"\n")
	}
}

// reloadConfig re-reads the config when its (mtime, size) changed. A missing
// file is the default. A bad file is logged once per change, and the last good
// config stays.
func (b *eventBatchDeps) reloadConfig() eventBatchConfig {
	path, _ := b.paths()
	st, err := os.Stat(path)
	if path == "" || err != nil {
		if !b.cfgMissing || !b.cfgSeen {
			if path != "" && err != nil && !os.IsNotExist(err) {
				b.logf("config error: cannot read the config file")
			}
			b.cfg, b.cfgMissing, b.cfgSeen = defaultEventBatchConfig(), true, true
		}
		return b.cfg
	}
	if b.cfgSeen && !b.cfgMissing && st.ModTime().Equal(b.cfgMod) && st.Size() == b.cfgSize {
		return b.cfg
	}
	if !b.cfgSeen {
		b.cfg = defaultEventBatchConfig()
	}
	b.cfgSeen, b.cfgMissing, b.cfgMod, b.cfgSize = true, false, st.ModTime(), st.Size()
	data, err := os.ReadFile(path)
	if err != nil {
		b.logf("config error: cannot read the config file")
		return b.cfg
	}
	c, err := parseEventBatchConfig(data)
	if err != nil {
		b.logf("config error: %v", err)
		fmt.Fprintf(os.Stderr, "event batch: %s: %v; keeping the last good config\n", path, err)
		return b.cfg
	}
	b.cfg = c
	return c
}

// eventPart is one kind's line for the message: the whole line as it goes out
// when no other kind waits, tag included. commit applies the delivery code to
// the events in the line; the caller still holds the kind's lock.
type eventPart struct {
	kind   string
	text   string
	commit func(code, tmux string)
}

// eventSource is one loop's side of the sender. waits is cheap and changes
// nothing. part drops what has ended and builds the line; nil when nothing is
// left. Both run under the kind's lock.
type eventSource struct {
	name  string
	waits func() bool
	part  func(p eventPoll) *eventPart
}

// eventPoll is what the parts of one message are built from. listed is false
// when the session list could not be read: then only the tickets can go.
type eventPoll struct {
	now      time.Time
	idleCfg  idleConfig
	sessions []Session
	listed   bool
}

// eventGuard runs f and keeps its panic from the other kinds.
func eventGuard(what string, f func()) {
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(os.Stderr, "event batch: %s failed: %v\n", what, r)
		}
	}()
	f()
}

// joinEventParts puts the parts into one line: the tag once, then each part's
// body, in order. A single part keeps its exact text. A part that does not fit
// in sendKeysMaxLen is left out whole. in holds the parts of the line.
func joinEventParts(parts []eventPart) (text string, in []eventPart) {
	const tag = fleetEventTag + " "
	for _, p := range parts {
		if len(in) == 0 {
			text, in = p.text, append(in, p)
			continue
		}
		// Each part is clean. Scrub the joined body as well, so that
		// neighbours cannot spell the tag's words together. "-" means the
		// scrub gave up on the whole body: then the part waits.
		body := idleScrubTag(strings.TrimPrefix(text, tag) + eventBatchSep + strings.TrimPrefix(p.text, tag))
		if body == "-" || len(tag)+len(body) > sendKeysMaxLen {
			continue
		}
		text, in = tag+body, append(in, p)
	}
	return text, in
}

// eventBatchPass is one look at the queues, and one message when the window
// has run.
func (s *server) eventBatchPass(window time.Duration) {
	b := &s.eventBatch
	s.blocked.mu.Lock()
	defer s.blocked.mu.Unlock()
	s.idle.mu.Lock()
	defer s.idle.mu.Unlock()
	kinds := []eventSource{
		{"blocked", s.blockedWaitsLocked, s.blockedPartLocked},
		{"question", s.questionWaitsLocked, s.questionPartLocked},
	}
	// While a cu call runs, nobody knows if tickets wait: the time they began
	// to wait stays as it is, and they go at a later tick.
	if s.clickup.mu.TryLock() {
		defer s.clickup.mu.Unlock()
		kinds = append(kinds, eventSource{"ticket", s.clickupWaitsLocked, s.clickupPartLocked})
	}
	kinds = append(kinds, eventSource{"idle", s.idleWaitsLocked, s.idlePartLocked})

	now := b.clock()
	if b.opened == nil {
		b.opened = map[string]time.Time{}
	}
	var waiting []eventSource
	first := now
	for _, k := range kinds {
		waits := false
		eventGuard(k.name, func() { waits = k.waits() })
		if !waits {
			delete(b.opened, k.name)
			continue
		}
		if _, ok := b.opened[k.name]; !ok {
			b.opened[k.name] = now
		}
		if at := b.opened[k.name]; at.Before(first) {
			first = at
		}
		waiting = append(waiting, k)
	}
	if len(waiting) == 0 || now.Sub(first) < window || (!b.lastSent.IsZero() && now.Sub(b.lastSent) < window) {
		return
	}

	// One target for all kinds: idle-events.json's, enabled or not.
	idleCfg := s.idle.reloadConfigLocked()
	poll := eventPoll{now: now, idleCfg: idleCfg}
	if len(waiting) > 1 || waiting[0].name != "ticket" {
		sessions, err := s.collectLocal()
		poll.sessions, poll.listed = sessions, err == nil
	}
	var parts []eventPart
	for _, k := range waiting {
		eventGuard(k.name, func() {
			if p := k.part(poll); p != nil {
				parts = append(parts, *p)
			}
		})
	}
	if len(parts) == 0 {
		return
	}
	// A kind that had no room goes first now, or full batches of an earlier
	// kind could keep it out for good.
	slices.SortStableFunc(parts, func(x, y eventPart) int {
		switch {
		case b.skipped[x.kind] == b.skipped[y.kind]:
			return 0
		case b.skipped[x.kind]:
			return -1
		}
		return 1
	})
	text, in := joinEventParts(parts)
	deliver := b.deliver
	if deliver == nil {
		deliver = s.idleDeliver
	}
	code, tmux := deliver(idleCfg.Target, text)
	delivered := code == "sent" || code == "not_submitted"
	if delivered {
		// After the delivery: it can take seconds, and the next message keeps
		// its distance from the end of this one.
		b.lastSent = b.clock()
		b.skipped = map[string]bool{}
		for _, p := range parts {
			b.skipped[p.kind] = !slices.ContainsFunc(in, func(q eventPart) bool { return q.kind == p.kind })
		}
	}
	names := make([]string, 0, len(in))
	for _, p := range in {
		names = append(names, p.kind)
		if delivered {
			delete(b.opened, p.kind)
		}
		eventGuard(p.kind, func() { p.commit(code, tmux) })
	}
	if delivered {
		b.logf("%s kinds=%s left=%d", code, strings.Join(names, ","), len(parts)-len(in))
	}
}

// runEventBatch ticks forever; started by cmdServer. A panic in one tick is
// logged and the loop goes on: it must never take the server down.
func (s *server) runEventBatch() {
	b := &s.eventBatch
	sleep := b.sleep
	if sleep == nil {
		sleep = time.Sleep
	}
	for {
		eventGuard("tick", func() { s.eventBatchPass(b.reloadConfig().window()) })
		sleep(eventBatchTickEvery)
	}
}

// eventBatchStatus is the shared window for the `*-events status` commands.
func eventBatchStatus() string {
	path, _ := (&eventBatchDeps{}).paths()
	cfg, note := defaultEventBatchConfig(), ""
	if data, err := os.ReadFile(path); err == nil {
		if c, perr := parseEventBatchConfig(data); perr != nil {
			return "event-batch.json is invalid (" + perr.Error() + "); the server keeps its last good window"
		} else {
			cfg = c
		}
	} else if !os.IsNotExist(err) {
		note = "; event-batch.json is unreadable"
	}
	return fmt.Sprintf("one message per %ds, shared by all event loops%s", cfg.Seconds, note)
}
