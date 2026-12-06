package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Switching a host's Claude Code between a subscription account and Vertex
// (Ctrl+W, `account claude switch vertex`, POST /account/switch). Vertex is a
// reserved name, not a snapshot: switching to it restores the saved Vertex
// env keys into ~/.claude/settings.json, and switching to an account while on
// Vertex saves those keys to provider-vertex.json and removes them. The OAuth
// credential is never touched by the Vertex leg. Design:
// docs/superpowers/specs/2026-12-06-ctrlw-vertex-design.md.

// vertexSnapshotFile is the saved Vertex env, beside the account snapshots:
// {"env": {...}}, 0600. Its name has neither a leading dot nor a credential
// suffix, so snapshotAccountNames never lists it as an account.
const vertexSnapshotFile = "provider-vertex.json"

// vertexGcloudTimeout bounds the readiness check run before a switch to
// Vertex.
const vertexGcloudTimeout = 20 * time.Second

// errNoVertexSnapshot: a switch to vertex on a host that has no usable saved
// Vertex env. POST /account/switch maps it to no_vertex_snapshot.
var errNoVertexSnapshot = errors.New("no saved Vertex settings")

// errGcloudNotReady: gcloud application-default credentials did not produce
// a token, so sessions started on Vertex would fail. POST /account/switch
// maps it to gcloud_not_ready.
var errGcloudNotReady = errors.New("gcloud application-default credentials are not ready")

// vertexProviderEnvKey reports whether a settings.json env key belongs to the
// Vertex provider and moves with it. The model names move too: the Vertex
// form (claude-haiku-4-5@20251001) is wrong on the subscription API.
func vertexProviderEnvKey(k string) bool {
	switch k {
	case "CLAUDE_CODE_USE_VERTEX", "ANTHROPIC_VERTEX_PROJECT_ID", "CLOUD_ML_REGION",
		"CLAUDE_CODE_SKIP_VERTEX_AUTH", "ANTHROPIC_MODEL", "ANTHROPIC_SMALL_FAST_MODEL":
		return true
	}
	if strings.HasPrefix(k, "VERTEX_REGION_") {
		return true
	}
	return strings.HasPrefix(k, "ANTHROPIC_DEFAULT_") && strings.HasSuffix(k, "_MODEL")
}

// claudeSettingsPath is ~/.claude/settings.json. A seam: TestMain makes it
// refuse the developer's real home, so no test reads or writes the real file.
var claudeSettingsPath = func() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".claude", "settings.json"), nil
}

// vertexSnapshotPath is ~/.claude/provider-vertex.json. A seam like
// claudeSettingsPath.
var vertexSnapshotPath = func() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".claude", vertexSnapshotFile), nil
}

// vertexGcloudReady checks that `gcloud auth application-default
// print-access-token` succeeds within vertexGcloudTimeout. Its output (a
// token, or stderr that may quote one) is never logged or returned. A seam:
// TestMain makes it panic, so no test runs the real gcloud.
var vertexGcloudReady = func(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, vertexGcloudTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "gcloud", "auth", "application-default", "print-access-token")
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return errors.New("timed out")
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return fmt.Errorf("exit status %d", exitErr.ExitCode())
		}
		if errors.Is(err, exec.ErrNotFound) {
			return errors.New("gcloud not found on PATH")
		}
		return errors.New("could not run gcloud")
	}
	if len(bytes.TrimSpace(out)) == 0 {
		return errors.New("gcloud printed no token")
	}
	return nil
}

// patchClaudeSettingsEnv rewrites ~/.claude/settings.json's env object:
// every key remove reports true is deleted, then every key in set is written
// (env is created when missing and set is not empty). Every other top-level
// key is written back byte-for-byte as it was read; env's own non-string
// values survive as raw JSON. Top-level keys come out sorted (key order is
// not preserved: cosmetic, accepted in the design).
//
// Refuses, writing nothing, when the file is not a JSON object or env is not
// an object. A missing file is an empty object: created (0600) when there is
// something to set, left alone otherwise. A symlinked settings.json is
// resolved and its target is written, keeping the target's mode; the write is
// temp-then-rename, since a live Claude Code process may be reading it.
func patchClaudeSettingsEnv(set map[string]string, remove func(string) bool) error {
	path, err := claudeSettingsPath()
	if err != nil {
		return err
	}
	target := path
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		target, err = filepath.EvalSymlinks(path)
		if err != nil {
			return fmt.Errorf("resolve settings.json symlink: %w", err)
		}
	}
	perm := os.FileMode(0600)
	data, err := os.ReadFile(target)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if len(set) == 0 {
			return nil
		}
		data = []byte("{}")
	case err != nil:
		return fmt.Errorf("read settings.json: %w", err)
	default:
		if fi, err := os.Stat(target); err == nil {
			perm = fi.Mode().Perm()
		}
	}
	top, err := decodeJSONObject(data)
	if err != nil {
		return fmt.Errorf("settings.json is not a JSON object, not touching it: %w", err)
	}
	env := map[string]json.RawMessage{}
	if raw, ok := top["env"]; ok {
		env, err = decodeJSONObject(raw)
		if err != nil {
			return fmt.Errorf("settings.json env is not an object, not touching it: %w", err)
		}
	} else if len(set) == 0 {
		return nil // nothing to remove from an env that is not there
	}
	if remove != nil {
		for k := range env {
			if remove(k) {
				delete(env, k)
			}
		}
	}
	for k, v := range set {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		env[k] = b
	}
	envOut, err := json.MarshalIndent(env, "  ", "  ")
	if err != nil {
		return err
	}
	top["env"] = envOut
	return writeFileAtomic(target, encodeJSONObjectRaw(top), perm)
}

// decodeJSONObject decodes one JSON object into its raw member values. A
// valid JSON value that is not an object (null included) is an error.
func decodeJSONObject(data []byte) (map[string]json.RawMessage, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, errors.New("not an object")
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &m); err != nil {
		return nil, err
	}
	if m == nil {
		m = map[string]json.RawMessage{}
	}
	return m, nil
}

// encodeJSONObjectRaw writes m as a 2-space-indented object whose member
// values are copied verbatim. json.MarshalIndent would re-indent (and so
// rewrite) every nested value; this keeps each one byte-for-byte.
func encodeJSONObjectRaw(m map[string]json.RawMessage) []byte {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b bytes.Buffer
	b.WriteString("{")
	for i, k := range keys {
		if i > 0 {
			b.WriteString(",")
		}
		kb, _ := json.Marshal(k)
		b.WriteString("\n  ")
		b.Write(kb)
		b.WriteString(": ")
		b.Write(m[k])
	}
	if len(keys) > 0 {
		b.WriteString("\n")
	}
	b.WriteString("}\n")
	return b.Bytes()
}

// vertexSnapshot is provider-vertex.json's shape.
type vertexSnapshot struct {
	Env map[string]string `json:"env"`
}

// readVertexSnapshot is the saved Vertex env, Vertex keys only (a hand-edited
// file cannot smuggle any other key into settings.json). A missing or empty
// file, or one without a truthy CLAUDE_CODE_USE_VERTEX, is
// errNoVertexSnapshot: restoring it would not put the host on Vertex.
func readVertexSnapshot() (map[string]string, error) {
	path, err := vertexSnapshotPath()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%w on this host (%s is missing) — it is saved the first time the host switches from Vertex to an account", errNoVertexSnapshot, vertexSnapshotFile)
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", vertexSnapshotFile, err)
	}
	var snap vertexSnapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return nil, fmt.Errorf("%w: %s does not parse: %v", errNoVertexSnapshot, vertexSnapshotFile, err)
	}
	env := make(map[string]string, len(snap.Env))
	for k, v := range snap.Env {
		if vertexProviderEnvKey(k) {
			env[k] = v
		}
	}
	if !claudeEnvTruthy(env["CLAUDE_CODE_USE_VERTEX"]) {
		return nil, fmt.Errorf("%w: %s does not turn CLAUDE_CODE_USE_VERTEX on", errNoVertexSnapshot, vertexSnapshotFile)
	}
	return env, nil
}

// writeVertexSnapshot saves env as provider-vertex.json, 0600, atomically.
func writeVertexSnapshot(env map[string]string) error {
	path, err := vertexSnapshotPath()
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(vertexSnapshot{Env: env}, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, append(data, '\n'), 0600)
}

// vertexSwitchLabel is what a switch to Vertex reports where an account
// switch reports the live email: the Vertex project, else "vertex".
func vertexSwitchLabel(project string) string {
	if project = strings.TrimSpace(project); project != "" {
		return project
	}
	return claudeProviderVertex
}

// switchToVertexLocked is switchAccountLocked for the reserved name vertex,
// already holding the account lock. The step order is the contract: refuse
// while the pending-switch marker is armed → no-op when the host already
// bills through Vertex (touch nothing) → require the saved Vertex env
// (errNoVertexSnapshot) → gcloud readiness (errGcloudNotReady) → warn about
// live sessions (never refuse) → patch settings.json env. The OAuth
// credential and ~/.claude.json are never touched.
func switchToVertexLocked() (string, []string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", nil, err
	}
	if err := pendingSwitchRefusal(home); err != nil {
		return "", nil, err
	}
	if provider, project := claudeProvider(); provider == claudeProviderVertex {
		return vertexSwitchLabel(project), nil, nil
	}
	env, err := readVertexSnapshot()
	if err != nil {
		return "", nil, err
	}
	if err := vertexGcloudReady(context.Background()); err != nil {
		return "", nil, fmt.Errorf("%w on this host (%v) — run 'gcloud auth application-default login' there first",
			errGcloudNotReady, err)
	}
	warnings := vertexSessionWarnings()
	if err := patchClaudeSettingsEnv(env, nil); err != nil {
		return "", warnings, fmt.Errorf("write the Vertex settings into settings.json: %w", err)
	}
	return vertexSwitchLabel(env["ANTHROPIC_VERTEX_PROJECT_ID"]), warnings, nil
}

// leaveVertexLocked takes a host billed through Vertex in settings.json off
// it, already holding the account lock: the Vertex env keys are saved to
// provider-vertex.json, then removed from settings.json. It returns the
// function that puts them back, or nil (and does nothing) when settings.json
// does not turn Vertex on. Only string values are saved, and only the saved
// keys are removed, so the restore is exact.
func leaveVertexLocked() (func() error, error) {
	env := claudeSettingsEnv()
	if !claudeEnvTruthy(env["CLAUDE_CODE_USE_VERTEX"]) {
		return nil, nil
	}
	saved := make(map[string]string)
	for k, v := range env {
		if vertexProviderEnvKey(k) {
			saved[k] = v
		}
	}
	if err := writeVertexSnapshot(saved); err != nil {
		return nil, fmt.Errorf("save the Vertex settings to %s: %w", vertexSnapshotFile, err)
	}
	if err := patchClaudeSettingsEnv(nil, func(k string) bool { _, ok := saved[k]; return ok }); err != nil {
		return nil, fmt.Errorf("remove the Vertex settings from settings.json: %w", err)
	}
	return func() error { return patchClaudeSettingsEnv(saved, nil) }, nil
}

// vertexSessionWarnings is a switch to Vertex's advisory list: sessions
// already running keep billing the way they started. A collection failure
// yields none, as in switchSessionWarnings.
func vertexSessionWarnings() []string {
	sessions, err := collectSessionsForSwitch()
	if err != nil || len(sessions) == 0 {
		return nil
	}
	n, list := sessionPIDList(sessions)
	noun, verb := "session is", "It keeps"
	if n != 1 {
		noun, verb = "sessions are", "They keep"
	}
	return []string{fmt.Sprintf("%d Claude Code %s still running (pid %s). %s billing the subscription "+
		"account until restarted; only sessions started from now on use Vertex.", n, noun, list, verb)}
}

// vertexAccountEntry is GET /usage's knownAccounts entry for Vertex
// (Provider set), nil when the host neither bills through Vertex nor holds a
// usable saved Vertex env. provider and project are claudeProvider's answer;
// off Vertex the project comes from the snapshot.
func vertexAccountEntry(provider, project string) *KnownAccountUsage {
	if provider != claudeProviderVertex {
		env, err := readVertexSnapshot()
		if err != nil {
			return nil
		}
		project = strings.TrimSpace(env["ANTHROPIC_VERTEX_PROJECT_ID"])
	}
	return &KnownAccountUsage{Name: claudeProviderVertex, Provider: true, Project: project}
}
