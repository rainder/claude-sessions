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
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"
)

// FLEET Clarify: a read-only side chat about one decision card. The server
// forks FLEET's own session with `claude -p` and a tool set that can look
// things up and cannot change anything. This file is the bottom layer: the
// argv, the preamble and the fork runner. Nothing here knows about HTTP or
// the store.

const (
	clarifyTimeout   = 5 * time.Minute
	clarifyOutputMax = 4 << 20 // bytes of fork stdout; more is a bad answer
	clarifyStderrMax = 8 << 10 // bytes of fork stderr kept for the server log
)

var (
	errClarifyTimeout   = errors.New("clarify: timeout")
	errClarifyBadOutput = errors.New("clarify: bad output")
	errClarifyExit      = errors.New("clarify: fork exited with an error")
)

// clarifyDenyJSON is the --settings value. Bash(*--output*): git diff, log
// and show --output write a file. The gh rules keep gh on the repo's own
// host: a URL or -R/--repo makes gh call any host it is given, and with cat
// or Read of a secret that is an exfil path for a prompt-injected fork. A
// false positive only refuses a look-up; the cwd is the repo, so a plain
// `gh pr view 123` still works. The rest are the tools that change the
// fleet or start more work. rg is not a Bash look-up at all: --pre and
// --hostname-bin run a program, and the Grep tool already searches.
const clarifyDenyJSON = `{"permissions":{"deny":["Bash(*--output*)","Bash(gh *://*)","Bash(gh *-R*)","Bash(gh *--repo*)","Edit","Write","NotebookEdit","WebFetch","WebSearch","Agent","Task","Workflow","ScheduleWakeup","Skill","ListAgents","ReportFindings"]}}`

// clarifyAllowedBash are the Bash look-ups the fork may run, each as a
// `Bash(<cmd>:*)` prefix rule. The cu rule is added by clarifyArgv, since it
// depends on the configured path.
var clarifyAllowedBash = []string{
	"git log", "git show", "git diff", "git status", "git blame",
	"gh pr view", "gh pr diff", "gh pr checks", "gh pr list", "gh run view",
}

// claude-sessions usage is left off: `usage --local` runs the known-accounts
// pass, which can rotate a parked credential snapshot, a write.
var clarifyAllowedBashTail = []string{
	"claude-sessions list-sessions",
	"grep", "ls", "cat", "head", "tail", "wc", "jq",
}

type clarifyRunParams struct {
	ResumeID string // FLEET's session id, or the fork's own on a later question
	Fork     bool   // true on the first question only
	Model    string // FLEET's model; "" or not clarifyModelOK means opus
	CuPath   string // the cu binary the fork may run `fetch` with
	Preamble string
	Question string
}

// clarifyModelRe is a plain model name. Claude Code writes "<synthetic>" as
// the model of an API-error or rate-limit line, and that is no model to run.
var clarifyModelRe = regexp.MustCompile(`^[a-z0-9][a-z0-9.\[\]_-]{0,99}$`)

func clarifyModelOK(m string) bool { return clarifyModelRe.MatchString(m) }

// clarifyArgv returns the arguments after the binary name. The `--` before
// the question is required: --allowedTools is variadic and would eat it.
// The model is checked here too, since a store file written before the
// check could hold a bad one.
func clarifyArgv(p clarifyRunParams) []string {
	model := p.Model
	if !clarifyModelOK(model) {
		model = "opus"
	}
	argv := []string{"-p", "--output-format", "json", "--resume", p.ResumeID}
	if p.Fork {
		argv = append(argv, "--fork-session")
	}
	argv = append(argv,
		"--model", model,
		"--setting-sources", "",
		"--strict-mcp-config",
		"--disable-slash-commands",
		"--permission-mode", "dontAsk",
		"--tools", "Bash,Read,Grep,Glob",
		"--settings", clarifyDenyJSON,
		"--allowedTools", "Read", "Grep", "Glob",
	)
	for _, c := range clarifyAllowedBash {
		argv = append(argv, "Bash("+c+":*)")
	}
	argv = append(argv, "Bash("+p.CuPath+" fetch:*)")
	for _, c := range clarifyAllowedBashTail {
		argv = append(argv, "Bash("+c+":*)")
	}
	return append(argv, "--append-system-prompt", p.Preamble, "--", p.Question)
}

// clarifyPreamble tells the fork what it is and what card Andy is asking
// about. The card text is FLEET's own, so it is data for the fork to read.
func clarifyPreamble(c fleetCardView) string {
	var b strings.Builder
	b.WriteString("You are a read-only side chat forked from FLEET. Andy is asking you about one decision card, and only about that card. ")
	b.WriteString("Answer plainly. You may look things up with the tools you have; if a look-up is refused, say so plainly in your answer. ")
	b.WriteString("You must not act on the fleet: do not change files, start sessions or send messages. ")
	b.WriteString("Never resume, re-run or finish any step FLEET left unfinished when you were forked; that work is not yours. ")
	b.WriteString("Nothing you write reaches FLEET on its own.\n\n")
	b.WriteString(clarifyHandoffNote)
	b.WriteString(clarifyCardBlock(c))
	return b.String()
}

// clarifyHandoffNote tells the fork how an action gets done. Without it a
// fork asked to file two tickets said FLEET would file them "as soon as those
// tools are back", which nothing makes happen (2026-11-24). The hand-off is
// the draft: ctrl-d in the terminal, Draft for FLEET on the page
// (clarifyDraftPrompt), which Andy reads and sends as his answer on the card.
const clarifyHandoffNote = "When Andy asks for something to be done (file or comment on a ticket, post on Slack, change code, start work), you cannot do it and must not say FLEET will do it later. " +
	"Write out exactly what should be done, with what FLEET needs to do it (for a ticket: where it goes, the title and the body), " +
	"then tell Andy to press ctrl-d in the terminal or Draft for FLEET on the page: that sends the decision and those actions to FLEET as his answer on this card, and FLEET does them.\n\n"

// clarifyToolsNote lists what the fork may run. It resumes FLEET's
// conversation, where the ClickUp and Slack tools and any shell were there:
// a fork whose `f=…; ls $f` was refused said "Bash is blocked" and never
// tried `cu fetch` for the ticket (DR-5790, 2026-10-27).
func clarifyToolsNote(cuPath string) string {
	cmds := append(append(append([]string{}, clarifyAllowedBash...), cuPath+" fetch <TICKET>"), clarifyAllowedBashTail...)
	return "\nYour tools here: Read, Grep and Glob for files, and Bash for these read-only commands only: " +
		strings.Join(cmds, ", ") + ". " +
		"The ClickUp and Slack tools from the conversation above are not loaded; read a ticket with `" + cuPath + " fetch DR-1234`. " +
		"Write each command plainly: no shell variables and no $(...); a refused command does not mean Bash is off, so run it again plainly or use Read.\n"
}

// clarifyCardBlock is the card as the fork reads it: id, ticket, title,
// summary, options and lean.
func clarifyCardBlock(c fleetCardView) string {
	var b strings.Builder
	b.WriteString("The card:\n")
	fmt.Fprintf(&b, "id: %s\n", c.ID)
	if c.Ticket != "" {
		fmt.Fprintf(&b, "ticket: %s\n", c.Ticket)
	}
	fmt.Fprintf(&b, "title: %s\n", c.Title)
	fmt.Fprintf(&b, "summary: %s\n", c.Summary)
	if len(c.Options) > 0 {
		b.WriteString("options:\n")
		for _, o := range c.Options {
			fmt.Fprintf(&b, "- %s: %s\n", o.Key, o.Label)
		}
	}
	if c.Lean != "" {
		fmt.Fprintf(&b, "FLEET leans %s\n", c.Lean)
	}
	return b.String()
}

// clarifyAskPrompt is the fork's user turn for an ask. The card is in the
// system prompt too, but the fork resumes FLEET's long conversation, and a
// question such as "why can't you run it?" was read against FLEET's last turn
// instead of the card (DR-5791, 2026-10-27). So every ask names the card, and
// the first one carries it in full. For the same reason every ask ends with
// clarifyAskReminder: with clarifyHandoffNote only in the system prompt, a
// fork asked to message Dzhamal still told Andy to "reconnect the Slack tool
// or switch this session out of don't-ask mode" (2026-11-24).
func clarifyAskPrompt(c fleetCardView, first bool, question string) string {
	if first {
		return "I am asking about this one FLEET card, not about anything else in the conversation above.\n\n" +
			clarifyCardBlock(c) + "\nMy question: " + question + clarifyAskReminder
	}
	return fmt.Sprintf("Still about card %s (%s): %s", c.ID, c.Title, question) + clarifyAskReminder
}

// clarifyAskReminder closes every ask (not a draft): the hand-off rule, where
// FLEET's long conversation above cannot outweigh it.
const clarifyAskReminder = "\n\n(Reminder: in this chat you cannot send messages, file tickets or change anything, and FLEET does not see it. " +
	"If I ask for an action, write out exactly what should be done and tell me to press ctrl-d in the terminal or Draft for FLEET on the page. " +
	"Do not tell me to reconnect tools or change modes.)"

type clarifyRunResult struct {
	SessionID string
	Text      string
	IsError   bool
	Denials   int
	// APIError and APIStatus are the CLI's api_error and api_error_status
	// on an is_error result ("usage_limit_reached", 429). The turn shown to
	// Andy maps them to a fixed message; the raw result text is never shown.
	APIError  string
	APIStatus int
}

// clarifyClaudeBin is the claude binary on PATH, "" when there is none.
func clarifyClaudeBin() string {
	p, err := exec.LookPath("claude")
	if err != nil {
		return ""
	}
	return p
}

// clarifyCuPath is the cu the fork may fetch with: clickup-events.json's
// choice, else cu. A bare cu fails under the service (no keyring), which is
// why the configured wrapper wins.
func clarifyCuPath() string {
	cfg := defaultClickupConfig()
	if path := clickupConfigPathDefault(); path != "" {
		if data, err := os.ReadFile(path); err == nil {
			if c, err := parseClickupConfig(data); err == nil {
				cfg = c
			}
		}
	}
	if p := resolveClickupCu(cfg); p != "" {
		return p
	}
	return "cu"
}

// runClarifyFork runs the fork in cwd with stdin from /dev/null. The context
// kills its whole process group, so a child it started cannot outlive it.
// stderr is capped and goes to the server's own stderr, never to a caller.
func runClarifyFork(ctx context.Context, bin, cwd string, argv []string) (clarifyRunResult, error) {
	cmd := exec.CommandContext(ctx, bin, argv...)
	cmd.Dir = cwd
	// Later entries win in exec, as settings.json env wins in claude.
	cmd.Env = append(os.Environ(), clarifyProviderEnv(clarifyUserSettingsPath())...)
	cmd.Stdin = nil
	out := &cappedBuffer{max: clarifyOutputMax}
	errBuf := &cappedBuffer{max: clarifyStderrMax}
	cmd.Stdout = out
	cmd.Stderr = errBuf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	err := cmd.Run()
	if errBuf.buf.Len() > 0 {
		fmt.Fprintf(os.Stderr, "clarify: fork stderr: %s\n", bytes.TrimSpace(errBuf.buf.Bytes()))
	}
	if cerr := ctx.Err(); cerr != nil {
		if errors.Is(cerr, context.DeadlineExceeded) {
			return clarifyRunResult{}, errClarifyTimeout
		}
		return clarifyRunResult{}, cerr
	}
	var j struct {
		Type              string            `json:"type"`
		SessionID         string            `json:"session_id"`
		Result            string            `json:"result"`
		IsError           bool              `json:"is_error"`
		PermissionDenials []json.RawMessage `json:"permission_denials"`
		APIError          string            `json:"api_error"`
		APIStatus         int               `json:"api_error_status"`
	}
	parsed := !out.over && json.Unmarshal(out.buf.Bytes(), &j) == nil
	if err != nil {
		// claude -p exits 1 on an is_error result (a usage limit, an API
		// error) but still prints the result. That is an answer, not a
		// crash: a retry would fail the same way and the turn would blame
		// FLEET being mid-step.
		if parsed && j.Type == "result" && j.IsError {
			fmt.Fprintf(os.Stderr, "clarify: fork exited %v with an is_error result (api_error %q, status %d)\n", err, j.APIError, j.APIStatus)
		} else {
			fmt.Fprintf(os.Stderr, "clarify: fork failed: %v\n", err)
			return clarifyRunResult{}, errClarifyExit
		}
	}
	if !parsed {
		return clarifyRunResult{}, errClarifyBadOutput
	}
	return clarifyRunResult{SessionID: j.SessionID, Text: j.Result, IsError: j.IsError, Denials: len(j.PermissionDenials),
		APIError: j.APIError, APIStatus: j.APIStatus}, nil
}

// clarifyUserSettingsPath is claude's user settings file. A seam for tests.
var clarifyUserSettingsPath = func() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".claude", "settings.json")
}

// clarifyProviderEnvPrefixes are the settings.json env keys a fork takes:
// which API it bills to and which model ids it maps to (Vertex, Bedrock, an
// API key, a base URL). Nothing else crosses.
var clarifyProviderEnvPrefixes = []string{
	"ANTHROPIC_", "CLAUDE_CODE_USE_", "CLAUDE_CODE_SKIP_", "CLOUD_ML_", "VERTEX_REGION_", "AWS_", "GOOGLE_",
}

// clarifyProviderEnv is the provider part of the user settings' env block,
// as KEY=VALUE pairs. The fork runs with --setting-sources "" (no user
// hooks, MCP or permissions), which also drops that block: a host billed
// through Vertex in settings.json would fork on the OAuth account instead
// and hit its usage limit (2026-12-06). A missing or bad file is no env.
func clarifyProviderEnv(path string) []string {
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var st struct {
		Env map[string]json.RawMessage `json:"env"`
	}
	if json.Unmarshal(data, &st) != nil {
		return nil
	}
	var out []string
	for k, raw := range st.Env {
		var v string
		if json.Unmarshal(raw, &v) != nil || strings.ContainsRune(k, '=') || strings.ContainsRune(v, 0) {
			continue
		}
		for _, p := range clarifyProviderEnvPrefixes {
			if strings.HasPrefix(k, p) {
				out = append(out, k+"="+v)
				break
			}
		}
	}
	sort.Strings(out)
	return out
}
