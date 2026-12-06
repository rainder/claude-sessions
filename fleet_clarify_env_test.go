package main

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestClarifyProviderEnv(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(path, []byte(`{
  "env": {
    "CLAUDE_CODE_USE_VERTEX": "1",
    "ANTHROPIC_VERTEX_PROJECT_ID": "proj",
    "CLOUD_ML_REGION": "global",
    "ANTHROPIC_DEFAULT_OPUS_MODEL": "claude-opus-5-5",
    "VERTEX_REGION_CLAUDE_OPUS": "us-east5",
    "DISABLE_TELEMETRY": "1",
    "PATH": "/evil",
    "ANTHROPIC_NUMBER": 3
  },
  "hooks": {"PreToolUse": []}
}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got := clarifyProviderEnv(path)
	want := []string{
		"ANTHROPIC_DEFAULT_OPUS_MODEL=claude-opus-5-5",
		"ANTHROPIC_VERTEX_PROJECT_ID=proj",
		"CLAUDE_CODE_USE_VERTEX=1",
		"CLOUD_ML_REGION=global",
		"VERTEX_REGION_CLAUDE_OPUS=us-east5",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("env = %q, want %q", got, want)
	}
	for _, bad := range []string{"", filepath.Join(dir, "missing.json")} {
		if got := clarifyProviderEnv(bad); got != nil {
			t.Fatalf("path %q: env = %q, want none", bad, got)
		}
	}
	torn := filepath.Join(dir, "torn.json")
	if err := os.WriteFile(torn, []byte(`{"env": {"CLAUDE_CODE_USE_VERTEX"`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := clarifyProviderEnv(torn); got != nil {
		t.Fatalf("torn file: env = %q, want none", got)
	}
}

func TestRunClarifyForkGetsProviderEnv(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(path, []byte(`{"env": {"CLAUDE_CODE_USE_VERTEX": "1", "SOMETHING_ELSE": "x"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	old := clarifyUserSettingsPath
	clarifyUserSettingsPath = func() string { return path }
	t.Cleanup(func() { clarifyUserSettingsPath = old })

	bin := writeClarifyScript(t, `printf '{"type":"result","result":"%s|%s"}' "$CLAUDE_CODE_USE_VERTEX" "$SOMETHING_ELSE"`)
	r, err := runClarifyFork(context.Background(), bin, dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(r.Text) != "1|" {
		t.Fatalf("fork saw %q, want vertex on and nothing else", r.Text)
	}
}
