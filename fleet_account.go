package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Account switch on the FLEET page: GET /fleet/accounts lists the saved
// claude and grok snapshots with their usage, POST /fleet/account/switch makes
// one the live account and tells FLEET. Nothing either route answers carries
// an email: names, active flags and windows only. Switch errors and warnings
// can name accounts by email, so their detail goes to stderr.

// What a running session does after a switch, tested 2026-10-14 against
// Claude Code 2.1.299 and grok 1.0.52 on this host: claude stats
// .credentials.json before every request and reloads it when the mtime
// changes, so it takes the new login on its next request; grok keeps its
// in-memory token until its own refresh (expires_at - 300 s, tokens live
// ~6 h) and then adopts the token on disk. Neither writes its old token back.
// The hint sits under "Switch <provider> to <name>?"; the note ends the event
// line FLEET reads.
const (
	fleetSwitchHintClaude = "Running Claude sessions switch to the new login on their next message. No restart needed."
	fleetSwitchHintGrok   = "Running Grok sessions keep the old login for up to 6 h. Restart them to switch now."
	fleetSwitchNoteClaude = "running sessions use the new login on their next message; resume the ones the old limit blocked"
	// FLEET may itself be a grok session; restarting it would end the very
	// session reading this line, so the note says not to.
	fleetSwitchNoteGrok = "running grok sessions keep the old login up to 6 h; restart them to move now, but never restart FLEET itself"
)

// fleetSwitchEventNote is the provider's closing note on the event line.
func fleetSwitchEventNote(provider string) string {
	if provider == accountToolGrok {
		return fleetSwitchNoteGrok
	}
	return fleetSwitchNoteClaude
}

func fleetSwitchHint(provider string) string {
	if provider == accountToolGrok {
		return fleetSwitchHintGrok
	}
	return fleetSwitchHintClaude
}

type fleetAccountRow struct {
	Name         string               `json:"name"`
	Active       bool                 `json:"active"`
	FiveHour     *usageWindowNumbers  `json:"fiveHour,omitempty"`
	SevenDay     *usageWindowNumbers  `json:"sevenDay,omitempty"`
	WeeklyScoped *usageWindowNumbers  `json:"weeklyScoped,omitempty"`
	Windows      []usageWindowNumbers `json:"windows,omitempty"`
	Stale        bool                 `json:"stale"`
}

type fleetAccountGroup struct {
	Accounts []fleetAccountRow `json:"accounts"`
	Hint     string            `json:"hint"`
	// ActiveUnsaved: an account is logged in, but no saved snapshot is it,
	// so no row is marked active.
	ActiveUnsaved bool `json:"activeUnsaved,omitempty"`
}

type fleetAccountsResponse struct {
	Claude fleetAccountGroup `json:"claude"`
	Grok   fleetAccountGroup `json:"grok"`
}

type fleetSwitchResult struct {
	OK       bool   `json:"ok"`
	Noop     bool   `json:"noop,omitempty"`
	Provider string `json:"provider,omitempty"`
	Name     string `json:"name,omitempty"`
	Previous string `json:"previous,omitempty"`
	// Event is idleDeliver's code for the line typed into FLEET: "sent" or a
	// refusal code.
	Event    string `json:"event,omitempty"`
	Warnings int    `json:"warnings,omitempty"`
	Code     string `json:"code,omitempty"`
	Error    string `json:"error,omitempty"`
}

// fleetAccountNames is the provider's saved snapshot names, sorted. A name
// that accountNameOK refuses is dropped: such a file was not saved by this
// tool, and its name could be an email.
func (s *server) fleetAccountNames(provider string) ([]string, error) {
	var names []string
	var err error
	switch {
	case s.fleet.accountNames != nil:
		names, err = s.fleet.accountNames(provider)
	case provider == accountToolGrok:
		names, err = grokSnapshotNames()
	default:
		names, err = snapshotAccountNames()
	}
	out := make([]string, 0, len(names))
	for _, n := range names {
		if provider != accountToolGrok && n == claudeProviderVertex {
			continue // the name switches to Vertex; such a snapshot is unreachable
		}
		if accountNameOK(n) {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out, err
}

// fleetAccountCurrent is the live account's snapshot name, "" when none. A
// name accountNameOK refuses (it could be an email) is "", the same filter
// fleetAccountNames applies, so it never reaches a response or the log.
func (s *server) fleetAccountCurrent(provider string) string {
	var name string
	switch {
	case s.fleet.accountCurrent != nil:
		name = s.fleet.accountCurrent(provider)
	case provider == accountToolGrok:
		name = grokCurrentAccountName()
	default:
		name = currentAccountName()
	}
	if !accountNameOK(name) {
		return ""
	}
	return name
}

// fleetAccountLive is the live account's email, "" when none. Used only to
// decide activeUnsaved and to match usage; it never leaves the server.
func (s *server) fleetAccountLive(provider string) string {
	switch {
	case s.fleet.accountLive != nil:
		return s.fleet.accountLive(provider)
	case provider == accountToolGrok:
		return liveGrokEmail()
	default:
		return loadAccountEmail()
	}
}

func (s *server) fleetClaudeUsage() []claudeUsageNumbers {
	if s.fleet.claudeUsage != nil {
		return s.fleet.claudeUsage()
	}
	if s.numbers == nil {
		return nil
	}
	return s.numbers.build().Claude
}

func (s *server) fleetGrokLiveUsage() []providerUsageNumbers {
	if s.fleet.grokLiveUsage != nil {
		return s.fleet.grokLiveUsage()
	}
	return grokUsageNumbers(s.fleetNow(), false)
}

// fleetParkedGrok is the parked grok accounts' usage, refreshed at most once
// per usageRefreshInterval. grokFetchMu single-flights the fetch; a switch
// that lands during one bumps grokKnownGen, so that answer is not kept.
func (s *server) fleetParkedGrok() []KnownGrokAccountUsage {
	f := &s.fleet
	if f.grokKnown == nil {
		return nil
	}
	f.grokFetchMu.Lock()
	defer f.grokFetchMu.Unlock()
	now := s.fleetNow()
	f.grokKnownMu.Lock()
	if !f.grokKnownAt.IsZero() && now.Sub(f.grokKnownAt) < usageRefreshInterval {
		cached := f.grokKnownCache
		f.grokKnownMu.Unlock()
		return cached
	}
	gen := f.grokKnownGen
	f.grokKnownMu.Unlock()
	got := f.grokKnown()
	f.grokKnownMu.Lock()
	if f.grokKnownGen == gen {
		f.grokKnownCache, f.grokKnownAt = got, now
	}
	f.grokKnownMu.Unlock()
	return got
}

func (s *server) fleetInvalidateParkedGrok() {
	f := &s.fleet
	f.grokKnownMu.Lock()
	f.grokKnownCache, f.grokKnownAt = nil, time.Time{}
	f.grokKnownGen++
	f.grokKnownMu.Unlock()
}

// fleetFetchKnownGrok is the production grokKnown: one pass over the parked
// grok snapshots (network). It never rotates a parked refresh token: a page
// left open must not drive rotation from the always-on server, and the TUI's
// hub already rotates. A refused token just shows no usage for that account.
func fleetFetchKnownGrok() []KnownGrokAccountUsage {
	res, _ := fetchKnownGrokAccountsWith(false)
	return derefKnownGrokAccounts(res)
}

func copyWindow(w *usageWindowNumbers) *usageWindowNumbers {
	if w == nil {
		return nil
	}
	c := *w
	return &c
}

func (s *server) fleetClaudeAccounts() fleetAccountGroup {
	g := fleetAccountGroup{Accounts: []fleetAccountRow{}, Hint: fleetSwitchHint(accountToolClaude)}
	names, err := s.fleetAccountNames(accountToolClaude)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fleet: claude account list failed: %v\n", err)
	}
	if len(names) == 0 {
		return g
	}
	current := s.fleetAccountCurrent(accountToolClaude)
	g.ActiveUnsaved = current == "" && s.fleetAccountLive(accountToolClaude) != ""
	usage := map[string]claudeUsageNumbers{}
	for _, e := range s.fleetClaudeUsage() {
		if e.Name != "" {
			usage[e.Name] = e
		}
	}
	for _, n := range names {
		row := fleetAccountRow{Name: n, Active: n == current}
		// Windows only: never account (an email) or credits.
		if e, ok := usage[n]; ok {
			row.FiveHour, row.SevenDay, row.WeeklyScoped = copyWindow(e.FiveHour), copyWindow(e.SevenDay), copyWindow(e.WeeklyScoped)
			row.Stale = e.Stale
		}
		g.Accounts = append(g.Accounts, row)
	}
	return g
}

func (s *server) fleetGrokAccounts() fleetAccountGroup {
	g := fleetAccountGroup{Accounts: []fleetAccountRow{}, Hint: fleetSwitchHint(accountToolGrok)}
	names, err := s.fleetAccountNames(accountToolGrok)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fleet: grok account list failed: %v\n", err)
	}
	if len(names) == 0 {
		return g
	}
	current := s.fleetAccountCurrent(accountToolGrok)
	live := s.fleetAccountLive(accountToolGrok)
	g.ActiveUnsaved = current == "" && live != ""
	now := s.fleetNow()
	parked := map[string]KnownGrokAccountUsage{}
	for _, a := range s.fleetParkedGrok() {
		parked[a.Name] = a
	}
	for _, n := range names {
		row := fleetAccountRow{Name: n, Active: n == current}
		if row.Active {
			// The hub's cache can still hold the account that was live
			// before a switch: use it only when it is this account.
			for _, e := range s.fleetGrokLiveUsage() {
				if emailMatchesLive(e.Account, live) && len(e.Windows) > 0 {
					row.Windows = append([]usageWindowNumbers(nil), e.Windows...)
					row.Stale = e.Stale
					break
				}
			}
		} else if a, ok := parked[n]; ok && a.Info != nil {
			if ws := providerWindows(a.Info.Windows); len(ws) > 0 {
				row.Windows = ws
				row.Stale = usageNumbersStale(now, a.FetchedAt, a.Stale)
			}
		}
		g.Accounts = append(g.Accounts, row)
	}
	return g
}

// fleetAccounts is GET /fleet/accounts.
func (s *server) fleetAccounts(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.fleetAuth(r) == fleetAuthNone {
		writeJSON(w, http.StatusUnauthorized, fleetSwitchResult{Code: "unauthorized", Error: "Unauthorized"})
		return
	}
	writeJSON(w, http.StatusOK, fleetAccountsResponse{Claude: s.fleetClaudeAccounts(), Grok: s.fleetGrokAccounts()})
}

// decodeFleetSwitchBody reads exactly one {"provider","name"} object: an
// unknown field, a top-level null, or trailing content is an error.
func decodeFleetSwitchBody(w http.ResponseWriter, r *http.Request) (provider, name string, err error) {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10))
	dec.DisallowUnknownFields()
	var body *struct {
		Provider string `json:"provider"`
		Name     string `json:"name"`
	}
	if err := dec.Decode(&body); err != nil || body == nil {
		return "", "", errors.New("bad json")
	}
	if _, err := dec.Token(); err != io.EOF {
		return "", "", errors.New("bad json")
	}
	return body.Provider, body.Name, nil
}

// fleetAccountSwitch is POST /fleet/account/switch. Guards, in order: auth
// (cookie needs same origin), a strict body, a known provider, a name in that
// provider's fresh saved list, one switch at a time. Naming the active
// account is a no-op. A switch logs one web-switch line and types one event
// line into FLEET, after the switch lock is released.
func (s *server) fleetAccountSwitch(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	kind := s.fleetAuth(r)
	if kind == fleetAuthNone {
		writeJSON(w, http.StatusUnauthorized, fleetSwitchResult{Code: "unauthorized", Error: "Unauthorized"})
		return
	}
	if kind == fleetAuthCookie && !sameOrigin(r) {
		writeJSON(w, http.StatusForbidden, fleetSwitchResult{Code: "origin", Error: "origin mismatch"})
		return
	}
	provider, name, err := decodeFleetSwitchBody(w, r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, fleetSwitchResult{Code: "bad_request", Error: "bad request body"})
		return
	}
	if provider != accountToolClaude && provider != accountToolGrok {
		writeJSON(w, http.StatusBadRequest, fleetSwitchResult{Code: "bad_provider", Error: "provider must be claude or grok"})
		return
	}
	names, err := s.fleetAccountNames(provider)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fleet: %s account list failed: %v\n", provider, err)
	}
	if !containsAccountName(names, name) {
		writeJSON(w, http.StatusBadRequest, fleetSwitchResult{Code: "unknown_account", Error: "no saved account by that name"})
		return
	}
	done, err := s.fleetDoSwitch(provider, name, "", false, func(old string) (string, string, string) {
		prev := old
		if prev == "" {
			prev = "-"
		}
		return "web-switch", provider + " account " + prev + " -> " + name, fleetSwitchEventText(provider, old, name)
	})
	switch {
	case errors.Is(err, errFleetSwitchBusy):
		writeJSON(w, http.StatusConflict, fleetSwitchResult{Code: "busy", Error: "another switch is running"})
	case errors.Is(err, errUnknownAccount):
		writeJSON(w, http.StatusBadRequest, fleetSwitchResult{Code: "unknown_account", Error: "no saved account by that name"})
	case err != nil:
		writeJSON(w, http.StatusInternalServerError, fleetSwitchResult{Code: "switch_failed", Error: "switch failed; see the server log"})
	case done.Noop:
		writeJSON(w, http.StatusOK, fleetSwitchResult{OK: true, Noop: true, Provider: provider, Name: name, Previous: done.Old})
	default:
		if provider == accountToolClaude {
			// A deliberate switch starts the auto switch's cooldown, so it
			// is not undone within autoSwitchCooldown.
			at := s.auto.clock().UTC().Format(time.RFC3339)
			s.auto.update(func(st *autoSwitchState) { st.LastManualAt = at })
		}
		writeJSON(w, http.StatusOK, fleetSwitchResult{OK: true, Provider: provider, Name: name, Previous: done.Old,
			Event: done.Event, Warnings: done.Warnings})
	}
}

// fleetSwitchMsgs builds a switch's log.jsonl line (type and text) and the
// event line typed into FLEET, from the account it replaced ("" when the
// live one was not saved under a name).
type fleetSwitchMsgs func(old string) (logType, logText, event string)

// fleetSwitchDone is what fleetDoSwitch did: Old is the account that was
// live, Event idleDeliver's code for the FLEET line.
type fleetSwitchDone struct {
	Old      string
	Noop     bool
	Warnings int
	Event    string
}

var (
	errFleetSwitchBusy  = errors.New("another switch is running")
	errFleetSwitchMoved = errors.New("the live account is not the expected one")
)

// fleetDoSwitch is the switch both the page's account chip and the
// auto-switch loop run. One at a time: a held lock is errFleetSwitchBusy and
// nothing happens. Naming the live account is a no-op (nothing logged or
// sent). from, when not "", must be the live account's name, else
// errFleetSwitchMoved and nothing happens. A switch error is returned as is;
// its text can name accounts by email, so it goes to stderr only. Warnings
// go to stderr too. A switch logs one log.jsonl line, and types one event
// line into FLEET after the lock is released.
//
// A claude host billed through Vertex counts as on "vertex": old is "vertex",
// so naming the live account leaves Vertex (the page chip, deliberately) and
// the log and FLEET line say so. unlessVertex (the auto-switch loop) refuses
// such a host with errOnVertex instead, here and again under the account lock
// (switchAccountUnlessVertex), before anything is logged or sent.
func (s *server) fleetDoSwitch(provider, name, from string, unlessVertex bool, msgs fleetSwitchMsgs) (fleetSwitchDone, error) {
	f := &s.fleet
	if !f.switchMu.TryLock() {
		return fleetSwitchDone{}, errFleetSwitchBusy
	}
	locked := true
	defer func() {
		if locked {
			f.switchMu.Unlock()
		}
	}()
	old := s.fleetAccountCurrent(provider)
	if provider == accountToolClaude && s.auto.claudeProvider() == claudeProviderVertex {
		if unlessVertex {
			return fleetSwitchDone{Old: claudeProviderVertex}, errOnVertex
		}
		old = claudeProviderVertex
	}
	if old == name {
		return fleetSwitchDone{Old: old, Noop: true}, nil
	}
	if from != "" && old != from {
		return fleetSwitchDone{Old: old}, errFleetSwitchMoved
	}
	var warnings []string
	var err error
	if unlessVertex && provider == accountToolClaude {
		_, warnings, err = s.switchClaudeUnlessVertex(name)
	} else {
		_, warnings, err = s.switchAccountTo(provider, name)
	}
	if errors.Is(err, errOnVertex) {
		return fleetSwitchDone{Old: claudeProviderVertex}, err
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "fleet: %s account switch to %s failed: %v\n", provider, name, err)
		return fleetSwitchDone{Old: old}, err
	}
	for _, wn := range warnings {
		fmt.Fprintf(os.Stderr, "fleet: %s account switch to %s: %s\n", provider, name, wn)
	}
	logType, logText, event := msgs(old)
	if err := s.appendFleetLog(fleetLogEntry{At: s.fleetNow().UTC().Format(time.RFC3339), Type: logType, Text: logText}); err != nil {
		fmt.Fprintf(os.Stderr, "fleet: %s log append failed: %v\n", logType, err)
	}
	if provider == accountToolGrok {
		s.fleetInvalidateParkedGrok()
	}
	f.switchMu.Unlock()
	locked = false

	return fleetSwitchDone{Old: old, Warnings: len(warnings), Event: s.fleetSwitchNotify(provider, event)}, nil
}

// fleetSwitchEventText is the line typed into FLEET after a switch. Names
// go through idleSanitize, so a name cannot forge the tag or break the line.
func fleetSwitchEventText(provider, old, name string) string {
	return fleetSwitchEventTextOn(provider, old, name, "")
}

// fleetSwitchEventTextOn is fleetSwitchEventText for a switch made in a
// terminal (the TUI's Ctrl+W): host names the machine whose account moved,
// "" is the page's own line, unchanged.
func fleetSwitchEventTextOn(provider, old, name, host string) string {
	line := fleetEventTag + " account " + provider + " switched from " + idleSanitize(old) +
		" to " + idleSanitize(name)
	if host != "" {
		line += " on " + fleetEventHostName(host) + " (terminal)"
	}
	return line + "; " + fleetSwitchEventNote(provider)
}

// fleetAccountEventHostRe is the host names POST /fleet/account-event takes:
// a short host or servers.yaml name, nothing that needs scrubbing.
var fleetAccountEventHostRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// fleetAccountEventHost makes a host or servers.yaml name fit
// fleetAccountEventHostRe: every other rune becomes '-', cut to 64; ""
// becomes "unknown". The TUI sends it, and the server compares its own
// short hostname through it.
func fleetAccountEventHost(h string) string {
	var b strings.Builder
	for _, r := range h {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
		if b.Len() == 64 {
			break
		}
	}
	if b.Len() == 0 {
		return "unknown"
	}
	return b.String()
}

// fleetEventHostName scrubs a host for an event or log line as idleSanitize
// does a name, but keeps all 64 runes the route takes (idleSanitize cuts at
// 40).
func fleetEventHostName(host string) string {
	return scrubEventField(host, idleLabelRe, 64)
}

// fleetAccountEventBody is one POST /fleet/account-event: a switch the TUI
// made on host, from the account that was live ("" when unknown) to to.
type fleetAccountEventBody struct {
	Host string `json:"host"`
	Tool string `json:"tool"`
	From string `json:"from"`
	To   string `json:"to"`
}

// decodeFleetAccountEventBody reads exactly one object: an unknown field, a
// top-level null, or trailing content is an error.
func decodeFleetAccountEventBody(w http.ResponseWriter, r *http.Request) (fleetAccountEventBody, error) {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10))
	dec.DisallowUnknownFields()
	var body *fleetAccountEventBody
	if err := dec.Decode(&body); err != nil || body == nil {
		return fleetAccountEventBody{}, errors.New("bad json")
	}
	if _, err := dec.Token(); err != io.EOF {
		return fleetAccountEventBody{}, errors.New("bad json")
	}
	return *body, nil
}

// fleetAccountEvent is POST /fleet/account-event: the TUI switched an
// account itself (Ctrl+W, on this host or another) and tells FLEET, as the
// page's chip does after its own switch. The server switches nothing; it
// builds the event line from the sanitized names, logs one tui-switch line,
// and types the line into FLEET through fleetSwitchNotify. The answer's
// event is the delivery code.
func (s *server) fleetAccountEvent(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	// Bearer only, as /fleet/login/arm: only the TUI calls this, and a page
	// cookie must not be able to type account lines into FLEET.
	if !s.authed(r) {
		writeJSON(w, http.StatusUnauthorized, fleetSwitchResult{Code: "unauthorized", Error: "Unauthorized"})
		return
	}
	body, err := decodeFleetAccountEventBody(w, r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, fleetSwitchResult{Code: "bad_request", Error: "bad request body"})
		return
	}
	if body.Tool != accountToolClaude && body.Tool != accountToolGrok {
		writeJSON(w, http.StatusBadRequest, fleetSwitchResult{Code: "bad_provider", Error: "tool must be claude or grok"})
		return
	}
	// Account names follow the snapshot rule (accountNameOK); from may be
	// "" when the live account was not saved under a name.
	if !accountNameOK(body.To) || (body.From != "" && !accountNameOK(body.From)) {
		writeJSON(w, http.StatusBadRequest, fleetSwitchResult{Code: "bad_name", Error: "bad account name"})
		return
	}
	if !fleetAccountEventHostRe.MatchString(body.Host) {
		writeJSON(w, http.StatusBadRequest, fleetSwitchResult{Code: "bad_host", Error: "bad host name"})
		return
	}
	host, from, to := fleetEventHostName(body.Host), idleSanitize(body.From), idleSanitize(body.To)
	logText := body.Tool + " account " + from + " -> " + to + " on " + host + " (terminal)"
	if err := s.appendFleetLog(fleetLogEntry{At: s.fleetNow().UTC().Format(time.RFC3339), Type: "tui-switch", Text: logText}); err != nil {
		fmt.Fprintf(os.Stderr, "fleet: tui-switch log append failed: %v\n", err)
	}
	// A deliberate claude switch on this very host starts the auto switch's
	// cooldown, as the page's does. The event alone proves nothing, so it
	// counts only when this server's own live account is now the one named.
	if body.Tool == accountToolClaude && body.Host == fleetAccountEventHost(shortHostname()) &&
		s.fleetAccountCurrent(accountToolClaude) == body.To {
		at := s.auto.clock().UTC().Format(time.RFC3339)
		s.auto.update(func(st *autoSwitchState) { st.LastManualAt = at })
	}
	event := s.fleetSwitchNotify(body.Tool, fleetSwitchEventTextOn(body.Tool, body.From, body.To, body.Host))
	writeJSON(w, http.StatusOK, fleetSwitchResult{OK: true, Event: event})
}

// fleetSwitchNotify types an account event line (a switch, or the
// auto-switch loop's "no target") into FLEET and returns the delivery code:
// "sent" or idleDeliver's refusal code (target_missing when no FLEET is
// running and no target is configured).
func (s *server) fleetSwitchNotify(provider, text string) string {
	target := s.fleetEventTarget()
	var code string
	if s.fleet.deliverEvent != nil {
		code = s.fleet.deliverEvent(target, text)
	} else {
		code, _ = s.idleDeliver(target, text)
	}
	if code != "sent" {
		fmt.Fprintf(os.Stderr, "fleet: %s account event not delivered: code=%s target=%s\n", provider, code, fleetEventTargetName(target))
	}
	return code
}

// fleetEventTarget is where every server event line goes (idle events,
// account switches, ClickUp tickets): idle-events.json's target, enabled or
// not, read fresh — not the idle loop's copy, since that loop holds its lock
// across a whole delivery. "" means the FLEET session, which idleDeliver
// resolves on its own fresh session list at send time, so a FLEET restarted
// in a new tmux session is still reached. A missing or bad file is "".
func (s *server) fleetEventTarget() string {
	path, _, _ := s.idle.paths()
	if path == "" {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	c, err := parseIdleConfig(data)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fleet: %s: %v; sending to FLEET instead\n", path, err)
		return ""
	}
	return c.Target
}

// fleetEventTargetName is a target for a log line: "" reads as FLEET.
func fleetEventTargetName(target string) string {
	if target == "" {
		return "FLEET"
	}
	return target
}
