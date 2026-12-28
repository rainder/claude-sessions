package main

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// A session can open and merge a PR without a word to the ledger. Its batch then
// stays working and takes new tickets for work that is out. GitHub tells which
// tickets have a PR.

const (
	batchPREvery      = 5 * time.Minute  // GitHub is asked this often
	batchPRGrace      = 10 * time.Minute // a session has this long to report its new PR itself
	batchPRTimeout    = 20 * time.Second // per page
	batchPRFirstPages = 6                // about four days
	batchPRBase       = "develop"        // a promotion PR goes elsewhere and names everybody's tickets
)

// batchPR is a PR and the tickets it ships.
type batchPR struct {
	Number         int
	Merged         bool // false = open
	Draft          bool
	Created, Merge time.Time
	Tickets        []string
}

const batchPRFields = `number title headRefName baseRefName isDraft state createdAt mergedAt repository{name} ` +
	`commits(last:100){nodes{commit{messageHeadline}}}`

// Every answer has all open PRs: a ticket with an open one is not done.
const batchPRQuery = `query($after:String){viewer{` +
	`open:pullRequests(first:100,states:OPEN,orderBy:{field:CREATED_AT,direction:DESC}){nodes{` + batchPRFields + `}} ` +
	`merged:pullRequests(first:60,after:$after,states:MERGED,orderBy:{field:UPDATED_AT,direction:DESC}){pageInfo{endCursor} nodes{` + batchPRFields + `}}}}`

type batchPRNode struct {
	Number                                 int
	Title, HeadRefName, BaseRefName, State string
	IsDraft                                bool
	CreatedAt, MergedAt                    time.Time
	Repository                             struct{ Name string }
	Commits                                struct {
		Nodes []struct {
			Commit struct{ MessageHeadline string }
		}
	}
}

var (
	batchPRListRe   = regexp.MustCompile(`\(([^()]*DR-\d+[^()]*)\)\s*$`)
	batchPRTicketRe = regexp.MustCompile(`(?i)\bDR-\d{2,6}\b`)
)

// batchPRTickets reads the tickets of a PR: the "(DR-n)" that ends its title or
// a commit subject, else its branch name.
func batchPRTickets(branch string, subjects []string) []string {
	var ids []string
	add := func(text string) {
		for _, id := range batchPRTicketRe.FindAllString(text, -1) {
			if id = strings.ToUpper(id); !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}
	for _, s := range subjects {
		if m := batchPRListRe.FindStringSubmatch(s); m != nil && !strings.HasPrefix(s, "Merge ") {
			add(m[1])
		}
	}
	if len(ids) == 0 {
		add(branch)
	}
	return ids
}

func parseBatchPRs(data []byte, repo string) (prs []batchPR, next string, err error) {
	var a struct {
		Data struct {
			Viewer struct {
				Open, Merged struct {
					PageInfo struct{ EndCursor string }
					Nodes    []batchPRNode
				}
			}
		}
	}
	if err := json.Unmarshal(data, &a); err != nil {
		return nil, "", errors.New("answer cannot be decoded")
	}
	for _, n := range slices.Concat(a.Data.Viewer.Open.Nodes, a.Data.Viewer.Merged.Nodes) {
		merged := n.State == "MERGED"
		if n.Repository.Name != repo || n.BaseRefName != batchPRBase || !merged && n.State != "OPEN" {
			continue
		}
		subjects := []string{n.Title}
		for _, c := range n.Commits.Nodes {
			subjects = append(subjects, c.Commit.MessageHeadline)
		}
		prs = append(prs, batchPR{n.Number, merged, n.IsDraft, n.CreatedAt, n.MergedAt, batchPRTickets(n.HeadRefName, subjects)})
	}
	return prs, a.Data.Viewer.Merged.PageInfo.EndCursor, nil
}

// fetchBatchPRs asks GitHub for the PRs of the account that gh uses: the open
// ones and the newest merged ones, 60 to a page. With an error it returns the
// pages before it.
func fetchBatchPRs(repo string, pages int) ([]batchPR, error) {
	var all []batchPR
	after := ""
	for range pages {
		args := []string{"api", "graphql", "-f", "query=" + batchPRQuery}
		if after != "" {
			args = append(args, "-f", "after="+after)
		}
		ctx, cancel := context.WithTimeout(context.Background(), batchPRTimeout)
		out, err := exec.CommandContext(ctx, "gh", args...).Output()
		cancel()
		if err != nil {
			return all, err
		}
		prs, next, err := parseBatchPRs(out, repo)
		if err != nil {
			return all, err
		}
		all = append(all, prs...)
		if after = next; after == "" {
			break
		}
	}
	return all, nil
}

// shippedPRs asks at most once per batchPREvery, and only while a batch is
// started. Until one answer is in the ledger it reaches further back.
func (d *batchDeps) shippedPRs(l batchLedger, cfg batchConfig) (prs []batchPR, whole bool) {
	now := d.store.clock()
	if d.prs == nil || now.Sub(d.prsAt) < batchPREvery ||
		!slices.ContainsFunc(l.Batches, func(b ticketBatch) bool { return b.started() }) {
		return nil, false
	}
	d.prsAt = now
	pages := 1
	if !d.prsRead {
		pages = batchPRFirstPages
	}
	prs, err := d.prs(filepath.Base(cfg.Dir), pages)
	if err != nil {
		d.logErr("pull requests cannot be read", err)
	}
	return prs, err == nil
}

// shippedBy is the PR that has the ticket; atWork = its session is still at it. An open one wins: the ticket is not
// done while it has one. A draft or a brand new one says that the session is
// still at it. One that merged before the ticket was filed is older work.
func (b *ticketBatch) shippedBy(t batchTicket, prs []batchPR, now time.Time) (pr batchPR, ok, atWork bool) {
	for _, p := range prs {
		mine := slices.Contains(p.Tickets, t.ID) || t.Joined && b.Stage == batchReview && b.PR == p.Number
		if !mine || p.Merged && !p.Merge.After(t.FiledAt) {
			continue
		}
		if !p.Merged && (p.Draft || now.Sub(p.Created) < batchPRGrace) {
			return batchPR{}, false, true
		}
		if !ok || pr.Merged && !p.Merged || pr.Merged == p.Merged && p.Number > pr.Number {
			pr, ok = p, true
		}
	}
	return pr, ok, false
}

// followPRs brings the started batches in line with GitHub. A ticket with a PR
// was worked on, so it is joined. A merged one leaves a batch that still has
// joined tickets without a PR. When all joined ones have a PR, the batch is in
// review or done, and what nobody worked on waits in a new batch. It returns the
// ids of the batches that changed.
func (l *batchLedger) followPRs(prs []batchPR, now time.Time) (changed []string) {
	for i := range len(l.Batches) { // newBatchFrom appends, and can move the slice
		b := &l.Batches[i]
		if !b.started() || b.claimIsFresh(now) { // a launch has its tickets in a prompt already
			continue
		}
		var merged, open, busy, idle []batchTicket
		pr, touched := 0, false
		mergedPR := 0
		for _, t := range b.Tickets {
			p, ok, atWork := b.shippedBy(t, prs, now)
			if (ok || atWork) && !t.Joined {
				t.Joined, t.Flag, touched = true, false, true
			}
			switch {
			case ok && p.Merged:
				merged, mergedPR = append(merged, t), max(mergedPR, p.Number)
			case ok:
				open, pr = append(open, t), max(pr, p.Number)
			case t.Joined:
				busy = append(busy, t)
			default:
				idle = append(idle, t)
			}
		}
		if len(merged)+len(open) == 0 && !touched {
			continue
		}
		id := b.ID
		switch {
		case len(busy) > 0 && len(merged) > 0:
			b.Tickets = slices.Concat(busy, open, idle)
			l.dropLeftJoins(b)
			out := l.newBatchFrom(b, merged)
			out.Stage, out.PR = batchDone, mergedPR
			out.ClaimedAt = l.Batches[i].ClaimedAt // it was worked on
		case len(busy) > 0:
			if !touched {
				continue
			}
			b.Tickets = slices.Concat(busy, open, idle)
			l.dropLeftJoins(b)
		default:
			stage, at := batchReview, pr
			if len(open) == 0 {
				stage, at = batchDone, mergedPR
			}
			if b.Stage == stage && b.PR == at && !touched && len(idle) == 0 {
				continue
			}
			b.Stage, b.PR, b.Tickets = stage, at, slices.Concat(open, merged)
			l.dropLeftJoins(b)
			if len(idle) > 0 {
				l.newBatchFrom(b, idle)
			}
		}
		changed = append(changed, id)
	}
	return changed
}
