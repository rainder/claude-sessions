package main

import (
	"fmt"
	"strings"
	"time"
)

// fleetHostUsageLine is the live Claude account of the host FLEET runs on:
// host is the state's Host, "" for this machine. The account comes from that
// host itself; its numbers are the newest reading the main screen holds for
// that email, wherever it came from (this machine's live account, its saved
// accounts, or any host's cache), since a remote reports who is live but not
// always the numbers. nil when the account or its numbers are unknown, or when
// that host bills through Vertex or Bedrock: another account's bar must never
// stand in for it.
func fleetHostUsageLine(host string, provider claudeProviderInfo, local AccountUsage, known []KnownAccountUsage, remotes []RemoteResult, now time.Time) *accountUsageLine {
	live := &local
	if host != "" {
		live = nil
		for _, r := range remotes {
			if fleetHostName(r.Name) == host {
				live, provider = r.Usage, claudeProviderInfo{Provider: r.ClaudeProvider}
				break
			}
		}
	}
	if live == nil || provider.Provider != "" {
		return nil
	}
	email := strings.ToLower(strings.TrimSpace(live.Account))
	var best *accountUsageLine
	add := func(info *UsageInfo, at time.Time, stale bool) {
		if info != nil && (best == nil || at.After(best.fetchedAt)) {
			best = &accountUsageLine{label: accountLocalPart(live.Account), email: live.Account, info: info, fetchedAt: at, stale: stale}
		}
	}
	add(live.Info, live.FetchedAt, live.Stale)
	if email == "" {
		return best // its own numbers, no name to match others by
	}
	same := func(account string) bool { return strings.ToLower(strings.TrimSpace(account)) == email }
	if same(local.Account) {
		add(local.Info, local.FetchedAt, local.Stale)
	}
	for _, k := range known {
		if same(k.Account) {
			add(k.Info, k.FetchedAt, k.Stale)
		}
	}
	if b, ok := bestRemoteReadings(remotes)[email]; ok {
		add(b.r.Info, b.r.FetchedAt, usageNumbersStale(now, b.r.FetchedAt, b.r.Stale))
	}
	return best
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
