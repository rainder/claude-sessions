package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// The cost cache on disk. Without it every restart re-reads every live
// transcript from its first byte: tens of GB on a busy host, during which
// GET /sessions has no list to serve and the host reads as unreachable.
//
// One file per transcript, written by scanCostIncremental every costSaveStep
// bytes of a long scan and, after a scan, once costSaveDue. Small files matter:
// a busy host has thousands of finished subagent transcripts that add up to
// gigabytes. Best effort: a missing,
// torn or outdated file only costs the full scan. No lock: the server and a TUI
// on one host may both write, each a whole valid file (temp-then-rename).

// costSaveStep is a var so tests can shorten it.
var costSaveStep int64 = 16 << 20

// costSaveMin is the growth below which a finished scan is not worth a write.
const costSaveMin = 256 << 10

// costSaveDue reports whether the bytes counted since the last save are an
// eighth of the file, within costSaveMin and costSaveStep. The share keeps a
// growing transcript, whose dedup set is written whole, from a write per tick.
func costSaveDue(e *costCacheEntry) bool {
	return e.offset-e.savedOffset >= min(costSaveStep, max(costSaveMin, e.offset/8))
}

const (
	costStoreMaxAge = 30 * 24 * time.Hour
	costTailBytes   = 4096
)

// costStoreDir is a seam; "" switches the store off.
var costStoreDir = func() string {
	dir := claudeSessionsStateDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "cost-cache")
}

type storedCost struct {
	Path string `json:"path"`
	// Prices ties the dollars to the price sheet they were computed with.
	Prices  string  `json:"prices"`
	Offset  int64   `json:"offset"`
	CostUSD float64 `json:"costUSD"`
	Tokens  int     `json:"tokens"`
	// Tail hashes the bytes right before Offset: a transcript that was
	// rewritten and grew past Offset must not continue from the old totals.
	Tail string `json:"tail"`
	Seen string `json:"seen"` // base64 of 8 bytes per costKey
}

// costKey identifies one counted message in the dedup set. A hash, because the
// set of a multi-GB transcript is stored and held whole; 64 bits make a
// collision among a million messages a one-in-tens-of-millions event.
func costKey(messageID, requestID string) uint64 {
	h := fnv.New64a()
	_, _ = io.WriteString(h, messageID)
	_, _ = h.Write([]byte{0})
	_, _ = io.WriteString(h, requestID)
	return h.Sum64()
}

var costPricesTag = sync.OnceValue(func() string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("v1 %+v", pricingTable)))
	return hex.EncodeToString(sum[:8])
})

func costStorePath(dir, transcript string) string {
	sum := sha256.Sum256([]byte(transcript))
	return filepath.Join(dir, hex.EncodeToString(sum[:16])+".json")
}

// costTail hashes up to costTailBytes of r ending at offset; "" on any error.
func costTail(r io.ReaderAt, offset int64) string {
	n := min(offset, costTailBytes)
	buf := make([]byte, n)
	if got, err := r.ReadAt(buf, offset-n); int64(got) != n || (err != nil && err != io.EOF) {
		return ""
	}
	sum := sha256.Sum256(buf)
	return hex.EncodeToString(sum[:16])
}

// loadCostEntry returns the stored scan state for transcript, or nil when there
// is none that still fits the open file f of the given size.
func loadCostEntry(transcript string, f io.ReaderAt, size int64) *costCacheEntry {
	dir := costStoreDir()
	if dir == "" {
		return nil
	}
	data, err := os.ReadFile(costStorePath(dir, transcript))
	if err != nil {
		return nil
	}
	var s storedCost
	if json.Unmarshal(data, &s) != nil || s.Path != transcript || s.Prices != costPricesTag() ||
		s.Offset <= 0 || s.Offset > size || s.Tail == "" || s.Tail != costTail(f, s.Offset) {
		return nil
	}
	raw, err := base64.StdEncoding.DecodeString(s.Seen)
	if err != nil || len(raw)%8 != 0 {
		return nil
	}
	e := newCostCacheEntry()
	e.offset, e.savedOffset, e.costUSD, e.tokens = s.Offset, s.Offset, s.CostUSD, s.Tokens
	for ; len(raw) > 0; raw = raw[8:] {
		e.seen[binary.LittleEndian.Uint64(raw)] = true
	}
	return e
}

// saveCostEntry stores e, whose totals cover the bytes up to e.offset.
func saveCostEntry(transcript string, f io.ReaderAt, e *costCacheEntry) {
	e.savedOffset = e.offset // even on failure: retry a step later, not per line
	dir := costStoreDir()
	tail := costTail(f, e.offset)
	if dir == "" || tail == "" || os.MkdirAll(dir, 0o700) != nil {
		return
	}
	pruneCostStore(dir)
	raw := make([]byte, 0, 8*len(e.seen))
	for k := range e.seen {
		raw = binary.LittleEndian.AppendUint64(raw, k)
	}
	data, err := json.Marshal(storedCost{Path: transcript, Prices: costPricesTag(), Offset: e.offset,
		CostUSD: e.costUSD, Tokens: e.tokens, Tail: tail, Seen: base64.StdEncoding.EncodeToString(raw)})
	if err == nil {
		_ = writeFileAtomic(costStorePath(dir, transcript), data, 0o600)
	}
}

var costPruneOnce sync.Once

// pruneCostStore drops, once per run, the files no transcript has grown for
// costStoreMaxAge.
func pruneCostStore(dir string) {
	costPruneOnce.Do(func() {
		entries, _ := os.ReadDir(dir)
		for _, d := range entries {
			if info, err := d.Info(); err == nil && info.Mode().IsRegular() && time.Since(info.ModTime()) > costStoreMaxAge {
				_ = os.Remove(filepath.Join(dir, d.Name()))
			}
		}
	})
}
