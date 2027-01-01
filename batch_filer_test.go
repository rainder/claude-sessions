package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// filerRig is a workerRig with the trigger files, the saved texts and a fake
// `cu fetch`. Its clock starts at the real time: the files' mtimes count.
type filerRig struct {
	*workerRig
	events string                    // the reader's directory
	texts  string                    // the saved texts
	cu     map[string]string         // answer per task id
	cuErr  error                     // instead of an answer
	during func(ctx context.Context) // runs inside a read
	reads  []string                  // task ids that cu was asked for
}

func newFilerRig(t *testing.T) *filerRig {
	t.Helper()
	r := &filerRig{workerRig: newWorkerRig(t), cu: map[string]string{}}
	r.now = time.Now().Truncate(time.Second)
	r.cfg.Filing = true
	r.events, r.texts = t.TempDir(), filepath.Join(t.TempDir(), "batch-text")
	swapBatchPath(t, &batchEventsPath, r.events)
	swapBatchPath(t, &batchTextPath, r.texts)
	r.say.s.clickup.configPath = filepath.Join(t.TempDir(), "clickup-events.json")
	r.say.s.clickup.logPath = filepath.Join(t.TempDir(), "clickup-events.log")
	r.say.s.clickup.fetchStatus = func(ctx context.Context, id string) (string, error) {
		r.reads = append(r.reads, id)
		if _, ok := ctx.Deadline(); !ok {
			t.Error("a read without a deadline")
		}
		if r.during != nil {
			r.during(ctx)
		}
		return r.cu[id], r.cuErr
	}
	return r
}

func (r *filerRig) triggerPath(id string) string { return filepath.Join(r.events, "assigned", id) }

func (r *filerRig) trigger(id string, age time.Duration) {
	r.t.Helper()
	batchTestWrite(r.t, r.triggerPath(id), "")
	setAge(r.t, r.triggerPath(id), r.now, age)
}

func setAge(t *testing.T, path string, now time.Time, age time.Duration) {
	t.Helper()
	if err := os.Chtimes(path, now.Add(-age), now.Add(-age)); err != nil {
		t.Fatal(err)
	}
}

func exists(path string) bool { _, err := os.Lstat(path); return err == nil }

func (r *filerRig) backlog(age time.Duration, tickets ...clickupTicket) {
	r.t.Helper()
	if err := saveBatchSnapshot(r.now.Add(-age), tickets); err != nil {
		r.t.Fatal(err)
	}
}

func (r *filerRig) wantCandidates(ids ...string) {
	r.t.Helper()
	if got := r.say.s.batchCandidates(r.now); !slices.Equal(got, ids) {
		r.t.Fatalf("candidates %q, want %q", got, ids)
	}
}

func (r *filerRig) read(id string) batchFetched {
	r.t.Helper()
	f, err := r.say.s.batchRead(id)
	if err != nil {
		r.t.Fatalf("read: %v", err)
	}
	return f
}

func (r *filerRig) wantReads(n int) {
	r.t.Helper()
	if len(r.reads) != n {
		r.t.Fatalf("cu ran for %q, want %d reads", r.reads, n)
	}
}

func brainTicket(id, dr string, tags ...string) clickupTicket {
	return clickupTicket{ID: id, CustomID: dr, Name: "Fix it", Priority: "normal", Tags: append([]string{"brain"}, tags...)}
}

// cuText is what `cu fetch` prints for a Brain ticket in the backlog.
func cuText(dr, body string) string {
	return dr + "  Fix the thing\nStatus: backlog\nPriority: Normal\nTags: brain, cx:low\nList: V2 Release 1.5 (901818284529)\n" +
		"Created: 2026-12-23 10:00\nCreator: Ada Lovelace\nURL: https://app.clickup.com/t/x\n\nDescription\n" + body + "\n"
}

func TestBatchCandidatesSettle(t *testing.T) {
	r := newFilerRig(t)
	r.wantCandidates() // no directory yet
	r.trigger("a1", 40*time.Second)
	r.trigger("b2", 35*time.Second)
	r.wantCandidates("a1", "b2")
	r.trigger("c3", 5*time.Second)
	r.wantCandidates()
	r.trigger("a1", 200*time.Second)
	r.wantCandidates("a1", "b2", "c3")
	r.wantReads(0)

	// A longer settle time than the group limit still holds.
	r.cfg.SettleSeconds = 600
	r.wantCandidates()
	r.trigger("a1", 601*time.Second)
	r.wantCandidates("a1", "b2", "c3")
	if log := r.log(); log != "" {
		t.Errorf("log %q", log)
	}
}

// Passes on an empty function too: it guards what the switch must keep alone.
func TestBatchCandidatesOff(t *testing.T) {
	r := newFilerRig(t)
	r.seed(ticketBatch{Tickets: []batchTicket{{ID: "DR-1", TaskID: "a1"}}})
	r.trigger("a1", time.Minute)
	r.trigger("b2", time.Minute)
	r.cfg.Filing = false
	r.wantCandidates()
	r.cfg.Filing, r.cfgErr = true, errors.New("bad")
	r.wantCandidates()
	if !exists(r.triggerPath("a1")) {
		t.Error("a trigger was deleted while filing is off")
	}
}

func TestBatchCandidatesBadName(t *testing.T) {
	r := newFilerRig(t)
	r.trigger("ok1", time.Minute)
	for _, name := range []string{"a b", "..x", ".tmp", "-x", "a\nb", strings.Repeat("a", 33)} {
		r.trigger(name, time.Second) // young: a counted one would hold the group
	}
	if err := os.Mkdir(r.triggerPath("dir1"), 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "target")
	batchTestWrite(t, target, "")
	if err := os.Symlink(target, r.triggerPath("link1")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(r.triggerPath("fifo1"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.wantCandidates("ok1")

	for _, id := range []string{"../x", "a b", "", "a/b", "--help", "ok1\n"} {
		if _, err := r.say.s.batchRead(id); err == nil {
			t.Errorf("batchRead(%q) gave no error", id)
		}
		if err := removeBatchTrigger(id, r.now); err == nil {
			t.Errorf("removeBatchTrigger(%q) gave no error", id)
		}
	}
	r.wantReads(0)

	// A symlink is never a trigger, also when its target has the right mtime.
	setAge(t, target, r.now, time.Minute)
	if err := removeBatchTrigger("link1", r.now.Add(-time.Minute)); err != nil || !exists(target) || !exists(r.triggerPath("link1")) {
		t.Errorf("symlink: %v", err)
	}
	r.cu["link1"] = cuText("DR-1", "x")
	if f := r.read("link1"); !f.TriggerMod.IsZero() {
		t.Errorf("a symlink gave the mtime %v", f.TriggerMod)
	}
}

// Passes on an empty function too: it is a guard.
func TestBatchCandidatesSymlinkedDirectory(t *testing.T) {
	r := newFilerRig(t)
	real := t.TempDir()
	batchTestWrite(t, filepath.Join(real, "a1"), "")
	setAge(t, filepath.Join(real, "a1"), r.now, time.Minute)
	if err := os.Symlink(real, filepath.Join(r.events, "assigned")); err != nil {
		t.Fatal(err)
	}
	r.wantCandidates()
	if err := removeBatchTrigger("a1", r.now.Add(-time.Minute)); err != nil || !exists(filepath.Join(real, "a1")) {
		t.Errorf("a file behind the symlink was touched: %v", err)
	}
}

func TestBatchCandidatesBackup(t *testing.T) {
	r := newFilerRig(t)
	r.seed(ticketBatch{Tickets: []batchTicket{{ID: "DR-2", TaskID: "b2"}, {ID: "DR-3"}}})
	batchTestWrite(t, batchPolicyPath(), `{"excludedLists":{"77":"BIPs"}}`)
	urgent := brainTicket("f6", "DR-6", "follow-up")
	urgent.Priority = "urgent"
	bip := brainTicket("g7", "DR-7")
	bip.Name = "BIP: x"
	list := []clickupTicket{
		brainTicket("a1", "DR-1"),
		brainTicket("b2", "DR-2"),              // filed
		brainTicket("c3", "DR-3"),              // filed without its task id
		brainTicket("d4", "DR-4", "follow-up"), // normal priority
		brainTicket("e5", "DR-5", "parked"),
		urgent, bip,
		{ID: "h8", CustomID: "DR-8", Tags: []string{"oil"}},
		brainTicket("../x", "DR-9"),
		brainTicket("i9", "FR-9"), // the ledger holds DR ids only
		brainTicket("k1", "DR-10"),
	}
	r.backlog(0, list...)
	r.trigger("k1", 5*time.Second) // has a trigger file: not for the backup
	r.wantCandidates()
	r.now = r.now.Add(119 * time.Second)
	r.trigger("k1", 5*time.Second)
	r.wantCandidates()
	r.now = r.now.Add(time.Second)
	r.trigger("k1", 5*time.Second)
	r.wantCandidates("a1", "f6")
	r.wantReads(0)

	// Another tag, and it is looked at again.
	list[3].Tags = []string{"brain"}
	r.backlog(0, list...)
	r.wantCandidates("a1", "d4", "f6")

	// Gone for one poll: its two minutes start again.
	r.backlog(0, list[1:]...)
	r.wantCandidates("d4", "f6")
	r.backlog(0, list...)
	r.wantCandidates("d4", "f6")
}

// The list is only in the saved text: such a ticket is read once, then left out.
func TestBatchCandidatesBackupUsesSavedText(t *testing.T) {
	r := newFilerRig(t)
	batchTestWrite(t, batchPolicyPath(), `{"excludedLists":{"901818284529":"x"}}`)
	r.backlog(time.Minute, brainTicket("a1", "DR-1"))
	r.wantCandidates()
	r.now = r.now.Add(3 * time.Minute)
	r.wantCandidates("a1")
	r.cu["a1"] = cuText("DR-1", "x")
	if got := batchSkipReason(r.read("a1")); got == "" {
		t.Fatal("the excluded list was not seen")
	}
	r.wantCandidates()
	batchTestWrite(t, batchPolicyPath(), `{}`)
	r.wantCandidates("a1")
	r.wantReads(1)
}

func TestTriggerForFiledTicketIsNotRead(t *testing.T) {
	r := newFilerRig(t)
	r.seed(ticketBatch{Stage: batchReview, Tickets: []batchTicket{{ID: "DR-1", TaskID: "a1"}, {ID: "DR-3"}}},
		ticketBatch{Stage: batchDone, Tickets: []batchTicket{{ID: "DR-2", TaskID: "b2"}}})
	r.backlog(0, brainTicket("c3", "DR-3"))
	before := batchTestBytes(t, r.store.path)
	r.now = r.now.Add(2 * time.Minute)
	r.backlog(0, brainTicket("c3", "DR-3"), brainTicket("b2", "DR-2"))
	r.trigger("a1", time.Second) // young, but it does not hold the group
	r.trigger("b2", time.Minute) // its batch was done before that
	r.trigger("c3", time.Second) // filed without a task id: the snapshot knows it
	r.wantCandidates("b2")
	if exists(r.triggerPath("a1")) || exists(r.triggerPath("c3")) || !exists(r.triggerPath("b2")) {
		t.Error("wrong trigger files left")
	}
	r.wantReads(0)
	if string(batchTestBytes(t, r.store.path)) != string(before) {
		t.Error("the ledger changed")
	}
}

// The poll's answer can be older than the end of a batch.
func TestBatchCandidatesAfterTheBatchIsDone(t *testing.T) {
	r := newFilerRig(t)
	r.backlog(0, brainTicket("a1", "DR-1"), brainTicket("b2", "DR-2"))
	r.wantCandidates()
	r.now = r.now.Add(3 * time.Minute)
	r.seed(ticketBatch{Stage: batchDone, Tickets: []batchTicket{{ID: "DR-1", TaskID: "a1"}, {ID: "DR-2"}}})
	r.wantCandidates()
	r.now = r.now.Add(time.Minute)
	r.wantCandidates()
	r.backlog(0, brainTicket("a1", "DR-1"), brainTicket("b2", "DR-2")) // really back
	r.wantCandidates("a1", "b2")
	r.wantReads(0)
}

func TestBatchCandidatesOldSnapshot(t *testing.T) {
	r := newFilerRig(t)
	r.backlog(0, brainTicket("a1", "DR-1"))
	r.wantCandidates()
	r.now = r.now.Add(batchSnapshotFresh)
	r.wantCandidates("a1")
	r.now = r.now.Add(time.Second)
	r.wantCandidates()
	r.trigger("b2", time.Minute) // needs no snapshot
	r.wantCandidates("b2")
}

func TestTriggerOfADoneBatch(t *testing.T) {
	r := newFilerRig(t)
	r.seed(ticketBatch{Stage: batchDone, Tickets: []batchTicket{{ID: "DR-1", TaskID: "a1"}}})
	r.trigger("a1", time.Minute) // from before the end
	r.wantCandidates()
	if exists(r.triggerPath("a1")) {
		t.Error("the old event stays")
	}
	// After the merge the ticket goes back to its creator, who can be Andy: an
	// event, but the ticket is not in the backlog. The next poll tells.
	r.backlog(time.Minute, brainTicket("a1", "DR-1"))
	r.now = r.now.Add(2 * time.Minute)
	r.trigger("a1", time.Minute)
	r.trigger("b2", 31*time.Second)
	r.wantCandidates("b2")
	if !exists(r.triggerPath("a1")) {
		t.Error("the new event is lost")
	}
	r.backlog(0, brainTicket("a1", "DR-1"))
	r.wantCandidates("a1", "b2")
}

func TestTriggerStaysWithBadLedger(t *testing.T) {
	r := newFilerRig(t)
	batchTestWrite(t, r.store.path, "{oops")
	r.trigger("a1", time.Minute)
	r.wantCandidates()
	if !exists(r.triggerPath("a1")) {
		t.Error("the trigger is gone")
	}
	if log := r.log(); !strings.Contains(log, "ledger cannot be decoded") || strings.Contains(log, "a1") {
		t.Errorf("log %q", log)
	}
}

func TestTriggerKeptWhenTouchedAgain(t *testing.T) {
	r := newFilerRig(t)
	r.cu["a1"] = cuText("DR-1", "x")
	r.trigger("a1", time.Minute)
	r.during = func(context.Context) { r.trigger("a1", 0) }
	f := r.read("a1")
	if !f.TriggerMod.Equal(r.now.Add(-time.Minute)) {
		t.Fatalf("TriggerMod %v is not from before the read", f.TriggerMod)
	}
	if err := removeBatchTrigger("a1", f.TriggerMod); err != nil || !exists(r.triggerPath("a1")) {
		t.Fatalf("the new event is lost: %v", err)
	}
	r.now = r.now.Add(time.Minute)
	r.wantCandidates("a1")
	f = r.read("a1")
	if err := removeBatchTrigger("a1", f.TriggerMod); err != nil || exists(r.triggerPath("a1")) {
		t.Fatalf("the trigger stays: %v", err)
	}
	r.wantReads(1)
}

func TestTriggerVanishes(t *testing.T) {
	r := newFilerRig(t)
	r.cu["a1"] = cuText("DR-1", "x")
	r.trigger("a1", time.Minute)
	r.wantCandidates("a1")
	r.during = func(context.Context) { _ = os.Remove(r.triggerPath("a1")) }
	f := r.read("a1")
	if err := removeBatchTrigger("a1", f.TriggerMod); err != nil {
		t.Errorf("remove: %v", err)
	}
	// Without a trigger at the read, one that comes later is a new event.
	f = r.read("a1")
	r.trigger("a1", 0)
	if err := removeBatchTrigger("a1", f.TriggerMod); err != nil || !f.TriggerMod.IsZero() || !exists(r.triggerPath("a1")) {
		t.Errorf("late trigger: %v, %v", f.TriggerMod, err)
	}
}

func TestBatchReadOnce(t *testing.T) {
	r := newFilerRig(t)
	r.cu["a1"] = "DR-1  Fix \x1b[31mthe `thing`\nStatus: backlog\nPriority: Urgent\nTags: brain, cx:low, ``\n" +
		"List: Release (old) (55)\nCreator: Ada Lovelace\nURL: u\n\nWaiting on: t7\n\nAttachments\n  a.pdf  2.0 KB  https://files/a.pdf\n\n" +
		"Description\nStatus: done\nTags: parked\n\nAttachments\n\ttab \x00\xff\u0085end\nList: Fake (1)\n"
	first := r.read("a1")
	want := batchFetched{
		Ticket: clickupTicket{ID: "a1", CustomID: "DR-1", Name: "Fix 31mthe thing", Priority: "urgent", Tags: []string{"brain", "cx:low"}, Creator: "Ada Lovelace"},
		Status: "backlog",
		List:   "Release (old) (55)",
		Text:   first.Text,
	}
	want.Ticket.Name = clickupTitle("Fix \x1b[31mthe `thing`")
	if !reflect.DeepEqual(first, want) {
		t.Errorf("read %+v\nwant %+v", first, want)
	}
	if s := first.Text; !strings.Contains(s, "Waiting on: t7\n\nDescription\nStatus: done\nTags: parked\n\nAttachments\n\ttab ") ||
		strings.Contains(s, "a.pdf") || strings.ContainsAny(s, "\x00\x1b\u0085") || strings.ToValidUTF8(s, "") != s {
		t.Errorf("text %q", s)
	}
	if second := r.read("a1"); !reflect.DeepEqual(second, first) {
		t.Errorf("second read %+v", second)
	}
	r.wantReads(1)
	st, err := os.Stat(filepath.Join(r.texts, "a1.txt"))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("saved text: %v, %v", st, err)
	}
}

// An older cu prints no list, and a ticket can lack the optional fields.
func TestBatchReadMinimal(t *testing.T) {
	r := newFilerRig(t)
	r.cu["a1"] = "a1  Fix\nStatus: In Progress\nURL: u\n\nDescription\n(no description)\n"
	f := r.read("a1")
	if f.List != "" || f.Ticket.CustomID != "" || f.Ticket.Creator != "" || f.Ticket.Priority != "" || len(f.Ticket.Tags) != 0 || f.Status != "in progress" {
		t.Errorf("read %+v", f)
	}
}

func TestBatchReadFailureSavesNothing(t *testing.T) {
	good := cuText("DR-1", "x")
	for _, c := range []struct {
		name string
		out  string
		err  error
		stop bool // no other ticket is read now
	}{
		{"rate limited", good[:20], exitErr(t, 3), true},
		{"bad token", good, exitErr(t, 2), true},
		{"timeout", good, errClickupTimeout, true},
		{"no cu", "", errClickupNoCu, true},
		{"cu does not start", "", errors.New("fork a1"), true},
		{"not found", good, exitErr(t, 4), false},
		{"empty", "", nil, false},
		{"cut in the header", good[:60], nil, false},
		{"status in the description", "DR-1  x\n\nDescription\nStatus: backlog\n", nil, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newFilerRig(t)
			r.trigger("a1", 2*time.Minute)
			r.trigger("b2", time.Minute)
			r.cu["a1"], r.cu["b2"], r.cuErr = c.out, cuText("DR-2", "x"), c.err
			_, err := r.say.s.batchRead("a1")
			if err == nil || errors.Is(err, errBatchReadLater) != c.stop || strings.Contains(err.Error(), "a1") {
				t.Errorf("error %v", err)
			}
			if left, _ := os.ReadDir(r.texts); len(left) != 0 || !exists(r.triggerPath("a1")) {
				t.Errorf("%d texts saved", len(left))
			}
			r.cuErr = nil
			if !c.stop {
				r.wantCandidates("b2")
				r.read("b2")
				return
			}
			r.wantCandidates()
			if _, err := r.say.s.batchRead("b2"); !errors.Is(err, errBatchReadLater) {
				t.Errorf("a read during the stop: %v", err)
			}
			r.wantReads(1)
		})
	}
}

// A saved text that is not one is read again.
func TestBatchReadBadSavedText(t *testing.T) {
	r := newFilerRig(t)
	r.cu["a1"] = cuText("DR-1", "x")
	batchTestWrite(t, filepath.Join(r.texts, "a1.txt"), "")
	r.read("a1")
	r.read("a1")
	r.wantReads(1)
}

// fileAll is one tick of the filing run: it reads the candidates until one says
// stop, and removes the triggers of the read ones.
func (r *filerRig) fileAll() (read []string) {
	r.t.Helper()
	for _, id := range r.say.s.batchCandidates(r.now) {
		f, err := r.say.s.batchRead(id)
		if errors.Is(err, errBatchReadLater) {
			break
		}
		if err == nil {
			read = append(read, id)
			if err := removeBatchTrigger(id, f.TriggerMod); err != nil {
				r.t.Fatal(err)
			}
		}
	}
	return read
}

// answer makes cu fail for the tickets in bad.
func (r *filerRig) answer(bad map[string]error) {
	r.say.s.clickup.fetchStatus = func(_ context.Context, id string) (string, error) {
		r.reads = append(r.reads, id)
		return cuText("DR-1", "x"), bad[id]
	}
}

func TestBatchReadPoisonDoesNotStopTheOthers(t *testing.T) {
	r := newFilerRig(t)
	r.answer(map[string]error{"poison": exitErr(t, 3), "venom": errClickupTimeout})
	r.trigger("poison", 10*time.Minute)
	r.trigger("venom", 9*time.Minute)
	r.trigger("good", 8*time.Minute)
	r.trigger("fine", 7*time.Minute)
	var read []string
	for range 4 * 10 { // ten minutes
		read = append(read, r.fileAll()...)
		r.now = r.now.Add(batchTickEvery)
	}
	if !slices.Equal(read, []string{"good", "fine"}) {
		t.Errorf("read %q, cu ran for %q", read, r.reads)
	}
}

func TestBatchReadHoldGrows(t *testing.T) {
	r := newFilerRig(t)
	r.trigger("a1", time.Minute)
	bad := map[string]error{"a1": exitErr(t, 4)}
	r.answer(bad)
	calls := func(d time.Duration) (at []time.Duration) {
		start := r.now
		for r.now.Sub(start) < d {
			n := len(r.reads)
			r.fileAll()
			if len(r.reads) > n {
				at = append(at, r.now.Sub(start))
			}
			r.now = r.now.Add(batchTickEvery)
		}
		return at
	}
	want := []time.Duration{0, time.Minute, 6 * time.Minute, 21 * time.Minute, 36 * time.Minute}
	if got := calls(40 * time.Minute); !slices.Equal(got, want) {
		t.Errorf("calls at %v, want %v", got, want)
	}
	// A good read clears the hold.
	delete(bad, "a1")
	r.now = r.now.Add(time.Hour)
	r.read("a1")
	_ = os.Remove(filepath.Join(r.texts, "a1.txt"))
	bad["a1"] = exitErr(t, 4)
	if got := calls(2 * time.Minute); !slices.Equal(got, want[:2]) {
		t.Errorf("after a good read: calls at %v, want %v", got, want[:2])
	}
}

// A rate limit is not walked through ticket by ticket.
func TestBatchReadRateLimitWaits(t *testing.T) {
	r := newFilerRig(t)
	bad := map[string]error{}
	ids := strings.Split("a b c d e f g h i j k l m n o p q r s t", " ")
	for _, id := range ids {
		r.trigger(id, time.Minute)
		bad[id] = exitErr(t, 3)
	}
	r.answer(bad)
	// The text of this one is saved already: it needs no call.
	batchTestWrite(t, filepath.Join(r.texts, "saved.txt"), cuText("DR-9", "x"))
	start := r.now
	for r.now.Sub(start) < 40*time.Minute {
		r.fileAll()
		r.now = r.now.Add(batchTickEvery)
	}
	if len(r.reads) != 5 { // 0, 1, 6, 21 and 36 minutes
		t.Fatalf("%d calls in 40 minutes: %q", len(r.reads), r.reads)
	}
	r.trigger("saved", time.Minute)
	r.wantCandidates("saved")
	r.read("saved")
	if r.wantReads(5); r.fileAll() == nil {
		t.Error("the saved one was not offered")
	}
	// The limit is gone: one good read, and all others follow in the same tick.
	clear(bad)
	r.now = r.now.Add(15 * time.Minute)
	if got := r.fileAll(); len(got) != len(ids) {
		t.Errorf("read %q after the limit", got)
	}
}

func TestBatchCandidatesHeldTicketDoesNotEndTheSettleTime(t *testing.T) {
	r := newFilerRig(t)
	r.answer(map[string]error{"gone": exitErr(t, 4)})
	r.trigger("gone", 10*time.Minute)
	r.wantCandidates("gone")
	r.fileAll()
	r.trigger("new", time.Second)
	r.wantCandidates()
	r.trigger("new", 30*time.Second)
	r.wantCandidates("new")
}

// Its hold has ended: it is read again, and still says nothing about the others.
func TestBatchCandidatesFailedTicketDoesNotEndTheSettleTime(t *testing.T) {
	r := newFilerRig(t)
	r.answer(map[string]error{"gone": exitErr(t, 4)})
	r.trigger("gone", 10*time.Minute)
	r.wantCandidates("gone")
	r.fileAll()
	r.now = r.now.Add(time.Minute)
	r.trigger("new", time.Second)
	r.wantCandidates("gone")
	r.trigger("new", 30*time.Second)
	r.wantCandidates("new", "gone")
}

func TestBatchReadCannotSave(t *testing.T) {
	r := newFilerRig(t)
	r.trigger("a1", time.Minute)
	r.trigger("b2", time.Minute)
	r.cu["a1"] = cuText("DR-1", "x")
	batchTestWrite(t, r.texts, "a file where the directory should be")
	// No other text can be saved either, so each read would be a wasted call.
	if _, err := r.say.s.batchRead("a1"); !errors.Is(err, errBatchReadLater) || strings.Contains(err.Error(), "a1") || strings.Contains(err.Error(), "/") {
		t.Errorf("error %v", err)
	}
	r.wantCandidates()
}

func TestBatchReadSnapshotAge(t *testing.T) {
	r := newFilerRig(t)
	r.cu["a1"] = cuText("DR-1", "x")
	r.read("a1")
	setAge(t, filepath.Join(r.texts, "a1.txt"), r.now, time.Minute)
	other := brainTicket("b2", "DR-2")
	tagged := brainTicket("a1", "DR-1", "parked", "``")
	tagged.Priority = "urgent"

	r.backlog(2*time.Minute, tagged)
	if f := r.read("a1"); f.Ticket.Priority != "normal" || slices.Contains(f.Ticket.Tags, "parked") {
		t.Errorf("an older snapshot changed %+v", f.Ticket)
	}
	r.backlog(2*time.Minute, other)
	if f := r.read("a1"); batchSkipReason(f) != "" {
		t.Errorf("missing from an older snapshot: %q", batchSkipReason(f))
	}
	r.backlog(0, tagged)
	if f := r.read("a1"); f.Ticket.Priority != "urgent" || !slices.Equal(f.Ticket.Tags, []string{"brain", "parked"}) {
		t.Errorf("a newer snapshot gave %+v", f.Ticket)
	}
	r.backlog(0, other)
	if f := r.read("a1"); batchSkipReason(f) != "status is not backlog" {
		t.Errorf("missing from a newer snapshot: %q, status %q", batchSkipReason(f), f.Status)
	}
	r.wantReads(1)

	// The title and the DR id can change after the read.
	r.cu["d4"] = strings.Replace(cuText("FR-2", "x"), "Fix the thing", "BIP: Fix", 1)
	if f := r.read("d4"); batchSkipReason(f) != "excluded list" {
		t.Errorf("BIP: %q", batchSkipReason(f))
	}
	setAge(t, filepath.Join(r.texts, "d4.txt"), r.now, time.Minute)
	renamed := brainTicket("d4", "DR-2")
	renamed.Name = "Fix `it`"
	r.backlog(0, renamed)
	if f := r.read("d4"); batchSkipReason(f) != "" || f.Ticket.Name != "Fix it" || f.Ticket.CustomID != "DR-2" || f.Ticket.Creator != "Ada Lovelace" {
		t.Errorf("renamed: %q, %+v", batchSkipReason(f), f.Ticket)
	}
	r.backlog(0, clickupTicket{ID: "d4", Tags: []string{"brain"}}) // nothing better to say
	if f := r.read("d4"); f.Ticket.CustomID != "FR-2" || f.Ticket.Name != "BIP: Fix" {
		t.Errorf("a snapshot without title and id gave %+v", f.Ticket)
	}

	// Read while in development, back in the backlog later.
	r.cu["c3"] = strings.Replace(cuText("DR-3", "x"), "Status: backlog", "Status: in development", 1)
	if f := r.read("c3"); batchSkipReason(f) != "status is not backlog" {
		t.Errorf("in development: %q", batchSkipReason(f))
	}
	setAge(t, filepath.Join(r.texts, "c3.txt"), r.now, time.Minute)
	r.backlog(0, brainTicket("c3", "DR-3"))
	if f := r.read("c3"); batchSkipReason(f) != "" {
		t.Errorf("back in the backlog: %q", batchSkipReason(f))
	}
}

// The filing run reads beside the tick, which looks for tickets and logs. This
// one is for -race.
func TestBatchReadBesideTheTick(t *testing.T) {
	r := newFilerRig(t)
	r.trigger("a1", time.Minute)
	batchTestWrite(t, batchSnapshotPath(), "{oops")
	r.cuErr = errClickupTimeout
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 20 {
			_, _ = r.say.s.batchRead("a1")
			r.say.s.batches.logOnce("run", "run")
		}
	}()
	for range 20 {
		r.say.s.batchCandidates(r.now)
	}
	<-done
	if n := strings.Count(r.log(), "snapshot"); n != 1 {
		t.Errorf("%d log lines for the snapshot", n)
	}
}

func TestBatchReadDropsOldTexts(t *testing.T) {
	r := newFilerRig(t)
	for id, days := range map[string]int{"old": 31, "new": 29} {
		path := filepath.Join(r.texts, id+".txt")
		batchTestWrite(t, path, "x")
		setAge(t, path, r.now, time.Duration(days)*24*time.Hour)
	}
	r.cu["a1"] = cuText("DR-1", "x")
	r.read("a1")
	if exists(filepath.Join(r.texts, "old.txt")) || !exists(filepath.Join(r.texts, "new.txt")) || !exists(filepath.Join(r.texts, "a1.txt")) {
		t.Error("wrong texts left")
	}
}

func TestBatchSkipReason(t *testing.T) {
	swapBatchPath(t, &batchPolicyPath, filepath.Join(t.TempDir(), "policy.json"))
	batchTestWrite(t, batchPolicyPath(), `{"pausedCreators":["x"],"excludedLists":{"77":"BIPs"},"caps":{}}`)
	base := func() batchFetched {
		return batchFetched{Ticket: brainTicket("a1", "DR-1"), Status: "backlog", List: "Release (77) (55)"}
	}
	for _, c := range []struct {
		name string
		edit func(*batchFetched)
		want string
	}{
		{"filed", func(*batchFetched) {}, ""},
		{"no list", func(f *batchFetched) { f.List = "" }, ""},
		{"status", func(f *batchFetched) { f.Status = "testing"; f.Ticket.Tags = []string{"parked"} }, "status is not backlog"},
		{"parked", func(f *batchFetched) { f.Ticket.Tags = []string{"Parked", "follow-up"} }, "parked or blocked"},
		{"blocked", func(f *batchFetched) { f.Ticket.Tags = []string{"brain", "blocked"} }, "parked or blocked"},
		{"follow-up", func(f *batchFetched) { f.Ticket.Tags = []string{"follow-up"}; f.List = "x (77)" }, "follow-up below urgent"},
		{"urgent follow-up", func(f *batchFetched) {
			f.Ticket.Tags = append(f.Ticket.Tags, "follow-up")
			f.Ticket.Priority = "urgent"
		}, ""},
		{"list", func(f *batchFetched) { f.List = "BIPs (Brain) (77)"; f.Ticket.Tags = nil }, "excluded list"},
		{"BIP", func(f *batchFetched) { f.Ticket.Name = "BIP: x" }, "excluded list"},
		{"no brain", func(f *batchFetched) { f.Ticket.Tags = []string{"oil"}; f.Ticket.CustomID = "" }, "no brain tag"},
		{"no DR id", func(f *batchFetched) { f.Ticket.CustomID = "FR-1" }, "no DR id"},
	} {
		f := base()
		c.edit(&f)
		if got := batchSkipReason(f); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	batchTestWrite(t, batchPolicyPath(), `{oops`)
	if batchSkipReason(base()) == "" {
		t.Error("filed with a policy that cannot be read")
	}
}

func TestBatchSnapshotSavedOnEveryGoodPoll(t *testing.T) {
	rig := newClickupRig(t, clickupCfgOn)
	want := func(at time.Time, ids ...string) {
		t.Helper()
		snap, err := loadBatchSnapshot()
		got := []string{}
		for _, c := range snap.Tickets {
			got = append(got, c.ID)
		}
		if err != nil || !snap.At.Equal(at) || !slices.Equal(got, append([]string{}, ids...)) {
			t.Fatalf("snapshot %v %q, %v; want %v %q", snap.At, got, err, at, ids)
		}
	}
	rig.tick(0) // no tickets and no state yet
	want(rig.now)
	if raw := string(batchTestBytes(t, batchSnapshotPath())); !strings.Contains(raw, `"tickets":[]`) {
		t.Errorf("empty backlog: %s", raw)
	}
	rig.out = `[{"id":"a1","custom_id":"DR-1","name":"x"}]`
	rig.tick(time.Minute) // the baseline
	want(rig.now, "a1")
	rig.out = `[{"id":"a1"},{"id":"b2"}]`
	rig.tick(time.Minute)
	want(rig.now, "a1", "b2")
	if st, err := os.Stat(batchSnapshotPath()); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("mode %v, %v", st, err)
	}
	good := rig.now
	rig.out = `{"no":"list"}`
	rig.tick(time.Minute)
	rig.out, rig.runErr = "[]", errors.New("x")
	rig.tick(time.Minute)
	want(good, "a1", "b2")

	// The answer can be as old as the start of the call.
	rig.runErr = nil
	run := rig.s.clickup.run
	asked := rig.now
	rig.s.clickup.run = func(ctx context.Context) ([]byte, error) {
		rig.now = rig.now.Add(40 * time.Second)
		return run(ctx)
	}
	rig.tick(0)
	want(asked)
}

func TestBatchSnapshotFailureKeepsTheEvents(t *testing.T) {
	rig := newClickupRig(t, clickupCfgOn)
	batchTestWrite(t, filepath.Join(rig.dir, "file"), "")
	swapBatchPath(t, &batchSnapshotPath, filepath.Join(rig.dir, "file", "batch-backlog.json"))
	rig.out = `[{"id":"a1"}]`
	rig.tick(0)
	rig.out = `[{"id":"a1"},{"id":"b2"}]`
	rig.tick(time.Minute)
	if len(rig.texts) != 1 {
		t.Errorf("sent %q", rig.texts)
	}
	log := rig.log(t)
	if strings.Count(log, "snapshot error: ") != 1 || strings.Contains(log, rig.dir) {
		t.Errorf("log %q", log)
	}
}

// pollLoop runs the ClickUp loop for n wakes and returns when, in seconds since
// the start, it asked for the backlog. each runs before every sleep.
func (rig *clickupRig) pollLoop(t *testing.T, n int, each func(wake int)) (asked []int) {
	t.Helper()
	start, stop, wake := rig.now, errors.New("stop"), 0
	run := rig.s.clickup.run
	rig.s.clickup.run = func(ctx context.Context) ([]byte, error) {
		asked = append(asked, int(rig.now.Sub(start).Seconds()))
		return run(ctx)
	}
	rig.s.clickup.sleep = func(d time.Duration) {
		each(wake)
		if wake++; wake == n {
			panic(stop)
		}
		rig.now = rig.now.Add(d)
	}
	defer func() {
		rig.s.clickup.run = run
		if got := recover(); got != stop {
			t.Fatalf("the loop ended with %v", got)
		}
	}()
	rig.s.runClickupEvents()
	return asked
}

func (rig *clickupRig) heartbeat(t *testing.T, age time.Duration) {
	t.Helper()
	path := filepath.Join(rig.dir, "clickup-events", "heartbeat")
	batchTestWrite(t, path, "")
	setAge(t, path, rig.now, age)
}

func TestClickupPollSlowsWithHeartbeat(t *testing.T) {
	for _, c := range []struct {
		name, cfg string
		age       time.Duration // of the heartbeat at each wake; < 0 = none
		want      []int
	}{
		{"fresh", `{"enabled":true,"eventPollSeconds":300}`, 10 * time.Second, []int{0, 300}},
		{"old", `{"enabled":true,"eventPollSeconds":300}`, 200 * time.Second, []int{0, 60, 120, 180, 240, 300, 360}},
		{"at the limit", `{"enabled":true,"eventPollSeconds":300}`, 180 * time.Second, []int{0, 60, 120, 180, 240, 300, 360}},
		{"none", `{"enabled":true,"eventPollSeconds":300}`, -1, []int{0, 60, 120, 180, 240, 300, 360}},
		{"off by default", `{"enabled":true,"pollSeconds":90}`, 10 * time.Second, []int{0, 90, 180, 270, 360, 450, 540}},
		{"never faster than pollSeconds", `{"enabled":true,"pollSeconds":90,"eventPollSeconds":60}`, 10 * time.Second, []int{0, 90, 180, 270, 360, 450, 540}},
	} {
		rig := newClickupRig(t, c.cfg)
		rig.out = cuJSON(cuTask{id: "a1"})
		got := rig.pollLoop(t, 7, func(int) {
			if c.age >= 0 { // as old at the next wake
				rig.heartbeat(t, c.age-time.Duration(rig.s.clickup.cfg.PollSeconds)*time.Second)
			}
		})
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: asked at %v, want %v", c.name, got, c.want)
		}
	}
	for v, ok := range map[string]bool{"59": false, "601": false, "-1": false, "0": true, "60": true, "600": true} {
		if _, err := parseClickupConfig([]byte(`{"eventPollSeconds":` + v + `}`)); (err == nil) != ok {
			t.Errorf("eventPollSeconds %s: %v", v, err)
		}
	}
}

// The wakes between two backlog calls still do the rest of the loop's work.
func TestClickupSlowPollKeepsTheOtherWork(t *testing.T) {
	rig := newClickupRig(t, `{"enabled":true,"eventPollSeconds":300}`)
	passes := 0
	rig.s.collect = func() ([]Session, error) { passes++; return nil, nil }
	rig.s.sessionCache.now = func() time.Time { return rig.now }
	rig.out = cuJSON(cuTask{id: "a1"})
	rig.heartbeat(t, 0)
	rig.tick(0) // the baseline
	rig.now = rig.now.Add(300 * time.Second)
	rig.out, rig.code = cuJSON(cuTask{id: "a1"}, cuTask{id: "b2"}), "busy"

	asked := rig.pollLoop(t, 5, func(wake int) {
		rig.heartbeat(t, 0)
		rig.s.eventBatchPass(0)
		if passes != wake+1 {
			t.Errorf("wake %d: %d status passes", wake, passes)
		}
		if len(rig.texts) != min(wake+1, 3) {
			t.Errorf("wake %d: %d tries to send", wake, len(rig.texts))
		}
		if wake == 1 {
			rig.code = "" // FLEET is free again
		}
	})
	if !slices.Equal(asked, []int{0}) {
		t.Errorf("asked at %v", asked)
	}
	if n := len(rig.state(t).Pending); n != 0 {
		t.Errorf("%d events still pending", n)
	}

	// The reader died: the next wake asks at once.
	rig.heartbeat(t, 200*time.Second)
	n := rig.runs
	rig.tick(60 * time.Second)
	if rig.runs != n+1 {
		t.Error("no call with an old heartbeat")
	}
}

// A call that failed, or whose events could not be stored, is made again at the
// next wake, as without the slow poll.
func TestClickupSlowPollRetriesAFailure(t *testing.T) {
	rig := newClickupRig(t, `{"enabled":true,"eventPollSeconds":300}`)
	rig.out = cuJSON(cuTask{id: "a1"})
	tick := func(runs int, ok bool) {
		t.Helper()
		rig.now = rig.now.Add(time.Minute)
		rig.heartbeat(t, 0)
		if got := rig.s.clickupTick(); got != ok || rig.runs != runs {
			t.Fatalf("tick %v with %d calls, want %v with %d", got, rig.runs, ok, runs)
		}
	}
	rig.runErr = errors.New("x")
	tick(1, false)
	rig.runErr = nil
	tick(2, true)
	tick(2, true)
	// A state file that cannot be read needs a new baseline now.
	batchTestWrite(t, rig.statePath(), "{oops")
	tick(3, true)
	tick(3, true)
	// The state cannot be saved: the events are found again next time.
	rig.now = rig.now.Add(5 * time.Minute)
	statePath := rig.s.clickup.statePath
	batchTestWrite(t, filepath.Join(rig.dir, "file"), "")
	rig.s.clickup.run = func(ctx context.Context) ([]byte, error) {
		rig.runs++
		rig.s.clickup.statePath = filepath.Join(rig.dir, "file", "state.json")
		return []byte(rig.out), nil
	}
	tick(4, true)
	rig.s.clickup.statePath = statePath
	tick(5, true)
}

func TestBatchFilerDefaultPaths(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", "")
	if got, want := batchEventsPathDefault(), filepath.Join(home, ".cache", "clickup-events"); got != want {
		t.Errorf("events %q, want %q", got, want)
	}
	if got, want := batchTextPathDefault(), filepath.Join(home, ".local", "state", "claude-sessions", "batch-text"); got != want {
		t.Errorf("texts %q, want %q", got, want)
	}
}

// A cu that prints something else now must not be asked for every ticket.
func TestBatchReadStopsOnBadOutput(t *testing.T) {
	r := newFilerRig(t)
	read := func(id string, stopped bool) {
		t.Helper()
		if _, err := r.say.s.batchRead(id); err == nil || errors.Is(err, errBatchReadLater) != stopped {
			t.Errorf("read of %s: %v", id, err)
		}
	}
	id := func(n int) string { return fmt.Sprintf("x%d", n) }
	for n := range 30 {
		r.cu[id(n)] = "a new format"
	}
	read(id(1), false)
	read(id(2), false)
	r.cuErr = exitErr(t, 4) // no such ticket: not about the format
	read(id(3), false)
	r.cuErr = nil
	read(id(4), false)
	n := 5
	for _, wait := range []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, 15 * time.Minute} {
		reads := len(r.reads)
		r.now = r.now.Add(wait - time.Second)
		read(id(n), true)
		if len(r.reads) != reads {
			t.Errorf("a read before %v", wait)
		}
		r.now = r.now.Add(time.Second)
		read(id(n), false) // one, and it is bad too
		n++
		read(id(n), true)
	}

	// One good read ends it.
	r.now = r.now.Add(15 * time.Minute)
	r.cu["a1"] = cuText("DR-1", "x")
	if _, err := r.say.s.batchRead("a1"); err != nil {
		t.Fatal(err)
	}
	read(id(20), false)
	read(id(21), false)
	read(id(22), false)
	read(id(23), true)
}
