package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// newTrialRig has n tickets in the backlog, DR-1 the oldest, and no config file.
func newTrialRig(t *testing.T, n int) (r *runRig, out string) {
	t.Helper()
	r = newRunRig(t)
	prev := batchTrialServer
	t.Cleanup(func() { batchTrialServer = prev })
	batchTrialServer = func(store *batchStore) *server {
		if store != r.store {
			t.Error("another ledger")
		}
		return r.say.s
	}
	r.answer = func(input string) (string, float64, error) {
		r.now = r.now.Add(7 * time.Second)
		return ownBatches(input), 0.05, nil
	}
	var tickets []clickupTicket
	for i := range n {
		id, dr := fmt.Sprintf("t%02d", i+1), fmt.Sprintf("DR-%d", i+1)
		tickets = append(tickets, brainTicket(id, dr))
		r.cu[id] = cuText(dr, "x")
	}
	r.backlog(time.Minute, tickets...)
	return r, filepath.Join(t.TempDir(), "trial.md")
}

func (r *runRig) report(path string) string {
	r.t.Helper()
	return string(batchTestBytes(r.t, path))
}

func wantAll(t *testing.T, text string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(text, p) {
			t.Errorf("no %q in\n%s", p, text)
		}
	}
}

func TestBatchTrialWritesNoLedger(t *testing.T) {
	r, out := newTrialRig(t, 5)
	r.seed(
		ticketBatch{Stage: batchWorking, Area: "reader: dates", Tickets: []batchTicket{{ID: "DR-90", Title: "Old one"}}},
		ticketBatch{Stage: batchWaiting, Tickets: []batchTicket{{ID: "DR-4", TaskID: "t04"}}},
	)
	r.trigger("t05", time.Hour)
	before := string(batchTestBytes(t, r.store.path))
	r.answer = func(input string) (string, float64, error) {
		r.now = r.now.Add(7 * time.Second)
		return answerJSON(
			batchPlacement{ID: "DR-5", Batch: "b1", Area: "x", Files: []string{"a.ts"}, Reason: "Same rule."},
			batchPlacement{ID: "DR-3", Batch: "new:1", Area: "graph: edges", Reason: "Alone."},
			batchPlacement{ID: "DR-2", Batch: "b1", Area: "maybe", Reason: "Not clear.", Unsure: true}), 0.05, nil
	}
	stdout := r.ok("trial", "--limit", "3", "--out", out)
	if after := string(batchTestBytes(t, r.store.path)); after != before {
		t.Errorf("the ledger changed:\n%s", after)
	}
	r.wantTriggers("t05")
	r.wantRuns(1)
	if !slices.Equal(r.reads, []string{"t05", "t03", "t02"}) { // the newest, without the filed one
		t.Errorf("read %q", r.reads)
	}
	report := r.report(out)
	wantAll(t, report, "Model opus, effort medium.", "Tickets grouped: 3. Runs: 1, $0.0500, 7 seconds.",
		"### b1 (working)\n\nArea: reader: dates\nFiles: a.ts\n\n- DR-90 Old one (in the ledger already)\n- DR-5 Fix the thing\n  - Same rule.\n",
		"### b3 (waiting)\n\nArea: graph: edges\n", "### b4 (waiting)\n\nArea: maybe\n",
		"## Unsure\n\n- DR-2 Fix the thing\n  - Not clear.\n", "| 1 | 3 | $0.0500 | 7 | ok |\n", "| Total | 3 | $0.0500 | 7 |")
	if strings.Contains(report, "b2") {
		t.Errorf("a batch without a new ticket is in\n%s", report)
	}
	wantAll(t, stdout, "tickets grouped: 3, runs: 1, $0.0500, 7 s: "+out)
	if st, err := os.Stat(out); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("report %v, %v", st, err)
	}

	// The texts are saved: neither filing nor a second trial reads them again.
	r.refused(1, "exists already", "trial", "--limit", "3", "--out", out)
	r.wantRuns(1)
	if r.report(out) != report {
		t.Error("the report changed")
	}
	if err := os.Chmod(out, 0o644); err != nil {
		t.Fatal(err)
	}
	batchTestWrite(t, out, strings.Repeat("old ", 9999))
	r.ok("trial", "--limit", "3", "--out", out, "--force")
	r.wantReads(3)
	if st, _ := os.Stat(out); st.Mode().Perm() != 0o600 || strings.Contains(r.report(out), "old ") {
		t.Errorf("report %v", st)
	}
}

func TestBatchTrialSeveralRuns(t *testing.T) {
	r, out := newTrialRig(t, 14)
	r.cfg.Model, r.cfg.Effort = "claude-sonnet-5-5", "low"
	r.ok("trial", "--out", out, "--model", "claude-sonnet-5-5", "--effort=low")
	r.wantRuns(2)
	if got := asked(r.inputs[1]); !slices.Equal(got, []string{"DR-4", "DR-3", "DR-2", "DR-1"}) {
		t.Errorf("second run %q", got)
	}
	wantAll(t, r.inputs[1], "b1 waiting\narea: area of DR-14\n", "DR-14  Fix the thing\n")
	wantAll(t, r.report(out), "Model claude-sonnet-5-5, effort low.", "| 1 | 10 | $0.0500 | 7 | ok |\n| 2 | 4 | $0.0500 | 7 | ok |\n| Total | 14 | $0.1000 | 14 |", "## Unsure\n\n-\n")
	if exists(r.store.path) {
		t.Error("a ledger was written")
	}
	if log := r.log(); log != "" {
		t.Errorf("log %q", log)
	}
}

func TestBatchTrialReadStop(t *testing.T) {
	r, out := newTrialRig(t, 5)
	r.say.s.clickup.fetchStatus = func(_ context.Context, id string) (string, error) {
		r.reads = append(r.reads, id)
		switch id {
		case "t04":
			return "", exitErr(t, 4)
		case "t02":
			return "", exitErr(t, 3)
		}
		return r.cu[id], nil
	}
	r.ok("trial", "--out", out)
	r.wantReads(4)
	if got := asked(r.inputs[0]); !slices.Equal(got, []string{"DR-5", "DR-3"}) {
		t.Errorf("asked for %q", got)
	}
	wantAll(t, r.report(out), "**ClickUp stopped the reading. Tickets read before that: 2.**", "**Tickets that could not be read: 1.**")
}

// A failed read counts against the limit, a ticket that must not be filed does
// not.
func TestBatchTrialReadsAreBounded(t *testing.T) {
	r, out := newTrialRig(t, 9)
	batchTestWrite(t, batchPolicyPath(), `{"excludedLists":{"77":"BIPs"}}`)
	r.cu["t09"] = strings.Replace(r.cu["t09"], "(901818284529)", "(77)", 1)
	r.cu["t08"] = "nonsense"
	r.ok("trial", "--out", out, "--limit", "3")
	if !slices.Equal(r.reads, []string{"t09", "t08", "t07", "t06"}) {
		t.Errorf("read %q", r.reads)
	}
	wantAll(t, r.report(out), "**Tickets that were read, but must not be filed: 1.**")
}

func TestBatchTrialFailedRuns(t *testing.T) {
	r, out := newTrialRig(t, 25)
	r.answer = func(input string) (string, float64, error) {
		switch len(r.inputs) {
		case 1:
			return "no", 0.03, nil
		case 2:
			return ownBatches(input), 0.05, nil
		}
		return "", 0.01, errors.New("secret")
	}
	code, stdout, errOut := r.run("trial", "--out", out, "--limit", "25")
	if code != 3 || !strings.Contains(errOut, "see the report") || !strings.Contains(stdout, "tickets grouped: 10, runs: 3, $0.0900") {
		t.Errorf("%d, %q, %q", code, stdout, errOut)
	}
	report := r.report(out)
	wantAll(t, report, "**Run 1 failed (answer cannot be used): DR-25, ", "**Run 3 failed (start): DR-5, DR-4, DR-3, DR-2, DR-1.**",
		"| 1 | 10 | $0.0300 | 0 | answer cannot be used |", "- DR-15 Fix the thing", "| Total | 25 | $0.0900 |")
	if strings.Contains(report, "secret") {
		t.Error("the error text is in the report")
	}

	// A usage limit on the first run: the others are not tried.
	r.answer = func(string) (string, float64, error) { return "", 0, errBatchRefused }
	r.inputs = nil
	if code, _, _ := r.run("trial", "--out", out, "--limit", "25", "--force"); code != 3 {
		t.Errorf("code %d", code)
	}
	r.wantRuns(1)
	wantAll(t, r.report(out), "**Not tried after that: DR-15, ")
}

func TestBatchTrialRefusals(t *testing.T) {
	r, out := newTrialRig(t, 2)
	for _, args := range [][]string{
		{}, {"--out", ""}, {"DR-1", "--out", out}, {"--out", out, "--limit", "0"}, {"--out", out, "--limit", "201"}, {"--out", out, "--limit", "x"},
		{"--out", out, "--model=--resume"}, {"--out", out, "--model", "a b"}, {"--out", out, "--model", ""}, {"--out", out, "--effort", "huge"},
	} {
		r.refused(2, "wrong arguments", append([]string{"trial"}, args...)...)
	}
	r.refused(3, "no such file", "trial", "--out", filepath.Join(filepath.Dir(out), "none", "x.md"))
	batchTestWrite(t, batchSnapshotPath(), "{oops")
	r.refused(3, "batch snapshot", "trial", "--out", out)
	if err := os.Remove(batchSnapshotPath()); err != nil {
		t.Fatal(err)
	}
	r.refused(3, "no backlog snapshot", "trial", "--out", out)
	r.backlog(0)
	batchTestWrite(t, batchPolicyPath(), "{oops")
	r.refused(3, "fleet policy", "trial", "--out", out)
	r.wantReads(0)
	r.wantRuns(0)
	if exists(out) {
		t.Error("a refused trial left a file")
	}
}

func TestBatchTrialStopped(t *testing.T) {
	r, out := newTrialRig(t, 25)
	fakeClaude(t, "exec sleep 30")
	first := r.answer
	r.answer = func(input string) (string, float64, error) {
		if len(r.inputs) == 1 {
			return first(input)
		}
		time.AfterFunc(200*time.Millisecond, func() { _ = syscall.Kill(os.Getpid(), syscall.SIGTERM) })
		return runBatchClaude(r.ctx, "opus", "low", input)
	}
	start := time.Now()
	code, stdout, _ := r.run("trial", "--out", out, "--limit", "25")
	if code != 3 || time.Since(start) > 20*time.Second || !strings.Contains(stdout, "tickets grouped: 10, runs: 2, $0.0500 and 1 unknown") {
		t.Errorf("%d after %v, %q", code, time.Since(start), stdout)
	}
	r.wantRuns(2)
	wantAll(t, r.report(out), "Tickets grouped: 10. Runs: 2, $0.0500 and 1 unknown", "**Run 2 failed (stopped): DR-15, ", "**Not tried after that: DR-5, ",
		"| 2 | 10 | unknown | 0 | stopped |", "- DR-25 Fix the thing")
}

// A stop between two reads: what was read is not paid for.
func TestBatchTrialStoppedWhileReading(t *testing.T) {
	r, out := newTrialRig(t, 5)
	r.during = func(context.Context) {
		if len(r.reads) == 2 {
			_ = syscall.Kill(os.Getpid(), syscall.SIGINT)
			time.Sleep(100 * time.Millisecond)
		}
	}
	if code, _, _ := r.run("trial", "--out", out); code != 3 {
		t.Errorf("code %d", code)
	}
	r.wantReads(2)
	r.wantRuns(0)
	wantAll(t, r.report(out), "**Stopped by a signal")
}
