package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
