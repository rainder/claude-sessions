package main

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestInfoDialogHeaderUsesUpdatedAtWhenPresent(t *testing.T) {
	started := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC).UnixMilli()
	updated := time.Date(2026, 1, 1, 10, 15, 0, 0, time.UTC).UnixMilli()
	s := Session{Name: "my-session", CWD: "/tmp/nogit", StartedAt: started, UpdatedAt: updated}
	lines := infoDialogHeader(s)
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "my-session") {
		t.Errorf("header missing name: %v", lines)
	}
	wantUpdated := time.UnixMilli(updated).Format("2006-01-02 15:04")
	wantStarted := time.UnixMilli(started).Format("2006-01-02 15:04")
	if !strings.Contains(joined, "updated: "+wantUpdated) {
		t.Errorf("header should use UpdatedAt (%s), got: %v", wantUpdated, lines)
	}
	if strings.Contains(joined, "updated: "+wantStarted) {
		t.Errorf("header should not use StartedAt (%s) when UpdatedAt is present, got: %v", wantStarted, lines)
	}
}

func TestInfoDialogHeaderFallsBackToStartedAt(t *testing.T) {
	started := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC).UnixMilli()
	s := Session{Name: "s2", CWD: "/tmp/nogit", StartedAt: started, UpdatedAt: 0}
	lines := infoDialogHeader(s)
	joined := strings.Join(lines, "\n")
	want := time.UnixMilli(started).Format("2006-01-02 15:04")
	if !strings.Contains(joined, "updated: "+want) {
		t.Errorf("header should fall back to StartedAt (%s), got: %v", want, lines)
	}
}

func TestInfoDialogHeaderShowsHostOnlyWhenRemote(t *testing.T) {
	local := infoDialogHeader(Session{Name: "s", CWD: "/tmp", Host: ""})
	for _, l := range local {
		if strings.HasPrefix(l, "host:") {
			t.Errorf("local session header should not show a host line: %v", local)
		}
	}
	remote := infoDialogHeader(Session{Name: "s", CWD: "/tmp", Host: "myhost"})
	found := false
	for _, l := range remote {
		if l == "host: myhost" {
			found = true
		}
	}
	if !found {
		t.Errorf("remote session header should show its host: %v", remote)
	}
}

func TestRenderInfoDialogOmitsNilTicketSection(t *testing.T) {
	header := []string{"name", "dir"}
	convoSec := startAsyncSection("conversation", func(ctx context.Context) (PreviewResult, error) {
		return PreviewResult{Content: "convo summary"}, nil
	})
	defer convoSec.close()
	out := renderInfoDialog(header, nil, convoSec, 80, 24)
	if strings.Contains(out, "ticket") {
		t.Errorf("no ticket id -> no ticket section, got:\n%s", out)
	}
}

func TestRenderInfoDialogShowsLoadingBeforeFetchLands(t *testing.T) {
	header := []string{"name"}
	block := make(chan struct{})
	convoSec := startAsyncSection("conversation", func(ctx context.Context) (PreviewResult, error) {
		<-block
		return PreviewResult{Content: "done"}, nil
	})
	defer func() { close(block); convoSec.close() }()
	out := renderInfoDialog(header, nil, convoSec, 80, 24)
	if !strings.Contains(out, "loading") {
		t.Errorf("want a loading indicator before the fetch lands, got:\n%s", out)
	}
}

func TestRenderInfoDialogHasOneDividerPerSection(t *testing.T) {
	header := []string{"name", "dir"}
	ticketSec := startAsyncSection("ticket", func(ctx context.Context) (PreviewResult, error) {
		return PreviewResult{Content: "ticket body"}, nil
	})
	defer ticketSec.close()
	convoSec := startAsyncSection("conversation", func(ctx context.Context) (PreviewResult, error) {
		return PreviewResult{Content: "convo summary"}, nil
	})
	defer convoSec.close()

	// Block until both sections have landed so the divider count isn't racy
	// against the loading placeholder (which also renders correctly, but
	// this test cares about the settled/loaded shape).
	for i := 0; i < 1000; i++ {
		t1, t2 := ticketSec.snapshot().Loaded, convoSec.snapshot().Loaded
		if t1 && t2 {
			break
		}
		time.Sleep(time.Millisecond)
	}

	out := renderInfoDialog(header, ticketSec, convoSec, 80, 40)
	// Match the divider as a full padded row, not a bare substring: the box's
	// top/bottom border lines are also runs of confirmBoxH (just innerWidth+2
	// long) and would otherwise contain the shorter divider as a substring.
	dividerRow := confirmBoxV + " " + strings.Repeat(confirmBoxH, infoDialogInnerWidth) + " " + confirmBoxV
	got := 0
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimLeft(line, " ") == dividerRow {
			got++
		}
	}
	if got != 2 {
		t.Errorf("want exactly 2 dividers (one before ticket, one before conversation), got %d:\n%s", got, out)
	}
}

func TestRenderInfoDialogShowsSectionErr(t *testing.T) {
	header := []string{"name"}
	convoSec := startAsyncSection("conversation", func(ctx context.Context) (PreviewResult, error) {
		return PreviewResult{}, errFakeFetch
	})
	defer convoSec.close()

	for i := 0; i < 1000; i++ {
		if convoSec.snapshot().Loaded {
			break
		}
		time.Sleep(time.Millisecond)
	}

	out := renderInfoDialog(header, nil, convoSec, 80, 24)
	if !strings.Contains(out, "unavailable: "+errFakeFetch.Error()) {
		t.Errorf("want the section's error reflected in output, got:\n%s", out)
	}
}

func TestRenderInfoDialogWrapsLongContent(t *testing.T) {
	header := []string{"name"}
	shortLine := "short"
	longLine := strings.Repeat("word ", 60) // far wider than any reasonable inner width

	convoSecShort := startAsyncSection("conversation", func(ctx context.Context) (PreviewResult, error) {
		return PreviewResult{Content: shortLine}, nil
	})
	defer convoSecShort.close()
	convoSecLong := startAsyncSection("conversation", func(ctx context.Context) (PreviewResult, error) {
		return PreviewResult{Content: longLine}, nil
	})
	defer convoSecLong.close()

	for i := 0; i < 1000; i++ {
		t1, t2 := convoSecShort.snapshot().Loaded, convoSecLong.snapshot().Loaded
		if t1 && t2 {
			break
		}
		time.Sleep(time.Millisecond)
	}

	shortOut := renderInfoDialog(header, nil, convoSecShort, 80, 40)
	longOut := renderInfoDialog(header, nil, convoSecLong, 80, 40)
	shortLines := strings.Count(shortOut, "\n")
	longLines := strings.Count(longOut, "\n")
	if longLines <= shortLines {
		t.Errorf("want long content wrapped across more output lines than short content, got long=%d short=%d:\nlong:\n%s\nshort:\n%s", longLines, shortLines, longOut, shortOut)
	}
	if !strings.Contains(longOut, "word word") {
		t.Errorf("want wrapped content still present, got:\n%s", longOut)
	}
}

var errFakeFetch = errFake("fake fetch failure")

type errFake string

func (e errFake) Error() string { return string(e) }

// FLEET's T box: a ticket section and no conversation divider or heading.
func TestRenderInfoDialogTicketOnly(t *testing.T) {
	header := []string{"FR-84", "card title"}
	ticketSec := startAsyncSection("ticket", func(ctx context.Context) (PreviewResult, error) {
		return PreviewResult{Content: "ticket body"}, nil
	})
	defer ticketSec.close()
	out := renderInfoDialog(header, ticketSec, nil, 80, 24)
	if !strings.Contains(out, "ticket:") || strings.Contains(out, "conversation") {
		t.Fatalf("ticket-only box:\n%s", out)
	}
	dividerRow := confirmBoxV + " " + strings.Repeat(confirmBoxH, infoDialogInnerWidth) + " " + confirmBoxV
	got := 0
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimLeft(line, " ") == dividerRow {
			got++
		}
	}
	if got != 1 {
		t.Fatalf("want 1 divider, got %d:\n%s", got, out)
	}
}

func TestTicketPickerKey(t *testing.T) {
	type step struct {
		key           string
		cur, n        int
		newCur, picks int
		done          bool
	}
	for _, s := range []step{
		{"1", 2, 3, 2, 0, true},
		{"3", 0, 3, 0, 2, true},
		{"4", 0, 3, 0, -1, false}, // past n: nothing
		{"0", 1, 3, 1, -1, false},
		{"9", 0, 9, 0, 8, true},
		{"j", 0, 3, 1, -1, false},
		{KeyDown, 1, 3, 2, -1, false},
		{KeyDown, 2, 3, 2, -1, false}, // clamped, no wrap
		{"k", 2, 3, 1, -1, false},
		{KeyUp, 0, 3, 0, -1, false},
		{KeyEnter, 1, 3, 1, 1, true},
		{"\r", 2, 3, 2, 2, true},
		{"\n", 0, 3, 0, 0, true},
		{KeyEsc, 1, 3, 1, -1, true},
		{"q", 1, 3, 1, -1, true},
		{"Q", 1, 3, 1, -1, true},
		{"\x03", 1, 3, 1, -1, true},
		{KeyLeft, 1, 3, 1, -1, true},
		{"x", 1, 3, 1, -1, false},
		{"T", 1, 3, 1, -1, false},
	} {
		cur, picked, done := ticketPickerKey(s.key, s.cur, s.n)
		if cur != s.newCur || picked != s.picks || done != s.done {
			t.Errorf("key %q at %d of %d = (%d, %d, %v), want (%d, %d, %v)",
				s.key, s.cur, s.n, cur, picked, done, s.newCur, s.picks, s.done)
		}
	}
}

func TestRenderTicketPicker(t *testing.T) {
	ids := []string{"DR-9090", "FR-126", "DR-5764"}
	out := renderTicketPicker(ids, "DR-9090: x", 0, 80, 24)
	for _, want := range []string{"Which ticket?", "DR-9090: x", "▸ 1  DR-9090", "  2  FR-126", "  3  DR-5764", "1–3 pick · ↑↓ Enter · Esc cancel"} {
		if !strings.Contains(out, want) {
			t.Errorf("cur 0 lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "▸ 2") {
		t.Errorf("cursor on two rows:\n%s", out)
	}
	out = renderTicketPicker(ids, "", 1, 80, 24)
	if !strings.Contains(out, "▸ 2  FR-126") || strings.Contains(out, "▸ 1") || !strings.Contains(out, "  1  DR-9090") {
		t.Errorf("cur 1:\n%s", out)
	}
	if n := len(strings.Split(out, "\n")); n > 24 {
		t.Errorf("%d lines on a 24-row terminal", n)
	}
	// A short terminal cuts the body, as renderInfoDialog does, and keeps
	// both borders on screen.
	for _, rows := range []int{8, 10, 12} {
		out = renderTicketPicker(ids, "a title", 0, 80, rows)
		lines := strings.Split(out, "\n")
		if len(lines) > rows {
			t.Errorf("rows %d: %d lines:\n%s", rows, len(lines), out)
		}
		last := strings.TrimLeft(lines[len(lines)-1], " ")
		if !strings.HasPrefix(last, confirmBoxBL) {
			t.Errorf("rows %d: bottom border missing:\n%s", rows, out)
		}
	}
}

// The ticket box shows the id once: the title carries it when it starts
// with it, else a bold id line sits above the title.
func TestTicketDialogHeader(t *testing.T) {
	for _, tc := range []struct {
		id, title string
		want      []string
	}{
		{"DR-9213", "DR-9213: re-read on dev", []string{"DR-9213: re-read on dev"}},
		{"DR-9213", "DR-9213", []string{"DR-9213"}},
		{"FR-156", "DR-9213: re-read on dev", []string{bold("FR-156"), "DR-9213: re-read on dev"}},
		{"DR-92", "DR-9213: re-read", []string{bold("DR-92"), "DR-9213: re-read"}},
		{"DR-1", "", []string{bold("DR-1")}},
	} {
		got := ticketDialogHeader(tc.id, tc.title)
		if strings.Join(got, "|") != strings.Join(tc.want, "|") {
			t.Fatalf("%q %q: %q, want %q", tc.id, tc.title, got, tc.want)
		}
	}
}
