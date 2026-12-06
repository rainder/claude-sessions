package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// stubVertex installs fake seams for one test and restores the panicking
// TestMain defaults after it.
func stubVertex(t *testing.T, token func(context.Context) (string, error), get func(context.Context, string, string) (int, []byte, error)) {
	t.Helper()
	oldTok, oldGet := vertexAccessToken, vertexMonitoringGet
	vertexAccessToken, vertexMonitoringGet = token, get
	t.Cleanup(func() { vertexAccessToken, vertexMonitoringGet = oldTok, oldGet })
}

func okToken(context.Context) (string, error) { return "tok", nil }

func vertexSeries(model, typ, loc string, points ...int64) string {
	var ps []string
	for _, p := range points {
		ps = append(ps, fmt.Sprintf(`{"interval":{},"value":{"int64Value":"%d"}}`, p))
	}
	return fmt.Sprintf(`{"metric":{"type":"aiplatform.googleapis.com/publisher/online_serving/token_count","labels":{"type":%q}},"resource":{"type":"aiplatform.googleapis.com/PublisherModel","labels":{"model_user_id":%q,"location":%q}},"points":[%s]}`,
		typ, model, loc, strings.Join(ps, ","))
}

func TestFetchVertexTokensPages(t *testing.T) {
	var urls []string
	stubVertex(t, okToken, func(_ context.Context, u, token string) (int, []byte, error) {
		if token != "tok" {
			t.Errorf("token = %q", token)
		}
		urls = append(urls, u)
		if len(urls) == 1 {
			return 200, []byte(`{"timeSeries":[` + vertexSeries("claude-opus-5-5", "input", "global", 600, 400) + `],"nextPageToken":"p2"}`), nil
		}
		return 200, []byte(`{"timeSeries":[` + vertexSeries("claude-haiku-4-5", "output", "eu", 7) + `]}`), nil
	})
	start := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	end := start.Add(5 * 24 * time.Hour)
	rows, err := fetchVertexTokens(context.Background(), "proj", start, end)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0] != (vertexTokenRow{"claude-opus-5-5", "input", "global", 1000}) || rows[1] != (vertexTokenRow{"claude-haiku-4-5", "output", "eu", 7}) {
		t.Fatalf("rows = %+v", rows)
	}
	if len(urls) != 2 {
		t.Fatalf("requests = %d", len(urls))
	}
	u1, err := url.Parse(urls[0])
	if err != nil {
		t.Fatal(err)
	}
	if u1.Host != "monitoring.googleapis.com" || u1.Path != "/v3/projects/proj/timeSeries" {
		t.Fatalf("url = %s", urls[0])
	}
	q := u1.Query()
	if f := q.Get("filter"); !strings.Contains(f, `resource.label.model_user_id=starts_with("claude-")`) ||
		!strings.Contains(f, `metric.type="aiplatform.googleapis.com/publisher/online_serving/token_count"`) {
		t.Fatalf("filter = %q", f)
	}
	if q.Get("interval.startTime") != "2026-12-01T08:00:00Z" || q.Get("interval.endTime") != "2026-12-06T08:00:00Z" {
		t.Fatalf("interval = %q %q", q.Get("interval.startTime"), q.Get("interval.endTime"))
	}
	if q.Get("aggregation.alignmentPeriod") != "432000s" || q.Get("aggregation.perSeriesAligner") != "ALIGN_SUM" || q.Get("aggregation.crossSeriesReducer") != "REDUCE_SUM" {
		t.Fatalf("aggregation = %v", q)
	}
	if g := q["aggregation.groupByFields"]; len(g) != 3 || g[0] != "resource.label.model_user_id" || g[1] != "metric.label.type" || g[2] != "resource.label.location" {
		t.Fatalf("groupBy = %q", g)
	}
	if q.Get("pageToken") != "" {
		t.Fatalf("first request has a page token")
	}
	u2, _ := url.Parse(urls[1])
	if u2.Query().Get("pageToken") != "p2" {
		t.Fatalf("second request = %s", urls[1])
	}
}

func TestFetchVertexTokensShortInterval(t *testing.T) {
	var got string
	stubVertex(t, okToken, func(_ context.Context, u, _ string) (int, []byte, error) {
		got = u
		return 200, []byte(`{}`), nil
	})
	start := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	rows, err := fetchVertexTokens(context.Background(), "proj", start, start.Add(10*time.Second))
	if err != nil || len(rows) != 0 {
		t.Fatalf("rows %v err %v", rows, err)
	}
	u, _ := url.Parse(got)
	if u.Query().Get("aggregation.alignmentPeriod") != "60s" {
		t.Fatalf("alignmentPeriod = %q", u.Query().Get("aggregation.alignmentPeriod"))
	}
}

func TestFetchVertexTokensBadData(t *testing.T) {
	for _, body := range []string{`{`, `{"timeSeries":[` + strings.Replace(vertexSeries("claude-opus-5-5", "input", "global", 1), `"1"`, `"x"`, 1) + `]}`} {
		stubVertex(t, okToken, func(context.Context, string, string) (int, []byte, error) { return 200, []byte(body), nil })
		_, err := fetchVertexTokens(context.Background(), "proj", time.Unix(0, 0), time.Unix(3600, 0))
		if vertexReason(err) != "bad data" {
			t.Fatalf("body %q: err %v reason %q", body, err, vertexReason(err))
		}
	}
}

func TestVertexReason(t *testing.T) {
	cases := []struct {
		status int
		err    error
		want   string
	}{
		{0, &vertexTokenError{errors.New("gcloud: not found")}, "no token"},
		{401, nil, "unauthorized"},
		{403, nil, "unauthorized"},
		{429, nil, "rate limited"},
		{500, nil, "server error"},
		{503, nil, "server error"},
		{0, errors.New("dial tcp: no route to host"), "unreachable"},
		{200, nil, "bad data"}, // 200 with an undecodable body
		{404, nil, "bad data"},
	}
	for _, c := range cases {
		token := okToken
		if c.err != nil {
			var te *vertexTokenError
			if errors.As(c.err, &te) {
				token = func(context.Context) (string, error) { return "", te.err }
			}
		}
		stubVertex(t, token, func(context.Context, string, string) (int, []byte, error) {
			if c.err != nil {
				return 0, nil, c.err
			}
			return c.status, []byte(`not json`), nil
		})
		_, err := fetchVertexTokens(context.Background(), "proj", time.Unix(0, 0), time.Unix(3600, 0))
		if got := vertexReason(err); got != c.want {
			t.Errorf("status %d err %v: reason %q, want %q", c.status, c.err, got, c.want)
		}
	}
	if vertexReason(nil) != "" {
		t.Fatal("nil error has a reason")
	}
}

type vertexRig struct {
	dir, cfg, cache string
	now             time.Time
	hub             *vertexSpendHub
}

func newVertexRig(t *testing.T, config string, now time.Time) *vertexRig {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	r := &vertexRig{dir: t.TempDir(), now: now}
	r.cfg = filepath.Join(r.dir, "vertex-spend.json")
	r.cache = filepath.Join(r.dir, "state", "vertex-spend.json")
	if config != "" {
		if err := os.WriteFile(r.cfg, []byte(config), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	r.hub = newVertexSpendHub(r.cfg, r.cache, func() time.Time { return r.now })
	return r
}

func opusMillionInput(context.Context, string, string) (int, []byte, error) {
	return 200, []byte(`{"timeSeries":[` + vertexSeries("claude-opus-5-5", "input", "global", 1_000_000) + `]}`), nil
}

var vertexDec5 = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

func TestVertexSpendHubPass(t *testing.T) {
	r := newVertexRig(t, `{"enabled":true,"project":"p","budgetUSD":100}`, vertexDec5)
	stubVertex(t, okToken, opusMillionInput)
	r.hub.pass(context.Background())
	snap := r.hub.snapshot()
	if len(snap) != 1 {
		t.Fatalf("snapshot = %+v", snap)
	}
	v := snap[0]
	start, reset := vertexBillingMonth(vertexDec5)
	if v.Project != "p" || math.Abs(v.SpentUSD-4) > 1e-9 || v.BudgetUSD != 100 || math.Abs(v.Pct-4) > 1e-9 ||
		v.Stale || v.Reason != "" || !v.FetchedAt.Equal(vertexDec5) || !v.MonthStart.Equal(start) || !v.ResetsAt.Equal(reset) {
		t.Fatalf("snapshot = %+v", v)
	}
	cached := loadVertexSpendCache(r.cache, vertexDec5)
	if len(cached) != 1 || math.Abs(cached[0].SpentUSD-4) > 1e-9 || cached[0].Project != "p" {
		t.Fatalf("cache = %+v", cached)
	}
}

func TestVertexSpendHubDefaultProject(t *testing.T) {
	r := newVertexRig(t, `{"enabled":true}`, vertexDec5)
	home := os.Getenv("HOME")
	_ = os.MkdirAll(filepath.Join(home, ".claude"), 0o755)
	if err := os.WriteFile(filepath.Join(home, ".claude", "settings.json"), []byte(`{"env":{"ANTHROPIC_VERTEX_PROJECT_ID":"from-settings"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var path string
	stubVertex(t, okToken, func(ctx context.Context, u, tok string) (int, []byte, error) {
		pu, _ := url.Parse(u)
		path = pu.Path
		return opusMillionInput(ctx, u, tok)
	})
	r.hub.pass(context.Background())
	snap := r.hub.snapshot()
	if len(snap) != 1 || snap[0].Project != "from-settings" || path != "/v3/projects/from-settings/timeSeries" || snap[0].Pct != 0 {
		t.Fatalf("snapshot %+v path %q", snap, path)
	}
}

func TestVertexSpendHubFailureKeepsLastGood(t *testing.T) {
	r := newVertexRig(t, `{"enabled":true,"project":"p","budgetUSD":100}`, vertexDec5)
	stubVertex(t, okToken, opusMillionInput)
	r.hub.pass(context.Background())
	r.now = vertexDec5.Add(10 * time.Minute)
	stubVertex(t, func(context.Context) (string, error) { return "", errors.New("gcloud: not logged in") },
		func(context.Context, string, string) (int, []byte, error) {
			t.Fatal("fetched without a token")
			return 0, nil, nil
		})
	r.hub.pass(context.Background())
	snap := r.hub.snapshot()
	if len(snap) != 1 || !snap[0].Stale || snap[0].Reason != "no token" || math.Abs(snap[0].SpentUSD-4) > 1e-9 ||
		!snap[0].FetchedAt.Equal(vertexDec5) || math.Abs(snap[0].Pct-4) > 1e-9 {
		t.Fatalf("snapshot = %+v", snap)
	}
	cached := loadVertexSpendCache(r.cache, r.now)
	if len(cached) != 1 || !cached[0].Stale || cached[0].Reason != "no token" || math.Abs(cached[0].SpentUSD-4) > 1e-9 {
		t.Fatalf("cache = %+v", cached)
	}
	// A recovered fetch clears Stale and Reason.
	stubVertex(t, okToken, opusMillionInput)
	r.hub.pass(context.Background())
	if snap := r.hub.snapshot(); len(snap) != 1 || snap[0].Stale || snap[0].Reason != "" || !snap[0].FetchedAt.Equal(r.now) {
		t.Fatalf("recovered snapshot = %+v", snap)
	}
}

func TestVertexSpendHubLastGoodFromDisk(t *testing.T) {
	r := newVertexRig(t, `{"enabled":true,"project":"p"}`, vertexDec5)
	stubVertex(t, okToken, opusMillionInput)
	r.hub.pass(context.Background())
	// A restarted server: a fresh hub over the same cache.
	h2 := newVertexSpendHub(r.cfg, r.cache, func() time.Time { return vertexDec5.Add(time.Hour) })
	stubVertex(t, okToken, func(context.Context, string, string) (int, []byte, error) { return 503, nil, nil })
	h2.pass(context.Background())
	snap := h2.snapshot()
	if len(snap) != 1 || !snap[0].Stale || snap[0].Reason != "server error" || math.Abs(snap[0].SpentUSD-4) > 1e-9 {
		t.Fatalf("snapshot = %+v", snap)
	}
}

func TestVertexSpendHubNoPriorNumbers(t *testing.T) {
	r := newVertexRig(t, `{"enabled":true,"project":"p","budgetUSD":100}`, vertexDec5)
	stubVertex(t, okToken, func(context.Context, string, string) (int, []byte, error) { return 403, []byte(`{"error":{}}`), nil })
	r.hub.pass(context.Background())
	snap := r.hub.snapshot()
	start, reset := vertexBillingMonth(vertexDec5)
	if len(snap) != 1 || snap[0].Reason != "unauthorized" || snap[0].SpentUSD != 0 || snap[0].Stale ||
		snap[0].Project != "p" || !snap[0].FetchedAt.IsZero() || !snap[0].MonthStart.Equal(start) || !snap[0].ResetsAt.Equal(reset) {
		t.Fatalf("snapshot = %+v", snap)
	}
}

func TestVertexSpendMonthRollover(t *testing.T) {
	nov := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	r := newVertexRig(t, `{"enabled":true,"project":"p"}`, nov)
	stubVertex(t, okToken, opusMillionInput)
	r.hub.pass(context.Background())
	if c := loadVertexSpendCache(r.cache, nov); len(c) != 1 {
		t.Fatalf("november cache = %+v", c)
	}
	if c := loadVertexSpendCache(r.cache, vertexDec5); c != nil {
		t.Fatalf("december read of a november cache = %+v", c)
	}
	r.now = vertexDec5
	stubVertex(t, okToken, func(context.Context, string, string) (int, []byte, error) { return 429, nil, nil })
	r.hub.pass(context.Background())
	snap := r.hub.snapshot()
	start, _ := vertexBillingMonth(vertexDec5)
	if len(snap) != 1 || snap[0].SpentUSD != 0 || snap[0].Stale || snap[0].Reason != "rate limited" || !snap[0].MonthStart.Equal(start) {
		t.Fatalf("snapshot after rollover = %+v", snap)
	}
}

func TestVertexSpendHubDisabled(t *testing.T) {
	never := func(t *testing.T) {
		stubVertex(t, func(context.Context) (string, error) {
			t.Fatal("token seam called while disabled")
			return "", nil
		}, func(context.Context, string, string) (int, []byte, error) {
			t.Fatal("monitoring seam called while disabled")
			return 0, nil, nil
		})
	}
	r := newVertexRig(t, "", vertexDec5)
	never(t)
	r.hub.pass(context.Background())
	if snap := r.hub.snapshot(); snap != nil {
		t.Fatalf("missing config: snapshot = %+v", snap)
	}

	// Turned off after a good pass: the row and its cache go away.
	r2 := newVertexRig(t, `{"enabled":true,"project":"p"}`, vertexDec5)
	stubVertex(t, okToken, opusMillionInput)
	r2.hub.pass(context.Background())
	if err := os.WriteFile(r2.cfg, []byte(`{"enabled":false,"project":"p","budgetUSD":5}`), 0o600); err != nil {
		t.Fatal(err)
	}
	never(t)
	r2.hub.pass(context.Background())
	if snap := r2.hub.snapshot(); snap != nil {
		t.Fatalf("disabled: snapshot = %+v", snap)
	}
	if c := loadVertexSpendCache(r2.cache, vertexDec5); c != nil {
		t.Fatalf("disabled: cache = %+v", c)
	}
}

func TestVertexSpendHubBadConfigKeepsLastGood(t *testing.T) {
	r := newVertexRig(t, `{"enabled":true,"project":"p","budgetUSD":100}`, vertexDec5)
	stubVertex(t, okToken, opusMillionInput)
	r.hub.pass(context.Background())
	if err := os.WriteFile(r.cfg, []byte(`{"enabled":true,"budgetUSD":-5,"x":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	r.hub.pass(context.Background())
	if snap := r.hub.snapshot(); len(snap) != 1 || snap[0].BudgetUSD != 100 || snap[0].Project != "p" {
		t.Fatalf("snapshot = %+v", snap)
	}
}

// In a Pacific month's first minute the pass does not fetch (Monitoring's
// 60 s minimum window would reach into last month): it publishes $0 for the
// new month, with no Reason.
func TestVertexSpendHubFirstMinuteOfMonth(t *testing.T) {
	pt, _ := time.LoadLocation("America/Los_Angeles")
	now := time.Date(2026, 12, 1, 0, 0, 30, 0, pt)
	r := newVertexRig(t, `{"enabled":true,"project":"p","budgetUSD":100}`, now)
	stubVertex(t, func(context.Context) (string, error) {
		t.Fatal("token asked in the first minute")
		return "", nil
	}, func(context.Context, string, string) (int, []byte, error) {
		t.Fatal("fetched in the first minute")
		return 0, nil, nil
	})
	r.hub.pass(context.Background())
	snap := r.hub.snapshot()
	start, reset := vertexBillingMonth(now)
	if len(snap) != 1 || snap[0].SpentUSD != 0 || snap[0].Reason != "" || snap[0].Stale || snap[0].Pct != 0 ||
		!snap[0].MonthStart.Equal(start) || !snap[0].ResetsAt.Equal(reset) || !snap[0].FetchedAt.Equal(now) {
		t.Fatalf("snapshot = %+v", snap)
	}
	// A minute in, the normal fetch runs.
	r.now = now.Add(time.Minute)
	stubVertex(t, okToken, opusMillionInput)
	r.hub.pass(context.Background())
	if snap := r.hub.snapshot(); len(snap) != 1 || math.Abs(snap[0].SpentUSD-4) > 1e-9 {
		t.Fatalf("second pass = %+v", snap)
	}
}

// A config that cannot be stat'ed (not "missing") keeps the current config:
// the row is not switched off and the cache file is not deleted.
func TestVertexSpendHubConfigStatErrorKeepsConfig(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	r := newVertexRig(t, "", vertexDec5)
	cfgDir := filepath.Join(r.dir, "cfg")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(cfgDir, "vertex-spend.json")
	if err := os.WriteFile(cfg, []byte(`{"enabled":true,"project":"p"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	r.hub = newVertexSpendHub(cfg, r.cache, func() time.Time { return r.now })
	stubVertex(t, okToken, opusMillionInput)
	r.hub.pass(context.Background())
	if snap := r.hub.snapshot(); len(snap) != 1 {
		t.Fatalf("first pass = %+v", snap)
	}
	if err := os.Chmod(cfgDir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(cfgDir, 0o755) })
	if _, err := os.Stat(cfg); err == nil || os.IsNotExist(err) {
		t.Skipf("stat through a 000 directory gave %v", err)
	}
	r.now = vertexDec5.Add(10 * time.Minute)
	r.hub.pass(context.Background())
	snap := r.hub.snapshot()
	if len(snap) != 1 || snap[0].Project != "p" || !snap[0].FetchedAt.Equal(r.now) {
		t.Fatalf("pass with an unreadable config = %+v", snap)
	}
	if c := loadVertexSpendCache(r.cache, r.now); len(c) != 1 {
		t.Fatalf("cache after an unreadable config = %+v", c)
	}

	// A hub that never read a good config touches nothing either.
	h2 := newVertexSpendHub(cfg, r.cache, func() time.Time { return r.now })
	h2.pass(context.Background())
	if h2.snapshot() != nil {
		t.Fatalf("fresh hub snapshot = %+v", h2.snapshot())
	}
	if c := loadVertexSpendCache(r.cache, r.now); len(c) != 1 {
		t.Fatalf("fresh hub deleted the cache: %+v", c)
	}
}
