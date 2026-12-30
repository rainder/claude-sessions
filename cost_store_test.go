package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// costStoreRig points the store at a temp dir and saves after every byte.
func costStoreRig(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "cost-cache")
	oldDir, oldStep := costStoreDir, costSaveStep
	costStoreDir, costSaveStep = func() string { return dir }, 1
	t.Cleanup(func() { costStoreDir, costSaveStep = oldDir, oldStep })
	return dir
}

// restartCost forgets the in-memory state of path, as a new process would.
func restartCost(path string) {
	costCacheMu.Lock()
	delete(costCache, path)
	costCacheMu.Unlock()
}

func appendFile(t *testing.T, path, text string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(text); err != nil {
		t.Fatal(err)
	}
}

func TestCostStoreContinuesAfterARestart(t *testing.T) {
	costStoreRig(t)
	p := writeTranscript(t, asstLine("m1", "r1", "claude-fable-5", 1_000_000), asstLine("m2", "r2", "claude-fable-5", 1_000_000))
	want, wantTok := scanCostIncremental(p)

	restartCost(p)
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	st, _ := f.Stat()
	e := loadCostEntry(p, f, st.Size())
	if e == nil || e.offset != st.Size() {
		t.Fatalf("stored entry = %+v, want one covering all %d bytes", e, st.Size())
	}

	// m2 again is a re-emission the restarted process must still recognize.
	appendFile(t, p, asstLine("m2", "r2", "claude-fable-5", 1_000_000)+"\n"+asstLine("m3", "r3", "claude-fable-5", 1_000_000)+"\n")
	got, tok := scanCostIncremental(p)
	if !approxEq(got, want*1.5) || tok != wantTok/2*3 {
		t.Fatalf("after restart = %v, %d; want %v, %d", got, tok, want*1.5, wantTok/2*3)
	}
}

func TestCostStoreRejectsWhatNoLongerFits(t *testing.T) {
	line := func(id string) string { return asstLine(id, "r-"+id, "claude-fable-5", 1_000_000) }
	for name, spoil := range map[string]func(t *testing.T, transcript, stored string){
		"rewritten and grown": func(t *testing.T, p, _ string) {
			if err := os.WriteFile(p, []byte(line("x1")+"\n"+line("x2")+"\n"+line("x3")+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"torn store file": func(t *testing.T, p, stored string) {
			appendFile(t, p, line("m3")+"\n")
			if err := os.Truncate(stored, 40); err != nil {
				t.Fatal(err)
			}
		},
		"other prices": func(t *testing.T, p, stored string) {
			appendFile(t, p, line("m3")+"\n")
			b, _ := os.ReadFile(stored)
			s := strings.Replace(string(b), costPricesTag(), "0000000000000000", 1)
			s = strings.Replace(s, `"costUSD":`, `"costUSD":9`, 1)
			if err := os.WriteFile(stored, []byte(s), 0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := costStoreRig(t)
			p := writeTranscript(t, line("m1"), line("m2"))
			two, _ := scanCostIncremental(p)
			restartCost(p)
			spoil(t, p, costStorePath(dir, p))
			if got, _ := scanCostIncremental(p); !approxEq(got, two*1.5) {
				t.Fatalf("cost = %v, want a full scan's %v", got, two*1.5)
			}
		})
	}
}

// A scan that waited for the lock must not take the file another scan has read
// further meanwhile for a truncated one.
func TestScanCostDoesNotRescanAfterWaitingForTheLock(t *testing.T) {
	p := writeTranscript(t, asstLine("m1", "r1", "claude-fable-5", 1_000_000))
	scanCostIncremental(p)
	costCacheMu.Lock()
	got := make(chan float64, 1)
	go func() {
		c, _ := scanCostIncremental(p)
		got <- c
	}()
	time.Sleep(50 * time.Millisecond) // let it reach the lock
	appendFile(t, p, asstLine("m2", "r2", "claude-fable-5", 1_000_000)+"\n")
	st, _ := os.Stat(p)
	costCache[p].offset, costCache[p].costUSD = st.Size(), 999 // the other scan
	costCacheMu.Unlock()
	if c := <-got; c != 999 {
		t.Fatalf("cost = %v, want the other scan's 999 (it rescanned the file)", c)
	}
}

func TestCostSaveDue(t *testing.T) {
	const mb = 1 << 20
	for _, c := range []struct {
		saved, offset int64
		want          bool
	}{
		{0, costSaveMin - 1, false},
		{0, costSaveMin, true}, // a small finished subagent transcript
		{8 * mb, 8*mb + costSaveMin, false},
		{8 * mb, 10 * mb, true},
		{4000 * mb, 4015 * mb, false},
		{4000 * mb, 4016 * mb, true},
	} {
		if got := costSaveDue(&costCacheEntry{savedOffset: c.saved, offset: c.offset}); got != c.want {
			t.Errorf("saved %d, offset %d: due = %v, want %v", c.saved, c.offset, got, c.want)
		}
	}
}
