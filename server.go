package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/term"
)

// HTTP server mode (-s flag). Exposes this host's sessions over JSON+bearer-
// auth so a client running elsewhere can include them in its live view.

// defaultServerPort is the port the server binds and clip-request POSTs to.
const defaultServerPort = 8765

// activeServerPort is the port this process's server is (or would be) reachable
// on. cmdServer sets it from its resolved --port so SpawnNew — called from the
// server without the port in hand — can embed the right port in the tmux paste
// binding. Stays at the default in non-server contexts (local CLI/TUI).
var activeServerPort = defaultServerPort

// actionResult is the JSON shape returned by mutating endpoints.
// Mirrors the bash version so existing scripts/clients keep working.
type actionResult struct {
	OK    bool   `json:"ok"`
	Tmux  string `json:"tmux,omitempty"`  // tmux session name for migrate/new
	Error string `json:"error,omitempty"` // human-readable failure reason
	// Code is a machine-readable failure kind for the cases a client has to act
	// on differently rather than just display. Omitted on success and on
	// failures that are only worth showing, so the desktop — which decodes this
	// same struct and ignores what it doesn't know — sees nothing new.
	Code string `json:"code,omitempty"`
	// Worktree is set by kill when the killed session was the last one running
	// in a git worktree, so the client can offer to remove it. Omitted
	// otherwise; older clients ignore it, and a new client against an old
	// server simply never sees it.
	Worktree *worktreeInfo `json:"worktree,omitempty"`
	// SessionID/Disabled are set by disableSession's success response, the
	// same way migrate sets Tmux: the server's own resolved identity and the
	// state it actually applied, so the client never has to trust its own
	// guess of what "disabled" now means. *bool (not bool) so an explicit
	// false is distinguishable from "field absent" under omitempty.
	SessionID string `json:"session_id,omitempty"`
	Disabled  *bool  `json:"disabled,omitempty"`
	// Group is set alongside Disabled by sessionFlags' success response, for
	// the same reason and with the same pointer discipline: an explicit 0
	// (ungrouped) has to stay distinguishable from a field this endpoint
	// never sets.
	Group *int `json:"group,omitempty"`
	// Warnings are advisory notes about an action that SUCCEEDED — currently
	// only a spawn whose requested group could not be applied (see
	// setGroupAfterSpawn). They ride the success response for the same reason
	// accountSwitchResult.Warnings does: the thing asked for happened, and
	// failing it over a badge would be worse than saying so. omitempty keeps
	// them invisible to clients that don't read them.
	Warnings []string `json:"warnings,omitempty"`
	// Notice says what a ticket launch did with the ticket's batch, for
	// example "DR-2 joined the DR-1 session" (see batch_launch.go). Tmux is
	// then the session that has the ticket, new or not.
	Notice string `json:"notice,omitempty"`
}

// accountSwitchResult is POST /account/switch's response envelope. It is
// deliberately not actionResult: that struct is about a session at a PID, and
// this endpoint acts on the host's identity, so it carries the resulting account
// email and its own failure codes instead of Tmux/SessionID/Worktree fields that
// could never be set here.
type accountSwitchResult struct {
	OK      bool   `json:"ok"`
	Account string `json:"account,omitempty"` // login email now live on this host
	Code    string `json:"code,omitempty"`    // codeUnknownAccount / codeSwitchFailed / ...
	Message string `json:"message,omitempty"`
	// Warnings are advisory notes about a switch that SUCCEEDED — currently the
	// one hazard this tool cannot remove: Claude Code sessions still running
	// under the outgoing account, which can overwrite or wipe the credential
	// afterwards (see runningSessionsWarning). They ride the success response
	// rather than an error because refusing would block the very case they warn
	// about. omitempty keeps them invisible to clients that don't read them.
	Warnings []string `json:"warnings,omitempty"`
}

// The values accountSwitchResult.Code carries. Unlike the kill/migrate codes
// these ride on non-200 responses (400 / 500), because an unknown snapshot name
// is a bad request rather than a stale row.
const (
	// codeUnknownAccount: this host holds no snapshot by that name (and nothing
	// was touched).
	codeUnknownAccount = "unknown_account"
	// codeSwitchFailed: the name was known but the switch itself failed. The
	// outgoing credential is still backed up — see switchAccount's step order.
	codeSwitchFailed = "switch_failed"
	// codeBadTool: POST /account/switch with a missing, empty, or unknown tool.
	// There is no default; claude is not implied.
	codeBadTool = "bad_tool"
	// codeNoVertexSnapshot: a switch to vertex on a host with no usable saved
	// Vertex env (provider-vertex.json). Nothing was touched.
	codeNoVertexSnapshot = "no_vertex_snapshot"
	// codeGcloudNotReady: a switch to vertex refused because gcloud's
	// application-default credentials gave no token. Nothing was touched.
	codeGcloudNotReady = "gcloud_not_ready"
)

// worktreeInfo describes a worktree a kill has just left idle.
type worktreeInfo struct {
	Path string `json:"path"` // worktree checkout root
	Name string `json:"name"` // last path element, for the prompt
}

// The two values actionResult.Code ever carries. Both mean "your row is stale,
// refresh" and neither means "retry" — a client that retries blind on either is
// firing at whatever now occupies the PID.
const (
	// codeSessionMismatch: the PID is live, but it holds a different session
	// than the one the client named. A recycled tmux pane hands the same PID to
	// somebody else, so a matching PID on its own proves nothing.
	codeSessionMismatch = "session_mismatch"
	// codeNotLive: no live Claude session at that PID at all.
	codeNotLive = "not_live"
)

// sessionIDPrecondition reads the optional {"session_id": "..."} body that kill
// and migrate accept. "" means no precondition, which is the pre-existing
// behaviour: resolve the PID against this host's own list and act on whatever
// is there.
//
// Two rules, and the tension between them is the whole design.
//
// An empty request body is "no precondition", not a malformed one. Every
// scripted caller and every pre-existing test posts with no body at all, and
// the desktop posts a literal `{}`; json.Decode reports both as io.EOF. That
// one error is tolerated explicitly.
//
// Everything else is strict, because every loose form fails *open* — it decodes
// to an empty id, which this function's own contract then reads as "no
// precondition", and a guarded kill silently becomes a blind one. So an unknown
// field is rejected rather than ignored (`sessionId` is exactly the spelling the
// iOS model uses, and one camelCase typo in a client would otherwise disarm the
// guard), an explicit null is rejected rather than read as absent, and trailing
// content after the object is rejected rather than skipped. A caller that means
// "no precondition" has two ways to say so that cost it nothing.
//
// Not covered: duplicate keys. Go's decoder applies last-one-wins without
// surfacing that it saw two, and detecting it would mean parsing the body twice
// for a case no client produces.
func sessionIDPrecondition(w http.ResponseWriter, r *http.Request) (string, error) {
	// Decoded through a *pointer to* the struct, because a top-level `null` is a
	// silent no-op when decoded into a struct value: it leaves every field zero
	// and returns no error, so `null` came back as "no precondition" and
	// disarmed the guard exactly like an unknown field did. Into a pointer it
	// leaves the pointer nil, which is distinguishable from `{}`.
	//
	// RawMessage on the field for the same reason one level down: only a raw
	// value can tell an absent key from an explicit null.
	var body *struct {
		SessionID json.RawMessage `json:"session_id"`
	}
	// Bounded: this is parsed before anything else reads the request, and the
	// only thing in it is a uuid.
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		if errors.Is(err, io.EOF) {
			return "", nil
		}
		return "", err
	}
	// Exactly one JSON value, nothing after it. Token() rather than More():
	// More() only reports a well-formed next element, so it misses trailing
	// garbage that is not itself valid JSON, while a clean stream is the one
	// case where Token() reports io.EOF.
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return "", fmt.Errorf("unexpected trailing json")
	}
	if body == nil {
		return "", fmt.Errorf("body must be an object")
	}
	if len(body.SessionID) == 0 {
		return "", nil // key absent — `{}` — is "no precondition"
	}
	if string(body.SessionID) == "null" {
		// A client that meant to send an id and computed nothing. Saying so
		// beats silently disarming the guard.
		return "", fmt.Errorf("session_id must be a string")
	}
	var id string
	if err := json.Unmarshal(body.SessionID, &id); err != nil {
		return "", err
	}
	return id, nil
}

// sendKeysBody reads the required {"session_id","text"} body for POST
// /sessions/{pid}/send-keys. Unlike sessionIDPrecondition, session_id is
// mandatory: this endpoint has no legacy caller predating the identity
// guard, so there is no reason to allow an unguarded send. text is bounded
// and rejected if empty, if it is not valid UTF-8, or if it contains any C0
// control byte (0x00-0x1f) other than the newline, or DEL (0x7f)
// (validateSendKeysText). A newline is a line break in the message, typed
// as one by sendKeys; a caller wanting other control bytes belongs on the
// tmux-key-name surface sendKeys's -l flag deliberately avoids, not in
// message content.
func sendKeysBody(w http.ResponseWriter, r *http.Request) (sessionID, text string, err error) {
	var body struct {
		SessionID string `json:"session_id"`
		Text      string `json:"text"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, int64(sendKeysMaxLen)+256))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		return "", "", err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return "", "", fmt.Errorf("unexpected trailing json")
	}
	if body.SessionID == "" {
		return "", "", fmt.Errorf("session_id is required")
	}
	if err := validateSendKeysText(body.Text); err != nil {
		return "", "", err
	}
	return body.SessionID, body.Text, nil
}

// resizeBody reads the required {"session_id","cols","rows","revert"} body
// for POST /sessions/{pid}/resize. session_id is mandatory — like
// sendKeysBody, this endpoint has no legacy caller predating an identity
// guard, so there is no reason to allow an unguarded call. cols/rows are
// required and must be positive unless revert is true, in which case they
// are ignored (a revert is always "undo whatever size is currently set").
func resizeBody(w http.ResponseWriter, r *http.Request) (sessionID string, cols, rows int, revert bool, err error) {
	var body struct {
		SessionID string `json:"session_id"`
		Cols      int    `json:"cols"`
		Rows      int    `json:"rows"`
		Revert    bool   `json:"revert"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		return "", 0, 0, false, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return "", 0, 0, false, fmt.Errorf("unexpected trailing json")
	}
	if body.SessionID == "" {
		return "", 0, 0, false, fmt.Errorf("session_id is required")
	}
	if !body.Revert && (body.Cols <= 0 || body.Rows <= 0) {
		return "", 0, 0, false, fmt.Errorf("cols and rows must be positive")
	}
	return body.SessionID, body.Cols, body.Rows, body.Revert, nil
}

// decodeDisableRequest strictly decodes the required {"session_id": "...",
// "disabled": true} body for POST /sessions/{pid}/disable. Unlike
// sessionIDPrecondition (kill/migrate's optional precondition), both fields
// are mandatory here — a disable write is meaningless without an explicit
// target and an explicit desired state — so absence, an explicit null, an
// unknown field, or trailing content are all rejected rather than treated as
// a no-op.
func decodeDisableRequest(w http.ResponseWriter, r *http.Request) (sessionID string, disabled bool, err error) {
	var body *struct {
		SessionID json.RawMessage `json:"session_id"`
		Disabled  json.RawMessage `json:"disabled"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		return "", false, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return "", false, fmt.Errorf("unexpected trailing json")
	}
	if body == nil {
		return "", false, fmt.Errorf("body must be an object")
	}
	if len(body.SessionID) == 0 || string(body.SessionID) == "null" {
		return "", false, fmt.Errorf("session_id is required")
	}
	if len(body.Disabled) == 0 || string(body.Disabled) == "null" {
		return "", false, fmt.Errorf("disabled is required")
	}
	if err := json.Unmarshal(body.SessionID, &sessionID); err != nil {
		return "", false, fmt.Errorf("session_id must be a string")
	}
	if sessionID == "" {
		return "", false, fmt.Errorf("session_id must not be empty")
	}
	if err := json.Unmarshal(body.Disabled, &disabled); err != nil {
		return "", false, fmt.Errorf("disabled must be a boolean")
	}
	return sessionID, disabled, nil
}

// flagsRequest is one decoded POST /sessions/{pid}/flags body. Group and
// Disabled are pointers because this endpoint has to tell three states apart:
// a field absent from the JSON leaves that flag alone, `0`/`false` clears it,
// and any other value sets it.
type flagsRequest struct {
	SessionID string
	Group     *int
	Disabled  *bool
}

// decodeFlagsRequest strictly decodes POST /sessions/{pid}/flags' body:
// {"session_id": "...", "group": 0-9, "disabled": true}. session_id is
// mandatory — there is no legacy caller to keep working, and a flag write with
// no precondition would act on whatever session happens to hold that PID now,
// the same reasoning attach and send-keys settled on. group and disabled are
// each optional and independent, but an explicit null is not the way to omit
// one: per the tolerant-decoding rule an absent field is an older client and
// stays healthy, while an explicit null is version skew and is reported.
func decodeFlagsRequest(w http.ResponseWriter, r *http.Request) (flagsRequest, error) {
	var body *struct {
		SessionID json.RawMessage `json:"session_id"`
		Group     json.RawMessage `json:"group"`
		Disabled  json.RawMessage `json:"disabled"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		return flagsRequest{}, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return flagsRequest{}, fmt.Errorf("unexpected trailing json")
	}
	if body == nil {
		return flagsRequest{}, fmt.Errorf("body must be an object")
	}
	if len(body.SessionID) == 0 || string(body.SessionID) == "null" {
		return flagsRequest{}, fmt.Errorf("session_id is required")
	}
	var req flagsRequest
	if err := json.Unmarshal(body.SessionID, &req.SessionID); err != nil {
		return flagsRequest{}, fmt.Errorf("session_id must be a string")
	}
	if req.SessionID == "" {
		return flagsRequest{}, fmt.Errorf("session_id must not be empty")
	}
	if len(body.Group) > 0 {
		if string(body.Group) == "null" {
			return flagsRequest{}, fmt.Errorf("group must be a number 0-9")
		}
		var group int
		if err := json.Unmarshal(body.Group, &group); err != nil {
			return flagsRequest{}, fmt.Errorf("group must be a number 0-9")
		}
		if group != 0 && !validGroup(group) {
			return flagsRequest{}, fmt.Errorf("group must be a number 0-9")
		}
		req.Group = &group
	}
	if len(body.Disabled) > 0 {
		if string(body.Disabled) == "null" {
			return flagsRequest{}, fmt.Errorf("disabled must be a boolean")
		}
		var disabled bool
		if err := json.Unmarshal(body.Disabled, &disabled); err != nil {
			return flagsRequest{}, fmt.Errorf("disabled must be a boolean")
		}
		req.Disabled = &disabled
	}
	return req, nil
}

// sessionFlagsHandler handles POST /sessions/{pid}/flags: sets a live
// session's group and/or disabled bit on this host, persisted in s.flags and
// shared with every other client of this host. A body naming neither flag is
// accepted and changes nothing — the response still reports what the session
// carries, which is what a client refreshing after a race wants.
//
// Identity resolution follows kill/migrate/disable's resolveLivePID
// convention: the request can only narrow the target (via session_id), never
// widen it.
func (s *server) sessionFlagsHandler(w http.ResponseWriter, r *http.Request) {
	if !s.authed(r) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	pid, err := strconv.Atoi(r.PathValue("pid"))
	if err != nil {
		http.Error(w, "bad pid", http.StatusBadRequest)
		return
	}
	req, err := decodeFlagsRequest(w, r)
	if err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	target, _, refusal := s.resolveLivePID(pid, req.SessionID)
	if refusal != nil {
		writeJSON(w, http.StatusOK, *refusal)
		return
	}
	result := actionResult{OK: true, SessionID: target.SessionID}
	if s.flags != nil {
		applied, ok := s.flags.SetFlags(target.SessionID, req.Group, req.Disabled)
		if !ok {
			// The store refused to write — no config directory, or a
			// session-flags.json this host is deliberately not touching
			// because it failed to parse. Saying so beats reporting a badge
			// that vanishes on the client's next poll.
			writeJSON(w, http.StatusOK, actionResult{
				Error: "this host could not save the change (see its logs)",
			})
			return
		}
		// Both fields are echoed as the store now holds them, not as the
		// request asked for them: a client that named only one flag still
		// learns the other, and never has to guess what its write left behind.
		group, disabled := applied.Group, applied.Disabled
		result.Group, result.Disabled = &group, &disabled
	}
	writeJSON(w, http.StatusOK, result)
}

// disableSession handles POST /sessions/{pid}/disable: marks a live session
// disabled or enabled on this host, persisted in s.flags. session_id and
// disabled are both required — see decodeDisableRequest. Identity resolution
// follows kill/migrate's resolveLivePID convention: the request can only
// narrow the target (via session_id), never widen it.
func (s *server) disableSession(w http.ResponseWriter, r *http.Request) {
	if !s.authed(r) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	pid, err := strconv.Atoi(r.PathValue("pid"))
	if err != nil {
		http.Error(w, "bad pid", http.StatusBadRequest)
		return
	}
	wantSession, disabled, err := decodeDisableRequest(w, r)
	if err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	target, _, refusal := s.resolveLivePID(pid, wantSession)
	if refusal != nil {
		writeJSON(w, http.StatusOK, *refusal)
		return
	}
	if s.flags != nil && !s.flags.SetDisabled(target.SessionID, disabled) {
		// Same refusal the flags endpoint gives when the store cannot persist:
		// an unwritable or corrupt session-flags.json is reported, not papered
		// over with a success the next poll contradicts.
		writeJSON(w, http.StatusOK, actionResult{
			Error: "this host could not save the change (see its logs)",
		})
		return
	}
	d := disabled
	writeJSON(w, http.StatusOK, actionResult{OK: true, SessionID: target.SessionID, Disabled: &d})
}

type sessionFlight struct {
	done       chan struct{}
	err        error
	generation uint64
}

type sessionCache struct {
	mu               sync.Mutex
	sessions         []Session
	completedAt      time.Time
	valid            bool
	cachedGeneration uint64
	generation       uint64
	flight           *sessionFlight
	now              func() time.Time
}

// spawnDedupeMax / spawnDedupeTTL bound the request_id cache: at most this many
// remembered spawns, forgotten this long after they finished. The cap mirrors
// the device registry's; the TTL is generous next to the window it exists for —
// a phone that gave up at 30s and a user who tapped again. In memory only, so a
// restart forgets: the cost of that is one duplicate spawn inside a retry window
// measured in seconds.
const (
	spawnDedupeMax = 32
	spawnDedupeTTL = 10 * time.Minute
)

// spawnFlight is one spawn keyed by request_id: in flight until done closes,
// then holding the result a replay serves.
type spawnFlight struct {
	done   chan struct{}
	result actionResult
	// finishedAt is zero while the spawn is still running. That is also what
	// keeps expiry and eviction off it: dropping an entry a joiner is waiting on
	// would turn the join into a second spawn of the same user action, which is
	// the one thing request_id exists to prevent.
	finishedAt time.Time
}

// spawnDedupe makes POST /sessions/new idempotent per request_id. Every other
// mutating endpoint is naturally safe to repeat — a second kill finds nothing
// live, a second resume is refused with 409, a second worktree remove fails
// validation — and spawn is the one that would happily create a second tmux
// session and a second Claude process in the same directory.
//
// Single-flight with a bounded memory of results, the same shape sessionCache
// uses for /sessions.
type spawnDedupe struct {
	mu      sync.Mutex
	entries map[string]*spawnFlight
	now     func() time.Time
}

func (d *spawnDedupe) timeNow() time.Time {
	if d.now != nil {
		return d.now()
	}
	return time.Now()
}

func (d *spawnDedupe) len() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.entries)
}

// spawnClaim is what begin decided about a request_id.
type spawnClaim int

const (
	// spawnClaimed: this caller owns the spawn and must call finish.
	spawnClaimed spawnClaim = iota
	// spawnJoined: someone else owns it; wait on flight.done and serve
	// flight.result.
	spawnJoined
	// spawnClaimRefused: the ledger is full of spawns that are all still
	// running. Retryable, and the caller still holds its id.
	spawnClaimRefused
)

// begin claims id for this caller, hands back the flight already holding it, or
// refuses because there is no room left that can be freed safely.
func (d *spawnDedupe) begin(id string) (*spawnFlight, spawnClaim) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if existing := d.entries[id]; existing != nil {
		// Expiry is checked here as well as in prune, because prune runs on
		// insert and this lookup happens first.
		if existing.finishedAt.IsZero() || d.timeNow().Before(existing.finishedAt.Add(spawnDedupeTTL)) {
			return existing, spawnJoined
		}
		delete(d.entries, id)
	}
	d.prune()
	// prune evicts finished entries only. If the map is still at the cap, every
	// remaining entry is a spawn that is still running, and evicting one of those
	// would strand its joiners into starting a second spawn of the same user
	// action — precisely what request_id exists to prevent. Refuse the new id
	// instead: the bound stays a bound, and the caller can retry with the same id
	// once a slot frees.
	if len(d.entries) >= spawnDedupeMax {
		return nil, spawnClaimRefused
	}
	if d.entries == nil {
		d.entries = make(map[string]*spawnFlight)
	}
	flight := &spawnFlight{done: make(chan struct{})}
	d.entries[id] = flight
	return flight, spawnClaimed
}

// prune drops expired entries and then evicts oldest-first until there is room
// for one more. In-flight entries are never candidates for either. Called under
// d.mu from begin.
func (d *spawnDedupe) prune() {
	now := d.timeNow()
	for id, flight := range d.entries {
		if !flight.finishedAt.IsZero() && !now.Before(flight.finishedAt.Add(spawnDedupeTTL)) {
			delete(d.entries, id)
		}
	}
	for len(d.entries) >= spawnDedupeMax {
		oldestID := ""
		var oldest time.Time
		for id, flight := range d.entries {
			if flight.finishedAt.IsZero() {
				continue
			}
			if oldestID == "" || flight.finishedAt.Before(oldest) {
				oldestID, oldest = id, flight.finishedAt
			}
		}
		if oldestID == "" {
			// Everything is still running. Concurrency is holding the map above
			// the cap, not accumulation, and it drains as those spawns finish.
			return
		}
		delete(d.entries, oldestID)
	}
}

// finish publishes result to every joiner. A failure is forgotten immediately
// instead of remembered: nothing was created, so a retry should genuinely
// re-run — caching a transient tmux failure for ten minutes would leave the user
// unable to retry a spawn that would now work. Joiners already holding the
// flight still get the failure, so a concurrent pair still spawns once.
func (d *spawnDedupe) finish(id string, flight *spawnFlight, result actionResult) {
	d.mu.Lock()
	flight.result = result
	flight.finishedAt = d.timeNow()
	if !result.OK && d.entries[id] == flight {
		delete(d.entries, id)
	}
	d.mu.Unlock()
	close(flight.done)
}

// validSpawnRequestID reports whether id is an acceptable idempotency key:
// 8 to 128 characters of [A-Za-z0-9_-]. It becomes a map key held in memory for
// ten minutes and reaches nothing else; bounding its length and character set is
// what keeps it that way.
func validSpawnRequestID(id string) bool {
	if len(id) < 8 || len(id) > 128 {
		return false
	}
	for i := 0; i < len(id); i++ {
		switch c := id[i]; {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '_', c == '-':
		default:
			return false
		}
	}
	return true
}

type server struct {
	token string
	host  string
	// hostSnapshot returns this host's latest resource usage; nil yields an
	// empty HostUsage so old clients and tests without a hub still get 200.
	hostSnapshot func() HostUsage
	// codexUsageSnapshot returns this host's OpenAI Codex account usage. nil (no
	// hub) or a nil return (no fetch yet, or no Codex auth) omits the
	// "codex_usage" key — the account email rides in the snapshot itself.
	codexUsageSnapshot func() *CodexAccountUsage
	// grokUsageSnapshot returns this host's xAI Grok account usage. nil (no hub)
	// or a nil return (no fetch yet, or no Grok auth) omits the "grok_usage" key.
	// Rides /sessions like Codex — not GET /usage (Anthropic identity only).
	grokUsageSnapshot func() *GrokAccountUsage
	// vertexSpendSnapshot returns this host's Vertex Claude spend rows
	// (vertexSpendHub.snapshot). nil (no hub) or an empty return (feature off)
	// omits the "vertex_spend" key. Rides /sessions like Codex and Grok.
	vertexSpendSnapshot func() []VertexSpend
	// numbers backs GET /usage/numbers (usage_numbers.go): one long-lived
	// source, so its single-flight lock, refresh clock and fetcher memory span
	// requests. nil answers 503; tests inject their own.
	numbers *usageNumbersSource
	// previewLoader is the preview backend; nil means LoadPreview. Tests inject
	// a stub to assert bounds and header wiring without touching tmux.
	previewLoader func(int, PreviewLimits) (PreviewResult, error)

	// collect/terminate are injectable seams for tests; nil in production,
	// where they fall back to CollectLocal / KillSession.
	collect   func() ([]Session, error)
	terminate func(Session) error
	// removeTree removes a worktree checkout; nil falls back to RemoveWorktree,
	// so tests exercise the handler without a real git repo.
	removeTree func(string) error
	// spawn creates a new tmux session; nil falls back to SpawnNew. Same seam
	// pattern as the three above, and the only way the request_id dedupe's
	// concurrency can be tested without really starting tmux.
	spawn func(cwd, name, command, suffix string) (string, error)
	// setGroup records a spawn's requested group once the new session appears,
	// returning a warning or ""; nil falls back to setGroupAfterSpawn against
	// s.flags. Needed as a seam for the same reason spawn is: without it a
	// handler test would poll this machine's real session files for a tmux
	// name that will never show up, until the timeout.
	setGroup func(tname string, group int) string
	// groupGo runs that assignment. nil starts a real goroutine, which is the
	// only thing production wants: the wait for a session to appear must never
	// hold the response or the request_id slot. Tests set it to run inline, so
	// an assertion about the group never has to chase a goroutine.
	groupGo func(func())
	// switchAcct makes a named snapshot this host's active account for the
	// given tool (claude or grok); nil falls back to switchAccountTo.
	// Injectable for the same reason as the seams above, and more urgently:
	// without it a handler test would perform a real account switch against
	// the machine running `go test`.
	switchAcct func(tool, name string) (string, []string, error)
	// attest re-reads one PID's own session file; nil falls back to
	// readSessionByPID. Used for the last-moment identity check before a
	// destructive act, and separate from collect because it must be the cheapest
	// possible read — no tmux mapping, no transcript scan, nothing that would
	// reintroduce the staleness it exists to close.
	attest func(int) (Session, bool)
	// sendKeysFn is an injectable seam for tests; nil in production, where it
	// falls back to the package-level sendKeys (send_keys.go). Same pattern as
	// collect/terminate above.
	sendKeysFn func(Session, string) error
	// resizeFn is an injectable seam for tests; nil in production, where it
	// falls back to the package-level resizeSession (resize.go). Same pattern
	// as sendKeysFn above.
	resizeFn func(Session, int, int, bool) error

	// startAttach starts one terminal-attach client (see attach.go); nil falls
	// back to startTmuxAttach. The same seam pattern as spawn/terminate, and
	// needed for the same reason: without it every pump test — resize, readonly,
	// idle, disconnect — would need a real tmux server to run against.
	startAttach func(target string, readonly bool, size attachSize) (attachClient, error)
	// attachIdle overrides attachIdleTimeout; zero means the constant. Only
	// tests set it — thirty real minutes is not a thing a test can wait for.
	attachIdle time.Duration

	// attaches caps concurrent attaches, per session id and across the host.
	attaches attachLimiter

	// flags is this host's persisted per-session flag store — group assignment
	// and the disabled bit (see session_flags.go). Nil only in tests that
	// don't exercise it — Overlay on a nil pointer would panic, so callers
	// below guard for that case only where a test constructs a bare &server{}
	// without one; production always sets it in cmdServer.
	flags *FlagsStore

	// devices is the push registry; nil when this server was built without
	// notification support, in which case the /devices routes report 503 rather
	// than panicking.
	devices *DeviceStore

	// pusher sends one push to one device, for the on-demand test push only —
	// the notification fan-out has its own hub and does not go through here.
	// Nil when this host has no APNs key, which is the ordinary state of a host
	// nobody has configured push on, so the test route reports 503 rather than
	// failing a send. Tests inject a fake; nothing else does.
	pusher pushSender
	// hostID and bundleID are the two values a push needs beyond the device
	// itself: the collapse-id prefix and the APNs topic. Set alongside pusher,
	// empty without it.
	hostID   string
	bundleID string

	// pairing is the in-flight pairing offer, nil unless `pair` has armed one.
	// Guarded because arm and exchange arrive on different connections.
	pairingMu sync.Mutex
	pairing   *pairingCode

	sessionCache sessionCache
	previews     previewFlights

	// spawns dedupes POST /sessions/new by request_id.
	spawns spawnDedupe

	// paste is the remote-image-paste broker (see paste.go); pb() lazily
	// initializes it so both cmdServer and tests get a working broker.
	pasteOnce sync.Once
	paste     *pasteBroker

	// fleet backs the /fleet routes (fleet.go): seams plus the last good
	// state.json copy and the say rate limit.
	fleet fleetDeps

	// idle is the idle-event loop's seams and state (idle_events.go).
	idle idleDeps

	// clickup is the ClickUp ticket-event loop's seams (clickup_events.go).
	clickup clickupDeps

	// blocked is the permission-prompt event loop's seams (blocked_events.go).
	blocked blockedDeps

	// question is the decision-question event loop's seams (question_events.go).
	// Its state is guarded by idle.mu.
	question questionDeps

	// eventBatch is the sender the four event loops above share (event_batch.go).
	eventBatch eventBatchDeps

	// auto is the Claude auto-switch loop's seams and state (auto_switch.go).
	auto autoSwitchDeps

	// batches is the ticket batches' ledger and seams (batch_launch.go).
	batches batchDeps
}

func (s *server) authed(r *http.Request) bool {
	return subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+s.token)) == 1
}

func (s *server) collectLocalRaw() ([]Session, error) {
	if s.collect != nil {
		return s.collect()
	}
	return CollectLocal()
}

// collectLocal returns this host's live sessions, exactly as collected — it
// never carries the shared flags. Those are overlaid separately in the
// `sessions` HTTP handler from this host's FlagsStore, so collectLocal's
// result stays the same trusted-metadata source resolveLivePID and friends
// already use.
func (s *server) collectLocal() ([]Session, error) {
	return s.collectLocalRaw()
}

func (c *sessionCache) timeNow() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (s *server) cachedSessions() ([]Session, error) {
	cache := &s.sessionCache
	for {
		cache.mu.Lock()
		if cache.valid && cache.cachedGeneration == cache.generation && cache.timeNow().Before(cache.completedAt.Add(time.Second)) {
			sessions := cache.sessions
			cache.mu.Unlock()
			return sessions, nil
		}
		if flight := cache.flight; flight != nil {
			cache.mu.Unlock()
			<-flight.done

			cache.mu.Lock()
			err := flight.err
			currentGeneration := cache.generation
			flightGeneration := flight.generation
			cache.mu.Unlock()
			if err != nil && currentGeneration == flightGeneration {
				return nil, err
			}
			continue
		}

		flight := &sessionFlight{done: make(chan struct{})}
		cache.flight = flight
		cache.mu.Unlock()

		for {
			cache.mu.Lock()
			generation := cache.generation
			cache.mu.Unlock()

			sessions, err := s.collectLocal()
			completedAt := cache.timeNow()

			cache.mu.Lock()
			if cache.generation != generation {
				cache.mu.Unlock()
				continue
			}
			flight.err = err
			flight.generation = generation
			if err == nil {
				cache.sessions = sessions
				cache.completedAt = completedAt
				cache.cachedGeneration = generation
				cache.valid = true
			}
			cache.flight = nil
			close(flight.done)
			cache.mu.Unlock()
			return sessions, err
		}
	}
}

// sessionsStaleWait is how long GET /sessions waits for a fresh collection
// before it answers with the last good one. It must stay well under the
// client's 5s timeout (FetchRemote): past that the host reads as unreachable.
// A var so tests can shorten it.
var sessionsStaleWait = 2 * time.Second

// sessionsStaleMax is the oldest list GET /sessions may still answer with. Past
// it the request waits, so a collection that is wedged for good shows up as
// unreachable instead of as a frozen list.
const sessionsStaleMax = 60 * time.Second

// recentSessions returns the cached list if it is at most sessionsStaleMax old.
// invalidateSessions drops the list, so a killed or migrated row never comes
// back through here.
func (c *sessionCache) recentSessions() ([]Session, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.valid || c.timeNow().Sub(c.completedAt) > sessionsStaleMax {
		return nil, false
	}
	return c.sessions, true
}

// sessionsOrRecent is cachedSessions for a display-only reader: when the
// refresh is slow or fails (an overloaded host), it answers with the last good
// list while the refresh carries on for the next poll. Callers that act on the
// list keep using cachedSessions.
func (s *server) sessionsOrRecent() ([]Session, error) {
	cache := &s.sessionCache
	if _, ok := cache.recentSessions(); !ok {
		return s.cachedSessions()
	}
	type result struct {
		sessions []Session
		err      error
	}
	done := make(chan result, 1)
	go func() {
		sessions, err := s.cachedSessions()
		done <- result{sessions, err}
	}()
	timer := time.NewTimer(sessionsStaleWait)
	defer timer.Stop()
	select {
	case r := <-done:
		if r.err != nil {
			if recent, ok := cache.recentSessions(); ok {
				return recent, nil
			}
		}
		return r.sessions, r.err
	case <-timer.C:
		// Read again: the list may have been invalidated or aged out meanwhile.
		if recent, ok := cache.recentSessions(); ok {
			return recent, nil
		}
		r := <-done
		return r.sessions, r.err
	}
}

func (s *server) invalidateSessions() {
	cache := &s.sessionCache
	cache.mu.Lock()
	cache.generation++
	cache.sessions = nil
	cache.completedAt = time.Time{}
	cache.valid = false
	cache.mu.Unlock()
}

func (s *server) terminateSession(target Session) error {
	if s.terminate != nil {
		return s.terminate(target)
	}
	return KillSession(target)
}

func (s *server) removeWorktreeAt(path string) error {
	if s.removeTree != nil {
		return s.removeTree(path)
	}
	return RemoveWorktree(path)
}

func (s *server) spawnNew(cwd, name, command, suffix string) (string, error) {
	if s.spawn != nil {
		return s.spawn(cwd, name, command, suffix)
	}
	return SpawnNewWithSuffix(cwd, name, command, suffix)
}

// groupSpawned starts a spawn's requested group assignment and returns the
// warning to put on the success response — which is only ever the one failure
// knowable without waiting, since the assignment itself runs in the
// background.
//
// It has to. Resolving the new session takes seconds (spawnGroupTimeout allows
// 15), and this runs inside the request_id single-flight: waiting for it would
// hold the response toward remoteRequest's 30s ceiling and keep the dedupe
// slot occupied long past the point the spawn's outcome is known, which is
// exactly what "publication goes through a defer … the moment the outcome is
// known" exists to prevent. A client that gives up and retries builds a fresh
// request_id, so a response held too long is not a slow spawn — it is a second
// one.
//
// The price is that a background failure cannot ride the response; it goes to
// this host's log instead, since nothing else will ever mention it. The badge
// is best effort and the session is not: that trade is the whole design.
// group 0 (nothing asked for) is answered here rather than in the seam, so an
// injected setGroup only ever sees a request that was actually made.
func (s *server) groupSpawned(tname string, group int) string {
	if group == 0 {
		return ""
	}
	assign := s.setGroup
	if assign == nil {
		if s.flags == nil {
			// Knowable right now, with nothing to wait for: this host has
			// nowhere to persist a badge, so say so on the response while
			// there is still a response to say it on.
			return spawnGroupNotSavedWarning
		}
		assign = func(t string, g int) string { return setGroupAfterSpawn(s.flags, t, g) }
	}
	run := s.groupGo
	if run == nil {
		run = func(f func()) { go f() }
	}
	run(func() {
		if warn := assign(tname, group); warn != "" {
			fmt.Fprintf(os.Stderr, "claude-sessions: %s (tmux session %q, group %d)\n", warn, tname, group)
		}
	})
	return ""
}

// spawnSuffix derives the tmux name suffix for a request_id, so the same id
// always names the same session.
//
// That matters when a partial spawn's cleanup fails: the ledger deliberately
// forgets failures so a retry re-runs, and with a random suffix the retry would
// build a second session beside the orphan. Derived, it collides with the
// survivor and tmux refuses — an error the user sees instead of a duplicate they
// do not. "" (no request_id, so no idempotency asked for) keeps the random slug.
func spawnSuffix(requestID string) string {
	if requestID == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(requestID))
	return hex.EncodeToString(sum[:])[:6]
}

func (s *server) switchAccountTo(tool, name string) (string, []string, error) {
	if s.switchAcct != nil {
		return s.switchAcct(tool, name)
	}
	switch tool {
	case accountToolGrok:
		return switchGrokAccount(name)
	case accountToolClaude:
		return switchAccount(name)
	default:
		return "", nil, fmt.Errorf("tool is required (claude or grok)")
	}
}

// switchClaudeUnlessVertex is switchAccountTo for claude through
// switchAccountUnlessVertex (the auto-switch loop's path); the switchAcct
// seam stands in for both.
func (s *server) switchClaudeUnlessVertex(name string) (string, []string, error) {
	if s.switchAcct != nil {
		return s.switchAcct(accountToolClaude, name)
	}
	return switchAccountUnlessVertex(name)
}

// attestSession re-reads the one file that establishes identity for pid,
// picking the store the row's own tool names. Claude's per-pid session file is
// behind the s.attest seam; grok's registry is behind grokSessionLookup
// (grok.go), which is a package var for the same reason — neither leg may be
// asked to touch a real home directory from a handler test.
func (s *server) attestSession(pid int, tool string) (Session, bool) {
	if tool == toolGrok {
		return grokSessionLookup(pid)
	}
	if s.attest != nil {
		return s.attest(pid)
	}
	return readSessionByPID(pid)
}

// reattest re-checks the PID/session-id binding immediately before a
// destructive act, and returns a refusal if anything has moved.
//
// resolveLivePID compares against s.collectLocal(), which walks every session
// file, maps tmux panes, resolves git roots and scans transcripts for cost and
// agent counts. That is real I/O, and the answer it returns describes the world
// as it was when the walk started. Between there and the syscall a pane can be
// recycled and hand the PID to someone else — so the guard is re-run against
// the one file that actually establishes identity, as late as possible. The
// residual window is then the syscall itself rather than the whole pipeline.
//
// Only when the client named a session: with no precondition there is nothing
// to attest against, and the unconditional path must not acquire a new way to
// fail.
// tool names the store that owns the row — it comes from the server's own
// freshly collected list (resolveLivePID), never from the request body, so a
// client cannot steer which file is consulted.
func (s *server) reattest(pid int, wantSession, tool string) *actionResult {
	if wantSession == "" {
		return nil
	}
	sess, ok := s.attestSession(pid, tool)
	if !ok {
		return &actionResult{
			Error: fmt.Sprintf("PID %d is not a live %s session", pid, sessionToolLabel(tool)),
			Code:  codeNotLive,
		}
	}
	if sess.SessionID != wantSession {
		return &actionResult{
			Error: fmt.Sprintf("PID %d is a different session now", pid),
			Code:  codeSessionMismatch,
		}
	}
	return nil
}

// resolveLivePID finds this host's own row for pid and checks it against an
// optional client-supplied session id. On success it returns the row plus the
// whole collected list (kill needs it to decide the worktree); on refusal it
// returns the envelope to write and nothing has been touched.
//
// The comparison target is always the server's freshly collected list, never
// anything the client asserted about the target — the same rule the kill handler
// has always followed, extended rather than weakened.
func (s *server) resolveLivePID(pid int, wantSession string) (*Session, []Session, *actionResult) {
	sessions, err := s.collectLocal()
	if err != nil {
		return nil, nil, &actionResult{Error: err.Error()}
	}
	for i := range sessions {
		if sessions[i].PID != pid {
			continue
		}
		target := &sessions[i]
		// A phone acts on a list it may have polled minutes ago, and a recycled
		// pane hands that PID to a different session. Refuse rather than act on
		// the wrong one. The refusal deliberately does not name what is there
		// now: the client learns its target is gone, not who replaced it.
		if wantSession != "" && target.SessionID != wantSession {
			return nil, nil, &actionResult{
				Error: fmt.Sprintf("PID %d is a different session now", pid),
				Code:  codeSessionMismatch,
			}
		}
		return target, sessions, nil
	}
	// No row resolved, so no tool is known — the message stays tool-neutral
	// rather than naming Claude and misdescribing a grok pid the collector
	// simply did not list.
	return nil, nil, &actionResult{
		Error: fmt.Sprintf("PID %d is not a live session", pid),
		Code:  codeNotLive,
	}
}

func writeJSON(w http.ResponseWriter, code int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(data)
}

// apiSchema is the version of the GET /sessions payload. Bump it only when the
// shape changes in a way an older client cannot read past — adding an optional
// field is not that. A client that sees no "api" object at all is talking to a
// server from before this handshake existed and treats it as schema 1.
const apiSchema = 2

// capabilities is the single place naming what this host can be asked to do.
// It is a wire contract clients gate their UI on, so a name here is permanent
// once shipped: add, never rename or reorder.
//
// A name may be appended only by the change that lands the route serving it —
// never ahead of it. Advertising a capability this build cannot serve inverts
// the point of the handshake: the client enables a control that meets a 404
// instead of the graceful "host needs an update" this exists to give it, and
// because the names are permanent, a host running that binary keeps making the
// false promise for as long as it is deployed. A planned endpoint is not a
// capability until its handler answers.
//
// Returns a fresh slice per call: the caller must not be able to edit what the
// next response says.
func capabilities() []string {
	return []string{
		// Shipped in phase B, enforced today.
		"kill",
		"migrate",
		"spawn",
		"resume",
		"worktree-remove",
		// GET /sessions/{pid}/preview takes ?offset=N — page back through pane
		// scrollback or transcript history instead of only reading the tail.
		"preview-range",
		// GET /sessions/{pid}/attach upgrades to a WebSocket carrying a live
		// terminal: raw PTY bytes as binary frames, JSON resize as text frames.
		"attach",
		// POST /sessions/{pid}/flags sets a session's group (1-9, 0 clears)
		// and disabled bit, and GET /sessions carries both back per row —
		// per-host shared state, so the desktop and every phone see the same
		// badges.
		"flags",
		// POST /devices/{token}/test sends one test push to one registered
		// device and reports Apple's own reason for a failure. Gated because
		// its 404 already means "this host has no such token" — without the
		// capability a client could not tell that apart from an old host with
		// no such route, which is the one distinction the button depends on.
		"test-push",
	}
}

// apiInfo is the handshake object every GET /sessions carries.
type apiInfo struct {
	Schema       int      `json:"schema"`
	Capabilities []string `json:"capabilities"`
}

func (s *server) sessions(w http.ResponseWriter, r *http.Request) {
	if !s.authed(r) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	sessions, err := s.sessionsOrRecent()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// Copy before overlaying: sessions is the shared cache slice, and another
	// concurrent request encoding it must never see a partially-overlaid row.
	sessions = append([]Session(nil), sessions...)
	if s.flags != nil {
		s.flags.Overlay(sessions)
	}
	s.overlayTickets(sessions)
	hostUsage := HostUsage{}
	if s.hostSnapshot != nil {
		hostUsage = s.hostSnapshot()
	}
	resp := map[string]any{
		"hostname": s.host,
		"ts":       time.Now().Unix(),
		// Uncached on purpose: LoadHostID reads the host-id file per call, so an
		// identity change is visible on the next poll without a restart.
		"host_id": LoadHostID(),
		// Unconditional, and never omitempty: absence is itself the signal that
		// this host predates the handshake, so an empty capability list and a
		// missing "api" object must stay distinguishable.
		"api":       apiInfo{Schema: apiSchema, Capabilities: capabilities()},
		"hostUsage": hostUsage,
		"sessions":  sessions,
	}
	// "codex_usage" / "grok_usage" are optional: present only once this host's
	// poller has a snapshot. Omitted when absent — older clients ignore them and
	// they never null out the response. The Anthropic account's own limits used
	// to ride here too ("usage", "knownAccounts", "activeSnapshotName"); they
	// moved to GET /usage, which reports identity only and never calls Anthropic.
	// Grok stays on /sessions (like Codex) rather than /usage — /usage is the
	// Anthropic identity surface, not a multi-provider usage bus.
	if s.codexUsageSnapshot != nil {
		if u := s.codexUsageSnapshot(); u != nil {
			resp["codex_usage"] = u
		}
	}
	if s.grokUsageSnapshot != nil {
		if u := s.grokUsageSnapshot(); u != nil {
			resp["grok_usage"] = u
		}
	}
	if s.vertexSpendSnapshot != nil {
		if v := s.vertexSpendSnapshot(); len(v) > 0 {
			resp["vertex_spend"] = v
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// usageResponse is GET /usage's body, and the type the client decodes it into
// (see FetchRemoteUsage). Every field is optional: a host with no snapshots
// reports only its live account.
type usageResponse struct {
	Usage                  *AccountUsage       `json:"usage,omitempty"`
	KnownAccounts          []KnownAccountUsage `json:"knownAccounts,omitempty"`
	ActiveSnapshotName     string              `json:"activeSnapshotName,omitempty"`
	GrokKnownAccounts      []KnownAccountUsage `json:"grokKnownAccounts,omitempty"` // Name + Account only, Info nil
	GrokActiveSnapshotName string              `json:"grokActiveSnapshotName,omitempty"`
	// GrokAccount is the live Grok login's email. Identity only — no billing.
	// Mirrors Usage.Account for Claude so `account grok list --server` and the
	// remote picker can label the active snapshot. Empty when no grok login.
	GrokAccount string `json:"grokAccount,omitempty"`
	// ClaudeProvider is "vertex" or "bedrock" when this host's Claude Code
	// bills through that API, not the live account (claudeProvider); "" (and
	// absent from older servers) is the subscription. ClaudeProviderProject
	// is the Vertex project.
	ClaudeProvider        string `json:"claude_provider,omitempty"`
	ClaudeProviderProject string `json:"claude_provider_project,omitempty"`
}

// usage handles GET /usage: this host's account identity — which accounts it
// is logged into or holds a claude-switch credential snapshot for, and which
// one is live — with no rate-limit numbers attached.
//
// It never calls Anthropic. That used to be its other half: the live
// account's and every known account's percentages, fetched here on a remote
// caller's behalf and cached briefly (see the removed usageCache). Multiple
// hosts routinely hold a credential snapshot for the *same* account, so a
// client polling every configured server multiplied the round trips against
// one shared per-token budget — exactly the 429 pressure a single machine
// polling its own account already has to live with. The fix is narrower than
// caching harder: a host now only ever spends its own account's budget when
// something is asking *it* directly (the local TUI/CLI's own UsageHub /
// KnownAccountsHub, which fetch straight from Anthropic and never touch this
// endpoint). A remote caller gets the free half only — who the accounts are —
// which is what the Ctrl+W switch picker and `account list` need and all they
// need; every Info field below is always nil.
func (s *server) usage(w http.ResponseWriter, r *http.Request) {
	if !s.authed(r) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	liveEmail := loadAccountEmail()
	names, _ := snapshotAccountNames()
	known := make([]KnownAccountUsage, 0, len(names))
	activeName := ""
	for _, name := range names {
		email := snapshotAccountEmail(name)
		if emailMatchesLive(email, liveEmail) {
			// Same rule as allKnownAccounts: every snapshot standing for the live
			// account is left out of the list (it is reported through Usage
			// instead), and the first one names the active snapshot.
			if activeName == "" {
				activeName = name
			}
			continue
		}
		known = append(known, KnownAccountUsage{Name: name, Account: email})
	}

	resp := usageResponse{ActiveSnapshotName: activeName}
	resp.ClaudeProvider, resp.ClaudeProviderProject = claudeProvider()
	// The Vertex switch target rides after the accounts, marked Provider, when
	// the host bills through Vertex or holds its saved settings.
	if e := vertexAccountEntry(resp.ClaudeProvider, resp.ClaudeProviderProject); e != nil {
		known = append(known, *e)
	}
	resp.KnownAccounts = known
	// The live account's email is free, so it is reported even with no numbers
	// — it is what labels this host's heading in the client's table.
	if liveEmail != "" {
		resp.Usage = &AccountUsage{Account: liveEmail}
	}

	grokLive := liveGrokEmail()
	grokNames, _ := grokSnapshotNames()
	grokKnown := make([]KnownAccountUsage, 0, len(grokNames))
	grokActive := ""
	for _, name := range grokNames {
		email := grokSnapshotEmail(name)
		if emailMatchesLive(email, grokLive) {
			if grokActive == "" {
				grokActive = name
			}
			continue
		}
		grokKnown = append(grokKnown, KnownAccountUsage{Name: name, Account: email})
	}
	resp.GrokKnownAccounts = grokKnown
	resp.GrokActiveSnapshotName = grokActive
	if grokLive != "" {
		resp.GrokAccount = grokLive
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *server) cwdSuggestions(w http.ResponseWriter, r *http.Request) {
	if !s.authed(r) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	home, _ := os.UserHomeDir()
	writeJSON(w, http.StatusOK, struct {
		Home        string          `json:"home"`
		Suggestions []cwdSuggestion `json:"suggestions"`
	}{Home: home, Suggestions: collectCwdSuggestions()})
}

// presets lists this host's configured command presets, command text included.
//
// That is a deliberate change of stance: this endpoint used to ship names only,
// on the argument that command text is local shell input a remote client has no
// business seeing. The new-session picker needed the real text to show what a
// preset will actually run, and the exposure is bounded by two facts — the
// endpoint sits behind the same bearer that already grants kill and spawn on
// this machine, and the text is display-only: spawn matches a *name* against
// this server's own allowlist and never accepts raw command text back.
func (s *server) presets(w http.ResponseWriter, r *http.Request) {
	if !s.authed(r) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	presets, err := LoadCommandPresets()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Presets []CommandPreset `json:"presets"`
	}{Presets: presets})
}

// resumable returns this host's resumable (past, ended) sessions, collected
// in-process — the same primitive the local TUI path uses.
func (s *server) resumable(w http.ResponseWriter, r *http.Request) {
	if !s.authed(r) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Sessions []ResumableSession `json:"sessions"`
	}{Sessions: CollectResumable()})
}

// resume spawns `claude --resume <id>` or `grok --resume <id>` in a fresh tmux
// session for the given session id + cwd. Empty tool is Claude (old clients).
// A session that's already live is refused with 409; validation and the spawn
// go through ResumeSession / ResumeGrokSession.
func (s *server) resume(w http.ResponseWriter, r *http.Request) {
	if !s.authed(r) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	var body struct {
		SessionID string `json:"session_id"`
		CWD       string `json:"cwd"`
		Tool      string `json:"tool"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	if body.SessionID == "" {
		http.Error(w, "session_id required", http.StatusBadRequest)
		return
	}
	var (
		tname string
		err   error
	)
	switch body.Tool {
	case toolGrok:
		tname, err = ResumeGrokSession(body.SessionID, body.CWD)
	case "":
		tname, err = ResumeSession(body.SessionID, body.CWD)
	default:
		http.Error(w, "bad tool", http.StatusBadRequest)
		return
	}
	if err != nil {
		if errors.Is(err, errResumeSessionLive) {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		writeJSON(w, http.StatusOK, actionResult{Error: err.Error()})
		return
	}
	s.invalidateSessions()
	writeJSON(w, http.StatusOK, actionResult{OK: true, Tmux: tname})
}

func (s *server) preview(w http.ResponseWriter, r *http.Request) {
	if !s.authed(r) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	pid, err := strconv.Atoi(r.PathValue("pid"))
	if err != nil {
		http.Error(w, "bad pid", http.StatusBadRequest)
		return
	}
	limits, err := previewLimitsFromRequest(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	load := s.previewLoader
	if load == nil {
		load = LoadPreview
	}
	result, err := s.previews.do(r.Context(), previewKey{pid, limits}, func() (PreviewResult, error) {
		return load(pid, limits)
	})
	if err != nil {
		if r.Context().Err() != nil {
			return // the client is gone; nobody reads an answer
		}
		if errors.Is(err, errSessionEnded) {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Claude-Sessions-Preview-Source", result.Source)
	w.Header().Set("X-Claude-Sessions-Preview-Label", result.Label)
	// How many lines this body holds, counted by the server's own rule
	// (previewLines: a trailing newline ends the last line rather than opening
	// an empty one). A client pages by adding the lines it RECEIVED, so without
	// this it has to reimplement that rule and keep it in step forever, and
	// being one out does not read as a bug — it reads as a gap or a repeat in
	// the history the user is scrolling.
	//
	// Set unconditionally, "0" included: absence has to keep meaning "this host
	// predates the header", the same distinction the "api" object is emitted
	// empty rather than omitted to preserve.
	w.Header().Set("X-Claude-Sessions-Preview-Lines",
		strconv.Itoa(countPreviewLines(result.Content)))
	_, _ = w.Write([]byte(result.Content))
}

type transcriptTailResponse struct {
	Turns      []transcriptTurn `json:"turns"`
	ModifiedAt time.Time        `json:"modifiedAt"`
	Size       int64            `json:"size"`
}

// transcriptTail serves the raw last-n user/assistant turns of a session's
// transcript, for the info dialog's remote conversation pipeline.
// Summarization never happens here — only on the client, so remote hosts
// never need `claude`/`cu` installed and never spend their own tokens.
func (s *server) transcriptTail(w http.ResponseWriter, r *http.Request) {
	if !s.authed(r) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	sessionID := r.URL.Query().Get("session_id")
	if !resumeSessionIDRe.MatchString(sessionID) {
		http.Error(w, "bad session_id", http.StatusBadRequest)
		return
	}
	n := conversationTailTurns
	if v := r.URL.Query().Get("n"); v != "" {
		parsed, err := strconv.Atoi(v)
		if err != nil || parsed < 1 || parsed > 10 {
			http.Error(w, "bad n value: "+v, http.StatusBadRequest)
			return
		}
		n = parsed
	}
	home, err := os.UserHomeDir()
	if err != nil {
		http.Error(w, "no home dir", http.StatusInternalServerError)
		return
	}
	path := findTranscript(home, sessionID)
	if path == "" {
		http.Error(w, "transcript not found", http.StatusNotFound)
		return
	}
	st, err := os.Stat(path)
	if err != nil {
		http.Error(w, "transcript not found", http.StatusNotFound)
		return
	}
	turns, err := extractConversationTail(path, n)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	truncated := make([]transcriptTurn, len(turns))
	for i, t := range turns {
		t.Text = truncBytesHead(t.Text, conversationTurnCap)
		truncated[i] = t
	}
	writeJSON(w, http.StatusOK, transcriptTailResponse{
		Turns:      truncated,
		ModifiedAt: st.ModTime(),
		Size:       st.Size(),
	})
}

// maxPreviewOffset caps how far back a single request may page. Nothing keeps
// this much scrollback, so a larger number is a client bug, not a deep scroll.
const maxPreviewOffset = 1_000_000

// previewLimitsFromRequest reads optional lines/bytes/offset query params,
// defaulting to DefaultPreviewLimits. Values are accepted only within 1..2000
// lines, 1024..524288 bytes and 0..maxPreviewOffset lines of offset; anything
// else (non-numeric, negative, out of range) is an error the handler turns into
// 400.
//
// offset is the paging param behind the "preview-range" capability: how many
// lines to skip from the newest end before lines/bytes apply. It composes with
// them rather than replacing them — lines still sizes the page, bytes still
// caps it — and an absent or zero offset is the exact request every client sent
// before paging existed.
func previewLimitsFromRequest(r *http.Request) (PreviewLimits, error) {
	limits := DefaultPreviewLimits()
	q := r.URL.Query()
	if v := q.Get("lines"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 2000 {
			return PreviewLimits{}, fmt.Errorf("bad lines value: %s", v)
		}
		limits.MaxLines = n
	}
	if v := q.Get("bytes"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1024 || n > 524288 {
			return PreviewLimits{}, fmt.Errorf("bad bytes value: %s", v)
		}
		limits.MaxBytes = n
	}
	if v := q.Get("offset"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > maxPreviewOffset {
			return PreviewLimits{}, fmt.Errorf("bad offset value: %s", v)
		}
		limits.Offset = n
	}
	return limits, nil
}

func (s *server) tmuxInfo(w http.ResponseWriter, r *http.Request) {
	if !s.authed(r) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	pid, err := strconv.Atoi(r.PathValue("pid"))
	if err != nil {
		http.Error(w, "bad pid", http.StatusBadRequest)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":   true,
		"tmux": tmuxSessionForPID(pid),
	})
}

func (s *server) kill(w http.ResponseWriter, r *http.Request) {
	if !s.authed(r) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	pid, err := strconv.Atoi(r.PathValue("pid"))
	if err != nil {
		http.Error(w, "bad pid", http.StatusBadRequest)
		return
	}
	// session_id is an optional precondition, checked below against the row the
	// server resolves for itself. Absent means today's behaviour: kill whatever
	// is at this PID.
	wantSession, err := sessionIDPrecondition(w, r)
	if err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	// Trust only server-collected metadata: resolve the PID against this host's
	// own sessions and terminate that full row. The request body carries no
	// tmux metadata — the client cannot steer which target we signal, and the
	// session id it may supply can only ever narrow the target, never widen it.
	target, sessions, refusal := s.resolveLivePID(pid, wantSession)
	if refusal != nil {
		writeJSON(w, http.StatusOK, *refusal)
		return
	}
	// Whether this kill empties a worktree is decided here, from the same
	// server-collected list: the client never gets to assert it. It is decided
	// after the precondition, so a refused kill never invites the client to
	// remove a worktree that is still in use.
	worktree := worktreeCleanupTarget(*target, sessions)
	// Last thing before the signal: confirm the PID still holds the session the
	// client named. Everything above ran against a snapshot that cost real I/O
	// to build.
	if refusal := s.reattest(pid, wantSession, target.Tool); refusal != nil {
		writeJSON(w, http.StatusOK, *refusal)
		return
	}
	// The row handed to terminateSession stays the enriched one: its tmux
	// metadata is what lets KillSession kill the whole pane group by name rather
	// than signalling a bare PID, and the attestation above is what confirms that
	// row still describes what lives at this PID.
	if err := s.terminateSession(*target); err != nil {
		writeJSON(w, http.StatusOK, actionResult{Error: err.Error()})
		return
	}
	s.invalidateSessions()
	result := actionResult{OK: true}
	if worktree != "" {
		result.Worktree = &worktreeInfo{Path: worktree, Name: filepath.Base(worktree)}
	}
	writeJSON(w, http.StatusOK, result)
}

// sendKeysHandler handles POST /sessions/{pid}/send-keys: send text as
// literal keystrokes plus Enter into pid's tmux pane. session_id is required
// (sendKeysBody), then resolved the same way kill resolves its target
// (s.resolveLivePID, server.go:739) so the pane address is current, not
// whatever the client's inspector snapshot last saw.
func (s *server) sendKeysHandler(w http.ResponseWriter, r *http.Request) {
	if !s.authed(r) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	pid, err := strconv.Atoi(r.PathValue("pid"))
	if err != nil {
		http.Error(w, "bad pid", http.StatusBadRequest)
		return
	}
	sessionID, text, err := sendKeysBody(w, r)
	if err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	target, _, refusal := s.resolveLivePID(pid, sessionID)
	if refusal != nil {
		writeJSON(w, http.StatusOK, *refusal)
		return
	}
	fn := s.sendKeysFn
	if fn == nil {
		fn = sendKeys
	}
	if err := fn(*target, text); err != nil {
		writeJSON(w, http.StatusOK, actionResult{Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, actionResult{OK: true})
}

// resizeHandler handles POST /sessions/{pid}/resize: resizes (revert=false)
// or un-pins (revert=true) pid's tmux window to match the inspector viewer's
// terminal. session_id is required (resizeBody), then resolved the same way
// send-keys resolves its target (s.resolveLivePID, server.go:739) — a
// best-effort display enhancement, not a destructive action, so no extra
// reattest beyond the single fresh resolveLivePID check.
func (s *server) resizeHandler(w http.ResponseWriter, r *http.Request) {
	if !s.authed(r) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	pid, err := strconv.Atoi(r.PathValue("pid"))
	if err != nil {
		http.Error(w, "bad pid", http.StatusBadRequest)
		return
	}
	sessionID, cols, rows, revert, err := resizeBody(w, r)
	if err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	target, _, refusal := s.resolveLivePID(pid, sessionID)
	if refusal != nil {
		writeJSON(w, http.StatusOK, *refusal)
		return
	}
	fn := s.resizeFn
	if fn == nil {
		fn = resizeSession
	}
	if err := fn(*target, cols, rows, revert); err != nil {
		writeJSON(w, http.StatusOK, actionResult{Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, actionResult{OK: true})
}

// removeWorktree handles POST /worktree/remove. The path arrives from a client,
// so it is validated (absolute, clean, worktree-shaped, a real git worktree)
// before anything touches disk, and re-checked against the live session list so
// a session started since the kill blocks the removal.
func (s *server) removeWorktree(w http.ResponseWriter, r *http.Request) {
	if !s.authed(r) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	var req struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad request body", http.StatusBadRequest)
		return
	}
	if err := validateWorktreePath(req.Path); err != nil {
		writeJSON(w, http.StatusOK, actionResult{Error: err.Error()})
		return
	}
	sessions, err := s.collectLocal()
	if err != nil {
		writeJSON(w, http.StatusOK, actionResult{Error: err.Error()})
		return
	}
	for _, sess := range sessions {
		if worktreeRoot(sess.CWD) == req.Path {
			writeJSON(w, http.StatusOK, actionResult{
				Error: fmt.Sprintf("worktree still in use by PID %d", sess.PID),
			})
			return
		}
	}
	if err := s.removeWorktreeAt(req.Path); err != nil {
		writeJSON(w, http.StatusOK, actionResult{Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, actionResult{OK: true})
}

// accountSwitch handles POST /account/switch: make one of this host's
// claude-switch snapshots the active Claude Code account, or (claude, name
// "vertex") switch the host to Vertex (switchToVertexLocked).
//
// No session_id-style precondition, and none is needed. This endpoint is not
// scoped to a session — it acts on host identity — and switchAccount is already
// idempotent in the strongest sense: naming the account that is already active
// returns without touching a single file, so a duplicated request cannot
// overwrite a live token with a stale snapshot. A request naming an unknown
// snapshot touches nothing either; validation is the first thing switchAccount
// does.
func (s *server) accountSwitch(w http.ResponseWriter, r *http.Request) {
	if !s.authed(r) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	var req struct {
		Tool string `json:"tool"`
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad request body", http.StatusBadRequest)
		return
	}
	if req.Tool != accountToolClaude && req.Tool != accountToolGrok {
		writeJSON(w, http.StatusBadRequest, accountSwitchResult{
			Code:    codeBadTool,
			Message: "tool is required (claude or grok)",
		})
		return
	}
	if req.Name == "" {
		writeJSON(w, http.StatusBadRequest, accountSwitchResult{
			Code:    codeUnknownAccount,
			Message: "name is required",
		})
		return
	}
	email, warnings, err := s.switchAccountTo(req.Tool, req.Name)
	if err != nil {
		if errors.Is(err, errUnknownAccount) {
			writeJSON(w, http.StatusBadRequest, accountSwitchResult{
				Code:    codeUnknownAccount,
				Message: err.Error(),
			})
			return
		}
		if errors.Is(err, errNoVertexSnapshot) {
			writeJSON(w, http.StatusBadRequest, accountSwitchResult{
				Code:    codeNoVertexSnapshot,
				Message: err.Error(),
			})
			return
		}
		if errors.Is(err, errGcloudNotReady) {
			writeJSON(w, http.StatusInternalServerError, accountSwitchResult{
				Code:    codeGcloudNotReady,
				Message: err.Error(),
			})
			return
		}
		writeJSON(w, http.StatusInternalServerError, accountSwitchResult{
			Code:    codeSwitchFailed,
			Message: err.Error(),
		})
		return
	}
	// Nothing to invalidate afterwards. Which account is live, and under which
	// snapshot name, is resolved from disk on every GET /usage call, so the next
	// one already describes the switch — there is no poller left holding a
	// pre-switch answer. Only the percentages are cached, and they are keyed by
	// account email, so the switch cannot make any of them describe the wrong
	// account either.
	writeJSON(w, http.StatusOK, accountSwitchResult{OK: true, Account: email, Warnings: warnings})
}

func (s *server) migrate(w http.ResponseWriter, r *http.Request) {
	if !s.authed(r) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	pid, err := strconv.Atoi(r.PathValue("pid"))
	if err != nil {
		http.Error(w, "bad pid", http.StatusBadRequest)
		return
	}
	wantSession, err := sessionIDPrecondition(w, r)
	if err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	// Only collect when a session id was supplied, so the desktop's migrate
	// costs exactly what it always did and this change is provably a no-op for
	// it. When the client does name a session, resolve through collectLocal
	// rather than readSessionByPID: it is the same trusted source kill uses, and
	// it goes through the s.collect seam, which is the only reason this is
	// testable without real session files on disk.
	//
	// MigrateLocal re-reads the session file itself, so a tiny window remains
	// between this check and that read. Closing it is not the point — the
	// precondition exists to stop a phone acting on ten-minute-old data, not to
	// make the migration a transaction.
	if wantSession != "" {
		if _, _, refusal := s.resolveLivePID(pid, wantSession); refusal != nil {
			writeJSON(w, http.StatusOK, *refusal)
			return
		}
	}
	tname, err := MigrateLocalAttested(pid, wantSession)
	if err != nil {
		result := actionResult{Error: err.Error()}
		// The re-read inside MigrateLocalAttested is the second of the two
		// identity checks; a client should not have to tell them apart by
		// matching on prose.
		if errors.Is(err, errMigrateSessionMismatch) {
			result.Code = codeSessionMismatch
		}
		writeJSON(w, http.StatusOK, result)
		return
	}
	s.invalidateSessions()
	writeJSON(w, http.StatusOK, actionResult{OK: true, Tmux: tname})
}

func (s *server) newSession(w http.ResponseWriter, r *http.Request) {
	if !s.authed(r) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	var body struct {
		CWD     string `json:"cwd"`
		Name    string `json:"name"`
		Command string `json:"command"` // preset name, never raw command text
		Prompt  string `json:"prompt"`  // free text; shell-quoted before use, never interpreted
		// Cmd / CmdArgs are the --cmd BINARY [ARG...] path. Mutually exclusive
		// with Command: a client that sets both is confused, not asking for a
		// preset named after a binary. Absent Cmd keeps today's first-preset
		// default.
		Cmd     string   `json:"cmd"`
		CmdArgs []string `json:"cmd_args"`
		// RequestID is an optional idempotency key. Absent, this endpoint keeps
		// its old behaviour and every call spawns. Present, a repeat of the same
		// id joins the first call if it is still running and replays its result
		// if it already succeeded — the case that actually happens is a phone
		// that timed out at 30s while the spawn was still going, and a user who
		// tapped again.
		RequestID string `json:"request_id"`
		// Group is the group (1..9) to record for the spawned session in this
		// host's own flags store, once it appears. A pointer so an absent
		// field — every client that predates this — stays "no group asked
		// for", while a value outside the range is reported rather than
		// silently rounded into one.
		Group *int `json:"group"`
		// Alone starts a ticket in a batch of its own (see batch_launch.go).
		Alone bool `json:"alone"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	if body.CWD == "" {
		http.Error(w, "cwd required", http.StatusBadRequest)
		return
	}
	if body.RequestID != "" && !validSpawnRequestID(body.RequestID) {
		http.Error(w, "bad request_id", http.StatusBadRequest)
		return
	}
	group := 0
	if body.Group != nil {
		if !validSpawnGroup(*body.Group) {
			http.Error(w, "bad group", http.StatusBadRequest)
			return
		}
		group = *body.Group
	}
	if body.Cmd != "" && body.Command != "" {
		writeJSON(w, http.StatusOK, actionResult{Error: "--cmd and --command cannot both be set"})
		return
	}
	req := batchLaunchRequest{CWD: body.CWD, Name: body.Name, Prompt: body.Prompt, Preset: body.Command,
		Cmd: body.Cmd, CmdArgs: body.CmdArgs, Alone: body.Alone, Suffix: spawnSuffix(body.RequestID)}
	if body.RequestID == "" {
		writeJSON(w, http.StatusOK, s.spawnSession(req, group))
		return
	}
	flight, claim := s.spawns.begin(body.RequestID)
	switch claim {
	case spawnClaimRefused:
		// 503 rather than the 200 envelope: this is the one failure here that is
		// worth retrying unchanged, and a status says so to every client without
		// needing a third code.
		writeJSON(w, http.StatusServiceUnavailable, actionResult{
			Error: "too many spawns in flight on this host; retry with the same request_id",
		})
		return
	case spawnJoined:
		select {
		case <-flight.done:
			writeJSON(w, http.StatusOK, flight.result)
		case <-r.Context().Done():
			// The client gave up. Its spawn is still running and still owns the
			// id, so a retry will join or replay it — but this goroutine must not
			// stay parked on a hung tmux for as long as it hangs.
		}
		return
	}

	// Published through a defer so a panic in the spawn path cannot leave every
	// joiner parked on a channel that never closes. The zero value here is what
	// they would receive in that case: a failure, which the ledger then forgets,
	// so a retry genuinely re-runs.
	result := actionResult{Error: "spawn did not complete"}
	published := false
	publish := func() {
		if published {
			return
		}
		published = true
		s.spawns.finish(body.RequestID, flight, result)
	}
	// Deferred for the panic path, but called explicitly the moment the outcome
	// is known: publishing after writeJSON would let a client that is slow to
	// read hold a finished spawn's slot, and a later request would then be
	// refused for capacity nothing is actually using.
	defer publish()
	result = s.spawnSession(req, group)
	publish()
	writeJSON(w, http.StatusOK, result)
}

// spawnSession is newSession's work without the HTTP or the idempotency:
// validate the directory and the preset, check the ticket batches, spawn, and
// return the envelope the handler writes. Split out so the request_id dedupe
// wraps exactly one call to it, which is what keeps the side effects here — the
// cache invalidation, the trust-prompt dismissal and the group assignment —
// from running twice for one request id. A replayed request replays the stored
// envelope, warnings and all, which is the same answer re-running would
// produce: the group is already on that session.
func (s *server) spawnSession(req batchLaunchRequest, group int) actionResult {
	req.CWD = expandTilde(req.CWD)
	if !isDir(req.CWD) {
		return actionResult{Error: "not a directory: " + req.CWD}
	}
	// Checked before the ticket batches: a launch that cannot run claims none.
	if _, _, err := spawnCommand(req); err != nil {
		return actionResult{Error: err.Error()}
	}
	l := s.batches.decide(s.collectLocal, req)
	tname, err, logged := s.batches.run(l, func(req batchLaunchRequest, suffix string) (string, error) {
		launch, binary, err := spawnCommand(req)
		if err != nil {
			return "", err
		}
		tname, err := s.spawnNew(req.CWD, req.Name, launch, suffix)
		if err == nil && req.Prompt != "" && binary == "claude" {
			// The client won't attach to this session, so nobody's there to accept
			// a first-run workspace trust dialog for cwd — dismiss it here if it
			// shows, without blocking the response on the poll. Claude Code is the
			// only binary that shows that dialog.
			go dismissTrustPrompt(tname)
		}
		return tname, err
	})
	if logged != nil {
		fmt.Fprintf(os.Stderr, "claude-sessions: ticket batches: %v\n", logged)
	}
	if err != nil {
		return actionResult{Error: err.Error()}
	}
	result := actionResult{OK: true, Tmux: tname, Notice: l.Notice}
	if l.Action == launchJoined || l.Action == launchAlready {
		// Nothing was spawned: the group is for a new session's badge.
		return result
	}
	// Started, not waited for: the badge lands in the background some seconds
	// from now, well after this response and after the cache invalidation
	// below, so the row appears first and picks its group up on a later poll.
	// Only a failure knowable immediately comes back here (see groupSpawned).
	if warn := s.groupSpawned(tname, group); warn != "" {
		result.Warnings = append(result.Warnings, warn)
	}
	s.invalidateSessions()
	return result
}

// spawnCommand is the shell command of a POST /sessions/new launch and the
// binary it runs.
func spawnCommand(req batchLaunchRequest) (launch, binary string, err error) {
	if req.Cmd != "" {
		launch, err = launchFromCmd(req.Cmd, req.CmdArgs, req.Prompt)
		return launch, req.Cmd, err
	}
	presets, err := LoadCommandPresets()
	if err != nil {
		return "", "", err
	}
	// LoadCommandPresets always yields a non-empty slice (falls back to the
	// default Claude preset), so presets[0] is a safe backward-compatible
	// default for clients that omit command. A named command must match this
	// server's own allowlist — raw command text is never accepted.
	preset := presets[0]
	if req.Preset != "" {
		var ok bool
		preset, ok = findCommandPreset(presets, req.Preset)
		if !ok {
			return "", "", errors.New("command preset not configured: " + req.Preset)
		}
	}
	launch = preset.Command
	if req.Prompt != "" {
		launch = launch + " " + shellQuote(req.Prompt)
	}
	binary, _, _ = strings.Cut(preset.Command, " ")
	return launch, binary, nil
}

// registerDevice records an APNs device token for push delivery.
// POST /devices {"device_token": "...", "environment": "...", "platform": "..."}
//
// Upsert-by-token, so the app can (and should) re-register on every launch:
// APNs tokens change on restore, reinstall, and some OS upgrades, and a
// registration treated as permanent becomes a phone that silently stops
// receiving alerts.
func (s *server) registerDevice(w http.ResponseWriter, r *http.Request) {
	if !s.authed(r) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	if s.devices == nil {
		http.Error(w, "notifications not configured on this host", http.StatusServiceUnavailable)
		return
	}
	var body struct {
		DeviceToken string `json:"device_token"`
		Platform    string `json:"platform"`
		Environment string `json:"environment"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	if err := dec.Decode(&body); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	if dec.More() {
		http.Error(w, "unexpected trailing json", http.StatusBadRequest)
		return
	}
	// APNs device tokens are hex. Validating the shape here keeps junk out of
	// the registry, where it would otherwise sit forever failing to deliver.
	if !isAPNsDeviceToken(body.DeviceToken) {
		http.Error(w, "device_token must be 64-200 hex characters", http.StatusBadRequest)
		return
	}
	switch body.Environment {
	case "", "production", "sandbox":
	default:
		http.Error(w, "environment must be production or sandbox", http.StatusBadRequest)
		return
	}
	switch body.Platform {
	case "", "ios":
	default:
		http.Error(w, "platform must be ios", http.StatusBadRequest)
		return
	}
	// The registry is unbounded otherwise: anything holding the bearer token
	// could grow it without limit, and every entry costs a push per alert.
	if len(s.devices.List()) >= maxRegisteredDevices && !s.devices.Has(body.DeviceToken) {
		http.Error(w, "too many registered devices", http.StatusConflict)
		return
	}
	s.devices.Upsert(Device{
		Token:       body.DeviceToken,
		Platform:    body.Platform,
		Environment: body.Environment,
	})
	w.WriteHeader(http.StatusNoContent)
}

// unregisterDevice drops a device token. DELETE /devices/{token}
func (s *server) unregisterDevice(w http.ResponseWriter, r *http.Request) {
	if !s.authed(r) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	if s.devices == nil {
		http.Error(w, "notifications not configured on this host", http.StatusServiceUnavailable)
		return
	}
	s.devices.Remove(r.PathValue("token"))
	w.WriteHeader(http.StatusNoContent)
}

// testPushTimeout is the outer bound on one on-demand test push. The APNs
// client's own http.Client already gives up after ten seconds (apns.go), so
// this normally never fires; it exists so a hung send cannot outlive the
// request, and it sits above that inner limit deliberately — Apple's real
// answer is worth more to whoever is watching than our own "timed out".
const testPushTimeout = 15 * time.Second

// sendTestPush pushes one test notification to one registered device.
// POST /devices/{token}/test → {"ok":true} or {"ok":false,"error":"..."}
//
// The same push `claude-sessions notify-test` sends, aimed at a single device
// so a phone can ask "does the pipe to *me* work" from its own settings screen.
// No request body is read: everything the push needs is the path token plus
// what this host already knows, and letting a caller supply an environment or
// a payload would make the test diverge from the real thing it stands in for.
//
// A failed send is an outcome, not a broken request: HTTP 200 with the
// {ok,error} envelope, carrying the sender's error string exactly as produced.
// Apple's reason — BadDeviceToken, TopicDisallowed, ExpiredProviderToken — *is*
// the diagnosis, and rewording it into "push failed" throws away the only part
// worth reading.
//
// A device Apple calls dead is deliberately NOT pruned here, unlike the
// fan-out's send. Pruning would make the next test answer 404 "unknown token"
// when the truth was "Apple rejected a token this host has registered" — the
// endpoint would erase the evidence it exists to produce, and an
// environment mismatch (the most common real cause) reads as exactly this.
func (s *server) sendTestPush(w http.ResponseWriter, r *http.Request) {
	if !s.authed(r) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	if s.devices == nil {
		http.Error(w, "notifications not configured on this host", http.StatusServiceUnavailable)
		return
	}
	if s.pusher == nil {
		http.Error(w, "push notifications are not configured on this host", http.StatusServiceUnavailable)
		return
	}
	// No shape check on the token: a malformed one cannot be in the registry,
	// so it falls out here as "unknown" rather than as a third failure mode the
	// client would have to tell apart from this one.
	device, ok := s.devices.Get(r.PathValue("token"))
	if !ok {
		http.Error(w, "unknown device token", http.StatusNotFound)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), testPushTimeout)
	defer cancel()
	if err := s.pusher.Send(ctx, testPushRequest(s.host, s.hostID, s.bundleID, device)); err != nil {
		writeJSON(w, http.StatusOK, actionResult{Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, actionResult{OK: true})
}

// serverTokenPath is the on-disk location of the shared bearer token, or "" if
// there's no home directory.
func serverTokenPath() string {
	dir := ConfigDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "server-token")
}

// readServerToken reads the existing server token without creating one. Used by
// same-host tooling (clip-request) that must not mint a token the running
// server never loaded.
func readServerToken() (string, error) {
	path := serverTokenPath()
	if path == "" {
		return "", fmt.Errorf("no home directory")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	tok := strings.TrimSpace(string(data))
	if tok == "" {
		return "", fmt.Errorf("%s is empty", path)
	}
	return tok, nil
}

// loadOrCreateToken reads ~/.config/claude-sessions/server-token, creating it
// (0600) with a random value if missing. Returns the token on stdout for the
// admin to copy to client config.
func loadOrCreateToken() (string, error) {
	dir := ConfigDir()
	if dir == "" {
		return "", fmt.Errorf("no home directory")
	}
	path := serverTokenPath()
	if data, err := os.ReadFile(path); err == nil {
		tok := strings.TrimSpace(string(data))
		if tok == "" {
			return "", fmt.Errorf("%s exists but is empty; delete it to regenerate", path)
		}
		return tok, nil
	}
	b := make([]byte, 18) // 24 base64url chars
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	tok := base64.RawURLEncoding.EncodeToString(b)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(path, []byte(tok+"\n"), 0o600); err != nil {
		return "", err
	}
	return tok, nil
}

// tailscaleIPv4 returns the host's Tailscale IPv4 address (or "" if Tailscale
// isn't installed/connected). Defense-in-depth alongside the bearer token.
func tailscaleIPv4() string {
	return tailscaleIPv4Context(context.Background())
}

// tailscaleBundledPaths are places the CLI lives when it is not on PATH.
//
// The macOS GUI builds (App Store and standalone) ship the binary inside the
// app bundle and install no symlink, so a Mac can be fully authenticated to a
// tailnet with nothing named `tailscale` on any PATH. Without this the failure
// is indistinguishable from "Tailscale is down", and under a supervisor it is a
// permanent restart loop rather than one confusing line.
var tailscaleBundledPaths = []string{
	"/Applications/Tailscale.app/Contents/MacOS/Tailscale",
	"/usr/local/bin/tailscale",
	"/opt/homebrew/bin/tailscale",
}

// tailscaleBinary returns a runnable tailscale CLI path, or "" if there is
// none. PATH wins; the bundled locations are the fallback.
func tailscaleBinary() string {
	if p, err := exec.LookPath("tailscale"); err == nil {
		return p
	}
	for _, p := range tailscaleBundledPaths {
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0 {
			return p
		}
	}
	return ""
}

// tailscaleBindFailure explains why `--bind tailscale` could not resolve. The
// two causes need different fixes and used to share one message: "is tailscaled
// running and authenticated?" sends you to check a daemon that is often running
// fine, when the real problem is that nothing named `tailscale` is executable.
func tailscaleBindFailure() string {
	if tailscaleBinary() == "" {
		return "--bind tailscale requested but no tailscale command was found\n" +
			"        it is not on PATH, and not at any of: " + strings.Join(tailscaleBundledPaths, ", ") + "\n" +
			"        the macOS app ships it inside the bundle — symlink it onto PATH,\n" +
			"        or pass the address directly: --bind <your-tailscale-ip>"
	}
	bin := tailscaleBinary()
	msg := "--bind tailscale requested but " + bin + " reported no IPv4\n" +
		"        is tailscaled running and authenticated?"
	// Quote what it actually said. The bundle's CLI exits 0 with an
	// explanation on stdout — "The Tailscale GUI failed to start", which is
	// what a launchd agent gets — and guessing at the cause from here has
	// already sent one debugging session after the wrong thing.
	cmd := exec.Command(bin, "ip", "-4")
	cmd.Env = tailscaleCLIEnv(os.Environ())
	if out, err := cmd.CombinedOutput(); err == nil || len(out) > 0 {
		if s := strings.TrimSpace(string(out)); s != "" {
			msg += "\n        it said: " + s
		}
	}
	return msg
}

// tailscaleCLIEnv is the environment the tailscale CLI must see. launchd
// agents have no TERM; the macOS app-bundle CLI then prints CLIError 3
// ("The Tailscale GUI failed to start") on stdout, exit 0, instead of an
// address. TERM=dumb is enough to put it in CLI mode. A parent that already
// has a non-empty TERM is left alone.
func tailscaleCLIEnv(environ []string) []string {
	out := make([]string, 0, len(environ)+1)
	hasTerm := false
	for _, kv := range environ {
		if strings.HasPrefix(kv, "TERM=") {
			if len(kv) > len("TERM=") {
				hasTerm = true
				out = append(out, kv)
			}
			continue
		}
		out = append(out, kv)
	}
	if !hasTerm {
		out = append(out, "TERM=dumb")
	}
	return out
}

// tailscaleIPv4Context is the context-bounded variant used by local client
// fallback, so address resolution cannot outlive its total operation deadline.
func tailscaleIPv4Context(ctx context.Context) string {
	bin := tailscaleBinary()
	if bin == "" {
		return ""
	}
	cmd := exec.CommandContext(ctx, bin, "ip", "-4")
	cmd.Env = tailscaleCLIEnv(os.Environ())
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	// Every line is validated as an IPv4 rather than trusting the first
	// non-empty one. The macOS app bundle's CLI exits 0 and prints "The
	// Tailscale GUI failed to start: ..." on stdout when it cannot reach the
	// GUI — which is what happens under launchd if TERM is missing.
	// tailscaleCLIEnv sets TERM=dumb to put it in CLI mode; this filter is
	// the remaining guard if it still prints a sentence. Returning that
	// text as an address produced a bind failure whose error was a DNS
	// lookup of the sentence.
	for _, line := range strings.Split(string(out), "\n") {
		ip := net.ParseIP(strings.TrimSpace(line))
		if ip != nil && ip.To4() != nil {
			return ip.String()
		}
	}
	return ""
}

// tailscaleRetryInterval is how long --bind tailscale waits between lookups
// when the CLI has no IPv4 yet (Tailscale not up at login). Tests shrink it.
var tailscaleRetryInterval = 2 * time.Second

var errNoTailscale = errors.New("no tailscale command")

// waitForTailscaleIPv4 retries tailscaleIPv4 until it returns an address or
// ctx is done. A launchd KeepAlive crash-loop is not a retry: the process
// exits 1, launchd restarts it, and the next lookup is still empty. Staying
// alive and polling is what lets the IPv4 appear once Tailscale is ready.
func waitForTailscaleIPv4(ctx context.Context) (string, error) {
	if tailscaleBinary() == "" {
		return "", errNoTailscale
	}
	logged := false
	n := 0
	for {
		if ip := tailscaleIPv4Context(ctx); ip != "" {
			return ip, nil
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n++
		if !logged {
			fmt.Fprintln(os.Stderr, "server: waiting for Tailscale IPv4")
			logged = true
		} else if n%15 == 0 {
			fmt.Fprintf(os.Stderr, "server: still waiting for Tailscale IPv4 (attempt %d)\n", n)
		}
		timer := time.NewTimer(tailscaleRetryInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", ctx.Err()
		case <-timer.C:
		}
	}
}

// shortHostname returns hostname without the domain suffix.
func shortHostname() string {
	h, err := os.Hostname()
	if err != nil {
		return "unknown"
	}
	if i := strings.Index(h, "."); i >= 0 {
		h = h[:i]
	}
	// A zero-length hostname is permitted (a UTS namespace can set one), and it
	// reaches the pairing QR as a missing trailing field. Callers treat this as
	// a display name, so give them something rather than nothing.
	if h == "" {
		return "unknown"
	}
	return h
}

// serverFlags are the flags shared by `-s` and `service install`. Both parse
// them through parseServerFlags so a flag added to one can't go missing from
// the unit file the other writes.
type serverFlags struct {
	port int
	bind string
}

// parseServerFlags reads --port/--bind. An unrecognized flag is an error rather
// than a silent no-op, so a typo never reads as "use the default".
func parseServerFlags(args []string) (serverFlags, error) {
	f := serverFlags{port: defaultServerPort, bind: "127.0.0.1"}
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--port":
			if i+1 >= len(args) {
				return f, fmt.Errorf("--port needs a value")
			}
			p, err := strconv.Atoi(args[i+1])
			if err != nil {
				return f, fmt.Errorf("bad port %q", args[i+1])
			}
			f.port = p
			i++
		case "--bind":
			if i+1 >= len(args) {
				return f, fmt.Errorf("--bind needs a value")
			}
			f.bind = args[i+1]
			i++
		default:
			return f, fmt.Errorf("unknown arg %q", args[i])
		}
	}
	return f, nil
}

// unbracket strips one layer of IPv6 literal brackets, so `::` and `[::]` are
// the same host to everything downstream.
func unbracket(host string) string {
	return strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
}

// hostPort joins a bind host and port into a listen address. Plain
// concatenation turns `--bind ::` into `:::8765`, which is not the address the
// user asked for; net.JoinHostPort brackets the literal properly.
func hostPort(host string, port int) string {
	return net.JoinHostPort(unbracket(host), strconv.Itoa(port))
}

// serverBanner renders the startup banner. showToken is false when stdout is
// not a terminal, and then the token is replaced by the path to read it from.
//
// The banner is the only thing this process writes to stdout, and it carries
// the auth token. Under a supervisor stdout is a log file or the journal —
// durable, unrotated, re-stamped on every restart, and exactly the file that
// gets attached to a bug report. `service install` keeps stdout off both, but
// a plain `claude-sessions -s | tee log` would still copy a token that lives
// 0600 on disk (serverTokenPath) into whatever mode the shell creates.
func serverBanner(host, bind string, port int, tok, bindHint string, showToken bool) string {
	shown := tok
	if !showToken {
		shown = "(hidden — stdout is not a terminal; read " + serverTokenPath() + ")"
	}
	return fmt.Sprintf(`claude-sessions server
  bind:     %s:%d%s
  hostname: %s
  token:    %s

add to client's ~/.config/claude-sessions/servers.yaml:
  servers:
    - name: %s
      host: %s
      port: %d
      token: %s

`, bind, port, bindHint, host, shown, host, bind, port, shown)
}

// cmdServer is the -s subcommand: starts the HTTP server in the foreground.
//
// Default bind is 127.0.0.1 (safe). For remote access:
//
//	--bind tailscale    auto-detect this host's Tailscale IPv4
//	--bind 0.0.0.0      every interface (not recommended)
//	--bind <addr>       any explicit address
func cmdServer(args []string) int {
	flags, err := parseServerFlags(args)
	if err != nil {
		fmt.Fprintf(os.Stderr, "server: %v\n", err)
		return 2
	}
	port, bind := flags.port, flags.bind

	// Magic value: resolve "tailscale" to this host's Tailscale IPv4.
	// Retry until one exists rather than exiting 1: under launchd that
	// exit is a KeepAlive crash loop, and Tailscale is often still
	// coming up when the agent first starts at login.
	if bind == "tailscale" {
		ts, err := waitForTailscaleIPv4(context.Background())
		if err != nil {
			fmt.Fprintln(os.Stderr, "server: "+tailscaleBindFailure())
			return 1
		}
		bind = ts
	}

	tok, err := loadOrCreateToken()
	if err != nil {
		fmt.Fprintln(os.Stderr, "server:", err)
		return 1
	}
	host := shortHostname()

	bindHint := ""
	if bind == "127.0.0.1" || bind == "localhost" {
		bindHint = "  " + dim("(loopback — pass --bind tailscale or --bind 0.0.0.0 for remote access)")
	}

	fmt.Print(serverBanner(host, bind, port, tok, bindHint, term.IsTerminal(int(os.Stdout.Fd()))))

	hostUsageHub := NewHostUsageHub(hostUsageInterval)
	defer hostUsageHub.Shutdown()

	// Codex / Grok account usage: background pollers, so a remote host surfaces
	// its own accounts' limits (which may differ from the client's) in the
	// client's header. Codex pairs the email from the usage payload; Grok pairs
	// it from auth.json at fetch time — either way a mid-run relogin re-attributes.
	//
	// The Anthropic side has no counterpart here on purpose: it is served by
	// GET /usage, which answers account identity from disk and never calls
	// Anthropic itself, so a host nobody is watching makes no requests at all —
	// and neither does one being watched, for that matter.
	codexUsageHub := NewCodexUsageHub()
	defer codexUsageHub.Shutdown()
	grokUsageHub := NewGrokUsageHub()
	defer grokUsageHub.Shutdown()

	// Vertex Claude spend (vertex_spend*.go): a 10-minute Cloud Monitoring
	// poll, off unless vertex-spend.json enables it. Served from the hub's
	// snapshot; clients never fetch.
	vertexCtx, vertexCancel := context.WithCancel(context.Background())
	defer vertexCancel()
	vertexHub := newVertexSpendHub(vertexSpendConfigPath(), vertexSpendCachePath(), time.Now)
	go vertexHub.run(vertexCtx)

	// Auto-maintain a "latest" snapshot so a reboot doesn't require having
	// remembered to save beforehand. Best-effort: a failed save is logged, never
	// fatal to the server. No Shutdown/stop — matches the existing paste-binding
	// ticker below, which also runs for the process's lifetime.
	//
	// Guarded by a live-session check: right after a reboot, the server starts
	// before anything has been restored, so an unconditional tick would call
	// saveSnapshotFrom with zero sessions and overwrite the pre-reboot
	// snapshot with an empty one — destroying the exact data this feature
	// exists to preserve, via the unconditional os.Rename inside it. Skip the
	// save (this tick only; "latest" is left untouched) whenever CollectLocal
	// errors or finds no session with a non-empty SessionID — the same filter
	// saveSnapshotFrom applies internally. The manual `snapshot save` CLI
	// command still goes straight to SaveSnapshot, unguarded, since an
	// explicit empty save there is a deliberate user action, not an
	// unattended one.
	//
	// CollectLocal runs exactly once per tick, and the same slice it's
	// checked against is the one handed to saveSnapshotFrom — calling
	// SaveSnapshot here instead would collect a second, independent slice
	// after the check, and every session could have exited in the gap,
	// silently saving an empty "latest" despite the check just above passing.
	go func() {
		t := time.NewTicker(snapshotAutoSaveInterval)
		defer t.Stop()
		for range t.C {
			sessions, err := CollectLocal()
			if err != nil {
				fmt.Fprintf(os.Stderr, "claude-sessions: auto-snapshot skipped (collect failed): %v\n", err)
				continue
			}
			live := false
			for _, sess := range sessions {
				if sess.SessionID != "" {
					live = true
					break
				}
			}
			if !live {
				continue
			}
			if _, _, err := saveSnapshotFrom("latest", sessions); err != nil {
				fmt.Fprintf(os.Stderr, "claude-sessions: auto-snapshot failed: %v\n", err)
			}
		}
	}()

	// The registry is shared: the /devices handlers write it and the push hub
	// reads it, so they must be the same store, not two views of one file.
	devices := LoadDeviceStore()
	flagsStore := LoadFlagsStore()

	s := &server{
		token:               tok,
		host:                host,
		hostSnapshot:        hostUsageHub.Snapshot,
		codexUsageSnapshot:  codexUsageHub.Snapshot,
		grokUsageSnapshot:   grokUsageHub.Snapshot,
		vertexSpendSnapshot: vertexHub.snapshot,
		numbers:             newUsageNumbersSource(usageNumbersSourceService),
		devices:             devices,
		flags:               flagsStore,
	}
	s.numbers.vertex = vertexHub.snapshot

	// Push notifications are optional. Every failure here logs one line and
	// leaves the rest of the server untouched — a host without an APNs key runs
	// exactly as it always has.
	if cfg, err := LoadAPNsConfig(); err != nil {
		fmt.Fprintf(os.Stderr, "push notifications disabled (%v)\n", err)
	} else if client, err := newAPNsClient(cfg); err != nil {
		fmt.Fprintf(os.Stderr, "push notifications disabled (%v)\n", err)
	} else {
		hostID := LoadHostID()
		notifier := newNotifyHub(notifyHubOptions{
			HostName: host,
			HostID:   hostID,
			BundleID: cfg.BundleID,
			Devices:  devices,
			Sender:   client,
		})
		notifier.Start()
		defer notifier.Shutdown()
		// The same client the hub pushes through, so a test push proves the
		// real path: same key, same topic, same gateway selection.
		s.pusher, s.hostID, s.bundleID = client, hostID, cfg.BundleID
		fmt.Fprintf(os.Stderr, "push notifications enabled (%s, %d device(s))\n",
			cfg.Environment, len(devices.List()))
	}
	// The FLEET page cookie holds its own secret, never the server token.
	// Without one, cookie login is off and the page needs the bearer header;
	// the error never carries the value. revoke rewrites the same path.
	s.fleet.secretPath = fleetSecretPath()
	if sec, err := loadOrCreateFleetSecret(s.fleet.secretPath); err != nil {
		fmt.Fprintf(os.Stderr, "FLEET page cookie login disabled (%v)\n", err)
	} else {
		s.fleet.secret = sec
	}
	// Web Push for the FLEET page: the VAPID key is created once and never
	// leaves the host except as its public half. Without it the push routes
	// answer 503 and no trigger loop runs.
	if key, err := loadOrCreateVAPIDKey(vapidKeyPath()); err != nil {
		fmt.Fprintf(os.Stderr, "FLEET web push disabled (%v)\n", err)
	} else {
		s.fleet.vapid = key
		s.fleet.pushSubsPath = fleetPushSubsPath()
		s.fleet.pushLogPath = fleetPushLogDefault()
	}
	// Parked grok usage for the page's account sheet; tests leave it nil.
	s.fleet.grokKnown = fleetFetchKnownGrok
	// The page's "recently ended" group survives a restart; tests keep it in
	// memory.
	s.fleet.ended.path = fleetEndedPathDefault()
	// Card answers survive a restart, so an answered card does not come
	// back to Decide; tests keep the store in memory.
	s.fleet.answered.path = fleetAnsweredPathDefault()
	s.fleet.outbox.path = fleetOutboxPathDefault()
	s.fleet.outbox.load()
	// Clarify chats survive a restart too; tests keep them in memory.
	s.fleet.clarify.path = fleetClarifyPathDefault()
	// Page uploads older than a week go now, and again on each upload.
	if dir := s.fleetUploadDir(); dir != "" {
		s.pruneFleetUploads(dir)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /sessions", s.sessions)
	mux.HandleFunc("GET /usage", s.usage)
	mux.HandleFunc("GET /usage/numbers", s.usageNumbers)
	mux.HandleFunc("GET /cwd-suggestions", s.cwdSuggestions)
	mux.HandleFunc("GET /presets", s.presets)
	mux.HandleFunc("GET /resumable", s.resumable)
	mux.HandleFunc("POST /sessions/resume", s.resume)
	mux.HandleFunc("GET /sessions/{pid}/preview", s.preview)
	mux.HandleFunc("GET /transcript-tail", s.transcriptTail)
	mux.HandleFunc("GET /sessions/{pid}/tmux-info", s.tmuxInfo)
	mux.HandleFunc("GET /sessions/{pid}/attach", s.attach)
	mux.HandleFunc("POST /sessions/{pid}/kill", s.kill)
	mux.HandleFunc("POST /sessions/{pid}/migrate", s.migrate)
	mux.HandleFunc("POST /sessions/{pid}/disable", s.disableSession)
	mux.HandleFunc("POST /sessions/{pid}/send-keys", s.sendKeysHandler)
	mux.HandleFunc("POST /sessions/{pid}/resize", s.resizeHandler)
	mux.HandleFunc("POST /sessions/{pid}/flags", s.sessionFlagsHandler)
	mux.HandleFunc("POST /sessions/new", s.newSession)
	mux.HandleFunc("POST /worktree/remove", s.removeWorktree)
	mux.HandleFunc("POST /account/switch", s.accountSwitch)
	mux.HandleFunc("POST /devices", s.registerDevice)
	mux.HandleFunc("DELETE /devices/{token}", s.unregisterDevice)
	mux.HandleFunc("POST /devices/{token}/test", s.sendTestPush)
	mux.HandleFunc("POST /pair/arm", s.armPairing)
	mux.HandleFunc("POST /pair/disarm", s.disarmPairing)
	mux.HandleFunc("POST /pair/exchange", s.pairExchange)
	mux.HandleFunc("GET /paste-wait", s.pasteWait)
	mux.HandleFunc("POST /paste-request", s.pasteRequest)
	mux.HandleFunc("POST /paste", s.pasteUpload)
	// The FLEET page lives on this mux only, never on the loopback paste mux:
	// it is meant for other devices on the tailnet.
	registerFleetRoutes(mux, s)
	// Idle events for FLEET: off until idle-events.json enables them; while
	// off, each poll is one stat of that file.
	go s.runIdleEvents()
	// Sends that wait to be typed (fleet_outbox.go), those from before a
	// restart too; a tick is a no-op while nothing waits.
	go s.runFleetOutbox()
	// Texts the server typed but could not submit: pressed again on their own.
	go s.runFleetLeftovers()
	// ClickUp ticket events for FLEET: off until clickup-events.json enables
	// them; same one-stat cost while off.
	go s.runClickupEvents()
	// Ticket batches: follows their live sessions and types the waiting
	// messages. A tick without a ledger is one failed open.
	s.batches.prs = fetchBatchPRs
	go s.runBatches()
	// Permission-prompt events for FLEET: off until blocked-events.json
	// enables them; same one-stat cost while off.
	go s.runBlockedEvents()
	// Question events for FLEET: off until question-events.json enables
	// them. A finished turn that asks for a decision is reported after one
	// minute, including when a background shell would make the idle loop wait.
	go s.runQuestionEvents()
	// Types what the four event loops queued: one message per window.
	go s.runEventBatch()
	// Claude account auto switch: off until auto-switch.json enables it; same
	// one-stat cost while off. It reads the numbers /fleet/accounts shows and
	// switches through the page chip's own path.
	go s.runAutoSwitch()
	// Web Push: a card that turns into a decision notifies the subscribed
	// devices (fleet_push.go).
	if s.fleet.vapid != nil {
		go s.runFleetPush()
	}

	// Publish the resolved port so SpawnNew (invoked without it) embeds the right
	// port in the tmux paste binding. Intercept Ctrl+V in tmux so remote-image
	// paste works, and drop any paste temp files left behind by an earlier run.
	// Both are linux-only no-ops elsewhere. Re-assert the binding periodically in
	// case the tmux server was restarted (or first started) after us.
	activeServerPort = port
	installPasteBinding(port)
	gcOldPastes(time.Now(), pasteGCMaxAge)
	if runtime.GOOS == "linux" {
		go func() {
			t := time.NewTicker(60 * time.Second)
			defer t.Stop()
			for range t.C {
				installPasteBinding(port)
			}
		}()
	}

	// A non-loopback bind leaves clip-request's same-host POST with nothing to
	// dial, so serve /paste-request on loopback as well. Best-effort: a failure
	// here costs remote image paste, not the server.
	if lb := loopbackPasteAddr(bind, port); lb != "" {
		if ln, err := listenLoopbackPaste(lb, s); err != nil {
			fmt.Fprintf(os.Stderr, "remote image paste disabled (%s: %v)\n", lb, err)
		} else {
			defer ln.Close()
			fmt.Fprintf(os.Stderr, "paste requests also on %s\n", lb)
		}
	}

	addr := hostPort(bind, port)
	fmt.Fprintf(os.Stderr, "listening on %s\n", addr)
	if err := http.ListenAndServe(addr, mux); err != nil {
		fmt.Fprintln(os.Stderr, "server:", err)
		return 1
	}
	return 0
}
