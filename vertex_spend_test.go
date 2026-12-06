package main

import (
	"math"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestVertexSpendUSD(t *testing.T) {
	rows := []vertexTokenRow{
		{"claude-opus-5-5", "input", "global", 1_000_000},             // $4
		{"claude-opus-5-5", "cache_read_input", "global", 10_000_000}, // $2
		{"claude-haiku-4-5@20251001", "output", "global", 1_000_000},  // $5
		{"claude-sonnet-5-5", "output", "eu", 1_000_000},              // $10 × 1.1 = $11
		{"count-tokens", "input", "global", 9_000_000},                // dropped
		{"gemini-4-neon", "input", "global", 9_000_000},               // dropped
		{"claude-new-9", "input", "global", 1},                        // unpriced
		{"claude-opus-5-5", "weird_type", "global", 1},                // unpriced
	}
	usd, unpriced := vertexSpendUSD(rows, vertexDefaultPrices)
	if math.Abs(usd-22) > 1e-9 {
		t.Fatalf("usd = %v, want 22", usd)
	}
	want := []string{"claude-new-9", "claude-opus-5-5/weird_type"}
	if !reflect.DeepEqual(unpriced, want) {
		t.Fatalf("unpriced = %q", unpriced)
	}
}

func TestVertexSpendUSDCacheWrites(t *testing.T) {
	rows := []vertexTokenRow{
		{"claude-opus-5-5", "cache_write_input", "global", 1_000_000},    // $5
		{"claude-opus-5-5", "cache_write_1h_input", "global", 1_000_000}, // $8
		{"claude-opus-5-5", "output", "us-east5", 1_000_000},             // $20 × 1.1 = $22
		{"claude-opus-5-5", "output", "global", 0},
	}
	usd, unpriced := vertexSpendUSD(rows, vertexDefaultPrices)
	if math.Abs(usd-35) > 1e-9 || unpriced != nil {
		t.Fatalf("usd = %v unpriced = %q, want 35 and none", usd, unpriced)
	}
}

func TestVertexSpendUSDUnpricedUnique(t *testing.T) {
	rows := []vertexTokenRow{
		{"claude-new-9@20270101", "input", "global", 5},
		{"claude-new-9", "output", "eu", 5},
		{"claude-opus-5-5", "weird_type", "global", 1},
		{"claude-opus-5-5", "weird_type", "eu", 1},
	}
	usd, unpriced := vertexSpendUSD(rows, vertexDefaultPrices)
	if usd != 0 {
		t.Fatalf("usd = %v, want 0", usd)
	}
	want := []string{"claude-new-9", "claude-opus-5-5/weird_type"}
	if !reflect.DeepEqual(unpriced, want) {
		t.Fatalf("unpriced = %q, want %q", unpriced, want)
	}
}

func TestVertexPricesConfigOverride(t *testing.T) {
	c, err := parseVertexSpendConfig([]byte(`{"enabled":true,"prices":{"claude-opus-5-5":{"input":3},"claude-new-9":{"input":1}}}`), "p")
	if err != nil {
		t.Fatal(err)
	}
	prices := vertexPrices(c)
	rows := []vertexTokenRow{
		{"claude-opus-5-5", "input", "global", 1_000_000}, // $3, was $4
		{"claude-new-9", "input", "global", 1_000_000},    // $1, was unpriced
		{"claude-haiku-4-5", "output", "global", 1_000_000},
	}
	usd, unpriced := vertexSpendUSD(rows, prices)
	if math.Abs(usd-9) > 1e-9 || unpriced != nil {
		t.Fatalf("usd = %v unpriced = %q, want 9 and none", usd, unpriced)
	}
	if vertexDefaultPrices["claude-opus-5-5"].Input != 4 {
		t.Fatal("override mutated the built-in table")
	}
}

func TestVertexBillingMonth(t *testing.T) {
	vilnius, _ := time.LoadLocation("Europe/Vilnius")
	start, reset := vertexBillingMonth(time.Date(2026, 12, 1, 5, 0, 0, 0, vilnius))
	pt, _ := time.LoadLocation("America/Los_Angeles")
	if !start.Equal(time.Date(2026, 11, 1, 0, 0, 0, 0, pt)) || !reset.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, pt)) {
		t.Fatalf("start %v reset %v", start, reset)
	}
	// December rolls into the next year.
	start, reset = vertexBillingMonth(time.Date(2026, 12, 31, 23, 0, 0, 0, pt))
	if !start.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, pt)) || !reset.Equal(time.Date(2027, 1, 1, 0, 0, 0, 0, pt)) {
		t.Fatalf("start %v reset %v", start, reset)
	}
}

func TestParseVertexSpendConfig(t *testing.T) {
	c, err := parseVertexSpendConfig([]byte(`{"enabled":true,"budgetUSD":1000,"prices":{"claude-opus-5-5":{"input":3}}}`), "proj")
	if err != nil || !c.Enabled || c.Project != "proj" || c.BudgetUSD != 1000 || c.Prices["claude-opus-5-5"].Input == nil || *c.Prices["claude-opus-5-5"].Input != 3 {
		t.Fatalf("%+v %v", c, err)
	}
	if _, err := parseVertexSpendConfig([]byte(`{"budgetUSD":-1}`), ""); err == nil {
		t.Fatal("negative budget accepted")
	}
	if _, err := parseVertexSpendConfig([]byte(`{`), ""); err == nil {
		t.Fatal("torn file accepted")
	}
	c, err = parseVertexSpendConfig([]byte(`{"enabled":true,"project":"mine"}`), "proj")
	if err != nil || c.Project != "mine" {
		t.Fatalf("explicit project: %+v %v", c, err)
	}
	if _, err := parseVertexSpendConfig([]byte(`{"prices":{"claude-x":{"input":-1}}}`), ""); err == nil {
		t.Fatal("negative price accepted")
	}
	if _, err := parseVertexSpendConfig([]byte(`{"prices":{"claude-x":{"inptu":1}}}`), ""); err == nil {
		t.Fatal("unknown price field accepted")
	}
}

func TestVertexDefaultProject(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if got := vertexDefaultProject(); got != "" {
		t.Fatalf("missing settings: %q", got)
	}
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, ".claude", "settings.json")
	if err := os.WriteFile(path, []byte(`{"env":{"CLAUDE_CODE_USE_VERTEX":"1","ANTHROPIC_VERTEX_PROJECT_ID":"trecs-x"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := vertexDefaultProject(); got != "trecs-x" {
		t.Fatalf("got %q", got)
	}
	if err := os.WriteFile(path, []byte(`{"env":`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := vertexDefaultProject(); got != "" {
		t.Fatalf("torn settings: %q", got)
	}
}

// A config entry overrides only the fields it sets; the rest keep the
// built-in price, or $0 for a model the built-in table lacks.
func TestVertexPricesFieldOverlay(t *testing.T) {
	c, err := parseVertexSpendConfig([]byte(`{"prices":{"claude-opus-5-5":{"input":3},"claude-new-9":{"output":7}}}`), "p")
	if err != nil {
		t.Fatal(err)
	}
	prices := vertexPrices(c)
	if got, want := prices["claude-opus-5-5"], (vertexPrice{3, 20, 5, 8, 0.20}); got != want {
		t.Fatalf("opus = %+v, want %+v", got, want)
	}
	if got, want := prices["claude-new-9"], (vertexPrice{Output: 7}); got != want {
		t.Fatalf("new model = %+v, want %+v", got, want)
	}
	// An explicit 0 is a set field, not an omitted one.
	c, _ = parseVertexSpendConfig([]byte(`{"prices":{"claude-opus-5-5":{"output":0}}}`), "p")
	if got := vertexPrices(c)["claude-opus-5-5"]; got.Output != 0 || got.Input != 4 {
		t.Fatalf("explicit zero = %+v", got)
	}
}

func TestVertexSpendStale(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	v := VertexSpend{Project: "p", FetchedAt: now.Add(-29 * time.Minute)}
	if vertexSpendStale(v, now) {
		t.Fatal("29 min old reads stale")
	}
	v.FetchedAt = now.Add(-31 * time.Minute)
	if !vertexSpendStale(v, now) {
		t.Fatal("31 min old reads live")
	}
	if !vertexSpendStale(VertexSpend{FetchedAt: now, Stale: true}, now) {
		t.Fatal("Stale flag ignored")
	}
	if vertexSpendStale(VertexSpend{Reason: "no token", Stale: true}, now) {
		t.Fatal("a row with no numbers reads stale")
	}
}
