package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// providerHome is a temp HOME whose settings.json env is env ("" = no file).
func providerHome(t *testing.T, env string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	if env == "" {
		return
	}
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".claude", "settings.json"), []byte(`{"env":`+env+`}`), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestClaudeProvider(t *testing.T) {
	cases := []struct {
		name, settings         string
		procEnv                map[string]string
		wantProvider, wantProj string
	}{
		{"no settings", "", nil, "", ""},
		{"settings vertex", `{"CLAUDE_CODE_USE_VERTEX":"1","ANTHROPIC_VERTEX_PROJECT_ID":"trecs-x"}`, nil, "vertex", "trecs-x"},
		{"settings TRUE", `{"CLAUDE_CODE_USE_VERTEX":" TRUE "}`, nil, "vertex", ""},
		{"settings false", `{"CLAUDE_CODE_USE_VERTEX":"false","ANTHROPIC_VERTEX_PROJECT_ID":"p"}`, nil, "", ""},
		{"settings 0", `{"CLAUDE_CODE_USE_VERTEX":"0"}`, nil, "", ""},
		{"settings empty", `{"CLAUDE_CODE_USE_VERTEX":""}`, nil, "", ""},
		{"settings non-string", `{"CLAUDE_CODE_USE_VERTEX":1}`, nil, "", ""},
		// The process env never counts: a Claude child process inherits
		// settings.json's env, which may no longer be on disk.
		{"process env vertex ignored", "", map[string]string{"CLAUDE_CODE_USE_VERTEX": "true", "ANTHROPIC_VERTEX_PROJECT_ID": "env-p"}, "", ""},
		{"process env flag ignored beside a settings project", `{"ANTHROPIC_VERTEX_PROJECT_ID":"set-p"}`, map[string]string{"CLAUDE_CODE_USE_VERTEX": "1", "ANTHROPIC_VERTEX_PROJECT_ID": "env-p"}, "", ""},
		{"process env project ignored", `{"CLAUDE_CODE_USE_VERTEX":"1"}`, map[string]string{"ANTHROPIC_VERTEX_PROJECT_ID": "env-p"}, "vertex", ""},
		{"process env false", "", map[string]string{"CLAUDE_CODE_USE_VERTEX": "no"}, "", ""},
		{"settings bedrock", `{"CLAUDE_CODE_USE_BEDROCK":"1","ANTHROPIC_VERTEX_PROJECT_ID":"p"}`, nil, "bedrock", ""},
		{"process env bedrock ignored", "", map[string]string{"CLAUDE_CODE_USE_BEDROCK": "True"}, "", ""},
		{"vertex before bedrock", `{"CLAUDE_CODE_USE_BEDROCK":"1","CLAUDE_CODE_USE_VERTEX":"1"}`, nil, "vertex", ""},
		{"torn settings", `{`, nil, "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			providerHome(t, c.settings)
			for _, k := range []string{"CLAUDE_CODE_USE_VERTEX", "CLAUDE_CODE_USE_BEDROCK", "ANTHROPIC_VERTEX_PROJECT_ID"} {
				t.Setenv(k, c.procEnv[k])
			}
			p, proj := claudeProvider()
			if p != c.wantProvider || proj != c.wantProj {
				t.Fatalf("claudeProvider() = %q %q, want %q %q", p, proj, c.wantProvider, c.wantProj)
			}
		})
	}
}

func TestUsageReportsClaudeProvider(t *testing.T) {
	providerHome(t, `{"CLAUDE_CODE_USE_VERTEX":"1","ANTHROPIC_VERTEX_PROJECT_ID":"trecs-x"}`)
	resp := getUsage(t, newUsageServer())
	if resp.ClaudeProvider != "vertex" || resp.ClaudeProviderProject != "trecs-x" {
		t.Fatalf("provider = %q %q", resp.ClaudeProvider, resp.ClaudeProviderProject)
	}
	// The subscription host sends no keys at all.
	providerHome(t, "")
	req := httptest.NewRequest(http.MethodGet, "/usage", nil)
	req.Header.Set("Authorization", "Bearer secret")
	rec := httptest.NewRecorder()
	newUsageServer().usage(rec, req)
	if strings.Contains(rec.Body.String(), "claude_provider") {
		t.Fatalf("subscription body = %s", rec.Body.String())
	}
}

func TestFetchRemoteUsageDecodesClaudeProvider(t *testing.T) {
	u := sampleUsageResponse()
	u.ClaudeProvider, u.ClaudeProviderProject = "vertex", "trecs-x"
	cfg, _ := usageEndpointFixture(t, "alias", u)
	got, err := FetchRemoteUsage(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := applyRemoteUsage(RemoteResult{Name: "alias"}, got)
	if r.ClaudeProvider != "vertex" || r.ClaudeProviderProject != "trecs-x" {
		t.Fatalf("applied = %q %q", r.ClaudeProvider, r.ClaudeProviderProject)
	}
	// An older server sends neither key: the subscription.
	var old usageResponse
	if err := json.Unmarshal([]byte(`{"usage":{"account":"a@x.com","info":null},"activeSnapshotName":"work"}`), &old); err != nil {
		t.Fatal(err)
	}
	if r := applyRemoteUsage(RemoteResult{Name: "alias"}, old); r.ClaudeProvider != "" || r.ClaudeProviderProject != "" {
		t.Fatalf("old server = %q %q", r.ClaudeProvider, r.ClaudeProviderProject)
	}
}

func TestHostHeadingClaudeProvider(t *testing.T) {
	heading := func(sec section, cols int) string {
		var b strings.Builder
		renderHostHeading(&b, sec, 12, cols)
		return b.String()
	}
	base := section{name: "workstation", account: "andy@trecs.aero"}
	if got := heading(base, 0); !strings.HasSuffix(got, "  "+dim("andy@trecs.aero")+"\n") {
		t.Errorf("subscription = %q", got)
	}
	vx := base
	vx.provider, vx.providerProject = "vertex", "trecs-aero-playground"
	got := heading(vx, 0)
	if !strings.HasSuffix(got, "  "+dim("vertex trecs-aero-playground")+"\n") || strings.Contains(got, "andy@") {
		t.Errorf("vertex = %q", got)
	}
	// The project drops when the line would not fit; "vertex" stays.
	width := visualLen(strings.TrimSuffix(got, "\n"))
	if got := heading(vx, width); !strings.Contains(got, "trecs-aero-playground") {
		t.Errorf("vertex at its own width lost the project: %q", got)
	}
	if got := heading(vx, width-1); strings.Contains(got, "trecs") || !strings.HasSuffix(got, "  "+dim("vertex")+"\n") {
		t.Errorf("vertex one column short = %q", got)
	}
	br := base
	br.provider = "bedrock"
	if got := heading(br, 0); !strings.HasSuffix(got, "  "+dim("bedrock")+"\n") || strings.Contains(got, "andy@") {
		t.Errorf("bedrock = %q", got)
	}
	// A provider with no account email still labels the host.
	none := section{name: "box", provider: "vertex"}
	if got := heading(none, 0); !strings.HasSuffix(got, "  "+dim("vertex")+"\n") {
		t.Errorf("vertex without email = %q", got)
	}
}

// The frame's local and remote headings take the provider from LocalUsage and
// the remote's /usage answer.
func TestBuildTableFrameClaudeProviderHeadings(t *testing.T) {
	remotes := []RemoteResult{{Name: "ws", Usage: &AccountUsage{Account: "andy@trecs.aero"}, ClaudeProvider: "vertex", ClaudeProviderProject: "p1"}}
	frame := BuildTableFrame("1", LocalHost{Name: "mac"}, remotes, "", &LocalUsage{
		Claude: &AccountUsage{Account: "me@example.com"}, ClaudeProvider: "bedrock",
	}, 0, 0, "", groupView{})
	text := stripANSI(strings.Join(frame.lines, "\n"))
	if !strings.Contains(text, "bedrock") || strings.Contains(text, "me@example.com") {
		t.Errorf("local heading:\n%s", text)
	}
	if !strings.Contains(text, "vertex p1") || strings.Contains(text, "andy@trecs.aero") {
		t.Errorf("remote heading:\n%s", text)
	}
}
