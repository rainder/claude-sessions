package main

import (
	"strings"
	"testing"
	"time"
)

func fleetTestUsage() *accountUsageLine {
	return &accountUsageLine{label: "work", mine: true, info: &UsageInfo{
		SevenDay: usageBucket{Pct: 48, ResetsAt: time.Now().Add(3*24*time.Hour + time.Hour)}}}
}

func TestFleetUsageText(t *testing.T) {
	now := time.Now()
	l := fleetTestUsage()
	bar := func(n, w int) string { return strings.Repeat("█", n) + strings.Repeat("░", w-n) }
	for _, tc := range []struct {
		room int
		want string
	}{
		{80, "work 7d " + bar(5, 10) + " 48% 3d"},
		{25, "work 7d " + bar(5, 10) + " 48% 3d"},
		{24, "work 7d " + bar(5, 10) + " 48%"},
		{21, "7d " + bar(5, 10) + " 48%"},
		{11, "7d " + bar(2, 4) + " 48%"},
		{10, ""}, {-5, ""},
	} {
		if got := stripANSI(fleetUsageText(l, tc.room, now)); got != tc.want {
			t.Errorf("room %d: %q, want %q", tc.room, got, tc.want)
		}
	}
	if fleetUsageText(nil, 80, now) != "" || fleetUsageText(&accountUsageLine{}, 80, now) != "" {
		t.Error("no reading must draw nothing")
	}
	l.info.SevenDay.ResetsAt = now.Add(-time.Hour)
	if got := stripANSI(fleetUsageText(l, 80, now)); !strings.HasSuffix(got, "48%") {
		t.Errorf("a past reset has no countdown: %q", got)
	}
	l.stale, l.fetchedAt = true, now.Add(-12*time.Minute)
	for _, room := range []int{80, 30, 20, 17} {
		if got := stripANSI(fleetUsageText(l, room, now)); !strings.Contains(got, "stale") {
			t.Errorf("room %d: an old reading must say so: %q", room, got)
		}
	}
	l.info.SevenDay.Pct = 95
	if !strings.Contains(fleetUsageText(l, 80, now), "\x1b[1;31m") {
		t.Error("95% must be red")
	}
}

func TestFleetHeaderUsage(t *testing.T) {
	now := time.Now()
	st := fleetTestState(fleetRenderView(now), now)
	st.usage = fleetTestUsage()
	for cols := 30; cols <= 200; cols++ {
		l := stripANSI(fleetHeaderLine(st, cols, now))
		if !strings.HasPrefix(l, "FLEET ● idle  state 2m ago") || visualLen(l) > cols {
			t.Fatalf("cols %d: %q", cols, l)
		}
		if strings.Contains(l, "decide") {
			t.Fatalf("the counts must be gone: %q", l)
		}
	}
	if l := stripANSI(fleetHeaderLine(st, 100, now)); !strings.HasSuffix(l, "48% 3d") || visualLen(l) != 100 {
		t.Errorf("the bar sits at the right edge: %q", l)
	}
}

func TestFleetLiveUsageLine(t *testing.T) {
	info := &UsageInfo{}
	if fleetLiveUsageLine([]accountUsageLine{{label: "x", info: info}, {mine: true}}) != nil {
		t.Error("a foreign account or an empty line must not pass as the live one")
	}
	if l := fleetLiveUsageLine([]accountUsageLine{{info: info}, {label: "me", mine: true, info: info}}); l == nil || l.label != "me" {
		t.Errorf("got %+v", l)
	}
}
