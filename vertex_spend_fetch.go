package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The Vertex spend poller: server only, every vertexSpendInterval, only
// while vertex-spend.json is enabled. Clients never fetch: they read the
// server's snapshot (/usage, /usage/numbers) or the cache file.

const (
	vertexSpendInterval   = 10 * time.Minute
	vertexTokenTimeout    = 20 * time.Second
	vertexMonitoringTO    = 30 * time.Second
	vertexMonitoringCap   = 4 << 20 // response body cap, bytes
	vertexMonitoringPages = 50      // a nextPageToken chain longer than this is bad data
	vertexTokenCountType  = "aiplatform.googleapis.com/publisher/online_serving/token_count"
)

// vertexAccessToken is a gcloud access token for the Monitoring call. A seam:
// TestMain makes it panic, so no test runs the real gcloud.
var vertexAccessToken = func(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, vertexTokenTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "gcloud", "auth", "print-access-token")
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	tok := strings.TrimSpace(string(out))
	if tok == "" {
		return "", errors.New("gcloud printed no token")
	}
	return tok, nil
}

// vertexMonitoringGet is one authorized GET. The body is read up to
// vertexMonitoringCap+1 bytes, so the caller can tell a cut body. A seam:
// TestMain makes it panic, so no test reaches the network.
var vertexMonitoringGet = func(ctx context.Context, u, token string) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, vertexMonitoringTO)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, vertexMonitoringCap+1))
	if err != nil {
		return 0, nil, err
	}
	return resp.StatusCode, body, nil
}

// Failure kinds for vertexReason. Anything else is a transport error.
type vertexTokenError struct{ err error }

func (e *vertexTokenError) Error() string { return "vertex: no access token: " + e.err.Error() }

type vertexStatusError struct{ status int }

func (e *vertexStatusError) Error() string {
	return fmt.Sprintf("vertex: monitoring HTTP %d", e.status)
}

type vertexDataError struct{ msg string }

func (e *vertexDataError) Error() string { return "vertex: bad monitoring data: " + e.msg }

// vertexReason maps a fetch error to its fixed tag, never error text: no
// token, unauthorized, rate limited, server error, unreachable, bad data.
// An unexpected status (404, 400) is bad data: the query or the project is
// wrong, not the network. nil is "".
func vertexReason(err error) string {
	if err == nil {
		return ""
	}
	var te *vertexTokenError
	var se *vertexStatusError
	var de *vertexDataError
	switch {
	case errors.As(err, &te):
		return "no token"
	case errors.As(err, &se):
		switch {
		case se.status == 401 || se.status == 403:
			return "unauthorized"
		case se.status == 429:
			return "rate limited"
		case se.status >= 500:
			return "server error"
		}
		return "bad data"
	case errors.As(err, &de):
		return "bad data"
	}
	return "unreachable"
}

// vertexTimeSeriesPage is the part of a timeSeries.list page we read.
type vertexTimeSeriesPage struct {
	TimeSeries []struct {
		Metric struct {
			Labels map[string]string `json:"labels"`
		} `json:"metric"`
		Resource struct {
			Labels map[string]string `json:"labels"`
		} `json:"resource"`
		Points []struct {
			Value struct {
				Int64Value *string `json:"int64Value"`
			} `json:"value"`
		} `json:"points"`
	} `json:"timeSeries"`
	NextPageToken string `json:"nextPageToken"`
}

// vertexQuery is the timeSeries.list URL for Claude token counts over
// [start, end], one alignment period, summed per model × type × location.
func vertexQuery(project string, start, end time.Time, pageToken string) string {
	secs := int64(end.Sub(start) / time.Second)
	if secs < 60 {
		secs = 60
	}
	q := url.Values{}
	q.Set("filter", `metric.type="`+vertexTokenCountType+`" AND resource.label.model_user_id=starts_with("claude-")`)
	q.Set("interval.startTime", start.UTC().Format(time.RFC3339))
	q.Set("interval.endTime", end.UTC().Format(time.RFC3339))
	q.Set("aggregation.alignmentPeriod", strconv.FormatInt(secs, 10)+"s")
	q.Set("aggregation.perSeriesAligner", "ALIGN_SUM")
	q.Set("aggregation.crossSeriesReducer", "REDUCE_SUM")
	q["aggregation.groupByFields"] = []string{"resource.label.model_user_id", "metric.label.type", "resource.label.location"}
	if pageToken != "" {
		q.Set("pageToken", pageToken)
	}
	return "https://monitoring.googleapis.com/v3/projects/" + url.PathEscape(project) + "/timeSeries?" + q.Encode()
}

// fetchVertexTokens reads the project's Claude token counts for [start,
// end]: one row per series with all its points summed, across every page.
// The filter already keeps `claude-` models; vertexSpendUSD checks again.
func fetchVertexTokens(ctx context.Context, project string, start, end time.Time) ([]vertexTokenRow, error) {
	token, err := vertexAccessToken(ctx)
	if err != nil {
		return nil, &vertexTokenError{err}
	}
	var rows []vertexTokenRow
	pageToken := ""
	for page := 0; ; page++ {
		if page >= vertexMonitoringPages {
			return nil, &vertexDataError{"too many pages"}
		}
		status, body, err := vertexMonitoringGet(ctx, vertexQuery(project, start, end, pageToken), token)
		if err != nil {
			return nil, err
		}
		if status != http.StatusOK {
			return nil, &vertexStatusError{status}
		}
		if len(body) > vertexMonitoringCap {
			return nil, &vertexDataError{"response too large"}
		}
		var p vertexTimeSeriesPage
		if err := json.Unmarshal(body, &p); err != nil {
			return nil, &vertexDataError{"not valid JSON"}
		}
		for _, ts := range p.TimeSeries {
			r := vertexTokenRow{
				Model:    ts.Resource.Labels["model_user_id"],
				Type:     ts.Metric.Labels["type"],
				Location: ts.Resource.Labels["location"],
			}
			for _, pt := range ts.Points {
				if pt.Value.Int64Value == nil {
					return nil, &vertexDataError{"point without int64Value"}
				}
				n, err := strconv.ParseInt(*pt.Value.Int64Value, 10, 64)
				if err != nil || n < 0 {
					return nil, &vertexDataError{"bad int64Value"}
				}
				r.Tokens += n
			}
			rows = append(rows, r)
		}
		if p.NextPageToken == "" {
			return rows, nil
		}
		pageToken = p.NextPageToken
	}
}

func vertexSpendConfigPath() string {
	if dir := ConfigDir(); dir != "" {
		return filepath.Join(dir, "vertex-spend.json")
	}
	return ""
}

func vertexSpendCachePath() string {
	if dir := claudeSessionsStateDir(); dir != "" {
		return filepath.Join(dir, "vertex-spend.json")
	}
	return ""
}

// loadVertexSpendCache is the cache file's rows of now's billing month, nil
// on a missing or bad file. Disk only: ?cached=1 and the CLI read this. A
// row from an earlier month is dropped, never shown as this month's.
func loadVertexSpendCache(path string, now time.Time) []VertexSpend {
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var rows []VertexSpend
	if json.Unmarshal(data, &rows) != nil {
		return nil
	}
	start, _ := vertexBillingMonth(now)
	var out []VertexSpend
	for _, r := range rows {
		if r.MonthStart.Equal(start) {
			out = append(out, r)
		}
	}
	return out
}

// vertexCacheReadEvery bounds how often the TUI re-reads the cache file.
const vertexCacheReadEvery = 30 * time.Second

// vertexCacheReader is the TUI's view of this host's Vertex spend: the local
// service's cache file, re-read at most every vertexCacheReadEvery (the
// frame loop asks every frame). Used from the TUI's main loop only.
type vertexCacheReader struct {
	at   time.Time
	rows []VertexSpend
}

func (r *vertexCacheReader) get(now time.Time) []VertexSpend {
	if r.at.IsZero() || now.Sub(r.at) >= vertexCacheReadEvery || now.Before(r.at) {
		r.at, r.rows = now, loadVertexSpendCache(vertexSpendCachePath(), now)
	}
	return r.rows
}

// vertexSpendHub runs the poll and holds its latest row.
type vertexSpendHub struct {
	configPath, cachePath string
	now                   func() time.Time

	passMu     sync.Mutex // one pass at a time; guards the fields below it
	cfg        vertexSpendConfig
	cfgSeen    bool
	cfgMissing bool
	cfgStatErr bool // the last stat failed other than not-exist (logged once)
	cfgMod     time.Time
	cfgSize    int64
	last       *VertexSpend // last good numbers (FetchedAt set)
	diskLoaded bool         // last was seeded from the cache file once

	mu  sync.Mutex // guards cur
	cur []VertexSpend
}

func newVertexSpendHub(configPath, cachePath string, now func() time.Time) *vertexSpendHub {
	if now == nil {
		now = time.Now
	}
	return &vertexSpendHub{configPath: configPath, cachePath: cachePath, now: now}
}

// run passes once now, then every vertexSpendInterval until ctx ends.
func (h *vertexSpendHub) run(ctx context.Context) {
	h.pass(ctx)
	t := time.NewTicker(vertexSpendInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			h.pass(ctx)
		}
	}
}

// snapshot is the latest row, nil when the feature is off.
func (h *vertexSpendHub) snapshot() []VertexSpend {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cur == nil {
		return nil
	}
	out := make([]VertexSpend, len(h.cur))
	copy(out, h.cur)
	return out
}

func (h *vertexSpendHub) set(rows []VertexSpend) {
	h.mu.Lock()
	h.cur = rows
	h.mu.Unlock()
}

// reloadConfigLocked re-reads the config on an (mtime, size) change, like
// the auto-switch loop: missing = off, a bad file is logged once per change
// and the last good config stays. An empty project takes settings.json's.
//
// known is false when the file could not be stat'ed for a reason other than
// not existing (a permission or I/O error): the current config stays, and
// the caller must not read that as "off".
func (h *vertexSpendHub) reloadConfigLocked() (cfg vertexSpendConfig, known bool) {
	st, err := os.Stat(h.configPath)
	if h.configPath != "" && err != nil && !os.IsNotExist(err) {
		if !h.cfgStatErr {
			fmt.Fprintf(os.Stderr, "vertex spend: cannot stat %s; keeping the current config\n", h.configPath)
		}
		h.cfgStatErr = true
		return h.cfg, false
	}
	h.cfgStatErr = false
	if h.configPath == "" || err != nil {
		h.cfg, h.cfgSeen, h.cfgMissing = vertexSpendConfig{}, true, true
		return h.cfg, true
	}
	if h.cfgSeen && !h.cfgMissing && st.ModTime().Equal(h.cfgMod) && st.Size() == h.cfgSize {
		return h.cfg, true
	}
	h.cfgSeen, h.cfgMissing, h.cfgMod, h.cfgSize = true, false, st.ModTime(), st.Size()
	data, err := os.ReadFile(h.configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "vertex spend: cannot read %s; keeping the last good config\n", h.configPath)
		return h.cfg, true
	}
	c, err := parseVertexSpendConfig(data, "")
	if err != nil {
		fmt.Fprintf(os.Stderr, "vertex spend: %s: %v; keeping the last good config\n", h.configPath, err)
		return h.cfg, true
	}
	if c.Project == "" {
		c.Project = vertexDefaultProject()
	}
	if c.Enabled && c.Project == "" {
		fmt.Fprintf(os.Stderr, "vertex spend: %s: no project (and no ANTHROPIC_VERTEX_PROJECT_ID in settings.json); off\n", h.configPath)
	}
	h.cfg = c
	return h.cfg, true
}

// pass is one poll: reload the config; off (or no project) = no row, no
// fetch and no cache file. On: token → fetch → price → cache → swap. A
// failure keeps the last good numbers of this billing month and project
// with Stale and the Reason tag, FetchedAt unchanged; with none, a row with
// the Reason and no $.
func (h *vertexSpendHub) pass(ctx context.Context) {
	h.passMu.Lock()
	defer h.passMu.Unlock()
	cfg, known := h.reloadConfigLocked()
	if !cfg.Enabled || cfg.Project == "" {
		if !known {
			return // unreadable config and none enabled yet: touch nothing
		}
		if h.cachePath != "" {
			_ = os.Remove(h.cachePath) // ?cached=1 must not show a row that is off
		}
		h.last, h.diskLoaded = nil, true
		h.set(nil)
		return
	}
	now := h.now()
	start, reset := vertexBillingMonth(now)
	if !h.diskLoaded {
		h.diskLoaded = true
		for _, r := range loadVertexSpendCache(h.cachePath, now) {
			if r.Project == cfg.Project && !r.FetchedAt.IsZero() {
				h.last = &r
				break
			}
		}
	}

	var row VertexSpend
	var rows []vertexTokenRow
	var err error
	// Monitoring needs a window of at least 60 s. In a month's first minute,
	// widening the window would count last month's tokens: nothing is spent
	// yet, so this pass publishes $0 for the new month without a fetch.
	if now.Sub(start) >= time.Minute {
		rows, err = fetchVertexTokens(ctx, cfg.Project, start, now)
	}
	if err == nil {
		usd, unpriced := vertexSpendUSD(rows, vertexPrices(cfg))
		row = VertexSpend{Project: cfg.Project, SpentUSD: usd, MonthStart: start, ResetsAt: reset,
			FetchedAt: now, Unpriced: unpriced}
		good := row
		h.last = &good
	} else if l := h.last; l != nil && l.Project == cfg.Project && l.MonthStart.Equal(start) {
		row = *l
		row.Stale, row.Reason = true, vertexReason(err)
	} else {
		row = VertexSpend{Project: cfg.Project, MonthStart: start, ResetsAt: reset, Reason: vertexReason(err)}
	}
	row.BudgetUSD = cfg.BudgetUSD
	row.Pct = vertexPct(row.SpentUSD, cfg.BudgetUSD)
	if row.FetchedAt.IsZero() {
		row.Pct = 0
	}
	out := []VertexSpend{row}
	if data, err := json.Marshal(out); err == nil && h.cachePath != "" {
		if err := writeFileAtomic(h.cachePath, data, 0o600); err != nil {
			fmt.Fprintln(os.Stderr, "vertex spend: cannot write the cache file")
		}
	}
	h.set(out)
}
