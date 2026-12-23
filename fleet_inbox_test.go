package main

import (
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// fleetOriginCases is the shared table of fleetCardOrigin and the page's
// cardOrigin.
var fleetOriginCases = []struct{ name, card, want string }{
	{"ticket", `{"source":"ticket","title":"no id here"}`, ""},
	{"slack", `{"source":"slack","title":"x"}`, "slack"},
	{"dm that names a ticket", `{"source":"dm","title":"Dzhamal asks about DR-9609","ticket":"DR-9609"}`, "dm"},
	{"email", `{"source":"email","title":"x"}`, "email"},
	{"reminder", `{"source":"reminder","title":"x"}`, "reminder"},
	{"session", `{"source":"session","title":"x"}`, "session"},
	{"no source, no ticket", `{"title":"Limit the runs"}`, "no ticket"},
	{"no source, id only in the summary", `{"title":"Limit the runs","summary":"see DR-9913"}`, "no ticket"},
	{"no source, id in the title", `{"title":"DR-10380: pause it?"}`, ""},
	{"no source, ticket field", `{"title":"x","ticket":"DR-1"}`, ""},
	{"blank ticket field", `{"title":"x","ticket":"  "}`, "no ticket"},
	{"unknown source", `{"source":"Slack","title":"x"}`, "no ticket"},
	{"unknown source, ticket", `{"source":"fax","title":"DR-1: x"}`, ""},
	{"number", `{"source":1,"title":"x"}`, "no ticket"},
	{"array", `{"source":["dm"],"title":"x"}`, "no ticket"},
	{"null", `{"source":null,"title":"x"}`, "no ticket"},
}

func TestFleetCardOrigin(t *testing.T) {
	for _, tc := range fleetOriginCases {
		var c fleetCardView
		if err := json.Unmarshal([]byte(tc.card), &c); err != nil {
			t.Fatal(err)
		}
		if got := fleetCardOrigin(c); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestFleetPageCardOrigin runs the page's cardOrigin under node on the same
// cases. Skipped where node is not installed.
func TestFleetPageCardOrigin(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	page := string(fleetPageHTML)
	i := strings.Index(page, "  const SOURCES = ")
	j := strings.Index(page, "  // originSpan:")
	if i < 0 || j < i {
		t.Fatal("fleet.html: SOURCES .. originSpan not found in order")
	}
	var cards []string
	for _, tc := range fleetOriginCases {
		cards = append(cards, tc.card)
	}
	src := `const str = v => typeof v === "string" ? v : "";` + page[i:j] +
		`console.log(JSON.stringify([` + strings.Join(cards, ",") + `].map(cardOrigin)));`
	out, err := exec.Command(node, "-e", src).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v: %s", err, out)
	}
	var got []string
	if err := json.Unmarshal(out, &got); err != nil || len(got) != len(fleetOriginCases) {
		t.Fatalf("node output %q: %v", out, err)
	}
	for k, tc := range fleetOriginCases {
		if got[k] != tc.want {
			t.Errorf("%s: page %q, Go %q", tc.name, got[k], tc.want)
		}
	}
}

func TestFleetPageInbox(t *testing.T) {
	page := string(fleetPageHTML)
	if i, j := strings.Index(page, `id="sec-inbox"`), strings.Index(page, `id="sec-yes"`); i < 0 || j < i {
		t.Error("Inbox must be the first list")
	}
	if n := strings.Count(page, `"#list-inbox > [data-fkey], #list-yes > [data-fkey], #list-needs > [data-fkey]"`); n != 2 {
		t.Errorf("%d card lookups search Inbox first, want 2", n)
	}
	for _, need := range []string{
		"decisionCard(c, isYes(c), true)", // an approval keeps its sheet
		`openYes > 0 || openInbox.some(isYes)`,
		"const n = openInbox.length + openYes + openNeeds;",
		"!!(g.inbox.length || g.yes.length || g.needs.length) || !state",
	} {
		if !strings.Contains(page, need) {
			t.Errorf("fleet.html must contain %q", need)
		}
	}
}

func fleetInboxView() fleetStateView {
	mail := fleetTestCard("m", "explicit-yes")
	mail.Ticket, mail.Title, mail.Source = "", "Move the update?", "email"
	dm := fleetTestCard("d", "needs-you")
	dm.Title, dm.Source, dm.Priority = "When does it publish", "dm", 1
	return fleetTestView(fleetTestCard("a", "explicit-yes"), mail, fleetTestCard("b", "needs-you"), dm)
}

func TestFleetInboxSection(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	v := fleetInboxView()
	var ids []string
	for _, it := range fleetItems(v) {
		ids = append(ids, it.Card.ID)
	}
	if got := strings.Join(ids, ""); got != "dmab" {
		t.Errorf("order %q, want the inbox by priority, then approve, decide", got)
	}
	if got, want := countFleetCards(v), (fleetCardCounts{Inbox: 2, InboxApprove: 1, Approve: 1, Decide: 1}); got != want {
		t.Errorf("counts %+v, want %+v", got, want)
	}
	v.Answered["m"] = fleetAnswerWith(fleetAttemptSent)
	if n := countFleetCards(v); n.Inbox != 1 || n.Sent != 1 {
		t.Errorf("an answered inbox card must be SENT: %+v", n)
	}

	st := fleetTestState(fleetInboxView(), now)
	raw := renderFleetView(st, 100, 40, now)
	out := stripANSI(raw)
	for _, want := range []string{"▸ dm          DR-1  When does it publish", "  email     ! Move the update?"} {
		if !strings.Contains(out, want) {
			t.Errorf("list lacks %q:\n%s", want, out)
		}
	}
	if !strings.Contains(raw, "email     "+colorize(fleetSGRApprove, "!")) {
		t.Error("an inbox approval needs a red mark")
	}
	if i, j := strings.Index(out, "INBOX"), strings.Index(out, "APPROVE"); i < 0 || j < i {
		t.Errorf("INBOX must come first:\n%s", out)
	}

	// The approval keeps its confirmation panel.
	st.handleKey("j", false, now)
	st.sel = 1
	st.handleKey("1", false, now)
	if out := fleetRendered(st, 100, 40, now); !strings.Contains(out, "Approve this write?") {
		t.Errorf("an inbox approval must ask as an approval:\n%s", out)
	}
}

func TestFleetBadgeInbox(t *testing.T) {
	got := fleetBadgeText(fleetBadgeSnap{Counts: fleetCardCounts{Inbox: 3}, OK: true})
	if stripANSI(got) != "FLEET 3 inbox · 0 approve · 0 decide" || !strings.Contains(got, colorize(fleetSGRInbox, "3 inbox")) {
		t.Errorf("inbox only: %q", got)
	}
	got = fleetBadgeText(fleetBadgeSnap{Counts: fleetCardCounts{Inbox: 3, InboxApprove: 1}, OK: true})
	if !strings.Contains(got, colorize(fleetSGRApprove, "3 inbox")) {
		t.Errorf("an inbox approval must be red: %q", got)
	}
}
