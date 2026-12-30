package main

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Whatever the window, the output is that of a read of the whole file.
func TestFormatTranscriptTailWindowDoesNotChangeTheOutput(t *testing.T) {
	path := writeNumberedTranscript(t, 60)
	appendFile(t, path, `{"type":"user","message":{"role":"user","content":"`+strings.Repeat("x", 3000)+`"}}`+"\n"+
		`{"type":"system"}`+"\n"+`{"type":"assistant","message":{"role":"assistant","content":"last, no newline"}}`)
	old := previewTailWindow
	t.Cleanup(func() { previewTailWindow = old })
	for _, limits := range []PreviewLimits{
		{MaxLines: 2000}, {MaxLines: 10, Offset: 5}, {MaxLines: 10, Offset: 100}, {MaxLines: 10, Offset: 5000}, {Offset: 7},
	} {
		previewTailWindow = 1 << 20
		want, err := formatTranscriptTail(path, transcriptTailEntries, limits)
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range []int64{1, 50, 333, 2000} {
			previewTailWindow = w
			got, err := formatTranscriptTail(path, transcriptTailEntries, limits)
			if err != nil {
				t.Fatal(err)
			}
			// limitPreview keeps the newest lines: older extra ones do not show.
			if limitPreview(got, limits) != limitPreview(want, limits) {
				t.Errorf("window %d, limits %+v: output differs from a full read", w, limits)
			}
		}
	}
}

func TestFormatTranscriptTailDoesNotReadTheWholeFile(t *testing.T) {
	path := writeNumberedTranscript(t, 100)
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	convo, err := readTranscriptEntries(f, st.Size()-1000, st.Size())
	if err != nil || len(convo) < transcriptTailEntries || len(convo) > 20 {
		t.Fatalf("entries in the last 1000 bytes = %d, %v", len(convo), err)
	}
	if !enoughForPreview(convo, transcriptTailEntries, PreviewLimits{MaxLines: 2000}) {
		t.Fatal("the live tail would read further back than it needs")
	}
}

func TestPreviewFlightsShareOneLoadAndLetAbandonedCallersGo(t *testing.T) {
	var p previewFlights
	var loads atomic.Int32
	release := make(chan struct{})
	load := func() (PreviewResult, error) {
		loads.Add(1)
		<-release
		return PreviewResult{Content: "ok"}, nil
	}
	key := previewKey{pid: 7}
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	for range 20 { // each poll gives up, as a client's timeout does
		if _, err := p.do(gone, key, load); !errors.Is(err, context.Canceled) {
			t.Fatalf("abandoned call: err = %v, want context.Canceled", err)
		}
	}
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			if r, err := p.do(context.Background(), key, load); err != nil || r.Content != "ok" {
				t.Errorf("waiting call = %+v, %v", r, err)
			}
		})
	}
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()
	if n := loads.Load(); n != 1 {
		t.Fatalf("loads = %d, want 1", n)
	}
	// Finished: the next call loads again rather than getting the old answer.
	if _, err := p.do(context.Background(), key, load); err != nil || loads.Load() != 2 {
		t.Fatalf("after the flight: loads = %d, err = %v; want 2", loads.Load(), err)
	}
}

func TestPreviewFlightsSurviveAPanic(t *testing.T) {
	var p previewFlights
	if _, err := p.do(context.Background(), previewKey{pid: 7}, func() (PreviewResult, error) { panic("boom") }); err == nil {
		t.Fatal("err = nil after a panic")
	}
	if len(p.flights) != 0 {
		t.Fatal("the failed flight is still registered")
	}
}
