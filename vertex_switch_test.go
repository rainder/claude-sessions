package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// isolatedClaudePath is TestMain's default for the settings.json and
// provider-vertex.json seams: the file under HOME, refused when HOME is still
// the developer's real home.
func isolatedClaudePath(realHome, base string) func() (string, error) {
	return func() (string, error) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		if realHome != "" && filepath.Clean(home) == filepath.Clean(realHome) {
			return "", errors.New("test did not isolate HOME")
		}
		return filepath.Join(home, ".claude", base), nil
	}
}

func TestIsolatedClaudePathRefusesRealHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if _, err := isolatedClaudePath(home, "settings.json")(); err == nil {
		t.Fatal("path under the real home was not refused")
	}
	got, err := isolatedClaudePath("/somewhere/else", "settings.json")()
	if err != nil || got != filepath.Join(home, ".claude", "settings.json") {
		t.Fatalf("got %q %v", got, err)
	}
}

// settingsHome is a temp HOME holding settings.json = content ("" = none).
// It returns the settings.json path.
func settingsHome(t *testing.T, content string) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, ".claude", "settings.json")
	if content != "" {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func readSettingsTop(t *testing.T, path string) map[string]json.RawMessage {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		t.Fatalf("settings.json no longer parses: %v\n%s", err, data)
	}
	return top
}

func readSettingsEnvRaw(t *testing.T, path string) map[string]json.RawMessage {
	t.Helper()
	var env map[string]json.RawMessage
	if err := json.Unmarshal(readSettingsTop(t, path)["env"], &env); err != nil {
		t.Fatal(err)
	}
	return env
}

func TestVertexProviderEnvKey(t *testing.T) {
	yes := []string{
		"CLAUDE_CODE_USE_VERTEX", "ANTHROPIC_VERTEX_PROJECT_ID", "CLOUD_ML_REGION",
		"CLAUDE_CODE_SKIP_VERTEX_AUTH", "ANTHROPIC_MODEL", "ANTHROPIC_SMALL_FAST_MODEL",
		"VERTEX_REGION_CLAUDE_3_5_HAIKU", "ANTHROPIC_DEFAULT_HAIKU_MODEL", "ANTHROPIC_DEFAULT_OPUS_MODEL",
	}
	no := []string{
		"CLAUDE_CODE_USE_BEDROCK", "ANTHROPIC_API_KEY", "PATH", "VERTEX_REGION", "ANTHROPIC_DEFAULT_",
		"ANTHROPIC_DEFAULT_HAIKU", "DISABLE_TELEMETRY", "anthropic_model",
	}
	for _, k := range yes {
		if !vertexProviderEnvKey(k) {
			t.Errorf("%s should move with Vertex", k)
		}
	}
	for _, k := range no {
		if vertexProviderEnvKey(k) {
			t.Errorf("%s should not move with Vertex", k)
		}
	}
}

func TestPatchClaudeSettingsEnvPreservesOtherKeys(t *testing.T) {
	// Odd spacing inside the non-env values must survive byte-for-byte.
	hooks := `{"PreToolUse": [ {"matcher":"Bash",   "hooks":[]} ],
      "x": 1.50}`
	perms := `[ "a",  "b" ]`
	path := settingsHome(t, `{
  "permissions": `+perms+`,
  "hooks": `+hooks+`,
  "env": {"CLAUDE_CODE_USE_VERTEX": "1", "KEEP": "k", "NUM": 3, "ANTHROPIC_MODEL": "claude-opus@1"},
  "model": "opus"
}`)
	err := patchClaudeSettingsEnv(map[string]string{"NEW": "n"}, vertexProviderEnvKey)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	for _, frag := range []string{`"hooks": ` + hooks, `"permissions": ` + perms, `"model": "opus"`} {
		if !strings.Contains(string(data), frag) {
			t.Errorf("settings.json lost %q byte-for-byte:\n%s", frag, data)
		}
	}
	env := readSettingsEnvRaw(t, path)
	if string(env["KEEP"]) != `"k"` || string(env["NUM"]) != `3` || string(env["NEW"]) != `"n"` {
		t.Errorf("env = %s", data)
	}
	if _, ok := env["CLAUDE_CODE_USE_VERTEX"]; ok {
		t.Errorf("CLAUDE_CODE_USE_VERTEX not removed: %s", data)
	}
	if _, ok := env["ANTHROPIC_MODEL"]; ok {
		t.Errorf("ANTHROPIC_MODEL not removed: %s", data)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o644 {
		t.Errorf("mode = %v, want 0644 kept", fi.Mode().Perm())
	}
}

func TestPatchClaudeSettingsEnvRefusesBadFiles(t *testing.T) {
	for _, content := range []string{
		`{`, `null`, `[1,2]`, `"str"`, `{"env": []}`, `{"env": null}`, `{"env": "x"}`, `{"env": {"a": }}`,
	} {
		t.Run(content, func(t *testing.T) {
			path := settingsHome(t, content)
			if err := patchClaudeSettingsEnv(map[string]string{"CLAUDE_CODE_USE_VERTEX": "1"}, vertexProviderEnvKey); err == nil {
				t.Fatal("bad settings.json was patched")
			}
			if data, _ := os.ReadFile(path); string(data) != content {
				t.Fatalf("settings.json changed to %q", data)
			}
		})
	}
}

func TestPatchClaudeSettingsEnvCreatesEnv(t *testing.T) {
	path := settingsHome(t, `{"model": "opus"}`)
	if err := patchClaudeSettingsEnv(map[string]string{"CLAUDE_CODE_USE_VERTEX": "1"}, nil); err != nil {
		t.Fatal(err)
	}
	env := readSettingsEnvRaw(t, path)
	if string(env["CLAUDE_CODE_USE_VERTEX"]) != `"1"` {
		t.Fatalf("env = %v", env)
	}
	if string(readSettingsTop(t, path)["model"]) != `"opus"` {
		t.Fatal("model lost")
	}
}

func TestPatchClaudeSettingsEnvRemoveOnlyLeavesFileWithoutEnv(t *testing.T) {
	content := `{"model":"opus"}`
	path := settingsHome(t, content)
	if err := patchClaudeSettingsEnv(nil, vertexProviderEnvKey); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(path); string(data) != content {
		t.Fatalf("a remove with no env rewrote the file: %q", data)
	}
}

func TestPatchClaudeSettingsEnvMissingFile(t *testing.T) {
	path := settingsHome(t, "")
	if err := patchClaudeSettingsEnv(nil, vertexProviderEnvKey); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a remove-only patch created settings.json")
	}
	if err := patchClaudeSettingsEnv(map[string]string{"CLAUDE_CODE_USE_VERTEX": "1"}, nil); err != nil {
		t.Fatal(err)
	}
	if string(readSettingsEnvRaw(t, path)["CLAUDE_CODE_USE_VERTEX"]) != `"1"` {
		t.Fatal("set on a missing file did not create it")
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("new file mode = %v, want 0600", fi.Mode().Perm())
	}
}

func TestPatchClaudeSettingsEnvWritesThroughSymlink(t *testing.T) {
	path := settingsHome(t, "")
	realDir := t.TempDir()
	target := filepath.Join(realDir, "settings.json")
	if err := os.WriteFile(target, []byte(`{"env":{"CLAUDE_CODE_USE_VERTEX":"1"}}`), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if err := patchClaudeSettingsEnv(nil, vertexProviderEnvKey); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(path)
	if err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("settings.json is no longer a symlink")
	}
	if env := readSettingsEnvRaw(t, target); len(env) != 0 {
		t.Fatalf("target env = %v, want empty", env)
	}
	if fi, _ := os.Stat(target); fi.Mode().Perm() != 0o640 {
		t.Errorf("target mode = %v, want 0640 kept", fi.Mode().Perm())
	}
}

func TestVertexSnapshotRoundTrip(t *testing.T) {
	settingsHome(t, "")
	if _, err := readVertexSnapshot(); !errors.Is(err, errNoVertexSnapshot) {
		t.Fatalf("missing snapshot err = %v", err)
	}
	if err := writeVertexSnapshot(map[string]string{"CLAUDE_CODE_USE_VERTEX": "1", "ANTHROPIC_VERTEX_PROJECT_ID": "p"}); err != nil {
		t.Fatal(err)
	}
	path, _ := vertexSnapshotPath()
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("snapshot mode = %v, want 0600", fi.Mode().Perm())
	}
	env, err := readVertexSnapshot()
	if err != nil || env["ANTHROPIC_VERTEX_PROJECT_ID"] != "p" {
		t.Fatalf("read = %v %v", env, err)
	}
}

func TestReadVertexSnapshotFiltersAndRequiresFlag(t *testing.T) {
	settingsHome(t, "")
	path, _ := vertexSnapshotPath()
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"env":{"CLAUDE_CODE_USE_VERTEX":"1","PATH":"/evil","CLOUD_ML_REGION":"global"}}`)
	env, err := readVertexSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := env["PATH"]; ok || env["CLOUD_ML_REGION"] != "global" {
		t.Fatalf("env = %v", env)
	}
	for _, bad := range []string{`{"env":{"CLOUD_ML_REGION":"global"}}`, `{"env":{"CLAUDE_CODE_USE_VERTEX":"0"}}`, `{`, `{}`} {
		write(bad)
		if _, err := readVertexSnapshot(); !errors.Is(err, errNoVertexSnapshot) {
			t.Errorf("%s: err = %v, want errNoVertexSnapshot", bad, err)
		}
	}
}

// vertexEnvJSON is the Vertex part of a settings.json env block in the
// tests below.
const vertexEnvJSON = `"CLAUDE_CODE_USE_VERTEX": "1", "ANTHROPIC_VERTEX_PROJECT_ID": "trecs-x",
    "CLOUD_ML_REGION": "global", "ANTHROPIC_MODEL": "claude-opus-4@20250514",
    "ANTHROPIC_DEFAULT_HAIKU_MODEL": "claude-haiku-4-5@20251001", "VERTEX_REGION_CLAUDE_HAIKU": "us-east5"`

// vertexFixture is an account fixture whose settings.json holds settings
// (written as-is, "" = none). The gcloud check fails the test unless a test
// stubs it.
func vertexFixture(t *testing.T, settings string) (*accountFixture, string) {
	t.Helper()
	f := newAccountFixture(t)
	path := filepath.Join(f.home, ".claude", "settings.json")
	if settings != "" {
		if err := os.WriteFile(path, []byte(settings), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	stubGcloudReady(t, func() error {
		t.Error("gcloud readiness check ran")
		return nil
	})
	return f, path
}

func stubGcloudReady(t *testing.T, fn func() error) {
	t.Helper()
	prev := vertexGcloudReady
	vertexGcloudReady = func(context.Context) error { return fn() }
	t.Cleanup(func() { vertexGcloudReady = prev })
}

func writeVertexSnapshotFixture(t *testing.T) {
	t.Helper()
	if err := writeVertexSnapshot(map[string]string{
		"CLAUDE_CODE_USE_VERTEX": "1", "ANTHROPIC_VERTEX_PROJECT_ID": "trecs-x", "ANTHROPIC_MODEL": "claude-opus-4@20250514",
	}); err != nil {
		t.Fatal(err)
	}
}

func TestSwitchToVertexRestoresSnapshot(t *testing.T) {
	f, path := vertexFixture(t, `{"model": "opus", "env": {"KEEP": "1"}}`)
	f.snapshot("work", "tok-work", "andy@work.example")
	f.setLive("tok-work")
	f.setIdentity("andy@work.example")
	writeVertexSnapshotFixture(t)
	gcloud := 0
	stubGcloudReady(t, func() error { gcloud++; return nil })
	identityBefore, _ := os.ReadFile(identityCachePath(f.home))

	label, warnings, err := switchAccount(claudeProviderVertex)
	if err != nil {
		t.Fatal(err)
	}
	if label != "trecs-x" || len(warnings) != 0 || gcloud != 1 {
		t.Fatalf("label %q warnings %v gcloud %d", label, warnings, gcloud)
	}
	env := readSettingsEnvRaw(t, path)
	if string(env["CLAUDE_CODE_USE_VERTEX"]) != `"1"` || string(env["ANTHROPIC_MODEL"]) != `"claude-opus-4@20250514"` || string(env["KEEP"]) != `"1"` {
		t.Fatalf("env = %v", env)
	}
	if p, proj := claudeProvider(); p != claudeProviderVertex || proj != "trecs-x" {
		t.Fatalf("claudeProvider = %q %q", p, proj)
	}
	if f.live() != credBlob("tok-work") {
		t.Fatal("a switch to Vertex touched the OAuth credential")
	}
	if after, _ := os.ReadFile(identityCachePath(f.home)); string(after) != string(identityBefore) {
		t.Fatal("a switch to Vertex touched ~/.claude.json")
	}
}

func TestSwitchToVertexRefusals(t *testing.T) {
	cases := []struct {
		name    string
		setup   func(t *testing.T, f *accountFixture)
		gcloud  func() error
		wantErr error
		wantSub string
	}{
		{
			name:    "no snapshot",
			wantErr: errNoVertexSnapshot,
		},
		{
			name:    "gcloud not ready",
			setup:   func(t *testing.T, f *accountFixture) { writeVertexSnapshotFixture(t) },
			gcloud:  func() error { return errors.New("exit status 1") },
			wantErr: errGcloudNotReady,
			wantSub: "gcloud auth application-default login",
		},
		{
			name: "pending marker",
			setup: func(t *testing.T, f *accountFixture) {
				writeVertexSnapshotFixture(t)
				writePendingSwitchMarker(f.home, "work")
			},
			wantSub: "did not finish",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, _ := vertexFixture(t, `{"env": {"KEEP": "1"}}`)
			f.setLive("tok-work")
			if c.setup != nil {
				c.setup(t, f)
			}
			if c.gcloud != nil {
				stubGcloudReady(t, c.gcloud)
			}
			before := treeState(t, f.home)
			_, _, err := switchAccount(claudeProviderVertex)
			if err == nil {
				t.Fatal("switch to Vertex succeeded")
			}
			if c.wantErr != nil && !errors.Is(err, c.wantErr) {
				t.Fatalf("err = %v, want %v", err, c.wantErr)
			}
			if c.wantSub != "" && !strings.Contains(err.Error(), c.wantSub) {
				t.Fatalf("err = %v, want it to mention %q", err, c.wantSub)
			}
			assertTreeUnchanged(t, f.home, before)
		})
	}
}

func TestSwitchToVertexAlreadyOnVertexIsNoOp(t *testing.T) {
	f, _ := vertexFixture(t, `{"env": {`+vertexEnvJSON+`}}`)
	f.setLive("tok-work")
	before := treeState(t, f.home)
	label, _, err := switchAccount(claudeProviderVertex)
	if err != nil || label != "trecs-x" {
		t.Fatalf("label %q err %v", label, err)
	}
	assertTreeUnchanged(t, f.home, before)
}

func TestSwitchToVertexWarnsAboutRunningSessions(t *testing.T) {
	f, _ := vertexFixture(t, `{}`)
	f.setLive("tok-work")
	writeVertexSnapshotFixture(t)
	stubGcloudReady(t, func() error { return nil })
	stubSwitchSessions(t, []Session{{PID: 12}, {PID: 11}}, nil)
	_, warnings, err := switchAccount(claudeProviderVertex)
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "pid 11, 12") || !strings.Contains(warnings[0], "Vertex") {
		t.Fatalf("warnings = %v", warnings)
	}
}

func TestSwitchAccountLeavesVertexForLiveAccount(t *testing.T) {
	f, path := vertexFixture(t, `{"model": "opus", "env": {"KEEP": "1", "ANTHROPIC_API_KEY": "x", `+vertexEnvJSON+`}}`)
	f.snapshot("work", "tok-work", "andy@work.example")
	f.setLive("tok-work-refreshed")
	f.setIdentity("andy@work.example")

	email, _, err := switchAccount("work")
	if err != nil {
		t.Fatal(err)
	}
	if email != "andy@work.example" {
		t.Fatalf("email = %q", email)
	}
	env := readSettingsEnvRaw(t, path)
	for k := range env {
		if vertexProviderEnvKey(k) {
			t.Errorf("%s still in settings.json", k)
		}
	}
	if string(env["KEEP"]) != `"1"` || string(env["ANTHROPIC_API_KEY"]) != `"x"` {
		t.Fatalf("non-Vertex keys lost: %v", env)
	}
	if p, _ := claudeProvider(); p != "" {
		t.Fatalf("provider = %q after leaving Vertex", p)
	}
	snap, err := readVertexSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"CLAUDE_CODE_USE_VERTEX": "1", "ANTHROPIC_VERTEX_PROJECT_ID": "trecs-x", "CLOUD_ML_REGION": "global",
		"ANTHROPIC_MODEL": "claude-opus-4@20250514", "ANTHROPIC_DEFAULT_HAIKU_MODEL": "claude-haiku-4-5@20251001",
		"VERTEX_REGION_CLAUDE_HAIKU": "us-east5",
	}
	if len(snap) != len(want) {
		t.Fatalf("snapshot = %v", snap)
	}
	for k, v := range want {
		if snap[k] != v {
			t.Errorf("snapshot[%s] = %q, want %q", k, snap[k], v)
		}
	}
	// The account was already live: the credential is untouched.
	if f.live() != credBlob("tok-work-refreshed") {
		t.Fatal("leaving Vertex for the live account rewrote the credential")
	}

	// And back: the snapshot it just wrote puts the host on Vertex again.
	stubGcloudReady(t, func() error { return nil })
	if _, _, err := switchAccount(claudeProviderVertex); err != nil {
		t.Fatal(err)
	}
	env = readSettingsEnvRaw(t, path)
	if string(env["ANTHROPIC_DEFAULT_HAIKU_MODEL"]) != `"claude-haiku-4-5@20251001"` || string(env["KEEP"]) != `"1"` {
		t.Fatalf("round trip env = %v", env)
	}
}

func TestSwitchAccountLeavesVertexForOtherAccount(t *testing.T) {
	f, path := vertexFixture(t, `{"env": {`+vertexEnvJSON+`}}`)
	f.snapshot("work", "tok-work", "andy@work.example")
	f.snapshot("home", "tok-home", "andy@home.example")
	f.setLive("tok-work")
	f.setIdentity("andy@work.example")

	email, _, err := switchAccount("home")
	if err != nil {
		t.Fatal(err)
	}
	if email != "andy@home.example" {
		t.Fatalf("email = %q", email)
	}
	if len(readSettingsEnvRaw(t, path)) != 0 {
		t.Fatal("Vertex keys left in settings.json")
	}
	if !strings.Contains(f.live(), "refresh-tok-home") {
		t.Fatalf("live credential = %q, want home's", f.live())
	}
}

// TestSwitchAccountLeavingVertexRollsBack: the account switch fails after the
// Vertex keys were removed, so they are put back and the host stays on Vertex.
func TestSwitchAccountLeavingVertexRollsBack(t *testing.T) {
	cases := []struct {
		name      string
		setup     func(f *accountFixture)
		wantArmed bool
	}{
		{"credential validation", func(f *accountFixture) {
			f.setSnapshotCred("home", credBlobAt("tok-home", time.Time{}, time.Now().Add(-time.Hour)))
		}, false},
		{"snapshot rotation", func(f *accountFixture) {
			stubOAuthRefresh(f.t, func(string, []string) (*oauthTokenResponse, error) {
				return nil, &oauthRefreshError{Status: 400, Code: "invalid_grant"}
			})
		}, false},
		{"credential write", func(f *accountFixture) {
			if runtime.GOOS != "darwin" {
				f.t.Skip("the live credential goes through the keychain seam on darwin only")
			}
			prev := keychainWrite
			keychainWrite = func([]byte) error { return errors.New("keychain write: exit status 1") }
			f.t.Cleanup(func() { keychainWrite = prev })
		}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			settings := `{"model": "opus", "env": {"KEEP": "1", ` + vertexEnvJSON + `}}`
			f, path := vertexFixture(t, settings)
			f.snapshot("work", "tok-work", "andy@work.example")
			f.snapshot("home", "tok-home", "andy@home.example")
			f.setLive("tok-work")
			f.setIdentity("andy@work.example")
			c.setup(f)
			// The subscription side's keys are set by the leave and must be
			// taken out again by the rollback.
			if err := writeSubscriptionSnapshot(map[string]string{"ANTHROPIC_MODEL": "sub-model", "ANTHROPIC_DEFAULT_OPUS_MODEL": "sub-opus"}); err != nil {
				t.Fatal(err)
			}
			envBefore := readSettingsEnvRaw(t, path)

			_, _, err := switchAccount("home")
			if err == nil {
				t.Fatal("switch succeeded")
			}
			if !strings.Contains(err.Error(), "stays on Vertex") {
				t.Fatalf("err = %v, want it to say the host stays on Vertex", err)
			}
			envAfter := readSettingsEnvRaw(t, path)
			if len(envAfter) != len(envBefore) {
				t.Fatalf("env after rollback = %v, want %v", envAfter, envBefore)
			}
			for k, v := range envBefore {
				if string(envAfter[k]) != string(v) {
					t.Errorf("env[%s] = %s, want %s", k, envAfter[k], v)
				}
			}
			if string(readSettingsTop(t, path)["model"]) != `"opus"` {
				t.Fatal("model lost")
			}
			if p, _ := claudeProvider(); p != claudeProviderVertex {
				t.Fatalf("provider = %q after rollback", p)
			}
			armed := readPendingSwitchMarker(f.home) != ""
			if armed != c.wantArmed {
				t.Fatalf("pending marker armed = %v, want %v", armed, c.wantArmed)
			}
			if mentions := strings.Contains(err.Error(), "pending-switch marker is armed"); mentions != c.wantArmed {
				t.Fatalf("err = %v, marker mention = %v, want %v", err, mentions, c.wantArmed)
			}
		})
	}
}

// TestSwitchAccountLeavingVertexValidatesFirst: a switch refused by a check
// that comes before any write leaves settings.json and the snapshot alone.
func TestSwitchAccountLeavingVertexValidatesFirst(t *testing.T) {
	for _, target := range []string{"nope", "home"} {
		t.Run(target, func(t *testing.T) {
			f, _ := vertexFixture(t, `{"env": {`+vertexEnvJSON+`}}`)
			f.snapshot("work", "tok-work", "andy@work.example")
			f.snapshot("home", "tok-home", "andy@home.example")
			f.setLive("tok-work")
			f.setIdentity("andy@work.example")
			writePendingSwitchMarker(f.home, "work")
			before := treeState(t, f.home)
			if _, _, err := switchAccount(target); err == nil {
				t.Fatal("switch succeeded")
			}
			assertTreeUnchanged(t, f.home, before)
		})
	}
}

func TestSaveAccountSnapshotRefusesVertex(t *testing.T) {
	f := newAccountFixture(t)
	f.setLive("tok-work")
	f.setIdentity("andy@work.example")
	before := treeState(t, f.home)
	err := saveAccountSnapshot(claudeProviderVertex, true)
	if err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Fatalf("err = %v, want a reserved-name refusal", err)
	}
	assertTreeUnchanged(t, f.home, before)
}

func TestAccountRowsFromVertexEntry(t *testing.T) {
	base := func() accountSnapshot {
		return accountSnapshot{
			Usage: &AccountUsage{Account: "andy@work.example"},
			Known: []KnownAccountUsage{
				{Name: "vertex", Provider: true, Project: "saved-p"},
				{Name: "home", Account: "andy@home.example"},
			},
			ActiveName: "work",
		}
	}
	vertexRow := accountRow{Host: "box", Name: "vertex", Tool: accountToolClaude, Provider: true}

	t.Run("off Vertex: row last, account stays active", func(t *testing.T) {
		got := accountRowsFrom("box", base())
		want := vertexRow
		want.Project = "saved-p"
		if len(got) != 3 || got[0].Name != "home" || !got[1].Active || got[2] != want {
			t.Fatalf("rows = %+v", got)
		}
	})
	t.Run("on Vertex: marker only on vertex, live project", func(t *testing.T) {
		snap := base()
		snap.ClaudeProvider, snap.ClaudeProviderProject = "vertex", "live-p"
		got := accountRowsFrom("box", snap)
		want := vertexRow
		want.Active, want.Project = true, "live-p"
		if len(got) != 3 || got[0].Active || got[1].Active || got[2] != want {
			t.Fatalf("rows = %+v", got)
		}
	})
	t.Run("old server: provider but no entry, no row", func(t *testing.T) {
		snap := base()
		snap.Known = snap.Known[1:]
		snap.ClaudeProvider = "vertex"
		got := accountRowsFrom("box", snap)
		if len(got) != 2 || !got[1].Active {
			t.Fatalf("rows = %+v", got)
		}
	})
	t.Run("a snapshot named vertex is dropped", func(t *testing.T) {
		snap := base()
		snap.Known = []KnownAccountUsage{{Name: "vertex", Account: "x@y.example"}}
		if got := accountRowsFrom("box", snap); len(got) != 1 || got[0].Name != "work" {
			t.Fatalf("rows = %+v", got)
		}
	})
	t.Run("grok rows never get one", func(t *testing.T) {
		snap := base()
		snap.ClaudeProvider = "vertex"
		snap.GrokKnown = []KnownAccountUsage{{Name: "g1", Account: "g@x.example"}}
		for _, r := range grokAccountRowsFrom("box", snap) {
			if r.Provider || r.Name == "vertex" {
				t.Fatalf("grok row %+v", r)
			}
		}
	})
}

func TestAccountPickerRowVertexLabel(t *testing.T) {
	row := accountPickerRow(accountRow{Name: "vertex", Provider: true, Project: "trecs-x", Active: true, Tool: accountToolClaude}, 10)
	if row != "claude ● vertex trecs-x" {
		t.Fatalf("row = %q", row)
	}
	if row := accountPickerRow(accountRow{Name: "vertex", Provider: true, Tool: accountToolClaude}, 10); row != "claude   vertex" {
		t.Fatalf("no-project row = %q", row)
	}
	out := renderAccountPicker("", []accountRow{
		{Name: "work", Email: "andy@work.example", Tool: accountToolClaude},
		{Name: "vertex", Provider: true, Project: "trecs-x", Active: true, Tool: accountToolClaude},
	}, 1, 0, 0)
	if !strings.Contains(out, "vertex trecs-x") || !strings.Contains(out, "work  ") {
		t.Fatalf("picker = %q", out)
	}
}

func TestUsageReportsVertexEntry(t *testing.T) {
	// Off Vertex with a saved snapshot: the entry carries the saved project.
	settingsHome(t, `{"env": {"KEEP": "1"}}`)
	writeVertexSnapshotFixture(t)
	req := httptest.NewRequest(http.MethodGet, "/usage", nil)
	req.Header.Set("Authorization", "Bearer secret")
	rec := httptest.NewRecorder()
	newUsageServer().usage(rec, req)
	if !strings.Contains(rec.Body.String(), `{"name":"vertex","account":"","info":null,"expired":false,"provider":true,"project":"trecs-x"}`) {
		t.Fatalf("body = %s", rec.Body.String())
	}

	// On Vertex with no snapshot yet: the entry still rides, live project.
	settingsHome(t, `{"env": {"CLAUDE_CODE_USE_VERTEX": "1", "ANTHROPIC_VERTEX_PROJECT_ID": "live-p"}}`)
	resp := getUsage(t, newUsageServer())
	var entry *KnownAccountUsage
	for i, k := range resp.KnownAccounts {
		if k.Provider {
			entry = &resp.KnownAccounts[i]
		}
	}
	if entry == nil || entry.Name != "vertex" || entry.Project != "live-p" {
		t.Fatalf("known = %+v", resp.KnownAccounts)
	}

	// Neither: no entry.
	settingsHome(t, "")
	for _, k := range getUsage(t, newUsageServer()).KnownAccounts {
		if k.Provider || k.Name == "vertex" {
			t.Fatalf("unexpected entry %+v", k)
		}
	}
}

func TestLocalPickerRowsVertex(t *testing.T) {
	f, _ := vertexFixture(t, `{"env": {`+vertexEnvJSON+`}}`)
	f.snapshot("work", "tok-work", "andy@work.example")
	f.setIdentity("andy@work.example")
	known := []KnownAccountUsage{{Name: "home", Account: "andy@home.example"}}
	known = known[:1:1]
	snap := accountSnapshot{Usage: &AccountUsage{Account: "andy@work.example"}, Known: known, ActiveName: "work"}
	rows := hostAccountRows(localAccountHost, "", func(string) accountSnapshot { return snap })
	var claude []accountRow
	for _, r := range rows {
		if r.Tool == accountToolClaude {
			claude = append(claude, r)
		}
	}
	if len(claude) != 3 || claude[0].Active || claude[1].Active || !claude[2].Provider || !claude[2].Active || claude[2].Project != "trecs-x" {
		t.Fatalf("rows = %+v", claude)
	}
	if len(known) != 1 {
		t.Fatal("the pollers' Known slice was modified")
	}
	if got := localLiveAccountName(accountToolClaude); got != "vertex" {
		t.Fatalf("live account on Vertex = %q", got)
	}
	req := accountSwitchEventRequest("box", claude[1], claude, "")
	if req.From != "vertex" || req.To != "work" {
		t.Fatalf("event = %+v", req)
	}
	listing := localAccountListing()
	last := listing.Rows[len(listing.Rows)-1]
	if !last.Provider || !last.Active || listing.Rows[0].Active {
		t.Fatalf("listing = %+v", listing.Rows)
	}
}

func TestAccountSwitchToastVertexWarning(t *testing.T) {
	got := accountSwitchToast("local", "vertex", "trecs-x", []string{"w"})
	if got != "local: switched to vertex (trecs-x) — warning: running Claude sessions may keep their old billing until restarted" {
		t.Fatalf("toast = %q", got)
	}
	// A remote's answer is display-scrubbed.
	if got := accountSwitchToast("box", "vertex", "p\x1b[2J\nx", nil); strings.ContainsAny(got, "\x1b\n") {
		t.Fatalf("toast not scrubbed: %q", got)
	}
}

// TestClaudeProviderIgnoresInheritedEnv: a TUI or CLI started inside a
// Vertex session inherits CLAUDE_CODE_USE_VERTEX; once settings.json no
// longer has it the host is on the subscription, and switch vertex patches.
func TestClaudeProviderIgnoresInheritedEnv(t *testing.T) {
	f, path := vertexFixture(t, `{"env": {"KEEP": "1"}}`)
	f.setLive("tok-work")
	t.Setenv("CLAUDE_CODE_USE_VERTEX", "1")
	t.Setenv("ANTHROPIC_VERTEX_PROJECT_ID", "env-p")
	if p, proj := claudeProvider(); p != "" || proj != "" {
		t.Fatalf("claudeProvider = %q %q, want the subscription", p, proj)
	}
	writeVertexSnapshotFixture(t)
	stubGcloudReady(t, func() error { return nil })
	if _, _, err := switchAccount(claudeProviderVertex); err != nil {
		t.Fatal(err)
	}
	if string(readSettingsEnvRaw(t, path)["CLAUDE_CODE_USE_VERTEX"]) != `"1"` {
		t.Fatal("switch vertex no-opped on an inherited env")
	}
}

func TestSwitchToVertexSkipsGcloudWithSkipAuth(t *testing.T) {
	f, path := vertexFixture(t, `{}`) // the fixture's gcloud stub fails the test if it runs
	f.setLive("tok-work")
	if err := writeVertexSnapshot(map[string]string{"CLAUDE_CODE_USE_VERTEX": "1", "CLAUDE_CODE_SKIP_VERTEX_AUTH": "true"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := switchAccount(claudeProviderVertex); err != nil {
		t.Fatal(err)
	}
	if string(readSettingsEnvRaw(t, path)["CLAUDE_CODE_SKIP_VERTEX_AUTH"]) != `"true"` {
		t.Fatal("snapshot not applied")
	}
}

// TestSubscriptionKeysSurviveRoundTrip: a subscription-form model key moves
// to provider-subscription.json while on Vertex and comes back after.
func TestSubscriptionKeysSurviveRoundTrip(t *testing.T) {
	f, path := vertexFixture(t, `{"env": {"KEEP": "1", "ANTHROPIC_DEFAULT_OPUS_MODEL": "claude-opus-4-5"}}`)
	f.snapshot("work", "tok-work", "andy@work.example")
	f.setLive("tok-work")
	f.setIdentity("andy@work.example")
	if err := writeVertexSnapshot(map[string]string{"CLAUDE_CODE_USE_VERTEX": "1", "ANTHROPIC_DEFAULT_OPUS_MODEL": "claude-opus-4-5@20251101"}); err != nil {
		t.Fatal(err)
	}
	stubGcloudReady(t, func() error { return nil })

	if _, _, err := switchAccount(claudeProviderVertex); err != nil {
		t.Fatal(err)
	}
	env := readSettingsEnvRaw(t, path)
	if string(env["ANTHROPIC_DEFAULT_OPUS_MODEL"]) != `"claude-opus-4-5@20251101"` || string(env["KEEP"]) != `"1"` {
		t.Fatalf("on Vertex env = %v", env)
	}
	if sub := readSubscriptionSnapshot(); sub["ANTHROPIC_DEFAULT_OPUS_MODEL"] != "claude-opus-4-5" || len(sub) != 1 {
		t.Fatalf("subscription snapshot = %v", sub)
	}

	if _, _, err := switchAccount("work"); err != nil {
		t.Fatal(err)
	}
	env = readSettingsEnvRaw(t, path)
	if string(env["ANTHROPIC_DEFAULT_OPUS_MODEL"]) != `"claude-opus-4-5"` || string(env["KEEP"]) != `"1"` || len(env) != 2 {
		t.Fatalf("back on the subscription env = %v", env)
	}
	if snap, _ := readVertexSnapshot(); snap["ANTHROPIC_DEFAULT_OPUS_MODEL"] != "claude-opus-4-5@20251101" {
		t.Fatalf("vertex snapshot = %v", snap)
	}
}

func TestReadSubscriptionSnapshotNeverTurnsVertexOn(t *testing.T) {
	settingsHome(t, "")
	if got := readSubscriptionSnapshot(); len(got) != 0 {
		t.Fatalf("missing = %v", got)
	}
	if err := writeSubscriptionSnapshot(map[string]string{"CLAUDE_CODE_USE_VERTEX": "1", "ANTHROPIC_MODEL": "m", "PATH": "/x"}); err != nil {
		t.Fatal(err)
	}
	got := readSubscriptionSnapshot()
	if len(got) != 1 || got["ANTHROPIC_MODEL"] != "m" {
		t.Fatalf("got %v", got)
	}
}

func TestSwitchAccountUnlessVertex(t *testing.T) {
	f, _ := vertexFixture(t, `{"env": {`+vertexEnvJSON+`}}`)
	f.snapshot("work", "tok-work", "andy@work.example")
	f.snapshot("home", "tok-home", "andy@home.example")
	f.setLive("tok-work")
	f.setIdentity("andy@work.example")
	before := treeState(t, f.home)
	if _, _, err := switchAccountUnlessVertex("home"); !errors.Is(err, errOnVertex) {
		t.Fatalf("err = %v, want errOnVertex", err)
	}
	assertTreeUnchanged(t, f.home, before)

	settings := filepath.Join(f.home, ".claude", "settings.json")
	if err := os.WriteFile(settings, []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if email, _, err := switchAccountUnlessVertex("home"); err != nil || email != "andy@home.example" {
		t.Fatalf("off Vertex: %q %v", email, err)
	}
}

// TestFleetChipLeavesVertexAndSaysSo: tapping the live account on a Vertex
// host leaves Vertex, and the log and FLEET line name vertex as the old one.
func TestFleetChipLeavesVertexAndSaysSo(t *testing.T) {
	s, switches, events, _ := fleetAccountServer(t, []Session{{PID: 1, Name: "FLEET", Tmux: "FLEET-row:0.0"}})
	s.auto.provider = func() string { return claudeProviderVertex }
	w, out := postFleetSwitch(s, `{"provider":"claude","name":"home"}`, nil)
	if w.Code != http.StatusOK || !out.OK || out.Noop || out.Previous != "vertex" {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	if len(*switches) != 1 || (*switches)[0] != (fleetSwitchCall{"claude", "home"}) {
		t.Fatalf("switches %v", *switches)
	}
	if len(*events) != 1 || !strings.Contains((*events)[0].text, "switched from vertex to home") {
		t.Fatalf("events %v", *events)
	}
	lines := readFleetLogLines(t, s)
	if len(lines) != 1 || lines[0].Text != "claude account vertex -> home" {
		t.Fatalf("log %+v", lines)
	}
}

// TestAutoSwitchNeverLeavesVertex: a host that went onto Vertex after the
// tick's check is a quiet skip, whether fleetDoSwitch or the account lock
// sees it.
func TestAutoSwitchNeverLeavesVertex(t *testing.T) {
	t.Run("seen before the switch", func(t *testing.T) {
		h := autoSwitchTestServer(t)
		calls := 0
		h.s.auto.provider = func() string {
			calls++
			if calls == 1 {
				return ""
			}
			return claudeProviderVertex
		}
		*h.usage = []claudeUsageNumbers{acct("home", true, 96), acct("work", false, 10)}
		h.s.autoSwitchTick()
		if len(*h.switches) != 0 || len(*h.events) != 0 {
			t.Fatalf("switches %v events %v", *h.switches, *h.events)
		}
		if st := h.state(t); st.Last != nil {
			t.Fatalf("recorded %+v", st.Last)
		}
		if l := h.autoLog(t); !strings.Contains(l, "code=on_vertex") {
			t.Fatalf("auto log %q", l)
		}
	})
	t.Run("seen under the account lock", func(t *testing.T) {
		h := autoSwitchTestServer(t)
		h.s.switchAcct = func(string, string) (string, []string, error) { return "", nil, errOnVertex }
		*h.usage = []claudeUsageNumbers{acct("home", true, 96), acct("work", false, 10)}
		h.s.autoSwitchTick()
		if len(*h.events) != 0 {
			t.Fatalf("events %v", *h.events)
		}
		if st := h.state(t); st.Last != nil {
			t.Fatalf("recorded %+v", st.Last)
		}
		if l := h.autoLog(t); !strings.Contains(l, "code=on_vertex") {
			t.Fatalf("auto log %q", l)
		}
	})
}

func TestFleetAccountNamesDropVertex(t *testing.T) {
	s, _, _, _ := fleetAccountServer(t, nil)
	s.fleet.accountNames = func(string) ([]string, error) { return []string{"vertex", "work"}, nil }
	if got, _ := s.fleetAccountNames(accountToolClaude); len(got) != 1 || got[0] != "work" {
		t.Fatalf("claude names = %v", got)
	}
	if got, _ := s.fleetAccountNames(accountToolGrok); len(got) != 2 {
		t.Fatalf("grok names = %v", got)
	}
}
