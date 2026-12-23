package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// claude-sessions batch trial: the filing run on real tickets, to judge its
// groups and its cost before filing is switched on. It writes no ledger,
// deletes no trigger file and tells FLEET nothing. The ticket texts are saved,
// so filing does not read these tickets again.

const batchTrialLimitMax = 200

// batchTrialServer is the server whose ClickUp reads the trial uses. A seam:
// TestMain makes it panic.
var batchTrialServer = func(store *batchStore) *server {
	s := &server{}
	s.batches.store = *store
	return s
}

// batchTrial is what the trial found.
type batchTrial struct {
	model, effort string
	ledger        batchLedger // with the trial's tickets, in memory only
	placed        map[string]bool
	backlogAt     time.Time
	runs          []batchTrialRun
	notes         []string // what did not work
}

type batchTrialRun struct {
	tickets int
	spent   batchRunSpent
	result  string // "ok" or a code
}

func (c *batchCmd) trial(pos []string, opts map[string]string) error {
	if len(pos) != 0 {
		return batchUsageErr("trial takes no id")
	}
	path := opts["out"]
	if path == "" {
		return batchUsageErr("--out needs a file")
	}
	limit := 20
	if v, ok := opts["limit"]; ok {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > batchTrialLimitMax {
			return batchUsageErr("--limit must be 1..%d", batchTrialLimitMax)
		}
		limit = n
	}
	// The report should be about what filing would do. No file is the defaults.
	cfg, err := loadBatchConfig()
	if err != nil {
		return err
	}
	if v, ok := opts["model"]; ok {
		cfg.Model = v
	}
	if v, ok := opts["effort"]; ok {
		cfg.Effort = v
	}
	if !clarifyModelOK(cfg.Model) {
		return batchUsageErr("--model must be a plain model name")
	}
	if !batchEffortOK(cfg.Effort) {
		return batchUsageErr("--effort must be low, medium, high, xhigh or max")
	}

	l, err := c.store.Load()
	if err != nil {
		return err
	}
	snap, err := loadBatchSnapshot()
	if err != nil {
		return err
	}
	if snap.At.IsZero() {
		return errors.New("no backlog snapshot yet: the server writes one while clickup-events is on")
	}
	policy, err := loadBatchPolicy()
	if err != nil {
		return err // it says what must not be filed
	}

	// Before the first read: a report that cannot be written wastes the runs.
	_, force := opts["force"]
	report, err := openTrialReport(path, force)
	if err != nil {
		return err
	}
	defer report.Close()

	t := &batchTrial{model: cfg.Model, effort: cfg.Effort, ledger: l, placed: map[string]bool{}, backlogAt: snap.At}
	// A stop ends the running claude too, and the report still says what was
	// grouped and paid before it.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	tickets := t.read(ctx, batchTrialServer(c.store), trialCandidates(&l, snap, policy), limit)
	failed := t.place(ctx, c.store.clock, tickets)
	if err := writeTrialReport(report, t.report()); err != nil {
		fmt.Fprint(c.out, t.report()) // it was paid for
		return err
	}
	cost, took := t.total()
	fmt.Fprintf(c.out, "tickets grouped: %d, runs: %d, %s, %.0f s: %s\n", len(t.placed), len(t.runs), cost, took.Seconds(), path)
	if failed || ctx.Err() != nil {
		return errors.New("not every ticket was grouped: see the report")
	}
	return nil
}

// openTrialReport opens the file, only for its owner. It keeps the old text of
// an existing one until the new text is there.
func openTrialReport(path string, force bool) (*os.File, error) {
	flags := os.O_WRONLY | os.O_CREATE
	if !force {
		flags |= os.O_EXCL
	}
	f, err := os.OpenFile(path, flags, 0o600)
	if errors.Is(err, os.ErrExist) {
		return nil, refuseBatch("%s exists already: use --force to replace it", path)
	}
	return f, err
}

func writeTrialReport(f *os.File, text string) error {
	if err := errors.Join(f.Chmod(0o600), f.Truncate(0)); err != nil {
		return err
	}
	_, err := f.WriteString(text)
	return err
}

// trialCandidates are the ClickUp ids of the tickets that filing would take
// from the backlog, the newest first.
func trialCandidates(l *batchLedger, snap batchSnapshot, policy batchPolicy) []string {
	open, closed := l.ticketTaskIDs(snap)
	var found []clickupTicket
	for _, c := range snap.Tickets {
		end, wasDone := closed[c.ID]
		if !batchTaskIDRe.MatchString(c.ID) || open[c.ID] || wasDone && !snap.At.After(end) || !fileFromBacklog(c, snap, policy) {
			continue
		}
		found = append(found, c)
	}
	// ClickUp counts the DR numbers up.
	number := func(c clickupTicket) int {
		n, _ := strconv.Atoi(strings.TrimPrefix(strings.ToUpper(c.CustomID), "DR-"))
		return n
	}
	slices.SortStableFunc(found, func(a, b clickupTicket) int { return number(b) - number(a) })
	var ids []string
	for _, c := range found {
		if !slices.Contains(ids, c.ID) {
			ids = append(ids, c.ID)
		}
	}
	return ids
}

// read reads up to limit tickets. A failed read counts too, so a ClickUp that
// answers nonsense is not asked for the whole backlog.
func (t *batchTrial) read(ctx context.Context, s *server, ids []string, limit int) (tickets []batchFetched) {
	failed, skipped := 0, 0
	for _, id := range ids {
		if len(tickets)+failed == limit {
			break
		}
		if ctx.Err() != nil {
			t.note("Stopped by a signal during the reading.")
			break
		}
		f, err := s.batchRead(id)
		if errors.Is(err, errBatchReadLater) {
			t.note("ClickUp stopped the reading. Tickets read before that: %d.", len(tickets))
			break
		}
		switch {
		case err != nil:
			failed++
		case batchSkipReason(f) != "", t.ledger.openBatchOf(f.Ticket.CustomID) != nil,
			slices.ContainsFunc(tickets, func(o batchFetched) bool { return o.Ticket.CustomID == f.Ticket.CustomID }):
			skipped++
		default:
			tickets = append(tickets, f)
		}
	}
	if failed > 0 {
		t.note("Tickets that could not be read: %d.", failed)
	}
	if skipped > 0 {
		t.note("Tickets that were read, but must not be filed: %d.", skipped)
	}
	return tickets
}

func (t *batchTrial) note(format string, a ...any) {
	t.notes = append(t.notes, fmt.Sprintf(format, a...))
}

// place makes the runs. Each one sees the groups of those before it. An answer
// that cannot be used costs its tickets only; any other failure ends the trial,
// because the next run would fail too.
func (t *batchTrial) place(ctx context.Context, clock func() time.Time, tickets []batchFetched) (failed bool) {
	for len(tickets) > 0 {
		if ctx.Err() != nil {
			t.note("Stopped by a signal, not tried: %s.", trialIDs(tickets))
			return true
		}
		n := batchRunFits(t.ledger.Batches, tickets)
		ps, spent, err := placeTickets(ctx, clock, t.model, t.effort, t.ledger.Batches, tickets[:n])
		run := batchTrialRun{n, spent, "ok"}
		if err != nil {
			run.result, failed = batchRunCode(err), true
			t.note("Run %d failed (%s): %s.", len(t.runs)+1, run.result, trialIDs(tickets[:n]))
		}
		t.runs = append(t.runs, run)
		if err != nil && !errors.Is(err, errBatchAnswer) {
			if n < len(tickets) {
				t.note("Not tried after that: %s.", trialIDs(tickets[n:]))
			}
			return true
		}
		applyPlacements(&t.ledger, ps, tickets[:n], clock().UTC())
		for _, p := range ps {
			t.placed[p.ID] = true
		}
		tickets = tickets[n:]
	}
	return failed
}

func trialIDs(tickets []batchFetched) string {
	ids := make([]string, len(tickets))
	for i, f := range tickets {
		ids[i] = f.Ticket.CustomID
	}
	return strings.Join(ids, ", ")
}

func (t *batchTrial) total() (cost string, took time.Duration) {
	known, unknown := 0.0, 0
	for _, r := range t.runs {
		took += r.spent.took
		if r.spent.cost < 0 {
			unknown++
		} else {
			known += r.spent.cost
		}
	}
	cost = batchCostText(known)
	if unknown > 0 {
		cost += fmt.Sprintf(" and %d unknown", unknown)
	}
	return cost, took
}

// report is the Markdown. The text of ClickUp and of the run is scrubbed: no
// line break, bracket or backtick is left in it.
func (t *batchTrial) report() string {
	var b, unsure strings.Builder
	cost, took := t.total()
	fmt.Fprintf(&b, "# Ticket batches: trial\n\nModel %s, effort %s. Backlog of %s.\nTickets grouped: %d. Runs: %d, %s, %.0f seconds.\n",
		t.model, t.effort, t.backlogAt.UTC().Format("2006-01-02 15:04 UTC"), len(t.placed), len(t.runs), cost, took.Seconds())
	for _, note := range t.notes {
		fmt.Fprintf(&b, "\n**%s**\n", note)
	}
	b.WriteString("\n## Groups\n")
	for _, batch := range t.ledger.Batches {
		if batch.Stage == batchDone || !slices.ContainsFunc(batch.Tickets, func(k batchTicket) bool { return t.placed[k.ID] }) {
			continue
		}
		batch = batch.clean()
		fmt.Fprintf(&b, "\n### %s (%s)\n\nArea: %s\nFiles: %s\n\n", batch.ID, batch.Stage, orDash(batch.Area), orDash(strings.Join(batch.Files, ", ")))
		for _, k := range batch.Tickets {
			if !t.placed[k.ID] {
				fmt.Fprintf(&b, "- %s %s (in the ledger already)\n", k.ID, k.Title)
				continue
			}
			line := fmt.Sprintf("- %s %s\n  - %s\n", k.ID, k.Title, orDash(k.Reason))
			b.WriteString(line)
			if k.Flag {
				unsure.WriteString(line)
			}
		}
	}
	b.WriteString("\n## Unsure\n\n" + strings.TrimSpace(orDash(unsure.String())) + "\n")
	b.WriteString("\n## Runs\n\n| Run | Tickets | Cost | Seconds | Result |\n|---|---|---|---|---|\n")
	asked := 0
	for i, r := range t.runs {
		asked += r.tickets
		fmt.Fprintf(&b, "| %d | %d | %s | %.0f | %s |\n", i+1, r.tickets, batchCostText(r.spent.cost), r.spent.took.Seconds(), r.result)
	}
	fmt.Fprintf(&b, "| Total | %d | %s | %.0f | |\n", asked, cost, took.Seconds())
	return b.String()
}
