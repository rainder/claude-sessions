package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestSessionMemoryMaxGiB(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	if got := sessionMemoryMaxGiB(); got != 24 {
		t.Fatalf("no file: %d, want 24", got)
	}
	if err := os.MkdirAll(ConfigDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	for text, want := range map[string]int{"off\n": 0, "40\n": 40, "": 24, "0": 24, "-3": 24, "24G": 24, "99999999999": 24} {
		if err := os.WriteFile(filepath.Join(ConfigDir(), "session-memory-max"), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := sessionMemoryMaxGiB(); got != want {
			t.Errorf("%q: %d, want %d", text, got, want)
		}
	}
}

func TestSessionScopeArgs(t *testing.T) {
	args := sessionScopeArgs("a b/ü;x.y", 42, 24)
	if !slices.Contains(args, "claude-session-a_b_x_y-42.scope") {
		t.Errorf("unit name not cleaned: %q", args)
	}
	got := strings.Join(args, " ")
	// OOMPolicy continue is what keeps claude alive when a child is killed.
	for _, want := range []string{"PIDs au 1 42", "Slice s -- -.slice", "MemoryMax t 25769803776", "OOMPolicy s continue"} {
		if !strings.Contains(got, want) {
			t.Errorf("args %q lack %q", got, want)
		}
	}
}

// The cap must be in place before a spawn types its command: only processes
// started afterwards are born inside the scope.
func TestNewDetachedSessionCapsMemory(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	old := capSessionMemory
	t.Cleanup(func() { capSessionMemory = old })
	var capped []string
	capSessionMemory = func(name string) { capped = append(capped, name) }
	if err := tmuxNewDetachedSession("work", "/tmp", 80, 24); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(capped, []string{"work"}) {
		t.Fatalf("capped = %q, want [work]", capped)
	}
}
