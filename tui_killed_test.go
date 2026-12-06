package main

import (
	"fmt"
	"testing"
)

// A kill job that succeeded can land before a LocalHub snapshot taken while
// the process was still alive. The row stays hidden until a snapshot no
// longer lists it, and a recycled pid with another session id is not hidden.
func TestFilterKilledLocal(t *testing.T) {
	killed := map[killedKey]bool{{pid: 7, sessionID: "a"}: true}
	rows := []Session{{PID: 7, SessionID: "a"}, {PID: 8, SessionID: "b"}}

	got := filterKilledLocal(rows, killed, false)
	if fmt.Sprint(len(got), got[0].PID) != "1 8" || len(rows) != 2 || rows[0].PID != 7 {
		t.Fatalf("got %v (rows %v)", got, rows)
	}
	// A stale snapshot still listing it: hidden, and remembered.
	if got := filterKilledLocal(rows, killed, true); len(got) != 1 || len(killed) != 1 {
		t.Fatalf("stale snapshot: got %v killed %v", got, killed)
	}
	// Recycled pid, new session id: shown.
	if got := filterKilledLocal([]Session{{PID: 7, SessionID: "new"}}, killed, true); len(got) != 1 {
		t.Fatalf("recycled pid hidden: %v", got)
	}
	// That snapshot did not list (7, "a"): forgotten.
	if len(killed) != 0 {
		t.Fatalf("killed = %v, want pruned", killed)
	}
}
