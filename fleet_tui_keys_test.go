package main

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

// The key help offers c and x only when they would act on the selected card,
// through the predicates the keys use.
func TestFleetHelpRowCorrectDismiss(t *testing.T) {
	now := time.Unix(1000, 0)
	row := func(st *fleetViewState) string { return stripANSI(fleetBottomRow(st, now)) }

	open := fleetTestState(fleetTestView(fleetTestCard("a", "needs-you")), now)
	if r := row(open); strings.Contains(r, fleetHelpCorrectHint) || strings.Contains(r, fleetHelpDismissHint) {
		t.Fatalf("unanswered card offers c or x: %q", r)
	}
	if !strings.HasSuffix(row(open), "Esc back · ? keys") {
		t.Fatalf("row lacks ? keys: %q", row(open))
	}

	v := fleetTestView(fleetTestCard("a", "needs-you"))
	v.Answered["a"] = fleetAnswerWith(fleetAttemptSent)
	sent := fleetTestState(v, now)
	sent.listMode = true // the SENT list, opened from the ship screen
	if r := row(sent); !strings.Contains(r, "t raw text · c correct · X dismiss card · PgUp") || strings.Contains(r, fleetHelpDismissHint) {
		t.Fatalf("confirmed answer: %q", r)
	}
	if !sent.canCorrect() || sent.canDismiss() {
		t.Fatal("predicates disagree with the row")
	}

	v = fleetTestView(fleetTestCard("a", "needs-you"))
	v.Answered["a"] = fleetAnswerWith(fleetAttemptUnconfirmed)
	unconf := fleetTestState(v, now)
	unconf.listMode = true
	if r := row(unconf); !strings.Contains(r, "c correct · x dismiss") {
		t.Fatalf("unconfirmed answer: %q", r)
	}
	// While a dismiss runs, x would do nothing, and the row says so.
	unconf.dismissing = true
	if r := row(unconf); strings.Contains(r, fleetHelpDismissHint) || !strings.Contains(r, fleetHelpCorrectHint) {
		t.Fatalf("dismissing: %q", r)
	}
	if cmd := unconf.handleKey("x", false, now); cmd != fleetCmdNone {
		t.Fatalf("x while dismissing = %v", cmd)
	}
}

// A narrow screen drops the generic parts of the key help first and keeps
// the card keys and "? keys"; the frame never grows past the width.
func TestFleetHelpRowFits(t *testing.T) {
	now := time.Unix(1000, 0)
	v := sessChatView()
	v.Source = "http://src"
	st := fleetTestState(v, now)
	full := stripANSI(fleetBottomRow(st, now))
	for _, want := range []string{"a attach", "i/→ chat", "f FLEET chat", "k clarify", "? keys"} {
		if !strings.Contains(full, want) {
			t.Fatalf("full row lacks %q: %q", want, full)
		}
	}
	cols := cellWidth(full) - 20
	fit := stripANSI(fleetBottomRowFit(st, now, cols))
	if cellWidth(fit) > cols || strings.Contains(fit, "PgUp/PgDn scroll") {
		t.Fatalf("fit at %d = %q", cols, fit)
	}
	for _, want := range []string{"a attach", "i/→ chat", "f FLEET chat", "? keys"} {
		if !strings.Contains(fit, want) {
			t.Fatalf("fit lost %q: %q", want, fit)
		}
	}
	if got := fleetFitHelp("? keys", 3); got != "? keys" {
		t.Fatalf("nothing left to drop: %q", got)
	}
	for _, l := range strings.Split(fleetRendered(st, 60, 20, now), "\n") {
		if cellWidth(l) > 60 {
			t.Fatalf("line wider than 60: %q", l)
		}
	}
}

// The busiest unanswered card at exactly 80 columns: every hint that can
// show does (lean pick, A, Clarify, the FLEET chat, attach and chat), so
// the row overflows after every first-tier drop; "? keys" still survives,
// whole and last, and the row fits without the final clip.
func TestFleetHelpRowBusyAt80(t *testing.T) {
	now := time.Unix(1000, 0)
	v := sessChatView()
	for i := range v.Cards {
		c := &v.Cards[i]
		c.Options = fleetTestCard(c.ID, "needs-you").Options
		c.Lean = "yes"
	}
	st := fleetTestState(v, now)
	full := stripANSI(fleetBottomRow(st, now))
	for _, want := range []string{fleetHelpLeanHint, fleetHelpBatchHint, fleetHelpClarifyHint, fleetHelpChatHint, "a attach", "i/→ chat", "? keys"} {
		if !strings.Contains(full, want) {
			t.Fatalf("busy row lacks %q: %q", want, full)
		}
	}
	firstTier := full
	for _, d := range fleetHelpDropOrder {
		firstTier = strings.Replace(firstTier, d+" · ", "", 1)
	}
	if cellWidth(firstTier) <= 80 {
		t.Fatalf("not a busy case: %d cells after the first drops: %q", cellWidth(firstTier), firstTier)
	}
	fit := stripANSI(fleetBottomRowFit(st, now, 80))
	if cellWidth(fit) > 80 || !strings.HasSuffix(fit, " · ? keys") {
		t.Fatalf("fit at 80 (%d cells) = %q", cellWidth(fit), fit)
	}
	for _, want := range []string{fleetHelpLeanHint, "a attach"} {
		if !strings.Contains(fit, want) {
			t.Fatalf("fit lost %q: %q", want, fit)
		}
	}
	lines := strings.Split(stripANSI(fleetRendered(st, 80, 24, now)), "\n")
	if last := lines[len(lines)-1]; !strings.HasSuffix(last, "? keys") {
		t.Fatalf("drawn bottom row %q", last)
	}
	// "? keys" alone on a screen too narrow for anything else.
	if got := fleetFitHelp("a attach · i/→ chat · ? keys", 8); got != "? keys" {
		t.Fatalf("narrow = %q", got)
	}
}

// f opens the chat with FLEET; i no longer does.
func TestFleetFOpensFleetChat(t *testing.T) {
	now := time.Unix(1000, 0)
	v := fleetTestView(fleetTestCard("a", "needs-you"))
	v.Source = "http://src"
	st := fleetTestState(v, now)
	if cmd := st.handleKey("f", false, now); cmd != fleetCmdChatGet || st.chat == nil || st.chat.target != nil {
		t.Fatalf("f = %v chat %+v", cmd, st.chat)
	}
	// i on a card with no session is the session chat's refusal, never FLEET's chat.
	st = fleetTestState(v, now)
	if st.handleKey("i", false, now); st.chat != nil {
		t.Fatalf("i opened %+v", st.chat)
	}
}

func TestFleetHelpPanel(t *testing.T) {
	now := time.Unix(1000, 0)
	v := fleetTestView(fleetTestCard("a", "needs-you"))
	v.Source = "http://src"
	st := fleetTestState(v, now)

	if cmd := st.handleKey("?", true, now); cmd != fleetCmdNone || st.help != nil {
		t.Fatal("a pasted ? opened the help")
	}
	if cmd := st.handleKey("?", false, now); cmd != fleetCmdRender || st.help == nil {
		t.Fatalf("? = %v", cmd)
	}
	// Every other key is swallowed: no panel, no send, no chat.
	for _, k := range []string{"1", "R", "A", "a", "f", "i", KeyRight, "x", "c", "k", "o", "t", "T", KeyEnter} {
		if cmd := st.handleKey(k, false, now.Add(time.Hour)); cmd != fleetCmdNone {
			t.Fatalf("%q in the help = %v", k, cmd)
		}
	}
	if st.panel != nil || st.chat != nil || st.clarify != nil || st.batch != nil || st.send != nil || st.unlocked != "" {
		t.Fatalf("a key acted under the help: %+v", st)
	}

	// The frame is the help, exactly rows lines, and shows no card to r.
	st.drawn = fleetDrawnCard{}
	out := fleetRendered(st, 80, 12, now)
	lines := strings.Split(out, "\n")
	if len(lines) != 12 || !strings.HasPrefix(lines[0], "FLEET VIEW · KEYS") || !strings.Contains(lines[11], "Esc / q / ? close") {
		t.Fatalf("help frame:\n%s", out)
	}
	if !strings.Contains(out, "CARD LIST") || !strings.Contains(lines[11], "more") {
		t.Fatalf("help body:\n%s", out)
	}
	if !st.drawn.at.IsZero() {
		t.Fatal("the help counted as drawing a card for R")
	}

	// Scrolling is clamped at both ends.
	st.handleKey(KeyEnd, false, now)
	out = fleetRendered(st, 80, 12, now)
	if !strings.Contains(out, "any other key  back") {
		t.Fatalf("End did not reach the last line:\n%s", out)
	}
	st.handleKey(KeyUp, false, now)
	if st.help.scroll != len(fleetHelpText)-8-1 {
		t.Fatalf("Up after End: scroll %d", st.help.scroll)
	}
	st.handleKey(KeyHome, false, now)
	st.handleKey(KeyUp, false, now)
	if st.help.scroll != 0 {
		t.Fatalf("Up at the top: scroll %d", st.help.scroll)
	}
	// PgDn steps by the help body's drawn height (12 rows: 8 body lines),
	// one line of overlap, not by the details panel's height.
	st.panelRows = 30
	st.handleKey(KeyPageDown, false, now)
	if st.help.page != 8 || st.help.scroll != 7 {
		t.Fatalf("PgDn: page %d scroll %d", st.help.page, st.help.scroll)
	}
	st.handleKey(KeyPageUp, false, now)
	if st.help.scroll != 0 {
		t.Fatalf("PgUp: scroll %d", st.help.scroll)
	}
	if h := (&fleetHelpMode{}); h.pageStep() != fleetPageStep {
		t.Fatalf("undrawn help step %d", h.pageStep())
	}
	if cmd := st.handleMouse(mouseEvent{button: mouseWheelUp}); cmd != fleetCmdRender {
		t.Fatalf("wheel = %v", cmd)
	}

	// A toast that lands while the help is open (a send, A or dismiss
	// result) takes the key line's place until it expires.
	st.setToast("Sent.", fleetToastInfo, now)
	lines = strings.Split(fleetRendered(st, 80, 12, now), "\n")
	if len(lines) != 12 || stripANSI(lines[11]) != "Sent." {
		t.Fatalf("toast row: %q", lines[11])
	}
	lines = strings.Split(fleetRendered(st, 80, 12, now.Add(time.Hour)), "\n")
	if len(lines) != 12 || !strings.Contains(lines[11], "Esc / q / ? close") {
		t.Fatalf("expired toast: %q", lines[11])
	}

	for _, k := range []string{KeyEsc, "q", "?", "\x03"} {
		st.help = &fleetHelpMode{}
		if cmd := st.handleKey(k, false, now); cmd != fleetCmdRender || st.help != nil {
			t.Fatalf("%q did not close the help", k)
		}
	}
	// Closing the help never closes the view.
	if cmd := st.handleKey(KeyEsc, false, now); cmd != fleetCmdClose {
		t.Fatalf("Esc after the help = %v", cmd)
	}

	// The full frame at a size the help fits in whole: no "more".
	st.help = &fleetHelpMode{}
	if out := fleetRendered(st, 80, len(fleetHelpText)+4, now); strings.Contains(out, "more ·") {
		t.Fatalf("whole help says more:\n%s", out)
	}
}

// ? opens the help from the ship screen too; in a chat or Clarify it is text.
func TestFleetHelpKeyOwners(t *testing.T) {
	now := time.Unix(1000, 0)
	ship := fleetTestView()
	ship.Source = "http://src"
	st := fleetTestState(ship, now)
	if !st.shipOn() {
		t.Fatal("test setup: no ship screen")
	}
	if st.handleKey("?", false, now); st.help == nil {
		t.Fatal("? on the ship screen did not open the help")
	}

	v := fleetTestView(fleetTestCard("a", "needs-you"))
	v.Source = "http://src"
	st = fleetTestState(v, now)
	st.handleKey("f", false, now)
	if st.handleKey("?", false, now); st.help != nil || st.chatDraft.Text() != "?" {
		t.Fatalf("? in the chat: help %v draft %q", st.help, st.chatDraft.Text())
	}
	st = fleetTestState(v, now)
	st.handleKey("k", false, now)
	if st.handleKey("?", false, now); st.help != nil || st.clarify.input != "?" {
		t.Fatalf("? in Clarify: help %v", st.help)
	}
	st = fleetTestState(v, now)
	st.handleKey("o", false, now)
	if st.handleKey("?", false, now); st.help != nil {
		t.Fatal("? on the Other panel opened the help")
	}
}

// Esc closes a chat and keeps its draft; Ctrl-C closes it and clears the
// draft, FLEET's and a session's alike, and never closes the view.
func TestFleetChatCtrlCClearsDraft(t *testing.T) {
	now := time.Unix(1000, 0)
	late := now.Add(time.Second)
	v := sessChatView()
	st := fleetTestState(v, now)

	st.handleKey("f", false, now)
	st.handleKey("a", false, late)
	st.handleKey(KeyEsc, false, late)
	if st.chat != nil || st.chatDraft.Text() != "a" {
		t.Fatalf("Esc: chat %+v draft %q", st.chat, st.chatDraft.Text())
	}
	st.handleKey("f", false, now)
	if cmd := st.handleKey("\x03", false, late); cmd != fleetCmdRender || st.chat != nil || st.chatDraft.Text() != "" {
		t.Fatalf("Ctrl-C: %v chat %+v draft %q", cmd, st.chat, st.chatDraft.Text())
	}

	st.handleKey("i", false, now)
	key := st.chat.target.key()
	st.handleKey("b", false, late)
	st.handleKey(KeyEsc, false, late)
	if st.sessionDrafts[key].Text() != "b" {
		t.Fatalf("session Esc draft %q", st.sessionDrafts[key].Text())
	}
	st.handleKey("i", false, now)
	if st.chatEditor().Text() != "b" {
		t.Fatalf("session draft not restored: %q", st.chatEditor().Text())
	}
	if cmd := st.handleKey("\x03", false, late); cmd != fleetCmdRender || st.chat != nil || st.sessionDrafts[key].Text() != "" {
		t.Fatalf("session Ctrl-C: %v draft %q", cmd, st.sessionDrafts[key].Text())
	}
}

// Clarify keeps the typed question per card on Esc and restores it on that
// card's next open; Ctrl-C and an asked question drop it.
func TestFleetClarifyDraftPerCard(t *testing.T) {
	now := time.Unix(1000, 0)
	late := now.Add(time.Second)
	st := fleetTestState(fleetTestView(fleetTestCard("a", "needs-you"), fleetTestCard("b", "needs-you")), now)

	st.handleKey("k", false, now)
	for _, k := range []string{"w", "h", "y"} {
		st.handleKey(k, false, late)
	}
	st.handleKey(KeyEsc, false, late)
	if st.clarify != nil || st.clarifyDrafts["a"] != "why" {
		t.Fatalf("Esc: drafts %v", st.clarifyDrafts)
	}
	// Another card's Clarify starts empty.
	st.handleKey(KeyDown, false, now)
	st.handleKey("k", false, now)
	if st.clarify.input != "" {
		t.Fatalf("b starts with %q", st.clarify.input)
	}
	st.handleKey(KeyEsc, false, late)
	if _, ok := st.clarifyDrafts["b"]; ok {
		t.Fatal("an empty input was kept")
	}
	st.handleKey(KeyUp, false, now)
	st.handleKey("k", false, now)
	if st.clarify.input != "why" {
		t.Fatalf("a's input not restored: %q", st.clarify.input)
	}
	st.handleKey("\x03", false, late)
	st.handleKey("k", false, now)
	if st.clarify.input != "" || len(st.clarifyDrafts) != 0 {
		t.Fatalf("Ctrl-C kept %q / %v", st.clarify.input, st.clarifyDrafts)
	}
	// An asked question is gone from the input and from the drafts.
	st.handleKey("q", false, late)
	if cmd := st.handleKey(KeyEnter, false, late); cmd != fleetCmdClarifyAsk {
		t.Fatalf("Enter = %v", cmd)
	}
	st.handleKey(KeyEsc, false, late)
	if len(st.clarifyDrafts) != 0 {
		t.Fatalf("asked question kept: %v", st.clarifyDrafts)
	}
}

// firstTicketID is the first id T would offer for c, "" when none.
func firstTicketID(c fleetCardView) string {
	if ids := fleetCardTicketIDs(c); len(ids) > 0 {
		return ids[0]
	}
	return ""
}

// fleetTicketTestState is a FLEET view on one card whose raw ticket is raw.
func fleetTicketTestState(raw string, now time.Time) *fleetViewState {
	c := fleetTestCard("a", "needs-you")
	c.rawTicket = raw
	v := fleetTestView(c)
	v.Source = "http://src"
	return fleetTestState(v, now)
}

func TestFleetTicketKeyOpens(t *testing.T) {
	now := time.Unix(1000, 0)
	st := fleetTicketTestState("FR-84", now)
	if cmd := st.handleKey("T", false, now); cmd != fleetCmdTicket {
		t.Fatalf("T = %v", cmd)
	}
	if st.toast != "" {
		t.Fatalf("toast %q", st.toast)
	}
	if id := firstTicketID(st.selected().Card); id != "FR-84" {
		t.Fatalf("ticket id %q", id)
	}
}

// A card's raw ticket reaches cu's argv only when it is a plain ticket id;
// any other one toasts. With no ticket and no id in the title, T toasts too.
func TestFleetTicketKeyRefusesBadTicket(t *testing.T) {
	now := time.Unix(1000, 0)
	for _, raw := range []string{"", "  ", "-x", "DR-\x1b[0m1", "dr-1", "DR-1 --help", "DR-1234567890", "DR-"} {
		st := fleetTicketTestState(raw, now)
		if cmd := st.handleKey("T", false, now); cmd != fleetCmdNone {
			t.Fatalf("T on %q = %v", raw, cmd)
		}
		want := "ticket is not a plain id"
		if strings.TrimSpace(raw) == "" {
			want = "no ticket on this card"
		}
		if st.toast != want {
			t.Fatalf("T on %q toast %q, want %q", raw, st.toast, want)
		}
		if fleetCardTicketIDs(st.selected().Card) != nil {
			t.Fatalf("%q passed the ticket check", raw)
		}
	}
}

// Help, Clarify, a chat and the Other panel own T: it never opens the box.
func TestFleetTicketKeyUnderPanels(t *testing.T) {
	now := time.Unix(1000, 0)
	late := now.Add(time.Second)
	for _, open := range []string{"?", "k", "f", "o"} {
		st := fleetTicketTestState("FR-84", now)
		st.handleKey(open, false, now)
		if st.help == nil && st.clarify == nil && st.chat == nil && st.panel == nil {
			t.Fatalf("test setup: %q opened nothing", open)
		}
		if cmd := st.handleKey("T", false, late); cmd == fleetCmdTicket {
			t.Fatalf("T under %q opened the ticket box", open)
		}
	}
}

func TestFleetTicketKeyShipAndPaste(t *testing.T) {
	now := time.Unix(1000, 0)
	st := fleetTicketTestState("FR-84", now)
	if cmd := st.handleKey("T", true, now); cmd != fleetCmdNone || st.toast != "" {
		t.Fatalf("pasted T = %v toast %q", cmd, st.toast)
	}
	ship := fleetTestView()
	ship.Source = "http://src"
	st = fleetTestState(ship, now)
	if !st.shipOn() {
		t.Fatal("test setup: no ship screen")
	}
	if cmd := st.handleKey("T", false, now); cmd != fleetCmdNone {
		t.Fatalf("T on the ship screen = %v", cmd)
	}
	if cmd := st.openTicket(false, now); cmd != fleetCmdNone {
		t.Fatalf("openTicket on the ship screen = %v", cmd)
	}
}

func TestFleetLowercaseTStillRaw(t *testing.T) {
	now := time.Unix(1000, 0)
	st := fleetTicketTestState("FR-84", now)
	if cmd := st.handleKey("t", false, now); cmd != fleetCmdRawText {
		t.Fatalf("t = %v", cmd)
	}
}

// FLEET writes the ticket id into the title, not the ticket field: with no
// ticket, T takes the first plain id in the title.
func TestFleetTicketIDFromTitle(t *testing.T) {
	now := time.Unix(1000, 0)
	for title, want := range map[string]string{
		"DR-9090: SB rows typed \"other\"":            "DR-9090",
		"DR-9087 + DR-9088: fix the minimatch alerts": "DR-9087",
		"Send the reply in the DR-9306 thread?":       "DR-9306",
		"DR-9378: Rinoj answered FR-161":              "DR-9378",
		"TF #1355: run the plan proof":                "",
		"aero-doc-flow PR #5588":                      "",
		"dr-1 lower case":                             "",
		"DR-1234567890 too long":                      "",
	} {
		st := fleetTicketTestState("", now)
		st.items[st.sel].Card.Title = title
		got := firstTicketID(st.selected().Card)
		if got != want {
			t.Fatalf("title %q: id %q, want %q", title, got, want)
		}
		cmd := st.handleKey("T", false, now)
		if want != "" && (cmd != fleetCmdTicket || st.toast != "") {
			t.Fatalf("title %q: T = %v, toast %q", title, cmd, st.toast)
		}
		if want == "" && (cmd != fleetCmdNone || st.toast != "no ticket on this card") {
			t.Fatalf("title %q: T = %v, toast %q", title, cmd, st.toast)
		}
	}
}

// An explicit ticket wins over an id in the title, and a bad explicit
// ticket never falls back to the title.
func TestFleetTicketFieldBeatsTitle(t *testing.T) {
	now := time.Unix(1000, 0)
	st := fleetTicketTestState("FR-84", now)
	st.items[st.sel].Card.Title = "DR-1: other"
	if id := firstTicketID(st.selected().Card); id != "FR-84" {
		t.Fatalf("id %q", id)
	}
	st = fleetTicketTestState("-x", now)
	st.items[st.sel].Card.Title = "DR-1: other"
	if ids := fleetCardTicketIDs(st.selected().Card); ids != nil {
		t.Fatalf("bad ticket fell back to %q", ids)
	}
}

// T offers every id the card names: the ticket field, then the title, then
// the summary, each once in first-seen order, at most 9.
func TestFleetCardTicketIDs(t *testing.T) {
	var many []string
	for i := 1; i <= 12; i++ {
		many = append(many, fmt.Sprintf("DR-%d", i))
	}
	for _, tc := range []struct {
		name, raw, title, summary string
		want                      []string
	}{
		{"title with two", "", "DR-9378: Rinoj answered FR-161", "", []string{"DR-9378", "FR-161"}},
		{"title then summary, deduped", "", "DR-9090: x", "see FR-126 and DR-9090, DR-5764", []string{"DR-9090", "FR-126", "DR-5764"}},
		{"field first", "FR-84", "DR-1: x", "", []string{"FR-84", "DR-1"}},
		{"bad field never falls back", "-x", "DR-1", "DR-2", nil},
		{"capped at nine", "", strings.Join(many, " "), "", many[:9]},
		{"none", "", "TF #1355: run the plan proof", "aero-doc-flow PR #5588", nil},
	} {
		c := fleetTestCard("a", "needs-you")
		c.rawTicket, c.Title, c.Summary = tc.raw, tc.title, tc.summary
		got := fleetCardTicketIDs(c)
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: ids %q, want %q", tc.name, got, tc.want)
		}
	}
}
