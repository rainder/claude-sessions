package main

import (
	"context"
	"errors"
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
	r.trigger("a1", time.Second) // young, but it does not hold the group
	r.trigger("b2", time.Minute) // its batch is done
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
	r := newFilerRig(t)
	r.trigger("a1", time.Minute)
	good := cuText("DR-1", "x")
	fail := func(out string, err error, later bool) {
		t.Helper()
		r.cu["a1"], r.cuErr = out, err
		_, got := r.say.s.batchRead("a1")
		if got == nil || errors.Is(got, errBatchReadLater) != later || strings.Contains(got.Error(), "a1") {
			t.Errorf("%q, %v: error %v", out, err, got)
		}
		if left, _ := os.ReadDir(r.texts); len(left) != 0 || !exists(r.triggerPath("a1")) {
			t.Errorf("%q, %v: %d texts saved", out, err, len(left))
		}
	}
	// Rate limited is exit 3: the next tick may try again.
	fail(good[:20], exitErr(t, 3), true)
	r.wantCandidates("a1")
	// Anything else would fail the same way every 15 s: it waits.
	fail(good, exitErr(t, 4), false)
	r.wantCandidates()
	r.now = r.now.Add(batchReadRetry)
	r.wantCandidates("a1")
	fail(good, errClickupTimeout, false)
	fail("", nil, false)
	fail(good[:60], nil, false) // cut in the header
	fail("DR-1  x\n\nDescription\nStatus: backlog\n", nil, false)

	r.cu["a1"], r.cuErr = good, nil
	r.read("a1")
	r.wantCandidates("a1")

	// A saved text that is not one is read again.
	batchTestWrite(t, filepath.Join(r.texts, "a1.txt"), "")
	n := len(r.reads)
	r.read("a1")
	r.wantReads(n + 1)
}

func TestBatchReadCannotSave(t *testing.T) {
	r := newFilerRig(t)
	r.trigger("a1", time.Minute)
	r.cu["a1"] = cuText("DR-1", "x")
	batchTestWrite(t, r.texts, "a file where the directory should be")
	if _, err := r.say.s.batchRead("a1"); err == nil || strings.Contains(err.Error(), "a1") || strings.Contains(err.Error(), "/") {
		t.Errorf("error %v", err)
	}
	r.wantCandidates() // else it asks ClickUp on every tick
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

func TestClickupPollSlowsWithHeartbeat(t *testing.T) {
	for _, c := range []struct {
		name, cfg string
		age       time.Duration // < 0 = no heartbeat
		want      time.Duration
	}{
		{"fresh", `{"enabled":true,"eventPollSeconds":300}`, 10 * time.Second, 300 * time.Second},
		{"old", `{"enabled":true,"eventPollSeconds":300}`, 200 * time.Second, 60 * time.Second},
		{"at the limit", `{"enabled":true,"eventPollSeconds":300}`, 180 * time.Second, 60 * time.Second},
		{"none", `{"enabled":true,"eventPollSeconds":300}`, -1, 60 * time.Second},
		{"off by default", `{"enabled":true,"pollSeconds":90}`, 10 * time.Second, 90 * time.Second},
	} {
		rig := newClickupRig(t, c.cfg)
		if c.age >= 0 {
			path := filepath.Join(rig.dir, "clickup-events", "heartbeat")
			batchTestWrite(t, path, "")
			setAge(t, path, rig.now, c.age)
		}
		stop, slept := errors.New("stop"), time.Duration(0)
		rig.s.clickup.sleep = func(d time.Duration) { slept = d; panic(stop) }
		func() {
			defer func() {
				if got := recover(); got != stop {
					t.Fatalf("%s: %v", c.name, got)
				}
			}()
			rig.s.runClickupEvents()
		}()
		if slept != c.want {
			t.Errorf("%s: slept %v, want %v", c.name, slept, c.want)
		}
	}
	for _, bad := range []string{"59", "3601", "-1"} {
		if _, err := parseClickupConfig([]byte(`{"eventPollSeconds":` + bad + `}`)); err == nil {
			t.Errorf("eventPollSeconds %s was accepted", bad)
		}
	}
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
