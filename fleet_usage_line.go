package main

import (
	"fmt"
	"strings"
	"time"
)

// fleetLiveUsageLine is this machine's live account in the main screen's
// usage lines, nil when it has none.
func fleetLiveUsageLine(lines []accountUsageLine) *accountUsageLine {
	for i := range lines {
		if lines[i].mine && lines[i].info != nil {
			return &lines[i]
		}
	}
	return nil
}

// fleetUsageText is the Fleet view header's weekly usage, at most room cells:
// "work 7d ██████████ 48% 3d", in the main header's colours and with its stale
// marker. When it does not fit it loses the reset time, then the account
// name, then bar cells down to usageBarMin; a narrower room gives "". The
// stale marker shortens but never goes, or an old reading would pass as live.
func fleetUsageText(l *accountUsageLine, room int, now time.Time) string {
	if l == nil || l.info == nil {
		return ""
	}
	week := l.info.SevenDay
	name, reset := "", ""
	if n := fleetOneLine(fleetDisplayText(l.label)); n != "" {
		name = dim(n) + " "
	}
	if r := formatUntil(week.ResetsAt); r != "" {
		reset = " " + r
	}
	mark, short := "", ""
	if m := usageLineMarker(*l, now); m != "" {
		mark, short = " "+dim(m), " "+dim(usageLineMarkerShort(*l, now))
	}
	build := func(name, reset, mark string, barW int) string {
		bar := colorize(usageColor(week.Pct), usageBar(week.Pct, barW))
		return name + "7d " + bar + fmt.Sprintf(" %.0f%%", week.Pct) + reset + mark
	}
	tries := []string{
		build(name, reset, mark, usageBarMax),
		build(name, reset, short, usageBarMax),
		build(name, "", short, usageBarMax),
	}
	for w := usageBarMax; w >= usageBarMin; w-- {
		tries = append(tries, build("", "", short, w))
	}
	for _, s := range tries {
		if visualLen(s) <= room {
			return strings.TrimRight(s, " ")
		}
	}
	return ""
}
