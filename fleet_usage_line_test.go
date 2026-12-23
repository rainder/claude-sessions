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

func TestFleetHostUsageLine(t *testing.T) {
	now := time.Now()
	pct := func(p float64) *UsageInfo { return &UsageInfo{SevenDay: usageBucket{Pct: p}} }
	ago := func(m int) time.Time { return now.Add(-time.Duration(m) * time.Minute) }
	local := AccountUsage{Account: "mac@x.ai", Info: pct(10), FetchedAt: ago(1)}
	ws := func(account string, cached ...remoteClaudeReading) []RemoteResult {
		return []RemoteResult{{Name: "other", Usage: &AccountUsage{Account: "other@x.ai", Info: pct(99), FetchedAt: now}},
			{Name: "ws", Usage: &AccountUsage{Account: account}, CachedClaude: cached}}
	}
	vertex := ws("work@x.ai", remoteClaudeReading{Account: "work@x.ai", Info: pct(48), FetchedAt: ago(2)})
	vertex[1].ClaudeProvider = "vertex"
	onVertex := claudeProviderInfo{Provider: "vertex"}
	for _, tc := range []struct {
		name     string
		host     string
		provider claudeProviderInfo
		known    []KnownAccountUsage
		remotes  []RemoteResult
		label    string // "" = no bar
		pct      float64
		stale    bool
	}{
		{"FLEET here", "", claudeProviderInfo{}, nil, ws("work@x.ai"), "mac", 10, false},
		{"FLEET here, on Vertex", "", onVertex, nil, nil, "", 0, false},
		{"remote, from its cache", "ws", claudeProviderInfo{}, nil,
			ws("Work@x.ai", remoteClaudeReading{Account: "work@x.ai", Info: pct(48), FetchedAt: ago(2)}), "Work", 48, false},
		{"remote, this machine on Vertex", "ws", onVertex, nil,
			ws("work@x.ai", remoteClaudeReading{Account: "work@x.ai", Info: pct(48), FetchedAt: ago(2)}), "work", 48, false},
		{"remote on Vertex", "ws", claudeProviderInfo{}, nil, vertex, "", 0, false},
		{"remote, a newer saved account here", "ws", claudeProviderInfo{}, []KnownAccountUsage{{Account: "work@x.ai", Info: pct(50), FetchedAt: ago(1)}},
			ws("work@x.ai", remoteClaudeReading{Account: "work@x.ai", Info: pct(48), FetchedAt: ago(2)}), "work", 50, false},
		{"remote shares this machine's account", "ws", claudeProviderInfo{}, nil, ws("mac@x.ai"), "mac", 10, false},
		{"remote, an old reading", "ws", claudeProviderInfo{}, nil,
			ws("work@x.ai", remoteClaudeReading{Account: "work@x.ai", Info: pct(48), FetchedAt: ago(600)}), "work", 48, true},
		{"remote, no numbers: never another account's", "ws", claudeProviderInfo{}, nil, ws("work@x.ai"), "", 0, false},
		{"remote, account unknown", "ws", claudeProviderInfo{}, nil, ws(""), "", 0, false},
		{"unknown host", "gone", claudeProviderInfo{}, nil, ws("work@x.ai"), "", 0, false},
	} {
		l := fleetHostUsageLine(tc.host, tc.provider, local, tc.known, tc.remotes, now)
		if tc.label == "" {
			if l != nil {
				t.Errorf("%s: got %+v, want no bar", tc.name, l)
			}
			continue
		}
		if l == nil || l.label != tc.label || l.info.SevenDay.Pct != tc.pct || l.stale != tc.stale {
			t.Errorf("%s: got %+v, want %s %.0f%% stale=%v", tc.name, l, tc.label, tc.pct, tc.stale)
		}
	}
}
