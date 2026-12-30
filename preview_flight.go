package main

import (
	"context"
	"errors"
	"sync"
)

type previewKey struct {
	pid    int
	limits PreviewLimits
}

type previewFlight struct {
	done   chan struct{}
	result PreviewResult
	err    error
}

// previewFlights lets identical preview requests that overlap share one load.
// A client polls every couple of seconds and gives up after a few; on a host
// too slow to keep up, one load per poll piled up until ~150 of them were
// reading the same transcript. Nothing is kept once a load has finished.
type previewFlights struct {
	mu      sync.Mutex
	flights map[previewKey]*previewFlight
}

// do returns load's answer, joining a load of the same key that is under way.
// It returns ctx's error as soon as ctx ends; the load itself runs on for
// whoever else is waiting.
func (p *previewFlights) do(ctx context.Context, key previewKey, load func() (PreviewResult, error)) (PreviewResult, error) {
	p.mu.Lock()
	f := p.flights[key]
	if f == nil {
		f = &previewFlight{done: make(chan struct{})}
		if p.flights == nil {
			p.flights = map[previewKey]*previewFlight{}
		}
		p.flights[key] = f
		go func() {
			defer func() {
				// net/http recovers a handler's panic; out here one would take
				// the whole server down.
				if r := recover(); r != nil {
					f.err = errors.New("preview failed")
				}
				p.mu.Lock()
				delete(p.flights, key)
				p.mu.Unlock()
				close(f.done)
			}()
			f.result, f.err = load()
		}()
	}
	p.mu.Unlock()
	select {
	case <-f.done:
		return f.result, f.err
	case <-ctx.Done():
		return PreviewResult{}, ctx.Err()
	}
}
