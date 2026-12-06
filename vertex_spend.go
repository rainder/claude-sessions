package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	_ "time/tzdata" // America/Los_Angeles on hosts without a zoneinfo database
	"unicode/utf8"
)

// Vertex Claude spend: month-to-date Claude cost on a Vertex AI project,
// estimated from Cloud Monitoring's token counts × list price, against an
// optional monthly budget. An estimate (no discounts, no taxes) until a
// billing export replaces it. Claude only: Gemini and other Vertex spend are
// not counted. An unknown model or token type is never priced at $0: its
// tokens are listed in Unpriced and its $ is not guessed.
//
// Spec: docs/superpowers/specs/2026-12-06-vertex-spend-design.md.

// vertexPrice is one model's list price, USD per 1M tokens.
type vertexPrice struct {
	Input        float64 `json:"input"`
	Output       float64 `json:"output"`
	CacheWrite   float64 `json:"cacheWrite"`
	CacheWrite1h float64 `json:"cacheWrite1h"`
	CacheRead    float64 `json:"cacheRead"`
}

// vertexDefaultPrices is Anthropic's list price (platform.claude.com
// pricing, 2026-12-06): Google's page could not be read by machine. Haiku
// 5.5's >100K-prompt tier cannot be told apart in the metric, so its lower
// rate is used. Config `prices` corrects any drift, per model id.
var vertexDefaultPrices = map[string]vertexPrice{
	"claude-haiku-4-5":  {1, 5, 1.25, 2, 0.10},
	"claude-haiku-5-5":  {0.10, 0.50, 0.125, 0.20, 0.01},
	"claude-sonnet-4-5": {3, 15, 3.75, 6, 0.30},
	"claude-sonnet-4-6": {3, 15, 3.75, 6, 0.30},
	"claude-sonnet-5":   {2, 10, 2.50, 4, 0.20},
	"claude-sonnet-5-5": {2, 10, 2.50, 4, 0.10},
	"claude-opus-4-5":   {5, 25, 6.25, 10, 0.50},
	"claude-opus-4-6":   {5, 25, 6.25, 10, 0.50},
	"claude-opus-4-7":   {5, 25, 6.25, 10, 0.50},
	"claude-opus-4-8":   {5, 25, 6.25, 10, 0.50},
	"claude-opus-5":     {5, 25, 6.25, 10, 0.50},
	"claude-opus-5-5":   {4, 20, 5, 8, 0.20},
	"claude-fable-5":    {10, 50, 12.50, 20, 1},
	"claude-fable-5-1":  {10, 50, 12.50, 20, 0.25},
	"claude-fable-5-2":  {8, 40, 10, 16, 0.20},
}

// vertexRegionalPremium applies to every location but `global`: Anthropic's
// documented regional/multi-region premium for 4.5+ models on Vertex.
const vertexRegionalPremium = 1.10

// vertexSpendConfig is ~/.config/claude-sessions/vertex-spend.json. Missing
// file = off; a bad file keeps the last good config.
type vertexSpendConfig struct {
	Enabled   bool                           `json:"enabled"`
	Project   string                         `json:"project"`
	BudgetUSD float64                        `json:"budgetUSD"`
	Prices    map[string]vertexPriceOverride `json:"prices"`
}

// vertexPriceOverride is one config `prices` entry: only the fields it sets
// override the built-in price (vertexPrices). Unknown field names are a
// parse error.
type vertexPriceOverride struct {
	Input        *float64 `json:"input"`
	Output       *float64 `json:"output"`
	CacheWrite   *float64 `json:"cacheWrite"`
	CacheWrite1h *float64 `json:"cacheWrite1h"`
	CacheRead    *float64 `json:"cacheRead"`
}

// parseVertexSpendConfig reads the config strictly, like
// parseAutoSwitchConfig: an unknown key, trailing data or a negative amount
// is an error, and the caller keeps the last good config. An empty project
// takes defaultProject (settings.json's ANTHROPIC_VERTEX_PROJECT_ID).
func parseVertexSpendConfig(data []byte, defaultProject string) (vertexSpendConfig, error) {
	var c vertexSpendConfig
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return vertexSpendConfig{}, fmt.Errorf("not valid JSON: %v", err)
	}
	if dec.More() {
		return vertexSpendConfig{}, errors.New("trailing data after the JSON object")
	}
	if c.BudgetUSD < 0 {
		return vertexSpendConfig{}, errors.New("budgetUSD must not be negative")
	}
	for model, p := range c.Prices {
		for _, f := range []*float64{p.Input, p.Output, p.CacheWrite, p.CacheWrite1h, p.CacheRead} {
			if f != nil && *f < 0 {
				return vertexSpendConfig{}, fmt.Errorf("prices for %q must not be negative", model)
			}
		}
	}
	c.Project = strings.TrimSpace(c.Project)
	if c.Project == "" {
		c.Project = defaultProject
	}
	return c, nil
}

// vertexDefaultProject is ANTHROPIC_VERTEX_PROJECT_ID from the env block of
// ~/.claude/settings.json, "" on any failure.
func vertexDefaultProject() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(home, ".claude", "settings.json"))
	if err != nil {
		return ""
	}
	var st struct {
		Env map[string]json.RawMessage `json:"env"`
	}
	if json.Unmarshal(data, &st) != nil {
		return ""
	}
	var v string
	if json.Unmarshal(st.Env["ANTHROPIC_VERTEX_PROJECT_ID"], &v) != nil {
		return ""
	}
	return strings.TrimSpace(v)
}

// vertexPrices is the built-in table with the config's entries laid over
// it field by field: a field an entry sets wins, a field it leaves out keeps
// the built-in price ($0 for a model the built-in table lacks: the user's
// own table).
func vertexPrices(c vertexSpendConfig) map[string]vertexPrice {
	out := make(map[string]vertexPrice, len(vertexDefaultPrices)+len(c.Prices))
	for k, v := range vertexDefaultPrices {
		out[k] = v
	}
	set := func(dst *float64, src *float64) {
		if src != nil {
			*dst = *src
		}
	}
	for k, o := range c.Prices {
		p := out[k]
		set(&p.Input, o.Input)
		set(&p.Output, o.Output)
		set(&p.CacheWrite, o.CacheWrite)
		set(&p.CacheWrite1h, o.CacheWrite1h)
		set(&p.CacheRead, o.CacheRead)
		out[k] = p
	}
	return out
}

// vertexTokenRow is one Monitoring series summed over the billing month.
type vertexTokenRow struct {
	Model, Type, Location string
	Tokens                int64
}

// vertexPacific is Google's billing zone. time/tzdata is embedded, so the
// load cannot fail on a host without a zoneinfo database; the fixed offset
// is a last resort only.
var vertexPacific = func() *time.Location {
	loc, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		return time.FixedZone("PST", -8*3600)
	}
	return loc
}()

// vertexBillingMonth is the calendar month in America/Los_Angeles holding
// now (Google bills in Pacific time): its start and the next month's start.
func vertexBillingMonth(now time.Time) (start, reset time.Time) {
	p := now.In(vertexPacific)
	start = time.Date(p.Year(), p.Month(), 1, 0, 0, 0, 0, vertexPacific)
	reset = start.AddDate(0, 1, 0)
	return start, reset
}

// vertexPriceFor is the per-1M price of one token type, false when the type
// is unknown.
func vertexPriceFor(p vertexPrice, typ string) (float64, bool) {
	switch typ {
	case "input":
		return p.Input, true
	case "output":
		return p.Output, true
	case "cache_write_input":
		return p.CacheWrite, true
	case "cache_write_1h_input":
		return p.CacheWrite1h, true
	case "cache_read_input":
		return p.CacheRead, true
	}
	return 0, false
}

// vertexSpendUSD prices the rows: Σ tokens × price[model][type] / 1e6, × 1.10
// off `global`. Only `claude-` models count (count-tokens and Gemini drop);
// an `@date` suffix prices as the bare id. An unknown model ("model") or
// token type ("model/type") is listed in unpriced, sorted and unique, and
// adds nothing to usd.
func vertexSpendUSD(rows []vertexTokenRow, prices map[string]vertexPrice) (usd float64, unpriced []string) {
	seen := map[string]bool{}
	for _, r := range rows {
		model := r.Model
		if i := strings.IndexByte(model, '@'); i >= 0 {
			model = model[:i]
		}
		if !strings.HasPrefix(model, "claude-") {
			continue
		}
		p, ok := prices[model]
		if !ok {
			seen[model] = true
			continue
		}
		per, ok := vertexPriceFor(p, r.Type)
		if !ok {
			seen[model+"/"+r.Type] = true
			continue
		}
		cost := float64(r.Tokens) * per / 1e6
		if r.Location != "global" {
			cost *= vertexRegionalPremium
		}
		usd += cost
	}
	for k := range seen {
		unpriced = append(unpriced, k)
	}
	sort.Strings(unpriced)
	return usd, unpriced
}

// VertexSpend is one project's month-to-date Claude spend, as served in
// /usage and /usage/numbers. With Reason set and no prior numbers of this
// billing month, SpentUSD is 0 and FetchedAt is zero: no $ is known.
type VertexSpend struct {
	Project    string    `json:"project"`
	SpentUSD   float64   `json:"spentUSD"`
	BudgetUSD  float64   `json:"budgetUSD,omitempty"`
	Pct        float64   `json:"pct,omitempty"`
	MonthStart time.Time `json:"monthStart"`
	ResetsAt   time.Time `json:"resetsAt"`
	FetchedAt  time.Time `json:"fetchedAt"`
	Stale      bool      `json:"stale"`
	Reason     string    `json:"reason,omitempty"`
	Unpriced   []string  `json:"unpriced,omitempty"`
}

// vertexPct is spent as a percent of the budget, 0 without a budget.
func vertexPct(spent, budget float64) float64 {
	if budget <= 0 || math.IsNaN(spent) {
		return 0
	}
	return spent / budget * 100
}

// vertexUSD is a dollar amount with cents and thousands separators:
// 1234.5 → "$1,234.50".
func vertexUSD(v float64) string {
	cents := int64(math.Round(v * 100))
	sign := ""
	if cents < 0 {
		sign, cents = "-", -cents
	}
	return fmt.Sprintf("%s$%s.%02d", sign, moneyGrouped(float64(cents/100), 0), cents%100)
}

// vertexHasNumbers reports whether a row carries a $ figure: a row with only
// a Reason (no good fetch this billing month) has none.
func vertexHasNumbers(v VertexSpend) bool { return !v.FetchedAt.IsZero() }

// vertexColor is the SGR code for a budget percent: amber from 80%, red from
// 100% (over budget).
func vertexColor(pct float64) string {
	switch {
	case pct >= 100:
		return "1;31"
	case pct >= 80:
		return "33"
	}
	return ""
}

// vertexSpendStaleAfter is the age past which a row reads as stale even
// when its Stale flag is false: the cache file of a server that stopped
// polling must not pass as live.
const vertexSpendStaleAfter = 3 * vertexSpendInterval

// vertexSpendStale reports whether a row's numbers are not live: carried
// after a failed fetch, or fetched more than vertexSpendStaleAfter ago. A
// row with no numbers yet is never stale (it shows its Reason instead).
func vertexSpendStale(v VertexSpend, now time.Time) bool {
	if !vertexHasNumbers(v) {
		return false
	}
	return v.Stale || now.Sub(v.FetchedAt) > vertexSpendStaleAfter
}

// vertexHeaderText is the TUI header's text for one row, after its "vx"
// label: "$412/$1,000 41%" (the percent coloured), "$412" without a budget,
// "?" with no numbers; an amber "+unpriced" follows when some model or token
// type had no price, then a dim "stale" when vertexSpendStale.
func vertexHeaderText(v VertexSpend, now time.Time) string {
	if !vertexHasNumbers(v) {
		return "?"
	}
	text := "$" + moneyGrouped(v.SpentUSD*100, 2)
	if v.BudgetUSD > 0 {
		text += "/$" + moneyGrouped(v.BudgetUSD*100, 2) + " " + colorize(vertexColor(v.Pct), fmt.Sprintf("%.0f%%", v.Pct))
	}
	if len(v.Unpriced) > 0 {
		text += " " + colorize(vertexColor(80), "+unpriced")
	}
	if vertexSpendStale(v, now) {
		text += " " + dim(usageStaleText)
	}
	return text
}

// dedupeVertexSpend is the header's Vertex rows: this host's first, then
// each remote's in config order, one per project (Monitoring counts tokens
// per project, so two hosts on one project report the same spend); the
// newest reading of a project wins, in its first slot. A row whose month
// has reset (ResetsAt not after now: a remote's last-month row) drops.
func dedupeVertexSpend(local []VertexSpend, remotes []RemoteResult, now time.Time) []VertexSpend {
	var out []VertexSpend
	at := map[string]int{}
	add := func(v VertexSpend) {
		if !v.ResetsAt.After(now) {
			return
		}
		if i, ok := at[v.Project]; ok {
			if v.FetchedAt.After(out[i].FetchedAt) {
				out[i] = v
			}
			return
		}
		at[v.Project] = len(out)
		out = append(out, v)
	}
	for _, v := range local {
		add(v)
	}
	for _, r := range remotes {
		for _, v := range r.VertexSpend {
			add(v)
		}
	}
	return out
}

// writeVertexHeaderLines draws the header's vx lines after every other
// usage line: the label ("vx", or "vx <project>" when several projects
// show) padded to labelW (or to the widest vx label, when wider), then
// vertexHeaderText. They take no part in the
// other lines' fit search, so they never cost a Claude line room; a line that
// does not fit whole in cols is dropped instead.
func writeVertexHeaderLines(w io.Writer, rows []VertexSpend, labelW, cols int, now time.Time) {
	labels := make([]string, len(rows))
	for i, v := range rows {
		labels[i] = "vx"
		if len(rows) > 1 {
			labels[i] += " " + strings.ReplaceAll(fleetDisplayText(v.Project), "\n", " ")
		}
		if n := utf8.RuneCountInString(labels[i]); n > labelW {
			labelW = n
		}
	}
	for i, v := range rows {
		label := labels[i]
		pad := labelW - utf8.RuneCountInString(label)
		if pad < 0 {
			pad = 0
		}
		line := usageLinePrefix(label+strings.Repeat(" ", pad)) + vertexHeaderText(v, now)
		if cols > 0 && visualLen(line) > cols {
			continue
		}
		fmt.Fprintln(w, line)
	}
}

// vertexTableCells is `claude-sessions usage`'s row for one Vertex project:
// pct (blank without a budget) and the amount-and-reset cell, "$412.30 /
// $1,000.00 est" (+unpriced when a model or token type has no price) then
// the reset.
func vertexTableCells(v VertexSpend, now time.Time) (pct, amountResets string) {
	resets := usageResetsCell(&v.ResetsAt, now)
	if !vertexHasNumbers(v) {
		return "-", "-  " + resets
	}
	amount := vertexUSD(v.SpentUSD)
	if v.BudgetUSD > 0 {
		amount += " / " + vertexUSD(v.BudgetUSD)
		pct = fmt.Sprintf("%.0f%%", v.Pct)
	}
	amount += " est"
	if len(v.Unpriced) > 0 {
		amount += " +unpriced"
	}
	return pct, amount + "  " + resets
}
