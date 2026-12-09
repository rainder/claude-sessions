package main

import (
	"errors"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"
)

// stubMoshLookPath makes mosh installed (found) or missing for one test.
func stubMoshLookPath(t *testing.T, found bool) {
	t.Helper()
	orig := moshLookPath
	moshLookPath = func(string) (string, error) {
		if found {
			return "/usr/bin/mosh", nil
		}
		return "", exec.ErrNotFound
	}
	t.Cleanup(func() { moshLookPath = orig })
}

func TestRemoteAttachCommand(t *testing.T) {
	srv := ServerConfig{Name: "ws", Host: "10.0.0.2", SSHHost: "ws.example", SSHUser: "andy"}
	sshHead := append(sshConnectFlags(), "-t", "andy@ws.example", "tmux", "attach", "-t")
	moshHead := []string{"--ssh=" + moshSSHCommand(), "andy@ws.example", "--", "tmux", "attach", "-t"}
	cases := []struct {
		name     string
		target   string
		mosh     bool
		wantProg string
		wantArgs []string
	}{
		{"ssh target is shell-quoted", "=dr-1", false, "ssh", append(append([]string{}, sshHead...), "'=dr-1'")},
		{"mosh target stays raw", "=dr-1", true, "mosh", append(append([]string{}, moshHead...), "=dr-1")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prog, args := remoteAttachCommand(srv, tc.target, tc.mosh)
			if prog != tc.wantProg || !reflect.DeepEqual(args, tc.wantArgs) {
				t.Fatalf("got %s %q, want %s %q", prog, args, tc.wantProg, tc.wantArgs)
			}
		})
	}
}

// Both attach callers hand the transport an exact target (=name), so a
// reconnect never prefix-matches another session once theirs is gone.
func TestRemoteAttachCallersUseExactTarget(t *testing.T) {
	orig := newRemoteAttachDeps
	t.Cleanup(func() { newRemoteAttachDeps = orig })
	var last string
	newRemoteAttachDeps = func(c *actCtx, srv ServerConfig, session string) remoteAttachDeps {
		if session != "dr-1" {
			t.Fatalf("relay session = %q", session)
		}
		return remoteAttachDeps{
			once:    func(prog string, args []string) error { last = prog + " " + args[len(args)-1]; return nil },
			sshLoop: func(args []string) error { last = "ssh " + args[len(args)-1]; return nil },
			notice:  func(string) {},
			sleep:   func(time.Duration) {},
			now:     time.Now,
		}
	}
	for _, tc := range []struct {
		attach string
		want   string
	}{{"", "ssh '=dr-1'"}, {attachMosh, "mosh =dr-1"}} {
		stubMoshLookPath(t, true)
		srv := ServerConfig{Name: "ws", Host: "ws.example", Attach: tc.attach}
		last = ""
		if err := runRemoteAttach(&actCtx{}, srv, "dr-1"); err != nil || last != tc.want {
			t.Fatalf("runRemoteAttach(%q) ran %q, %v; want %q", tc.attach, last, err, tc.want)
		}
		last = ""
		if err := runFleetAttach(&actCtx{}, &srv, "dr-1"); err != nil || last != tc.want {
			t.Fatalf("runFleetAttach(%q) ran %q, %v; want %q", tc.attach, last, err, tc.want)
		}
	}
}

func TestMoshSSHCommandWordsNeedNoQuoting(t *testing.T) {
	words := append([]string{"ssh"}, sshConnectFlags()...)
	for _, w := range words {
		if w == "" || strings.ContainsAny(w, " \t\n'\"\\") {
			t.Fatalf("word %q would not survive mosh's shellwords split", w)
		}
	}
	if got := strings.Fields(moshSSHCommand()); !reflect.DeepEqual(got, words) {
		t.Fatalf("split = %q, want %q", got, words)
	}
	if !strings.Contains(moshSSHCommand(), "ConnectTimeout=10") {
		t.Fatalf("--ssh lacks ConnectTimeout: %q", moshSSHCommand())
	}
}

func TestAttachUsesMosh(t *testing.T) {
	cases := []struct {
		name   string
		attach string
		found  bool
		want   bool
	}{
		{"mosh asked and installed", attachMosh, true, true},
		{"mosh asked but missing locally", attachMosh, false, false},
		{"ssh by default", "", true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stubMoshLookPath(t, tc.found)
			if got := attachUsesMosh(ServerConfig{Attach: tc.attach}); got != tc.want {
				t.Fatalf("attachUsesMosh = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestParseConfigYAMLAttach(t *testing.T) {
	cfg := parseConfigYAML(`servers:
  - name: a
    host: h
    attach: mosh
  - name: b
    host: h
  - name: c
    host: h
    attach: rsh
  - name: d
    host: h
    attach: "MOSH"
  - name: e
    host: h
    attach: ssh
`)
	want := map[string]string{"a": attachMosh, "b": "", "c": "", "d": attachMosh, "e": ""}
	if len(cfg.Servers) != len(want) {
		t.Fatalf("servers = %d, want %d", len(cfg.Servers), len(want))
	}
	for _, s := range cfg.Servers {
		if s.Attach != want[s.Name] {
			t.Fatalf("%s: Attach = %q, want %q", s.Name, s.Attach, want[s.Name])
		}
	}
}

func TestRunRemoteAttachVia(t *testing.T) {
	quickFail, lost := exitErr(t, 1), exitErr(t, 255)
	killed := exec.Command("sh", "-c", "kill -9 $$").Run()
	if !exitedBySignal(killed) || exitedBySignal(quickFail) || exitedBySignal(nil) {
		t.Fatalf("exitedBySignal misreads %v / %v", killed, quickFail)
	}
	startErr := errors.New("fork/exec mosh: permission denied")
	long, quick := time.Minute, time.Second
	srv := ServerConfig{Name: "ws", Host: "ws.example", Attach: attachMosh}
	cases := []struct {
		name     string
		attach   string
		found    bool
		moshErr  error
		moshRan  time.Duration
		sshErr   error
		wantRuns []string // "mosh" (once) / "ssh" (reconnect loop), in order
		wantErr  error
		wantRst  int
	}{
		{"ssh server never runs mosh", "", true, nil, 0, nil, []string{"ssh"}, nil, 0},
		{"mosh missing locally uses ssh", attachMosh, false, nil, 0, lost, []string{"ssh"}, lost, 0},
		{"mosh long session returns as is", attachMosh, true, nil, long, nil, []string{"mosh"}, nil, 0},
		{"mosh quick detach does not fall back", attachMosh, true, nil, quick, nil, []string{"mosh"}, nil, 0},
		{"mosh long then non-zero returns as is", attachMosh, true, lost, long, nil, []string{"mosh"}, lost, 0},
		{"mosh quick non-zero falls back to ssh", attachMosh, true, quickFail, quick, nil, []string{"mosh", "ssh"}, nil, 1},
		{"mosh quick start error falls back to ssh", attachMosh, true, startErr, 0, quickFail, []string{"mosh", "ssh"}, quickFail, 1},
		{"mosh at ConnectTimeout still falls back", attachMosh, true, quickFail, sshConnectTimeout, nil, []string{"mosh", "ssh"}, nil, 1},
		{"mosh at exactly the minimum returns as is", attachMosh, true, quickFail, reconnectMinConnected, nil, []string{"mosh"}, quickFail, 0},
		{"mosh quick exit by signal (Ctrl-C) does not fall back", attachMosh, true, killed, quick, nil, []string{"mosh"}, killed, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stubMoshLookPath(t, tc.found)
			s := srv
			s.Attach = tc.attach
			clock := time.Unix(1000, 0)
			var runs, notices []string
			var slept []time.Duration
			err := runRemoteAttachVia(s, "=dr-1", remoteAttachDeps{
				once: func(prog string, args []string) error {
					runs = append(runs, prog)
					if prog != "mosh" || args[len(args)-1] != "=dr-1" {
						t.Fatalf("once got %s %q", prog, args)
					}
					clock = clock.Add(tc.moshRan)
					return tc.moshErr
				},
				sshLoop: func(args []string) error {
					runs = append(runs, "ssh")
					if args[len(args)-1] != "'=dr-1'" {
						t.Fatalf("ssh args %q", args)
					}
					return tc.sshErr
				},
				notice: func(line string) { notices = append(notices, line) },
				sleep:  func(d time.Duration) { slept = append(slept, d) },
				now:    func() time.Time { return clock },
			})
			if err != tc.wantErr {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if !reflect.DeepEqual(runs, tc.wantRuns) {
				t.Fatalf("runs = %q, want %q", runs, tc.wantRuns)
			}
			if len(notices) != tc.wantRst || len(slept) != tc.wantRst {
				t.Fatalf("notices = %q, sleeps = %v; want %d each", notices, slept, tc.wantRst)
			}
			if tc.wantRst > 0 && (notices[0] != "mosh to ws failed — attaching over ssh" || slept[0] != moshFallbackPause) {
				t.Fatalf("notice %q, sleep %v", notices[0], slept[0])
			}
		})
	}
}
