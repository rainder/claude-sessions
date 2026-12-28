package main

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestBatchPRTickets(t *testing.T) {
	for _, c := range []struct {
		branch   string
		subjects []string
		want     string
	}{
		{"fix/dr-1111-a", []string{"fix: one (DR-1111)", "fix: two (DR-2222, dr-3333)"}, "DR-1111 DR-2222 DR-3333"},
		{"fix/dr-1111-a", []string{"no ticket here"}, "DR-1111"},
		{"fix/dr-1111-a", []string{"fix: like DR-4444 did (DR-1111)", "Merge x into y (DR-5555)"}, "DR-1111"},
		{"chore/x", []string{"chore: y"}, ""},
	} {
		if got := strings.Join(batchPRTickets(c.branch, c.subjects), " "); got != c.want {
			t.Errorf("%s %q: %q, want %q", c.branch, c.subjects, got, c.want)
		}
	}
}

func TestParseBatchPRs(t *testing.T) {
	node := func(n, repo, base, state, draft string) string {
		return `{"number":` + n + `,"title":"fix: a (DR-1111)","headRefName":"x","baseRefName":"` + base + `","isDraft":` + draft + `,"state":"` + state +
			`","createdAt":"2026-12-28T01:00:00Z","mergedAt":null,"repository":{"name":"` + repo + `"},"commits":{"nodes":[{"commit":{"messageHeadline":"fix: b (DR-2222)"}}]}}`
	}
	data := `{"data":{"viewer":{"open":{"nodes":[` + strings.Join([]string{
		node("1", "app", "develop", "OPEN", "false"), node("2", "other", "develop", "OPEN", "false"), node("4", "app", "develop", "OPEN", "true"),
	}, ",") + `]},"merged":{"pageInfo":{"endCursor":"c"},"nodes":[` + strings.Join([]string{
		node("3", "app", "sandbox", "MERGED", "false"), node("5", "app", "develop", "MERGED", "false"),
	}, ",") + `]}}}}`
	prs, next, err := parseBatchPRs([]byte(data), "app")
	if err != nil || next != "c" || len(prs) != 3 || prs[0].Number != 1 || prs[0].Merged || prs[0].Draft || !prs[1].Draft || prs[2].Number != 5 || !prs[2].Merged {
		t.Fatalf("%+v %v", prs, err)
	}
	if !reflect.DeepEqual(prs[0].Tickets, []string{"DR-1111", "DR-2222"}) {
		t.Fatalf("%v", prs[0].Tickets)
	}
	if _, _, err := parseBatchPRs([]byte("no"), "app"); err == nil {
		t.Fatal("bad answer accepted")
	}
}

func TestFollowPRs(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	filed := now.Add(-5 * time.Hour)
	tk := func(id string, joined bool) batchTicket { return batchTicket{ID: id, Joined: joined, FiledAt: filed} }
	open := func(n int, ids ...string) batchPR {
		return batchPR{Number: n, Created: now.Add(-time.Hour), Tickets: ids}
	}
	merged := func(n int, ids ...string) batchPR {
		return batchPR{Number: n, Merged: true, Created: now.Add(-2 * time.Hour), Merge: now.Add(-time.Hour), Tickets: ids}
	}
	young := batchPR{Number: 9, Created: now.Add(-time.Minute), Tickets: []string{"DR-1"}}
	old := batchPR{Number: 9, Merged: true, Merge: filed.Add(-time.Hour), Tickets: []string{"DR-1"}}
	working := func(ts ...batchTicket) ticketBatch {
		return ticketBatch{Stage: batchWorking, Tickets: ts, ClaimedAt: filed}
	}
	review := func(pr int, ts ...batchTicket) ticketBatch {
		return ticketBatch{Stage: batchReview, PR: pr, Tickets: ts}
	}

	// "id stage pr: tickets", + is joined.
	for name, c := range map[string]struct {
		b    ticketBatch
		prs  []batchPR
		want string
	}{
		"no PR":                      {working(tk("DR-1", true)), []batchPR{open(7, "DR-5")}, "b1 working 0: DR-1+"},
		"PR open":                    {working(tk("DR-1", true), tk("DR-2", false)), []batchPR{open(7, "DR-1")}, "b1 review 7: DR-1+ | b2 waiting 0: DR-2"},
		"PR merged":                  {working(tk("DR-1", true)), []batchPR{merged(7, "DR-1")}, "b1 done 7: DR-1+"},
		"never marked joined":        {working(tk("DR-1", false)), []batchPR{merged(7, "DR-1")}, "b1 done 7: DR-1+"},
		"one merged, one in work":    {working(tk("DR-1", true), tk("DR-2", false), tk("DR-3", false)), []batchPR{merged(7, "DR-2")}, "b1 working 0: DR-1+ DR-3 | b2 done 7: DR-2+"},
		"one open, one in work":      {working(tk("DR-1", true), tk("DR-2", false)), []batchPR{open(7, "DR-2")}, "b1 working 0: DR-1+ DR-2+"},
		"open beats merged":          {working(tk("DR-1", true)), []batchPR{merged(8, "DR-1"), open(7, "DR-1")}, "b1 review 7: DR-1+"},
		"too young":                  {working(tk("DR-1", true)), []batchPR{young}, "b1 working 0: DR-1+"},
		"merged, next one is new":    {working(tk("DR-1", true)), []batchPR{merged(7, "DR-1"), young}, "b1 working 0: DR-1+"},
		"merged, next one is draft":  {working(tk("DR-1", true)), []batchPR{merged(7, "DR-1"), {Number: 8, Draft: true, Created: filed, Tickets: []string{"DR-1"}}}, "b1 working 0: DR-1+"},
		"another one is a draft":     {working(tk("DR-2", true), tk("DR-1", false)), []batchPR{open(7, "DR-2"), {Number: 8, Draft: true, Tickets: []string{"DR-1"}}}, "b1 working 0: DR-1+ DR-2+"},
		"only a draft, not marked":   {working(tk("DR-1", false)), []batchPR{young}, "b1 working 0: DR-1+"},
		"a launch is under way":      {ticketBatch{Stage: batchStarting, ClaimedAt: now.Add(-time.Minute), Tickets: []batchTicket{tk("DR-1", true), tk("DR-2", true)}}, []batchPR{merged(7, "DR-1")}, "b1 starting 0: DR-1+ DR-2+"},
		"merged before it was filed": {working(tk("DR-1", true)), []batchPR{old}, "b1 working 0: DR-1+"},
		"review, PR names one":       {review(7, tk("DR-1", true), tk("DR-2", true)), []batchPR{merged(7, "DR-1")}, "b1 done 7: DR-1+ DR-2+"},
		"waiting stays":              {ticketBatch{Stage: batchWaiting, Tickets: []batchTicket{tk("DR-1", false)}}, []batchPR{merged(7, "DR-1")}, "b1 waiting 0: DR-1"},
	} {
		t.Run(name, func(t *testing.T) {
			c.b.ID = "b1"
			l := batchLedger{NextID: 2, Batches: []ticketBatch{c.b}}
			show := func() string {
				var out []string
				for _, b := range l.Batches {
					var ids []string
					for _, k := range b.Tickets {
						if k.Joined {
							k.ID += "+"
						}
						ids = append(ids, k.ID)
					}
					n, _ := json.Marshal(b.PR)
					out = append(out, b.ID+" "+string(b.Stage)+" "+string(n)+": "+strings.Join(ids, " "))
				}
				return strings.Join(out, " | ")
			}
			l.followPRs(c.prs, now)
			if got := show(); got != c.want {
				t.Fatalf("got  %s\nwant %s", got, c.want)
			}
			if again := l.followPRs(c.prs, now); len(again) != 0 || show() != c.want {
				t.Fatalf("a second look changed %v: %s", again, show())
			}
		})
	}
}

func TestFollowPRsTrimsJoinMessage(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	l := batchLedger{NextID: 2, Batches: []ticketBatch{{ID: "b1", Stage: batchWorking, Tickets: []batchTicket{{ID: "DR-1", Joined: true}, {ID: "DR-2", Joined: true}}}}}
	l.queueMessage("b1", batchJoinText("b1", "DR-1", "DR-2"), now)
	l.followPRs([]batchPR{{Number: 7, Merged: true, Merge: now, Tickets: []string{"DR-1"}}}, now)
	if len(l.Outbox) != 1 || l.Outbox[0].Text != batchJoinText("b1", "DR-2") {
		t.Fatalf("%+v", l.Outbox)
	}
}

func TestBatchTickFollowsPRs(t *testing.T) {
	r := newWorkerRig(t)
	r.seed(ticketBatch{Stage: batchWorking, Tmux: "work-1", SessionID: "s1", Tickets: []batchTicket{{ID: "DR-1", Joined: true}}})
	asked, pages := 0, []int{}
	r.say.s.batches.prs = func(string, int) ([]batchPR, error) { asked++; return nil, errors.New("offline") }
	r.tick()
	r.tick()
	if asked != 1 {
		t.Fatalf("asked %d times", asked)
	}
	r.want("b1", batchWorking, "DR-1+")
	r.say.s.batches.prs = func(_ string, n int) ([]batchPR, error) {
		asked++
		pages = append(pages, n)
		return []batchPR{{Number: 7, Merged: true, Merge: r.now, Tickets: []string{"DR-1"}}}, nil
	}
	r.now, r.say.now = r.now.Add(batchPREvery), r.say.now.Add(batchPREvery)
	r.tick()
	r.want("b1", batchDone, "DR-1+")
	r.tick()
	if asked != 2 {
		t.Fatalf("asked %d times", asked)
	}
	if !reflect.DeepEqual(pages, []int{batchPRFirstPages}) || !r.say.s.batches.prsRead {
		t.Fatalf("pages %v", pages)
	}
}

func TestBatchTickReadsFarBackUntilWritten(t *testing.T) {
	r := newWorkerRig(t)
	r.seed(ticketBatch{Stage: batchWorking, Tmux: "work-1", SessionID: "s1", Tickets: []batchTicket{{ID: "DR-1", Joined: true}}})
	pages := []int{}
	r.say.s.batches.prs = func(_ string, n int) ([]batchPR, error) {
		pages = append(pages, n)
		return []batchPR{{Number: 7, Merged: true, Merge: r.now, Tickets: []string{"DR-9"}}}, nil
	}
	list := r.say.s.collect
	r.say.s.collect = func() ([]Session, error) { return nil, errors.New("no list") }
	r.tick()
	r.say.s.collect = list
	for range 2 {
		r.now, r.say.now = r.now.Add(batchPREvery), r.say.now.Add(batchPREvery)
		r.tick()
	}
	if !reflect.DeepEqual(pages, []int{batchPRFirstPages, batchPRFirstPages, 1}) {
		t.Fatalf("pages %v", pages)
	}
}
