package main

import (
	"context"
	"fmt"
	"os"
	"strings"

	"golang.org/x/term"
)

func infoDialogHeader(s Session) []string {
	lines := []string{
		bold(s.Name),
		dirDisplay(s.CWD, s.Home, s.GitRoot, s.WorktreeName),
	}
	if s.Host != "" {
		lines = append(lines, "host: "+s.Host)
	}
	lines = append(lines, "updated: "+s.Updated().Format("2006-01-02 15:04"))
	return lines
}

const (
	infoDialogInnerWidth = 72 // default box width, clamped down on a narrow terminal
	// infoDialogChrome accounts for renderInfoDialog's own fixed, non-body
	// output rows: the top border line and the bottom border line (2 total).
	// The extra headroom above that covers rounding slack when clamping to a
	// narrow terminal height.
	infoDialogChrome = 6
)

// infoDialogSectionLines renders one section's current state: a loading
// placeholder, an error line, or its word-wrapped content. title is shown
// only when the section has something to say (loading/error/content) so an
// omitted (nil) section produces no output at the call site.
func infoDialogSectionLines(title string, sec *asyncSection, width int) []string {
	if sec == nil {
		return nil
	}
	snap := sec.snapshot()
	var out []string
	heading := title + ":"
	if snap.Label != "" {
		heading = title + ": " + snap.Label + ":"
	}
	out = append(out, bold(heading))
	switch {
	case !snap.Loaded:
		out = append(out, dim("loading…"))
	case snap.Err != nil:
		out = append(out, dim("unavailable: "+snap.Err.Error()))
	case len(trimTrailingBlank(snap.Lines)) == 0:
		out = append(out, dim("(empty)"))
	default:
		for _, line := range snap.Lines {
			if line == "" {
				out = append(out, "")
				continue
			}
			out = append(out, wrapRunes(line, width)...)
		}
	}
	return out
}

// renderInfoDialog draws the bordered info box: header, then an optional
// ticket section, then an optional conversation section, each after a
// divider line; a nil section draws neither its divider nor its heading.
// Modeled on renderResumePromptsOverlay's geometry (box glyphs,
// clamp-to-terminal-width, trailing "…" on overflow) but built fresh — the
// preview.go single-block renderer (previewBlock/renderConfirmOverlay)
// isn't built for multiple independently word-wrapped sections.
func renderInfoDialog(header []string, ticketSec, convoSec *asyncSection, cols, rows int) string {
	innerWidth := infoDialogWidth(cols)
	divider := strings.Repeat(confirmBoxH, innerWidth)
	var body []string
	body = append(body, header...)
	if ticketSec != nil {
		body = append(body, divider)
		body = append(body, infoDialogSectionLines("ticket", ticketSec, innerWidth)...)
	}
	if convoSec != nil {
		body = append(body, divider)
		body = append(body, infoDialogSectionLines("conversation", convoSec, innerWidth)...)
	}
	return infoDialogBox(body, innerWidth, cols, rows)
}

// infoDialogWidth is the info box's inner width on a cols-wide terminal:
// infoDialogInnerWidth, clamped down on a narrow one (cols <= 0 = unknown).
func infoDialogWidth(cols int) int {
	innerWidth := infoDialogInnerWidth
	if cols > 0 {
		max := cols - 4
		if max < 1 {
			max = 1
		}
		if innerWidth > max {
			innerWidth = max
		}
	}
	return innerWidth
}

// infoDialogBox borders body innerWidth wide and centers it in a cols x rows
// terminal; a body taller than the terminal is cut with a trailing "…" row.
// Size unknown (<= 0) = the bare box, unpositioned.
func infoDialogBox(body []string, innerWidth, cols, rows int) string {
	if rows > 0 {
		capacity := rows - infoDialogChrome
		if capacity < 1 {
			capacity = 1
		}
		if capacity < len(body) {
			body = body[:capacity]
			body[capacity-1] = dim("…")
		}
	}

	// pad mirrors renderConfirmOverlay's own row-padding idiom exactly
	// (confirm_overlay.go:140-142): visualLen skips ANSI escape sequences
	// when measuring width, so bold()/dim() content still right-pads
	// correctly instead of counting escape bytes as visible characters.
	pad := func(s string) string {
		s = clipLine(s, innerWidth)
		return confirmBoxV + " " + s + strings.Repeat(" ", innerWidth-visualLen(s)) + " " + confirmBoxV
	}

	box := make([]string, 0, len(body)+2)
	box = append(box, confirmBoxTL+strings.Repeat(confirmBoxH, innerWidth+2)+confirmBoxTR)
	for _, line := range body {
		box = append(box, pad(line))
	}
	box = append(box, confirmBoxBL+strings.Repeat(confirmBoxH, innerWidth+2)+confirmBoxBR)

	if cols <= 0 || rows <= 0 {
		return strings.Join(box, "\n")
	}

	boxWidth := innerWidth + 4
	left := (cols - boxWidth) / 2
	if left < 0 {
		left = 0
	}
	leftPad := strings.Repeat(" ", left)
	for i, l := range box {
		box[i] = leftPad + l
	}

	top := (rows - len(box)) / 2
	if top < 0 {
		top = 0
	}
	lines := make([]string, 0, top+len(box))
	for i := 0; i < top; i++ {
		lines = append(lines, "")
	}
	lines = append(lines, box...)
	return strings.Join(lines, "\n")
}

// showInfoDialog opens the 'i'-hotkey info modal for s: a deterministic
// header, an optional ticket summary (only if a DR-XXXX id is detected),
// and a conversation summary. Modeled directly on resumePromptsOverlay
// (resume.go:954-972) — same self-contained renderer/decoder/loop shape,
// same close-key set.
func showInfoDialog(s Session, wakes []wakeFD) {
	header := infoDialogHeader(s)
	ticketID := detectTicketID(s.CWD, s.Name, s.WorktreeName)

	var ticketSec *asyncSection
	if ticketID != "" {
		ticketSec = startAsyncSection("ticket", func(ctx context.Context) (PreviewResult, error) {
			return fetchTicketSummaryCached(ctx, ticketID)
		})
	}

	convoSec := startAsyncSection("conversation", func(ctx context.Context) (PreviewResult, error) {
		if s.Host == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return PreviewResult{}, fmt.Errorf("resolve home dir: %w", err)
			}
			return fetchConversationSummaryLocal(ctx, home, s.SessionID)
		}
		return fetchConversationSummaryRemote(ctx, s.Host, s.SessionID)
	})

	runInfoDialog(header, ticketSec, convoSec, wakes)
}

// showTicketDialog opens the info modal with only a ticket section: the
// header (ticketDialogHeader), then the summary fetchTicketSummaryCached
// gives for ticketID. FLEET's T opens it; the caller checks ticketID and
// sanitizes title.
func showTicketDialog(ticketID, title string, wakes []wakeFD) {
	ticketSec := startAsyncSection("ticket", func(ctx context.Context) (PreviewResult, error) {
		r, err := fetchTicketSummaryCached(ctx, ticketID)
		r.Label = "" // the header already names the ticket
		return r, err
	})
	runInfoDialog(ticketDialogHeader(ticketID, title), ticketSec, nil, wakes)
}

// ticketDialogHeader names the ticket once: the title alone when it starts
// with ticketID ("DR-9213: ..."), else a bold id line above the title (a
// picked ticket the title does not lead with). An empty title is left out.
func ticketDialogHeader(ticketID, title string) []string {
	if rest, ok := strings.CutPrefix(title, ticketID); ok && (rest == "" || rest[0] < '0' || rest[0] > '9') {
		return []string{title}
	}
	if title == "" {
		return []string{bold(ticketID)}
	}
	return []string{bold(ticketID), title}
}

// runInfoDialog draws the info modal until a close key, then closes both
// sections. Either section may be nil.
func runInfoDialog(header []string, ticketSec, convoSec *asyncSection, wakes []wakeFD) {
	defer func() {
		ticketSec.close() // nil-safe
		convoSec.close()
	}()

	renderer := newScreenRenderer(os.Stdout)
	decoder := newInputDecoder()
	fd := int(os.Stdin.Fd())

	for {
		cols, rows, err := term.GetSize(fd)
		if err != nil {
			cols, rows = 0, 0
		}
		_ = renderer.Draw(renderInfoDialog(header, ticketSec, convoSec, cols, rows), cols, rows)
		// modalWakesWithAll takes *asyncSection directly (post-Task-9-fix-round
		// signature) — nil-safe, so ticketSec being nil here needs no guard.
		modalW := modalWakesWithAll(wakes, ticketSec, convoSec)
		keys, _ := readModalEvents(decoder, modalW)
		for _, key := range keys {
			if resumePromptsClose(key) {
				return
			}
		}
	}
}

// renderTicketPicker draws the box T opens when a FLEET card names several
// tickets: a header, the card title (sanitized by the caller; omitted when
// empty), a divider, one numbered row per id with ▸ on the cursor row (cur),
// and a dim key hint. Same box as renderInfoDialog.
func renderTicketPicker(ids []string, title string, cur, cols, rows int) string {
	innerWidth := infoDialogWidth(cols)
	body := []string{bold("Which ticket?")}
	if title != "" {
		body = append(body, title)
	}
	body = append(body, strings.Repeat(confirmBoxH, innerWidth))
	for i, id := range ids {
		mark := "  "
		if i == cur {
			mark = "▸ "
		}
		body = append(body, fmt.Sprintf("%s%d  %s", mark, i+1, id))
	}
	body = append(body, dim(fmt.Sprintf("1–%d pick · ↑↓ Enter · Esc cancel", len(ids))))
	return infoDialogBox(body, innerWidth, cols, rows)
}

// ticketPickerKey is one key in the ticket picker of n ids with the cursor
// at cur. A digit 1..n picks that row; Up/k and Down/j move the cursor,
// clamped; Enter picks the cursor row; Esc, q, Q, Ctrl-C and Left cancel
// (picked -1). done reports the picker closes; any other key changes nothing.
func ticketPickerKey(key string, cur, n int) (newCur int, picked int, done bool) {
	switch key {
	case KeyUp, "k":
		if cur > 0 {
			cur--
		}
		return cur, -1, false
	case KeyDown, "j":
		if cur < n-1 {
			cur++
		}
		return cur, -1, false
	case KeyEnter, "\r", "\n":
		return cur, cur, true
	case KeyEsc, "q", "Q", "\x03", KeyLeft:
		return cur, -1, true
	}
	if len(key) == 1 && key[0] >= '1' && key[0] <= '9' {
		if i := int(key[0] - '1'); i < n {
			return cur, i, true
		}
	}
	return cur, -1, false
}

// pickTicketDialog asks which of ids T opens and returns it, "" when Andy
// cancels. The caller checks ids (fleetCardTicketIDs) and sanitizes title.
// Same modal loop as runInfoDialog.
func pickTicketDialog(ids []string, title string, wakes []wakeFD) string {
	renderer := newScreenRenderer(os.Stdout)
	decoder := newInputDecoder()
	fd := int(os.Stdin.Fd())

	cur := 0
	for {
		cols, rows, err := term.GetSize(fd)
		if err != nil {
			cols, rows = 0, 0
		}
		_ = renderer.Draw(renderTicketPicker(ids, title, cur, cols, rows), cols, rows)
		keys, _ := readModalEvents(decoder, wakes)
		for _, key := range keys {
			var picked int
			var done bool
			cur, picked, done = ticketPickerKey(key, cur, len(ids))
			if done {
				if picked < 0 {
					return ""
				}
				return ids[picked]
			}
		}
	}
}

// actInfo is the action-handler wrapper showInfoDialog needs to fit this
// codebase's established convention (actKill/actAttach/actResume all take
// *actCtx and resolve the selected row via c.selected() — see actions.go).
// A no-op when nothing is selected, same as those.
func actInfo(c *actCtx) {
	s := c.selected()
	if s == nil {
		return
	}
	showInfoDialog(*s, c.modalWakes)
}
