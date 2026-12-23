package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPickupTickets(t *testing.T) {
	for _, c := range []struct {
		prompt string
		ids    string // "" = no pickup
		rest   string
	}{
		{"DR-10509", "DR-10509", ""},
		{"  DR-1 DR-2\n", "DR-1 DR-2", ""},
		{"dr-1 DR-1", "DR-1", ""},
		{"/pickup-next-ticket DR-1 DR-2\nrules", "DR-1 DR-2", "rules"},
		{"/pickup-next-ticket DR-1 fix  it\n\nnow", "DR-1", "fix  it\n\nnow"},
		{"New worktree.\n\n/pickup-next-ticket DR-1", "DR-1", ""},
		{"New worktree.\nDR-7", "DR-7", ""},
		{"why is DR-860 blocked?", "", ""},
		{"DR-860 status?", "", ""},
		{"", "", ""},
		{"New worktree.", "", ""},
		{"/pickup-next-ticket", "", ""},
		{"/pickup-next-ticket the best one, not DR-1", "", ""},
		{"/pickup-next-ticketDR-1", "", ""},
		{"DR-1234567", "", ""},
		{"DR-", "", ""},
	} {
		ids, rest, ok := pickupTickets(c.prompt)
		if strings.Join(ids, " ") != c.ids || rest != c.rest || ok != (c.ids != "") {
			t.Errorf("pickupTickets(%q) = %q, %q, %v", c.prompt, ids, rest, ok)
		}
	}
}

// launchRig decides launches on batchRig's ledger, clock and live sessions.
type launchRig struct {
	*batchRig
	cfg batchConfig
}

func newLaunchRig(t *testing.T) *launchRig {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	cfg := defaultBatchConfig()
	cfg.Routing, cfg.Dir = true, t.TempDir()
	r := &launchRig{newBatchRig(t), cfg}
	swapBatchPath(t, &batchPolicyPath, filepath.Join(t.TempDir(), "policy.json"))
	r.conversation("s1")
	return r
}

// conversation writes a transcript, so the session can be resumed.
func (r *launchRig) conversation(sid string) {
	r.t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		r.t.Fatal(err)
	}
	batchTestWrite(r.t, filepath.Join(home, ".claude", "projects", "p", sid+".jsonl"), "{}\n")
}

func (r *launchRig) sessions() ([]Session, error) { return r.live, r.liveErr }

func (r *launchRig) launch(prompt string) batchLaunch {
	r.t.Helper()
	return decideLaunch(r.store, r.cfg, r.sessions, r.req(prompt))
}

func (r *launchRig) req(prompt string) batchLaunchRequest {
	return batchLaunchRequest{CWD: r.cfg.Dir, Name: "work", Prompt: prompt}
}

func (r *launchRig) alone(prompt string) batchLaunch {
	r.t.Helper()
	req := r.req(prompt)
	req.Alone = true
	return decideLaunch(r.store, r.cfg, r.sessions, req)
}

// snapshot stores a backlog of the given age. A ticket is "DR-1 tag tag".
func (r *launchRig) snapshot(age time.Duration, tickets ...string) {
	r.t.Helper()
	snap := batchSnapshot{At: r.now.Add(-age)}
	for _, line := range tickets {
		f := strings.Fields(line)
		snap.Tickets = append(snap.Tickets, clickupTicket{ID: "x" + f[0], CustomID: f[0], Name: "Title of " + f[0], Priority: "high", Tags: f[1:], Creator: "Bob B"})
	}
	data, err := json.Marshal(snap)
	if err != nil {
		r.t.Fatal(err)
	}
	batchTestWrite(r.t, batchSnapshotPath(), string(data))
}

func (r *launchRig) check(l batchLaunch, action, notice string) {
	r.t.Helper()
	if l.Action != action || l.Notice != notice {
		r.t.Errorf("launch = %s %q, want %s %q (err %v)", l.Action, l.Notice, action, notice, l.Err)
	}
}

func TestDecideLaunch(t *testing.T) {
	old := func(r *launchRig) time.Time { return r.now.Add(-time.Hour) }
	live := func(id, tmux string) Session { return Session{SessionID: id, Tmux: tmux + ":0.0", CWD: "/x"} }
	started := func(r *launchRig, stage batchStage, sid string, tickets ...batchTicket) ticketBatch {
		return ticketBatch{Stage: stage, Tmux: "a", SessionID: sid, CWD: "/x", ClaimedAt: old(r), Tickets: tickets}
	}
	for name, c := range map[string]struct {
		setup          func(r *launchRig)
		prompt         string
		alone          bool
		action, notice string
		tmux           string   // of joined and already
		send           string   // the prompt of a start
		after          []string // "b1 stage tickets"
		messages       int
	}{
		"routing off":      {setup: func(r *launchRig) { r.cfg.Routing = false }, prompt: "DR-1", action: "asis"},
		"no pickup":        {prompt: "why is DR-1 blocked?", action: "asis"},
		"another dir":      {setup: func(r *launchRig) { r.cfg.Dir = "/elsewhere" }, prompt: "DR-1", action: "asis"},
		"no session list":  {setup: func(r *launchRig) { r.liveErr = errors.New("ps") }, prompt: "DR-1", action: "asis"},
		"alone, unfiled":   {prompt: "DR-1", alone: true, action: "start", notice: "started DR-1", send: "/pickup-next-ticket DR-1", after: []string{"b1 starting DR-1+"}},
		"alone, held name": {setup: func(r *launchRig) { r.live = []Session{live("s1", "DR-1-x")} }, prompt: "DR-1", alone: true, action: "refuse", notice: "DR-1 is already in DR-1-x"},
		"alone, live": {setup: func(r *launchRig) {
			r.seed(started(r, batchWorking, "s1", joined("DR-1")))
			r.live = []Session{live("s1", "new")}
		}, prompt: "DR-1", alone: true, action: "refuse", notice: "DR-1 is already in new", after: []string{"b1 working DR-1+"}},
		"alone, fresh claim": {setup: func(r *launchRig) {
			r.seed(ticketBatch{Stage: batchStarting, Tmux: "a", ClaimedAt: r.now, Tickets: []batchTicket{joined("DR-1")}})
		}, prompt: "DR-1", alone: true, action: "refuse", notice: "DR-1 is already in a", after: []string{"b1 starting DR-1+"}},
		"alone, waiting with others": {setup: func(r *launchRig) {
			r.seed(ticketBatch{Stage: batchWaiting, Tickets: []batchTicket{filed("DR-1"), filed("DR-2")}})
		}, prompt: "DR-1 ", alone: true, action: "start", notice: "started DR-1", send: "/pickup-next-ticket DR-1", after: []string{"b1 waiting DR-2", "b2 starting DR-1+"}},
		"alone, waiting by itself": {setup: func(r *launchRig) {
			r.seed(ticketBatch{Stage: batchWaiting, Tickets: []batchTicket{filed("DR-1")}})
		}, prompt: "DR-1", alone: true, action: "start", notice: "started DR-1", send: "/pickup-next-ticket DR-1", after: []string{"b1 starting DR-1+"}},
		"alone, filed in a live batch but not joined": {setup: func(r *launchRig) {
			r.seed(started(r, batchWorking, "s1", joined("DR-2"), filed("DR-1")))
			r.live = []Session{live("s1", "a")}
		}, prompt: "DR-1", alone: true, action: "start", notice: "started DR-1", send: "/pickup-next-ticket DR-1", after: []string{"b1 working DR-2+", "b2 starting DR-1+"}},
		"review, live": {setup: func(r *launchRig) {
			r.seed(started(r, batchReview, "s1", joined("DR-1")))
			r.live = []Session{live("s1", "a")}
		}, prompt: "DR-1", action: "refuse", notice: "DR-1 is in review in a", after: []string{"b1 review DR-1+"}},
		"review, dead, session id": {setup: func(r *launchRig) { r.seed(started(r, batchReview, "s1", joined("DR-1"), joined("DR-2"))) },
			prompt: "DR-2", action: "resume", notice: "resumed the DR-1 session", after: []string{"b1 review DR-1+ DR-2+"}},
		"review, dead, a new ticket": {setup: func(r *launchRig) { r.seed(started(r, batchReview, "s1", joined("DR-1"))) },
			prompt: "DR-1 DR-2", action: "refuse", notice: "b1 is in review", after: []string{"b1 review DR-1+"}},
		"review, dead, no session id": {setup: func(r *launchRig) { r.seed(started(r, batchReview, "", joined("DR-1"))) },
			prompt: "DR-1", action: "start", notice: "started DR-1", send: "/pickup-next-ticket DR-1", after: []string{"b1 review DR-1+"}},
		"working, dead, session id": {setup: func(r *launchRig) { r.seed(started(r, batchWorking, "s1", joined("DR-1"))) },
			prompt: "DR-1", action: "resume", notice: "resumed the DR-1 session", after: []string{"b1 working DR-1+"}},
		"resume joins the named ticket": {setup: func(r *launchRig) {
			r.seed(started(r, batchWorking, "s1", joined("DR-1"), filed("DR-2"), filed("DR-3")))
		},
			prompt: "DR-2", action: "resume", notice: "resumed the DR-1 session", after: []string{"b1 working DR-1+ DR-2+ DR-3"}, messages: 1},
		"starting, old claim": {setup: func(r *launchRig) { r.seed(started(r, batchStarting, "", joined("DR-1"), joined("DR-2"))) },
			prompt: "DR-1", action: "start", notice: "started 2 tickets", send: "/pickup-next-ticket DR-1 DR-2", after: []string{"b1 starting DR-1+ DR-2+"}},
		"started tickets have left the backlog": {setup: func(r *launchRig) {
			r.snapshot(0, "DR-9")
			r.seed(started(r, batchWorking, "", joined("DR-1"), joined("DR-2"), filed("DR-3")))
		}, prompt: "DR-1", action: "start", notice: "started 2 tickets", send: "/pickup-next-ticket DR-1 DR-2", after: []string{"b1 starting DR-1+ DR-2+", "b2 waiting DR-3"}},
		"live, joined": {setup: func(r *launchRig) {
			r.seed(started(r, batchWorking, "s1", joined("DR-0"), joined("DR-1")))
			r.live = []Session{live("s1", "renamed")}
		}, prompt: "DR-1", action: "already", notice: "DR-1 is already in the DR-0 session", tmux: "renamed", after: []string{"b1 working DR-0+ DR-1+"}},
		"live, not joined": {setup: func(r *launchRig) {
			r.seed(started(r, batchWorking, "", joined("DR-0"), filed("DR-1")))
			r.live = []Session{live("s1", "a")}
		}, prompt: "DR-1\n", action: "joined", notice: "DR-1 joined the DR-0 session", tmux: "a", after: []string{"b1 working DR-0+ DR-1+"}, messages: 1},
		"live, an unfiled ticket beside a joined one": {setup: func(r *launchRig) {
			r.seed(started(r, batchWorking, "s1", joined("DR-0")))
			r.live = []Session{live("s1", "a")}
		}, prompt: "DR-0 DR-1 DR-2", action: "joined", notice: "DR-1, DR-2 joined the DR-0 session", tmux: "a", after: []string{"b1 working DR-0+ DR-1+ DR-2+"}, messages: 1},
		// A name says nothing about the session of a started batch.
		"dead, another session has the first ticket's name": {setup: func(r *launchRig) {
			r.seed(started(r, batchWorking, "", joined("DR-0"), joined("DR-1")))
			r.live = []Session{live("s9", "DR-0-look")}
		}, prompt: "DR-1", action: "refuse", notice: "DR-0 is already in DR-0-look", after: []string{"b1 working DR-0+ DR-1+"}},
		"resume, another session has the named ticket": {setup: func(r *launchRig) {
			r.seed(started(r, batchWorking, "s1", joined("DR-1"), joined("DR-2")))
			r.live = []Session{live("s9", "DR-2-look")}
		}, prompt: "DR-2", action: "refuse", notice: "DR-2 is already in DR-2-look", after: []string{"b1 working DR-1+ DR-2+"}},
		"resume, another session has a joined ticket": {setup: func(r *launchRig) {
			r.seed(started(r, batchWorking, "s1", joined("DR-1"), joined("DR-2")))
			r.live = []Session{live("s9", "DR-2-look")}
		}, prompt: "DR-1", action: "refuse", notice: "DR-2 is already in DR-2-look", after: []string{"b1 working DR-1+ DR-2+"}},
		"resume, another session has the unfiled ticket": {setup: func(r *launchRig) {
			r.seed(started(r, batchWorking, "s1", joined("DR-1"), joined("DR-2")))
			r.live = []Session{live("s9", "DR-9-look")}
		}, prompt: "DR-1 DR-9", action: "refuse", notice: "DR-9 is already in DR-9-look", after: []string{"b1 working DR-1+ DR-2+"}},
		"restart, another session has a joined ticket": {setup: func(r *launchRig) {
			r.seed(started(r, batchWorking, "", joined("DR-1"), joined("DR-2")))
			r.live = []Session{live("s9", "DR-2-look")}
		}, prompt: "DR-1", action: "refuse", notice: "DR-2 is already in DR-2-look", after: []string{"b1 working DR-1+ DR-2+"}},
		// The session does not work on a ticket that was filed and never joined.
		"resume, another session has a ticket that is not joined": {setup: func(r *launchRig) {
			r.seed(started(r, batchWorking, "s1", joined("DR-1"), filed("DR-2")))
			r.live = []Session{live("s9", "DR-2-look")}
		}, prompt: "DR-1", action: "resume", notice: "resumed the DR-1 session", after: []string{"b1 working DR-1+ DR-2"}},
		"alone, another session has the ticket of a dead batch": {setup: func(r *launchRig) {
			r.seed(started(r, batchWorking, "s1", joined("DR-1"), joined("DR-2")))
			r.live = []Session{live("s9", "DR-2-look")}
		}, prompt: "DR-2", alone: true, action: "refuse", notice: "DR-2 is already in DR-2-look", after: []string{"b1 working DR-1+ DR-2+"}},
		"alone, in review": {setup: func(r *launchRig) { r.seed(started(r, batchReview, "s1", joined("DR-1"), joined("DR-2"))) },
			prompt: "DR-1", alone: true, action: "refuse", notice: "DR-1 is in review", after: []string{"b1 review DR-1+ DR-2+"}},
		"alone, in review with a PR": {setup: func(r *launchRig) {
			b := started(r, batchReview, "s1", joined("DR-1"))
			b.PR = 5
			r.seed(b)
		}, prompt: "DR-1", alone: true, action: "refuse", notice: "DR-1 is in review in PR 5", after: []string{"b1 review DR-1+"}},
		"conversation gone": {setup: func(r *launchRig) { r.seed(started(r, batchWorking, "gone", joined("DR-1"), joined("DR-2"))) },
			prompt: "DR-2", action: "start", notice: "started 2 tickets", send: "/pickup-next-ticket DR-2 DR-1", after: []string{"b1 starting DR-1+ DR-2+"}},
		"conversation gone, in review": {setup: func(r *launchRig) { r.seed(started(r, batchReview, "gone", joined("DR-1"))) },
			prompt: "DR-1", action: "start", notice: "started DR-1", send: "/pickup-next-ticket DR-1", after: []string{"b1 review DR-1+"}},
		"joined, extra text": {setup: func(r *launchRig) {
			r.seed(started(r, batchWorking, "s1", joined("DR-1"), filed("DR-2")))
			r.live = []Session{live("s1", "a")}
		}, prompt: "/pickup-next-ticket DR-2\nrules", action: "joined", notice: "DR-2 joined the DR-1 session; extra text not passed on", tmux: "a", after: []string{"b1 working DR-1+ DR-2+"}, messages: 1},
		"already, extra text": {setup: func(r *launchRig) {
			r.seed(started(r, batchWorking, "s1", joined("DR-1")))
			r.live = []Session{live("s1", "a")}
		}, prompt: "/pickup-next-ticket DR-1 rules", action: "already", notice: "DR-1 is already in the DR-1 session; extra text not passed on", tmux: "a", after: []string{"b1 working DR-1+"}},
		"resume, extra text": {setup: func(r *launchRig) { r.seed(started(r, batchWorking, "s1", joined("DR-1"))) },
			prompt: "New worktree.\n/pickup-next-ticket DR-1\nrules", action: "resume", notice: "resumed the DR-1 session; extra text not passed on", after: []string{"b1 working DR-1+"}},
		"live, but another session has the ticket": {setup: func(r *launchRig) {
			r.seed(started(r, batchWorking, "s1", joined("DR-0"), filed("DR-1")))
			r.live = []Session{live("s1", "a"), live("s2", "DR-1-x")}
		}, prompt: "DR-1", action: "refuse", notice: "DR-1 is already in DR-1-x", after: []string{"b1 working DR-0+ DR-1"}},
		"live outside tmux": {setup: func(r *launchRig) {
			r.seed(started(r, batchWorking, "s1", joined("DR-1")))
			r.live = []Session{{SessionID: "s1"}}
		}, prompt: "DR-1", action: "refuse", notice: "DR-1 is already in a session outside tmux", after: []string{"b1 working DR-1+"}},
		"fresh claim": {setup: func(r *launchRig) {
			r.seed(ticketBatch{Stage: batchStarting, Tmux: "a", ClaimedAt: r.now, Tickets: []batchTicket{joined("DR-0"), filed("DR-1")}})
			r.live = []Session{live("s1", "DR-0-x")} // a namesake cannot take it over
		}, prompt: "DR-1", action: "joined", notice: "DR-1 joined the DR-0 session", tmux: "a", after: []string{"b1 starting DR-0+ DR-1+"}, messages: 1},
		"waiting": {setup: func(r *launchRig) {
			r.seed(ticketBatch{Stage: batchWaiting, Tickets: []batchTicket{filed("DR-1"), filed("DR-2")}})
		}, prompt: "New worktree.\n\n/pickup-next-ticket DR-2\nmore text", action: "start", notice: "started 2 tickets", send: "/pickup-next-ticket DR-2 DR-1\nmore text", after: []string{"b1 starting DR-1+ DR-2+"}},
		"waiting, held by name": {setup: func(r *launchRig) {
			r.seed(ticketBatch{Stage: batchWaiting, Tickets: []batchTicket{filed("DR-1"), filed("DR-2")}})
			r.live = []Session{live("s2", "DR-2-x")}
		}, prompt: "DR-2", action: "already", notice: "DR-2 is already in the DR-2 session", tmux: "DR-2-x", after: []string{"b1 working DR-1 DR-2+"}},
		"waiting, an unnamed member is held": {setup: func(r *launchRig) {
			r.seed(ticketBatch{Stage: batchWaiting, Area: "x", Tickets: []batchTicket{filed("DR-1"), filed("DR-2")}})
			r.live = []Session{live("s2", "DR-2-x")}
		}, prompt: "DR-1", action: "start", notice: "started DR-1", send: "/pickup-next-ticket DR-1", after: []string{"b1 starting DR-1+", "b2 waiting DR-2"}},
		"not filed, held": {setup: func(r *launchRig) { r.live = []Session{live("s1", "DR-1-x")} },
			prompt: "DR-1", action: "already", notice: "DR-1 is already in DR-1-x", tmux: "DR-1-x", after: []string{"b1 working DR-1+"}},
		"not filed": {prompt: "DR-1", action: "start", notice: "started DR-1", send: "/pickup-next-ticket DR-1", after: []string{"b1 starting DR-1+"}},
		"not filed, two held by two": {setup: func(r *launchRig) { r.live = []Session{live("s1", "DR-1-x"), live("s2", "DR-2-x")} },
			prompt: "DR-1 DR-2", action: "refuse", notice: "DR-2 is already in DR-2-x"},
		"two waiting batches": {setup: func(r *launchRig) {
			r.seed(ticketBatch{Stage: batchWaiting, Tickets: []batchTicket{filed("DR-1")}}, ticketBatch{Stage: batchWaiting, Tickets: []batchTicket{filed("DR-2"), {ID: "DR-3", Tags: []string{"parked"}}}})
		}, prompt: "DR-2 DR-1 DR-4", action: "start", notice: "started 3 tickets", send: "/pickup-next-ticket DR-2 DR-1 DR-4", after: []string{"b1 done ", "b2 starting DR-2+ DR-4+ DR-1+", "b3 waiting DR-3"}},
		"named ones first": {setup: func(r *launchRig) {
			r.seed(ticketBatch{Stage: batchWaiting, Tickets: []batchTicket{filed("DR-1"), filed("DR-2"), filed("DR-3"), filed("DR-4")}})
		}, prompt: "DR-4 DR-9 DR-2", action: "start", notice: "started 5 tickets", send: "/pickup-next-ticket DR-4 DR-9 DR-2 DR-1 DR-3", after: []string{"b1 starting DR-1+ DR-2+ DR-3+ DR-4+ DR-9+"}},
		"alone, named order": {setup: func(r *launchRig) {
			r.seed(ticketBatch{Stage: batchWaiting, Tickets: []batchTicket{filed("DR-1"), filed("DR-2")}})
		}, prompt: "DR-2 DR-1", alone: true, action: "start", notice: "started 2 tickets", send: "/pickup-next-ticket DR-2 DR-1", after: []string{"b1 starting DR-1+ DR-2+"}},
		"review, named first": {setup: func(r *launchRig) {
			r.seed(ticketBatch{Stage: batchReview, PR: 5, Tickets: []batchTicket{joined("DR-1"), joined("DR-2")}})
		}, prompt: "DR-2", action: "start", notice: "started 2 tickets", send: "/pickup-next-ticket DR-2 DR-1", after: []string{"b1 review DR-1+ DR-2+"}},
		"a waiting and a started batch": {setup: func(r *launchRig) {
			r.seed(ticketBatch{Stage: batchWaiting, Tickets: []batchTicket{filed("DR-1")}}, started(r, batchWorking, "s1", joined("DR-2")))
		}, prompt: "DR-1 DR-2", action: "refuse", notice: "the tickets are in different batches: b1, b2", after: []string{"b1 waiting DR-1", "b2 working DR-2+"}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newLaunchRig(t)
			if c.setup != nil {
				c.setup(r)
			}
			req := batchLaunchRequest{CWD: r.cfg.Dir, Name: "work", Prompt: c.prompt, Alone: c.alone, Preset: "P"}
			if name == "another dir" {
				req.CWD = t.TempDir()
			}
			l := decideLaunch(r.store, r.cfg, r.sessions, req)
			r.check(l, c.action, c.notice)
			if l.Tmux != c.tmux {
				t.Errorf("tmux = %q, want %q", l.Tmux, c.tmux)
			}
			if c.action == "asis" && !reflect.DeepEqual(l.Request, req) {
				t.Errorf("asis changed the request: %+v", l.Request)
			}
			if c.action == "start" && l.Request.Prompt != c.send {
				t.Errorf("prompt = %q, want %q", l.Request.Prompt, c.send)
			}
			after := batchTestLoad(t, r.store)
			var got []string
			for i := range after.Batches {
				b := &after.Batches[i]
				got = append(got, b.ID+" "+string(b.Stage)+" "+ticketsOf(*b))
			}
			if !slices.Equal(got, c.after) {
				t.Errorf("ledger = %q, want %q", got, c.after)
			}
			if len(after.Outbox) != c.messages {
				t.Errorf("outbox = %+v, want %d", after.Outbox, c.messages)
			}
			if c.action == "start" || c.action == "resume" {
				b := after.batchByID(l.BatchID)
				if b == nil || !b.ClaimedAt.Equal(r.now) || b.Tmux == "" || b.Tmux == "a" {
					t.Fatalf("claim = %+v", b)
				}
				if c.action == "start" && (b.Tmux != MakeTmuxName(req.CWD, l.Suffix, "work") || b.SessionID != "") {
					t.Errorf("claim = %+v, suffix %q", b, l.Suffix)
				}
			}
		})
	}
}

// The one waiting batch is claimed by one of two launches, each with its own
// store, as the server and the CLI have.
func TestTwoLaunchesOneSession(t *testing.T) {
	for range 20 {
		r := newLaunchRig(t)
		r.seed(ticketBatch{Stage: batchWaiting, Tickets: []batchTicket{filed("DR-1"), filed("DR-2")}})
		var got [2]batchLaunch
		var wg sync.WaitGroup
		for i, prompt := range []string{"DR-1", "DR-2"} {
			wg.Go(func() {
				store := &batchStore{path: r.store.path}
				got[i] = decideLaunch(store, r.cfg, r.sessions, r.req(prompt))
			})
		}
		wg.Wait()
		first, second, prompt := got[0], got[1], "/pickup-next-ticket DR-1 DR-2"
		if first.Action != "start" {
			first, second, prompt = second, first, "/pickup-next-ticket DR-2 DR-1"
		}
		if first.Action != "start" || first.Request.Prompt != prompt || second.Action != "already" {
			t.Fatalf("launches = %+v, %+v", first, second)
		}
		if want := MakeTmuxName(r.cfg.Dir, first.Suffix, "work"); second.Tmux != want {
			t.Fatalf("second tmux = %q, want %q", second.Tmux, want)
		}
	}
}

// Two launches read their session lists before the lock. The second finds a
// batch that became working after its list was read.
func TestLaunchAfterStaleSessionList(t *testing.T) {
	r := newLaunchRig(t)
	first := r.launch("DR-1")
	if err := finishLaunch(r.store, first, "work-1", nil); err != nil {
		t.Fatal(err)
	}
	r.want("b1", batchWorking, "DR-1+")
	r.check(r.launch("DR-1"), "already", "DR-1 is already in the DR-1 session")
	r.now = r.now.Add(3 * time.Minute)
	r.check(r.launch("DR-1"), "start", "started DR-1")
}

func TestResumeOnceAndRestore(t *testing.T) {
	r := newLaunchRig(t)
	claimed := r.now.Add(-time.Hour)
	r.seed(ticketBatch{Stage: batchReview, Tmux: "a", SessionID: "s1", CWD: "/repo/x", PR: 5, ClaimedAt: claimed, Tickets: []batchTicket{joined("DR-1")}})
	first := r.launch("DR-1")
	r.check(first, "resume", "resumed the DR-1 session")
	if b := r.batch("b1"); b.Tmux != "x-s1" || b.SessionID != "s1" {
		t.Errorf("claim = %+v", b)
	}
	r.check(r.launch("DR-1"), "refuse", "DR-1 is in review in x-s1")
	if err := finishLaunch(r.store, first, "", errors.New("tmux")); err != nil {
		t.Fatal(err)
	}
	if b := r.want("b1", batchReview, "DR-1+"); b.Tmux != "a" || !b.ClaimedAt.Equal(claimed) || b.PR != 5 {
		t.Errorf("restored = %+v", b)
	}
	r.check(r.launch("DR-1"), "resume", "resumed the DR-1 session")
}

// A resumed session shows up before its session id does. The id stays, so the
// batch can be resumed again.
func TestLaunchKeepsSessionID(t *testing.T) {
	r := newLaunchRig(t)
	r.seed(ticketBatch{Stage: batchWorking, Tmux: "a", SessionID: "s1", Tool: toolGrok, CWD: "/repo", Tickets: []batchTicket{joined("DR-1")}})
	r.live = []Session{{Tmux: "a:0.0", CWD: "/"}}
	r.check(r.launch("DR-1"), "already", "DR-1 is already in the DR-1 session")
	if b := r.batch("b1"); b.SessionID != "s1" || b.Tool != toolGrok || b.CWD != "/repo" {
		t.Errorf("batch = %+v", b)
	}
}

func TestSpawnedToast(t *testing.T) {
	for notice, want := range map[string][2]string{
		"":                             {"ok → a (running in background)\n", "spawned a in background"},
		"DR-2 joined the DR-1 session": {"ok → a (DR-2 joined the DR-1 session)\n", "DR-2 joined the DR-1 session"},
	} {
		c := &actCtx{spawnedTmux: "a"}
		out := captureStdout(t, func() { c.printSpawned("a", notice, nil) })
		if out != want[0] || c.spawnedToast() != want[1] || !c.spawnedBackground {
			t.Errorf("%q: line %q, toast %q", notice, out, c.spawnedToast())
		}
	}
}

// The interactive screen says what the CLI says on stderr.
func TestSpawnedToastWarns(t *testing.T) {
	c := &actCtx{spawnedTmux: "a"}
	out := captureStdout(t, func() { c.printSpawned("a", "started DR-1", errors.New("batch ledger: x")) })
	if want := "ok → a (started DR-1; ticket batches: batch ledger: x)\n"; out != want {
		t.Errorf("line = %q, want %q", out, want)
	}
	if want := "started DR-1; ticket batches: batch ledger: x"; c.spawnedToast() != want {
		t.Errorf("toast = %q, want %q", c.spawnedToast(), want)
	}
	c.printSpawned("a", "", errors.New("x"))
	if want := "spawned a in background; ticket batches: x"; c.spawnedToast() != want {
		t.Errorf("toast = %q, want %q", c.spawnedToast(), want)
	}
}

// The tmux session outlives claude and keeps its name. It may be a person's
// shell, so the next resume takes another name.
func TestResumeAfterResumedSessionDied(t *testing.T) {
	r := newLaunchRig(t)
	t.Setenv("XDG_STATE_HOME", "")
	pinSpawnSize(t, 0, 0)
	tmuxLog := installFakeTmux(t)
	taken := map[string]bool{}
	old := batchTmuxExists
	batchTmuxExists = func(name string) bool { return taken[name] }
	t.Cleanup(func() { batchTmuxExists = old })
	r.seed(ticketBatch{Stage: batchWorking, Tmux: "a", SessionID: "s1", CWD: "/repo", Tickets: []batchTicket{joined("DR-1")}})
	s := r.server(nil)
	s.batches.resume = nil // the real one, on the fake tmux

	var names []string
	for range 3 {
		got := r.post(s, map[string]any{"cwd": r.cfg.Dir, "prompt": "DR-1"})
		if !got.OK || got.Notice != "resumed the DR-1 session" || taken[got.Tmux] {
			t.Fatalf("answer = %+v, taken %v", got, taken)
		}
		if b := r.want("b1", batchWorking, "DR-1+"); b.Tmux != got.Tmux || b.SessionID != "s1" {
			t.Errorf("batch = %+v", b)
		}
		taken[got.Tmux] = true
		names = append(names, got.Tmux)
		r.now = r.now.Add(time.Hour) // it died
	}
	if names[0] != "repo-s1" || !strings.HasPrefix(names[1], "repo-") {
		t.Errorf("names = %q", names)
	}
	data, err := os.ReadFile(tmuxLog)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if strings.Count(string(data), "<new-session><-d><-s><"+name+">") != 1 {
			t.Errorf("no new session %q in\n%s", name, data)
		}
	}
	if strings.Contains(string(data), "kill") {
		t.Errorf("killed a session:\n%s", data)
	}
}

// The name that is claimed is the one the resume will use, taken or not.
func TestResumeClaimsFreeName(t *testing.T) {
	r := newLaunchRig(t)
	old := batchTmuxExists
	batchTmuxExists = func(name string) bool { return name == "repo-s1" }
	t.Cleanup(func() { batchTmuxExists = old })
	r.seed(ticketBatch{Stage: batchWorking, Tmux: "a", SessionID: "s1", CWD: "/repo", Tickets: []batchTicket{joined("DR-1")}})
	l := r.launch("DR-1")
	claimed := r.batch("b1").Tmux
	if claimed == "repo-s1" || !strings.HasPrefix(claimed, "repo-") {
		t.Errorf("claimed %q", claimed)
	}
	d := batchDeps{store: *r.store, resume: func(_, _, _, tmux string) (string, error) { return tmux, nil }}
	if tmux, err, logged := d.run(l, nil); tmux != claimed || err != nil || logged != nil {
		t.Errorf("run = %q, %v, %v, want %q", tmux, err, logged, claimed)
	}
}

func TestConversationGone(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	batchTestWrite(t, filepath.Join(home, ".claude", "projects", "p", "here-1.jsonl"), "{}\n")
	grokSummaryFixture(t, home, "/repo", "here-2", "{}")
	for _, c := range []struct {
		tool, sid string
		want      bool
	}{
		{"", "here-1", false}, {"", "here-2", true}, {toolGrok, "here-2", false}, {toolGrok, "here-1", true},
		{"other", "x", false}, {"", "../*", false}, // the resume says what is wrong
	} {
		if got := conversationGone(c.tool, c.sid, "/repo"); got != c.want {
			t.Errorf("conversationGone(%q, %q) = %v", c.tool, c.sid, got)
		}
	}
}

// Only a conversation that is known not to exist is gone. A symlink to itself
// cannot be read by anyone, root included.
func TestConversationUnreadable(t *testing.T) {
	loop := func(path string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Base(path), path); err != nil {
			t.Fatal(err)
		}
	}
	for path, tool := range map[string]string{
		".claude/projects":                       "",
		".claude/projects/p":                     "",
		".claude/projects/p/s1.jsonl":            "",
		".grok/sessions":                         toolGrok,
		".grok/sessions/%2Frepo":                 toolGrok,
		".grok/sessions/%2Frepo/s1/summary.json": toolGrok,
	} {
		home := t.TempDir()
		t.Setenv("HOME", home)
		if !conversationGone(tool, "s1", "/repo") {
			t.Errorf("%s: an empty home has the conversation", path)
		}
		loop(filepath.Join(home, path))
		if conversationGone(tool, "s1", "/repo") {
			t.Errorf("%s: unreadable counts as gone", path)
		}
	}
	// A plain file beside the project directories says nothing.
	home := t.TempDir()
	t.Setenv("HOME", home)
	batchTestWrite(t, filepath.Join(home, ".claude", "projects", "notes"), "x")
	if !conversationGone("", "s1", "/repo") {
		t.Error("a plain file hides that the conversation is gone")
	}
}

func TestTmuxHasSessionIsExact(t *testing.T) {
	log := installFakeTmux(t)
	if !tmuxHasSession("repo-s1") {
		t.Error("no session")
	}
	data, err := os.ReadFile(log)
	if want := "<has-session><-t><=repo-s1>\n"; err != nil || string(data) != want {
		t.Errorf("tmux argv = %q, %v, want %q", data, err, want)
	}
}

// A ticket that leaves while the start is on its way stays where it went.
func TestFailedRestartAfterLeave(t *testing.T) {
	r := newLaunchRig(t)
	r.seed(ticketBatch{Stage: batchReview, Tmux: "a", SessionID: "gone", Tickets: []batchTicket{joined("DR-1"), joined("DR-2"), filed("DR-3")}})
	l := r.launch("DR-1")
	r.check(l, "start", "started 3 tickets")
	r.ok("leave", "DR-2", "--reason", "unrelated")
	if err := finishLaunch(r.store, l, "", errors.New("tmux")); err != nil {
		t.Fatal(err)
	}
	if b := r.want("b1", batchReview, "DR-1+ DR-3"); b.Tmux != "a" || b.SessionID != "gone" || !b.ClaimedAt.IsZero() {
		t.Errorf("batch = %+v", b)
	}
	r.want("b2", batchWaiting, "DR-2")
}

// The findings in a handover note exist nowhere else.
func TestFailedStartKeepsHandoverNote(t *testing.T) {
	r := newLaunchRig(t)
	r.seed(
		ticketBatch{Stage: batchWaiting, Tickets: []batchTicket{filed("DR-1")}},
		ticketBatch{Stage: batchWorking, Tmux: "o", Tickets: []batchTicket{joined("DR-2")}},
		ticketBatch{Stage: batchWaiting, Tickets: []batchTicket{{ID: "DR-3", Tags: []string{"parked"}}}},
	)
	l := r.launch("DR-1")
	r.ok("handover", "b2", "--to", "b1", "--note", "see batch show b1")
	r.ok("move", "DR-3", "--to", "b1")
	if len(r.outbox()) != 2 {
		t.Fatalf("outbox = %+v", r.outbox())
	}
	if err := finishLaunch(r.store, l, "", errors.New("tmux")); err != nil {
		t.Fatal(err)
	}
	// The next start has all tickets in its prompt.
	if out := r.outbox(); len(out) != 0 {
		t.Errorf("outbox = %+v", out)
	}
	r.wantNotes("b1", "b2: see batch show b1")
	// The ticket it came with is blocked now: the note goes with it.
	batchTestUpdate(t, r.store, func(l *batchLedger) error { l.batchByID("b1").Tickets[1].Tags = []string{"blocked"}; return nil })
	r.launch("DR-1")
	r.want("b4", batchWaiting, "DR-2 DR-3")
	r.wantNotes("b4", "b2: see batch show b1")
}

// begin takes over a dead batch under the same rule as a launch.
func TestBatchBeginDeadBatchWithNamesake(t *testing.T) {
	r := newLaunchRig(t)
	r.seed(ticketBatch{Stage: batchWorking, Tmux: "a", SessionID: "s1", Tickets: []batchTicket{joined("DR-1"), joined("DR-2"), joined("DR-3"), filed("DR-4")}})
	r.live = []Session{{SessionID: "s9", Tmux: "DR-3-look:0.0"}}
	r.refused(1, "DR-2 is in b1 (working), held by the live session DR-3-look", "begin", "DR-2", "--tmux", "c")
	if b := r.batch("b1"); b.Tmux != "a" || b.SessionID != "s1" {
		t.Errorf("batch = %+v", b)
	}
	// Its own session and a ticket that never joined do not count.
	r.live = []Session{{SessionID: "s9", Tmux: "DR-3-look:0.0"}, {SessionID: "s8", Tmux: "DR-4-look:0.0"}}
	r.ok("begin", "DR-2", "--tmux", "DR-3-look")
}

func TestBatchStageKeepsModelOfLeftTickets(t *testing.T) {
	r := newLaunchRig(t)
	r.seed(ticketBatch{Stage: batchWorking, Tmux: "a", Model: "Opus", Tickets: []batchTicket{joined("DR-1"), filed("DR-2")}})
	r.ok("stage", "b1", "review", "--tickets", "DR-1")
	if b := r.want("b2", batchWaiting, "DR-2"); b.Model != "Opus" {
		t.Errorf("left = %+v", b)
	}
}

// A waiting batch that is recorded to a session named after one of its tickets.
func TestLaunchRecordsNamesake(t *testing.T) {
	r := newLaunchRig(t)
	r.seed(ticketBatch{Stage: batchWaiting, Tickets: []batchTicket{filed("DR-1"), filed("DR-2"), filed("DR-3")}})
	r.live = []Session{{SessionID: "s9", Tmux: "DR-1-look:0.0"}}
	r.check(r.launch("DR-1 DR-2"), "joined", "DR-2 joined the DR-1 session")
	r.want("b1", batchWorking, "DR-1+ DR-2+ DR-3")
	if out := r.outbox(); len(out) != 1 || out[0].Text != batchJoinText("b1", "DR-2") {
		t.Errorf("outbox = %+v", out)
	}
}

func TestFailedStartDropsMessages(t *testing.T) {
	r := newLaunchRig(t)
	r.seed(
		ticketBatch{Stage: batchWaiting, Tickets: []batchTicket{filed("DR-1"), {ID: "DR-2", Tags: []string{"parked"}}}},
		ticketBatch{Stage: batchWorking, Tmux: "o", Tickets: []batchTicket{joined("DR-8"), filed("DR-9")}},
	)
	r.live = []Session{{SessionID: "s8", Tmux: "o:0.0"}}
	first := r.launch("DR-1")
	r.check(r.launch("DR-9"), "joined", "DR-9 joined the DR-8 session")
	r.ok("move", "DR-2", "--to", "b1") // while the start is on its way
	if len(r.outbox()) != 2 {
		t.Fatalf("outbox = %+v", r.outbox())
	}
	if err := finishLaunch(r.store, first, "", errors.New("tmux")); err != nil {
		t.Fatal(err)
	}
	r.want("b1", batchWaiting, "DR-1 DR-2")
	if out := r.outbox(); len(out) != 1 || out[0].BatchID != "b2" {
		t.Errorf("outbox = %+v", out)
	}
}

// Two files that cannot be read are one line. spawn.sh takes the first line without the
// prefix as the tmux name.
func TestLaunchErrorsStayOnOneLine(t *testing.T) {
	r := newLaunchRig(t)
	batchTestWrite(t, batchSnapshotPath(), `{`)
	batchTestWrite(t, batchPolicyPath(), `{`)
	d := batchDeps{store: *r.store, config: func() (batchConfig, error) { return r.cfg, nil }}
	l := d.decide(r.sessions, r.req("DR-1"))
	_, err, logged := d.run(l, func(batchLaunchRequest, string) (string, error) { return "a", nil })
	if err != nil || logged == nil || strings.ContainsAny(logged.Error(), "\r\n") {
		t.Fatalf("err = %v, logged = %q", err, logged)
	}
	for _, want := range []string{"batch snapshot", "fleet policy"} {
		if !strings.Contains(logged.Error(), want) {
			t.Errorf("logged = %q, want %q in it", logged, want)
		}
	}
}

// Filed after the snapshot was taken: only its stored tags can tell.
func TestStartKeepsJustFiledTicket(t *testing.T) {
	r := newLaunchRig(t)
	r.snapshot(time.Minute, "DR-1")
	at := func(id string, age time.Duration, tags ...string) batchTicket {
		return batchTicket{ID: id, FiledAt: r.now.Add(-age), Tags: tags}
	}
	r.seed(ticketBatch{Stage: batchWaiting, Model: "Opus", Tickets: []batchTicket{filed("DR-1"), at("DR-2", 0), at("DR-3", 0, "parked"), at("DR-4", time.Hour)}})
	r.launch("DR-1")
	r.want("b1", batchStarting, "DR-1+ DR-2+")
	// M2: the stored model goes with the tickets.
	if b := r.want("b2", batchWaiting, "DR-3 DR-4"); b.Model != "Opus" {
		t.Errorf("left behind = %+v", b)
	}
	r.ok("begin", "DR-5", "--tmux", "z")
	if b := r.batch("b3"); !b.Tickets[0].FiledAt.Equal(r.now) {
		t.Errorf("begin: filed at %v", b.Tickets[0].FiledAt)
	}
}

func TestResumeTmuxName(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	// The picker takes the directory from the start of the conversation.
	batchTestWrite(t, filepath.Join(home, ".claude", "projects", "p", "moved-12.jsonl"), `{"cwd":"/w/first"}`+"\n"+`{"cwd":"/w/repo/.claude/worktrees/DR-1"}`+"\n")
	for _, c := range [][4]string{
		{"", "abcdef12", "/w/repo", "repo-abcdef"},
		{"", "abcdef12", "/w/repo/.claude/worktrees/DR-1", "DR-1-abcdef"},
		{"", "moved-12", "/w/repo/.claude/worktrees/DR-1", "first-moved-"},
		{"", "../*", "/w/repo", "repo-../*"}, // the resume says what is wrong
		{toolGrok, "abcdef12", "/w/repo/.claude/worktrees/DR-1", "DR-1-abcdef"},
	} {
		if got := resumeTmuxName(c[0], c[1], c[2]); got != c[3] {
			t.Errorf("resumeTmuxName(%q) = %q", c, got)
		}
	}
}

func TestStartLeavesIneligibleBehind(t *testing.T) {
	r := newLaunchRig(t)
	seed := func() {
		_ = os.Remove(r.store.path)
		r.seed(ticketBatch{Stage: batchWaiting, Area: "x: y", Files: []string{"a.ts"}, Tickets: []batchTicket{filed("DR-1"), filed("DR-2"), {ID: "DR-3", Tags: []string{"blocked"}}, filed("DR-4")}})
	}
	seed()
	r.snapshot(time.Minute, "DR-2 blocked", "DR-3")
	if l := r.launch("DR-1"); l.Request.Prompt != "/pickup-next-ticket DR-1 DR-3" {
		t.Errorf("prompt = %q", l.Request.Prompt)
	}
	r.want("b1", batchStarting, "DR-1+ DR-3+")
	if b := r.want("b2", batchWaiting, "DR-2 DR-4"); b.Area != "x: y" || !slices.Equal(b.Files, []string{"a.ts"}) {
		t.Errorf("left behind = %+v", b)
	}

	// An old snapshot: the stored tags decide.
	seed()
	r.snapshot(16*time.Minute, "DR-2 blocked", "DR-3")
	r.launch("DR-1")
	r.want("b1", batchStarting, "DR-1+ DR-2+ DR-4+")
	r.want("b2", batchWaiting, "DR-3")

	// A paused creator. The named ticket starts anyway.
	seed()
	r.snapshot(0, "DR-1", "DR-2", "DR-3", "DR-4")
	batchTestWrite(t, batchPolicyPath(), `{"caps":{"Opus":1},"pausedCreators":["bob b"]}`)
	r.launch("DR-2")
	r.want("b1", batchStarting, "DR-2+")

	// A policy file that does not parse pauses nobody and blocks nothing.
	seed()
	batchTestWrite(t, batchPolicyPath(), `{`)
	if l := r.launch("DR-2"); l.Action != "start" || l.Err == nil {
		t.Errorf("launch = %+v", l)
	}
	r.want("b1", batchStarting, "DR-1+ DR-2+ DR-3+ DR-4+")
}

// batch begin on a waiting batch starts the same tickets as a launch.
func TestBatchBeginLeavesIneligibleBehind(t *testing.T) {
	r := newLaunchRig(t)
	r.seed(
		ticketBatch{Stage: batchWaiting, Tickets: []batchTicket{filed("DR-1"), filed("DR-2"), filed("DR-3")}},
		ticketBatch{Stage: batchWaiting, Tickets: []batchTicket{filed("DR-4"), filed("DR-5")}},
	)
	r.snapshot(0, "DR-2 parked", "DR-3")
	out := r.ok("begin", "DR-1", "--tmux", "a")
	if !strings.Contains(out, "DR-1") || !strings.Contains(out, "DR-3") || strings.Contains(out, "DR-2") {
		t.Errorf("begin printed %q", out)
	}
	r.want("b1", batchWorking, "DR-1+ DR-3+")
	r.want("b3", batchWaiting, "DR-2")
	// A started batch joins the named ticket only.
	r.ok("begin", "DR-1", "DR-4", "--tmux", "a")
	r.want("b1", batchWorking, "DR-1+ DR-3+ DR-4+ DR-5")
}

func TestLaunchStoresTicketsFromSnapshot(t *testing.T) {
	r := newLaunchRig(t)
	r.snapshot(0, "DR-1 cx:low llp")
	r.launch("DR-1")
	want := batchTicket{FiledAt: r.now, ID: "DR-1", TaskID: "xDR-1", Title: "Title of DR-1", Cx: "cx:low", Tags: []string{"cx:low", "llp"}, Priority: "high", Creator: "Bob B", FiledBy: "launch", Joined: true}
	if b := r.batch("b1"); !reflect.DeepEqual(b.Tickets, []batchTicket{want}) {
		t.Errorf("tickets = %+v", b.Tickets)
	}
}

var launchTestPresets = []CommandPreset{
	{"Claude", "claude"},
	{"Fable", "claude --model=fable --effort=high"},
	{"Opus", "claude --model=opus --effort=medium"},
	{"Sonnet", "claude --model=sonnet"},
	{"Grok", "grok -m grok-4.7 --reasoning-effort high"},
	{"Grok (Low)", "grok -m grok-4.7 --reasoning-effort low"},
	{"Codex", "claudex --model=sonnet"},
}

func TestRaiseModel(t *testing.T) {
	cmd := func(bin string, args ...string) batchLaunchRequest {
		return batchLaunchRequest{Cmd: bin, CmdArgs: args}
	}
	preset := func(name string) batchLaunchRequest { return batchLaunchRequest{Preset: name} }
	for _, c := range []struct {
		req   batchLaunchRequest
		model string // stored
		cx    string
		want  batchLaunchRequest
	}{
		{preset("Opus"), "", "cx:high", preset("Fable")},
		{preset("Fable"), "", "cx:low", preset("Fable")},
		{preset("Opus"), "Opus", "cx:high", preset("Opus")},
		{preset("Sonnet"), "", "cx:medium", preset("Opus")},
		{preset("Sonnet"), "", "", preset("Sonnet")},
		{preset("Claude"), "", "cx:high", preset("Claude")}, // its model is not known
		{preset(""), "", "cx:high", preset("")},
		{preset("Grok (Low)"), "", "cx:high", preset("Grok")},
		{preset("Grok (Low)"), "", "cx:medium", preset("Grok (Low)")}, // no preset for it
		{preset("Grok"), "", "cx:low", preset("Grok")},
		{preset("Codex"), "", "cx:high", preset("Codex")},
		{preset("gone"), "", "cx:high", preset("gone")},
		{cmd("claude", "--model", "opus", "--x"), "", "cx:high", cmd("claude", "--model", "fable", "--x")},
		{cmd("claude", "--model=claude-sonnet-4-6"), "", "cx:medium", cmd("claude", "--model=opus")},
		{cmd("claude", "--model=fable"), "", "cx:low", cmd("claude", "--model=fable")},
		{cmd("claude", "--model"), "", "cx:high", cmd("claude", "--model")},
		{cmd("claude"), "", "cx:high", cmd("claude")},
		{cmd("grok", "-m", "grok-4.7", "--reasoning-effort", "low"), "", "cx:high", cmd("grok", "-m", "grok-4.7", "--reasoning-effort", "high")},
		{cmd("grok", "--reasoning-effort=high"), "", "cx:medium", cmd("grok", "--reasoning-effort=high")},
		{cmd("codex", "--model", "sonnet"), "", "cx:high", cmd("codex", "--model", "sonnet")},
	} {
		before := slices.Clone(c.req.CmdArgs)
		b := ticketBatch{Model: c.model, Tickets: []batchTicket{{ID: "DR-1", Cx: "cx:low"}, {ID: "DR-2", Cx: c.cx}}}
		if c.cx == "" {
			b.Tickets = b.Tickets[1:]
		}
		if got := raiseModel(c.req, b.wantedModel(), launchTestPresets); !reflect.DeepEqual(got, c.want) {
			t.Errorf("raiseModel(%+v, %q) = %+v, want %+v", c.req, b.wantedModel(), got, c.want)
		}
		if !slices.Equal(before, c.req.CmdArgs) {
			t.Errorf("raiseModel changed its argument: %q", c.req.CmdArgs)
		}
	}
}

// The tiers come from the snapshot before the model is picked and before two
// batches are merged, even when the snapshot is old.
func TestLaunchFillsTiers(t *testing.T) {
	r := newLaunchRig(t)
	r.snapshot(time.Hour, "DR-1 cx:low", "DR-2 cx:high")
	r.seed(
		ticketBatch{Stage: batchWaiting, Model: "Sonnet", Tickets: []batchTicket{filed("DR-1")}},
		ticketBatch{Stage: batchWaiting, Tickets: []batchTicket{filed("DR-2")}},
	)
	req := r.req("DR-1 DR-2")
	req.Cmd, req.CmdArgs = "claude", []string{"--model", "sonnet"}
	l := decideLaunch(r.store, r.cfg, r.sessions, req)
	if !slices.Equal(l.Request.CmdArgs, []string{"--model", "fable"}) {
		t.Errorf("args = %q", l.Request.CmdArgs)
	}
	if b := r.batch("b1"); b.Model != "Fable" || b.Tickets[1].Cx != "cx:high" {
		t.Errorf("b1 = %+v", b)
	}

	r = newLaunchRig(t)
	r.snapshot(time.Hour, "DR-2 cx:high")
	r.seed(
		ticketBatch{Stage: batchWaiting, Model: "Sonnet", Tickets: []batchTicket{filed("DR-1")}},
		ticketBatch{Stage: batchWaiting, Tickets: []batchTicket{filed("DR-2")}},
	)
	r.ok("begin", "DR-1", "DR-2", "--tmux", "a")
	if b := r.batch("b1"); b.Model != "Fable" {
		t.Errorf("begin: model = %q", b.Model)
	}
}

func TestFailedSpawnReturnsToWaiting(t *testing.T) {
	r := newLaunchRig(t)
	r.seed(ticketBatch{Stage: batchWaiting, Tickets: []batchTicket{filed("DR-1"), filed("DR-2")}})
	l := r.launch("DR-1")
	if err := finishLaunch(r.store, l, "", errors.New("tmux")); err != nil {
		t.Fatal(err)
	}
	if b := r.want("b1", batchWaiting, "DR-1 DR-2"); b.Tmux != "" || !b.ClaimedAt.IsZero() {
		t.Errorf("batch = %+v", b)
	}
	// A late answer of the first launch does not touch the claim of a second.
	r.now = r.now.Add(time.Second)
	r.launch("DR-2")
	if err := finishLaunch(r.store, l, "", errors.New("tmux")); err != nil {
		t.Fatal(err)
	}
	r.want("b1", batchStarting, "DR-1+ DR-2+")
}

// A failed restart of a batch with an open PR keeps it in review.
func TestFailedRestartKeepsReview(t *testing.T) {
	r := newLaunchRig(t)
	r.seed(ticketBatch{Stage: batchReview, Tmux: "a", SessionID: "gone", CWD: "/x", PR: 5, Tickets: []batchTicket{joined("DR-1"), filed("DR-2")}})
	l := r.launch("DR-1")
	r.check(l, "start", "started 2 tickets")
	if err := finishLaunch(r.store, l, "", errors.New("tmux")); err != nil {
		t.Fatal(err)
	}
	if b := r.want("b1", batchReview, "DR-1+ DR-2"); b.Tmux != "a" || b.SessionID != "gone" || b.CWD != "/x" || b.PR != 5 {
		t.Errorf("batch = %+v", b)
	}
}

func TestUnfiledTicketWithLiveSession(t *testing.T) {
	r := newLaunchRig(t)
	r.live = []Session{{SessionID: "s7", Tmux: "DR-7-abc:0.0", CWD: "/x", Tool: toolGrok}}
	s := r.server(func(string, string, string, string) (string, error) {
		t.Error("spawned a session")
		return "", nil
	})
	got := r.post(s, map[string]any{"cwd": r.cfg.Dir, "prompt": "DR-7", "group": 3})
	if !got.OK || got.Tmux != "DR-7-abc" || got.Notice != "DR-7 is already in DR-7-abc" {
		t.Errorf("answer = %+v", got)
	}
	if b := r.want("b1", batchWorking, "DR-7+"); b.Tmux != "DR-7-abc" || b.SessionID != "s7" || b.Tool != toolGrok || b.CWD != "/x" {
		t.Errorf("batch = %+v", b)
	}
}

// server is a server on the rig's ledger, config and sessions.
func (r *launchRig) server(spawn func(cwd, name, command, suffix string) (string, error)) *server {
	return &server{token: "secret", spawn: spawn, collect: r.sessions,
		setGroup: func(string, int) string { r.t.Error("set a group"); return "" },
		groupGo:  func(f func()) { f() },
		batches: batchDeps{store: *r.store, config: func() (batchConfig, error) { return r.cfg, nil },
			resume: func(string, string, string, string) (string, error) { r.t.Error("resumed a session"); return "", nil }}}
}

func (r *launchRig) post(s *server, body map[string]any) actionResult {
	r.t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		r.t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/sessions/new", strings.NewReader(string(data)))
	req.Header.Set("Authorization", "Bearer secret")
	rec := httptest.NewRecorder()
	s.newSession(rec, req)
	return decodeAction(r.t, rec)
}

func TestNewSessionJoinReplaysByRequestID(t *testing.T) {
	r := newLaunchRig(t)
	r.seed(ticketBatch{Stage: batchWorking, Tmux: "a", Tickets: []batchTicket{joined("DR-1"), filed("DR-2")}})
	r.live = []Session{{SessionID: "s1", Tmux: "a:0.0"}}
	s := r.server(func(string, string, string, string) (string, error) {
		t.Error("spawned a session")
		return "", nil
	})
	body := map[string]any{"cwd": r.cfg.Dir, "prompt": "DR-2", "request_id": "launch-0001", "group": 2}
	first, second := r.post(s, body), r.post(s, body)
	if !first.OK || first.Tmux != "a" || first.Notice != "DR-2 joined the DR-1 session" || !reflect.DeepEqual(first, second) {
		t.Errorf("answers = %+v, %+v", first, second)
	}
	if out := r.outbox(); len(out) != 1 || out[0].BatchID != "b1" || out[0].Text != batchJoinText("b1", "DR-2") {
		t.Errorf("outbox = %+v", out)
	}
}

// One launch through the server: the claim holds the name that is spawned, a
// failure gives the batch back, and a refusal is an error.
func TestNewSessionStartsBatch(t *testing.T) {
	r := newLaunchRig(t)
	r.seed(ticketBatch{Stage: batchWaiting, Tickets: []batchTicket{{ID: "DR-1", Cx: "cx:high"}, filed("DR-2")}})
	fail := errors.New("tmux new-session: exit status 1")
	var commands []string
	s := r.server(func(cwd, name, command, suffix string) (string, error) {
		commands = append(commands, command)
		tmux := MakeTmuxName(cwd, suffix, name)
		if b := r.want("b1", batchStarting, "DR-1+ DR-2+"); b.Tmux != tmux {
			t.Errorf("claimed %q, spawned %q", b.Tmux, tmux)
		}
		return tmux, fail
	})
	groups := 0
	s.setGroup = func(string, int) string { groups++; return "" }
	body := map[string]any{"cwd": r.cfg.Dir, "name": "n", "prompt": "DR-2", "cmd": "grok", "cmd_args": []string{"--reasoning-effort", "low"}, "request_id": "launch-0001", "group": 2}
	if got := r.post(s, body); got.OK || got.Error != fail.Error() || got.Notice != "" {
		t.Errorf("answer = %+v", got)
	}
	r.want("b1", batchWaiting, "DR-1 DR-2")
	fail = nil
	got := r.post(s, body)
	if want := "n-" + spawnSuffix("launch-0001"); !got.OK || got.Tmux != want || got.Notice != "started 2 tickets" {
		t.Errorf("answer = %+v, want tmux %s", got, want)
	}
	if b := r.want("b1", batchWorking, "DR-1+ DR-2+"); b.Tmux != got.Tmux {
		t.Errorf("batch = %+v", b)
	}
	if want := "grok " + shellQuote("--reasoning-effort") + " " + shellQuote("high") + " " + shellQuote("/pickup-next-ticket DR-2 DR-1"); len(commands) != 2 || commands[1] != want {
		t.Errorf("commands = %q, want %q", commands, want)
	}
	if groups != 1 {
		t.Errorf("groups set = %d, want 1", groups)
	}

	body["alone"], body["request_id"] = true, "launch-0002"
	if got := r.post(s, body); got.OK || got.Error != "DR-2 is already in "+"n-"+spawnSuffix("launch-0001") || got.Notice != "" {
		t.Errorf("alone = %+v", got)
	}
}

func TestNewSessionResumesBatch(t *testing.T) {
	r := newLaunchRig(t)
	r.seed(ticketBatch{Stage: batchWorking, Tmux: "old", SessionID: "s1", CWD: "/repo", Tickets: []batchTicket{joined("DR-1")}})
	s := r.server(func(string, string, string, string) (string, error) {
		t.Error("spawned a session")
		return "", nil
	})
	var calls []string
	s.batches.resume = func(tool, sid, cwd, tmux string) (string, error) {
		calls = append(calls, tool+"|"+sid+"|"+cwd+"|"+tmux)
		return "repo-s1", nil
	}
	got := r.post(s, map[string]any{"cwd": r.cfg.Dir, "prompt": "DR-1"})
	if !got.OK || got.Tmux != "repo-s1" || got.Notice != "resumed the DR-1 session" || !slices.Equal(calls, []string{"|s1|/repo|repo-s1"}) {
		t.Errorf("answer = %+v, calls %q", got, calls)
	}
	if b := r.want("b1", batchWorking, "DR-1+"); b.Tmux != "repo-s1" {
		t.Errorf("batch = %+v", b)
	}
}

// Nothing that cannot be read stops a launch or changes what it sends.
func TestNewSessionSurvivesBrokenBatchFiles(t *testing.T) {
	for name, breakIt := range map[string]func(r *launchRig, s *server){
		"config":   func(r *launchRig, s *server) { s.batches.config = nil; batchTestWrite(t, batchConfigPath(), `{oops`) },
		"ledger":   func(r *launchRig, s *server) { batchTestWrite(t, r.store.path, `{oops`) },
		"sessions": func(r *launchRig, s *server) { r.liveErr = errors.New("no process table") },
		"off":      func(r *launchRig, s *server) { s.batches.config = nil },
	} {
		r := newLaunchRig(t)
		var command string
		s := r.server(func(cwd, name, cmd, suffix string) (string, error) {
			command = cmd + "|" + suffix
			return "tmux-1", nil
		})
		s.collect = r.sessions
		breakIt(r, s)
		got := r.post(s, map[string]any{"cwd": r.cfg.Dir, "prompt": "DR-1", "cmd": "claudex"})
		if want := (actionResult{OK: true, Tmux: "tmux-1"}); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: answer = %+v", name, got)
		}
		if want := "claudex " + shellQuote("DR-1") + "|"; command != want {
			t.Errorf("%s: command = %q, want %q", name, command, want)
		}
	}
}

// batchLaunchHome is a temp home with routing on for one directory, and a fake
// tmux. It returns the directory and the log of the tmux calls.
func batchLaunchHome(t *testing.T) (dir, tmuxLog string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", "")
	pinSpawnSize(t, 0, 0)
	tmuxLog = installFakeTmux(t)
	dir = t.TempDir()
	data, _ := json.Marshal(map[string]any{"routing": true, "dir": dir})
	batchTestWrite(t, batchConfigPath(), string(data))
	return dir, tmuxLog
}

func TestCmdNewNoticeOnStderr(t *testing.T) {
	dir, tmuxLog := batchLaunchHome(t)
	run := func(args ...string) (code int, out, errOut string) {
		errOut = captureStderr(t, func() {
			out = captureStdout(t, func() { code = cmdNew(append([]string{"--dir", dir, "--cmd", "claudex", "--"}, args...)) })
		})
		return code, out, errOut
	}
	code, out, errOut := run("DR-1")
	b := batchTestLoad(t, &batchStore{}).Batches[0]
	if code != 0 || out != b.Tmux+"\n" || errOut != "new: batch: started DR-1\n" || b.Stage != batchWorking {
		t.Errorf("new = %d, %q, %q; batch %+v", code, out, errOut, b)
	}
	if argv := tmuxNewSessionArgv(t, tmuxLog); !strings.Contains(argv, "<-s><"+b.Tmux+">") {
		t.Errorf("tmux argv = %s, claimed %s", argv, b.Tmux)
	}
	code, out, errOut = run("DR-1")
	if code != 0 || out != b.Tmux+"\n" || errOut != "new: batch: DR-1 is already in the DR-1 session\n" {
		t.Errorf("second new = %d, %q, %q", code, out, errOut)
	}
	batchTestUpdate(t, &batchStore{}, func(l *batchLedger) error { l.Batches[0].Stage = batchReview; return nil })
	code, out, errOut = run("DR-1")
	if code != 1 || out != "" || errOut != "new: DR-1 is in review in "+b.Tmux+"\n" {
		t.Errorf("refused new = %d, %q, %q", code, out, errOut)
	}
	tmuxNewSessionArgv(t, tmuxLog) // still one session

	// Switched off: the name alone, and the ledger is not read.
	if err := os.Remove(batchConfigPath()); err != nil {
		t.Fatal(err)
	}
	batchTestWrite(t, batchLedgerPath(), `{oops`)
	code, out, errOut = run("DR-1")
	if code != 0 || strings.Count(out, "\n") != 1 || out == b.Tmux+"\n" || errOut != "" {
		t.Errorf("switched off = %d, %q, %q", code, out, errOut)
	}
}

// A remote launch is decided there: this host sends the request as typed.
func TestCmdNewRemoteBatchFields(t *testing.T) {
	batchLaunchHome(t)
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_ = json.NewDecoder(req.Body).Decode(&got)
		writeJSON(w, http.StatusOK, actionResult{OK: true, Tmux: "far-1", Notice: "DR-2 joined the DR-1 session"})
	}))
	defer srv.Close()
	home, _ := os.UserHomeDir()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	writeServerYAML(t, home, "far", u.Hostname(), u.Port(), "tok")
	run := func(a newArgs) (out, errOut string) {
		errOut = captureStderr(t, func() { out = captureStdout(t, func() { cmdNewRemote(a) }) })
		return out, errOut
	}
	out, errOut := run(newArgs{server: "far", dir: "/x", prompt: "DR-2", cmd: "claude", alone: true})
	if out != "far-1\n" || errOut != "new: batch: DR-2 joined the DR-1 session\n" {
		t.Errorf("new = %q, %q", out, errOut)
	}
	if got["prompt"] != "DR-2" || got["alone"] != true {
		t.Errorf("request = %v", got)
	}
	got = nil
	run(newArgs{server: "far", dir: "/x", prompt: "DR-2", cmd: "claude"})
	if _, ok := got["alone"]; ok {
		t.Errorf("request = %v, want no alone key", got)
	}
	if l := batchTestLoad(t, &batchStore{}); len(l.Batches) != 0 {
		t.Errorf("the local ledger changed: %+v", l.Batches)
	}
}

// Titles and hand-edited names never reach a notice or a prompt raw.
func TestLaunchForeignText(t *testing.T) {
	r := newLaunchRig(t)
	r.seed(ticketBatch{Stage: batchWaiting, Tickets: []batchTicket{filed("DR-1"), filed("DR-2\n; rm")}})
	if l := r.launch("DR-1"); l.Request.Prompt != "/pickup-next-ticket DR-1" {
		t.Errorf("prompt = %q", l.Request.Prompt)
	}
	r = newLaunchRig(t)
	r.seed(ticketBatch{Stage: batchReview, Tmux: "a\x1b[31m\"b", ClaimedAt: r.now, Tickets: []batchTicket{joined("DR-1")}})
	r.check(r.launch("DR-1"), "refuse", "DR-1 is in review in a 31m b")
}

// Someone is in the batch's tmux session, but not its recorded session: no
// second one starts, and the conversation to resume stays on record.
func TestLaunchOtherSessionInSameTmux(t *testing.T) {
	r := newLaunchRig(t)
	r.seed(ticketBatch{Stage: batchWorking, Tmux: "main", SessionID: "s1", CWD: "/x", Tickets: []batchTicket{joined("DR-1"), filed("DR-2")}})
	r.live = []Session{{SessionID: "other", Tmux: "main:1.0", CWD: "/o", Tool: toolGrok}}
	l := r.launch("DR-2")
	r.check(l, launchJoined, "DR-2 joined the DR-1 session")
	if b := r.want("b1", batchWorking, "DR-1+ DR-2+"); l.Tmux != "main" || b.SessionID != "s1" || b.CWD != "/x" || b.Tool != "" || b.Tmux != "main" {
		t.Errorf("tmux %q, batch %+v", l.Tmux, b)
	}
	// Its own session is there: the row beside it does not matter.
	r.live = append(r.live, Session{SessionID: "s1", Tmux: "main:0.0", CWD: "/y"})
	r.check(r.launch("DR-2"), launchAlready, "DR-2 is already in the DR-1 session")
	if b := r.batch("b1"); b.SessionID != "s1" || b.CWD != "/y" {
		t.Errorf("batch %+v", b)
	}
	// Begin registers the caller, whatever was on record.
	r.live = r.live[:1]
	r.ok("begin", "DR-1", "--tmux", "main")
	if b := r.batch("b1"); b.SessionID != "other" || b.CWD != "/o" {
		t.Errorf("batch %+v", b)
	}
}

// tmux refuses a second session of one name: that is what stops a resume from
// the picker or the page and one by a launch of starting one conversation twice.
func TestBatchResumeUsesTheNameOfAPlainResume(t *testing.T) {
	r := newLaunchRig(t)
	t.Setenv("XDG_STATE_HOME", "")
	pinSpawnSize(t, 0, 0)
	installFakeTmux(t)
	cwd := filepath.Join(r.cfg.Dir, ".claude", "worktrees", "DR-1")
	home, _ := os.UserHomeDir()
	for head, want := range map[string]string{cwd: "DR-1-s1", r.cfg.Dir: filepath.Base(r.cfg.Dir) + "-s1"} {
		batchTestWrite(t, filepath.Join(home, ".claude", "projects", "p", "s1.jsonl"), `{"type":"user","cwd":"`+head+`","message":{"role":"user","content":"hi"}}`+"\n")
		list := CollectResumable()
		if len(list) != 1 {
			t.Fatalf("resumable = %+v", list)
		}
		plain, err := ResumeSession("s1", list[0].CWD)
		if err != nil || plain != want {
			t.Fatalf("plain resume = %q, %v, want %q", plain, err, want)
		}
		_ = os.Remove(r.store.path)
		r.seed(ticketBatch{Stage: batchWorking, Tmux: "a", SessionID: "s1", CWD: cwd, Tickets: []batchTicket{joined("DR-1")}})
		if r.launch("DR-1"); r.batch("b1").Tmux != plain {
			t.Errorf("batch resume = %q, plain resume = %q", r.batch("b1").Tmux, plain)
		}
	}
}

// The launcher was slow: by now its claim may be over, and another launch or a
// batch begin may have the batch.
func TestLaunchChecksItsClaimBeforeTheStart(t *testing.T) {
	old := func(r *launchRig) time.Time { return r.now.Add(-time.Hour) }
	for name, c := range map[string]struct {
		during func(r *launchRig)
		starts bool
		stage  batchStage // after it
		tmux   string
	}{
		"in time":       {func(r *launchRig) { r.now = r.now.Add(59 * time.Second) }, true, batchWorking, "work-1"},
		"too late":      {func(r *launchRig) { r.now = r.now.Add(time.Minute) }, false, batchWaiting, ""},
		"another claim": {func(r *launchRig) { r.now = r.now.Add(3 * time.Minute); r.launch("DR-1") }, false, batchStarting, "work-"},
		"done": {func(r *launchRig) {
			batchTestUpdate(r.t, r.store, func(l *batchLedger) error { l.batchByID("b1").Stage = batchDone; return nil })
		}, false, batchDone, "work-"},
		"gone": {func(r *launchRig) {
			batchTestUpdate(r.t, r.store, func(l *batchLedger) error { l.Batches = nil; return nil })
		}, false, "", ""},
		"unreadable": {func(r *launchRig) { batchTestWrite(r.t, r.store.path, "{torn") }, true, "", ""},
	} {
		for _, resume := range []bool{false, true} {
			r := newLaunchRig(t)
			b := ticketBatch{Stage: batchWaiting, Tickets: []batchTicket{filed("DR-1"), filed("DR-2")}}
			if resume {
				b = ticketBatch{Stage: batchWorking, Tmux: "a", SessionID: "s1", CWD: "/repo", ClaimedAt: old(r), Tickets: []batchTicket{joined("DR-1"), filed("DR-2")}}
			}
			r.seed(b)
			started := 0
			d := batchDeps{store: *r.store, resume: func(_, _, _, _ string) (string, error) { started++; return "work-1", nil }}
			l := r.launch("DR-1")
			c.during(r)
			tmux, err, _ := d.run(l, func(batchLaunchRequest, string) (string, error) { started++; return "work-1", nil })
			if c.starts {
				if started != 1 || err != nil || tmux != "work-1" {
					t.Errorf("%s: started %d, %q, %v", name, started, tmux, err)
				}
			} else if want := "the launch took too long and nothing was started: try again"; started != 0 || tmux != "" || err == nil || err.Error() != want {
				t.Errorf("%s: started %d, %q, %v", name, started, tmux, err)
			}
			if c.stage == "" {
				continue
			}
			got := r.batch("b1")
			if resume {
				if name == "too late" && (got.Tmux != "a" || !got.ClaimedAt.Equal(b.ClaimedAt)) {
					t.Errorf("%s: the resume's claim stays: %+v", name, got)
				}
				continue
			}
			if got.Stage != c.stage || !strings.HasPrefix(got.Tmux, c.tmux) || c.tmux == "" && got.Tmux != "" {
				t.Errorf("%s: batch = %+v", name, got)
			}
		}
	}
}
