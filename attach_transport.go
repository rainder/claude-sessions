package main

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// attachMosh is the servers.yaml `attach:` value that attaches over mosh.
// Anything else (or no key) attaches over ssh.
const attachMosh = "mosh"

// moshLookPath finds the local mosh binary; a test seam.
var moshLookPath = exec.LookPath

// attachUsesMosh reports whether an attach to srv goes over mosh: the server
// asks for it and mosh is installed here. Otherwise ssh.
func attachUsesMosh(srv ServerConfig) bool {
	if srv.Attach != attachMosh {
		return false
	}
	_, err := moshLookPath("mosh")
	return err == nil
}

// moshSSHCommand is mosh's --ssh value. mosh 1.4 splits it with shellwords,
// so no word may hold a space or a quote (a test pins that).
func moshSSHCommand() string {
	return strings.Join(append([]string{"ssh"}, sshConnectFlags()...), " ")
}

// remoteAttachCommand is the one builder for a remote `tmux attach -t
// target`, shared by runRemoteAttach and the FLEET view, so the two cannot
// drift. target is already exact (tmuxExactTarget). ssh hands its remote
// words to the remote login shell, so the ssh target is shell-quoted (zsh
// reads a word starting with "=" as a command path). mosh shell-quotes every
// word after `--` itself (shell_quote in /usr/bin/mosh), so the mosh target
// stays raw: our own quotes would reach tmux literally.
func remoteAttachCommand(srv ServerConfig, target string, mosh bool) (string, []string) {
	if mosh {
		return "mosh", []string{"--ssh=" + moshSSHCommand(), srv.EffectiveSSHTarget(), "--", "tmux", "attach", "-t", target}
	}
	return "ssh", sshInteractiveArgs(srv, "tmux", "attach", "-t", shellQuote(target))
}

// moshFallbackPause is how long the "attaching over ssh" line stays up
// before the ssh attempt clears it.
const moshFallbackPause = 1500 * time.Millisecond

// moshFallbackLine tells Andy a quick mosh failure is falling back to ssh.
// host must already be safe to draw (reconnectHostLabel).
func moshFallbackLine(host string) string {
	return "mosh to " + host + " failed — attaching over ssh"
}

// exitedBySignal reports whether err is a child that a signal ended (Andy's
// Ctrl-C reaches mosh, which is in the foreground process group).
func exitedBySignal(err error) bool {
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return false
	}
	ws, ok := ee.Sys().(syscall.WaitStatus)
	return ok && ws.Signaled()
}

// remoteAttachDeps are runRemoteAttachVia's seams. once runs one attach
// (prog args...) with the paste relay; sshLoop runs the ssh argv inside the
// reconnect loop; notice clears the terminal modes a failed mosh left behind
// and draws one line, which stays up for sleep(moshFallbackPause).
type remoteAttachDeps struct {
	once    func(prog string, args []string) error
	sshLoop func(args []string) error
	notice  func(line string)
	sleep   func(time.Duration)
	now     func() time.Time
}

// runRemoteAttachVia attaches to target on srv. Over ssh it runs the
// reconnect loop (attach_reconnect.go). Over mosh it runs once with no loop
// (mosh roams and reconnects itself); a mosh that fails (any error) within
// reconnectMinConnected falls back to ssh once, with the loop. A quick exit
// 0 is a detach, a mosh ended by a signal is Andy's Ctrl-C, and a mosh that
// ran longer returns as is.
func runRemoteAttachVia(srv ServerConfig, target string, d remoteAttachDeps) error {
	_, sshArgs := remoteAttachCommand(srv, target, false)
	if !attachUsesMosh(srv) {
		return d.sshLoop(sshArgs)
	}
	prog, args := remoteAttachCommand(srv, target, true)
	start := d.now()
	err := d.once(prog, args)
	if err == nil || exitedBySignal(err) || d.now().Sub(start) >= reconnectMinConnected {
		return err
	}
	d.notice(moshFallbackLine(reconnectHostLabel(srv)))
	d.sleep(moshFallbackPause)
	return d.sshLoop(sshArgs)
}

// newRemoteAttachDeps builds the real seams for an attach to session on srv
// through c's terminal; a var so tests can see what both callers run.
var newRemoteAttachDeps = func(c *actCtx, srv ServerConfig, session string) remoteAttachDeps {
	return remoteAttachDeps{
		once: func(prog string, args []string) error {
			return runOnceWithPasteRelay(c, srv, session, "", prog, args)
		},
		sshLoop: func(args []string) error { return runSSHWithPasteRelay(c, srv, session, args) },
		notice: func(line string) {
			_, _ = io.WriteString(os.Stdout, reconnectTerminalReset+line)
		},
		sleep: waitDroppingInput,
		now:   time.Now,
	}
}

// waitDroppingInput waits d while reading and discarding stdin (pollEvents,
// the one reader), so keys pressed at the mosh-failed line never reach the
// ssh attach that follows.
func waitDroppingInput(d time.Duration) {
	dec := newInputDecoder()
	deadline := time.Now().Add(d)
	for rem := time.Until(deadline); rem > 0; rem = time.Until(deadline) {
		_, _ = pollEvents(dec, rem, nil)
	}
}

// runRemoteAttachTarget is runRemoteAttachVia on the real terminal; session
// is the tmux session the paste relay serves, target its exact tmux target.
func runRemoteAttachTarget(c *actCtx, srv ServerConfig, session, target string) error {
	return runRemoteAttachVia(srv, target, newRemoteAttachDeps(c, srv, session))
}
