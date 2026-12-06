package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// Which API this host's Claude Code bills through. A host whose
// ~/.claude/settings.json env (or the process env) sets
// CLAUDE_CODE_USE_VERTEX or CLAUDE_CODE_USE_BEDROCK does not spend the live
// subscription account, so the TUI labels it with the provider instead of
// that account's email, and the auto-switch loop leaves it alone. A free
// disk read, never cached; read where identity is collected, never on the
// render path.

const (
	claudeProviderVertex  = "vertex"
	claudeProviderBedrock = "bedrock"
)

// claudeSettingsEnv is the string values of ~/.claude/settings.json's env
// block, nil on any failure.
func claudeSettingsEnv() map[string]string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	data, err := os.ReadFile(filepath.Join(home, ".claude", "settings.json"))
	if err != nil {
		return nil
	}
	var st struct {
		Env map[string]json.RawMessage `json:"env"`
	}
	if json.Unmarshal(data, &st) != nil {
		return nil
	}
	out := make(map[string]string, len(st.Env))
	for k, raw := range st.Env {
		var v string
		if json.Unmarshal(raw, &v) == nil {
			out[k] = v
		}
	}
	return out
}

// claudeEnvTruthy is claude's reading of a CLAUDE_CODE_USE_* flag: "1" or
// "true", any case.
func claudeEnvTruthy(v string) bool {
	v = strings.ToLower(strings.TrimSpace(v))
	return v == "1" || v == "true"
}

// claudeProvider is "vertex" or "bedrock" when this host's Claude Code bills
// through that API (settings.json env or the process env), "" for the
// subscription account. project is ANTHROPIC_VERTEX_PROJECT_ID for vertex
// (settings.json first, as claude reads it), else "".
func claudeProvider() (provider, project string) {
	env := claudeSettingsEnv()
	flag := func(key string) bool { return claudeEnvTruthy(env[key]) || claudeEnvTruthy(os.Getenv(key)) }
	switch {
	case flag("CLAUDE_CODE_USE_VERTEX"):
		project = strings.TrimSpace(env["ANTHROPIC_VERTEX_PROJECT_ID"])
		if project == "" {
			project = strings.TrimSpace(os.Getenv("ANTHROPIC_VERTEX_PROJECT_ID"))
		}
		return claudeProviderVertex, project
	case flag("CLAUDE_CODE_USE_BEDROCK"):
		return claudeProviderBedrock, ""
	}
	return "", ""
}

// claudeProviderInfo is claudeProvider's answer, as the TUI's local poller
// holds it.
type claudeProviderInfo struct {
	Provider, Project string
}

// NewClaudeProviderHub polls claudeProvider for the TUI's own host on the
// usage pollers' interval, off the render path.
func NewClaudeProviderHub() *usagePoller[claudeProviderInfo] {
	return newUsagePoller[claudeProviderInfo](nil, func() (*claudeProviderInfo, error) {
		p, proj := claudeProvider()
		return &claudeProviderInfo{Provider: p, Project: proj}, nil
	}, func(*claudeProviderInfo) {})
}

// claudeProviderLabel is a host heading's label for a provider-billed host:
// "vertex" or "vertex <project>" ("" for the subscription).
func claudeProviderLabel(provider, project string) string {
	if provider == "" {
		return ""
	}
	label := fleetDisplayText(provider)
	if project != "" {
		label += " " + fleetDisplayText(project)
	}
	return strings.ReplaceAll(label, "\n", " ")
}
