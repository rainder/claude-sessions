package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func batchTestStore(t *testing.T) *batchStore {
	t.Helper()
	return &batchStore{path: filepath.Join(t.TempDir(), "fleet", "batches.json")}
}

func batchTestUpdate(t *testing.T, s *batchStore, fn func(*batchLedger) error) {
	t.Helper()
	if err := s.Update(fn); err != nil {
		t.Fatalf("Update: %v", err)
	}
}

func batchTestLoad(t *testing.T, s *batchStore) batchLedger {
	t.Helper()
	l, err := s.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return l
}

func batchTestWrite(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func batchTestBytes(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// batchTestRouting is a config with routing on.
func batchTestRouting() (batchConfig, error) { return batchConfig{Routing: true}, nil }

// isolatedBatchPath is TestMain's default for the three path seams: the real
// path under a temp HOME, or "" (no file) when HOME is still the developer's
// own, or when XDG_STATE_HOME points out of the temp HOME.
func isolatedBatchPath(realHome string, path func() string) func() string {
	return func() string {
		home, err := os.UserHomeDir()
		if err != nil || filepath.Clean(home) == filepath.Clean(realHome) {
			return ""
		}
		p := path()
		if !strings.HasPrefix(p, filepath.Clean(home)+string(filepath.Separator)) {
			return ""
		}
		return p
	}
}

// swapBatchPath points one of the package's path seams at path.
func swapBatchPath(t *testing.T, seam *func() string, path string) {
	t.Helper()
	old := *seam
	*seam = func() string { return path }
	t.Cleanup(func() { *seam = old })
}

func TestBatchStoreMissingFileIsEmpty(t *testing.T) {
	s := batchTestStore(t)
	l := batchTestLoad(t, s)
	if l.Version != 1 || len(l.Batches) != 0 || len(l.Outbox) != 0 {
		t.Fatalf("ledger = %+v, want an empty version 1", l)
	}
	if _, err := os.Stat(filepath.Dir(s.path)); !os.IsNotExist(err) {
		t.Fatalf("Load created something: %v", err)
	}
}

func TestBatchStoreRoundTrip(t *testing.T) {
	s := batchTestStore(t)
	at := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return at }
	batchTestUpdate(t, s, func(l *batchLedger) error {
		b := l.newBatch("reader: dates", []string{"a.ts"}, batchTicket{ID: "DR-1", TaskID: "x1", Tags: []string{"brain"}, Cx: "cx:high"})
		b.PR, b.ClaimedAt = 7, at
		b.addNotes(batchNote{From: "b9", At: at, Text: "found"})
		l.Outbox = append(l.Outbox, batchMessage{BatchID: b.ID, Text: "hi", At: at})
		return nil
	})
	want := batchLedger{
		Version: 1, NextID: 2,
		Batches: []ticketBatch{{
			ID: "b1", Stage: "waiting", Area: "reader: dates", Files: []string{"a.ts"},
			Tickets: []batchTicket{{ID: "DR-1", TaskID: "x1", Tags: []string{"brain"}, Cx: "cx:high"}},
			Notes:   []batchNote{{From: "b9", At: at, Text: "found"}},
			PR:      7, ClaimedAt: at, UpdatedAt: at,
		}},
		Outbox: []batchMessage{{BatchID: "b1", Text: "hi", At: at}},
	}
	if got := batchTestLoad(t, &batchStore{path: s.path}); !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
	info, err := os.Stat(s.path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, want 0600", info.Mode().Perm())
	}
}

func TestBatchStoreConcurrentUpdates(t *testing.T) {
	path := batchTestStore(t).path
	const n = 20
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = (&batchStore{path: path}).Update(func(l *batchLedger) error {
				l.newBatch("", nil, batchTicket{ID: fmt.Sprintf("DR-%d", i+1)})
				return nil
			})
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
	l := batchTestLoad(t, &batchStore{path: path})
	ids := map[string]bool{}
	for _, b := range l.Batches {
		ids[b.ID] = true
	}
	if len(l.Batches) != n || len(ids) != n {
		t.Fatalf("%d batches with %d ids, want %d", len(l.Batches), len(ids), n)
	}
	for i := range n {
		if l.openBatchOf(fmt.Sprintf("DR-%d", i+1)) == nil {
			t.Errorf("ticket %d is lost", i+1)
		}
	}
}

func TestBatchStoreFailedFnWritesNothing(t *testing.T) {
	s := batchTestStore(t)
	add := func(l *batchLedger) error {
		l.newBatch("", nil, batchTicket{ID: "DR-1"})
		return nil
	}
	batchTestUpdate(t, s, add)
	before := batchTestBytes(t, s.path)
	boom := errors.New("boom")
	err := s.Update(func(l *batchLedger) error {
		l.newBatch("", nil, batchTicket{ID: "DR-2"})
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want boom", err)
	}
	if !bytes.Equal(before, batchTestBytes(t, s.path)) {
		t.Fatal("a failed fn changed the file")
	}
}

func TestBatchStoreCorruptFileIsKept(t *testing.T) {
	for name, text := range map[string]string{
		"torn":          `{oops`,
		"empty":         ``,
		"null":          `null`,
		"other version": `{"version":2,"nextId":1}`,
		"no next id":    `{"version":1}`,
		"same id twice": `{"version":1,"nextId":2,"batches":[{"id":"b1"},{"id":"b1"}]}`,
		"id in use":     `{"version":1,"nextId":2,"batches":[{"id":"b2"}]}`,
		"odd id":        `{"version":1,"nextId":2,"batches":[{"id":"x1"}]}`,
		"newer key":     `{"version":1,"nextId":2,"batches":[{"id":"b1","owner":"x"}]}`,
		"trailing data": `{"version":1,"nextId":1} {}`,
	} {
		t.Run(name, func(t *testing.T) {
			s := batchTestStore(t)
			batchTestWrite(t, s.path, text)
			if _, err := s.Load(); err == nil {
				t.Error("Load accepted it")
			}
			err := s.Update(func(*batchLedger) error {
				t.Error("fn ran on a bad ledger")
				return nil
			})
			if err == nil {
				t.Error("Update accepted it")
			}
			if got := string(batchTestBytes(t, s.path)); got != text {
				t.Errorf("file = %q, want %q", got, text)
			}
		})
	}
}

// A stuck process that holds the lock must not hang a launch.
func TestBatchStoreLockWaitIsBounded(t *testing.T) {
	s := batchTestStore(t)
	batchTestUpdate(t, s, func(*batchLedger) error { return nil })
	before := batchTestBytes(t, s.path)
	f, err := os.Open(s.path + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	s.lockWait = 50 * time.Millisecond
	start := time.Now()
	err = s.Update(func(*batchLedger) error {
		t.Error("fn ran without the lock")
		return nil
	})
	if err == nil || time.Since(start) < s.lockWait {
		t.Fatalf("err = %v after %v, want an error after the wait", err, time.Since(start))
	}
	if !bytes.Equal(before, batchTestBytes(t, s.path)) {
		t.Fatal("the file changed")
	}
	// The wait ends as soon as the lock is free.
	s.lockWait = 10 * time.Second
	freed := make(chan error, 1)
	go func() {
		time.Sleep(50 * time.Millisecond)
		freed <- unix.Flock(int(f.Fd()), unix.LOCK_UN)
	}()
	batchTestUpdate(t, s, func(*batchLedger) error { return nil })
	if err := <-freed; err != nil {
		t.Fatal(err)
	}
}

// What Update writes, Load must accept.
func TestBatchStoreRefusesToWriteBadIDs(t *testing.T) {
	s := batchTestStore(t)
	err := s.Update(func(l *batchLedger) error {
		l.newBatch("", nil)
		l.Batches = append(l.Batches, l.Batches[0])
		return nil
	})
	if err == nil {
		t.Fatal("two batches with one id were written")
	}
	if _, err := os.Stat(s.path); !os.IsNotExist(err) {
		t.Fatalf("a file was written: %v", err)
	}
}

func TestBatchStoreWritesEmptyArrays(t *testing.T) {
	s := batchTestStore(t)
	batchTestUpdate(t, s, func(*batchLedger) error { return nil })
	batchTestUpdate(t, s, func(l *batchLedger) error {
		l.newBatch("", nil)
		l.newBatch("", nil, batchTicket{ID: "DR-1"})
		return nil
	})
	if data := string(batchTestBytes(t, s.path)); strings.Contains(data, "null") {
		t.Fatalf("null in the ledger:\n%s", data)
	}
	empty := batchTestStore(t)
	batchTestUpdate(t, empty, func(*batchLedger) error { return nil })
	if data := string(batchTestBytes(t, empty.path)); strings.Contains(data, "null") {
		t.Fatalf("null in an empty ledger:\n%s", data)
	}
}

func TestBatchStoreNestedEditUpdatesUpdatedAt(t *testing.T) {
	s := batchTestStore(t)
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	batchTestUpdate(t, s, func(l *batchLedger) error {
		l.newBatch("", nil, batchTicket{ID: "DR-1"})
		l.newBatch("", nil, batchTicket{ID: "DR-2"})
		return nil
	})
	first := now
	now = now.Add(time.Hour)
	batchTestUpdate(t, s, func(l *batchLedger) error {
		l.Batches[0].Tickets[0].Joined = true
		return nil
	})
	l := batchTestLoad(t, s)
	if got := l.Batches[0].UpdatedAt; !got.Equal(now) {
		t.Errorf("edited batch: updatedAt = %v, want %v", got, now)
	}
	if got := l.Batches[1].UpdatedAt; !got.Equal(first) {
		t.Errorf("other batch: updatedAt = %v, want %v", got, first)
	}
}

func TestTicketInOneOpenBatch(t *testing.T) {
	s := batchTestStore(t)
	batchTestUpdate(t, s, func(l *batchLedger) error {
		l.newBatch("", nil, batchTicket{ID: "DR-1"})
		return nil
	})
	before := batchTestBytes(t, s.path)
	again := func(l *batchLedger) error {
		l.newBatch("", nil, batchTicket{ID: "DR-1"})
		return nil
	}
	err := s.Update(again)
	if err == nil {
		t.Fatal("one ticket in two open batches was accepted")
	}
	// The error goes to logs, which hold no ticket ids.
	if strings.Contains(err.Error(), "DR-1") {
		t.Errorf("error names the ticket: %v", err)
	}
	if !bytes.Equal(before, batchTestBytes(t, s.path)) {
		t.Fatal("the refused update changed the file")
	}
	// A done batch does not hold its tickets any more.
	batchTestUpdate(t, s, func(l *batchLedger) error {
		l.Batches[0].Stage = batchDone
		return again(l)
	})
	l := batchTestLoad(t, s)
	if b := l.openBatchOf("DR-1"); b == nil || b.ID != "b2" {
		t.Fatalf("open batch = %+v, want b2", b)
	}
}

func TestBatchStoreDropsOldDoneBatches(t *testing.T) {
	s := batchTestStore(t)
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	batchTestUpdate(t, s, func(l *batchLedger) error {
		l.newBatch("old done", nil).Stage = batchDone
		l.newBatch("old waiting", nil)
		l.newBatch("touched done", nil).Stage = batchDone
		return nil
	})
	now = now.Add(10 * 24 * time.Hour)
	batchTestUpdate(t, s, func(l *batchLedger) error {
		l.Batches[2].PR = 5
		return nil
	})
	now = now.Add(4*24*time.Hour + time.Second)
	batchTestUpdate(t, s, func(l *batchLedger) error { return nil })
	l := batchTestLoad(t, s)
	var areas []string
	for _, b := range l.Batches {
		areas = append(areas, b.Area)
	}
	if want := []string{"old waiting", "touched done"}; !reflect.DeepEqual(areas, want) {
		t.Fatalf("areas = %q, want %q", areas, want)
	}
	if l.NextID != 4 {
		t.Fatalf("nextId = %d: a dropped id would be used again", l.NextID)
	}
}

func TestBatchCanJoin(t *testing.T) {
	for stage, want := range map[batchStage]bool{
		batchWaiting: true, batchStarting: true, batchWorking: true,
		batchReview: false, batchDone: false, "": false,
	} {
		if got := (&ticketBatch{Stage: stage}).canJoin(); got != want {
			t.Errorf("%q: canJoin = %v, want %v", stage, got, want)
		}
	}
}

func TestBatchConfigDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ticket-batches.json")
	swapBatchPath(t, &batchConfigPath, path)
	home := t.TempDir()
	t.Setenv("HOME", home)
	want := batchConfig{Dir: filepath.Join(home, "Developer", "trecs-brain"), Model: "opus", Effort: "medium", SettleSeconds: 30}
	if c, err := loadBatchConfig(); err != nil || c != want {
		t.Fatalf("missing file: %+v, %v, want %+v", c, err, want)
	}

	batchTestWrite(t, path, `{"filing":true,"routing":true,"dir":"~/x","model":"sonnet","effort":"low","settleSeconds":600}`)
	want = batchConfig{Filing: true, Routing: true, Dir: filepath.Join(home, "x"), Model: "sonnet", Effort: "low", SettleSeconds: 600}
	if c, err := loadBatchConfig(); err != nil || c != want {
		t.Fatalf("full file: %+v, %v, want %+v", c, err, want)
	}

	for _, bad := range []string{
		``, `{oops`, `{"filing":true} x`, `{"filing":true}}`,
		`{"filling":true}`,
		`{"filing":true,"settleSeconds":1}`, `{"settleSeconds":601}`,
		`{"dir":"rel/x"}`, `{"dir":""}`,
		`{"model":""}`, `{"model":"--x"}`, `{"effort":""}`, `{"effort":"a b"}`,
	} {
		batchTestWrite(t, path, bad)
		if c, err := loadBatchConfig(); err == nil || c != (batchConfig{}) {
			t.Errorf("%s: %+v, %v, want an error and everything off", bad, c, err)
		}
	}
}

func TestBatchSnapshotLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "batch-backlog.json")
	swapBatchPath(t, &batchSnapshotPath, path)
	if s, err := loadBatchSnapshot(); err != nil || !s.At.IsZero() || s.Tickets != nil {
		t.Fatalf("missing file: %+v, %v", s, err)
	}
	batchTestWrite(t, path, `{"at":"2026-12-23T10:00:00Z","tickets":[{"id":"x1","custom_id":"DR-1","tags":["brain"]}]}`)
	s, err := loadBatchSnapshot()
	if err != nil || s.At.IsZero() || len(s.Tickets) != 1 || s.Tickets[0].CustomID != "DR-1" {
		t.Fatalf("good file: %+v, %v", s, err)
	}
	batchTestWrite(t, path, `{oops`)
	if s, err := loadBatchSnapshot(); err == nil || s.Tickets != nil {
		t.Fatalf("bad file: %+v, %v", s, err)
	}
}

// The production paths, with every home and state variable in a temp dir.
func TestBatchDefaultPaths(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", "")
	for want, got := range map[string]string{
		filepath.Join(home, ".claude", "fleet", "batches.json"):                         batchLedgerPathDefault(),
		filepath.Join(home, ".config", "claude-sessions", "ticket-batches.json"):        batchConfigPathDefault(),
		filepath.Join(home, ".local", "state", "claude-sessions", "batch-backlog.json"): batchSnapshotPathDefault(),
	} {
		if got != want {
			t.Errorf("path = %q, want %q", got, want)
		}
	}
	if got := isolatedBatchPath(home, batchLedgerPathDefault)(); got != "" {
		t.Errorf("path under the real home was not refused: %q", got)
	}
	swapBatchPath(t, &batchLedgerPath, "")
	if err := (&batchStore{}).Update(func(*batchLedger) error { return nil }); err == nil {
		t.Error("Update with no path to write to must fail")
	}
}

func TestBatchSession(t *testing.T) {
	byName := Session{SessionID: "s1", Tmux: "dr-1-x:0.0"}
	byTmux := Session{SessionID: "s2", Tmux: "work:0.0", Disabled: true}
	byID := Session{SessionID: "s3", Tmux: "renamed:0.0", Tool: toolGrok}
	all := []Session{byName, byTmux, byID}
	lead := []batchTicket{{ID: "DR-1"}, {ID: "DR-2"}}
	none := batchLedger{}
	other := func(b ticketBatch) batchLedger { return batchLedger{Batches: []ticketBatch{b}} }
	for name, c := range map[string]struct {
		b      ticketBatch
		in     []Session
		want   string // session id, "" = none
		others batchLedger
	}{
		"session id first":                      {ticketBatch{SessionID: "s3", Tmux: "work", Tickets: lead}, all, "s3", none},
		"tmux when the id is gone":              {ticketBatch{SessionID: "s8", Tmux: "work", Tickets: lead}, all, "s2", none},
		"tmux when no id":                       {ticketBatch{Tmux: "work", Tickets: lead}, all, "s2", none},
		"lead ticket last":                      {ticketBatch{Tmux: "gone", Tickets: lead}, all, "s1", none},
		"second ticket is no match":             {ticketBatch{Tickets: []batchTicket{{ID: "DR-2"}, {ID: "DR-1"}}}, all, "", none},
		"no tmux on either side":                {ticketBatch{Tickets: []batchTicket{{ID: "DR-5"}}}, []Session{{SessionID: "s7"}}, "", none},
		"no session id on both":                 {ticketBatch{Tmux: "gone"}, []Session{{Tmux: "x:0.0"}}, "", none},
		"empty batch, empty session":            {ticketBatch{}, []Session{{}}, "", none},
		"another batch has the session by tmux": {ticketBatch{ID: "b1", Tickets: lead}, all, "", other(ticketBatch{ID: "b2", Stage: batchReview, Tmux: "dr-1-x"})},
		"another batch has the session by id":   {ticketBatch{ID: "b1", Tickets: lead}, all, "", other(ticketBatch{ID: "b2", Stage: batchWorking, SessionID: "s1"})},
		"a done batch does not have it":         {ticketBatch{ID: "b1", Tickets: lead}, all, "s1", other(ticketBatch{ID: "b2", Stage: batchDone, Tmux: "dr-1-x"})},
	} {
		got, ok := c.others.batchSession(&c.b, c.in)
		if ok != (c.want != "") || got.SessionID != c.want {
			t.Errorf("%s: %+v, %v, want %q", name, got, ok, c.want)
		}
	}
}

func TestBatchClaimIsFresh(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		stage batchStage
		age   time.Duration
		want  bool
	}{
		{batchStarting, 0, true}, {batchStarting, 3*time.Minute - 1, true}, {batchStarting, 3 * time.Minute, false},
		// A resume keeps the stage, and a list read before the lock is late.
		{batchWorking, 0, true}, {batchWorking, 3 * time.Minute, false},
		{batchReview, 0, true}, {batchReview, 3 * time.Minute, false},
		{batchWaiting, 0, false}, {batchDone, 0, false},
	} {
		b := ticketBatch{Stage: c.stage, ClaimedAt: now.Add(-c.age)}
		if got := b.claimIsFresh(now); got != c.want {
			t.Errorf("%s, %v old: %v, want %v", c.stage, c.age, got, c.want)
		}
	}
}

// An error of a batch file is printed by "new" and the server: it names the
// file and says what is wrong in fixed words, never what the file holds.
func TestBatchFileErrorsQuoteNothing(t *testing.T) {
	dir := t.TempDir()
	store := &batchStore{path: filepath.Join(dir, "batches.json")}
	swapBatchPath(t, &batchConfigPath, filepath.Join(dir, "config.json"))
	swapBatchPath(t, &batchSnapshotPath, filepath.Join(dir, "snapshot.json"))
	swapBatchPath(t, &batchPolicyPath, filepath.Join(dir, "policy.json"))
	files := map[string]struct {
		path string
		load func() error
		num  string // a key that holds a number
	}{
		"batch ledger":   {store.path, func() error { _, err := store.Load(); return err }, "nextId"},
		"batch config":   {batchConfigPath(), func() error { _, err := loadBatchConfig(); return err }, "settleSeconds"},
		"batch snapshot": {batchSnapshotPath(), func() error { _, err := loadBatchSnapshot(); return err }, "at"},
		"fleet policy":   {batchPolicyPath(), func() error { _, err := loadBatchPolicy(); return err }, "pausedCreators"},
	}
	for name, f := range files {
		bad := map[string]string{
			"{\"x\":\u00a7}":            name + ": not valid JSON",
			`{"` + f.num + `":77123.5}`: name + ": not valid JSON",
			"":                          name + ": not valid JSON",
		}
		if name == "batch ledger" || name == "batch config" {
			bad[`{"DR-1 secret":1}`] = name + ": unknown key"
		}
		if name == "batch ledger" {
			bad[`{"version":77123,"nextId":1}`] = name + ": version is not 1"
		}
		for text, want := range bad {
			batchTestWrite(t, f.path, text)
			if err := f.load(); err == nil || err.Error() != want {
				t.Errorf("%s with %q: %v, want %q", name, text, err, want)
			}
		}
	}
}

// A ledger from before the notes is read, and reading it changes no batch.
func TestBatchLedgerWithoutNotes(t *testing.T) {
	s := batchTestStore(t)
	batchTestWrite(t, s.path, `{"version":1,"nextId":2,"batches":[{"id":"b1","stage":"working","tickets":[{"id":"DR-1","joined":true}],"updatedAt":"2026-12-01T10:00:00Z"}]}`)
	batchTestUpdate(t, s, func(l *batchLedger) error { return nil })
	b := batchTestLoad(t, s).Batches[0]
	if b.UpdatedAt.Day() != 1 || b.Notes == nil || len(b.Notes) != 0 {
		t.Errorf("batch = %+v", b)
	}
}
