package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Every session this program starts gets its own memory cap, so one runaway
// job is killed instead of pushing the whole user over the host's limit, where
// the kernel slows every session and this server along with them.
//
// tmux already puts each pane in a systemd scope, but capping that one is no
// good: its OOMPolicy is "stop" and cannot be changed later, so after killing
// the greedy process systemd ends the rest of the session too, claude included.
// The new pane's shell is moved to a scope of our own instead, with OOMPolicy
// "continue", before anything is typed into it: whatever it starts later is
// born inside. The scope goes away with its last process.

const (
	sessionMemoryDefaultGiB = 24
	sessionSwapMaxBytes     = 2 << 30
	sessionMemoryTimeout    = 5 * time.Second
)

// sessionMemoryMaxGiB reads ~/.config/claude-sessions/session-memory-max: a
// whole number of GiB, or "off" (0 here). Missing means the default; so does a
// file that does not parse, since a typo must not remove the cap silently.
func sessionMemoryMaxGiB() int {
	data, err := os.ReadFile(filepath.Join(ConfigDir(), "session-memory-max"))
	if err != nil {
		return sessionMemoryDefaultGiB
	}
	v := strings.TrimSpace(string(data))
	if v == "off" {
		return 0
	}
	if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 1<<20 {
		return n
	}
	fmt.Fprintf(os.Stderr, "claude-sessions: session-memory-max is neither a number of GiB nor \"off\"; using %d\n", sessionMemoryDefaultGiB)
	return sessionMemoryDefaultGiB
}

var scopeNameUnsafe = regexp.MustCompile(`[^A-Za-z0-9_-]+`)

// sessionScopeArgs is the busctl call that moves pid into a new capped scope.
// Slice is the user manager's root, where tmux's own pane scopes are, so the
// session keeps the CPU share it had there.
func sessionScopeArgs(tname string, pid, gib int) []string {
	unit := fmt.Sprintf("claude-session-%s-%d.scope", scopeNameUnsafe.ReplaceAllString(tname, "_"), pid)
	return []string{"--user", "--quiet", "call",
		"org.freedesktop.systemd1", "/org/freedesktop/systemd1", "org.freedesktop.systemd1.Manager",
		"StartTransientUnit", "ssa(sv)a(sa(sv))", unit, "fail", "6",
		"PIDs", "au", "1", strconv.Itoa(pid),
		"Slice", "s", "--", "-.slice",
		"MemoryMax", "t", strconv.FormatInt(int64(gib)<<30, 10),
		"MemorySwapMax", "t", strconv.Itoa(sessionSwapMaxBytes),
		"OOMPolicy", "s", "continue",
		"CollectMode", "s", "inactive-or-failed",
		"0"}
}

// capSessionMemory is a seam: TestMain makes it a no-op, so no test moves a
// real process.
var capSessionMemory = capSessionMemorySystemd

// capSessionMemorySystemd caps the tmux session created a moment ago. Best
// effort: without systemd (macOS, a container) or on any failure the session
// runs without a cap, as it always did.
func capSessionMemorySystemd(tname string) {
	if runtime.GOOS != "linux" {
		return
	}
	if _, err := exec.LookPath("busctl"); err != nil {
		return
	}
	gib := sessionMemoryMaxGiB()
	if gib == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), sessionMemoryTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "tmux", "list-panes", "-t", tmuxExactTarget(tname+":"), "-F", "#{pane_pid}").Output()
	pid := 0
	if err == nil {
		pid, err = strconv.Atoi(strings.TrimSpace(string(out)))
	}
	if err == nil && pid <= 1 {
		err = fmt.Errorf("bad pane pid %d", pid)
	}
	if err == nil {
		err = exec.CommandContext(ctx, "busctl", sessionScopeArgs(tname, pid, gib)...).Run()
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "claude-sessions: no memory cap on tmux session %q: %v\n", tname, err)
	}
}
