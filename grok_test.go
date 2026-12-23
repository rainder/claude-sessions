package main

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// grokFixture writes an active_sessions.json holding body under home and
// returns home. body is the raw file text so a test can describe a corrupt or
// half-written file as easily as a well-formed one.
func grokFixture(t *testing.T, home, body string) {
	t.Helper()
	dir := filepath.Join(home, grokDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	if err := os.WriteFile(filepath.Join(dir, grokActiveSessionsFile), []byte(body), 0o644); err != nil {
		t.Fatalf("write active_sessions.json: %v", err)
	}
}

// grokSummaryFixture writes a summary.json at the path grok itself uses:
// ~/.grok/sessions/<percent-encoded-cwd>/<session-id>/summary.json.
func grokSummaryFixture(t *testing.T, home, cwd, sessionID, body string) {
	t.Helper()
	dir := filepath.Join(home, grokDir, "sessions", url.PathEscape(cwd), sessionID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "summary.json"), []byte(body), 0o644); err != nil {
		t.Fatalf("write summary.json: %v", err)
	}
}

// grokHunkRecordsFixture writes hunk_records.jsonl beside that session's summary.
func grokHunkRecordsFixture(t *testing.T, home, cwd, sessionID string, lines ...string) {
	t.Helper()
	dir := filepath.Join(home, grokDir, "sessions", url.PathEscape(cwd), sessionID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	body := ""
	if len(lines) > 0 {
		body = strings.Join(lines, "\n") + "\n"
	}
	if err := os.WriteFile(filepath.Join(dir, grokHunkRecordsFile), []byte(body), 0o644); err != nil {
		t.Fatalf("write hunk_records.jsonl: %v", err)
	}
}

// grokEventsFixture writes events.jsonl beside that session's summary.
func grokEventsFixture(t *testing.T, home, cwd, sessionID string, lines ...string) {
	t.Helper()
	dir := filepath.Join(home, grokDir, "sessions", url.PathEscape(cwd), sessionID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	body := ""
	if len(lines) > 0 {
		body = strings.Join(lines, "\n") + "\n"
	}
	if err := os.WriteFile(filepath.Join(dir, grokEventsFile), []byte(body), 0o644); err != nil {
		t.Fatalf("write events.jsonl: %v", err)
	}
}

// grokSignalsFixture writes signals.json beside that session's summary.
func grokSignalsFixture(t *testing.T, home, cwd, sessionID, body string) {
	t.Helper()
	dir := filepath.Join(home, grokDir, "sessions", url.PathEscape(cwd), sessionID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	if err := os.WriteFile(filepath.Join(dir, grokSignalsFile), []byte(body), 0o644); err != nil {
		t.Fatalf("write signals.json: %v", err)
	}
}

// grokUpdatesFixture writes updates.jsonl beside that session's summary.
func grokUpdatesFixture(t *testing.T, home, cwd, sessionID string, lines ...string) {
	t.Helper()
	dir := filepath.Join(home, grokDir, "sessions", url.PathEscape(cwd), sessionID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	body := ""
	if len(lines) > 0 {
		body = strings.Join(lines, "\n") + "\n"
	}
	if err := os.WriteFile(filepath.Join(dir, grokUpdatesFile), []byte(body), 0o644); err != nil {
		t.Fatalf("write updates.jsonl: %v", err)
	}
}

// grokSubagentMetaFixture writes subagents/<childID>/meta.json under the
// parent session so scanGrokSessionCost can find the child.
func grokSubagentMetaFixture(t *testing.T, home, parentCWD, parentID, childID, childCWD string) {
	t.Helper()
	dir := filepath.Join(home, grokDir, "sessions", url.PathEscape(parentCWD), parentID, grokSubagentsDir, childID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	meta, err := json.Marshal(map[string]string{
		"child_session_id": childID,
		"child_cwd":        childCWD,
	})
	if err != nil {
		t.Fatalf("marshal meta: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, grokSubagentMetaFile), meta, 0o644); err != nil {
		t.Fatalf("write meta.json: %v", err)
	}
}

// allPIDsAlive makes every pid in a fixture count as running, so a test can
// use readable made-up pids instead of hunting for real ones.
//
// It stubs BOTH liveness seams. Stubbing only the grok one leaves any claude
// fixture row filtered by the real pidAlive, which made a test's outcome
// depend on whether its made-up pid happened to exist on the machine running
// `go test` — green here, and green for the wrong reason.
func allPIDsAlive(t *testing.T) {
	t.Helper()
	prevGrok, prevSession := grokPIDAlive, sessionPIDAlive
	grokPIDAlive = func(int) bool { return true }
	sessionPIDAlive = func(int) bool { return true }
	t.Cleanup(func() {
		grokPIDAlive = prevGrok
		sessionPIDAlive = prevSession
	})
}

// livePIDs is allPIDsAlive's selective form for both seams: only the listed
// pids are running. Tests that turn on a pid being dead need this rather than
// the real check, for the same hermeticity reason.
func livePIDs(t *testing.T, pids ...int) {
	t.Helper()
	live := map[int]bool{}
	for _, p := range pids {
		live[p] = true
	}
	alive := func(pid int) bool { return live[pid] }
	prevGrok, prevSession := grokPIDAlive, sessionPIDAlive
	grokPIDAlive, sessionPIDAlive = alive, alive
	t.Cleanup(func() {
		grokPIDAlive = prevGrok
		sessionPIDAlive = prevSession
	})
}

// stubSessionPIDAlive overrides only the claude-side liveness seam, for the
// cases that turn on the two tools disagreeing about one pid.
func stubSessionPIDAlive(t *testing.T, fn func(int) bool) {
	t.Helper()
	prev := sessionPIDAlive
	sessionPIDAlive = fn
	t.Cleanup(func() { sessionPIDAlive = prev })
}

const grokActiveOneID = "01a00180-1735-75a1-b08a-11c777abcdd4"

const grokActiveOne = `[
  {
    "session_id": "01a00180-1735-75a1-b08a-11c777abcdd4",
    "pid": 137851,
    "cwd": "/work/trecs-brain",
    "opened_at": "2026-08-14T18:24:21.263567932Z"
  }
]`

const grokSummaryFull = `{
  "info": {"id": "01a00180-1735-75a1-b08a-11c777abcdd4", "cwd": "/work/trecs-brain"},
  "session_summary": "DR-3143 Ticket or Issue Review",
  "created_at": "2026-08-14T18:19:26.918838278Z",
  "updated_at": "2026-08-14T18:30:00.000000000Z",
  "num_messages": 138,
  "current_model_id": "grok-4.6",
  "git_root_dir": "/work/trecs-brain/",
  "head_branch": "develop",
  "last_active_at": "2026-08-14T18:34:09.451788812Z",
  "generated_title": "Ticket review",
  "reasoning_effort": "high"
}`

func TestCollectGrokLocalReadsRegistryAndSummary(t *testing.T) {
	allPIDsAlive(t)
	home := t.TempDir()
	grokFixture(t, home, grokActiveOne)
	grokSummaryFixture(t, home, "/work/trecs-brain", "01a00180-1735-75a1-b08a-11c777abcdd4", grokSummaryFull)

	rows := collectGrokLocal(home)
	if len(rows) != 1 {
		t.Fatalf("collectGrokLocal returned %d rows, want 1", len(rows))
	}
	s := rows[0]
	if !s.IsGrok() || s.Tool != toolGrok {
		t.Errorf("Tool = %q, want %q", s.Tool, toolGrok)
	}
	if s.PID != 137851 {
		t.Errorf("PID = %d, want 137851", s.PID)
	}
	if s.SessionID != "01a00180-1735-75a1-b08a-11c777abcdd4" {
		t.Errorf("SessionID = %q", s.SessionID)
	}
	if s.CWD != "/work/trecs-brain" {
		t.Errorf("CWD = %q", s.CWD)
	}
	if want := mustMillis(t, "2026-08-14T18:24:21.263567932Z"); s.StartedAt != want {
		t.Errorf("StartedAt = %d, want %d", s.StartedAt, want)
	}
	// last_active_at wins over updated_at: it is the field grok stamps on
	// every turn, and the one the SEEN column is meant to reflect.
	if want := mustMillis(t, "2026-08-14T18:34:09.451788812Z"); s.UpdatedAt != want {
		t.Errorf("UpdatedAt = %d, want %d", s.UpdatedAt, want)
	}
	if s.Name != "Ticket review" || s.NameSource != "derived" {
		t.Errorf("Name/NameSource = %q/%q, want %q/%q", s.Name, s.NameSource, "Ticket review", "derived")
	}
	if s.Model != "grok-4.6" {
		t.Errorf("Model = %q, want grok-4.6", s.Model)
	}
	if s.Headless() {
		t.Error("grok row reported Headless; it should render as an interactive session")
	}
	// The shared enrichment pass in CollectLocal owns these — the collector
	// must not pre-fill them with a different answer.
	if s.CPU != "" || s.Tmux != "" || s.Home != "" || s.GitRoot != "" {
		t.Errorf("collector filled an enrichment field: %+v", s)
	}
	// No events.jsonl in this fixture: status stays empty so the TUI keeps
	// the "-" placeholder rather than inventing a phase.
	if s.Status != "" || s.WaitingFor != "" {
		t.Errorf("Status/WaitingFor = %q/%q, want empty without events.jsonl", s.Status, s.WaitingFor)
	}
	if s.WorktreeName != "" {
		t.Errorf("WorktreeName = %q, want empty without hunks or a matching worktree dir", s.WorktreeName)
	}
}

func TestGrokSessionFromInfersWorktreeFromHunkRecords(t *testing.T) {
	allPIDsAlive(t)
	home := t.TempDir()
	cwd := "/work/trecs-brain"
	grokFixture(t, home, grokActiveOne)
	grokSummaryFixture(t, home, cwd, grokActiveOneID, grokSummaryFull)
	grokHunkRecordsFixture(t, home, cwd, grokActiveOneID,
		`{"filePath":"`+cwd+`/server/src/a.ts"}`,
		`{"filePath":"`+cwd+`/.claude/worktrees/DR-3141/server/src/a.ts"}`,
	)

	rows := collectGrokLocal(home)
	if len(rows) != 1 {
		t.Fatalf("collectGrokLocal returned %d rows, want 1", len(rows))
	}
	if rows[0].CWD != cwd {
		t.Errorf("CWD = %q, want the launch dir (must not rewrite)", rows[0].CWD)
	}
	if rows[0].WorktreeName != "DR-3141" {
		t.Errorf("WorktreeName = %q, want DR-3141", rows[0].WorktreeName)
	}
}

func TestGrokSessionFromHunkPathEndingAtWorktreeRoot(t *testing.T) {
	allPIDsAlive(t)
	home := t.TempDir()
	cwd := "/work/trecs-brain"
	grokFixture(t, home, grokActiveOne)
	grokSummaryFixture(t, home, cwd, grokActiveOneID, grokSummaryFull)
	grokHunkRecordsFixture(t, home, cwd, grokActiveOneID,
		`{"filePath":"`+cwd+`/.claude/worktrees/DR-3141"}`,
	)

	rows := collectGrokLocal(home)
	if len(rows) != 1 {
		t.Fatalf("collectGrokLocal returned %d rows, want 1", len(rows))
	}
	if rows[0].WorktreeName != "DR-3141" {
		t.Errorf("WorktreeName = %q, want DR-3141 without JSON quotes", rows[0].WorktreeName)
	}
}

func TestGrokSessionFromLastHunkWorktreeWins(t *testing.T) {
	allPIDsAlive(t)
	home := t.TempDir()
	cwd := "/work/trecs-brain"
	grokFixture(t, home, grokActiveOne)
	grokSummaryFixture(t, home, cwd, grokActiveOneID, grokSummaryFull)
	grokHunkRecordsFixture(t, home, cwd, grokActiveOneID,
		`{"filePath":"`+cwd+`/.claude/worktrees/DR-3141/a.ts"}`,
		`{"filePath":"`+cwd+`/.claude/worktrees/DR-3375/b.ts"}`,
	)

	rows := collectGrokLocal(home)
	if len(rows) != 1 {
		t.Fatalf("collectGrokLocal returned %d rows, want 1", len(rows))
	}
	if rows[0].WorktreeName != "DR-3375" {
		t.Errorf("WorktreeName = %q, want DR-3375 (last hunk)", rows[0].WorktreeName)
	}
}

func TestGrokSessionFromInfersWorktreeFromTitleWhenDirExists(t *testing.T) {
	allPIDsAlive(t)
	home := t.TempDir()
	cwd := filepath.Join(home, "trecs-brain")
	if err := os.MkdirAll(filepath.Join(cwd, ".claude", "worktrees", "DR-3371"), 0o755); err != nil {
		t.Fatalf("mkdir worktree: %v", err)
	}
	body := `[{
  "session_id": "` + grokActiveOneID + `",
  "pid": 137851,
  "cwd": "` + cwd + `",
  "opened_at": "2026-08-14T18:24:21.263567932Z"
}]`
	grokFixture(t, home, body)
	sum := `{
  "generated_title": "DR-3371 Ticket Implementation and Fixes",
  "session_summary": "working the ticket"
}`
	grokSummaryFixture(t, home, cwd, grokActiveOneID, sum)

	rows := collectGrokLocal(home)
	if len(rows) != 1 {
		t.Fatalf("collectGrokLocal returned %d rows, want 1", len(rows))
	}
	if rows[0].CWD != cwd {
		t.Errorf("CWD = %q, want the launch dir", rows[0].CWD)
	}
	if rows[0].WorktreeName != "DR-3371" {
		t.Errorf("WorktreeName = %q, want DR-3371", rows[0].WorktreeName)
	}
}

func TestGrokSessionFromDoesNotInferWorktreeFromTitleWhenDirMissing(t *testing.T) {
	allPIDsAlive(t)
	home := t.TempDir()
	cwd := filepath.Join(home, "trecs-brain")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatalf("mkdir cwd: %v", err)
	}
	body := `[{
  "session_id": "` + grokActiveOneID + `",
  "pid": 137851,
  "cwd": "` + cwd + `",
  "opened_at": "2026-08-14T18:24:21.263567932Z"
}]`
	grokFixture(t, home, body)
	sum := `{
  "generated_title": "DR-3366",
  "session_summary": "talking about a ticket"
}`
	grokSummaryFixture(t, home, cwd, grokActiveOneID, sum)

	rows := collectGrokLocal(home)
	if len(rows) != 1 {
		t.Fatalf("collectGrokLocal returned %d rows, want 1", len(rows))
	}
	if rows[0].WorktreeName != "" {
		t.Errorf("WorktreeName = %q, want empty when the worktree dir is missing", rows[0].WorktreeName)
	}
}

func TestGrokSessionFromHunkRecordsWinOverTitle(t *testing.T) {
	allPIDsAlive(t)
	home := t.TempDir()
	cwd := filepath.Join(home, "trecs-brain")
	if err := os.MkdirAll(filepath.Join(cwd, ".claude", "worktrees", "DR-3371"), 0o755); err != nil {
		t.Fatalf("mkdir worktree: %v", err)
	}
	body := `[{
  "session_id": "` + grokActiveOneID + `",
  "pid": 137851,
  "cwd": "` + cwd + `",
  "opened_at": "2026-08-14T18:24:21.263567932Z"
}]`
	grokFixture(t, home, body)
	sum := `{
  "generated_title": "DR-3371 Ticket Implementation and Fixes"
}`
	grokSummaryFixture(t, home, cwd, grokActiveOneID, sum)
	grokHunkRecordsFixture(t, home, cwd, grokActiveOneID,
		`{"filePath":"`+cwd+`/.claude/worktrees/DR-3375/src/a.ts"}`,
	)

	rows := collectGrokLocal(home)
	if len(rows) != 1 {
		t.Fatalf("collectGrokLocal returned %d rows, want 1", len(rows))
	}
	if rows[0].WorktreeName != "DR-3375" {
		t.Errorf("WorktreeName = %q, want DR-3375 from hunks, not the title ticket", rows[0].WorktreeName)
	}
}

func TestGrokSessionFromSkipsInferenceWhenCwdIsAlreadyAWorktree(t *testing.T) {
	allPIDsAlive(t)
	home := t.TempDir()
	cwd := "/work/trecs-brain/.claude/worktrees/DR-3372"
	body := `[{
  "session_id": "` + grokActiveOneID + `",
  "pid": 137851,
  "cwd": "` + cwd + `",
  "opened_at": "2026-08-14T18:24:21.263567932Z"
}]`
	grokFixture(t, home, body)
	sum := `{
  "generated_title": "DR-3372 already in the checkout"
}`
	grokSummaryFixture(t, home, cwd, grokActiveOneID, sum)
	grokHunkRecordsFixture(t, home, cwd, grokActiveOneID,
		`{"filePath":"`+cwd+`/server/src/a.ts"}`,
	)

	rows := collectGrokLocal(home)
	if len(rows) != 1 {
		t.Fatalf("collectGrokLocal returned %d rows, want 1", len(rows))
	}
	if rows[0].WorktreeName != "" {
		t.Errorf("WorktreeName = %q, want empty when cwd already names the worktree", rows[0].WorktreeName)
	}
}

func TestGrokSessionFromReadsContextFromSignals(t *testing.T) {
	allPIDsAlive(t)
	home := t.TempDir()
	grokFixture(t, home, grokActiveOne)
	grokSummaryFixture(t, home, "/work/trecs-brain", grokActiveOneID, grokSummaryFull)
	grokSignalsFixture(t, home, "/work/trecs-brain", grokActiveOneID,
		`{"contextTokensUsed":191463,"contextWindowTokens":500000}`)

	rows := collectGrokLocal(home)
	if len(rows) != 1 {
		t.Fatalf("collectGrokLocal returned %d rows, want 1", len(rows))
	}
	s := rows[0]
	if s.ContextTokens != 191463 {
		t.Errorf("ContextTokens = %d, want 191463", s.ContextTokens)
	}
	if s.ContextWindow != 500000 {
		t.Errorf("ContextWindow = %d, want 500000", s.ContextWindow)
	}
}

func TestGrokSessionFromLeavesContextZeroWithoutSignals(t *testing.T) {
	allPIDsAlive(t)
	home := t.TempDir()
	grokFixture(t, home, grokActiveOne)
	grokSummaryFixture(t, home, "/work/trecs-brain", grokActiveOneID, grokSummaryFull)

	rows := collectGrokLocal(home)
	if len(rows) != 1 {
		t.Fatalf("collectGrokLocal returned %d rows, want 1", len(rows))
	}
	s := rows[0]
	if s.Name != "Ticket review" {
		t.Errorf("Name = %q, want Ticket review from the summary", s.Name)
	}
	if s.ContextTokens != 0 || s.ContextWindow != 0 {
		t.Errorf("ContextTokens/ContextWindow = %d/%d, want 0/0 without signals.json",
			s.ContextTokens, s.ContextWindow)
	}
}

func TestGrokSessionFromIgnoresBadSignals(t *testing.T) {
	allPIDsAlive(t)
	home := t.TempDir()
	grokFixture(t, home, grokActiveOne)
	grokSummaryFixture(t, home, "/work/trecs-brain", grokActiveOneID, grokSummaryFull)
	grokSignalsFixture(t, home, "/work/trecs-brain", grokActiveOneID, `{not json`)

	rows := collectGrokLocal(home)
	if len(rows) != 1 {
		t.Fatalf("collectGrokLocal returned %d rows, want 1", len(rows))
	}
	s := rows[0]
	if s.Name != "Ticket review" {
		t.Errorf("Name = %q, want Ticket review; bad signals must not drop the row", s.Name)
	}
	if s.ContextTokens != 0 || s.ContextWindow != 0 {
		t.Errorf("ContextTokens/ContextWindow = %d/%d, want 0/0 for unparseable signals.json",
			s.ContextTokens, s.ContextWindow)
	}
}

func TestGrokSessionFromReadsCostFromUpdates(t *testing.T) {
	allPIDsAlive(t)
	home := t.TempDir()
	grokFixture(t, home, grokActiveOne)
	grokSummaryFixture(t, home, "/work/trecs-brain", grokActiveOneID, grokSummaryFull)
	grokUpdatesFixture(t, home, "/work/trecs-brain", grokActiveOneID,
		grokTurnLineUsage("turn-1", ticksPtr(10_000_000_000), 5000))

	rows := collectGrokLocal(home)
	if len(rows) != 1 {
		t.Fatalf("collectGrokLocal returned %d rows, want 1", len(rows))
	}
	s := rows[0]
	if s.CostUSD != 1.0 {
		t.Errorf("CostUSD = %v, want 1.0 from updates.jsonl", s.CostUSD)
	}
	if s.TokensSpent != 5000 {
		t.Errorf("TokensSpent = %d, want 5000 from updates.jsonl totalTokens", s.TokensSpent)
	}
	if s.CostSubagentsUSD != 0 {
		t.Errorf("CostSubagentsUSD = %v, want 0 without child sessions", s.CostSubagentsUSD)
	}
	if s.ContextTokens != 0 {
		t.Errorf("ContextTokens = %d, want 0 without signals.json", s.ContextTokens)
	}
}

func TestGrokSessionFromAddsSubagentCostAndTokens(t *testing.T) {
	allPIDsAlive(t)
	home := t.TempDir()
	childID := "child-sess"
	grokFixture(t, home, grokActiveOne)
	grokSummaryFixture(t, home, "/work/trecs-brain", grokActiveOneID, grokSummaryFull)
	grokUpdatesFixture(t, home, "/work/trecs-brain", grokActiveOneID,
		grokTurnLineUsage("parent", ticksPtr(10_000_000_000), 1000))
	grokUpdatesFixture(t, home, "/work/trecs-brain", childID,
		grokTurnLineUsage("child", ticksPtr(20_000_000_000), 3000))
	grokSubagentMetaFixture(t, home, "/work/trecs-brain", grokActiveOneID, childID, "/work/trecs-brain")

	rows := collectGrokLocal(home)
	if len(rows) != 1 {
		t.Fatalf("collectGrokLocal returned %d rows, want 1", len(rows))
	}
	s := rows[0]
	if s.CostUSD != 1.0 {
		t.Errorf("CostUSD = %v, want 1.0 from parent updates.jsonl", s.CostUSD)
	}
	if s.CostSubagentsUSD != 2.0 {
		t.Errorf("CostSubagentsUSD = %v, want 2.0 from child updates.jsonl", s.CostSubagentsUSD)
	}
	if s.TokensSpent != 4000 {
		t.Errorf("TokensSpent = %d, want 4000 (parent 1000 + child 3000)", s.TokensSpent)
	}
}

func TestGrokSessionFromLeavesCostZeroWithoutUpdates(t *testing.T) {
	allPIDsAlive(t)
	home := t.TempDir()
	grokFixture(t, home, grokActiveOne)
	grokSummaryFixture(t, home, "/work/trecs-brain", grokActiveOneID, grokSummaryFull)

	rows := collectGrokLocal(home)
	if len(rows) != 1 {
		t.Fatalf("collectGrokLocal returned %d rows, want 1", len(rows))
	}
	s := rows[0]
	if s.Name != "Ticket review" {
		t.Errorf("Name = %q, want Ticket review; missing updates must not drop the row", s.Name)
	}
	if s.CostUSD != 0 {
		t.Errorf("CostUSD = %v, want 0 without updates.jsonl", s.CostUSD)
	}
	if s.TokensSpent != 0 {
		t.Errorf("TokensSpent = %d, want 0 without updates.jsonl", s.TokensSpent)
	}
}

func mustMillis(t *testing.T, ts string) int64 {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		t.Fatalf("parse %q: %v", ts, err)
	}
	return parsed.UnixMilli()
}

func TestCollectGrokLocalSkipsDeadPIDs(t *testing.T) {
	home := t.TempDir()
	prev := grokPIDAlive
	grokPIDAlive = func(pid int) bool { return pid == 222 }
	t.Cleanup(func() { grokPIDAlive = prev })
	grokFixture(t, home, `[
	  {"session_id": "dead-one", "pid": 111, "cwd": "/work/a", "opened_at": "2026-08-14T18:00:00Z"},
	  {"session_id": "live-one", "pid": 222, "cwd": "/work/b", "opened_at": "2026-08-14T18:00:00Z"}
	]`)

	rows := collectGrokLocal(home)
	if len(rows) != 1 || rows[0].SessionID != "live-one" {
		t.Fatalf("collectGrokLocal = %+v, want only the live session", rows)
	}
}

func TestCollectGrokLocalSkipsScratchCWDs(t *testing.T) {
	allPIDsAlive(t)
	home := t.TempDir()
	grokFixture(t, home, `[
	  {"session_id": "scratch", "pid": 111, "cwd": "/tmp/throwaway", "opened_at": "2026-08-14T18:00:00Z"},
	  {"session_id": "real", "pid": 222, "cwd": "/work/b", "opened_at": "2026-08-14T18:00:00Z"}
	]`)

	rows := collectGrokLocal(home)
	if len(rows) != 1 || rows[0].SessionID != "real" {
		t.Fatalf("collectGrokLocal = %+v, want the scratch cwd filtered out", rows)
	}
}

// A missing, unreadable or half-written registry all mean "no grok rows this
// pass" — never an error, because the caller is really trying to list claude
// sessions and a file this tool does not own must not be able to blank that.
func TestCollectGrokLocalToleratesMissingAndCorruptRegistry(t *testing.T) {
	allPIDsAlive(t)
	cases := []struct {
		name  string
		write bool
		body  string
	}{
		{"no ~/.grok at all", false, ""},
		{"torn mid-write read", true, `[{"session_id": "a", "pid": 1,`},
		{"not an array", true, `{"session_id": "a", "pid": 1}`},
		{"empty file", true, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			home := t.TempDir()
			if c.write {
				grokFixture(t, home, c.body)
			}
			if rows := collectGrokLocal(home); rows != nil {
				t.Fatalf("collectGrokLocal = %+v, want nil", rows)
			}
		})
	}
}

func TestCollectGrokLocalKeepsRowWithoutASummary(t *testing.T) {
	allPIDsAlive(t)
	home := t.TempDir()
	grokFixture(t, home, grokActiveOne)

	rows := collectGrokLocal(home)
	if len(rows) != 1 {
		t.Fatalf("collectGrokLocal returned %d rows, want 1", len(rows))
	}
	s := rows[0]
	if s.PID != 137851 || s.CWD != "/work/trecs-brain" {
		t.Errorf("basic row lost its registry fields: %+v", s)
	}
	if s.Name != "" || s.Model != "" || s.UpdatedAt != 0 {
		t.Errorf("row without a summary invented metadata: %+v", s)
	}
	// DisplayName's own chain still resolves a label, exactly as it does for a
	// claude session with no name of its own.
	if label, dimmed := s.DisplayName(); label != "-" || !dimmed {
		t.Errorf("DisplayName = (%q, %v), want (\"-\", true)", label, dimmed)
	}
}

// With no parseable opened_at and no summary there is nothing on disk to date
// the row by, and a zero StartedAt would make Session.Updated answer the epoch
// — AGE and SEEN columns reading ~20679d. Collection time is the honest stand-in.
func TestCollectGrokLocalStampsARowWithNoUsableTimestamp(t *testing.T) {
	allPIDsAlive(t)
	home := t.TempDir()
	before := time.Now().UnixMilli()
	grokFixture(t, home, `[
	  {"session_id": "no-stamp", "pid": 111, "cwd": "/work/a", "opened_at": "not-a-timestamp"}
	]`)

	rows := collectGrokLocal(home)
	if len(rows) != 1 {
		t.Fatalf("collectGrokLocal returned %d rows, want 1", len(rows))
	}
	after := time.Now().UnixMilli()
	if got := rows[0].StartedAt; got < before || got > after {
		t.Fatalf("StartedAt = %d, want a collection-time stamp in [%d, %d]", got, before, after)
	}
	if age := time.Since(rows[0].Updated()); age > time.Minute {
		t.Fatalf("Updated() is %v old, want ~now", age)
	}
}

func TestGrokSummaryNamePrefersGeneratedTitle(t *testing.T) {
	cases := []struct {
		name string
		sum  grokSummary
		want string
	}{
		{"title wins", grokSummary{GeneratedTitle: "Title", SessionSummary: "Summary"}, "Title"},
		{"summary is the fallback", grokSummary{SessionSummary: "Summary"}, "Summary"},
		{"neither leaves it to DisplayName", grokSummary{}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := grokSummaryName(c.sum); got != c.want {
				t.Errorf("grokSummaryName = %q, want %q", got, c.want)
			}
		})
	}
}

// /rename sets title_is_manual and writes the typed title into
// generated_title. That is a user-set name, so it must not carry the
// "derived" marker: findFleet only counts user-set names.
func TestGrokManualTitleIsUserSet(t *testing.T) {
	cases := []struct {
		name, body, wantName, wantSource string
	}{
		{"manual title", `{"generated_title": "FLEET", "title_is_manual": true, "session_summary": "x"}`, "FLEET", "user"},
		{"generated title", `{"generated_title": "FLEET", "session_summary": "x"}`, "FLEET", "derived"},
		{"manual flag with no title", `{"title_is_manual": true, "session_summary": "Summary"}`, "Summary", "derived"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			allPIDsAlive(t)
			home := t.TempDir()
			grokFixture(t, home, grokActiveOne)
			grokSummaryFixture(t, home, "/work/trecs-brain", grokActiveOneID, c.body)
			rows := collectGrokLocal(home)
			if len(rows) != 1 {
				t.Fatalf("got %d rows, want 1", len(rows))
			}
			if rows[0].Name != c.wantName || rows[0].NameSource != c.wantSource {
				t.Errorf("Name/NameSource = %q/%q, want %q/%q", rows[0].Name, rows[0].NameSource, c.wantName, c.wantSource)
			}
		})
	}
}

// The per-cwd directory name is url.PathEscape of the absolute path — verified
// against the live ~/.grok/sessions directories, including a worktree path
// whose "." and "-" are left unescaped and whose every "/" becomes %2F.
func TestGrokSummaryPathMatchesGroksOwnEncoding(t *testing.T) {
	home := t.TempDir()
	const cwd = "/work/trecs-brain/.claude/worktrees/DR-3143"
	const sid = "sess-1"
	grokSummaryFixture(t, home, cwd, sid, `{"current_model_id": "grok-4.6"}`)

	encoded := "%2Fwork%2Ftrecs-brain%2F.claude%2Fworktrees%2FDR-3143"
	want := filepath.Join(home, grokDir, "sessions", encoded, sid, "summary.json")
	got, ok := grokSummaryPath(home, cwd, sid)
	if !ok || got != want {
		t.Fatalf("grokSummaryPath = (%q, %v), want (%q, true)", got, ok, want)
	}
}

// The exact encoding is not load-bearing: a summary filed under a directory
// name this tool would not have derived is still found by the fallback scan,
// so a grok release that changes the encoding costs one os.ReadDir rather than
// every row's metadata.
func TestGrokSummaryPathFallsBackToScanningTheSessionsDir(t *testing.T) {
	allPIDsAlive(t)
	home := t.TempDir()
	const sid = "01a00180-1735-75a1-b08a-11c777abcdd4"
	dir := filepath.Join(home, grokDir, "sessions", "some-other-encoding", sid)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "summary.json"), []byte(grokSummaryFull), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	grokFixture(t, home, grokActiveOne)

	rows := collectGrokLocal(home)
	if len(rows) != 1 {
		t.Fatalf("collectGrokLocal returned %d rows, want 1", len(rows))
	}
	if rows[0].Model != "grok-4.6" {
		t.Errorf("Model = %q, want grok-4.6 (fallback scan did not find the summary)", rows[0].Model)
	}
}

// countGrokScans replaces the fallback scan's directory listing with a
// counter, so a test can prove the scan does not run rather than merely that
// the answer came out right. CollectLocal runs every 2s, so "did not scan" is
// the property that matters on a host with thousands of per-cwd directories.
func countGrokScans(t *testing.T) *int {
	t.Helper()
	var n int
	prev := grokSessionsReadDir
	grokSessionsReadDir = func(name string) ([]os.DirEntry, error) {
		n++
		return prev(name)
	}
	t.Cleanup(func() { grokSessionsReadDir = prev })
	return &n
}

// The common shape of a brand-new session: grok has made the per-cwd directory
// but has not written summary.json yet (it writes it on the first turn). The
// encoding is therefore known-good and there is nothing a scan could find, so
// no scan may run — otherwise every 2s tick would list the whole sessions dir.
func TestGrokSummaryPathDoesNotScanWhenTheCwdDirExists(t *testing.T) {
	allPIDsAlive(t)
	scans := countGrokScans(t)
	home := t.TempDir()
	const cwd = "/work/trecs-brain"
	// The per-cwd directory and the session's own directory exist; only
	// summary.json is missing.
	dir := filepath.Join(home, grokDir, "sessions", url.PathEscape(cwd), "01a00180-1735-75a1-b08a-11c777abcdd4")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	grokFixture(t, home, grokActiveOne)

	rows := collectGrokLocal(home)
	if len(rows) != 1 || rows[0].Name != "" {
		t.Fatalf("collectGrokLocal = %+v, want one row with no summary metadata", rows)
	}
	if *scans != 0 {
		t.Fatalf("fallback scan ran %d times for a summary-less session, want 0", *scans)
	}
}

// A resolved scan is memoized per cwd, so an encoding this tool cannot derive
// costs one scan for the life of the process rather than one per pass.
func TestGrokSummaryPathMemoizesAResolvedScan(t *testing.T) {
	allPIDsAlive(t)
	scans := countGrokScans(t)
	home := t.TempDir()
	const sid = "01a00180-1735-75a1-b08a-11c777abcdd4"
	dir := filepath.Join(home, grokDir, "sessions", "some-other-encoding", sid)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "summary.json"), []byte(grokSummaryFull), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	grokFixture(t, home, grokActiveOne)

	for pass := 1; pass <= 3; pass++ {
		rows := collectGrokLocal(home)
		if len(rows) != 1 || rows[0].Model != "grok-4.6" {
			t.Fatalf("pass %d: collectGrokLocal = %+v, want the scanned summary", pass, rows)
		}
	}
	if *scans != 1 {
		t.Fatalf("fallback scan ran %d times over three passes, want 1 (memoized)", *scans)
	}
}

func TestGrokSessionByPID(t *testing.T) {
	allPIDsAlive(t)
	home := t.TempDir()
	grokFixture(t, home, grokActiveOne)

	s, ok := grokSessionByPID(home, 137851)
	if !ok || s.SessionID != "01a00180-1735-75a1-b08a-11c777abcdd4" {
		t.Fatalf("grokSessionByPID(137851) = (%+v, %v), want the registry entry", s, ok)
	}
	if _, ok := grokSessionByPID(home, 999); ok {
		t.Error("grokSessionByPID resolved a pid the registry does not list")
	}
}

// A registry entry left behind by a crashed grok must not attest a pid that
// now belongs to somebody else — unlike claude's session file, whose presence
// never claimed the pid was still in use.
func TestGrokSessionByPIDRefusesADeadPID(t *testing.T) {
	home := t.TempDir()
	prev := grokPIDAlive
	grokPIDAlive = func(int) bool { return false }
	t.Cleanup(func() { grokPIDAlive = prev })
	grokFixture(t, home, grokActiveOne)

	if _, ok := grokSessionByPID(home, 137851); ok {
		t.Error("grokSessionByPID attested a stale entry whose process is gone")
	}
}

// stubGrokLookup points grokSessionLookup at a fixed answer for the duration
// of a test, so the reattestation paths can be driven without a real ~/.grok.
func stubGrokLookup(t *testing.T, rows ...Session) {
	t.Helper()
	prev := grokSessionLookup
	grokSessionLookup = func(pid int) (Session, bool) {
		for _, s := range rows {
			if s.PID == pid {
				return s, true
			}
		}
		return Session{}, false
	}
	t.Cleanup(func() { grokSessionLookup = prev })
}

func TestLocalReattestSessionRoutesGrokToItsOwnRegistry(t *testing.T) {
	live := Session{Tool: toolGrok, PID: 4242, SessionID: "grok-sess", CWD: "/work/a"}
	stubGrokLookup(t, live)

	if err := localReattestSession(live); err != nil {
		t.Fatalf("matching grok reattest = %v, want nil", err)
	}

	moved := live
	moved.SessionID = "grok-other"
	err := localReattestSession(moved)
	if err == nil || !strings.Contains(err.Error(), "different session") {
		t.Fatalf("mismatched grok reattest = %v, want a session-mismatch error", err)
	}

	gone := Session{Tool: toolGrok, PID: 9999, SessionID: "grok-sess"}
	err = localReattestSession(gone)
	if err == nil || !strings.Contains(err.Error(), "not a live grok session") {
		t.Fatalf("absent grok reattest = %v, want a not-live error", err)
	}
}

// An empty session id means "no precondition", the same contract localReattest
// and the server's sessionIDPrecondition already follow.
func TestLocalReattestGrokSkipsWithoutASessionID(t *testing.T) {
	stubGrokLookup(t) // nothing live at all
	if err := localReattestSession(Session{Tool: toolGrok, PID: 4242}); err != nil {
		t.Fatalf("grok reattest with no session id = %v, want nil (skip)", err)
	}
}

func TestServerReattestRoutesGrokToItsOwnRegistry(t *testing.T) {
	stubGrokLookup(t, Session{Tool: toolGrok, PID: 4242, SessionID: "grok-sess"})
	// A claude attestation must never be consulted for a grok row: wire the
	// seam to a value that would produce the wrong verdict if it were.
	s := &server{attest: func(int) (Session, bool) {
		return Session{PID: 4242, SessionID: "claude-sess"}, true
	}}

	if refusal := s.reattest(4242, "grok-sess", toolGrok); refusal != nil {
		t.Fatalf("matching grok reattest refused: %+v", refusal)
	}
	refusal := s.reattest(4242, "grok-other", toolGrok)
	if refusal == nil || refusal.Code != codeSessionMismatch {
		t.Fatalf("mismatched grok reattest = %+v, want %s", refusal, codeSessionMismatch)
	}
	refusal = s.reattest(9999, "grok-sess", toolGrok)
	if refusal == nil || refusal.Code != codeNotLive {
		t.Fatalf("absent grok reattest = %+v, want %s", refusal, codeNotLive)
	}
	if refusal != nil && !strings.Contains(refusal.Error, "live grok session") {
		t.Errorf("refusal names the wrong tool: %q", refusal.Error)
	}
	// A claude row still reads claude's own store, unchanged.
	if refusal := s.reattest(4242, "claude-sess", ""); refusal != nil {
		t.Fatalf("claude reattest refused: %+v", refusal)
	}
}

// A grok session that is not in tmux migrates the same way a claude one does:
// kill the process, then type `grok --resume <id>` into a new pane. It must
// not send `claude --resume` — that would resume a stranger's transcript.
func TestMigrateSendsGrokResume(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	logPath := installFakeTmux(t)
	stubGrokLookup(t, Session{Tool: toolGrok, PID: 999999, SessionID: "grok-sess", CWD: "/work/a"})
	defer stubMigrateKill(t, func(int, syscall.Signal) error { return nil }, func(int) bool { return false })()

	if _, err := MigrateLocalAttested(999999, "grok-sess"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	got := string(data)
	if !strings.Contains(got, "grok --resume grok-sess") {
		t.Errorf("tmux log = %q, want grok --resume grok-sess", got)
	}
	if strings.Contains(got, "claude --resume") {
		t.Errorf("tmux log = %q, must not contain claude --resume", got)
	}
	if !strings.Contains(got, "<-c></work/a>") {
		t.Errorf("tmux log = %q, want new-session -c /work/a", got)
	}
}

// `attach PID` on a grok session with no pane now points at migrate, the same
// recovery step a claude session already gets.
func TestCmdAttachSuggestsMigrateForAGrokSession(t *testing.T) {
	stubGrokLookup(t, Session{Tool: toolGrok, PID: 999999, SessionID: "grok-sess", CWD: "/work/a"})
	stderr := captureStderr(t, func() {
		if code := cmdAttach([]string{"999999"}); code != 1 {
			t.Fatalf("cmdAttach = %d, want 1", code)
		}
	})
	if !strings.Contains(stderr, "run: claude-sessions migrate 999999") {
		t.Fatalf("stderr = %q, want a migrate suggestion", stderr)
	}
	if strings.Contains(stderr, "not supported for grok") {
		t.Fatalf("stderr = %q, must not refuse grok migrate", stderr)
	}
}

// cmdMigrate's up-front grok refuse would otherwise hide a working primitive
// behind a confirmation the user never reaches. -y skips the prompt.
func TestCmdMigrateYSendsGrokResume(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	logPath := installFakeTmux(t)
	stubGrokLookup(t, Session{Tool: toolGrok, PID: 999999, SessionID: "grok-sess", CWD: "/work/a"})
	defer stubMigrateKill(t, func(int, syscall.Signal) error { return nil }, func(int) bool { return false })()

	if code := cmdMigrate([]string{"999999", "-y"}); code != 0 {
		t.Fatalf("cmdMigrate -y = %d, want 0", code)
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	got := string(data)
	if !strings.Contains(got, "grok --resume grok-sess") {
		t.Errorf("tmux log = %q, want grok --resume grok-sess", got)
	}
	if strings.Contains(got, "claude --resume") {
		t.Errorf("tmux log = %q, must not contain claude --resume", got)
	}
}

func TestMigrateStillReportsAMissingSessionFile(t *testing.T) {
	stubGrokLookup(t) // no grok session at this pid either
	_, err := MigrateLocalAttested(999999, "")
	if err == nil || !strings.Contains(err.Error(), "no session file") {
		t.Fatalf("MigrateLocalAttested on an unknown pid = %v, want the unchanged message", err)
	}
}

// The kill endpoint needs no grok-specific handler: resolveLivePID finds the
// row in the same collected list claude rows come from, and the only per-tool
// step — the last-moment reattestation — routes off the row's own Tool.
func TestKillHandlerAttestsAGrokRowAgainstItsOwnRegistry(t *testing.T) {
	live := Session{Tool: toolGrok, PID: 55, SessionID: "grok-sess", Tmux: "work:1.0"}
	stubGrokLookup(t, live)
	var got Session
	s := &server{
		token:   "secret",
		collect: func() ([]Session, error) { return []Session{live}, nil },
		// Claude's attestation seam would answer wrongly for this pid; it must
		// never be consulted for a grok row.
		attest:    func(int) (Session, bool) { return Session{PID: 55, SessionID: "claude-sess"}, true },
		terminate: func(target Session) error { got = target; return nil },
	}
	rec := httptest.NewRecorder()
	s.kill(rec, killRequest(t, 55, `{"session_id":"grok-sess"}`))

	if !reflect.DeepEqual(got, live) {
		t.Fatalf("terminated %#v, want %#v", got, live)
	}
	if r := decodeAction(t, rec); !r.OK || r.Code != "" {
		t.Fatalf("result = %#v, want ok with no code", r)
	}
}

func TestKillHandlerRefusesAGrokRowWhoseRegistryEntryMoved(t *testing.T) {
	live := Session{Tool: toolGrok, PID: 55, SessionID: "grok-sess", Tmux: "work:1.0"}
	// The row still says grok-sess, but the registry has already moved on.
	stubGrokLookup(t, Session{Tool: toolGrok, PID: 55, SessionID: "grok-other"})
	terminated := false
	s := &server{
		token:     "secret",
		collect:   func() ([]Session, error) { return []Session{live}, nil },
		terminate: func(Session) error { terminated = true; return nil },
	}
	rec := httptest.NewRecorder()
	s.kill(rec, killRequest(t, 55, `{"session_id":"grok-sess"}`))

	if terminated {
		t.Fatal("terminate called after the registry entry moved")
	}
	if r := decodeAction(t, rec); r.OK || r.Code != codeSessionMismatch {
		t.Fatalf("result = %#v, want %s", r, codeSessionMismatch)
	}
}

// Claude does not delete a session file when its process exits, so a pid it
// once used and grok now owns would produce two rows sharing one Session.ID()
// — which selection, kill routing and the TUI's row bookkeeping all assume is
// unique. Claude's row wins.
func TestCollectLocalDropsAGrokRowWhosePIDAClaudeRowHolds(t *testing.T) {
	allPIDsAlive(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeClaudeSessionFile(t, home, Session{
		PID: 137851, SessionID: "claude-sess", CWD: "/work/a",
		Status: "idle", Entrypoint: "cli", Name: "mine", NameSource: "user",
	})
	grokFixture(t, home, grokActiveOne) // same pid, 137851

	rows, err := CollectLocal()
	if err != nil {
		t.Fatalf("CollectLocal: %v", err)
	}
	var atPID []Session
	for _, s := range rows {
		if s.PID == 137851 {
			atPID = append(atPID, s)
		}
	}
	if len(atPID) != 1 {
		t.Fatalf("PID 137851 produced %d rows, want 1: %+v", len(atPID), atPID)
	}
	if atPID[0].IsGrok() || atPID[0].SessionID != "claude-sess" {
		t.Fatalf("row = %+v, want the claude session to win", atPID[0])
	}
}

// writeClaudeSessionFile drops a ~/.claude/sessions/<pid>.json under home, the
// shape CollectLocal reads for claude rows.
func writeClaudeSessionFile(t *testing.T, home string, s Session) {
	t.Helper()
	dir := filepath.Join(home, ".claude", "sessions")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	data, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("marshal session: %v", err)
	}
	path := filepath.Join(dir, strconv.Itoa(s.PID)+".json")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// A grok row can be grouped or disabled from the TUI exactly like a claude
// one, so its id has to resolve for the flag store's prune — otherwise the
// very next flag write deletes the badge the user just set. The resolver is
// the real resolvableSessionIDs here: a fake one would prove nothing about
// the union this test exists for.
func TestFlagsStoreKeepsAGrokSessionsFlagsThroughAPrune(t *testing.T) {
	allPIDsAlive(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeClaudeSessionFile(t, home, Session{
		PID: 4242, SessionID: "claude-sess", CWD: "/work/a",
		Status: "idle", Entrypoint: "cli",
	})
	grokFixture(t, home, grokActiveOne)

	path := filepath.Join(t.TempDir(), flagsFileName)
	now := time.Date(2026, 8, 14, 12, 0, 0, 0, time.UTC)
	seed := newFlagsStore(path, fixedClock(now), noResolver)
	seed.SetGroup(grokActiveOneID, 3)
	seed.SetGroup("long-gone", 4)

	// Any write through a real resolver runs the prune.
	pruning := newFlagsStore(path, fixedClock(now), resolvableSessionIDs)
	pruning.SetGroup("claude-sess", 5)

	entries := readFlagsFile(t, path)
	if got := entries[grokActiveOneID].Group; got != 3 {
		t.Fatalf("grok session group = %d, want 3 (it was pruned): %#v", got, entries)
	}
	if _, ok := entries["long-gone"]; ok {
		t.Fatalf("an unresolvable entry survived, so the prune never ran: %#v", entries)
	}
}

// readSessionByPID checks nothing about liveness — Claude Code leaves the file
// behind when the process exits — so a pid it once used and grok now owns must
// not resolve to the dead claude session. `kill PID` would otherwise act on
// the wrong row entirely.
func TestLookupLiveSessionPrefersLiveGrokOverADeadClaudeFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeClaudeSessionFile(t, home, Session{PID: 4242, SessionID: "claude-sess", CWD: "/work/a"})
	stubSessionPIDAlive(t, func(int) bool { return false })
	stubGrokLookup(t, Session{Tool: toolGrok, PID: 4242, SessionID: "grok-sess"})

	got, ok := lookupLiveSessionByPID(4242)
	if !ok || !got.IsGrok() || got.SessionID != "grok-sess" {
		t.Fatalf("lookupLiveSessionByPID = (%+v, %v), want the live grok session", got, ok)
	}
}

// The narrowness of that rule matters: a dead claude pid with nothing in
// grok's registry still resolves to the claude row, which is the shape
// `migrate` legitimately uses to resume a session whose process died.
// CollectLocal drops headless leftover files, then shows grok at that pid.
// lookup must agree: a live grok process behind an sdk-* claude file is grok,
// even though the pid itself is alive.
func TestLookupLiveSessionPrefersGrokOverAHeadlessClaudeFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeClaudeSessionFile(t, home, Session{
		PID: 4242, SessionID: "claude-sess", CWD: "/work/a", Entrypoint: "sdk-py",
	})
	stubSessionPIDAlive(t, func(int) bool { return true })
	stubGrokLookup(t, Session{Tool: toolGrok, PID: 4242, SessionID: "grok-sess", CWD: "/work/b"})

	got, ok := lookupLiveSessionByPID(4242)
	if !ok || !got.IsGrok() || got.SessionID != "grok-sess" {
		t.Fatalf("lookupLiveSessionByPID = (%+v, %v), want the grok session", got, ok)
	}
}

func TestLookupLiveSessionPrefersGrokOverAScratchClaudeFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeClaudeSessionFile(t, home, Session{
		PID: 4242, SessionID: "claude-sess", CWD: "/tmp/scratch",
	})
	stubSessionPIDAlive(t, func(int) bool { return true })
	stubGrokLookup(t, Session{Tool: toolGrok, PID: 4242, SessionID: "grok-sess", CWD: "/work/b"})

	got, ok := lookupLiveSessionByPID(4242)
	if !ok || !got.IsGrok() || got.SessionID != "grok-sess" {
		t.Fatalf("lookupLiveSessionByPID = (%+v, %v), want the grok session", got, ok)
	}
}

func TestLookupLiveSessionKeepsADeadClaudeSessionWithNoGrokAtThatPID(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeClaudeSessionFile(t, home, Session{PID: 4242, SessionID: "claude-sess", CWD: "/work/a"})
	stubSessionPIDAlive(t, func(int) bool { return false })
	stubGrokLookup(t) // nothing live in grok's registry

	got, ok := lookupLiveSessionByPID(4242)
	if !ok || got.IsGrok() || got.SessionID != "claude-sess" {
		t.Fatalf("lookupLiveSessionByPID = (%+v, %v), want the claude session", got, ok)
	}
}

// Same substitution, seen from migrate: a caller that attested the stale
// claude id must not SIGTERM the live grok process. The grok row wins the
// lookup, so the attested id disagrees and this is a session mismatch.
func TestMigrateRefusesAStaleClaudeIDWhenGrokOwnsThePID(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeClaudeSessionFile(t, home, Session{PID: 4242, SessionID: "claude-sess", CWD: "/work/a"})
	stubSessionPIDAlive(t, func(int) bool { return false })
	stubGrokLookup(t, Session{Tool: toolGrok, PID: 4242, SessionID: "grok-sess", CWD: "/work/b"})

	_, err := MigrateLocalAttested(4242, "claude-sess")
	if err == nil || !errors.Is(err, errMigrateSessionMismatch) {
		t.Fatalf("MigrateLocalAttested = %v, want session mismatch", err)
	}
}

// Attesting the grok id against that same pid migrates grok, not the leftover
// claude file. Resuming the claude transcript would be the worst outcome.
func TestMigratePrefersLiveGrokOverADeadClaudeFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	logPath := installFakeTmux(t)
	writeClaudeSessionFile(t, home, Session{PID: 4242, SessionID: "claude-sess", CWD: "/work/a"})
	stubSessionPIDAlive(t, func(int) bool { return false })
	stubGrokLookup(t, Session{Tool: toolGrok, PID: 4242, SessionID: "grok-sess", CWD: "/work/b"})
	defer stubMigrateKill(t, func(int, syscall.Signal) error { return nil }, func(int) bool { return false })()

	if _, err := MigrateLocalAttested(4242, "grok-sess"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	got := string(data)
	if !strings.Contains(got, "grok --resume grok-sess") {
		t.Errorf("tmux log = %q, want grok --resume grok-sess", got)
	}
	if strings.Contains(got, "claude --resume") {
		t.Errorf("tmux log = %q, must not resume the stale claude transcript", got)
	}
	if !strings.Contains(got, "<-c></work/b>") {
		t.Errorf("tmux log = %q, want grok's cwd, not the claude file's", got)
	}
}

// The TUI row for this pid is grok (CollectLocal dropped the sdk leftover).
// Migrating it must send grok --resume, not the leftover claude transcript.
func TestMigratePrefersGrokOverAHeadlessClaudeFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	logPath := installFakeTmux(t)
	writeClaudeSessionFile(t, home, Session{
		PID: 4242, SessionID: "claude-sess", CWD: "/work/a", Entrypoint: "sdk-py",
	})
	stubSessionPIDAlive(t, func(int) bool { return true })
	stubGrokLookup(t, Session{Tool: toolGrok, PID: 4242, SessionID: "grok-sess", CWD: "/work/b"})
	defer stubMigrateKill(t, func(int, syscall.Signal) error { return nil }, func(int) bool { return false })()

	if _, err := MigrateLocalAttested(4242, "grok-sess"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	got := string(data)
	if !strings.Contains(got, "grok --resume grok-sess") {
		t.Errorf("tmux log = %q, want grok --resume grok-sess", got)
	}
	if strings.Contains(got, "claude --resume") {
		t.Errorf("tmux log = %q, must not resume the leftover claude transcript", got)
	}
}

// A grok session sitting in a worktree is a live process in that checkout, so
// it must keep the worktree from being removed exactly as a claude one does.
func TestWorktreeSurvivorsCountGrokSessions(t *testing.T) {
	const wt = "/repo/.claude/worktrees/DR-1/sub"
	target := Session{PID: 1, CWD: wt}
	grok := Session{Tool: toolGrok, PID: 2, CWD: wt}

	survivors := worktreeSurvivors(target, []Session{target, grok})
	if len(survivors) != 1 || survivors[0].PID != 2 {
		t.Fatalf("worktreeSurvivors = %+v, want the grok session", survivors)
	}
}

// Auto-save of "latest" is how a reboot restores this host's sessions. Grok
// rows have to be in the file or a grok-only host writes nothing and the
// pre-reboot snapshot stays frozen.
func TestSaveSnapshotIncludesGrokSessions(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	sessions := []Session{
		{PID: 1, SessionID: "claude-sess", CWD: "/work/a"},
		{Tool: toolGrok, PID: 2, SessionID: "grok-sess", CWD: "/work/b"},
	}
	if _, n, err := saveSnapshotFrom("grok-test", sessions); err != nil {
		t.Fatalf("saveSnapshotFrom: %v", err)
	} else if n != 2 {
		t.Fatalf("saved %d entries, want 2", n)
	}
	snap, err := loadSnapshot("grok-test")
	if err != nil {
		t.Fatalf("loadSnapshot: %v", err)
	}
	if len(snap.Entries) != 2 {
		t.Fatalf("snapshot entries = %+v, want claude and grok", snap.Entries)
	}
	byID := map[string]SnapshotEntry{}
	for _, e := range snap.Entries {
		byID[e.SessionID] = e
	}
	if e := byID["claude-sess"]; e.Cwd != "/work/a" || e.Tool != "" {
		t.Errorf("claude entry = %+v, want cwd /work/a and empty tool", e)
	}
	if e := byID["grok-sess"]; e.Cwd != "/work/b" || e.Tool != toolGrok {
		t.Errorf("grok entry = %+v, want cwd /work/b and tool %q", e, toolGrok)
	}
}

// CollectLocal is where a grok row picks up the CPU reading and tmux pane
// address every action depends on — the collector deliberately leaves those
// blank so this one shared pass fills them for both tools.
func TestCollectLocalIncludesEnrichedGrokRows(t *testing.T) {
	allPIDsAlive(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	grokFixture(t, home, grokActiveOne)
	grokSummaryFixture(t, home, "/work/trecs-brain", "01a00180-1735-75a1-b08a-11c777abcdd4", grokSummaryFull)
	grokSignalsFixture(t, home, "/work/trecs-brain", "01a00180-1735-75a1-b08a-11c777abcdd4",
		`{"contextTokensUsed":191463,"contextWindowTokens":500000}`)
	grokUpdatesFixture(t, home, "/work/trecs-brain", "01a00180-1735-75a1-b08a-11c777abcdd4",
		grokTurnLine("turn-1", ticksPtr(10_000_000_000)))
	// A claude transcript under the same session id must not overwrite the
	// grok summary model, the signals.json CTX, or the grok updates cost.
	// The CollectLocal skip is what keeps that from happening.
	decoy := filepath.Join(home, ".claude", "projects", "-decoy")
	if err := os.MkdirAll(decoy, 0o755); err != nil {
		t.Fatal(err)
	}
	decoyLine := `{"type":"assistant","message":{"model":"claude-fable-5","usage":{"input_tokens":100,"cache_creation_input_tokens":200,"cache_read_input_tokens":300}}}` + "\n"
	if err := os.WriteFile(filepath.Join(decoy, grokActiveOneID+".jsonl"), []byte(decoyLine), 0o600); err != nil {
		t.Fatal(err)
	}

	rows, err := CollectLocal()
	if err != nil {
		t.Fatalf("CollectLocal: %v", err)
	}
	var got *Session
	for i := range rows {
		if rows[i].PID == 137851 {
			got = &rows[i]
		}
	}
	if got == nil {
		t.Fatalf("CollectLocal did not include the grok row: %+v", rows)
	}
	if !got.IsGrok() {
		t.Errorf("row lost its Tool: %+v", got)
	}
	if got.Home != home {
		t.Errorf("Home = %q, want %q", got.Home, home)
	}
	if got.CPU == "" {
		t.Error("CPU was never filled by the shared enrichment pass")
	}
	// Model came from grok's summary and must survive the pass that skips the
	// claude transcript scan.
	if got.Model != "grok-4.6" {
		t.Errorf("Model = %q, want grok-4.6", got.Model)
	}
	if got.CostUSD != 1 {
		t.Errorf("CostUSD = %v, want 1 from grok updates.jsonl (not 0, not claude-priced)", got.CostUSD)
	}
	if got.ContextTokens != 191463 {
		t.Errorf("ContextTokens = %d, want 191463 from signals.json", got.ContextTokens)
	}
	if got.ContextWindow != 500000 {
		t.Errorf("ContextWindow = %d, want 500000 from signals.json", got.ContextWindow)
	}
}

// The account-switch warning is about processes holding the outgoing Anthropic
// token. A grok session holds none, so it must not appear there.
func TestCollectLocalLiteExcludesGrokSessions(t *testing.T) {
	allPIDsAlive(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	grokFixture(t, home, grokActiveOne)

	rows, err := CollectLocalLite()
	if err != nil {
		t.Fatalf("CollectLocalLite: %v", err)
	}
	for _, s := range rows {
		if s.IsGrok() {
			t.Fatalf("CollectLocalLite listed a grok session: %+v", s)
		}
	}
}

func TestGrokStatusFromEvents(t *testing.T) {
	tests := []struct {
		name       string
		lines      []string
		status     string
		waitingFor string
	}{
		{name: "empty", status: "", waitingFor: ""},
		{
			name: "turn_ended is idle even after a streaming phase",
			lines: []string{
				`{"type":"phase_changed","phase":"streaming_text"}`,
				`{"type":"turn_ended","outcome":"completed"}`,
			},
			status: "idle",
		},
		{
			name: "a busy phase after turn_ended is a new turn",
			lines: []string{
				`{"type":"turn_ended","outcome":"completed"}`,
				`{"type":"phase_changed","phase":"waiting_for_model"}`,
			},
			status: "busy",
		},
		{
			name: "a non-busy trailer after turn_ended stays idle",
			lines: []string{
				`{"type":"phase_changed","phase":"streaming_text"}`,
				`{"type":"turn_ended","outcome":"completed"}`,
				`{"type":"tool_completed","tool_name":"read_file"}`,
			},
			status: "idle",
		},
		{
			name: "streaming_reasoning is busy",
			lines: []string{
				`{"type":"turn_started"}`,
				`{"type":"phase_changed","phase":"streaming_reasoning"}`,
			},
			status: "busy",
		},
		{
			name:   "tool_execution is busy",
			lines:  []string{`{"type":"phase_changed","phase":"tool_execution"}`},
			status: "busy",
		},
		{
			name:   "waiting_for_model is busy",
			lines:  []string{`{"type":"phase_changed","phase":"waiting_for_model"}`},
			status: "busy",
		},
		{
			name: "a tool permission prompt is busy with waitingFor set",
			lines: []string{
				`{"type":"phase_changed","phase":"permission_prompt"}`,
				`{"type":"permission_requested","tool_name":"run_terminal_command"}`,
			},
			status:     "busy",
			waitingFor: "permission prompt",
		},
		{
			name: "a nameless tool permission is still busy with waitingFor set",
			lines: []string{
				`{"type":"permission_requested"}`,
			},
			status:     "busy",
			waitingFor: "permission prompt",
		},
		{
			name: "ask_user_question is waiting for the user",
			lines: []string{
				`{"type":"tool_started","tool_name":"ask_user_question"}`,
			},
			status:     "waiting",
			waitingFor: "input",
		},
		{
			// Grok auto-allows the tool (wait_ms:0), then the question
			// stays on screen until the user answers. permission_resolved
			// is that auto-allow, not the answer. Live shape:
			// tool_started → permission_prompt → requested →
			// resolved allow → tool_execution, no tool_completed yet.
			name: "an allowed ask_user_question is still waiting for the answer",
			lines: []string{
				`{"type":"phase_changed","phase":"tool_execution"}`,
				`{"type":"tool_started","tool_name":"ask_user_question"}`,
				`{"type":"phase_changed","phase":"permission_prompt"}`,
				`{"type":"permission_requested","tool_name":"ask_user_question"}`,
				`{"type":"permission_resolved","tool_name":"ask_user_question","decision":"allow","wait_ms":0}`,
				`{"type":"phase_changed","phase":"tool_execution"}`,
			},
			status:     "waiting",
			waitingFor: "input",
		},
		{
			// Deny means the question never ran. Grok often skips
			// tool_completed and goes straight to loop_started;
			// waitingOn must not stick through the next turn.
			name: "a denied ask_user_question is not left waiting",
			lines: []string{
				`{"type":"tool_started","tool_name":"ask_user_question"}`,
				`{"type":"permission_requested","tool_name":"ask_user_question"}`,
				`{"type":"permission_resolved","tool_name":"ask_user_question","decision":"deny"}`,
				`{"type":"phase_changed","phase":"tool_execution"}`,
				`{"type":"loop_started"}`,
				`{"type":"phase_changed","phase":"waiting_for_model"}`,
			},
			status: "busy",
		},
		{
			name: "a finished ask_user_question is not left waiting",
			lines: []string{
				`{"type":"tool_started","tool_name":"ask_user_question"}`,
				`{"type":"tool_completed","tool_name":"ask_user_question"}`,
				`{"type":"phase_changed","phase":"streaming_text"}`,
			},
			status: "busy",
		},
		{
			name: "resolved permission falls through to the next phase",
			lines: []string{
				`{"type":"permission_requested","tool_name":"read_file"}`,
				`{"type":"permission_resolved","tool_name":"read_file","decision":"allow"}`,
				`{"type":"phase_changed","phase":"tool_execution"}`,
			},
			status: "busy",
		},
		{
			name: "turn_ended clears a leftover permission",
			lines: []string{
				`{"type":"permission_requested","tool_name":"read_file"}`,
				`{"type":"turn_ended","outcome":"completed"}`,
			},
			status: "idle",
		},
		{
			name: "a torn line does not blank a later valid event",
			lines: []string{
				`{not json`,
				`{"type":"turn_ended","outcome":"completed"}`,
			},
			status: "idle",
		},
		{
			name:   "an unknown event is not a status",
			lines:  []string{`{"type":"mcp_init_completed"}`},
			status: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := ""
			if len(tt.lines) > 0 {
				body = strings.Join(tt.lines, "\n") + "\n"
			}
			status, waitingFor := grokStatusFromEvents([]byte(body))
			if status != tt.status || waitingFor != tt.waitingFor {
				t.Errorf("grokStatusFromEvents = (%q, %q), want (%q, %q)",
					status, waitingFor, tt.status, tt.waitingFor)
			}
		})
	}
}

func TestCollectGrokLocalDerivesStatusFromEvents(t *testing.T) {
	allPIDsAlive(t)
	home := t.TempDir()
	grokFixture(t, home, grokActiveOne)
	grokSummaryFixture(t, home, "/work/trecs-brain", grokActiveOneID, grokSummaryFull)
	grokEventsFixture(t, home, "/work/trecs-brain", grokActiveOneID,
		`{"type":"phase_changed","phase":"streaming_text"}`,
		`{"type":"turn_ended","outcome":"completed"}`,
	)

	rows := collectGrokLocal(home)
	if len(rows) != 1 {
		t.Fatalf("collectGrokLocal returned %d rows, want 1", len(rows))
	}
	if rows[0].Status != "idle" || rows[0].WaitingFor != "" {
		t.Errorf("Status/WaitingFor = %q/%q, want idle/", rows[0].Status, rows[0].WaitingFor)
	}
}

// grokTaskBackgrounded / grokTaskCompleted are the updates.jsonl shapes grok
// writes when a run_terminal_command (background:true) or monitor is sent to
// the background and when that task later exits. Status overlays shell from
// these, not from events.jsonl — the tool_completed fires as soon as the
// task is backgrounded, and turn_ended then makes events say idle.
func grokTaskBackgrounded(id string) string {
	return `{"params":{"update":{"sessionUpdate":"task_backgrounded","task_id":"` + id + `"}}}`
}

func grokTaskCompleted(id string) string {
	return `{"params":{"update":{"sessionUpdate":"task_completed","task_snapshot":{"task_id":"` + id + `"}}}}`
}

// grokSubagentSpawned / grokSubagentFinished are the updates.jsonl shapes
// grok writes for spawn_subagent. The parent turn can end while the child
// is still running (run_in_background), so status overlays shell from these
// the same way it does for task_backgrounded.
func grokSubagentSpawned(id string) string {
	return `{"params":{"update":{"sessionUpdate":"subagent_spawned","subagent_id":"` + id + `"}}}`
}

func grokSubagentFinished(id string) string {
	return `{"params":{"update":{"sessionUpdate":"subagent_finished","subagent_id":"` + id + `","status":"completed"}}}`
}

func TestCollectGrokLocalOpenBackgroundAfterTurnEndedIsShell(t *testing.T) {
	allPIDsAlive(t)
	home := t.TempDir()
	grokFixture(t, home, grokActiveOne)
	grokSummaryFixture(t, home, "/work/trecs-brain", grokActiveOneID, grokSummaryFull)
	grokEventsFixture(t, home, "/work/trecs-brain", grokActiveOneID,
		`{"type":"phase_changed","phase":"tool_execution"}`,
		`{"type":"tool_started","tool_name":"run_terminal_command"}`,
		`{"type":"tool_completed","tool_name":"run_terminal_command"}`,
		`{"type":"turn_ended","outcome":"completed"}`,
	)
	grokUpdatesFixture(t, home, "/work/trecs-brain", grokActiveOneID,
		grokTaskBackgrounded("task-1"),
	)

	rows := collectGrokLocal(home)
	if len(rows) != 1 {
		t.Fatalf("collectGrokLocal returned %d rows, want 1", len(rows))
	}
	if rows[0].Status != "shell" || rows[0].WaitingFor != "" {
		t.Errorf("Status/WaitingFor = %q/%q, want shell/", rows[0].Status, rows[0].WaitingFor)
	}
}

// TestCollectGrokRowsSkipsUpdatesScan: scanUpdates false keeps the events
// tail and skips updates.jsonl. shell and cost both come from that file.
func TestCollectGrokRowsSkipsUpdatesScan(t *testing.T) {
	allPIDsAlive(t)
	home := t.TempDir()
	grokFixture(t, home, grokActiveOne)
	grokSummaryFixture(t, home, "/work/trecs-brain", grokActiveOneID, grokSummaryFull)
	grokEventsFixture(t, home, "/work/trecs-brain", grokActiveOneID,
		`{"type":"phase_changed","phase":"tool_execution"}`,
		`{"type":"tool_completed","tool_name":"run_terminal_command"}`,
		`{"type":"turn_ended","outcome":"completed"}`,
	)
	grokUpdatesFixture(t, home, "/work/trecs-brain", grokActiveOneID,
		grokTurnLineUsage("prompt-1", ticksPtr(550018000), 1000),
		grokTaskBackgrounded("task-1"),
	)

	lite := collectGrokRows(home, false)
	if len(lite) != 1 {
		t.Fatalf("lite rows = %d, want 1", len(lite))
	}
	if lite[0].Status != "idle" {
		t.Errorf("lite status = %q, want idle", lite[0].Status)
	}
	if lite[0].CostUSD != 0 || lite[0].TokensSpent != 0 {
		t.Errorf("lite cost/tokens = %v/%d, want 0/0", lite[0].CostUSD, lite[0].TokensSpent)
	}

	full := collectGrokRows(home, true)
	if len(full) != 1 {
		t.Fatalf("full rows = %d, want 1", len(full))
	}
	if full[0].Status != "shell" {
		t.Errorf("full status = %q, want shell", full[0].Status)
	}
	if full[0].CostUSD == 0 {
		t.Error("full costUsd = 0, want the turn price")
	}
}

func TestCollectGrokLocalCompletedBackgroundStaysIdle(t *testing.T) {
	allPIDsAlive(t)
	home := t.TempDir()
	grokFixture(t, home, grokActiveOne)
	grokSummaryFixture(t, home, "/work/trecs-brain", grokActiveOneID, grokSummaryFull)
	grokEventsFixture(t, home, "/work/trecs-brain", grokActiveOneID,
		`{"type":"turn_ended","outcome":"completed"}`,
	)
	grokUpdatesFixture(t, home, "/work/trecs-brain", grokActiveOneID,
		grokTaskBackgrounded("task-1"),
		grokTaskCompleted("task-1"),
	)

	rows := collectGrokLocal(home)
	if len(rows) != 1 {
		t.Fatalf("collectGrokLocal returned %d rows, want 1", len(rows))
	}
	if rows[0].Status != "idle" || rows[0].WaitingFor != "" {
		t.Errorf("Status/WaitingFor = %q/%q, want idle/", rows[0].Status, rows[0].WaitingFor)
	}
}

func TestCollectGrokLocalBusyWinsOverOpenBackground(t *testing.T) {
	allPIDsAlive(t)
	home := t.TempDir()
	grokFixture(t, home, grokActiveOne)
	grokSummaryFixture(t, home, "/work/trecs-brain", grokActiveOneID, grokSummaryFull)
	grokEventsFixture(t, home, "/work/trecs-brain", grokActiveOneID,
		`{"type":"turn_started"}`,
		`{"type":"phase_changed","phase":"streaming_text"}`,
	)
	grokUpdatesFixture(t, home, "/work/trecs-brain", grokActiveOneID,
		grokTaskBackgrounded("task-1"),
	)

	rows := collectGrokLocal(home)
	if len(rows) != 1 {
		t.Fatalf("collectGrokLocal returned %d rows, want 1", len(rows))
	}
	if rows[0].Status != "busy" || rows[0].WaitingFor != "" {
		t.Errorf("Status/WaitingFor = %q/%q, want busy/", rows[0].Status, rows[0].WaitingFor)
	}
}

func TestCollectGrokLocalWaitingWinsOverOpenBackground(t *testing.T) {
	allPIDsAlive(t)
	home := t.TempDir()
	grokFixture(t, home, grokActiveOne)
	grokSummaryFixture(t, home, "/work/trecs-brain", grokActiveOneID, grokSummaryFull)
	grokEventsFixture(t, home, "/work/trecs-brain", grokActiveOneID,
		`{"type":"tool_started","tool_name":"ask_user_question"}`,
	)
	grokUpdatesFixture(t, home, "/work/trecs-brain", grokActiveOneID,
		grokTaskBackgrounded("task-1"),
	)

	rows := collectGrokLocal(home)
	if len(rows) != 1 {
		t.Fatalf("collectGrokLocal returned %d rows, want 1", len(rows))
	}
	if rows[0].Status != "waiting" || rows[0].WaitingFor != "input" {
		t.Errorf("Status/WaitingFor = %q/%q, want waiting/input",
			rows[0].Status, rows[0].WaitingFor)
	}
}

func TestCollectGrokLocalOpenBackgroundClearsWhenCompleted(t *testing.T) {
	allPIDsAlive(t)
	home := t.TempDir()
	grokFixture(t, home, grokActiveOne)
	grokSummaryFixture(t, home, "/work/trecs-brain", grokActiveOneID, grokSummaryFull)
	grokEventsFixture(t, home, "/work/trecs-brain", grokActiveOneID,
		`{"type":"turn_ended","outcome":"completed"}`,
	)
	grokUpdatesFixture(t, home, "/work/trecs-brain", grokActiveOneID,
		grokTaskBackgrounded("task-1"),
	)

	rows := collectGrokLocal(home)
	if len(rows) != 1 {
		t.Fatalf("first collect returned %d rows, want 1", len(rows))
	}
	if rows[0].Status != "shell" {
		t.Fatalf("first collect Status = %q, want shell", rows[0].Status)
	}

	path := grokUpdatesPath(home, "/work/trecs-brain", grokActiveOneID)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(grokTaskCompleted("task-1") + "\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()

	rows = collectGrokLocal(home)
	if len(rows) != 1 {
		t.Fatalf("second collect returned %d rows, want 1", len(rows))
	}
	if rows[0].Status != "idle" || rows[0].WaitingFor != "" {
		t.Errorf("after complete Status/WaitingFor = %q/%q, want idle/",
			rows[0].Status, rows[0].WaitingFor)
	}
}

func TestCollectGrokLocalOpenSubagentAfterTurnEndedIsShell(t *testing.T) {
	allPIDsAlive(t)
	home := t.TempDir()
	grokFixture(t, home, grokActiveOne)
	grokSummaryFixture(t, home, "/work/trecs-brain", grokActiveOneID, grokSummaryFull)
	grokEventsFixture(t, home, "/work/trecs-brain", grokActiveOneID,
		`{"type":"phase_changed","phase":"tool_execution"}`,
		`{"type":"tool_started","tool_name":"spawn_subagent"}`,
		`{"type":"tool_completed","tool_name":"spawn_subagent"}`,
		`{"type":"turn_ended","outcome":"completed"}`,
	)
	grokUpdatesFixture(t, home, "/work/trecs-brain", grokActiveOneID,
		grokSubagentSpawned("01a0907c-ccbf-7c90-8351-e5a712d79798"),
	)

	rows := collectGrokLocal(home)
	if len(rows) != 1 {
		t.Fatalf("collectGrokLocal returned %d rows, want 1", len(rows))
	}
	if rows[0].Status != "shell" || rows[0].WaitingFor != "" {
		t.Errorf("Status/WaitingFor = %q/%q, want shell/", rows[0].Status, rows[0].WaitingFor)
	}
}

func TestCollectGrokLocalFinishedSubagentStaysIdle(t *testing.T) {
	allPIDsAlive(t)
	home := t.TempDir()
	grokFixture(t, home, grokActiveOne)
	grokSummaryFixture(t, home, "/work/trecs-brain", grokActiveOneID, grokSummaryFull)
	grokEventsFixture(t, home, "/work/trecs-brain", grokActiveOneID,
		`{"type":"turn_ended","outcome":"completed"}`,
	)
	grokUpdatesFixture(t, home, "/work/trecs-brain", grokActiveOneID,
		grokSubagentSpawned("sa-1"),
		grokSubagentFinished("sa-1"),
		grokSubagentSpawned("sa-2"),
		grokSubagentFinished("sa-2"),
	)

	rows := collectGrokLocal(home)
	if len(rows) != 1 {
		t.Fatalf("collectGrokLocal returned %d rows, want 1", len(rows))
	}
	if rows[0].Status != "idle" || rows[0].WaitingFor != "" {
		t.Errorf("Status/WaitingFor = %q/%q, want idle/", rows[0].Status, rows[0].WaitingFor)
	}
}

func TestCollectGrokLocalBusyWinsOverOpenSubagent(t *testing.T) {
	allPIDsAlive(t)
	home := t.TempDir()
	grokFixture(t, home, grokActiveOne)
	grokSummaryFixture(t, home, "/work/trecs-brain", grokActiveOneID, grokSummaryFull)
	grokEventsFixture(t, home, "/work/trecs-brain", grokActiveOneID,
		`{"type":"turn_started"}`,
		`{"type":"phase_changed","phase":"streaming_text"}`,
	)
	grokUpdatesFixture(t, home, "/work/trecs-brain", grokActiveOneID,
		grokSubagentSpawned("sa-1"),
	)

	rows := collectGrokLocal(home)
	if len(rows) != 1 {
		t.Fatalf("collectGrokLocal returned %d rows, want 1", len(rows))
	}
	if rows[0].Status != "busy" || rows[0].WaitingFor != "" {
		t.Errorf("Status/WaitingFor = %q/%q, want busy/", rows[0].Status, rows[0].WaitingFor)
	}
}

func TestCollectGrokLocalTreatsAToolPermissionAsWaiting(t *testing.T) {
	allPIDsAlive(t)
	home := t.TempDir()
	grokFixture(t, home, grokActiveOne)
	grokSummaryFixture(t, home, "/work/trecs-brain", grokActiveOneID, grokSummaryFull)
	grokEventsFixture(t, home, "/work/trecs-brain", grokActiveOneID,
		`{"type":"phase_changed","phase":"permission_prompt"}`,
		`{"type":"permission_requested","tool_name":"run_terminal_command"}`,
	)

	rows := collectGrokLocal(home)
	if len(rows) != 1 {
		t.Fatalf("collectGrokLocal returned %d rows, want 1", len(rows))
	}
	if rows[0].Status != "busy" || rows[0].WaitingFor != "permission prompt" {
		t.Errorf("Status/WaitingFor = %q/%q, want busy/permission prompt", rows[0].Status, rows[0].WaitingFor)
	}
	if !rows[0].Waiting() {
		t.Error("Waiting() is false for an open tool permission; the user must click allow/deny")
	}
}

func TestCollectGrokLocalDerivesWaitingFromAskUserQuestion(t *testing.T) {
	allPIDsAlive(t)
	home := t.TempDir()
	grokFixture(t, home, grokActiveOne)
	grokSummaryFixture(t, home, "/work/trecs-brain", grokActiveOneID, grokSummaryFull)
	grokEventsFixture(t, home, "/work/trecs-brain", grokActiveOneID,
		`{"type":"tool_started","tool_name":"ask_user_question"}`,
	)

	rows := collectGrokLocal(home)
	if len(rows) != 1 {
		t.Fatalf("collectGrokLocal returned %d rows, want 1", len(rows))
	}
	if rows[0].Status != "waiting" || rows[0].WaitingFor != "input" {
		t.Errorf("Status/WaitingFor = %q/%q, want waiting/input",
			rows[0].Status, rows[0].WaitingFor)
	}
	if !rows[0].Waiting() {
		t.Error("Waiting() is false; sessionStatusRank would bury this row")
	}
}

// events.jsonl is written during the first turn, often before summary.json.
// Status must not wait on the summary, and looking for it must not scan.
func TestCollectGrokLocalReadsEventsWithoutASummary(t *testing.T) {
	allPIDsAlive(t)
	scans := countGrokScans(t)
	home := t.TempDir()
	grokFixture(t, home, grokActiveOne)
	grokEventsFixture(t, home, "/work/trecs-brain", grokActiveOneID,
		`{"type":"phase_changed","phase":"tool_execution"}`,
	)

	rows := collectGrokLocal(home)
	if len(rows) != 1 {
		t.Fatalf("collectGrokLocal returned %d rows, want 1", len(rows))
	}
	if rows[0].Status != "busy" {
		t.Errorf("Status = %q, want busy", rows[0].Status)
	}
	if *scans != 0 {
		t.Fatalf("fallback scan ran %d times for an events-only session, want 0", *scans)
	}
}

func TestReadGrokEventsTailCapsTheRead(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, grokEventsFile)
	// Far larger than the tail window, so a whole-file ReadFile would fail
	// the length check below.
	var b strings.Builder
	line := `{"type":"phase_changed","phase":"streaming_text"}` + "\n"
	for b.Len() < grokEventsTailSize*4 {
		b.WriteString(line)
	}
	b.WriteString(`{"type":"turn_ended","outcome":"completed"}` + "\n")
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	data := readGrokEventsTail(path)
	if len(data) == 0 {
		t.Fatal("readGrokEventsTail returned nothing")
	}
	if len(data) > grokEventsTailSize {
		t.Fatalf("readGrokEventsTail returned %d bytes, cap is %d", len(data), grokEventsTailSize)
	}
	status, _ := grokStatusFromEvents(data)
	if status != "idle" {
		t.Errorf("status from tail = %q, want idle (last event is turn_ended)", status)
	}
}
