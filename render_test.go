package main

import (
	"bytes"
	"math"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestUsageBar(t *testing.T) {
	cases := []struct {
		pct   float64
		width int
		want  string
	}{
		{0, 15, dim(strings.Repeat("░", 15))},
		{100, 15, strings.Repeat("█", 15)},
		{9, 15, "█" + dim(strings.Repeat("░", 14))},   // 9*15/100 = 1.35 → rounds to 1
		{13, 15, "██" + dim(strings.Repeat("░", 13))}, // 13*15/100 = 1.95 → rounds to 2
		{150, 15, strings.Repeat("█", 15)},            // clamped
		{-5, 15, dim(strings.Repeat("░", 15))},        // clamped
		{50, 10, strings.Repeat("█", 5) + dim(strings.Repeat("░", 5))},
		{100, 4, strings.Repeat("█", 4)},
	}
	for _, c := range cases {
		if got := usageBar(c.pct, c.width); got != c.want {
			t.Errorf("usageBar(%v, %d) = %q, want %q", c.pct, c.width, got, c.want)
		}
	}
}

func TestUsageColor(t *testing.T) {
	cases := []struct {
		pct  float64
		want string
	}{
		{0, ""}, {69.9, ""}, {70, "33"}, {89.9, "33"}, {90, "1;31"}, {100, "1;31"},
	}
	for _, c := range cases {
		if got := usageColor(c.pct); got != c.want {
			t.Errorf("usageColor(%v) = %q, want %q", c.pct, got, c.want)
		}
	}
}

func TestWriteUsageNil(t *testing.T) {
	var b strings.Builder
	writeUsage(&b, "", nil, 0)
	if b.Len() != 0 {
		t.Errorf("writeUsage(nil) wrote %q, want nothing", b.String())
	}
}

func TestHighlightSelectedRow(t *testing.T) {
	if got := highlightSelectedRow("2 row", false); got != "2 row" {
		t.Errorf("unselected row = %q, want unchanged", got)
	}
	want := ansiSelectedBG + "2 row" + ansiReset
	if got := highlightSelectedRow("2 row", true); got != want {
		t.Errorf("selected row = %q, want %q", got, want)
	}
}

func TestHighlightSelectedRowReappliesBackgroundAfterNestedReset(t *testing.T) {
	row := "plain " + colorize("1;31", "busy") + " tail"
	want := ansiSelectedBG + "plain " +
		"\033[1;31mbusy" + ansiReset + ansiSelectedBG +
		" tail" + ansiReset
	if got := highlightSelectedRow(row, true); got != want {
		t.Fatalf("selected styled row = %q, want %q", got, want)
	}
}

// findRow returns the rendered line containing needle, failing if absent.
func findRow(t *testing.T, out, needle string) string {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, needle) {
			return line
		}
	}
	t.Fatalf("no row containing %q in output:\n%s", needle, out)
	return ""
}

func testLocalHost(rows ...Session) LocalHost {
	return LocalHost{Name: "local", Sessions: rows}
}

// stripOSC removes every OSC sequence (ESC ] … BEL or ESC \\), such as an
// OSC 8 hyperlink's open and close, leaving SGR in place.
func stripOSC(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		if s[i] == '\033' && i+1 < len(s) && s[i+1] == ']' {
			j := i + 2
			for j < len(s) && s[j] != '\a' && !(s[j] == '\033' && j+1 < len(s) && s[j+1] == '\\') {
				j++
			}
			switch {
			case j >= len(s):
				i = len(s)
			case s[j] == '\a':
				i = j + 1
			default:
				i = j + 2
			}
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

func stripANSI(s string) string {
	s = stripOSC(s)
	var b strings.Builder
	for i := 0; i < len(s); {
		if s[i] == '\033' && i+1 < len(s) && s[i+1] == '[' {
			i += 2
			for i < len(s) && (s[i] < '@' || s[i] > '~') {
				i++
			}
			if i < len(s) {
				i++
			}
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

func assertWholeRowSelected(t *testing.T, row, prefix string) {
	t.Helper()
	if !strings.HasPrefix(row, ansiSelectedBG) {
		t.Fatalf("selected row lacks background prefix: %q", row)
	}
	if !strings.HasPrefix(stripANSI(row), prefix) {
		t.Fatalf("selected row lacks visible prefix %q: %q", prefix, row)
	}
	if !strings.HasSuffix(row, ansiReset) {
		t.Fatalf("selected row lacks final reset: %q", row)
	}
	if strings.Contains(row, ansiInvert) {
		t.Fatalf("selected row still uses reverse video: %q", row)
	}
}

func renderSessionRowForTest(t *testing.T, mode string, s Session, selected bool) string {
	t.Helper()
	sel := ""
	if selected {
		sel = s.ID()
	}
	var b strings.Builder
	RenderAll(&b, mode, testLocalHost(s), nil, sel, nil, 0, 0, "dir")
	return findRow(t, b.String(), s.Name)
}

func stripTrailingReset(s string) string {
	return strings.TrimSuffix(s, ansiReset)
}

func TestSessionRowsHaveOneRightPaddingSpace(t *testing.T) {
	s := Session{
		PID: 42, Name: "padding", NameSource: "user", CWD: "/work/padding",
		Model: "claude-opus-4-8", Status: "busy", Entrypoint: "cli",
		UpdatedAt: time.Now().UnixMilli(), Version: "1.2.3", SessionID: "abcdef123456",
	}
	for _, mode := range []string{"1", "2", "3"} {
		for _, selected := range []bool{false, true} {
			row := stripTrailingReset(renderSessionRowForTest(t, mode, s, selected))
			if !strings.HasSuffix(row, " ") || strings.HasSuffix(row, "  ") {
				t.Errorf("mode %s selected=%v row lacks exactly one trailing space: %q", mode, selected, row)
			}
		}
	}
}

func TestFullRowWithEmptySessionIDHasPlaceholderAndOneRightPaddingSpace(t *testing.T) {
	s := Session{
		PID: 42, Name: "empty-sid", NameSource: "user", CWD: "/work/empty-sid",
		Model: "claude-opus-4-8", Status: "busy", Entrypoint: "cli",
		UpdatedAt: time.Now().UnixMilli(), Version: "1.2.3",
	}
	row := stripTrailingReset(renderSessionRowForTest(t, "1", s, false))
	if !strings.Contains(stripANSI(row), "1.2.3     - ") {
		t.Fatalf("full row with empty SessionID lacks aligned version and placeholder: %q", row)
	}
	if !strings.HasSuffix(row, " ") || strings.HasSuffix(row, "  ") {
		t.Fatalf("full row with empty SessionID lacks exactly one trailing space: %q", row)
	}
}

func findHeaderRow(t *testing.T, out string) string {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "NAME") && strings.Contains(line, "AGE") {
			return line
		}
	}
	t.Fatalf("no table header in output:\n%s", out)
	return ""
}

// tokColumnCell returns the 5-wide TOK field under the header. TOK is %5s,
// so the field starts two columns before the "TOK" label. Indexes are in
// runes: the DIR sort arrow is a 3-byte glyph.
func tokColumnCell(t *testing.T, hdr, row string) string {
	t.Helper()
	return timeColumnCell(t, hdr, row, "TOK")
}

// timeColumnCell returns the 5-wide field for a %5s header label (TOK, AGE,
// SEEN, and their sort-arrow forms). Indexes are in runes: ▲/▼ are 1 rune
// and 3 bytes.
func timeColumnCell(t *testing.T, hdr, row, col string) string {
	t.Helper()
	plainHdr, plainRow := stripANSI(hdr), stripANSI(row)
	label := col
	for _, suf := range []string{"▼", "▲"} {
		if strings.Contains(plainHdr, col+suf) {
			label = col + suf
			break
		}
	}
	byteI := strings.Index(plainHdr, label)
	if byteI < 0 {
		t.Fatalf("%s not in header: %q", col, hdr)
	}
	start := utf8.RuneCountInString(plainHdr[:byteI]) - (5 - utf8.RuneCountInString(label))
	if start < 0 {
		t.Fatalf("%s column start %d: %q", col, start, hdr)
	}
	runes := []rune(plainRow)
	if start+5 > len(runes) {
		t.Fatalf("row shorter than %s column: %q", col, plainRow)
	}
	return string(runes[start : start+5])
}

func TestTableHeadersHaveOneRightPaddingSpace(t *testing.T) {
	for _, mode := range []string{"1", "2", "3"} {
		var b strings.Builder
		RenderAll(&b, mode, testLocalHost(Session{PID: 1, Name: "row", CWD: "/work/row"}), nil, "", nil, 0, 0, "dir")
		hdr := findHeaderRow(t, b.String())
		if !strings.HasSuffix(hdr, " ") || strings.HasSuffix(hdr, "  ") {
			t.Errorf("mode %s header lacks exactly one trailing space: %q", mode, hdr)
		}
	}
}

func TestIntermediateStatusPrecedesModel(t *testing.T) {
	s := Session{
		PID: 42, Name: "ordered", NameSource: "user", CWD: "/work/ordered",
		Model: "claude-opus-4-8", Status: "busy", Entrypoint: "cli",
		UpdatedAt: time.Now().UnixMilli(),
	}
	var b strings.Builder
	RenderAll(&b, "3", testLocalHost(s), nil, "", nil, 0, 0, "dir")
	out := b.String()
	hdr := findHeaderRow(t, out)
	if strings.Index(hdr, "STATUS") >= strings.Index(hdr, "MODEL") {
		t.Fatalf("intermediate header order = %q", hdr)
	}
	row := findRow(t, out, "ordered")
	if strings.Index(row, s.StatusDisplay()) >= strings.Index(row, shortModel(s.Model)) {
		t.Fatalf("intermediate row order = %q", row)
	}
}

func TestSelectedSessionRowsHighlightWholeRow(t *testing.T) {
	now := time.Now().UnixMilli()
	for _, mode := range []string{"1", "2", "3"} {
		s := Session{
			PID: 42, Name: "selected", NameSource: "user", CWD: "/work/selected",
			Status: "busy", Entrypoint: "cli", UpdatedAt: now,
		}
		selectedRow := renderSessionRowForTest(t, mode, s, true)
		assertWholeRowSelected(t, selectedRow, "")

		unselectedRow := renderSessionRowForTest(t, mode, s, false)
		if visualLen(selectedRow) != visualLen(unselectedRow) {
			t.Errorf("mode %s selected width = %d, unselected width = %d", mode, visualLen(selectedRow), visualLen(unselectedRow))
		}
	}
}

func TestSelectedSessionRowPreservesStatusColor(t *testing.T) {
	s := Session{
		PID: 42, Name: "selected", NameSource: "user", CWD: "/work/selected",
		Status: "busy", Entrypoint: "cli", UpdatedAt: time.Now().UnixMilli(),
	}
	row := renderSessionRowForTest(t, "3", s, true)
	if !strings.Contains(row, "\033[1;31m") {
		t.Fatalf("selected row lost busy foreground color: %q", row)
	}
	if !strings.Contains(row, ansiReset+ansiSelectedBG) {
		t.Fatalf("selected row does not restore background after status reset: %q", row)
	}
}

func TestSelectedHeadlessRowsSuppressDim(t *testing.T) {
	now := time.Now().UnixMilli()
	for _, mode := range []string{"1", "2", "3"} {
		s := Session{
			PID: 77, Name: "headless", NameSource: "user", CWD: "/work/headless",
			Status: "busy", Entrypoint: "sdk-cli", StartedAt: now,
		}
		row := renderSessionRowForTest(t, mode, s, true)
		assertWholeRowSelected(t, row, "")
		inner := strings.TrimSuffix(strings.TrimPrefix(row, ansiSelectedBG), ansiReset)
		if strings.Contains(inner, ansiDim) {
			t.Errorf("mode %s selected headless row contains dim wrapper: %q", mode, row)
		}
	}
}

func TestHeadlessRowsDimmed(t *testing.T) {
	now := time.Now().UnixMilli()
	normal := Session{PID: 11111, Name: "my-task", CWD: "/tmp/normaldir",
		Status: "busy", Entrypoint: "cli", UpdatedAt: now, Tmux: "dev:0.0"}
	ghost := Session{PID: 99901, CWD: "/tmp/ghostdir",
		Entrypoint: "sdk-cli", StartedAt: now, Tmux: "dev:0.1"}

	for _, mode := range []string{"1", "2", "3"} {
		var b strings.Builder
		RenderAll(&b, mode, testLocalHost(normal, ghost), nil, "", nil, 0, 0, "dir")
		out := b.String()

		ghostRow := findRow(t, out, "ghostdir")
		if !strings.HasPrefix(ghostRow, ansiDim) {
			t.Errorf("mode %s: headless row not dimmed: %q", mode, ghostRow)
		}
		// A reset before the end would cancel the dim mid-row.
		if inner := strings.TrimSuffix(strings.TrimPrefix(ghostRow, ansiDim), ansiReset); strings.Contains(inner, ansiReset) {
			t.Errorf("mode %s: headless row has mid-row reset: %q", mode, ghostRow)
		}

		normalRow := findRow(t, out, "normaldir")
		if strings.HasPrefix(strings.TrimPrefix(normalRow, "  "), ansiDim) {
			t.Errorf("mode %s: interactive row unexpectedly dimmed: %q", mode, normalRow)
		}
	}
}

func TestDerivedNameDimmed(t *testing.T) {
	now := time.Now().UnixMilli()
	derived := Session{PID: 100, Name: "der-name", NameSource: "derived",
		CWD: "/tmp/derdir", Status: "busy", Entrypoint: "cli", UpdatedAt: now}
	userSet := Session{PID: 200, Name: "usr-name", NameSource: "user",
		CWD: "/tmp/usrdir", Status: "busy", Entrypoint: "cli", UpdatedAt: now}
	fallback := Session{PID: 300, Tmux: "tmux-sess:0.1",
		CWD: "/tmp/fbdir", Status: "busy", Entrypoint: "cli", UpdatedAt: now}

	for _, mode := range []string{"1", "2", "3"} {
		var b strings.Builder
		RenderAll(&b, mode, testLocalHost(derived, userSet, fallback), nil, "", nil, 0, 0, "dir")
		out := b.String()

		if row := findRow(t, out, "derdir"); !strings.Contains(row, ansiDim+"der-name") {
			t.Errorf("mode %s: derived name not dimmed: %q", mode, row)
		}
		if row := findRow(t, out, "usrdir"); strings.Contains(row, ansiDim+"usr-name") {
			t.Errorf("mode %s: user-set name unexpectedly dimmed: %q", mode, row)
		}
		// A session with nothing but a tmux locator falls all the way through to
		// the "-" placeholder — the tmux session name is never a name fallback.
		row := findRow(t, out, "fbdir")
		if strings.Contains(row, "tmux-sess") && mode != "1" {
			t.Errorf("mode %s: tmux name leaked outside the TMUX column: %q", mode, row)
		}
		if !strings.Contains(row, ansiDim+"-") {
			t.Errorf("mode %s: tmux-only session did not fall back to dimmed %q: %q", mode, "-", row)
		}
	}
}

// A grok row's NAME label carries no tool marker — toolBadge returns "" for
// every row, so a grok row renders with exactly the same NAME layout as a
// claude row.
func TestGrokRowsCarryNoBadgeAfterName(t *testing.T) {
	now := time.Now().UnixMilli()
	claude := Session{PID: 100, Name: "claude-task", NameSource: "user",
		CWD: "/work/claudedir", Status: "busy", Entrypoint: "cli", UpdatedAt: now}
	grok := Session{Tool: toolGrok, PID: 200, Name: "review-fix", NameSource: "user",
		CWD: "/work/xaidir", Entrypoint: "cli", UpdatedAt: now}

	for _, mode := range []string{"1", "2", "3"} {
		var b strings.Builder
		RenderAll(&b, mode, testLocalHost(claude, grok), nil, "", nil, 0, 0, "dir")
		out := b.String()

		grokRow := findRow(t, out, "xaidir")
		if strings.Contains(stripANSI(grokRow), " grok") {
			t.Errorf("mode %s: grok row picked up a badge: %q", mode, grokRow)
		}
		claudeRow := findRow(t, out, "claudedir")
		// Same columns, same widths: a badge on one row but not the other
		// would make the rows disagree on width.
		if a, b := visualLen(grokRow), visualLen(claudeRow); a != b {
			t.Errorf("mode %s: rows disagree on width (%d vs %d): %q / %q", mode, a, b, grokRow, claudeRow)
		}
	}
}

func TestNameCellBadge(t *testing.T) {
	cases := []struct {
		name, label, badge string
		width              int
		nameDim, plain     bool
		wantW              int
		want               string
	}{
		{"no badge is the cell it always was", "abc", "", 6, false, false, 3, "abc   "},
		{"badge adds a separator plus its own width", "abc", "grok", 10, false, false, 8, "abc " + ansiDim + "grok" + ansiReset + "  "},
		{"badge dims even beside a dim label", "abc", "grok", 8, true, false, 8, ansiDim + "abc" + ansiReset + " " + ansiDim + "grok" + ansiReset},
		// A row already dimmed or highlighted as a whole gets no escapes of
		// its own — an embedded reset there cancels the row's attribute.
		{"plain drops every escape", "abc", "grok", 10, true, true, 8, "abc grok  "},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := nameCellTextWidth(c.label, c.badge); got != c.wantW {
				t.Errorf("nameCellTextWidth = %d, want %d", got, c.wantW)
			}
			if got := nameCell(c.label, c.badge, c.width, c.nameDim, c.plain); got != c.want {
				t.Errorf("nameCell = %q, want %q", got, c.want)
			}
		})
	}
}

// A disabled grok row is dimmed as a whole (sessionRowPlain), which is the
// production path through nameCell's plain branch: the badge must survive it
// without introducing a reset that would cancel the row's own dim.
func TestDisabledGrokRowRendersPlainName(t *testing.T) {
	s := Session{Tool: toolGrok, PID: 200, Name: "review-fix", NameSource: "user",
		CWD: "/work/grokdir", Entrypoint: "cli", Disabled: true,
		UpdatedAt: time.Now().UnixMilli()}
	for _, mode := range []string{"1", "2", "3"} {
		// Raw, not stripped: any escape after the label would carry a reset
		// that cancels the row's own dim from there on.
		row := renderSessionRowForTest(t, mode, s, false)
		if !strings.Contains(row, "review-fix") {
			t.Errorf("mode %s: disabled grok row lost its NAME: %q", mode, row)
		}
	}
}

// A grok row with no derived Status takes the same "-" placeholder the MODEL,
// A permission prompt (WaitingFor set, but Status still "busy" — the shape
// Claude Code itself writes) must display as "waiting", not "busy":
// the raw Status field describes the turn as still in flight, but WaitingFor
// non-empty means the session is genuinely blocked on the user, and the
// label should say so without the reason suffix.
func TestStatusDisplayLeadsWithWaitingForAPermissionPrompt(t *testing.T) {
	s := Session{Status: "busy", WaitingFor: "permission prompt"}
	if got := s.StatusDisplay(); got != "waiting" {
		t.Errorf("StatusDisplay() = %q, want %q", got, "waiting")
	}
	if got := statusDisplayColor(s); got != statusColor["waiting"] {
		t.Errorf("statusDisplayColor() = %q, want the waiting color %q", got, statusColor["waiting"])
	}
}

// TMUX and SID columns already use — never a blank cell that reads as a
// broken row, and never "?" (which claims the status is unrecognised).
func TestGrokRowsShowAStatusPlaceholder(t *testing.T) {
	s := Session{Tool: toolGrok, PID: 200, Name: "grok-task", NameSource: "user",
		CWD: "/work/grokdir", Entrypoint: "cli", UpdatedAt: time.Now().UnixMilli()}
	if got := statusCellText(s); got != "-" {
		t.Errorf("statusCellText(grok) = %q, want %q", got, "-")
	}
	if got := statusCellText(Session{Status: "busy"}); got != "busy" {
		t.Errorf("statusCellText(claude) = %q, want %q", got, "busy")
	}
	// A claude row with no status of its own keeps rendering exactly as it did.
	if got := statusCellText(Session{}); got != "" {
		t.Errorf("statusCellText(status-less claude) = %q, want %q", got, "")
	}
}

// Once collectGrokLocal fills Status, render must show it — an IsGrok
// short-circuit that always returns "-" would hide a real idle/busy/waiting.
func TestGrokRowWithDerivedStatusRendersIt(t *testing.T) {
	s := Session{Tool: toolGrok, Status: "busy"}
	if got := statusCellText(s); got != "busy" {
		t.Errorf("statusCellText(grok busy) = %q, want busy", got)
	}
	if got := statusGlyphFor(s); got != statusGlyph["busy"] {
		t.Errorf("statusGlyphFor(grok busy) = %q, want %q", got, statusGlyph["busy"])
	}
	waiting := Session{Tool: toolGrok, Status: "waiting", WaitingFor: "read_file"}
	if got := statusCellText(waiting); got != "waiting" {
		t.Errorf("statusCellText(grok waiting) = %q, want waiting", got)
	}
}

// The minimal view's one-character STATUS must make the same call the wider
// views do: "?" claims the status is unrecognised, which is wrong for a grok
// row that has no derived Status.
func TestGrokRowsShowAStatusPlaceholderGlyph(t *testing.T) {
	if got := statusGlyphFor(Session{Tool: toolGrok}); got != "-" {
		t.Errorf("statusGlyphFor(grok) = %q, want %q", got, "-")
	}
	if got := statusGlyphFor(Session{Status: "busy"}); got != statusGlyph["busy"] {
		t.Errorf("statusGlyphFor(busy) = %q, want %q", got, statusGlyph["busy"])
	}
	// Unchanged for claude: an unknown or absent status is still "?".
	if got := statusGlyphFor(Session{}); got != "?" {
		t.Errorf("statusGlyphFor(status-less claude) = %q, want %q", got, "?")
	}
	if got := statusGlyphFor(Session{Status: "nonsense"}); got != "?" {
		t.Errorf("statusGlyphFor(unknown status) = %q, want %q", got, "?")
	}

	// End to end through the minimal view.
	s := Session{Tool: toolGrok, PID: 200, Name: "grok-task", NameSource: "user",
		CWD: "/work/grokdir", Entrypoint: "cli", UpdatedAt: time.Now().UnixMilli()}
	row := stripANSI(renderSessionRowForTest(t, "2", s, false))
	if strings.Contains(row, "?") {
		t.Errorf("minimal grok row still shows the unknown-status glyph: %q", row)
	}
}

func TestClipLine(t *testing.T) {
	cases := []struct {
		name  string
		in    string
		width int
		want  string
	}{
		{"fits", "hello", 10, "hello"},
		{"exact", "hello", 5, "hello"},
		{"cut", "hello world", 5, "hello"},
		{"escapes not counted", "\033[31mbusy\033[0m  32s", 6, "\033[31mbusy\033[0m  "},
		{"reset survives cut", "\033[31mbusy  32s\033[0m", 4, "\033[31mbusy\033[0m"},
		{"multibyte rune one col", "▶ abcdef", 4, "▶ ab"},
		{"zero width keeps escapes", "\033[2mhi\033[0m", 0, "\033[2m\033[0m"},
	}
	for _, c := range cases {
		if got := clipLine(c.in, c.width); got != c.want {
			t.Errorf("%s: clipLine(%q, %d) = %q, want %q", c.name, c.in, c.width, got, c.want)
		}
	}
}

func TestWriteUsage(t *testing.T) {
	var b strings.Builder
	writeUsage(&b, "", &UsageInfo{
		FiveHour: &usageBucket{Pct: 9, ResetsAt: time.Now().Add(2 * time.Hour)},
		SevenDay: usageBucket{Pct: 13, ResetsAt: time.Now().Add(48 * time.Hour)},
	}, 0)
	out := b.String()
	if lines := strings.Count(out, "\n"); lines != 1 {
		t.Errorf("writeUsage wrote %d lines, want 1: %q", lines, out)
	}
	if !strings.Contains(out, "5h") || !strings.Contains(out, "wk") {
		t.Errorf("missing 5h/wk labels: %q", out)
	}
	if !strings.Contains(out, "9%") || !strings.Contains(out, "13%") {
		t.Errorf("missing percentages: %q", out)
	}
	if !strings.Contains(out, "1h") && !strings.Contains(out, "2h") {
		t.Errorf("missing 5h reset countdown: %q", out)
	}
	if !strings.Contains(out, "1d") && !strings.Contains(out, "2d") {
		t.Errorf("missing weekly reset countdown: %q", out)
	}
	if strings.Contains(out, "cr") {
		t.Errorf("credits segment shown with credits disabled: %q", out)
	}
	if got := strings.Count(out, "█") + strings.Count(out, "░"); got != 2*usageBarMax {
		t.Errorf("bar cells = %d, want %d (2 bars × max width)", got, 2*usageBarMax)
	}
}

func TestWriteUsageScopedWeekly(t *testing.T) {
	var b strings.Builder
	writeUsage(&b, "", &UsageInfo{
		FiveHour:          &usageBucket{Pct: 9, ResetsAt: time.Now().Add(2 * time.Hour)},
		SevenDay:          usageBucket{Pct: 13, ResetsAt: time.Now().Add(48 * time.Hour)},
		WeeklyScoped:      usageBucket{Pct: 10, ResetsAt: time.Now().Add(72 * time.Hour)},
		WeeklyScopedLabel: "Fable",
	}, 0)
	out := b.String()
	if lines := strings.Count(out, "\n"); lines != 1 {
		t.Errorf("writeUsage wrote %d lines, want 1: %q", lines, out)
	}
	if !strings.Contains(out, "Fable") {
		t.Errorf("missing scoped weekly label: %q", out)
	}
	if !strings.Contains(out, "10%") {
		t.Errorf("missing scoped weekly percentage: %q", out)
	}
	if got := strings.Count(out, "█") + strings.Count(out, "░"); got != 3*usageBarMax {
		t.Errorf("bar cells = %d, want %d (3 bars × max width)", got, 3*usageBarMax)
	}
}

func TestWriteUsageCredits(t *testing.T) {
	var b strings.Builder
	writeUsage(&b, "", &UsageInfo{
		FiveHour: &usageBucket{Pct: 9, ResetsAt: time.Now().Add(2 * time.Hour)},
		SevenDay: usageBucket{Pct: 13, ResetsAt: time.Now().Add(48 * time.Hour)},
		Credits:  creditsInfo{Enabled: true, Used: 2550, Limit: 100000, Currency: "USD", DecimalPlaces: 2},
	}, 0)
	out := b.String()
	if lines := strings.Count(out, "\n"); lines != 1 {
		t.Errorf("writeUsage wrote %d lines, want 1: %q", lines, out)
	}
	if !strings.Contains(out, "cr") {
		t.Errorf("missing cr label: %q", out)
	}
	if !strings.Contains(out, "3%") {
		t.Errorf("missing rounded credits percentage: %q", out)
	}
	if !strings.Contains(out, "$26") || strings.Contains(out, "/") {
		t.Errorf("want spent-only figure $26, no limit: %q", out)
	}
}

func TestWriteUsageAdaptiveWidth(t *testing.T) {
	u := &UsageInfo{
		FiveHour: &usageBucket{Pct: 9, ResetsAt: time.Now().Add(2 * time.Hour)},
		SevenDay: usageBucket{Pct: 13, ResetsAt: time.Now().Add(48 * time.Hour)},
	}
	bars := func(cols int) int {
		var b strings.Builder
		writeUsage(&b, "", u, cols)
		return strings.Count(b.String(), "█") + strings.Count(b.String(), "░")
	}
	if got := bars(200); got != 2*usageBarMax {
		t.Errorf("wide terminal: bar cells = %d, want %d", got, 2*usageBarMax)
	}
	if got := bars(35); got >= 2*usageBarMax || got < 2*usageBarMin {
		t.Errorf("narrow terminal: bar cells = %d, want shrunk into [%d, %d)", got, 2*usageBarMin, 2*usageBarMax)
	}
	if got := bars(10); got != 2*usageBarMin {
		t.Errorf("tiny terminal: bar cells = %d, want floor %d", got, 2*usageBarMin)
	}
}

func TestDedupeAccounts(t *testing.T) {
	// Fresh non-nil snapshots; identity (pointer) matters for "first wins".
	info := func() *UsageInfo { return &UsageInfo{} }

	t.Run("same email local and remote collapse, local wins", func(t *testing.T) {
		localInfo := info()
		// Case difference proves the dedupe key is lowercased.
		local := AccountUsage{Account: "Dev@Example.com", Info: localInfo}
		remotes := []RemoteResult{
			{Name: "pi", Usage: &AccountUsage{Account: "dev@example.com", Info: info()}},
		}
		got := dedupeAccounts(local, nil, remotes)
		if len(got) != 1 {
			t.Fatalf("len = %d, want 1: %#v", len(got), got)
		}
		if got[0].label != "Dev" {
			t.Errorf("label = %q, want local-part %q", got[0].label, "Dev")
		}
		if got[0].info != localInfo {
			t.Error("first occurrence (local) should win the shared account")
		}
	})

	t.Run("distinct emails render both, labeled by local-part", func(t *testing.T) {
		local := AccountUsage{Account: "andy@work.com", Info: info()}
		remotes := []RemoteResult{
			{Name: "pi", Usage: &AccountUsage{Account: "bot@ci.com", Info: info()}},
		}
		got := dedupeAccounts(local, nil, remotes)
		if len(got) != 2 {
			t.Fatalf("len = %d, want 2: %#v", len(got), got)
		}
		if got[0].label != "andy" || got[1].label != "bot" {
			t.Errorf("labels = %q,%q want andy,bot", got[0].label, got[1].label)
		}
	})

	t.Run("unknown accounts never merge, labeled by host name", func(t *testing.T) {
		local := AccountUsage{Account: "andy@work.com", Info: info()}
		remotes := []RemoteResult{
			{Name: "beluga", Usage: &AccountUsage{Account: "", Info: info()}},
			{Name: "walrus", Usage: &AccountUsage{Account: "", Info: info()}},
		}
		got := dedupeAccounts(local, nil, remotes)
		if len(got) != 3 {
			t.Fatalf("len = %d, want 3 (unknowns never merge): %#v", len(got), got)
		}
		if got[1].label != "beluga" || got[2].label != "walrus" {
			t.Errorf("unknown labels = %q,%q want beluga,walrus", got[1].label, got[2].label)
		}
	})

	t.Run("nil Info entries drop without polluting the dedupe set", func(t *testing.T) {
		// local's account is nil-Info (dropped) — its email must not pre-claim
		// the dedupe key, so the later live snapshot for the same account shows.
		local := AccountUsage{Account: "bot@ci.com", Info: nil}
		remotes := []RemoteResult{
			{Name: "old", Usage: nil}, // pre-propagation server
			{Name: "live", Usage: &AccountUsage{Account: "bot@ci.com", Info: info()}},
		}
		got := dedupeAccounts(local, nil, remotes)
		if len(got) != 1 {
			t.Fatalf("len = %d, want 1 (only the live snapshot): %#v", len(got), got)
		}
		if got[0].label != "bot" {
			t.Errorf("label = %q, want bot", got[0].label)
		}
	})

	t.Run("colliding local-parts fall back to full email", func(t *testing.T) {
		local := AccountUsage{Account: "andy@trecs.aero", Info: info()}
		remotes := []RemoteResult{
			{Name: "pi", Usage: &AccountUsage{Account: "andy@avisoma.com", Info: info()}},
		}
		got := dedupeAccounts(local, nil, remotes)
		if len(got) != 2 {
			t.Fatalf("len = %d, want 2: %#v", len(got), got)
		}
		if got[0].label != "andy@trecs.aero" || got[1].label != "andy@avisoma.com" {
			t.Errorf("labels = %q,%q want full emails on collision", got[0].label, got[1].label)
		}
	})
}

func TestDedupeAccountsKnownAccounts(t *testing.T) {
	info := func() *UsageInfo { return &UsageInfo{} }
	labels := func(lines []accountUsageLine) []string {
		out := make([]string, len(lines))
		for i, l := range lines {
			out[i] = l.label
		}
		return out
	}

	t.Run("a live line always beats a snapshot of the same account", func(t *testing.T) {
		liveInfo := info()
		local := AccountUsage{Account: "andy@avisoma.com", Info: liveInfo}
		remotes := []RemoteResult{{
			Name: "pi",
			// Case difference proves pass 2 uses the same lowercased key as pass 1.
			KnownAccounts: []KnownAccountUsage{{Name: "avisoma", Account: "Andy@Avisoma.com", Info: info()}},
		}}
		got := dedupeAccounts(local, nil, remotes)
		if len(got) != 1 {
			t.Fatalf("labels = %v, want just the live account", labels(got))
		}
		if got[0].info != liveInfo {
			t.Error("snapshot copy displaced the live reading")
		}
	})

	t.Run("an account nobody is logged into still gets a line", func(t *testing.T) {
		local := AccountUsage{Account: "andy@avisoma.com", Info: info()}
		localKnown := []KnownAccountUsage{{Name: "trecs", Account: "andy@trecs.aero", Info: info()}}
		got := dedupeAccounts(local, localKnown, nil)
		if len(got) != 2 {
			t.Fatalf("labels = %v, want the live account plus the snapshot one", labels(got))
		}
		if got[1].label != "andy@trecs.aero" || got[0].label != "andy@avisoma.com" {
			// Colliding local-parts promote to full emails, as for live accounts.
			t.Fatalf("labels = %v, want both promoted to full emails", labels(got))
		}
		if got[1].mine {
			t.Error("a snapshot-derived line must never be marked mine")
		}
	})

	t.Run("two hosts' snapshots of one account collapse to a single line", func(t *testing.T) {
		firstInfo := info()
		remotes := []RemoteResult{
			{Name: "pi", KnownAccounts: []KnownAccountUsage{{Name: "trecs", Account: "andy@trecs.aero", Info: firstInfo}}},
			{Name: "beluga", KnownAccounts: []KnownAccountUsage{{Name: "trecs", Account: "andy@trecs.aero", Info: info()}}},
		}
		got := dedupeAccounts(AccountUsage{}, nil, remotes)
		if len(got) != 1 {
			t.Fatalf("labels = %v, want one merged line", labels(got))
		}
		if got[0].info != firstInfo {
			t.Error("first occurrence (config order) should win")
		}
	})

	t.Run("expired entries survive as placeholders, unknown emails key by name", func(t *testing.T) {
		localKnown := []KnownAccountUsage{
			{Name: "trecs", Account: "andy@trecs.aero", Expired: true},
			// account.json unreadable on both hosts: keyed by snapshot name, so
			// the two collapse rather than each claiming a line.
			{Name: "orphan", Expired: true},
		}
		remotes := []RemoteResult{{Name: "pi", KnownAccounts: []KnownAccountUsage{{Name: "orphan", Expired: true}}}}
		got := dedupeAccounts(AccountUsage{}, localKnown, remotes)
		if len(got) != 2 {
			t.Fatalf("labels = %v, want trecs + one orphan", labels(got))
		}
		for _, l := range got {
			if l.placeholder != usageExpiredText || l.info != nil {
				t.Fatalf("line %q = %#v, want an expired placeholder", l.label, l)
			}
		}
		if got[0].label != "andy" || got[1].label != "orphan" {
			t.Fatalf("labels = %v, want [andy orphan]", labels(got))
		}
	})

	t.Run("a transient failure gets its own placeholder, not auth expired", func(t *testing.T) {
		// The whole point of the split: a throttle must not read as a dead
		// credential, or the user goes off to re-login over nothing.
		localKnown := []KnownAccountUsage{
			{Name: "trecs", Account: "andy@trecs.aero", Reason: "rate limited"},
			{Name: "spare", Account: "andy@spare.dev", Reason: "unreachable"},
		}
		got := dedupeAccounts(AccountUsage{}, localKnown, nil)
		if len(got) != 2 {
			t.Fatalf("labels = %v, want both accounts kept", labels(got))
		}
		if got[0].placeholder != "rate limited" || got[1].placeholder != "unreachable" {
			t.Fatalf("placeholders = %q/%q, want each failure's own reason", got[0].placeholder, got[1].placeholder)
		}
	})

	t.Run("a stale entry keeps its numbers and is marked", func(t *testing.T) {
		localKnown := []KnownAccountUsage{{
			Name: "trecs", Account: "andy@trecs.aero", Info: info(), Stale: true, Reason: "rate limited",
		}}
		got := dedupeAccounts(AccountUsage{}, localKnown, nil)
		if len(got) != 1 || got[0].info == nil {
			t.Fatalf("got %#v, want the carried-forward numbers", got)
		}
		if !got[0].stale {
			t.Error("stale numbers must be marked, or they pass as live")
		}
		if got[0].placeholder != "" {
			t.Errorf("placeholder = %q, want bars instead", got[0].placeholder)
		}
	})

	t.Run("a stale live line is marked but still wins its slot", func(t *testing.T) {
		// newUsageFetcher re-serves the live account's numbers through a throttle,
		// so a pass-1 line can be carried-forward now too. The marker is the only
		// change: precedence is untouched, so this line still beats any host's
		// snapshot copy of the same account — showing your OWN account's
		// last-known reading is the point of that rule, however old it is.
		local := AccountUsage{Account: "andy@trecs.aero", Info: info(), Stale: true}
		localKnown := []KnownAccountUsage{{
			Name: "trecs", Account: "andy@trecs.aero", Info: info(),
		}}
		got := dedupeAccounts(local, localKnown, nil)
		if len(got) != 1 {
			t.Fatalf("labels = %v, want the snapshot copy still shadowed by the live line", labels(got))
		}
		if !got[0].stale {
			t.Error("carried-forward live numbers must be marked, or they pass as live")
		}
		if !got[0].mine {
			t.Error("staleness must not cost the live line its mine flag")
		}
		if got[0].info == nil || got[0].placeholder != "" {
			t.Errorf("got %#v, want the carried-forward bars", got[0])
		}
	})

	t.Run("a stale remote live line keeps its marker", func(t *testing.T) {
		remotes := []RemoteResult{{Name: "pi", Usage: &AccountUsage{
			Account: "andy@spare.dev", Info: info(), Stale: true,
		}}}
		got := dedupeAccounts(AccountUsage{}, nil, remotes)
		if len(got) != 1 || !got[0].stale {
			t.Fatalf("got %#v, want the remote's carried-forward numbers marked", got)
		}
	})

	t.Run("a fresh live line is not marked", func(t *testing.T) {
		got := dedupeAccounts(AccountUsage{Account: "andy@trecs.aero", Info: info()}, nil, nil)
		if len(got) != 1 || got[0].stale {
			t.Fatalf("got %#v, want an unmarked line", got)
		}
	})

	t.Run("an entry with no info, no expiry and no reason is dropped", func(t *testing.T) {
		// This is the ignored account: /usage reports every account it was told
		// to skip with bare identity and no numbers, so the Ctrl+W picker keeps
		// it as a switch target. It must contribute no header line — and must
		// not claim the dedupe key and silence a later good entry either.
		localKnown := []KnownAccountUsage{{Name: "trecs", Account: "andy@trecs.aero"}}
		remotes := []RemoteResult{{Name: "pi", KnownAccounts: []KnownAccountUsage{
			{Name: "trecs", Account: "andy@trecs.aero", Info: info()},
		}}}
		got := dedupeAccounts(AccountUsage{}, localKnown, remotes)
		if len(got) != 1 || got[0].info == nil {
			t.Fatalf("got %#v, want the one usable snapshot line", got)
		}

		// On its own it produces nothing at all, rather than a blank placeholder.
		if got := dedupeAccounts(AccountUsage{}, localKnown, nil); len(got) != 0 {
			t.Fatalf("got %#v, want no line for an ignored account", got)
		}
	})

	t.Run("degraded fallback: another host's snapshot covers a failed live fetch", func(t *testing.T) {
		// local's own live fetch failed (nil Info → dropped from pass 1) and its
		// own snapshot of that account was never fetched (it is the live one), so
		// only a different host's snapshot can fill the gap.
		local := AccountUsage{Account: "andy@avisoma.com", Info: nil}
		remotes := []RemoteResult{{
			Name:          "pi",
			KnownAccounts: []KnownAccountUsage{{Name: "avisoma", Account: "andy@avisoma.com", Info: info()}},
		}}
		got := dedupeAccounts(local, nil, remotes)
		if len(got) != 1 || got[0].label != "andy" {
			t.Fatalf("labels = %v, want the fallback snapshot line", labels(got))
		}
		if got[0].mine {
			t.Error("the fallback is snapshot data, not this machine's live account")
		}
	})
}

func TestWriteUsageHeaderRendersExpiredPlaceholder(t *testing.T) {
	accounts := []accountUsageLine{
		{label: "avisoma", email: "andy@avisoma.com", info: &UsageInfo{FiveHour: &usageBucket{Pct: 41}}},
		{label: "trecs", email: "andy@trecs.aero", placeholder: usageExpiredText},
	}
	var b strings.Builder
	writeUsageHeader(&b, accounts, nil, nil, nil, 0)
	lines := strings.Split(strings.TrimRight(b.String(), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("lines = %#v, want one per account", lines)
	}
	// Labels are padded to a shared width, so the placeholder starts in the same
	// column the bars do on the line above.
	want := dim("trecs") + "   " + dim(usageExpiredText)
	if lines[1] != want {
		t.Fatalf("expired line = %q, want %q", lines[1], want)
	}
	if !strings.Contains(lines[0], "5h") {
		t.Fatalf("healthy line lost its bars: %q", lines[0])
	}
}

// No 5-hour reading (Anthropic dropped the window): the header has no 5h bar
// at all, not a 0% one, and the weekly bar leads the line — including at a
// narrow width, where the fit search still keeps every remaining label.
func TestWriteUsageHeaderOmitsAbsentFiveHour(t *testing.T) {
	now := time.Now()
	info := &UsageInfo{
		SevenDay:          usageBucket{Pct: 67, ResetsAt: now.Add(3*24*time.Hour + time.Hour)},
		WeeklyScoped:      usageBucket{Pct: 62, ResetsAt: now.Add(3*24*time.Hour + time.Hour)},
		WeeklyScopedLabel: "Fable",
	}
	for _, cols := range []int{0, 80, 40} {
		var b strings.Builder
		writeUsageHeader(&b, []accountUsageLine{{label: "andy", email: "andy@example.com", info: info, mine: true}}, nil, nil, nil, cols)
		got := stripANSI(strings.TrimRight(b.String(), "\n"))
		if strings.Contains(got, "5h") {
			t.Errorf("cols=%d: header = %q, want no 5h bar", cols, got)
		}
		if !strings.HasPrefix(strings.TrimLeft(got, " "), "wk") || !strings.Contains(got, "67%") || !strings.Contains(got, "Fable") {
			t.Errorf("cols=%d: header = %q, want the wk bar first and the Fable bar", cols, got)
		}
	}
	for _, seg := range claudeSegs(info) {
		if seg.label == "5h" {
			t.Errorf("claudeSegs kept a 5h segment for a nil FiveHour: %+v", seg)
		}
	}
}

func TestWriteUsageHeaderExpiredOnlyLineKeepsItsLabel(t *testing.T) {
	// A sole expired line is never bare: dedupeAccounts leaves mine false on
	// snapshot-derived lines, so "auth expired" always says whose.
	accounts := []accountUsageLine{{label: "trecs", email: "andy@trecs.aero", placeholder: usageExpiredText}}
	var b strings.Builder
	writeUsageHeader(&b, accounts, nil, nil, nil, 80)
	if got := strings.TrimRight(b.String(), "\n"); got != dim("trecs")+" "+dim(usageExpiredText) {
		t.Fatalf("sole expired line = %q", got)
	}
}

func TestWriteUsageHeaderNarrowTerminalKeepsExpiredLine(t *testing.T) {
	// The fit search sizes bars against segments; a segment-less line
	// must neither crash it nor be dropped — and must keep its label, or two
	// expired accounts render as two identical, unattributable placeholders.
	accounts := []accountUsageLine{
		{label: "avisoma", email: "andy@avisoma.com", info: &UsageInfo{FiveHour: &usageBucket{Pct: 41}}},
		{label: "trecs", email: "andy@trecs.aero", placeholder: usageExpiredText},
	}
	var b strings.Builder
	writeUsageHeader(&b, accounts, nil, nil, nil, 20)
	lines := strings.Split(strings.TrimRight(b.String(), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("lines = %#v, want one per account", lines)
	}
	// The healthy line sheds its label (that's what the pass is for)...
	if strings.Contains(lines[0], "avisoma") {
		t.Fatalf("healthy line kept its label at cols=20: %q", lines[0])
	}
	// ...while the placeholder keeps its own, since it costs no bar width.
	if lines[1] != dim("trecs")+" "+dim(usageExpiredText) {
		t.Fatalf("expired line = %q, want it labeled trecs", lines[1])
	}
}

func TestWriteUsageHeaderRendersReasonPlaceholder(t *testing.T) {
	// A transient failure with nothing cached says what happened rather than
	// claiming the credential died — and is no more droppable than an expired
	// one, since the account's existence is the point either way.
	accounts := []accountUsageLine{
		{label: "avisoma", email: "andy@avisoma.com", info: &UsageInfo{FiveHour: &usageBucket{Pct: 41}}},
		{label: "trecs", email: "andy@trecs.aero", placeholder: "rate limited"},
	}
	var b strings.Builder
	writeUsageHeader(&b, accounts, nil, nil, nil, 0)
	lines := strings.Split(strings.TrimRight(b.String(), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("lines = %#v, want one per account", lines)
	}
	if want := dim("trecs") + "   " + dim("rate limited"); lines[1] != want {
		t.Fatalf("throttled line = %q, want %q", lines[1], want)
	}
	if strings.Contains(lines[1], usageExpiredText) {
		t.Fatalf("a throttle must not read as a dead credential: %q", lines[1])
	}
}

func TestWriteUsageHeaderMarksStaleNumbers(t *testing.T) {
	accounts := []accountUsageLine{
		{label: "avisoma", email: "andy@avisoma.com", info: &UsageInfo{FiveHour: &usageBucket{Pct: 41}}},
		{label: "trecs", email: "andy@trecs.aero", info: &UsageInfo{FiveHour: &usageBucket{Pct: 63}}, stale: true},
	}
	var b strings.Builder
	writeUsageHeader(&b, accounts, nil, nil, nil, 0)
	lines := strings.Split(strings.TrimRight(b.String(), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("lines = %#v, want one per account", lines)
	}
	// Old numbers still beat no numbers, so the bars stay...
	if !strings.Contains(lines[1], "5h") || !strings.Contains(lines[1], "63%") {
		t.Fatalf("stale line lost its bars: %q", lines[1])
	}
	// ...but they must not pass as live.
	if !strings.HasSuffix(lines[1], " "+dim(usageStaleText)) {
		t.Fatalf("stale line = %q, want it marked at the end", lines[1])
	}
	if strings.Contains(lines[0], usageStaleText) {
		t.Fatalf("fresh line picked up the marker: %q", lines[0])
	}
}

func TestWriteUsageHeaderShowsStaleAge(t *testing.T) {
	now := time.Now()
	accounts := []accountUsageLine{
		{label: "avisoma", email: "andy@avisoma.com", info: &UsageInfo{FiveHour: &usageBucket{Pct: 41}}},
		{
			label: "trecs", email: "andy@trecs.aero",
			info: &UsageInfo{FiveHour: &usageBucket{Pct: 63}}, stale: true,
			fetchedAt: now.Add(-12 * time.Minute),
		},
	}
	var b strings.Builder
	writeUsageHeader(&b, accounts, nil, nil, nil, 0)
	lines := strings.Split(strings.TrimRight(b.String(), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("lines = %#v, want one per account", lines)
	}
	want := usageStaleText + " 12m"
	if !strings.HasSuffix(lines[1], " "+dim(want)) {
		t.Fatalf("stale line = %q, want it suffixed with %q", lines[1], want)
	}
	if strings.Contains(lines[0], usageStaleText) {
		t.Fatalf("fresh line picked up the marker: %q", lines[0])
	}
}

// A longer suffix ("stale 12m" vs "stale") must still be accounted for in
// bar-width sizing at a narrow terminal — render.go's own history documents
// a real prior bug from getting stale-marker sizing wrong (a marker sized
// out of the shared bar width, then clipped away by cropTableFrame).
func TestWriteUsageHeaderStaleAgeSurvivesNarrowWidth(t *testing.T) {
	now := time.Now()
	accounts := []accountUsageLine{
		{
			label: "trecs", email: "andy@trecs.aero", mine: true,
			info: &UsageInfo{FiveHour: &usageBucket{Pct: 63}}, stale: true,
			fetchedAt: now.Add(-3 * time.Hour),
		},
	}
	var b strings.Builder
	writeUsageHeader(&b, accounts, nil, nil, nil, 40)
	line := strings.TrimRight(b.String(), "\n")
	want := usageStaleText + " 3h"
	if !strings.Contains(line, want) {
		t.Fatalf("narrow-width stale line = %q, want it to still contain %q", line, want)
	}
}

func TestWriteUsageHeaderStaleWithoutAgeStaysBare(t *testing.T) {
	accounts := []accountUsageLine{
		{label: "trecs", email: "andy@trecs.aero", info: &UsageInfo{FiveHour: &usageBucket{Pct: 63}}, stale: true},
	}
	var b strings.Builder
	writeUsageHeader(&b, accounts, nil, nil, nil, 0)
	line := strings.TrimRight(b.String(), "\n")
	if !strings.HasSuffix(line, " "+dim(usageStaleText)) {
		t.Fatalf("stale line with zero FetchedAt = %q, want the bare word with no age", line)
	}
}

// A sole line attributable to this machine renders bare — no label at all — and
// that is now a shape a carried-forward reading can take, since newUsageFetcher
// re-serves the live account through a throttle. The marker hangs off the last
// segment while also feeding suffixW into the shared bar width, so the bare
// layout is the one place a sizing surprise could swallow it.
func TestWriteUsageHeaderMarksASoleBareLocalLine(t *testing.T) {
	stale := []accountUsageLine{{
		label: "avisoma", email: "andy@avisoma.com",
		info: &UsageInfo{FiveHour: &usageBucket{Pct: 63}}, mine: true, stale: true,
	}}
	fresh := []accountUsageLine{{
		label: "avisoma", email: "andy@avisoma.com",
		info: &UsageInfo{FiveHour: &usageBucket{Pct: 63}}, mine: true,
	}}
	var a, b strings.Builder
	writeUsageHeader(&a, fresh, nil, nil, nil, 100)
	writeUsageHeader(&b, stale, nil, nil, nil, 100)
	freshLine := strings.TrimRight(a.String(), "\n")
	staleLine := strings.TrimRight(b.String(), "\n")

	if !strings.Contains(staleLine, "5h") || !strings.Contains(staleLine, "63%") {
		t.Fatalf("bare stale line lost its bars: %q", staleLine)
	}
	if !strings.HasSuffix(staleLine, " "+dim(usageStaleText)) {
		t.Fatalf("bare stale line = %q, want the marker at the end", staleLine)
	}
	if strings.Contains(freshLine, usageStaleText) {
		t.Fatalf("fresh bare line picked up the marker: %q", freshLine)
	}
	if strings.Contains(staleLine, "avisoma") {
		t.Fatalf("the marker cost the sole local line its bare layout: %q", staleLine)
	}
}

// The marker hangs off the last segment, which is the one place nothing pads or
// aligns — so a stale line must leave every other line byte-identical.
func TestWriteUsageHeaderStaleMarkerShiftsNoOtherColumn(t *testing.T) {
	fresh := []accountUsageLine{
		{label: "avisoma", email: "andy@avisoma.com", info: &UsageInfo{FiveHour: &usageBucket{Pct: 41}}},
		{label: "trecs", email: "andy@trecs.aero", info: &UsageInfo{FiveHour: &usageBucket{Pct: 63}}},
	}
	stale := []accountUsageLine{
		fresh[0],
		{label: "trecs", email: "andy@trecs.aero", info: &UsageInfo{FiveHour: &usageBucket{Pct: 63}}, stale: true},
	}
	var a, b strings.Builder
	writeUsageHeader(&a, fresh, nil, nil, nil, 100)
	writeUsageHeader(&b, stale, nil, nil, nil, 100)
	freshLines := strings.Split(strings.TrimRight(a.String(), "\n"), "\n")
	staleLines := strings.Split(strings.TrimRight(b.String(), "\n"), "\n")
	if len(freshLines) != len(staleLines) {
		t.Fatalf("line counts differ: %#v vs %#v", freshLines, staleLines)
	}
	if freshLines[0] != staleLines[0] {
		t.Fatalf("the untouched line moved:\n %q\n %q", freshLines[0], staleLines[0])
	}
	if staleLines[1] != freshLines[1]+" "+dim(usageStaleText) {
		t.Fatalf("stale line = %q, want the fresh line plus the marker", staleLines[1])
	}
}

// The marker is what stops carried-forward numbers passing as live, so it has
// to survive the same width clip every other part of the line does. Two
// collision-promoted full-email labels on a narrow terminal is the case that
// breaks when the marker sits outside the bar sizing: the bars fill the whole
// budget, and cropTableFrame's clip then eats the marker, leaving a stale line
// byte-identical to a live one.
func TestWriteUsageHeaderStaleMarkerSurvivesWidthClip(t *testing.T) {
	const cols = 64
	accounts := []accountUsageLine{
		{label: "andy@avisoma.com", email: "andy@avisoma.com", info: &UsageInfo{FiveHour: &usageBucket{Pct: 41}}},
		{label: "andy@trecs.aero", email: "andy@trecs.aero", info: &UsageInfo{FiveHour: &usageBucket{Pct: 63}}, stale: true},
	}
	var b strings.Builder
	writeUsageHeader(&b, accounts, nil, nil, nil, cols)
	lines := strings.Split(strings.TrimRight(b.String(), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("lines = %#v, want one per account", lines)
	}
	// clipLine is what the TUI applies to every rendered line (cropTableFrame).
	clippedFresh, clippedStale := clipLine(lines[0], cols), clipLine(lines[1], cols)
	if !strings.Contains(clippedStale, usageStaleText) {
		t.Fatalf("the clip ate the marker: %q (unclipped %q)", clippedStale, lines[1])
	}
	if !strings.Contains(clippedStale, "63%") {
		t.Fatalf("stale line lost its numbers to the clip: %q", clippedStale)
	}
	if clippedStale == clippedFresh {
		t.Fatalf("stale line renders identically to a live one: %q", clippedStale)
	}
}

// usageLabelShown reports whether a rendered header line starts with full, or
// with a cut of it at least usageLabelMin runes long.
func usageLabelShown(line, full string) bool {
	f := strings.Fields(stripANSI(line))
	return len(f) > 0 && utf8.RuneCountInString(f[0]) >= usageLabelMin && strings.HasPrefix(full, f[0])
}

// usageLineBarW recovers a rendered line's bar width: bar cells over segments.
func usageLineBarW(line string, segs int) int {
	return (strings.Count(line, "█") + strings.Count(line, "░")) / segs
}

// screenshotUsageAccounts is the header from Andy's ~80-column iTerm: four
// Claude lines with 5h / wk / Fable / cr, two of them expired placeholders
// filled from a remote, so they carry "auth expired · via agent-workstation".
func screenshotUsageAccounts(now time.Time) []accountUsageLine {
	info := func(p float64) *UsageInfo {
		return &UsageInfo{
			FiveHour:          &usageBucket{Pct: p, ResetsAt: now.Add(2*time.Hour + 10*time.Minute)},
			SevenDay:          usageBucket{Pct: 13, ResetsAt: now.Add(3*24*time.Hour + time.Hour)},
			WeeklyScoped:      usageBucket{Pct: 10, ResetsAt: now.Add(5*24*time.Hour + time.Hour)},
			WeeklyScopedLabel: "Fable",
			Credits:           creditsInfo{Enabled: true, Limit: 200000, Used: 112300, DecimalPlaces: 2},
		}
	}
	return []accountUsageLine{
		{label: "askerla", email: "a@askerla.com", info: info(42), mine: true},
		{label: "avisoma", email: "andy@avisoma.com", info: info(7), via: "agent-workstation", deadLocal: true, fetchedAt: now.Add(-time.Minute)},
		{label: "vnaus", email: "v@naus.lt", info: info(55)},
		{label: "trecs", email: "andy@trecs.aero", info: info(3), via: "agent-workstation", deadLocal: true, fetchedAt: now.Add(-time.Minute)},
	}
}

// writeUsageHeader's fit search: the label and the marker both stay visible
// while some layout fits (full marker, then the one-word marker, then bars
// under usageBarMin), and only when none does do labels drop as they always
// did. Every check reads the line as the TUI shows it, after clipLine.
func TestWriteUsageHeaderFitTiers(t *testing.T) {
	now := time.Now()
	plain := func(pct float64) *UsageInfo { return &UsageInfo{FiveHour: &usageBucket{Pct: pct}} }
	render := func(accounts []accountUsageLine, cols int) []string {
		var b strings.Builder
		writeUsageHeader(&b, accounts, nil, nil, nil, cols)
		lines := strings.Split(strings.TrimRight(b.String(), "\n"), "\n")
		if len(lines) != len(accounts) {
			t.Fatalf("cols=%d: lines = %#v, want one per account", cols, lines)
		}
		if cols > 0 {
			for i := range lines {
				lines[i] = clipLine(lines[i], cols)
			}
		}
		return lines
	}
	// Three labels where "avisoma" and "avisual" share four runes: they can be
	// cut to 5 or 6, never to 3 or 4. Two segments (5h, wk), no trailers.
	similar := []accountUsageLine{
		{label: "avisoma", email: "andy@avisoma.com", info: plain(41)},
		{label: "avisual", email: "andy@avisual.io", info: plain(52)},
		{label: "trecs", email: "andy@trecs.aero", info: plain(63)},
	}
	cases := []struct {
		name     string
		accounts []accountUsageLine
		cols     int
		check    func(t *testing.T, lines []string)
	}{
		{
			name: "screenshot at 80 cols keeps a label on every line", accounts: screenshotUsageAccounts(now), cols: 80,
			check: func(t *testing.T, lines []string) {
				for i, full := range []string{"askerla", "avisoma", "vnaus", "trecs"} {
					if !usageLabelShown(lines[i], full) {
						t.Errorf("line %d lost its label %q: %q", i, full, stripANSI(lines[i]))
					}
				}
			},
		},
		{
			name: "tier 3: full labels, one-word marker, bars under usageBarMin", accounts: screenshotUsageAccounts(now), cols: 80,
			check: func(t *testing.T, lines []string) {
				for i, want := range []string{"askerla", "avisoma", "vnaus  ", "trecs  "} {
					if !strings.HasPrefix(stripANSI(lines[i]), want+" ") {
						t.Errorf("line %d = %q, want it to start with %q", i, stripANSI(lines[i]), want)
					}
					if b := usageLineBarW(lines[i], 4); b >= usageBarMin || b < 1 {
						t.Errorf("line %d bar width = %d, want 1..%d", i, b, usageBarMin-1)
					}
				}
				for _, i := range []int{1, 3} {
					if !strings.HasSuffix(lines[i], " "+dim("expired")) {
						t.Errorf("dead line %d = %q, want it to end with the compact marker", i, stripANSI(lines[i]))
					}
				}
				for _, i := range []int{0, 2} {
					if strings.Contains(lines[i], "expired") || strings.Contains(lines[i], "via") {
						t.Errorf("healthy line %d picked up a marker: %q", i, stripANSI(lines[i]))
					}
				}
			},
		},
		{
			name: "tier 4: nothing fits, labels drop and the full marker stays", accounts: screenshotUsageAccounts(now), cols: 64,
			check: func(t *testing.T, lines []string) {
				for i, l := range lines {
					if !strings.HasPrefix(stripANSI(l), "wk ") {
						t.Errorf("line %d = %q, want no label", i, stripANSI(l))
					}
					if b := usageLineBarW(l, 4); b != usageBarMin {
						t.Errorf("line %d bar width = %d, want usageBarMin", i, b)
					}
					if strings.Contains(l, dim("expired")) {
						t.Errorf("line %d took the compact marker: %q", i, stripANSI(l))
					}
				}
				// Unclipped, the dead lines still end with the whole marker.
				var b strings.Builder
				writeUsageHeader(&b, screenshotUsageAccounts(now), nil, nil, nil, 64)
				raw := strings.Split(strings.TrimRight(b.String(), "\n"), "\n")
				if want := " " + dim(usageExpiredText+" · via agent-workstation"); !strings.HasSuffix(raw[1], want) {
					t.Errorf("dead line = %q, want the full marker before the clip", stripANSI(raw[1]))
				}
			},
		},
		{
			name: "cut keeps similar labels apart", accounts: similar, cols: 33,
			check: func(t *testing.T, lines []string) {
				for i, want := range []string{"aviso", "avisu", "trecs"} {
					if !strings.HasPrefix(lines[i], dim(want)+" ") {
						t.Errorf("line %d = %q, want label %q", i, stripANSI(lines[i]), want)
					}
					if b := usageLineBarW(lines[i], 2); b != usageBarMin {
						t.Errorf("line %d bar width = %d, want usageBarMin", i, b)
					}
				}
			},
		},
		{
			name: "tier 3 keeps the widest label that fits over wider bars", accounts: similar, cols: 31,
			check: func(t *testing.T, lines []string) {
				for i, want := range []string{"avisoma", "avisual", "trecs"} {
					if !strings.HasPrefix(stripANSI(lines[i]), want+" ") {
						t.Errorf("line %d = %q, want label %q", i, stripANSI(lines[i]), want)
					}
					if b := usageLineBarW(lines[i], 2); b >= usageBarMin {
						t.Errorf("line %d bar width = %d, want under usageBarMin", i, b)
					}
				}
			},
		},
		{
			name: "tier 3 cut stops before a clash", accounts: similar, cols: 27,
			check: func(t *testing.T, lines []string) {
				for i, want := range []string{"aviso", "avisu", "trecs"} {
					if !strings.HasPrefix(lines[i], dim(want)+" ") {
						t.Errorf("line %d = %q, want label %q", i, stripANSI(lines[i]), want)
					}
					if b := usageLineBarW(lines[i], 2); b != 1 {
						t.Errorf("line %d bar width = %d, want 1", i, b)
					}
				}
			},
		},
		{
			name: "very narrow drops labels as before", accounts: similar, cols: 24,
			check: func(t *testing.T, lines []string) {
				for i, l := range lines {
					if !strings.HasPrefix(stripANSI(l), "wk ") {
						t.Errorf("line %d = %q, want no label", i, stripANSI(l))
					}
				}
			},
		},
		{
			name: "placeholder takes the same cut",
			accounts: []accountUsageLine{
				{label: "avisoma", email: "andy@avisoma.com", info: plain(41)},
				{label: "trecs-old", email: "andy@trecs.aero", placeholder: usageExpiredText},
			},
			cols: 31,
			check: func(t *testing.T, lines []string) {
				if !strings.HasPrefix(lines[0], dim("avi")+" ") {
					t.Errorf("segment line = %q, want label avi", stripANSI(lines[0]))
				}
				if want := dim("tre") + " " + dim(usageExpiredText); lines[1] != want {
					t.Errorf("placeholder = %q, want %q", lines[1], want)
				}
			},
		},
		{
			name: "wide terminal is unchanged", accounts: screenshotUsageAccounts(now), cols: 200,
			check: func(t *testing.T, lines []string) {
				// cols 0 never enters the fit search; at 200 tier 1 fits at full
				// width, so the two must match byte for byte.
				var b strings.Builder
				writeUsageHeader(&b, screenshotUsageAccounts(now), nil, nil, nil, 0)
				if want := strings.Split(strings.TrimRight(b.String(), "\n"), "\n"); strings.Join(lines, "\n") != strings.Join(want, "\n") {
					t.Fatalf("wide header changed:\n%q\nwant\n%q", lines, want)
				}
				if !strings.HasPrefix(lines[0], dim("askerla")+" ") || usageLineBarW(lines[0], 4) != usageBarMax {
					t.Errorf("wide line = %q, want the full label and usageBarMax bars", stripANSI(lines[0]))
				}
				if want := " " + dim(usageExpiredText+" · via agent-workstation"); !strings.HasSuffix(lines[1], want) {
					t.Errorf("wide dead line = %q, want the full marker", stripANSI(lines[1]))
				}
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.check(t, render(c.accounts, c.cols))
		})
	}
}

func TestUsageLineMarkerShort(t *testing.T) {
	now := time.Now()
	for _, c := range []struct {
		a    accountUsageLine
		want string
	}{
		{accountUsageLine{}, ""},
		{accountUsageLine{stale: true, fetchedAt: now.Add(-time.Hour)}, "stale"},
		{accountUsageLine{via: "ws", fetchedAt: now.Add(-time.Minute)}, "via"},
		{accountUsageLine{via: "ws", fetchedAt: now.Add(-usageNumbersStaleAfter - time.Minute)}, "stale"},
		{accountUsageLine{via: "ws", deadLocal: true, fetchedAt: now.Add(-time.Minute)}, "expired"},
		{accountUsageLine{deadLocal: true}, ""},
	} {
		if got := usageLineMarkerShort(c.a, now); got != c.want {
			t.Errorf("usageLineMarkerShort(%+v) = %q, want %q", c.a, got, c.want)
		}
		if (usageLineMarker(c.a, now) == "") != (c.want == "") {
			t.Errorf("short and full markers disagree on having one: %+v", c.a)
		}
	}
}

// A cut must never leave a foreign Codex or Grok label as a bare provider
// tag: "codex bob" cut to "codex" would read as this machine's own account.
func TestWriteUsageHeaderCutKeepsForeignProviderLabel(t *testing.T) {
	plain := func(pct float64) *UsageInfo { return &UsageInfo{FiveHour: &usageBucket{Pct: pct}} }
	accounts := []accountUsageLine{
		{label: "avisoma", email: "andy@avisoma.com", info: plain(41)},
		{label: "trecs", email: "andy@trecs.aero", info: plain(63)},
	}
	codex := []codexAccountLine{{label: "bob", info: &CodexUsageInfo{Windows: []codexWindow{{Label: "wk", Pct: 20}}}}}
	render := func(cols int) string {
		var b strings.Builder
		writeUsageHeader(&b, accounts, codex, nil, nil, cols)
		lines := strings.Split(strings.TrimRight(b.String(), "\n"), "\n")
		if len(lines) != 3 {
			t.Fatalf("cols=%d: lines = %#v", cols, lines)
		}
		return stripANSI(clipLine(lines[2], cols))
	}
	// cols 34 would fit tier 1 with labels cut to 6 runes, which is "codex".
	// That width is not allowed, so the label keeps at least "codex b".
	for _, cols := range []int{35, 34, 33} {
		if line := render(cols); !strings.HasPrefix(line, "codex b") {
			t.Errorf("cols=%d: codex line = %q, want its label to keep at least %q", cols, line, "codex b")
		}
	}
	// Nothing fits: labels drop on every segmented line, as before.
	if line := render(24); strings.HasPrefix(line, "codex") || !strings.HasPrefix(line, "wk ") {
		t.Errorf("narrow codex line = %q, want the label dropped", line)
	}
}

func TestRenderHeaderShowsKnownAccountsFromLocalAndRemote(t *testing.T) {
	local := LocalHost{Name: "workstation", Sessions: []Session{{PID: 1, CWD: "/local-dir"}}}
	remotes := []RemoteResult{{
		Name:          "beluga",
		Sessions:      []Session{{PID: 2, Host: "beluga", CWD: "/remote-dir"}},
		Usage:         &AccountUsage{Account: "bot@ci.com", Info: &UsageInfo{FiveHour: &usageBucket{Pct: 12}}},
		KnownAccounts: []KnownAccountUsage{{Name: "trecs", Account: "andy@trecs.aero", Expired: true}},
	}}
	localUsage := &LocalUsage{
		Claude: &AccountUsage{Account: "andy@avisoma.com", Info: &UsageInfo{FiveHour: &usageBucket{Pct: 41}}},
		KnownAccounts: []KnownAccountUsage{
			// Already live on beluga: the live line wins, no second line here.
			{Name: "ci", Account: "bot@ci.com", Info: &UsageInfo{FiveHour: &usageBucket{Pct: 99}}},
			{Name: "spare", Account: "andy@spare.dev", Info: &UsageInfo{FiveHour: &usageBucket{Pct: 5}}},
		},
	}
	var b strings.Builder
	RenderAll(&b, "1", local, remotes, "", localUsage, 0, 0, "dir")
	lines := headerUsageLines(b.String())
	if len(lines) != 4 {
		t.Fatalf("header lines = %#v, want live andy + live bot + known spare + expired trecs", lines)
	}
	// Every "andy" local-part collides, so those three promote to full emails —
	// which makes each expected label unique to exactly one line.
	for i, want := range []string{"andy@avisoma.com", "bot", "andy@spare.dev", "andy@trecs.aero"} {
		if !strings.Contains(lines[i], want) {
			t.Fatalf("line %d = %q, want it labeled %q", i, lines[i], want)
		}
	}
	if strings.Contains(lines[1], "99") {
		t.Fatalf("snapshot copy displaced beluga's live reading: %q", lines[1])
	}
	if !strings.Contains(lines[3], usageExpiredText) {
		t.Fatalf("expired known account = %q, want the placeholder", lines[3])
	}
}

// headerUsageLines returns the account bar lines a full-view render emits: line
// 0 is the title, then the usage lines, then a blank separator. It slices out
// everything between the title and that blank line.
func headerUsageLines(out string) []string {
	lines := strings.Split(out, "\n")
	var usage []string
	for _, l := range lines[1:] {
		if strings.TrimSpace(l) == "" {
			break
		}
		usage = append(usage, l)
	}
	return usage
}

func TestRenderHeaderSingleAccountRendersBareLine(t *testing.T) {
	// Zero ResetsAt keeps formatUntil deterministic (""), so the byte
	// comparison against the bare writeUsage output can't flake on a clock tick.
	info := &UsageInfo{FiveHour: &usageBucket{Pct: 9}, SevenDay: usageBucket{Pct: 13}}
	var out bytes.Buffer
	RenderAll(&out, "1", LocalHost{Name: "local", Sessions: []Session{{PID: 1, CWD: "/w"}}},
		nil, "", &LocalUsage{Claude: &AccountUsage{Account: "andy@work.com", Info: info}}, 0, 0, "dir")

	usage := headerUsageLines(out.String())
	if len(usage) != 1 {
		t.Fatalf("single account rendered %d usage lines, want 1: %#v", len(usage), usage)
	}
	var bare strings.Builder
	writeUsage(&bare, "", info, 0)
	want := strings.TrimRight(bare.String(), "\n")
	if usage[0] != want {
		t.Errorf("single-account line = %q, want bare (no label) %q", usage[0], want)
	}
}

func TestRenderHeaderSoleForeignRemoteKeepsLabel(t *testing.T) {
	// Local usage never fetched, one remote on a different account: the lone
	// line must keep its label or the remote's limits masquerade as local's.
	info := &UsageInfo{FiveHour: &usageBucket{Pct: 50}, SevenDay: usageBucket{Pct: 20}}
	local := LocalHost{Name: "local", Sessions: []Session{{PID: 1, CWD: "/w"}}}
	remotes := []RemoteResult{
		{Name: "pi", Usage: &AccountUsage{Account: "bot@ci.com", Info: info}},
	}
	var out bytes.Buffer
	RenderAll(&out, "1", local, remotes, "", &LocalUsage{Claude: &AccountUsage{Account: "andy@work.com", Info: nil}}, 0, 0, "dir")

	usage := headerUsageLines(out.String())
	if len(usage) != 1 {
		t.Fatalf("sole remote rendered %d usage lines, want 1: %#v", len(usage), usage)
	}
	if !strings.HasPrefix(usage[0], dim("bot")+" ") {
		t.Errorf("sole foreign-remote line must keep its label: %q", usage[0])
	}
}

func TestRenderHeaderSoleLocalUnknownEmailRendersBare(t *testing.T) {
	// Identity read failure ("" account) on the only line — still this
	// machine's own limits, so the pre-propagation bare layout applies.
	info := &UsageInfo{FiveHour: &usageBucket{Pct: 9}, SevenDay: usageBucket{Pct: 13}}
	var out bytes.Buffer
	RenderAll(&out, "1", LocalHost{Name: "local", Sessions: []Session{{PID: 1, CWD: "/w"}}},
		nil, "", &LocalUsage{Claude: &AccountUsage{Account: "", Info: info}}, 0, 0, "dir")

	usage := headerUsageLines(out.String())
	if len(usage) != 1 {
		t.Fatalf("rendered %d usage lines, want 1: %#v", len(usage), usage)
	}
	var bare strings.Builder
	writeUsage(&bare, "", info, 0)
	if want := strings.TrimRight(bare.String(), "\n"); usage[0] != want {
		t.Errorf("sole local line = %q, want bare %q", usage[0], want)
	}
}

func TestRenderHeaderMultiAccountLabelsEachLine(t *testing.T) {
	mk := func(five float64) *UsageInfo {
		return &UsageInfo{FiveHour: &usageBucket{Pct: five}, SevenDay: usageBucket{Pct: 20}}
	}
	local := LocalHost{Name: "local", Sessions: []Session{{PID: 1, CWD: "/w"}}}
	remotes := []RemoteResult{
		{Name: "pi", Usage: &AccountUsage{Account: "bot@ci.com", Info: mk(50)}},
	}
	var out bytes.Buffer
	RenderAll(&out, "1", local, remotes, "", &LocalUsage{Claude: &AccountUsage{Account: "andy@work.com", Info: mk(9)}}, 0, 0, "dir")

	usage := headerUsageLines(out.String())
	if len(usage) != 2 {
		t.Fatalf("two accounts rendered %d usage lines, want 2: %#v", len(usage), usage)
	}
	if !strings.HasPrefix(usage[0], dim("andy")+" ") {
		t.Errorf("first account line missing local-part label prefix: %q", usage[0])
	}
	if !strings.HasPrefix(usage[1], dim("bot")+" ") {
		t.Errorf("second account line missing remote host label prefix: %q", usage[1])
	}
}

func TestRenderHeaderMultiAccountColumnsAlign(t *testing.T) {
	// 0% vs 93%: a single- vs double-digit percentage on the first segment
	// used to shift every segment after it out of column on the wider row.
	mk := func(five float64) *UsageInfo {
		return &UsageInfo{FiveHour: &usageBucket{Pct: five}, SevenDay: usageBucket{Pct: 20}}
	}
	local := LocalHost{Name: "local", Sessions: []Session{{PID: 1, CWD: "/w"}}}
	remotes := []RemoteResult{
		{Name: "pi", Usage: &AccountUsage{Account: "bot@ci.com", Info: mk(93)}},
	}
	var out bytes.Buffer
	RenderAll(&out, "1", local, remotes, "", &LocalUsage{Claude: &AccountUsage{Account: "andy@work.com", Info: mk(0)}}, 0, 0, "dir")

	usage := headerUsageLines(out.String())
	if len(usage) != 2 {
		t.Fatalf("two accounts rendered %d usage lines, want 2: %#v", len(usage), usage)
	}
	plain0, plain1 := stripANSI(usage[0]), stripANSI(usage[1])
	i0, i1 := strings.Index(plain0, "wk"), strings.Index(plain1, "wk")
	if i0 < 0 || i1 < 0 {
		t.Fatalf("wk segment missing: %q / %q", plain0, plain1)
	}
	if i0 != i1 {
		t.Errorf("wk column misaligned: line0 col %d (%q), line1 col %d (%q)", i0, plain0, i1, plain1)
	}
}

func TestWriteCodexUsage(t *testing.T) {
	var b strings.Builder
	writeCodexUsage(&b, "codex", &CodexUsageInfo{
		Windows: []codexWindow{
			{Label: "5h", Pct: 42, ResetsAt: time.Now().Add(2 * time.Hour)},
			{Label: "wk", Pct: 96, ResetsAt: time.Now().Add(48 * time.Hour)},
		},
	}, 0)
	out := b.String()
	if lines := strings.Count(out, "\n"); lines != 1 {
		t.Errorf("writeCodexUsage wrote %d lines, want 1: %q", lines, out)
	}
	if !strings.HasPrefix(out, dim("codex")+" ") {
		t.Errorf("missing dim codex label: %q", out)
	}
	if !strings.Contains(out, "5h") || !strings.Contains(out, "wk") {
		t.Errorf("missing window labels: %q", out)
	}
	if !strings.Contains(out, "42%") || !strings.Contains(out, "96%") {
		t.Errorf("missing percentages: %q", out)
	}
	// 96% is in the red band, matching writeUsage's coloring via the shared helper.
	if !strings.Contains(out, colorize(usageColor(96), usageBar(96, usageBarMax))) {
		t.Errorf("codex 96%% window not colored like writeUsage: %q", out)
	}
	if got := strings.Count(out, "█") + strings.Count(out, "░"); got != 2*usageBarMax {
		t.Errorf("bar cells = %d, want %d (2 windows × max width)", got, 2*usageBarMax)
	}
}

func TestWriteCodexUsageEmpty(t *testing.T) {
	var b strings.Builder
	writeCodexUsage(&b, "codex", nil, 0)
	writeCodexUsage(&b, "codex", &CodexUsageInfo{}, 0) // non-nil but no windows
	if b.Len() != 0 {
		t.Errorf("writeCodexUsage(nil/empty) wrote %q, want nothing", b.String())
	}
}

func TestWriteCodexUsageNoResetOmitsTrailer(t *testing.T) {
	// A window with a zero reset time renders the bar and percentage but no
	// countdown trailer (no misleading "<1m"), and leaves no trailing space.
	var b strings.Builder
	writeCodexUsage(&b, "codex", &CodexUsageInfo{
		Windows: []codexWindow{{Label: "wk", Pct: 12}}, // ResetsAt zero
	}, 0)
	out := strings.TrimSuffix(b.String(), "\n")
	if strings.Contains(out, "<1m") {
		t.Errorf("zero-reset window rendered a misleading countdown: %q", out)
	}
	if !strings.Contains(out, "12%") {
		t.Errorf("missing percentage: %q", out)
	}
	if strings.HasSuffix(out, " ") {
		t.Errorf("zero-reset window left a trailing space: %q", out)
	}
}

func TestDedupeCodexAccounts(t *testing.T) {
	// Mirrors TestDedupeAccounts: the resolution logic is identical, only the
	// snapshot type and remote source field (r.CodexUsage) differ.
	info := func() *CodexUsageInfo { return &CodexUsageInfo{} }

	t.Run("same email local and remote collapse, local wins", func(t *testing.T) {
		localInfo := info()
		local := CodexAccountUsage{Account: "Dev@Example.com", Info: localInfo}
		remotes := []RemoteResult{
			{Name: "pi", CodexUsage: &CodexAccountUsage{Account: "dev@example.com", Info: info()}},
		}
		got := dedupeCodexAccounts(local, remotes)
		if len(got) != 1 {
			t.Fatalf("len = %d, want 1: %#v", len(got), got)
		}
		if got[0].label != "Dev" {
			t.Errorf("label = %q, want local-part %q", got[0].label, "Dev")
		}
		if got[0].info != localInfo {
			t.Error("first occurrence (local) should win the shared account")
		}
		if !got[0].mine {
			t.Error("local account line should be mine")
		}
	})

	t.Run("distinct emails render both, labeled by local-part", func(t *testing.T) {
		local := CodexAccountUsage{Account: "andy@work.com", Info: info()}
		remotes := []RemoteResult{
			{Name: "pi", CodexUsage: &CodexAccountUsage{Account: "bot@ci.com", Info: info()}},
		}
		got := dedupeCodexAccounts(local, remotes)
		if len(got) != 2 {
			t.Fatalf("len = %d, want 2: %#v", len(got), got)
		}
		if got[0].label != "andy" || got[1].label != "bot" {
			t.Errorf("labels = %q,%q want andy,bot", got[0].label, got[1].label)
		}
		if !got[0].mine || got[1].mine {
			t.Errorf("mine = %v,%v want true (local),false (foreign)", got[0].mine, got[1].mine)
		}
	})

	t.Run("unknown accounts never merge, labeled by host name", func(t *testing.T) {
		local := CodexAccountUsage{Account: "andy@work.com", Info: info()}
		remotes := []RemoteResult{
			{Name: "beluga", CodexUsage: &CodexAccountUsage{Account: "", Info: info()}},
			{Name: "walrus", CodexUsage: &CodexAccountUsage{Account: "", Info: info()}},
		}
		got := dedupeCodexAccounts(local, remotes)
		if len(got) != 3 {
			t.Fatalf("len = %d, want 3 (unknowns never merge): %#v", len(got), got)
		}
		if got[1].label != "beluga" || got[2].label != "walrus" {
			t.Errorf("unknown labels = %q,%q want beluga,walrus", got[1].label, got[2].label)
		}
	})

	t.Run("nil Info entries drop without polluting the dedupe set", func(t *testing.T) {
		local := CodexAccountUsage{Account: "bot@ci.com", Info: nil}
		remotes := []RemoteResult{
			{Name: "old", CodexUsage: nil}, // pre-propagation / no-codex server
			{Name: "live", CodexUsage: &CodexAccountUsage{Account: "bot@ci.com", Info: info()}},
		}
		got := dedupeCodexAccounts(local, remotes)
		if len(got) != 1 {
			t.Fatalf("len = %d, want 1 (only the live snapshot): %#v", len(got), got)
		}
		if got[0].label != "bot" {
			t.Errorf("label = %q, want bot", got[0].label)
		}
		// The surviving remote shares local's email, so it's attributable to the
		// local account even though local's own Info was nil (dropped).
		if !got[0].mine {
			t.Error("remote sharing local's email should be mine")
		}
	})

	t.Run("colliding local-parts fall back to full email", func(t *testing.T) {
		local := CodexAccountUsage{Account: "andy@trecs.aero", Info: info()}
		remotes := []RemoteResult{
			{Name: "pi", CodexUsage: &CodexAccountUsage{Account: "andy@avisoma.com", Info: info()}},
		}
		got := dedupeCodexAccounts(local, remotes)
		if len(got) != 2 {
			t.Fatalf("len = %d, want 2: %#v", len(got), got)
		}
		if got[0].label != "andy@trecs.aero" || got[1].label != "andy@avisoma.com" {
			t.Errorf("labels = %q,%q want full emails on collision", got[0].label, got[1].label)
		}
	})
}

func TestRenderHeaderCodexSingleAccountLabeled(t *testing.T) {
	// Sole (mine) Claude account plus one Codex account: the Claude line takes the
	// dim "claude" tag (symmetric with "codex") since a Codex block shares the
	// header, and the Codex line is tagged "codex".
	claude := &UsageInfo{FiveHour: &usageBucket{Pct: 9}, SevenDay: usageBucket{Pct: 13}}
	codex := &CodexAccountUsage{Account: "dev@example.com", Info: &CodexUsageInfo{
		Windows: []codexWindow{{Label: "wk", Pct: 96}},
	}}
	var out bytes.Buffer
	RenderAll(&out, "1", LocalHost{Name: "local", Sessions: []Session{{PID: 1, CWD: "/w"}}},
		nil, "", &LocalUsage{Claude: &AccountUsage{Account: "andy@work.com", Info: claude}, Codex: codex}, 0, 0, "dir")

	usage := headerUsageLines(out.String())
	if len(usage) != 2 {
		t.Fatalf("want 2 usage lines (claude + codex), got %d: %#v", len(usage), usage)
	}
	if !strings.HasPrefix(usage[0], dim("claude")+" ") {
		t.Errorf("Claude line should take the dim 'claude' tag when Codex is present: %q", usage[0])
	}
	if !strings.HasPrefix(usage[1], dim("codex")+" ") {
		t.Errorf("codex line missing dim codex label: %q", usage[1])
	}
	if !strings.Contains(usage[1], "96%") {
		t.Errorf("codex line missing window pct: %q", usage[1])
	}
}

func TestRenderHeaderNarrowColsHidesLabels(t *testing.T) {
	// Two Claude accounts (so a label column is in play) squeezed into a
	// terminal too narrow to show both a label and a usageBarMin-wide bar per
	// line: the label is dropped entirely rather than clipping the line.
	claude := &UsageInfo{FiveHour: &usageBucket{Pct: 9}, SevenDay: usageBucket{Pct: 13}}
	var out bytes.Buffer
	RenderAll(&out, "1", LocalHost{Name: "local", Sessions: []Session{{PID: 1, CWD: "/w"}}},
		[]RemoteResult{{Name: "pi", Usage: &AccountUsage{Account: "dev@example.com", Info: claude}}},
		"", &LocalUsage{Claude: &AccountUsage{Account: "andy@work.com", Info: claude}}, 20, 0, "dir")

	usage := headerUsageLines(out.String())
	if len(usage) != 2 {
		t.Fatalf("want 2 usage lines, got %d: %#v", len(usage), usage)
	}
	for _, line := range usage {
		plain := stripANSI(line)
		if strings.HasPrefix(plain, "andy") || strings.HasPrefix(plain, "dev") {
			t.Errorf("label should be hidden on a narrow terminal: %q", line)
		}
		if !strings.Contains(plain, "5h") {
			t.Errorf("bar content should still render: %q", line)
		}
	}
}

func TestRenderHeaderMixedBlocksLabelsPadEqual(t *testing.T) {
	// Sole (mine) Claude + sole (mine) Codex: "claude" and "codex" pad to one
	// shared width, so the first segment starts in the same column on both lines.
	claude := &UsageInfo{FiveHour: &usageBucket{Pct: 9}, SevenDay: usageBucket{Pct: 13}}
	codex := &CodexAccountUsage{Account: "me@work.com", Info: &CodexUsageInfo{
		Windows: []codexWindow{{Label: "wk", Pct: 40}},
	}}
	var out bytes.Buffer
	RenderAll(&out, "1", LocalHost{Name: "local", Sessions: []Session{{PID: 1, CWD: "/w"}}},
		nil, "", &LocalUsage{Claude: &AccountUsage{Account: "me@work.com", Info: claude}, Codex: codex}, 0, 0, "dir")

	usage := headerUsageLines(out.String())
	if len(usage) != 2 {
		t.Fatalf("want 2 lines (claude + codex), got %d: %#v", len(usage), usage)
	}
	if !strings.HasPrefix(usage[0], dim("claude")+" ") {
		t.Errorf("Claude line should take the dim 'claude' tag: %q", usage[0])
	}
	if !strings.HasPrefix(usage[1], dim("codex")+" ") {
		t.Errorf("codex line missing dim 'codex' tag: %q", usage[1])
	}
	plain0, plain1 := stripANSI(usage[0]), stripANSI(usage[1])
	c0, c1 := strings.Index(plain0, "wk"), strings.Index(plain1, "wk")
	if c0 < 0 || c1 < 0 {
		t.Fatalf("first segment missing: %q / %q", plain0, plain1)
	}
	if c0 != c1 {
		t.Errorf("bars misaligned across blocks: claude wk at col %d (%q), codex wk at col %d (%q)", c0, plain0, c1, plain1)
	}
}

func TestRenderHeaderMultiClaudePlusCodexAlign(t *testing.T) {
	// Two Claude accounts + one Codex account: the shared label width spans all
	// three lines, so every first-segment column lines up.
	mk := func(five float64) *UsageInfo {
		return &UsageInfo{FiveHour: &usageBucket{Pct: five}, SevenDay: usageBucket{Pct: 20}}
	}
	local := LocalHost{Name: "local", Sessions: []Session{{PID: 1, CWD: "/w"}}}
	remotes := []RemoteResult{
		{Name: "pi", Usage: &AccountUsage{Account: "bot@ci.com", Info: mk(50)}},
	}
	var out bytes.Buffer
	RenderAll(&out, "1", local, remotes, "", &LocalUsage{
		Claude: &AccountUsage{Account: "andy@work.com", Info: mk(9)},
		Codex:  &CodexAccountUsage{Account: "andy@work.com", Info: &CodexUsageInfo{Windows: []codexWindow{{Label: "wk", Pct: 33}}}},
	}, 0, 0, "dir")

	usage := headerUsageLines(out.String())
	if len(usage) != 3 {
		t.Fatalf("want 3 lines (2 claude + 1 codex), got %d: %#v", len(usage), usage)
	}
	// Every line leads with "wk"; all must share one column.
	cols := []int{
		strings.Index(stripANSI(usage[0]), "wk"),
		strings.Index(stripANSI(usage[1]), "wk"),
		strings.Index(stripANSI(usage[2]), "wk"),
	}
	for i, c := range cols {
		if c < 0 {
			t.Fatalf("line %d missing first segment: %q", i, stripANSI(usage[i]))
		}
		if c != cols[0] {
			t.Errorf("line %d first-segment col %d != %d:\n%q\n%q\n%q", i, c, cols[0],
				stripANSI(usage[0]), stripANSI(usage[1]), stripANSI(usage[2]))
		}
	}
}

func TestRenderHeaderMixedBlocksShareBarWidth(t *testing.T) {
	// The Claude line here has three segments; the Codex line has one. On a narrow
	// terminal the Claude bars shrink below usageBarMax, and the Codex bars must
	// shrink to the SAME width rather than staying at usageBarMax (the bug). On a
	// wide terminal both sit at usageBarMax.
	claude := &UsageInfo{
		FiveHour:          &usageBucket{Pct: 42, ResetsAt: time.Now().Add(2 * time.Hour)},
		SevenDay:          usageBucket{Pct: 88, ResetsAt: time.Now().Add(48 * time.Hour)},
		WeeklyScoped:      usageBucket{Pct: 10, ResetsAt: time.Now().Add(72 * time.Hour)},
		WeeklyScopedLabel: "Fable",
	}
	codex := &CodexAccountUsage{Account: "me@work.com", Info: &CodexUsageInfo{
		Windows: []codexWindow{{Label: "wk", Pct: 30, ResetsAt: time.Now().Add(48 * time.Hour)}},
	}}
	barCells := func(s string) int { return strings.Count(s, "█") + strings.Count(s, "░") }
	const claudeSegN, codexSegN = 3, 1

	render := func(cols int) (claudeBarW, codexBarW int) {
		var out bytes.Buffer
		RenderAll(&out, "1", LocalHost{Name: "local", Sessions: []Session{{PID: 1, CWD: "/w"}}},
			nil, "", &LocalUsage{Claude: &AccountUsage{Account: "me@work.com", Info: claude}, Codex: codex}, cols, 0, "dir")
		usage := headerUsageLines(out.String())
		if len(usage) != 2 {
			t.Fatalf("cols=%d: want 2 lines (claude + codex), got %d: %#v", cols, len(usage), usage)
		}
		// Per-line bar cells = barW × segment count; divide to recover barW.
		return barCells(usage[0]) / claudeSegN, barCells(usage[1]) / codexSegN
	}

	cbw, xbw := render(70)
	if cbw != xbw {
		t.Errorf("narrow: bar widths differ (claude %d, codex %d) — codex bar not shrunk to match", cbw, xbw)
	}
	if cbw >= usageBarMax {
		t.Errorf("narrow: expected bars to shrink below usageBarMax=%d, got %d (widen the test's cols)", usageBarMax, cbw)
	}

	cbw, xbw = render(200)
	if cbw != usageBarMax || xbw != usageBarMax {
		t.Errorf("wide: want both usageBarMax=%d, got claude %d codex %d", usageBarMax, cbw, xbw)
	}
}

func TestRenderHeaderTrailerColumnsAlign(t *testing.T) {
	// Two Claude accounts whose first-segment reset trailers differ in width ("2h"
	// = 2 chars vs "<1m" = 3): the second segment ("wk") must still start in the
	// same column on both lines (the narrower trailer is padded). Their last
	// segments differ in width too ("2d" vs "12d"), which must NOT add trailing
	// whitespace since the last segment is never padded.
	now := time.Now()
	lineA := &UsageInfo{
		FiveHour: &usageBucket{Pct: 10, ResetsAt: now.Add(2*time.Hour + 30*time.Minute)}, // "2h"
		SevenDay: usageBucket{Pct: 20, ResetsAt: now.Add(2*24*time.Hour + 12*time.Hour)}, // "2d"
	}
	lineB := &UsageInfo{
		FiveHour: &usageBucket{Pct: 30, ResetsAt: now.Add(30 * time.Second)},              // "<1m"
		SevenDay: usageBucket{Pct: 40, ResetsAt: now.Add(12*24*time.Hour + 12*time.Hour)}, // "12d"
	}
	local := LocalHost{Name: "local", Sessions: []Session{{PID: 1, CWD: "/w"}}}
	remotes := []RemoteResult{{Name: "pi", Usage: &AccountUsage{Account: "bot@ci.com", Info: lineB}}}
	var out bytes.Buffer
	RenderAll(&out, "1", local, remotes, "",
		&LocalUsage{Claude: &AccountUsage{Account: "andy@work.com", Info: lineA}}, 0, 0, "dir")

	usage := headerUsageLines(out.String())
	if len(usage) != 2 {
		t.Fatalf("want 2 lines, got %d: %#v", len(usage), usage)
	}
	p0, p1 := stripANSI(usage[0]), stripANSI(usage[1])
	// Sanity: the differing-width first trailers are actually present.
	if !strings.Contains(p0, "2h") || !strings.Contains(p1, "<1m") {
		t.Fatalf("expected differing-width first trailers 2h / <1m:\n%q\n%q", p0, p1)
	}
	if i0, i1 := strings.Index(p0, "wk"), strings.Index(p1, "wk"); i0 != i1 {
		t.Errorf("wk column shifted by first-trailer width: line0 col %d (%q), line1 col %d (%q)", i0, p0, i1, p1)
	}
	// Last segment (wk) is never padded → no trailing whitespace on either line.
	for i, p := range []string{p0, p1} {
		if strings.HasSuffix(p, " ") {
			t.Errorf("line %d has trailing whitespace (last segment padded): %q", i, p)
		}
	}
}

func TestRenderHeaderCodexMultiAccountLabelsEachLine(t *testing.T) {
	codexInfo := func() *CodexUsageInfo {
		return &CodexUsageInfo{Windows: []codexWindow{{Label: "wk", Pct: 20}}}
	}
	local := LocalHost{Name: "local", Sessions: []Session{{PID: 1, CWD: "/w"}}}
	remotes := []RemoteResult{
		{Name: "pi", CodexUsage: &CodexAccountUsage{Account: "bot@ci.com", Info: codexInfo()}},
	}
	var out bytes.Buffer
	// No Claude usage anywhere → only the two codex lines appear.
	RenderAll(&out, "1", local, remotes, "",
		&LocalUsage{Codex: &CodexAccountUsage{Account: "andy@work.com", Info: codexInfo()}}, 0, 0, "dir")

	usage := headerUsageLines(out.String())
	if len(usage) != 2 {
		t.Fatalf("two codex accounts rendered %d usage lines, want 2: %#v", len(usage), usage)
	}
	if !strings.HasPrefix(usage[0], dim("codex andy")+" ") {
		t.Errorf("first codex line missing 'codex <local-part>' label: %q", usage[0])
	}
	if !strings.HasPrefix(usage[1], dim("codex bot")+" ") {
		t.Errorf("second codex line missing 'codex <host/local-part>' label: %q", usage[1])
	}
}

func TestRenderHeaderCodexSoleForeignRemoteKeepsAccountLabel(t *testing.T) {
	// Local has no Codex; only a remote does. Its limits must NOT render as a
	// bare "codex" (that reads as the local account's) — the account label stays,
	// mirroring writeUsageHeader's Anthropic anti-masquerade carve-out.
	local := LocalHost{Name: "local", Sessions: []Session{{PID: 1, CWD: "/w"}}}
	remotes := []RemoteResult{
		{Name: "pi", CodexUsage: &CodexAccountUsage{Account: "bot@ci.com", Info: &CodexUsageInfo{
			Windows: []codexWindow{{Label: "wk", Pct: 30}},
		}}},
	}
	var out bytes.Buffer
	RenderAll(&out, "1", local, remotes, "", nil, 0, 0, "dir")

	usage := headerUsageLines(out.String())
	if len(usage) != 1 {
		t.Fatalf("want 1 codex line, got %d: %#v", len(usage), usage)
	}
	if !strings.HasPrefix(usage[0], dim("codex bot")+" ") {
		t.Errorf("sole foreign-remote codex line must keep its account label: %q", usage[0])
	}
}

func TestRenderHeaderCodexSoleLocalAccountRendersBareCodex(t *testing.T) {
	// This machine's own Codex account, sole line → bare "codex" tag (no account
	// suffix), since there's nothing to disambiguate against.
	local := LocalHost{Name: "local", Sessions: []Session{{PID: 1, CWD: "/w"}}}
	var out bytes.Buffer
	RenderAll(&out, "1", local, nil, "",
		&LocalUsage{Codex: &CodexAccountUsage{Account: "me@work.com", Info: &CodexUsageInfo{
			Windows: []codexWindow{{Label: "wk", Pct: 55}},
		}}}, 0, 0, "dir")

	usage := headerUsageLines(out.String())
	if len(usage) != 1 {
		t.Fatalf("want 1 codex line, got %d: %#v", len(usage), usage)
	}
	if !strings.HasPrefix(usage[0], dim("codex")+" ") {
		t.Errorf("sole local codex line should render bare 'codex': %q", usage[0])
	}
	if strings.Contains(stripANSI(usage[0]), "codex me") {
		t.Errorf("sole local codex line should not carry an account suffix: %q", usage[0])
	}
}

func TestRenderHeaderCodexAbsentEverywhereNoLine(t *testing.T) {
	// Codex nil locally and on every remote: no extra line, and the sole (mine)
	// Claude line stays bare — byte-identical to the pre-Codex layout (no "claude"
	// tag when there's nothing to align against). local and the remote share the
	// account, so they collapse to a single mine line.
	claude := &UsageInfo{FiveHour: &usageBucket{Pct: 9}, SevenDay: usageBucket{Pct: 13}}
	local := LocalHost{Name: "local", Sessions: []Session{{PID: 1, CWD: "/w"}}}
	remotes := []RemoteResult{
		{Name: "pi", Usage: &AccountUsage{Account: "andy@work.com",
			Info: &UsageInfo{FiveHour: &usageBucket{Pct: 1}, SevenDay: usageBucket{Pct: 2}}}},
	}
	var out bytes.Buffer
	RenderAll(&out, "1", local, remotes, "",
		&LocalUsage{Claude: &AccountUsage{Account: "andy@work.com", Info: claude}}, 0, 0, "dir")

	usage := headerUsageLines(out.String())
	for _, l := range usage {
		if strings.Contains(stripANSI(l), "codex") {
			t.Errorf("codex line rendered with no codex usage anywhere: %q", l)
		}
	}
	if len(usage) != 1 {
		t.Fatalf("want 1 bare Claude line, got %d: %#v", len(usage), usage)
	}
	var bare strings.Builder
	writeUsage(&bare, "", claude, 0)
	if want := strings.TrimRight(bare.String(), "\n"); usage[0] != want {
		t.Errorf("codex-absent Claude line = %q, want bare (byte-identical) %q", usage[0], want)
	}
}

func TestWriteGrokUsage(t *testing.T) {
	var b strings.Builder
	writeGrokUsage(&b, "grok", &GrokUsageInfo{
		Windows: []grokWindow{
			{Label: "wk", Pct: 6, ResetsAt: time.Now().Add(5 * 24 * time.Hour)},
		},
	}, 0)
	out := b.String()
	if lines := strings.Count(out, "\n"); lines != 1 {
		t.Errorf("writeGrokUsage wrote %d lines, want 1: %q", lines, out)
	}
	if !strings.HasPrefix(out, dim("grok")+" ") {
		t.Errorf("missing dim grok label: %q", out)
	}
	if !strings.Contains(out, "wk") {
		t.Errorf("missing window label: %q", out)
	}
	if !strings.Contains(out, "6%") {
		t.Errorf("missing percentage: %q", out)
	}
	if !strings.Contains(out, colorize(usageColor(6), usageBar(6, usageBarMax))) {
		t.Errorf("grok 6%% window not colored like writeUsage: %q", out)
	}
	if got := strings.Count(out, "█") + strings.Count(out, "░"); got != usageBarMax {
		t.Errorf("bar cells = %d, want %d (1 window × max width)", got, usageBarMax)
	}
}

func TestWriteGrokUsageCredits(t *testing.T) {
	var b strings.Builder
	writeGrokUsage(&b, "grok", &GrokUsageInfo{
		Windows: []grokWindow{
			{Label: "wk", Pct: 6, ResetsAt: time.Now().Add(5 * 24 * time.Hour)},
		},
		Credits: creditsInfo{Enabled: true, Used: 368, Limit: 10000, Currency: "USD", DecimalPlaces: 2},
	}, 0)
	out := b.String()
	if lines := strings.Count(out, "\n"); lines != 1 {
		t.Errorf("writeGrokUsage wrote %d lines, want 1: %q", lines, out)
	}
	if !strings.Contains(out, "wk") {
		t.Errorf("missing weekly window: %q", out)
	}
	if !strings.Contains(out, "cr") {
		t.Errorf("missing cr label: %q", out)
	}
	if !strings.Contains(out, "4%") {
		t.Errorf("missing rounded credits percentage: %q", out)
	}
	if !strings.Contains(out, "$4") || strings.Contains(out, "/") {
		t.Errorf("want spent-only figure $4, no limit: %q", out)
	}
	if got := strings.Count(out, "█") + strings.Count(out, "░"); got != 2*usageBarMax {
		t.Errorf("bar cells = %d, want %d (wk + cr × max width)", got, 2*usageBarMax)
	}
}

func TestWriteGrokUsageCreditsOnly(t *testing.T) {
	var b strings.Builder
	writeGrokUsage(&b, "grok", &GrokUsageInfo{
		Credits: creditsInfo{Enabled: true, Used: 368, Limit: 10000, Currency: "USD", DecimalPlaces: 2},
	}, 0)
	out := b.String()
	if !strings.Contains(out, "cr") || !strings.Contains(out, "$4") {
		t.Errorf("credits-only line missing cr/$4: %q", out)
	}
	if strings.Contains(out, "wk") {
		t.Errorf("credits-only line grew a window label: %q", out)
	}
}

func TestWriteGrokUsageEmpty(t *testing.T) {
	var b strings.Builder
	writeGrokUsage(&b, "grok", nil, 0)
	writeGrokUsage(&b, "grok", &GrokUsageInfo{}, 0) // non-nil but no windows
	if b.Len() != 0 {
		t.Errorf("writeGrokUsage(nil/empty) wrote %q, want nothing", b.String())
	}
}

func TestWriteGrokUsageNoResetOmitsTrailer(t *testing.T) {
	// A window with a zero reset time renders the bar and percentage but no
	// countdown trailer (no misleading "<1m"), and leaves no trailing space.
	var b strings.Builder
	writeGrokUsage(&b, "grok", &GrokUsageInfo{
		Windows: []grokWindow{{Label: "wk", Pct: 12}}, // ResetsAt zero
	}, 0)
	out := strings.TrimSuffix(b.String(), "\n")
	if strings.Contains(out, "<1m") {
		t.Errorf("zero-reset window rendered a misleading countdown: %q", out)
	}
	if !strings.Contains(out, "12%") {
		t.Errorf("missing percentage: %q", out)
	}
	if strings.HasSuffix(out, " ") {
		t.Errorf("zero-reset window left a trailing space: %q", out)
	}
}

func TestDedupeGrokAccounts(t *testing.T) {
	// Mirrors TestDedupeCodexAccounts: the resolution logic is identical, only the
	// snapshot type and remote source field (r.GrokUsage) differ.
	info := func() *GrokUsageInfo { return &GrokUsageInfo{} }

	t.Run("same email local and remote collapse, local wins", func(t *testing.T) {
		localInfo := info()
		local := GrokAccountUsage{Account: "Dev@Example.com", Info: localInfo}
		remotes := []RemoteResult{
			{Name: "pi", GrokUsage: &GrokAccountUsage{Account: "dev@example.com", Info: info()}},
		}
		got := dedupeGrokAccounts(local, nil, remotes)
		if len(got) != 1 {
			t.Fatalf("len = %d, want 1: %#v", len(got), got)
		}
		if got[0].label != "Dev" {
			t.Errorf("label = %q, want local-part %q", got[0].label, "Dev")
		}
		if got[0].info != localInfo {
			t.Error("first occurrence (local) should win the shared account")
		}
		if !got[0].mine {
			t.Error("local account line should be mine")
		}
	})

	t.Run("distinct emails render both, labeled by local-part", func(t *testing.T) {
		local := GrokAccountUsage{Account: "andy@work.com", Info: info()}
		remotes := []RemoteResult{
			{Name: "pi", GrokUsage: &GrokAccountUsage{Account: "bot@ci.com", Info: info()}},
		}
		got := dedupeGrokAccounts(local, nil, remotes)
		if len(got) != 2 {
			t.Fatalf("len = %d, want 2: %#v", len(got), got)
		}
		if got[0].label != "andy" || got[1].label != "bot" {
			t.Errorf("labels = %q,%q want andy,bot", got[0].label, got[1].label)
		}
		if !got[0].mine || got[1].mine {
			t.Errorf("mine = %v,%v want true (local),false (foreign)", got[0].mine, got[1].mine)
		}
	})

	t.Run("unknown accounts never merge, labeled by host name", func(t *testing.T) {
		local := GrokAccountUsage{Account: "andy@work.com", Info: info()}
		remotes := []RemoteResult{
			{Name: "beluga", GrokUsage: &GrokAccountUsage{Account: "", Info: info()}},
			{Name: "walrus", GrokUsage: &GrokAccountUsage{Account: "", Info: info()}},
		}
		got := dedupeGrokAccounts(local, nil, remotes)
		if len(got) != 3 {
			t.Fatalf("len = %d, want 3 (unknowns never merge): %#v", len(got), got)
		}
		if got[1].label != "beluga" || got[2].label != "walrus" {
			t.Errorf("unknown labels = %q,%q want beluga,walrus", got[1].label, got[2].label)
		}
	})

	t.Run("nil Info entries drop without polluting the dedupe set", func(t *testing.T) {
		local := GrokAccountUsage{Account: "bot@ci.com", Info: nil}
		remotes := []RemoteResult{
			{Name: "old", GrokUsage: nil}, // pre-propagation / no-grok server
			{Name: "live", GrokUsage: &GrokAccountUsage{Account: "bot@ci.com", Info: info()}},
		}
		got := dedupeGrokAccounts(local, nil, remotes)
		if len(got) != 1 {
			t.Fatalf("len = %d, want 1 (only the live snapshot): %#v", len(got), got)
		}
		if got[0].label != "bot" {
			t.Errorf("label = %q, want bot", got[0].label)
		}
		if !got[0].mine {
			t.Error("remote sharing local's email should be mine")
		}
	})

	t.Run("colliding local-parts fall back to full email", func(t *testing.T) {
		local := GrokAccountUsage{Account: "andy@trecs.aero", Info: info()}
		remotes := []RemoteResult{
			{Name: "pi", GrokUsage: &GrokAccountUsage{Account: "andy@avisoma.com", Info: info()}},
		}
		got := dedupeGrokAccounts(local, nil, remotes)
		if len(got) != 2 {
			t.Fatalf("len = %d, want 2: %#v", len(got), got)
		}
		if got[0].label != "andy@trecs.aero" || got[1].label != "andy@avisoma.com" {
			t.Errorf("labels = %q,%q want full emails on collision", got[0].label, got[1].label)
		}
	})

	t.Run("parked known with a different email is a second line", func(t *testing.T) {
		local := GrokAccountUsage{Account: "live@x.ai", Info: info()}
		known := []KnownGrokAccountUsage{
			{Name: "parked", Account: "parked@x.ai", Info: info()},
		}
		got := dedupeGrokAccounts(local, known, nil)
		if len(got) != 2 {
			t.Fatalf("len = %d, want 2: %#v", len(got), got)
		}
		if got[0].email != "live@x.ai" || got[1].email != "parked@x.ai" {
			t.Errorf("emails = %q,%q want live then parked", got[0].email, got[1].email)
		}
	})

	t.Run("parked known with the live email is dropped", func(t *testing.T) {
		local := GrokAccountUsage{Account: "live@x.ai", Info: info()}
		known := []KnownGrokAccountUsage{
			{Name: "same", Account: "LIVE@x.ai", Info: info()},
		}
		got := dedupeGrokAccounts(local, known, nil)
		if len(got) != 1 {
			t.Fatalf("len = %d, want 1 (live wins): %#v", len(got), got)
		}
		if got[0].email != "live@x.ai" {
			t.Errorf("email = %q, want the live account", got[0].email)
		}
	})
}

func TestRenderHeaderGrokAfterCodex(t *testing.T) {
	// Claude + Codex + Grok: three lines in that order; Grok sits after Codex.
	claude := &UsageInfo{FiveHour: &usageBucket{Pct: 9}, SevenDay: usageBucket{Pct: 13}}
	codex := &CodexAccountUsage{Account: "dev@example.com", Info: &CodexUsageInfo{
		Windows: []codexWindow{{Label: "wk", Pct: 96}},
	}}
	grok := &GrokAccountUsage{Account: "dev@x.ai", Info: &GrokUsageInfo{
		Windows: []grokWindow{{Label: "wk", Pct: 6}},
	}}
	var out bytes.Buffer
	RenderAll(&out, "1", LocalHost{Name: "local", Sessions: []Session{{PID: 1, CWD: "/w"}}},
		nil, "", &LocalUsage{
			Claude: &AccountUsage{Account: "andy@work.com", Info: claude},
			Codex:  codex,
			Grok:   grok,
		}, 0, 0, "dir")

	usage := headerUsageLines(out.String())
	if len(usage) != 3 {
		t.Fatalf("want 3 usage lines (claude + codex + grok), got %d: %#v", len(usage), usage)
	}
	if !strings.HasPrefix(usage[0], dim("claude")+" ") {
		t.Errorf("line 0 should be claude: %q", usage[0])
	}
	if !strings.HasPrefix(usage[1], dim("codex")+" ") {
		t.Errorf("line 1 should be codex: %q", usage[1])
	}
	if !strings.HasPrefix(usage[2], dim("grok")+" ") {
		t.Errorf("line 2 should be grok: %q", usage[2])
	}
	if !strings.Contains(usage[2], "6%") {
		t.Errorf("grok line missing window pct: %q", usage[2])
	}
}

func TestRenderHeaderClaudeLabeledWhenOnlyGrokPresent(t *testing.T) {
	// No Codex, local Grok: Claude still takes the dim "claude" tag (otherPresent),
	// Grok is tagged "grok".
	claude := &UsageInfo{FiveHour: &usageBucket{Pct: 9}, SevenDay: usageBucket{Pct: 13}}
	grok := &GrokAccountUsage{Account: "dev@x.ai", Info: &GrokUsageInfo{
		Windows: []grokWindow{{Label: "wk", Pct: 6}},
	}}
	var out bytes.Buffer
	RenderAll(&out, "1", LocalHost{Name: "local", Sessions: []Session{{PID: 1, CWD: "/w"}}},
		nil, "", &LocalUsage{
			Claude: &AccountUsage{Account: "andy@work.com", Info: claude},
			Grok:   grok,
		}, 0, 0, "dir")

	usage := headerUsageLines(out.String())
	if len(usage) != 2 {
		t.Fatalf("want 2 usage lines (claude + grok), got %d: %#v", len(usage), usage)
	}
	if !strings.HasPrefix(usage[0], dim("claude")+" ") {
		t.Errorf("Claude line should take the dim 'claude' tag when only Grok is present: %q", usage[0])
	}
	if !strings.HasPrefix(usage[1], dim("grok")+" ") {
		t.Errorf("grok line missing dim grok label: %q", usage[1])
	}
}

func TestRenderHeaderThreeProvidersAlign(t *testing.T) {
	// Claude + Codex + Grok: first-segment columns match across all three lines.
	claude := &UsageInfo{FiveHour: &usageBucket{Pct: 9}, SevenDay: usageBucket{Pct: 13}}
	codex := &CodexAccountUsage{Account: "me@work.com", Info: &CodexUsageInfo{
		Windows: []codexWindow{{Label: "wk", Pct: 40}},
	}}
	grok := &GrokAccountUsage{Account: "me@x.ai", Info: &GrokUsageInfo{
		Windows: []grokWindow{{Label: "wk", Pct: 6}},
	}}
	var out bytes.Buffer
	RenderAll(&out, "1", LocalHost{Name: "local", Sessions: []Session{{PID: 1, CWD: "/w"}}},
		nil, "", &LocalUsage{
			Claude: &AccountUsage{Account: "me@work.com", Info: claude},
			Codex:  codex,
			Grok:   grok,
		}, 0, 0, "dir")

	usage := headerUsageLines(out.String())
	if len(usage) != 3 {
		t.Fatalf("want 3 lines (claude + codex + grok), got %d: %#v", len(usage), usage)
	}
	plain0, plain1, plain2 := stripANSI(usage[0]), stripANSI(usage[1]), stripANSI(usage[2])
	c0, c1, c2 := strings.Index(plain0, "wk"), strings.Index(plain1, "wk"), strings.Index(plain2, "wk")
	if c0 < 0 || c1 < 0 || c2 < 0 {
		t.Fatalf("first segment missing: %q / %q / %q", plain0, plain1, plain2)
	}
	if c0 != c1 || c1 != c2 {
		t.Errorf("bars misaligned: claude wk col %d, codex wk col %d, grok wk col %d\n%q\n%q\n%q",
			c0, c1, c2, plain0, plain1, plain2)
	}
}

func TestMoneyGrouped(t *testing.T) {
	cases := []struct {
		minor  float64
		places int
		want   string
	}{
		{0, 2, "0"},
		{2550, 2, "26"},
		{100000, 2, "1,000"},
		{112345, 2, "1,123"},
		{155000, 2, "1,550"},
		{500, 0, "500"},
		{1500, 0, "1,500"},
		{123456789, 2, "1,234,568"},
	}
	for _, c := range cases {
		if got := moneyGrouped(c.minor, c.places); got != c.want {
			t.Errorf("moneyGrouped(%v, %d) = %q, want %q", c.minor, c.places, got, c.want)
		}
	}
}

func TestFormatTokens(t *testing.T) {
	cases := []struct {
		n    int
		want string
	}{
		{0, "-"},
		{-5, "-"},
		{1, "1"},
		{999, "999"},
		{1000, "1k"},
		{1499, "1k"},
		{1500, "2k"},
		{124362, "124k"},
		{999999, "1000k"},
		{1000000, "1.0M"},
		{1234567, "1.2M"},
		{99_949_999, "99.9M"},
		{99_950_000, "100M"},
		{156_000_000, "156M"},
		{1_000_000_000, "1.0B"},
	}
	for _, c := range cases {
		if got := formatTokens(c.n); got != c.want {
			t.Errorf("formatTokens(%d) = %q, want %q", c.n, got, c.want)
		}
	}
}

func TestFormatCost(t *testing.T) {
	cases := []struct {
		main, sub float64
		want      string
	}{
		{0, 0, "—"},
		{-1, 0, "—"},
		{0.5, 0, "$0.50"},
		{1.234, 0, "$1.23"},
		{99.99, 0, "$99.99"},
		{100, 0, "$100"},
		{1234.5, 0, "$1234"},
		{17.36, 2.56, "$17.36 (+$2.56)"},
		{5, 0.004, "$5.00"},          // subagent part under a cent → suffix omitted
		{5, 0.006, "$5.00 (+$0.01)"}, // just over the threshold → shown
		{150, 20, "$150 (+$20.00)"},  // magnitude rule applies per part
		{0, 3, "$0.00 (+$3.00)"},     // main zero but subagents present
	}
	for _, c := range cases {
		if got := formatCost(c.main, c.sub); got != c.want {
			t.Errorf("formatCost(%v, %v) = %q, want %q", c.main, c.sub, got, c.want)
		}
	}
}

func TestRenderCostColumn(t *testing.T) {
	priced := Session{PID: 1, Name: "paid", CWD: "/tmp/paid", Status: "idle",
		Model: "claude-fable-5", CostUSD: 12.34, CostSubagentsUSD: 2.56,
		UpdatedAt: time.Now().UnixMilli()}
	free := Session{PID: 2, Name: "free", CWD: "/tmp/free", Status: "idle",
		Model: "claude-fable-5", CostUSD: 0, UpdatedAt: time.Now().UnixMilli()}

	// Full and intermediate views carry the column; minimal does not.
	for _, view := range []string{"1", "3"} {
		var b strings.Builder
		RenderAll(&b, view, testLocalHost(priced, free), nil, "", nil, 0, 0, "dir")
		out := b.String()
		if !strings.Contains(out, "COST") {
			t.Errorf("view %s: missing COST header:\n%s", view, out)
		}
		if !strings.Contains(findRow(t, out, "paid"), "$12.34 (+$2.56)") {
			t.Errorf("view %s: missing split cost:\n%s", view, out)
		}
		if !strings.Contains(findRow(t, out, "free"), "—") {
			t.Errorf("view %s: zero cost not rendered as em-dash:\n%s", view, out)
		}
	}

	var b strings.Builder
	RenderAll(&b, "2", testLocalHost(priced), nil, "", nil, 0, 0, "dir")
	if strings.Contains(b.String(), "COST") {
		t.Errorf("minimal view unexpectedly has COST column:\n%s", b.String())
	}
}

func TestRenderTokColumn(t *testing.T) {
	spent := Session{PID: 1, Name: "spent", CWD: "/tmp/spent", Status: "idle",
		Model: "claude-fable-5", TokensSpent: 124000, ContextTokens: 5000,
		UpdatedAt: time.Now().UnixMilli()}
	none := Session{PID: 2, Name: "none", CWD: "/tmp/none", Status: "idle",
		Model: "claude-fable-5", TokensSpent: 0, ContextTokens: 5000,
		UpdatedAt: time.Now().UnixMilli()}

	var b strings.Builder
	RenderAll(&b, "3", testLocalHost(spent, none), nil, "", nil, 0, 0, "dir")
	out := b.String()
	hdr := findHeaderRow(t, out)
	if !strings.Contains(hdr, "TOK") {
		t.Errorf("view 3: missing TOK header:\n%s", hdr)
	}
	costI, tokI, ctxI := strings.Index(hdr, "COST"), strings.Index(hdr, "TOK"), strings.Index(hdr, "CTX")
	if costI < 0 || tokI < 0 || ctxI < 0 || !(costI < tokI && tokI < ctxI) {
		t.Errorf("view 3 header order want COST then TOK then CTX: %q", hdr)
	}
	if got := tokColumnCell(t, hdr, findRow(t, out, "spent")); got != " 124k" {
		t.Errorf("view 3 TOK cell for 124000 = %q, want %q", got, " 124k")
	}
	if got := tokColumnCell(t, hdr, findRow(t, out, "none")); got != "    -" {
		t.Errorf("view 3 TOK cell for 0 = %q, want %q", got, "    -")
	}

	for _, view := range []string{"1", "2"} {
		var vb strings.Builder
		RenderAll(&vb, view, testLocalHost(spent), nil, "", nil, 0, 0, "dir")
		hdr := findHeaderRow(t, vb.String())
		if strings.Contains(hdr, "TOK") {
			t.Errorf("view %s unexpectedly has TOK column:\n%s", view, hdr)
		}
	}
}

func TestMarqueeCell(t *testing.T) {
	cases := []struct {
		name   string
		s      string
		width  int
		offset int
		want   string
	}{
		{"fits pads", "abc", 5, 0, "abc  "},
		{"fits offset ignored", "abc", 5, 3, "abc  "},
		{"exact fit", "hello", 5, 0, "hello"},
		// "abcdef" w3: d=3, pause=3, period=11. pos by t:
		// 0,0,0, 1,2,3, 3,3,3, 2,1 then wrap.
		{"overflow hold at start", "abcdef", 3, 0, "abc"},
		{"overflow still holding", "abcdef", 3, 2, "abc"},
		{"overflow first slide", "abcdef", 3, 3, "bcd"},
		{"overflow tail reached", "abcdef", 3, 5, "def"},
		{"overflow hold at tail", "abcdef", 3, 8, "def"},
		{"overflow slide back", "abcdef", 3, 9, "cde"},
		{"overflow last step back", "abcdef", 3, 10, "bcd"},
		{"period wraps to zero", "abcdef", 3, 11, "abc"},
		{"multibyte static", "αβ", 4, 0, "αβ  "},
		{"multibyte overflow", "αβγδε", 3, 0, "αβγ"},
		{"multibyte tail", "αβγδε", 3, 4, "γδε"},   // d=2, t=4 → pos 2
		{"multibyte return", "αβγδε", 3, 8, "βγδ"}, // period 9, t=8 → pos 1
		{"zero width", "abcdef", 0, 0, ""},
		{"negative width", "abc", -3, 0, ""},
	}
	for _, c := range cases {
		if got := marqueeCell(c.s, c.width, c.offset); got != c.want {
			t.Errorf("%s: marqueeCell(%q, %d, %d) = %q, want %q", c.name, c.s, c.width, c.offset, got, c.want)
		}
	}
}

func TestShrinkDirW(t *testing.T) {
	cases := []struct {
		name              string
		dirW, lineW, cols int
		want              int
	}{
		{"unknown width", 40, 120, 0, 40},
		{"fits", 40, 100, 120, 40},
		{"exact fit", 40, 120, 120, 40},
		{"shrink by deficit", 40, 130, 120, 30}, // over 10 → 40-10
		{"clamp at min", 40, 200, 120, minDirW}, // over 80 → 40-80 < 16 → 16
		{"never widens", 10, 130, 120, 10},      // dirW already < minDirW: clamp must not grow it
	}
	for _, c := range cases {
		if got := shrinkDirW(c.dirW, c.lineW, c.cols); got != c.want {
			t.Errorf("%s: shrinkDirW(%d, %d, %d) = %d, want %d", c.name, c.dirW, c.lineW, c.cols, got, c.want)
		}
	}
}

func TestDisplayCWD(t *testing.T) {
	cases := []struct{ cwd, home, want string }{
		{"/home/andy", "/home/andy", "~"},
		{"/home/andy/project", "/home/andy", "~/project"},
		{"/home/andy-other/project", "/home/andy", "/home/andy-other/project"},
		{"/var/tmp", "/home/andy", "/var/tmp"},
		{"/home/andy/project", "", "/home/andy/project"},
	}
	for _, tc := range cases {
		if got := displayCWD(tc.cwd, tc.home); got != tc.want {
			t.Errorf("displayCWD(%q, %q) = %q, want %q", tc.cwd, tc.home, got, tc.want)
		}
	}
}

func TestDirDisplay(t *testing.T) {
	cases := []struct {
		name, cwd, home, gitRoot, worktree, want string
	}{
		{"worktree", "/repo/.claude/worktrees/DR-860/sub/dir", "", "", "", "repo:DR-860"},
		{"git repo, no worktree", "/home/andy/Developer/project-name/src", "/home/andy", "/home/andy/Developer/project-name", "", "project-name"},
		{"inferred worktree keeps launch cwd", "/home/andy/Developer/project-name", "/home/andy", "/home/andy/Developer/project-name", "DR-3141", "project-name:DR-3141"},
		{"cwd worktree wins over inferred name", "/repo/.claude/worktrees/DR-860/sub", "", "/repo/.claude/worktrees/DR-860", "DR-9999", "repo:DR-860"},
		{"non-git dir squashes home path", "/home/andy/Developer/scratch/dir", "/home/andy", "", "", "~/D/s/dir"},
	}
	for _, tc := range cases {
		if got := dirDisplay(tc.cwd, tc.home, tc.gitRoot, tc.worktree); got != tc.want {
			t.Errorf("%s: dirDisplay(%q, %q, %q, %q) = %q, want %q", tc.name, tc.cwd, tc.home, tc.gitRoot, tc.worktree, got, tc.want)
		}
	}
}

func TestDeriveFullWorktreePath(t *testing.T) {
	now := time.Unix(100, 0)
	s := Session{
		CWD:     "/home/andy/Developer/project-name/.claude/worktrees/some-feature",
		Home:    "/home/andy",
		GitRoot: "/home/andy/Developer/project-name/.claude/worktrees/some-feature",
	}
	row := deriveFull(s, now)
	want := "project-name:some-feature"
	if row.cwdStr != want {
		t.Errorf("cwdStr = %q, want %q", row.cwdStr, want)
	}
}

func TestDeriveFullInferredWorktree(t *testing.T) {
	now := time.Unix(100, 0)
	s := Session{
		CWD:          "/home/andy/Developer/project-name",
		Home:         "/home/andy",
		GitRoot:      "/home/andy/Developer/project-name",
		WorktreeName: "DR-3141",
	}
	row := deriveFull(s, now)
	want := "project-name:DR-3141"
	if row.cwdStr != want {
		t.Errorf("cwdStr = %q, want %q", row.cwdStr, want)
	}
}

func TestDeriveMinimalUsesRepoDirName(t *testing.T) {
	now := time.Unix(100, 0)
	cases := []struct {
		name string
		s    Session
		want string
	}{
		{
			"git repo subdirectory shows repo name, not basename",
			Session{CWD: "/home/andy/project/src", Home: "/home/andy", GitRoot: "/home/andy/project"},
			"project",
		},
		{
			"worktree shows repo:worktree",
			Session{
				CWD:     "/home/andy/project/.claude/worktrees/some-feature/sub",
				Home:    "/home/andy",
				GitRoot: "/home/andy/project/.claude/worktrees/some-feature",
			},
			"project:some-feature",
		},
		{
			"inferred grok worktree shows repo:name",
			Session{
				CWD:          "/home/andy/project",
				Home:         "/home/andy",
				GitRoot:      "/home/andy/project",
				WorktreeName: "DR-3141",
			},
			"project:DR-3141",
		},
		{
			"non-git cwd falls back to basename",
			Session{CWD: "/home/andy/scratch/dir", Home: "/home/andy"},
			"dir",
		},
	}
	for _, tc := range cases {
		row := deriveMinimal(tc.s, now)
		if row.dir != tc.want {
			t.Errorf("%s: dir = %q, want %q", tc.name, row.dir, tc.want)
		}
	}
}

func TestDeriveFullUsesSessionHome(t *testing.T) {
	now := time.Unix(100, 0)
	cases := []struct {
		name string
		s    Session
		want string
	}{
		{"local, non-git", Session{CWD: "/home/andy/project", Home: "/home/andy"}, "~/project"},
		{"remote, non-git", Session{CWD: "/home/rue/service", Home: "/home/rue", Host: "beluga"}, "~/service"},
		{"local, git repo", Session{CWD: "/home/andy/project", Home: "/home/andy", GitRoot: "/home/andy/project"}, "project"},
		// No Home (older server): no tilde collapse. cwdStr is post-squashPath,
		// which abbreviates every non-tail component of the absolute path.
		{"old remote", Session{CWD: "/home/rue/service", Host: "beluga"}, "/h/r/service"},
	}
	for _, tc := range cases {
		row := deriveFull(tc.s, now)
		if row.cwdStr != tc.want {
			t.Errorf("%s cwd = %q, want %q", tc.name, row.cwdStr, tc.want)
		}
	}
}

func TestRenderMarqueeOverflow(t *testing.T) {
	// A long, character-varied basename forces the minimal-view DIR cell to
	// overflow once the column is shrunk to its floor on a narrow terminal.
	longDir := "abcdefghijklmnopqrstuvwxyz0123456789ABCD" // 40 distinct-ish runes
	s := Session{PID: 1, Name: "marq", CWD: "/tmp/" + longDir, Status: "idle",
		UpdatedAt: time.Now().UnixMilli()}

	// Wide terminal: no shrink, DIR fits, nothing overflows.
	var wide strings.Builder
	if RenderAll(&wide, "2", testLocalHost(s), nil, "", nil, 200, 0, "dir") {
		t.Errorf("wide terminal reported overflow: %s", wide.String())
	}
	if !strings.Contains(wide.String(), longDir) {
		t.Errorf("wide terminal clipped the full path: %s", wide.String())
	}

	// Narrow terminal: DIR shrinks and the cell marquees, so RenderAll reports
	// overflow and successive steps render different windows.
	frame := func(step int) string {
		var b strings.Builder
		if !RenderAll(&b, "2", testLocalHost(s), nil, "", nil, 30, step, "dir") {
			t.Fatalf("narrow terminal did not report overflow at step %d", step)
		}
		return findRow(t, b.String(), "marq")
	}
	if frame(0) == frame(3) {
		t.Errorf("marquee did not advance between steps 0 and 3:\n%s", frame(0))
	}
}

func TestFormatUntil(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name string
		t    time.Time
		want string
	}{
		// A reset in the past is what a carried-forward bucket shows once its
		// real reset window has long since passed (numbers carry with no age
		// bound — see liveCarryable/carryable) — blank beats a permanent,
		// misleading "resets in under a minute", the same rule codexSegs
		// already applied to a zero ResetsAt.
		{"past", now.Add(-time.Hour), ""},
		{"zero", time.Time{}, ""},
		{"seconds", now.Add(30 * time.Second), "<1m"},
		{"minutes", now.Add(42*time.Minute + 30*time.Second), "42m"},
		{"hours", now.Add(2*time.Hour + 5*time.Minute + 30*time.Second), "2h"},
		{"days", now.Add(3*24*time.Hour + 4*time.Hour + 30*time.Minute), "3d"},
	}
	for _, c := range cases {
		if got := formatUntil(c.t); got != c.want {
			t.Errorf("%s: formatUntil = %q, want %q", c.name, got, c.want)
		}
	}
}

// The actual reported symptom: an account carried forward for hours (numbers
// have no age bound — see liveCarryable) whose bucket reset windows are long
// past must not show "<1m" on every segment forever, which reads as "about to
// reset" beside the dim "stale" marker when the numbers are simply old.
func TestClaudeSegsBlankTrailerForAnElapsedReset(t *testing.T) {
	u := &UsageInfo{
		FiveHour:          &usageBucket{Pct: 0, ResetsAt: time.Time{}},
		SevenDay:          usageBucket{Pct: 97, ResetsAt: time.Now().Add(-4 * time.Hour)},
		WeeklyScoped:      usageBucket{Pct: 88, ResetsAt: time.Now().Add(-4 * time.Hour)},
		WeeklyScopedLabel: "Fable",
	}
	for _, seg := range claudeSegs(u) {
		if seg.trailer != "" {
			t.Errorf("segment %q trailer = %q, want blank for an unset or already-elapsed reset", seg.label, seg.trailer)
		}
	}
}

func TestSortIndicator(t *testing.T) {
	now := time.Now()
	// Started 2h ago, updated just now: AGE counts from start, SEEN from last
	// activity. Sort mode must not swap those clocks — only the arrows move.
	s := Session{PID: 7, Name: "srt", CWD: "/tmp/srt", Status: "idle",
		StartedAt: now.Add(-2 * time.Hour).UnixMilli(), UpdatedAt: now.UnixMilli()}

	renderWith := func(view, mode string) string {
		var b strings.Builder
		RenderAll(&b, view, testLocalHost(s), nil, "", nil, 0, 0, mode)
		return b.String()
	}

	for _, view := range []string{"1", "2", "3"} {
		out := renderWith(view, "dir")
		hdr := findHeaderRow(t, out)
		ageI, seenI := strings.Index(hdr, "AGE"), strings.Index(hdr, "SEEN")
		if ageI < 0 || seenI < 0 || ageI >= seenI {
			t.Errorf("view %s dir: want AGE then SEEN: %q", view, hdr)
		}
		if !strings.Contains(out, "DIR▲") || strings.Contains(out, "AGE▲") || strings.Contains(out, "AGE▼") || strings.Contains(out, "SEEN▲") || strings.Contains(out, "SEEN▼") {
			t.Errorf("view %s dir: want DIR▲ only, got header in:\n%s", view, out)
		}
		if out := renderWith(view, "updated"); !strings.Contains(out, "SEEN▼") || strings.Contains(out, "AGE▼") || strings.Contains(out, "DIR▲") {
			t.Errorf("view %s updated: want SEEN▼ only:\n%s", view, out)
		}
		if out := renderWith(view, "created"); !strings.Contains(out, "AGE▼") || strings.Contains(out, "SEEN▼") {
			t.Errorf("view %s created: want AGE▼:\n%s", view, out)
		}
		if out := renderWith(view, "created-asc"); !strings.Contains(out, "AGE▲") || strings.Contains(out, "SEEN▲") {
			t.Errorf("view %s created-asc: want AGE▲:\n%s", view, out)
		}
		if out := renderWith(view, "updated-asc"); !strings.Contains(out, "SEEN▲") || strings.Contains(out, "AGE▲") {
			t.Errorf("view %s updated-asc: want SEEN▲:\n%s", view, out)
		}
		for _, mode := range []string{"created", "updated"} {
			out := renderWith(view, mode)
			hdr := findHeaderRow(t, out)
			row := findRow(t, out, "srt")
			if got := strings.TrimSpace(timeColumnCell(t, hdr, row, "AGE")); got != "2h" {
				t.Errorf("view %s %s: AGE = %q, want 2h: %q", view, mode, got, row)
			}
			if got := strings.TrimSpace(timeColumnCell(t, hdr, row, "SEEN")); got != "0s" {
				t.Errorf("view %s %s: SEEN = %q, want 0s: %q", view, mode, got, row)
			}
		}
		out = renderWith(view, "status")
		if view == "2" {
			if !strings.Contains(out, "S▲") {
				t.Errorf("view %s status: want S▲:\n%s", view, out)
			}
		} else if !strings.Contains(out, "STATUS▲") {
			t.Errorf("view %s status: want STATUS▲:\n%s", view, out)
		}
		if strings.Contains(out, "DIR▲") || strings.Contains(out, "AGE▲") || strings.Contains(out, "AGE▼") || strings.Contains(out, "SEEN▲") || strings.Contains(out, "SEEN▼") {
			t.Errorf("view %s status: only status column should carry arrow:\n%s", view, out)
		}
	}
}

func TestRenderHeaderTotal(t *testing.T) {
	local := []Session{
		{PID: 100, SessionID: "aaaa", CWD: "/w1", Status: "busy", StartedAt: 1},
		{PID: 200, SessionID: "bbbb", CWD: "/w2", Status: "idle", StartedAt: 2},
	}
	var buf bytes.Buffer
	RenderAll(&buf, "1", testLocalHost(local...), nil, "", nil, 0, 0, "dir")
	out := buf.String()

	// 2 live sessions; one main loop occupied (busy). The busy count is
	// colorized, so match it apart from the plain-text prefix.
	if !strings.Contains(out, "2 sessions,") || !strings.Contains(out, "1 busy") {
		t.Errorf("header missing grand total:\n%s", out)
	}

	// Minimal view: header total still present.
	buf.Reset()
	RenderAll(&buf, "2", testLocalHost(local...), nil, "", nil, 0, 0, "dir")
	out = buf.String()
	if !strings.Contains(out, "2 sessions,") {
		t.Errorf("minimal header missing grand total:\n%s", out)
	}
}

func TestRenderHeaderTotalSingular(t *testing.T) {
	local := []Session{
		{PID: 100, SessionID: "aaaa", CWD: "/w1", Status: "idle", StartedAt: 1},
	}
	var buf bytes.Buffer
	RenderAll(&buf, "1", testLocalHost(local...), nil, "", nil, 0, 0, "dir")
	out := buf.String()
	if !strings.Contains(out, "1 session,") {
		t.Errorf("singular session form missing:\n%s", out)
	}
	if !strings.Contains(out, "0 busy") {
		t.Errorf("idle-only header missing busy count:\n%s", out)
	}
	if strings.Contains(out, "1 sessions") {
		t.Errorf("singular count must not pluralize:\n%s", out)
	}
}

func TestCtxCell(t *testing.T) {
	cases := []struct {
		name   string
		ctxStr string
		tokens int
		window int
		plain  bool
		want   string
	}{
		{"low usage uncolored", "50k", 50_000, 0, false, "  50k"},
		{"warn at 70%", "210k", 210_000, 0, false, colorize("33", " 210k")},
		{"hot at 90%", "280k", 280_000, 0, false, colorize("1;31", " 280k")},
		{"ghost stays plain", "280k", 280_000, 0, true, " 280k"},
		{"empty tokens plain", "-", 0, 0, false, "    -"},
		{"grok window keeps 70pct-of-claude uncolored", "210k", 210_000, 500_000, false, " 210k"},
	}
	for _, c := range cases {
		if got := ctxCell(c.ctxStr, c.tokens, c.window, c.plain); got != c.want {
			t.Errorf("%s: ctxCell(%q, %d, %d, %v) = %q, want %q", c.name, c.ctxStr, c.tokens, c.window, c.plain, got, c.want)
		}
	}
}

func TestEmptyRemoteHostSelectionHighlight(t *testing.T) {
	// A populated local session keeps the local section from rendering its own
	// "(no sessions)" row, isolating this test to the remote empty-host row.
	local := []Session{{PID: 1, CWD: "/local"}}
	remotes := []RemoteResult{{Name: "beluga"}}
	selected := emptyHostSelectionID("beluga")

	for _, mode := range []string{"1", "3", "2"} {
		t.Run(mode, func(t *testing.T) {
			var b strings.Builder
			RenderAll(&b, mode, testLocalHost(local...), remotes, selected, nil, 0, 0, "dir")
			row := findRow(t, b.String(), "(no sessions)")
			assertWholeRowSelected(t, row, "  ")
			// The empty remote host must not inflate counts: 1 local session,
			// 0 from beluga.
			if !strings.Contains(b.String(), "1 session,") {
				t.Fatalf("mode %s empty host changed header counts:\n%s", mode, b.String())
			}
		})
	}
}

func TestEmptyLocalHostSelectionHighlight(t *testing.T) {
	selected := emptyHostSelectionID("")
	for _, mode := range []string{"1", "3", "2"} {
		t.Run(mode, func(t *testing.T) {
			var b strings.Builder
			RenderAll(&b, mode, testLocalHost(), nil, selected, nil, 0, 0, "dir")
			row := findRow(t, b.String(), "(no sessions)")
			assertWholeRowSelected(t, row, "  ")
			if !strings.Contains(b.String(), "0 sessions,") {
				t.Fatalf("mode %s empty local changed header counts:\n%s", mode, b.String())
			}
		})
	}
}

func TestEmptyLocalHostUnselectedMarker(t *testing.T) {
	var b strings.Builder
	RenderAll(&b, "1", testLocalHost(), nil, "", nil, 0, 0, "dir")
	row := findRow(t, b.String(), "(no sessions)")
	if !strings.HasPrefix(row, "  ") || strings.HasPrefix(row, "▶ ") {
		t.Fatalf("unselected empty-local row has wrong marker: %q", row)
	}
}

func TestEmptyRemoteHostUnselectedMarker(t *testing.T) {
	// Populated local keeps the empty-local row out of the way so findRow lands
	// on beluga's row — the one this test is about.
	local := []Session{{PID: 1, CWD: "/local"}}
	var b strings.Builder
	RenderAll(&b, "1", testLocalHost(local...), []RemoteResult{{Name: "beluga"}}, "", nil, 0, 0, "dir")
	row := findRow(t, b.String(), "(no sessions)")
	if !strings.HasPrefix(row, "  ") || strings.HasPrefix(row, "▶ ") {
		t.Fatalf("unselected empty-host row has wrong marker: %q", row)
	}
}

func TestEmptyLocalAndRemoteCoexist(t *testing.T) {
	// Empty local + empty remote both render "(no sessions)". Selecting the
	// local row marks only it, and two empty hosts must not inflate the counts.
	var b strings.Builder
	RenderAll(&b, "1", testLocalHost(), []RemoteResult{{Name: "beluga"}}, emptyHostSelectionID(""), nil, 0, 0, "dir")
	out := b.String()

	var rows []string
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "(no sessions)") {
			rows = append(rows, line)
		}
	}
	if len(rows) != 2 {
		t.Fatalf("want 2 (no sessions) rows (local + beluga), got %d:\n%s", len(rows), out)
	}
	// Local is section 0, so its row renders first and is the selected one.
	assertWholeRowSelected(t, rows[0], "  ")
	if strings.HasPrefix(rows[1], ansiInvert) {
		t.Fatalf("unselected empty-remote row wrongly highlighted: %q", rows[1])
	}
	if !strings.Contains(out, "0 sessions,") {
		t.Fatalf("two empty hosts inflated header counts:\n%s", out)
	}
}

func TestFormatHostPercent(t *testing.T) {
	cases := []struct {
		name string
		in   *float64
		want string
	}{
		{"unavailable", nil, "--"},
		{"zero", floatPtr(0), "0%"},
		{"round down", floatPtr(42.4), "42%"},
		{"round half up", floatPtr(42.5), "43%"},
		{"hundred", floatPtr(100), "100%"},
		{"clamp above hundred", floatPtr(250), "100%"},
		{"clamp below zero", floatPtr(-0.2), "0%"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := formatHostPercent(tc.in); got != tc.want {
				t.Fatalf("formatHostPercent() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestLoadSeverity(t *testing.T) {
	cases := []struct {
		name  string
		load  float64
		cores int
		want  string
	}{
		{"unknown core count", 39.7, 0, ""},
		{"comfortably under", 2, 4, ""},
		{"just under elevated", 2.79, 4, ""},
		{"elevated", 3, 4, "33"},
		{"just under saturated", 3.99, 4, "33"},
		{"saturated", 4, 4, "1;31"},
		{"well over saturated", 39.7, 16, "1;31"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := loadSeverity(tc.load, tc.cores); got != tc.want {
				t.Fatalf("loadSeverity(%v, %d) = %q, want %q", tc.load, tc.cores, got, tc.want)
			}
		})
	}
}

func TestFormatHostLoad(t *testing.T) {
	unavailToken := colorize("", "   --")
	unavailable := unavailToken + " " + unavailToken + " " + unavailToken
	cases := []struct {
		name  string
		in    *LoadAverage
		cores int
		want  string
	}{
		{"nil object", nil, 0, unavailable},
		{"nil one minute", &LoadAverage{OneMinute: nil, FiveMinutes: floatPtr(1), FifteenMinutes: floatPtr(1)}, 0, unavailable},
		{"nil five minute", &LoadAverage{OneMinute: floatPtr(1), FiveMinutes: nil, FifteenMinutes: floatPtr(1)}, 0, unavailable},
		{"nil fifteen minute", &LoadAverage{OneMinute: floatPtr(1), FiveMinutes: floatPtr(1), FifteenMinutes: nil}, 0, unavailable},
		{"normal, no core count", hostLoadAverage(1.24, 0.96, 0.72), 0,
			bold("  1.2") + " " + dim("  1.0") + " " + dim("  0.7")},
		{"all zero", hostLoadAverage(0, 0, 0), 0,
			bold("  0.0") + " " + dim("  0.0") + " " + dim("  0.0")},
		{"negative zero normalized", &LoadAverage{OneMinute: floatPtr(math.Copysign(0, -1)), FiveMinutes: floatPtr(0), FifteenMinutes: floatPtr(0)}, 0,
			bold("  0.0") + " " + dim("  0.0") + " " + dim("  0.0")},
		{"above hundred unclamped, five-wide column survives", hostLoadAverage(128.5, 100, 250.75), 0,
			bold("128.5") + " " + dim("100.0") + " " + dim("250.8")},
		{"negative one minute", &LoadAverage{OneMinute: floatPtr(-0.01), FiveMinutes: floatPtr(1), FifteenMinutes: floatPtr(1)}, 0, unavailable},
		{"negative five minute", &LoadAverage{OneMinute: floatPtr(1), FiveMinutes: floatPtr(-1), FifteenMinutes: floatPtr(1)}, 0, unavailable},
		{"negative fifteen minute", &LoadAverage{OneMinute: floatPtr(1), FiveMinutes: floatPtr(1), FifteenMinutes: floatPtr(-1)}, 0, unavailable},
		{"nan", &LoadAverage{OneMinute: floatPtr(math.NaN()), FiveMinutes: floatPtr(1), FifteenMinutes: floatPtr(1)}, 0, unavailable},
		{"positive inf", &LoadAverage{OneMinute: floatPtr(1), FiveMinutes: floatPtr(math.Inf(1)), FifteenMinutes: floatPtr(1)}, 0, unavailable},
		{"negative inf", &LoadAverage{OneMinute: floatPtr(1), FiveMinutes: floatPtr(1), FifteenMinutes: floatPtr(math.Inf(-1))}, 0, unavailable},
		{"elevated trend stays unbolded", hostLoadAverage(3.6, 2.9, 2.1), 4,
			colorize("1;33", "  3.6") + " " + colorize("33", "  2.9") + " " + dim("  2.1")},
		{"saturated forces bold red even on the trend figures", hostLoadAverage(39.72, 25.17, 19.98), 16,
			colorize("1;31", " 39.7") + " " + colorize("1;31", " 25.2") + " " + colorize("1;31", " 20.0")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := formatHostLoad(tc.in, tc.cores); got != tc.want {
				t.Fatalf("formatHostLoad() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestHostUsageHeadingsAllViews(t *testing.T) {
	local := LocalHost{
		Name:      "workstation",
		Sessions:  []Session{{PID: 1, CWD: "/local-dir"}},
		HostUsage: HostUsage{CPUPercent: floatPtr(12.5), MemoryPercent: floatPtr(50), DiskPercent: floatPtr(91), Load: hostLoadAverage(1.24, 0.96, 0.72)},
	}
	remotes := []RemoteResult{{
		Name:      "beluga",
		Sessions:  []Session{{PID: 2, Host: "beluga", CWD: "/remote-dir"}},
		HostUsage: HostUsage{CPUPercent: floatPtr(0)},
	}}
	wantLocalLoad := bold("  1.2") + " " + dim("  1.0") + " " + dim("  0.7")
	wantRemoteLoad := colorize("", "   --") + " " + colorize("", "   --") + " " + colorize("", "   --")
	for _, mode := range []string{"1", "2", "3"} {
		t.Run(mode, func(t *testing.T) {
			var b strings.Builder
			RenderAll(&b, mode, local, remotes, "", nil, 0, 0, "dir")
			out := b.String()
			localHeading := findRow(t, out, "workstation")
			wantLocalCPU := colorize(usageColor(12.5), usageBar(12.5, hostUsageBarWidth))
			wantLocalMem := colorize(usageColor(50), usageBar(50, hostUsageBarWidth))
			wantLocalDisk := colorize(usageColor(91), usageBar(91, hostUsageBarWidth))
			if !strings.Contains(localHeading, "CPU "+wantLocalCPU+"  MEM "+wantLocalMem+"  DISK "+wantLocalDisk+"  LOAD "+wantLocalLoad) {
				t.Fatalf("local heading = %q", localHeading)
			}
			remoteHeading := findRow(t, out, "beluga")
			wantRemoteCPU := colorize(usageColor(0), usageBar(0, hostUsageBarWidth))
			wantRemoteMem := dim(strings.Repeat("░", hostUsageBarWidth))
			if !strings.Contains(remoteHeading, "CPU "+wantRemoteCPU+"  MEM "+wantRemoteMem+"  DISK "+wantRemoteMem+"  LOAD "+wantRemoteLoad) {
				t.Fatalf("remote heading = %q", remoteHeading)
			}
			if strings.Index(out, "workstation") > strings.Index(out, "local-dir") {
				t.Fatal("local heading rendered after local row")
			}
			if strings.Index(out, "beluga") > strings.Index(out, "remote-dir") {
				t.Fatal("remote heading rendered after remote row")
			}
		})
	}
}

func TestHostHeadingShowsActiveAccountAllViews(t *testing.T) {
	local := LocalHost{
		Name:      "workstation",
		Sessions:  []Session{{PID: 1, CWD: "/local-dir"}},
		HostUsage: HostUsage{CPUPercent: floatPtr(12.5)},
	}
	remotes := []RemoteResult{
		{
			Name:     "beluga",
			Sessions: []Session{{PID: 2, Host: "beluga", CWD: "/remote-dir"}},
			Usage:    &AccountUsage{Account: "bot@ci.com", Info: &UsageInfo{}},
		},
		// No usage at all (older server): the heading gets no label, not a dash.
		{Name: "walrus", Sessions: []Session{{PID: 3, Host: "walrus", CWD: "/other-dir"}}},
	}
	localUsage := &LocalUsage{Claude: &AccountUsage{Account: "andy@avisoma.com", Info: &UsageInfo{}}}
	for _, mode := range []string{"1", "2", "3"} {
		t.Run(mode, func(t *testing.T) {
			var b strings.Builder
			RenderAll(&b, mode, local, remotes, "", localUsage, 0, 0, "dir")
			out := b.String()
			if got := findRow(t, out, "workstation"); !strings.HasSuffix(got, "  "+dim("andy@avisoma.com")) {
				t.Fatalf("local heading = %q, want the dimmed account after LOAD", got)
			}
			if got := findRow(t, out, "beluga"); !strings.HasSuffix(got, "  "+dim("bot@ci.com")) {
				t.Fatalf("remote heading = %q, want that host's own account", got)
			}
			if got := findRow(t, out, "walrus"); strings.Contains(got, "@") {
				t.Fatalf("heading for a host with no usage = %q, want no account label", got)
			}
		})
	}
}

func TestHostHeadingOmitsUnknownAccount(t *testing.T) {
	// An identity read that failed (empty email) appends nothing at all, so the
	// heading stays byte-identical to a pre-label render.
	local := LocalHost{Name: "workstation", Sessions: []Session{{PID: 1, CWD: "/local-dir"}}}
	var withAccount, without strings.Builder
	RenderAll(&withAccount, "1", local, nil, "", &LocalUsage{Claude: &AccountUsage{Account: "", Info: &UsageInfo{}}}, 0, 0, "dir")
	RenderAll(&without, "1", local, nil, "", nil, 0, 0, "dir")
	if findRow(t, withAccount.String(), "workstation") != findRow(t, without.String(), "workstation") {
		t.Fatalf("empty account changed the heading: %q", findRow(t, withAccount.String(), "workstation"))
	}
}

func TestHostHeadingPrecedesRemoteStates(t *testing.T) {
	// Keep local populated so the only "(no sessions)" body belongs to the
	// empty remote section under test.
	local := LocalHost{Name: "local", Sessions: []Session{{PID: 1, CWD: "/local-session"}}}
	remotes := []RemoteResult{
		{Name: "loading", Loading: true},
		{Name: "down", Error: "timeout"},
		{Name: "empty"},
	}
	var b strings.Builder
	RenderAll(&b, "1", local, remotes, "", nil, 0, 0, "dir")
	out := b.String()
	for _, tc := range []struct{ host, body string }{
		{"loading", "(loading...)"},
		{"down", "[unreachable: timeout]"},
		{"empty", "(no sessions)"},
	} {
		if strings.Index(out, tc.host) < 0 || strings.Index(out, tc.body) < 0 || strings.Index(out, tc.host) > strings.Index(out, tc.body) {
			t.Fatalf("%s heading/body order wrong:\n%s", tc.host, out)
		}
	}
}

// TestStaleRemoteSectionKeepsRowsVisible covers the non-destructive fetch: a
// host that errored but still carries last-known-good sessions (RemoteHub's
// mergeRemoteResult sets Stale in that case) must render both the "[stale: …]"
// marker and its rows — never fall back to the rows-cleared "[unreachable: …]"
// case that has no data to show.
func TestStaleRemoteSectionKeepsRowsVisible(t *testing.T) {
	local := LocalHost{Name: "local", Sessions: []Session{{PID: 1, CWD: "/local-session"}}}
	remotes := []RemoteResult{{
		Name:     "flaky",
		Error:    "connection refused",
		Stale:    true,
		Sessions: []Session{{PID: 99, CWD: "/remote-session"}},
	}}
	var b strings.Builder
	RenderAll(&b, "1", local, remotes, "", nil, 0, 0, "dir")
	out := b.String()

	if !strings.Contains(out, "[stale: connection refused]") {
		t.Fatalf("missing stale marker:\n%s", out)
	}
	if strings.Contains(out, "[unreachable:") {
		t.Fatalf("stale section fell back to unreachable rendering:\n%s", out)
	}
	if !strings.Contains(out, "remote-session") {
		t.Fatalf("stale section dropped its carried-forward rows:\n%s", out)
	}
}

// TestRenderAllMatchesBuildTableFrame locks the compatibility invariant: the
// text RenderAll writes must be byte-identical to the joined frame lines, and
// its overflow return must match the frame's, across all three views and a mix
// of local + empty-remote rows.
func TestRenderAllMatchesBuildTableFrame(t *testing.T) {
	now := time.Now().UnixMilli()
	local := []Session{
		{PID: 1, Name: "one", CWD: "/tmp/one", Status: "busy", UpdatedAt: now},
		{PID: 2, Name: "two", CWD: "/tmp/two", Status: "idle", UpdatedAt: now},
	}
	remotes := []RemoteResult{{Name: "dev"}}
	for _, mode := range []string{"1", "2", "3"} {
		var b strings.Builder
		overflow := RenderAll(&b, mode, testLocalHost(local...), remotes, "1", nil, 120, 0, "dir")
		frame := BuildTableFrame(mode, testLocalHost(local...), remotes, "1", nil, 120, 0, "dir", groupView{})
		if got := strings.Join(frame.lines, "\n"); got != b.String() {
			t.Errorf("mode %s: RenderAll text diverged from frame:\nRenderAll: %q\nframe:     %q", mode, b.String(), got)
		}
		if frame.overflowing != overflow {
			t.Errorf("mode %s: overflow mismatch RenderAll=%v frame=%v", mode, overflow, frame.overflowing)
		}
	}
}

func TestDisabledRowsRenderAmberRailAndMutedBodyAcrossModes(t *testing.T) {
	now := time.Now().UnixMilli()
	enabled := Session{
		PID: 41, SessionID: "enabled", Name: "enabled", NameSource: "user",
		CWD: "/work/enabled", Status: "busy", Entrypoint: "cli", UpdatedAt: now,
	}
	disabled := enabled
	disabled.PID = 42
	disabled.SessionID = "disable"
	disabled.Name = "disable"
	disabled.CWD = "/work/disable"
	disabled.Disabled = true

	for _, mode := range []string{"1", "2", "3"} {
		t.Run(mode, func(t *testing.T) {
			// Both in one frame: the disabled session reserves the rail slot for
			// every row, so the enabled row carries two blank rail cells and stays
			// width-aligned with the disabled one.
			var b strings.Builder
			RenderAll(&b, mode, testLocalHost(enabled, disabled), nil, "", nil, 0, 0, "dir")
			enabledRow := findRow(t, b.String(), enabled.Name)
			disabledRow := findRow(t, b.String(), disabled.Name)

			if !strings.HasPrefix(stripANSI(disabledRow), "– ") {
				t.Fatalf("mode %s disabled visible prefix = %q", mode, stripANSI(disabledRow))
			}
			if !strings.Contains(
				disabledRow,
				colorize("33", "–")+" "+ansiDim,
			) {
				t.Fatalf("mode %s rail is not outside muted body: %q", mode, disabledRow)
			}
			if strings.Contains(enabledRow, "–") {
				t.Fatalf("mode %s enabled row contains rail: %q", mode, enabledRow)
			}
			if visualLen(enabledRow) != visualLen(disabledRow) {
				t.Fatalf(
					"mode %s widths differ: enabled=%d disabled=%d",
					mode,
					visualLen(enabledRow),
					visualLen(disabledRow),
				)
			}
		})
	}
}

func TestDisabledRailAddsFixedHeaderColumnAcrossModes(t *testing.T) {
	// A disabled session reserves the rail slot (and only that slot: tmux-backed,
	// no group), so the header indents by exactly one 2-cell slot in every mode.
	session := Session{
		PID: 42, SessionID: "one", Name: "one", NameSource: "user",
		CWD: "/work/one", Status: "idle", Disabled: true, Tmux: "dev:0.0",
	}
	cases := []struct {
		mode       string
		marker     string
		wantPrefix string
	}{
		{"1", "PID", "  PID"},
		{"2", "DIR▲", "  DIR▲  NAME"},
		{"3", "NAME", "  NAME"},
	}
	for _, tc := range cases {
		t.Run(tc.mode, func(t *testing.T) {
			var output strings.Builder
			RenderAll(
				&output,
				tc.mode,
				testLocalHost(session),
				nil,
				"",
				nil,
				0,
				0,
				"dir",
			)
			header := findRow(t, output.String(), tc.marker)
			if !strings.HasPrefix(header, tc.wantPrefix) {
				t.Fatalf(
					"mode %s header = %q, want prefix %q",
					tc.mode,
					header,
					tc.wantPrefix,
				)
			}
		})
	}
}

func TestFullViewPIDColumnSizesToWidestPID(t *testing.T) {
	short := Session{
		PID: 42, SessionID: "short", Name: "short", NameSource: "user",
		CWD: "/work/short", Status: "idle",
	}
	long := Session{
		PID: 1234567, SessionID: "long", Name: "long", NameSource: "user",
		CWD: "/work/long", Status: "idle",
	}

	// No tmux, group or disabled session, so no first-column slot is reserved and
	// the header sits flush left: the PID field width is all that pads it.
	var narrow strings.Builder
	RenderAll(&narrow, "1", testLocalHost(short), nil, "", nil, 0, 0, "dir")
	if header := findRow(t, narrow.String(), "PID"); !strings.HasPrefix(header, "PID") {
		t.Fatalf("single small pid header = %q, want PID label unpadded", header)
	}

	var wide strings.Builder
	RenderAll(&wide, "1", testLocalHost(short, long), nil, "", nil, 0, 0, "dir")
	if header := findRow(t, wide.String(), "PID"); !strings.HasPrefix(header, "    PID") {
		t.Fatalf("7-digit pid header = %q, want PID right-aligned to 7", header)
	}
	if row := findRow(t, wide.String(), "short"); !strings.Contains(row, "     42  ") {
		t.Fatalf("small pid row = %q, want pid padded to widest pid", row)
	}
}

func TestHeadlessDisabledRowKeepsAmberRail(t *testing.T) {
	attached := 1
	session := Session{
		PID: 42, SessionID: "headless-disabled", Name: "headless",
		NameSource: "user", CWD: "/work/headless", Status: "busy",
		Entrypoint: "sdk-cli", Tmux: "headless:0.0",
		TmuxAttached: &attached, Disabled: true,
	}
	for _, mode := range []string{"1", "2", "3"} {
		row := renderSessionRowForTest(t, mode, session, false)
		if !strings.Contains(row, colorize("33", "–")+" ") ||
			!strings.Contains(row, ansiDim) {
			t.Fatalf(
				"mode %s headless disabled row lost rail or dim: %q",
				mode,
				row,
			)
		}
	}
}

func TestSelectedDisabledRowsKeepBackgroundColorsAndAmberRail(t *testing.T) {
	now := time.Now().UnixMilli()
	for _, mode := range []string{"1", "2", "3"} {
		session := Session{
			PID: 42, SessionID: "disabled", Name: "disabled",
			NameSource: "user", CWD: "/work/disabled",
			Model: "claude-opus-4-8", Status: "busy", Entrypoint: "cli",
			UpdatedAt: now,
			Version:   "1.2.3", CostUSD: 0.25, ContextTokens: 1000,
			Disabled: true,
		}
		row := renderSessionRowForTest(t, mode, session, true)
		assertWholeRowSelected(t, row, "– ")
		if !strings.Contains(row, "\033[33m–\033[39m ") {
			t.Fatalf(
				"mode %s selected disabled row lacks amber rail: %q",
				mode,
				row,
			)
		}
		if !strings.Contains(row, "\033[1;31m") {
			t.Fatalf(
				"mode %s selected disabled row lost status color: %q",
				mode,
				row,
			)
		}
		if !strings.Contains(row, ansiReset+ansiSelectedBG) {
			t.Fatalf(
				"mode %s selected background is not restored after reset: %q",
				mode,
				row,
			)
		}
	}
}

// TestNoFirstColumnSlotsWhenNoIndicators covers the all-off frame: no
// tmux-visible, grouped or disabled session, so every first-column slot
// collapses. Row bodies start flush (no viewer/badge/rail cells ahead of the PID
// field) and the header carries no indent.
func TestNoFirstColumnSlotsWhenNoIndicators(t *testing.T) {
	// 3-digit PIDs so the PID field (sized to the "PID" label, width 3) needs no
	// right-padding: a flush row then starts with a digit, and any first-column
	// slot would push a space/glyph/escape ahead of it.
	local := testLocalHost(
		Session{PID: 100, SessionID: "s1", Name: "alpha", NameSource: "user",
			CWD: "/w", Status: "idle", Entrypoint: "cli"},
		Session{PID: 200, SessionID: "s2", Name: "bravo", NameSource: "user",
			CWD: "/w", Status: "idle", Entrypoint: "cli"},
	)
	out := frameText(BuildTableFrame("1", local, nil, "", nil, 0, 0, "dir", groupView{}))

	if hdr := findRow(t, out, "PID"); !strings.HasPrefix(hdr, "PID") {
		t.Fatalf("header not flush with no indicators: %q", hdr)
	}
	row := findRow(t, out, "alpha")
	if strings.HasPrefix(row, " ") || strings.HasPrefix(row, "\033") {
		t.Fatalf("row carries a first-column prefix with no indicators: %q", row)
	}
}

// TestDisabledSessionReservesRailForAllRows covers a frame with one disabled
// session among enabled ones: the rail slot is reserved for every row, so an
// enabled row carries two blank rail cells and stays width-aligned with the
// disabled row's amber rail. No tmux or group, so the rail is the only slot and
// the header indents by exactly it.
func TestDisabledSessionReservesRailForAllRows(t *testing.T) {
	// Equal-length SessionIDs: the SID column is the last one and renders
	// unpadded, so unequal ids would skew row widths independently of the slot.
	local := testLocalHost(
		Session{PID: 1, SessionID: "sid-on", Name: "alive", NameSource: "user",
			CWD: "/w/alive", Status: "idle", Entrypoint: "cli"},
		Session{PID: 2, SessionID: "sid-of", Name: "asleep", NameSource: "user",
			CWD: "/w/asleep", Status: "idle", Entrypoint: "cli", Disabled: true},
	)
	out := frameText(BuildTableFrame("1", local, nil, "", nil, 0, 0, "dir", groupView{}))

	enabledRow := findRow(t, out, "alive")
	disabledRow := findRow(t, out, "asleep")
	if !strings.HasPrefix(stripANSI(disabledRow), "– ") {
		t.Fatalf("disabled row missing rail: %q", stripANSI(disabledRow))
	}
	if strings.Contains(enabledRow, "–") {
		t.Fatalf("enabled row should not draw the rail glyph: %q", enabledRow)
	}
	if visualLen(enabledRow) != visualLen(disabledRow) {
		t.Fatalf("rail slot not reserved uniformly: enabled=%d disabled=%d",
			visualLen(enabledRow), visualLen(disabledRow))
	}
	if hdr := findRow(t, out, "PID"); !strings.HasPrefix(hdr, "  PID") {
		t.Fatalf("header not indented by the rail slot: %q", hdr)
	}
}

// ============================================================================
// Session groups: badges, filter, header indicator.
// ============================================================================

func frameText(f tableFrame) string { return strings.Join(f.lines, "\n") }

func TestGroupBadgeRendersColoredGlyph(t *testing.T) {
	gv := groupView{groups: map[string]int{"sid-a": 3}}
	local := testLocalHost(Session{PID: 1, Name: "galpha", CWD: "/w", SessionID: "sid-a"})
	frame := BuildTableFrame("1", local, nil, "", nil, 0, 0, "dir", gv)
	row := findRow(t, frameText(frame), "galpha")
	// Group 3 -> SGR 33, glyph ③ (U+2462).
	want := "\033[33m\u2462 \033[0m"
	if !strings.Contains(row, want) {
		t.Fatalf("row missing colored badge %q:\n%q", want, row)
	}
}

// TestGroupBadgeKeepsColorWhenDisabled proves a disabled row's group badge
// still renders in its group's color (not dimmed) — only the rest of the row
// dims, so the group indicator stays identifiable at a glance.
func TestGroupBadgeKeepsColorWhenDisabled(t *testing.T) {
	gv := groupView{groups: map[string]int{"sid-a": 3}}
	local := testLocalHost(Session{PID: 1, Name: "galpha", CWD: "/w", SessionID: "sid-a", Disabled: true})
	frame := BuildTableFrame("1", local, nil, "", nil, 0, 0, "dir", gv)
	row := findRow(t, frameText(frame), "galpha")
	// Group 3 -> SGR 33, glyph ③ (U+2462) — same colored token as the enabled case.
	want := "\033[33m\u2462 \033[0m"
	if !strings.Contains(row, want) {
		t.Fatalf("disabled row missing colored badge %q:\n%q", want, row)
	}
}

func TestGroupBadgePaletteColors(t *testing.T) {
	for group, sgr := range map[int]string{1: "36", 4: "32", 7: "96", 9: "97"} {
		gv := groupView{groups: map[string]int{"s": group}}
		local := testLocalHost(Session{PID: 1, Name: "n", CWD: "/w", SessionID: "s"})
		frame := BuildTableFrame("1", local, nil, "", nil, 0, 0, "dir", gv)
		row := findRow(t, frameText(frame), " n ")
		want := "\033[" + sgr + "m" + string(rune(0x2460+group-1)) + " \033[0m"
		if !strings.Contains(row, want) {
			t.Fatalf("group %d: row missing badge %q:\n%q", group, want, row)
		}
	}
}

func TestGroupBadgeSlotOnlyWhenGroupVisible(t *testing.T) {
	grouped := Session{PID: 1, Name: "galpha", CWD: "/w", SessionID: "sid-g"}
	plain := Session{PID: 2, Name: "pbeta", CWD: "/w", SessionID: "sid-p"}
	local := testLocalHost(grouped, plain)

	// An empty groups map must be byte-identical to a zero groupView (no slot).
	none := BuildTableFrame("1", local, nil, "", nil, 0, 0, "dir", groupView{})
	emptyMap := BuildTableFrame("1", local, nil, "", nil, 0, 0, "dir", groupView{groups: map[string]int{}})
	if frameText(none) != frameText(emptyMap) {
		t.Fatal("empty groups map changed the layout")
	}

	// One grouped session reserves a 2-col slot on every row, incl. the ungrouped
	// one (two blank cells), and shifts the column header 2 cols right.
	gv := groupView{groups: map[string]int{"sid-g": 1}}
	with := BuildTableFrame("1", local, nil, "", nil, 0, 0, "dir", gv)

	plainWith := findRow(t, frameText(with), "pbeta")
	plainNone := findRow(t, frameText(none), "pbeta")
	if visualLen(plainWith) != visualLen(plainNone)+2 {
		t.Fatalf("ungrouped row width = %d, want %d (2-col blank badge slot)\nwith: %q\nnone: %q",
			visualLen(plainWith), visualLen(plainNone)+2, plainWith, plainNone)
	}

	// These sessions have no tmux and aren't disabled, so the badge is the only
	// slot: its frame indents the header by one 2-cell slot, the plain frame not
	// at all (flush left).
	hdrWith := findRow(t, frameText(with), "PID")
	hdrNone := findRow(t, frameText(none), "PID")
	if !strings.HasPrefix(hdrWith, "  PID") {
		t.Fatalf("badged header indent not 2 cols: %q", hdrWith)
	}
	if !strings.HasPrefix(hdrNone, "PID") {
		t.Fatalf("unbadged header not flush: %q", hdrNone)
	}
}

func TestNoTmuxMarkerSurfacedOnlyInCompactViews(t *testing.T) {
	bare := Session{PID: 1, Name: "bare", CWD: "/w"}
	inTmux := Session{PID: 2, Name: "backed", CWD: "/w", Tmux: "dev:0.0"}
	local := testLocalHost(bare, inTmux)

	for _, mode := range []string{"2", "3"} {
		t.Run("mode"+mode, func(t *testing.T) {
			var b strings.Builder
			RenderAll(&b, mode, local, nil, "", nil, 0, 0, "dir")
			bareRow := findRow(t, b.String(), "bare")
			backedRow := findRow(t, b.String(), "backed")
			if !strings.Contains(bareRow, dim("∅")+" ") {
				t.Fatalf("mode %s: no-tmux session missing marker: %q", mode, bareRow)
			}
			if strings.Contains(backedRow, "∅") {
				t.Fatalf("mode %s: tmux-backed session shows marker: %q", mode, backedRow)
			}
			if visualLen(bareRow) != visualLen(backedRow) {
				t.Fatalf("mode %s: rows misaligned: bare=%d backed=%d", mode, visualLen(bareRow), visualLen(backedRow))
			}
		})
	}

	// The full view already spells out tmux state in its own TMUX column, so
	// it never reserves this slot or shows the marker glyph.
	var full strings.Builder
	RenderAll(&full, "1", local, nil, "", nil, 0, 0, "dir")
	if strings.Contains(full.String(), "∅") {
		t.Fatalf("full view should not show the no-tmux marker:\n%s", full.String())
	}
}

func TestNoTmuxSlotOnlyReservedWhenNeeded(t *testing.T) {
	allBacked := testLocalHost(
		Session{PID: 1, Name: "sess-a", CWD: "/w", Tmux: "dev:0.0"},
		Session{PID: 2, Name: "sess-b", CWD: "/w", Tmux: "dev:0.1"},
	)
	oneBare := testLocalHost(
		Session{PID: 1, Name: "sess-a", CWD: "/w", Tmux: "dev:0.0"},
		Session{PID: 2, Name: "sess-b", CWD: "/w"},
	)

	for _, mode := range []string{"2", "3"} {
		none := BuildTableFrame(mode, allBacked, nil, "", nil, 0, 0, "dir", groupView{})
		with := BuildTableFrame(mode, oneBare, nil, "", nil, 0, 0, "dir", groupView{})

		aNone := findRow(t, frameText(none), "sess-a")
		aWith := findRow(t, frameText(with), "sess-a")
		if visualLen(aWith) != visualLen(aNone)+2 {
			t.Fatalf("mode %s: backed row width = %d, want %d (2-col blank marker slot)\nwith: %q\nnone: %q",
				mode, visualLen(aWith), visualLen(aNone)+2, aWith, aNone)
		}

		hdrNone := findRow(t, frameText(none), "NAME")
		hdrWith := findRow(t, frameText(with), "NAME")
		if strings.HasPrefix(hdrNone, "  ") {
			t.Fatalf("mode %s: all-backed header should be flush: %q", mode, hdrNone)
		}
		if !strings.HasPrefix(hdrWith, "  ") {
			t.Fatalf("mode %s: header should indent by one slot: %q", mode, hdrWith)
		}
	}
}

func TestNoTmuxMarkerSelectedAndHeadlessRowsSuppressDim(t *testing.T) {
	now := time.Now().UnixMilli()
	for _, mode := range []string{"2", "3"} {
		// Selected + headless hits decorateSessionRow's "selected" branch (it
		// takes priority over Headless()), where the body is never dimmed — so
		// this is the proven zero-dim invariant from
		// TestSelectedHeadlessRowsSuppressDim; the marker must use its plain
		// form here too, not the self-contained dim token.
		selectedHeadless := Session{
			PID: 1, Name: "headless", NameSource: "user", CWD: "/w/selected",
			Status: "busy", Entrypoint: "sdk-cli", StartedAt: now,
		}
		row := renderSessionRowForTest(t, mode, selectedHeadless, true)
		inner := strings.TrimSuffix(strings.TrimPrefix(row, ansiSelectedBG), ansiReset)
		if strings.Contains(inner, ansiDim) {
			t.Errorf("mode %s: selected+headless no-tmux row contains dim wrapper: %q", mode, row)
		}
		if !strings.Contains(stripANSI(row), "∅ ") {
			t.Errorf("mode %s: selected+headless no-tmux row missing marker: %q", mode, row)
		}

		// Unselected headless hits the "case session.Headless()" branch, which
		// wraps badge+rail+marker+body in one outer dim(): the marker must not
		// carry its own embedded reset, or that reset would cancel the dim
		// mid-row (the bug this test guards against).
		headless := Session{
			PID: 2, CWD: "/w/ghost", Entrypoint: "sdk-cli", StartedAt: now,
		}
		var b strings.Builder
		RenderAll(&b, mode, testLocalHost(headless), nil, "", nil, 0, 0, "dir")
		headlessRow := findRow(t, b.String(), "ghost")
		if !strings.HasPrefix(headlessRow, ansiDim) {
			t.Fatalf("mode %s: headless no-tmux row not dimmed: %q", mode, headlessRow)
		}
		if inner := strings.TrimSuffix(strings.TrimPrefix(headlessRow, ansiDim), ansiReset); strings.Contains(inner, ansiReset) {
			t.Fatalf("mode %s: headless no-tmux row has mid-row reset: %q", mode, headlessRow)
		}
		if !strings.Contains(stripANSI(headlessRow), "∅ ") {
			t.Fatalf("mode %s: headless no-tmux row missing marker: %q", mode, headlessRow)
		}
	}
}

func TestGroupFilterRendersOnlyMatchingRowsAndEmptyHost(t *testing.T) {
	local := testLocalHost(
		Session{PID: 1, Name: "aaa", CWD: "/w", SessionID: "sid-a"},
		Session{PID: 2, Name: "bbb", CWD: "/w", SessionID: "sid-b"},
	)
	remotes := []RemoteResult{{
		Name:     "dev",
		Sessions: []Session{{PID: 3, Name: "ccc", CWD: "/w", SessionID: "sid-c", Host: "dev"}},
	}}
	gv := groupView{
		groups: map[string]int{"sid-a": 1, "sid-b": 2, "sid-c": 2},
		filter: groupFilter{mode: filterOnly, mask: 1 << 1},
	}
	out := frameText(BuildTableFrame("1", local, remotes, "", nil, 0, 0, "dir", gv))

	if !strings.Contains(out, "aaa") {
		t.Fatalf("group-1 session hidden by its own filter:\n%s", out)
	}
	if strings.Contains(out, "bbb") || strings.Contains(out, "ccc") {
		t.Fatalf("filter leaked non-matching rows:\n%s", out)
	}
	// The remote host has no group-1 session, so it still renders its heading and
	// the empty-host placeholder.
	if !strings.Contains(out, "(no sessions)") {
		t.Fatalf("filtered-empty remote host missing empty-host row:\n%s", out)
	}
}

func TestGroupFilterHeaderIndicator(t *testing.T) {
	local := testLocalHost(Session{PID: 1, Name: "n", CWD: "/w", SessionID: "s"})
	gv := groupView{groups: map[string]int{"s": 3}, filter: groupFilter{mode: filterOnly, mask: 1 << 3}}
	out := frameText(BuildTableFrame("1", local, nil, "", nil, 0, 0, "dir", gv))
	// Colored "only ③" (group 3 -> SGR 33, glyph U+2462).
	want := "\033[33monly \u2462\033[0m"
	if !strings.Contains(out, want) {
		t.Fatalf("header missing filter indicator %q:\n%s", want, out)
	}

	// No filter -> no indicator.
	off := frameText(BuildTableFrame("1", local, nil, "", nil, 0, 0, "dir", groupView{groups: map[string]int{"s": 3}}))
	if strings.Contains(off, "only \u2462") {
		t.Fatalf("indicator shown with no active filter:\n%s", off)
	}
}

func TestGroupSortHeaderIndicator(t *testing.T) {
	local := testLocalHost(Session{PID: 1, Name: "n", CWD: "/w", SessionID: "s"})

	on := frameText(BuildTableFrame("1", local, nil, "", nil, 0, 0, "dir", groupView{groupSort: true}))
	want := dim("group\u2191") // "group\u2191"
	if !strings.Contains(on, want) {
		t.Fatalf("header missing group-sort badge %q:\n%s", want, on)
	}

	off := frameText(BuildTableFrame("1", local, nil, "", nil, 0, 0, "dir", groupView{}))
	if strings.Contains(off, "group\u2191") {
		t.Fatalf("badge shown with group-sort off:\n%s", off)
	}
}

func TestPassesGroupFilter(t *testing.T) {
	groups := map[string]int{"g1": 1, "g2": 2}
	matching := Session{SessionID: "g1"} // group 1
	other := Session{SessionID: "g2"}    // group 2
	ungrouped := Session{SessionID: "u"} // no entry -> group 0
	noID := Session{SessionID: ""}       // never groupable -> group 0

	cases := []struct {
		name   string
		sess   Session
		filter groupFilter
		want   bool
	}{
		{"none admits matching", matching, groupFilter{}, true},
		{"none admits ungrouped", ungrouped, groupFilter{}, true},

		{"only shows matching", matching, groupFilter{mode: filterOnly, mask: 1 << 1}, true},
		{"only hides other group", other, groupFilter{mode: filterOnly, mask: 1 << 1}, false},
		{"only hides ungrouped", ungrouped, groupFilter{mode: filterOnly, mask: 1 << 1}, false},
		{"only hides no-id", noID, groupFilter{mode: filterOnly, mask: 1 << 1}, false},

		{"hide drops matching", matching, groupFilter{mode: filterHide, mask: 1 << 1}, false},
		{"hide keeps other group", other, groupFilter{mode: filterHide, mask: 1 << 1}, true},
		{"hide keeps ungrouped", ungrouped, groupFilter{mode: filterHide, mask: 1 << 1}, true},
		{"hide keeps no-id", noID, groupFilter{mode: filterHide, mask: 1 << 1}, true},
	}
	for _, c := range cases {
		if got := passesGroupFilter(c.sess, groups, c.filter); got != c.want {
			t.Errorf("%s: passesGroupFilter = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestGroupFilterIndicator(t *testing.T) {
	if got := groupFilterIndicator(groupFilter{}); got != "" {
		t.Errorf("no filter: got %q, want empty", got)
	}
	// only mode: "only ③" in group 3's color (SGR 33, glyph U+2462).
	if got, want := groupFilterIndicator(groupFilter{mode: filterOnly, mask: 1 << 3}),
		"\033[33monly ③\033[0m"; got != want {
		t.Errorf("only indicator: got %q, want %q", got, want)
	}
	// hide mode: red "hide" then badges ascending (2,3,5), each in its own color.
	got := groupFilterIndicator(groupFilter{mode: filterHide, mask: 1<<2 | 1<<3 | 1<<5})
	want := "\033[31mhide\033[0m " +
		"\033[35m②\033[0m\033[33m③\033[0m\033[34m⑤\033[0m"
	if got != want {
		t.Errorf("hide indicator: got %q, want %q", got, want)
	}
}

// TestGroupFilterTargetsMatchRenderedRows locks the invariant that makes
// selection correct under a filter: the recorded (selectable) rows in the frame
// must be exactly the selection targets settleRows builds. Filtering lives in two
// places — buildSections (frame) and settleRows (targets) — sharing one
// predicate; if they ever diverge, a filtered-out selection wouldn't fall back.
func TestGroupFilterTargetsMatchRenderedRows(t *testing.T) {
	local := []Session{
		{PID: 1, Name: "aaa", CWD: "/w", SessionID: "sid-a"},
		{PID: 2, Name: "bbb", CWD: "/w", SessionID: "sid-b"},
	}
	remotes := []RemoteResult{
		{Name: "dev", Sessions: []Session{
			{PID: 3, Name: "ccc", CWD: "/w", SessionID: "sid-c", Host: "dev"},
			{PID: 4, Name: "ddd", CWD: "/w", SessionID: "sid-d", Host: "dev"},
		}},
		{Name: "quiet", Sessions: []Session{
			{PID: 5, Name: "eee", CWD: "/w", SessionID: "sid-e", Host: "quiet"},
		}},
	}
	gv := groupView{
		groups: map[string]int{"sid-a": 1, "sid-b": 2, "sid-c": 1, "sid-d": 2, "sid-e": 2},
		filter: groupFilter{mode: filterOnly, mask: 1 << 1},
	}

	frame := BuildTableFrame("1", testLocalHost(local...), remotes, "", nil, 0, 0, "dir", gv)
	rendered := map[string]bool{}
	for _, r := range frame.rows {
		rendered[r.targetID] = true
	}

	targets := buildSelectionTargets(
		filterSessionRows(local, gv),
		filterRemoteResults(remotes, gv),
	)
	want := map[string]bool{}
	for _, tg := range targets {
		want[tg.id] = true
	}

	if len(rendered) != len(want) {
		t.Fatalf("row/target count mismatch:\nrendered=%v\ntargets =%v", rendered, want)
	}
	for id := range want {
		if !rendered[id] {
			t.Fatalf("target %q has no rendered row; the two filter sites diverged:\nrendered=%v\ntargets =%v", id, rendered, want)
		}
	}
}

func TestMatchesTextFilter(t *testing.T) {
	// A session touching every searchable field: display name (Name), cwd, host,
	// and tmux session name (part before ":").
	s := Session{
		Name:      "api-server",
		CWD:       "/home/andy/Developer/trecs-brain",
		Tmux:      "worksesh:1.0",
		SessionID: "sid",
	}
	cases := []struct {
		name  string
		sess  Session
		host  string
		query string
		want  bool
	}{
		// "prod" appears only in the host, isolating host matching from the cwd
		// (which contains "Developer" → would match a "dev" token).
		{"empty query matches", s, "prod-box", "", true},
		{"whitespace-only query matches", s, "prod-box", "   ", true},
		{"match display name", s, "prod-box", "api", true},
		{"match cwd", s, "prod-box", "trecs", true},
		{"match host", s, "prod-box", "prod", true},
		{"match tmux session name", s, "prod-box", "worksesh", true},
		{"tmux window/pane not matched", s, "prod-box", "1.0", false},
		{"case-insensitive query", s, "prod-box", "API-SERVER", true},
		{"case-insensitive field", Session{Name: "API"}, "", "api", true},
		{"all tokens must match (AND) - both present", s, "prod-box", "api trecs", true},
		{"all tokens must match (AND) - one absent", s, "prod-box", "api nope", false},
		{"tokens may match different fields", s, "prod-box", "api prod", true},
		{"no field matches", s, "prod-box", "zzz", false},
		{"empty host is not matched", s, "", "prod", false},
		{"match inferred worktree name", Session{Name: "Ticket review", CWD: "/home/andy/Developer/trecs-brain", WorktreeName: "DR-3141"}, "", "DR-3141", true},
	}
	for _, c := range cases {
		if got := matchesTextFilter(c.sess, c.host, c.query); got != c.want {
			t.Errorf("%s: matchesTextFilter(%q, host=%q) = %v, want %v", c.name, c.query, c.host, got, c.want)
		}
	}
}

// TestTextFilterComposition locks that filterSessionRows applies the group filter
// AND the text query together, using each row's own Host as the searchable host.
func TestTextFilterComposition(t *testing.T) {
	rows := []Session{
		{PID: 1, Name: "api", CWD: "/w", SessionID: "sid-a"}, // group 1, matches "api"
		{PID: 2, Name: "web", CWD: "/w", SessionID: "sid-b"}, // group 1, no "api"
		{PID: 3, Name: "api", CWD: "/w", SessionID: "sid-c"}, // group 2, matches "api"
	}
	gv := groupView{
		groups: map[string]int{"sid-a": 1, "sid-b": 1, "sid-c": 2},
		filter: groupFilter{mode: filterOnly, mask: 1 << 1}, // only group 1
		query:  "api",
	}
	got := filterSessionRows(rows, gv)
	if len(got) != 1 || got[0].PID != 1 {
		t.Fatalf("group AND text should keep only PID 1, got %+v", got)
	}

	// Text-only filter (no group filter) still narrows.
	textOnly := filterSessionRows(rows, groupView{query: "api"})
	if len(textOnly) != 2 {
		t.Fatalf("text-only filter should keep 2 rows (api), got %d", len(textOnly))
	}

	// No filter returns the same backing array unchanged.
	none := filterSessionRows(rows, groupView{})
	if len(none) != len(rows) || &none[0] != &rows[0] {
		t.Fatalf("no filter should return rows unchanged (same backing array)")
	}
}

func TestHideDisabledFilterComposition(t *testing.T) {
	rows := []Session{
		{PID: 1, Name: "api", CWD: "/w", SessionID: "sid-a", Disabled: false},
		{PID: 2, Name: "web", CWD: "/w", SessionID: "sid-b", Disabled: true},
		{PID: 3, Name: "db", CWD: "/w", SessionID: "sid-c", Disabled: true},
	}

	// hideDisabled alone drops the two disabled rows.
	got := filterSessionRows(rows, groupView{hideDisabled: true})
	if len(got) != 1 || got[0].PID != 1 {
		t.Fatalf("hideDisabled should keep only the enabled row, got %+v", got)
	}

	// hideDisabled composes (AND) with the text query.
	gv := groupView{hideDisabled: true, query: "db"}
	got = filterSessionRows(rows, gv)
	if len(got) != 0 {
		t.Fatalf("hideDisabled AND text query should drop the disabled match, got %+v", got)
	}

	// hideDisabled false (default) leaves disabled rows in.
	all := filterSessionRows(rows, groupView{})
	if len(all) != len(rows) || &all[0] != &rows[0] {
		t.Fatalf("hideDisabled=false should return rows unchanged (same backing array)")
	}

	// filterRemoteResults threads hideDisabled through per-host Sessions too.
	remotes := []RemoteResult{{Name: "host1", Sessions: rows}}
	gotRemote := filterRemoteResults(remotes, groupView{hideDisabled: true})
	if len(gotRemote) != 1 || len(gotRemote[0].Sessions) != 1 || gotRemote[0].Sessions[0].PID != 1 {
		t.Fatalf("filterRemoteResults should apply hideDisabled per host, got %+v", gotRemote)
	}
}

func TestTextFilterHeaderIndicator(t *testing.T) {
	local := testLocalHost(Session{PID: 1, Name: "n", CWD: "/w", SessionID: "s"})

	// Query only: dim "/api" after the counts, no group indicator.
	out := frameText(BuildTableFrame("1", local, nil, "", nil, 0, 0, "dir",
		groupView{groups: map[string]int{"s": 3}, query: "api"}))
	if want := dim("/api"); !strings.Contains(out, want) {
		t.Fatalf("header missing text-query indicator %q:\n%s", want, out)
	}
	if strings.Contains(out, "only") {
		t.Fatalf("group indicator shown with no group filter:\n%s", out)
	}

	// None: no query, no indicator.
	none := frameText(BuildTableFrame("1", local, nil, "", nil, 0, 0, "dir",
		groupView{groups: map[string]int{"s": 3}}))
	if strings.Contains(none, dim("/")) {
		t.Fatalf("text-query indicator shown with no query:\n%s", none)
	}

	// Combined: group indicator then dim "/api", separated by two spaces, each
	// re-asserting bold so the trailing [mode] stays bright.
	combined := frameText(BuildTableFrame("1", local, nil, "", nil, 0, 0, "dir",
		groupView{groups: map[string]int{"s": 3}, filter: groupFilter{mode: filterOnly, mask: 1 << 3}, query: "api"}))
	want := colorize(groupSGR[3], "only "+groupBadgeGlyph(3)) + ansiBold + "  " + dim("/api") + ansiBold
	if !strings.Contains(combined, want) {
		t.Fatalf("combined indicator wrong:\nwant substring %q\ngot:\n%s", want, combined)
	}
}

func TestSelectedGroupedRowRestoresSelectionBackground(t *testing.T) {
	gv := groupView{groups: map[string]int{"sid": 4}}
	local := testLocalHost(Session{PID: 1, Name: "sel", CWD: "/w", SessionID: "sid"})
	// PID 1 local row has ID "1"; select it.
	frame := BuildTableFrame("1", local, nil, "1", nil, 0, 0, "dir", gv)
	row := findRow(t, frameText(frame), "sel")
	if !strings.HasPrefix(row, ansiSelectedBG) {
		t.Fatalf("selected row does not open with selection bg: %q", row)
	}
	// The badge's own reset must be followed by a re-asserted selection bg so the
	// highlight survives past the colored glyph (group 4 -> SGR 32, glyph ④).
	want := "\033[32m\u2463 \033[0m" + ansiSelectedBG
	if !strings.Contains(row, want) {
		t.Fatalf("selected grouped badge did not restore bg after reset: %q", row)
	}
}

func TestRenderHeaderShowsFleetBadge(t *testing.T) {
	local := testLocalHost(Session{PID: 1, Name: "galpha", CWD: "/w", SessionID: "sid-a"})
	badge := "FLEET 1 approve · 0 decide"
	frame := BuildTableFrame("1", local, nil, "", nil, 0, 0, "dir", groupView{fleetBadge: badge})
	line := stripANSI(frame.lines[0])
	i, j := strings.Index(line, badge), strings.Index(line, "[full]")
	if i < 0 || j < 0 || i > j {
		t.Fatalf("badge not before [full]: %q", line)
	}
	frame = BuildTableFrame("1", local, nil, "", nil, 0, 0, "dir", groupView{})
	if strings.Contains(stripANSI(frame.lines[0]), "FLEET") {
		t.Fatalf("empty badge drew FLEET: %q", frame.lines[0])
	}
}

func cachedReading(email string, pct float64, at time.Time) remoteClaudeReading {
	return remoteClaudeReading{Account: email, Info: &UsageInfo{FiveHour: &usageBucket{Pct: pct}}, FetchedAt: at}
}

func TestDedupeAccountsFillsFromRemoteCache(t *testing.T) {
	now := time.Now()
	fresh := &UsageInfo{FiveHour: &usageBucket{Pct: 41}}
	remote := func(name string, rs ...remoteClaudeReading) RemoteResult {
		return RemoteResult{Name: name, CachedClaude: rs}
	}

	t.Run("expired local line is filled", func(t *testing.T) {
		lines := dedupeAccounts(
			AccountUsage{Account: "andy@avisoma.com", Info: fresh, FetchedAt: now},
			[]KnownAccountUsage{{Name: "trecs", Account: "andy@trecs.aero", Expired: true}},
			[]RemoteResult{remote("agent-workstation", cachedReading("Andy@Trecs.Aero", 63, now.Add(-time.Minute)))},
		)
		if len(lines) != 2 {
			t.Fatalf("lines = %#v", lines)
		}
		l := lines[1]
		if l.placeholder != "" || l.info == nil || l.info.FiveHour.Pct != 63 || l.via != "agent-workstation" || l.label != "andy@trecs.aero" || l.email != "andy@trecs.aero" || l.mine {
			t.Fatalf("filled line = %#v, want remote numbers under the local label", l)
		}
		if lines[0].via != "" || lines[0].info != fresh {
			t.Fatalf("live line = %#v, want untouched", lines[0])
		}
	})

	t.Run("fresh local line is not replaced", func(t *testing.T) {
		lines := dedupeAccounts(
			AccountUsage{Account: "andy@avisoma.com", Info: fresh, FetchedAt: now.Add(-time.Hour)},
			nil,
			[]RemoteResult{remote("ws", cachedReading("andy@avisoma.com", 99, now))},
		)
		if len(lines) != 1 || lines[0].info != fresh || lines[0].via != "" {
			t.Fatalf("lines = %#v, want the fresh local line", lines)
		}
	})

	t.Run("stale local line only yields to a newer reading", func(t *testing.T) {
		local := AccountUsage{Account: "andy@avisoma.com", Info: fresh, Stale: true, FetchedAt: now.Add(-10 * time.Minute)}
		older := dedupeAccounts(local, nil, []RemoteResult{remote("ws", cachedReading("andy@avisoma.com", 99, now.Add(-20*time.Minute)))})
		if older[0].info != fresh || older[0].via != "" || !older[0].stale {
			t.Fatalf("older remote replaced the line: %#v", older[0])
		}
		newer := dedupeAccounts(local, nil, []RemoteResult{remote("ws", cachedReading("andy@avisoma.com", 99, now.Add(-time.Minute)))})
		if newer[0].info.FiveHour.Pct != 99 || newer[0].via != "ws" || newer[0].stale || !newer[0].mine {
			t.Fatalf("newer remote did not fill: %#v", newer[0])
		}
	})

	t.Run("newest of two remotes wins", func(t *testing.T) {
		lines := dedupeAccounts(
			AccountUsage{Account: "andy@avisoma.com", Info: fresh, FetchedAt: now},
			[]KnownAccountUsage{{Name: "trecs", Account: "andy@trecs.aero", Reason: "rate limited"}},
			[]RemoteResult{
				remote("old", cachedReading("andy@trecs.aero", 10, now.Add(-30*time.Minute))),
				remote("new", cachedReading("andy@trecs.aero", 20, now.Add(-time.Minute))),
				remote("older", cachedReading("andy@trecs.aero", 30, now.Add(-time.Hour))),
			},
		)
		if l := lines[1]; l.via != "new" || l.info.FiveHour.Pct != 20 {
			t.Fatalf("filled line = %#v, want host new's reading", l)
		}
	})

	t.Run("remote-only account adds no line", func(t *testing.T) {
		lines := dedupeAccounts(
			AccountUsage{Account: "andy@avisoma.com", Info: fresh, FetchedAt: now},
			nil,
			[]RemoteResult{remote("ws", cachedReading("stranger@example.com", 50, now))},
		)
		if len(lines) != 1 {
			t.Fatalf("lines = %#v, want the header not to grow", lines)
		}
	})
}

// The via marker hangs off the end like the stale one, adds "stale" once the
// reading is past the stale bound, and takes part in the fit search so a
// narrow clip cannot eat it — nor the label beside it.
func TestWriteUsageHeaderMarksRemoteFilledLine(t *testing.T) {
	now := time.Now()
	accounts := []accountUsageLine{
		{label: "avisoma", email: "andy@avisoma.com", info: &UsageInfo{FiveHour: &usageBucket{Pct: 41}}},
		{label: "trecs", email: "andy@trecs.aero", info: &UsageInfo{FiveHour: &usageBucket{Pct: 63}}, fetchedAt: now.Add(-time.Minute), via: "agent-workstation"},
		{label: "spare", email: "andy@spare.dev", info: &UsageInfo{FiveHour: &usageBucket{Pct: 5}}, fetchedAt: now.Add(-usageNumbersStaleAfter - 3*time.Minute), via: "ws"},
	}
	var b strings.Builder
	writeUsageHeader(&b, accounts, nil, nil, nil, 0)
	lines := strings.Split(strings.TrimRight(b.String(), "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("lines = %#v", lines)
	}
	if !strings.HasSuffix(lines[1], " "+dim("via agent-workstation")) {
		t.Fatalf("via line = %q", lines[1])
	}
	if !strings.HasSuffix(lines[2], " "+dim(usageStaleText+" 7m via ws")) {
		t.Fatalf("old via line = %q, want stale age plus via", lines[2])
	}

	// The same shape as TestWriteUsageHeaderStaleMarkerSurvivesWidthClip:
	// full-email labels that leave the bars all the room there is. The fit
	// search may cut the labels or shorten the marker to one word, but must
	// leave both visible after the clip.
	const cols = 64
	narrow := []accountUsageLine{
		{label: "andy@avisoma.com", email: "andy@avisoma.com", info: &UsageInfo{FiveHour: &usageBucket{Pct: 41}}},
		{label: "andy@trecs.aero", email: "andy@trecs.aero", info: &UsageInfo{FiveHour: &usageBucket{Pct: 63}}, fetchedAt: now.Add(-time.Minute), via: "agent-workstation"},
	}
	b.Reset()
	writeUsageHeader(&b, narrow, nil, nil, nil, cols)
	lines = strings.Split(strings.TrimRight(b.String(), "\n"), "\n")
	line := clipLine(lines[1], cols)
	marker := strings.Contains(line, dim("via agent-workstation")) || strings.HasSuffix(line, " "+dim("via"))
	if !marker || !strings.Contains(line, "63%") {
		t.Fatalf("narrow via line = %q, want marker and numbers to survive the clip", line)
	}
	if !usageLabelShown(line, "andy@trecs.aero") {
		t.Fatalf("narrow via line = %q, want its label to survive too", line)
	}
}

func TestUsageViaHostSanitizes(t *testing.T) {
	for in, want := range map[string]string{
		"agent-workstation":     "agent-workstation",
		"evil\x1b[31m\x07x":     "evil[31mx",
		"\x1b\x00":              "remote",
		strings.Repeat("a", 40): strings.Repeat("a", 32),
	} {
		if got := usageViaHost(in); got != want {
			t.Errorf("usageViaHost(%q) = %q, want %q", in, got, want)
		}
	}
}

// An expired local line filled from a remote keeps the remote's bars and
// still says the local credential is dead; a reason line only says via.
func TestRemoteFilledExpiredLineStillSaysExpired(t *testing.T) {
	now := time.Now()
	lines := dedupeAccounts(
		AccountUsage{Account: "andy@avisoma.com", Info: &UsageInfo{FiveHour: &usageBucket{Pct: 41}}, FetchedAt: now},
		[]KnownAccountUsage{
			{Name: "trecs", Account: "andy@trecs.aero", Expired: true},
			{Name: "spare", Account: "andy@spare.dev", Reason: "rate limited"},
		},
		[]RemoteResult{{Name: "ws", CachedClaude: []remoteClaudeReading{
			cachedReading("andy@trecs.aero", 63, now.Add(-time.Minute)),
			cachedReading("andy@spare.dev", 7, now.Add(-usageNumbersStaleAfter-3*time.Minute)),
		}}},
	)
	if len(lines) != 3 || !lines[1].deadLocal || lines[2].deadLocal {
		t.Fatalf("lines = %#v, want only trecs marked dead", lines)
	}
	var b strings.Builder
	writeUsageHeader(&b, lines, nil, nil, nil, 0)
	out := strings.Split(strings.TrimRight(b.String(), "\n"), "\n")
	if len(out) != 3 {
		t.Fatalf("header = %#v", out)
	}
	if !strings.Contains(out[1], "63%") || !strings.HasSuffix(out[1], " "+dim(usageExpiredText+" · via ws")) {
		t.Fatalf("expired-filled line = %q, want bars plus %q", out[1], usageExpiredText+" · via ws")
	}
	if !strings.HasSuffix(out[2], " "+dim(usageStaleText+" 7m via ws")) || strings.Contains(out[2], usageExpiredText) {
		t.Fatalf("reason-filled line = %q, want only the stale via marker", out[2])
	}

	// The marker takes part in the fit search, so the clip cannot eat it: the
	// line keeps the whole marker, or at least the one word "expired", and its
	// label beside it.
	const cols = 64
	narrow := []accountUsageLine{
		{label: "andy@avisoma.com", email: "andy@avisoma.com", info: &UsageInfo{FiveHour: &usageBucket{Pct: 41}}},
		lines[1],
	}
	narrow[1].label = "andy@trecs.aero"
	b.Reset()
	writeUsageHeader(&b, narrow, nil, nil, nil, cols)
	clipped := clipLine(strings.Split(strings.TrimRight(b.String(), "\n"), "\n")[1], cols)
	whole := strings.HasSuffix(clipped, " "+dim(usageExpiredText+" · via ws"))
	short := strings.HasSuffix(clipped, " "+dim("expired"))
	if !(whole || short) || !strings.Contains(clipped, "63%") {
		t.Fatalf("narrow expired-filled line = %q, want bars and the marker", clipped)
	}
	if !usageLabelShown(clipped, "andy@trecs.aero") {
		t.Fatalf("narrow expired-filled line = %q, want its label to survive too", clipped)
	}
}

// A live account with no numbers of its own gets its line from a remote's
// reading, labelled even when alone; without a reading it is still dropped.
func TestDedupeAccountsFillsANumberlessLiveLine(t *testing.T) {
	now := time.Now()
	local := AccountUsage{Account: "andy@avisoma.com"}
	if lines := dedupeAccounts(local, nil, []RemoteResult{{Name: "ws"}}); len(lines) != 0 {
		t.Fatalf("lines = %#v, want a numberless live line still dropped", lines)
	}
	remotes := []RemoteResult{{Name: "ws", CachedClaude: []remoteClaudeReading{
		cachedReading("Andy@Avisoma.com", 33, now.Add(-time.Minute)),
		cachedReading("stranger@example.com", 50, now),
	}}}
	lines := dedupeAccounts(local, nil, remotes)
	if len(lines) != 1 {
		t.Fatalf("lines = %#v, want only the live line", lines)
	}
	l := lines[0]
	if !l.mine || l.via != "ws" || l.info == nil || l.info.FiveHour.Pct != 33 || l.label != "andy" {
		t.Fatalf("live line = %#v", l)
	}
	var b strings.Builder
	writeUsageHeader(&b, lines, nil, nil, nil, 0)
	out := strings.TrimRight(b.String(), "\n")
	if !strings.HasPrefix(out, usageLinePrefix("andy")) || !strings.HasSuffix(out, " "+dim("via ws")) {
		t.Fatalf("sole via line = %q, want it labelled, not bare", out)
	}
	// An unknown live identity has nothing to match.
	if lines := dedupeAccounts(AccountUsage{}, nil, remotes); len(lines) != 0 {
		t.Fatalf("lines = %#v, want none with no live email", lines)
	}
}

// The Claude header reads wk, then the model-scoped weekly, then 5h, then
// credits (Andy, 2026-11-22).
func TestClaudeSegsOrder(t *testing.T) {
	info := &UsageInfo{
		FiveHour:          &usageBucket{Pct: 42},
		SevenDay:          usageBucket{Pct: 13},
		WeeklyScopedLabel: "Fable",
		WeeklyScoped:      usageBucket{Pct: 10},
		Credits:           creditsInfo{Enabled: true, Limit: 100, Used: 5},
	}
	var got []string
	for _, s := range claudeSegs(info) {
		got = append(got, s.label)
	}
	if want := "wk Fable 5h cr"; strings.Join(got, " ") != want {
		t.Fatalf("claudeSegs order = %q, want %q", strings.Join(got, " "), want)
	}
}

func vertexHeaderFixture(spent, budget float64) VertexSpend {
	start, reset := vertexBillingMonth(time.Now())
	return VertexSpend{Project: "proj", SpentUSD: spent, BudgetUSD: budget, Pct: vertexPct(spent, budget),
		MonthStart: start, ResetsAt: reset, FetchedAt: time.Now().Add(-time.Minute)}
}

func vertexHeader(vertex []VertexSpend, accounts []accountUsageLine, cols int) string {
	var b strings.Builder
	writeUsageHeader(&b, accounts, nil, nil, vertex, cols)
	return b.String()
}

// With a budget the vertex row is a "mo" bar like every other line, coloured
// by the shared thresholds; without one it is text; with no numbers, "?".
func TestWriteUsageHeaderVertexBar(t *testing.T) {
	cases := []struct {
		name  string
		v     VertexSpend
		want  string // ANSI stripped
		color string // the bar's SGR code, "" for none
	}{
		{"5%", vertexHeaderFixture(250, 5000), "vx mo █░░░░░░░░░   5% $250/$5,000", ""},
		{"85%", vertexHeaderFixture(4250, 5000), "vx mo █████████░  85% $4,250/$5,000", "33"},
		{"100%", vertexHeaderFixture(5000, 5000), "vx mo ██████████ 100% $5,000/$5,000", "1;31"},
	}
	for _, c := range cases {
		raw := strings.TrimRight(vertexHeader([]VertexSpend{c.v}, nil, 0), "\n")
		if got := stripANSI(raw); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
		if c.color != "" && !strings.Contains(raw, "\033["+c.color+"m█") {
			t.Errorf("%s: bar not coloured %s: %q", c.name, c.color, raw)
		}
		if c.color == "" && strings.Contains(raw, "\033[33m") {
			t.Errorf("%s: bar coloured: %q", c.name, raw)
		}
	}
	if got := vertexHeader([]VertexSpend{vertexHeaderFixture(253.4, 0)}, nil, 0); got != dim("vx")+" $253\n" {
		t.Errorf("no budget: %q", got)
	}
	if got := vertexHeader([]VertexSpend{{Project: "p", Reason: "unauthorized", BudgetUSD: 5000}}, nil, 0); got != dim("vx")+" "+dim("?")+"\n" {
		t.Errorf("no numbers: %q", got)
	}

	stale := vertexHeaderFixture(250, 5000)
	stale.Stale, stale.Reason = true, "no token"
	if got := stripANSI(vertexHeader([]VertexSpend{stale}, nil, 0)); got != "vx mo █░░░░░░░░░   5% $250/$5,000 stale\n" {
		t.Errorf("stale: %q", got)
	}
	// Old numbers read stale with no Stale flag; 29 min do not.
	old := vertexHeaderFixture(250, 5000)
	if text, _ := vertexHeaderMarks(old, old.FetchedAt.Add(31*time.Minute)); stripANSI(text) != " stale" {
		t.Errorf("31 min old marks = %q", text)
	}
	if text, n := vertexHeaderMarks(old, old.FetchedAt.Add(29*time.Minute)); text != "" || n != 0 {
		t.Errorf("29 min old marks = %q %d", text, n)
	}

	unpriced := vertexHeaderFixture(0, 5000)
	unpriced.Unpriced = []string{"claude-new-9"}
	raw := vertexHeader([]VertexSpend{unpriced}, nil, 0)
	if got := stripANSI(raw); got != "vx mo ░░░░░░░░░░   0% $0/$5,000 +unpriced\n" {
		t.Errorf("unpriced: %q", got)
	}
	if !strings.Contains(raw, colorize("33", "+unpriced")) {
		t.Errorf("unpriced not amber: %q", raw)
	}
	unpriced.BudgetUSD, unpriced.Pct, unpriced.SpentUSD, unpriced.Stale = 0, 0, 12, true
	if got := stripANSI(vertexHeader([]VertexSpend{unpriced}, nil, 0)); got != "vx $12 +unpriced stale\n" {
		t.Errorf("unpriced no budget stale: %q", got)
	}
}

// Beside other lines the vertex line is the last block, its bar in the same
// column as theirs; several projects each carry their project.
func TestWriteUsageHeaderVertexLayout(t *testing.T) {
	info := &UsageInfo{FiveHour: &usageBucket{Pct: 41}, SevenDay: usageBucket{Pct: 13}}
	accounts := []accountUsageLine{{label: "andy", email: "andy@example.com", info: info, mine: true}}
	lines := strings.Split(stripANSI(strings.TrimRight(vertexHeader([]VertexSpend{vertexHeaderFixture(250, 5000)}, accounts, 0), "\n")), "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "claude wk ") || !strings.HasPrefix(lines[1], "vx     mo ") {
		t.Fatalf("lines = %q", lines)
	}
	v2 := vertexHeaderFixture(4250, 5000)
	v2.Project = "other"
	got := stripANSI(vertexHeader([]VertexSpend{vertexHeaderFixture(250, 5000), v2}, nil, 0))
	want := "vx proj  mo █░░░░░░░░░   5% $250/$5,000\nvx other mo █████████░  85% $4,250/$5,000\n"
	if got != want {
		t.Fatalf("two projects = %q, want %q", got, want)
	}
}

// When no layout fits, the vertex lines drop before the Claude line loses
// anything: the result is the Claude line alone.
func TestWriteUsageHeaderNarrowDropsVertexFirst(t *testing.T) {
	info := &UsageInfo{FiveHour: &usageBucket{Pct: 41}, SevenDay: usageBucket{Pct: 13}}
	accounts := []accountUsageLine{{label: "andy", email: "andy@example.com", info: info, mine: true}}
	vx := []VertexSpend{vertexHeaderFixture(250, 5000)}
	if got := stripANSI(vertexHeader(vx, accounts, 80)); !strings.Contains(got, "vx     mo ") {
		t.Fatalf("wide = %q", got)
	}
	for _, cols := range []int{16, 24} {
		if got, base := vertexHeader(vx, accounts, cols), vertexHeader(nil, accounts, cols); got != base {
			t.Errorf("cols=%d: with vertex %q, want the Claude line alone %q", cols, got, base)
		}
	}
	// A sole vertex line that cannot fit drops too.
	if got := vertexHeader(vx, nil, 10); got != "" {
		t.Errorf("sole vertex at 10 cols = %q", got)
	}
	// A plain (no budget) vertex line drops with the rest.
	plain := []VertexSpend{vertexHeaderFixture(253, 0), vertexHeaderFixture(250, 5000)}
	plain[1].Project = "other"
	if got, base := vertexHeader(plain, accounts, 16), vertexHeader(nil, accounts, 16); got != base {
		t.Errorf("plain line kept at 16 cols: %q", got)
	}
}

func TestDedupeVertexSpend(t *testing.T) {
	old := vertexHeaderFixture(1, 0)
	newer := vertexHeaderFixture(2, 0)
	newer.FetchedAt = old.FetchedAt.Add(time.Minute)
	other := vertexHeaderFixture(3, 0)
	other.Project = "other"
	got := dedupeVertexSpend([]VertexSpend{old}, []RemoteResult{{Name: "a", VertexSpend: []VertexSpend{newer, other}}, {Name: "b"}}, time.Now())
	if len(got) != 2 || got[0].Project != "proj" || got[0].SpentUSD != 2 || got[1].Project != "other" {
		t.Fatalf("dedupe = %+v", got)
	}
	// A remote's last-month row (its month has reset) drops, even if newer.
	lastMonth := vertexHeaderFixture(9, 0)
	lastMonth.Project = "gone"
	lastMonth.ResetsAt = time.Now().Add(-time.Minute)
	lastProj := newer
	lastProj.ResetsAt = time.Now()
	lastProj.FetchedAt = newer.FetchedAt.Add(time.Hour)
	got = dedupeVertexSpend(nil, []RemoteResult{{Name: "a", VertexSpend: []VertexSpend{lastMonth, old, lastProj}}}, time.Now())
	if len(got) != 1 || got[0].Project != "proj" || got[0].SpentUSD != 1 {
		t.Fatalf("dedupe with last month's rows = %+v", got)
	}
}
