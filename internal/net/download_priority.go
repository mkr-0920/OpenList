package net

import (
	"context"
	"net/http"
	"sync"
)

type downloadPriority int

const (
	priorityPreload downloadPriority = iota
	priorityNormal
	priorityPlayback
)

type downloadPriorityKey struct{}
type preloadPromotionKey struct{}

func WithDownloadPriority(ctx context.Context, priority string) context.Context {
	p := priorityNormal
	switch priority {
	case "playback":
		p = priorityPlayback
	case "preload":
		p = priorityPreload
	}
	return context.WithValue(ctx, downloadPriorityKey{}, p)
}

func getDownloadPriority(ctx context.Context) downloadPriority {
	if p, ok := ctx.Value(downloadPriorityKey{}).(downloadPriority); ok {
		return p
	}
	return priorityNormal
}

// WithPreloadPromotion lets an existing prefetch transfer become playback
// without restarting any request. Closing promoted wakes both admission gates.
func WithPreloadPromotion(ctx context.Context, promoted <-chan struct{}) context.Context {
	return context.WithValue(ctx, preloadPromotionKey{}, promoted)
}

func promotionSignal(ctx context.Context) <-chan struct{} {
	promoted, _ := ctx.Value(preloadPromotionKey{}).(<-chan struct{})
	return promoted
}

func promotedPriority(p downloadPriority, promoted <-chan struct{}) downloadPriority {
	if p == priorityPreload {
		select {
		case <-promoted:
			return priorityPlayback
		default:
		}
	}
	return p
}

func (d *downloader) effectivePriority() downloadPriority {
	return promotedPriority(d.priority, d.promoted)
}

func (p downloadPriority) String() string {
	switch p {
	case priorityPreload:
		return "preload"
	case priorityPlayback:
		return "playback"
	default:
		return "normal"
	}
}

type ConcurrencyLimit struct {
	mu      sync.Mutex
	Limit   uint32 // slots currently available
	inUse   uint32
	waiting [3]int
	changed chan struct{}
}

var ErrExceedMaxConcurrency = HttpStatusCodeError(http.StatusTooManyRequests)

func (l *ConcurrencyLimit) Acquire() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.Limit == 0 {
		return ErrExceedMaxConcurrency
	}
	l.Limit--
	l.inUse++
	return nil
}

func (l *ConcurrencyLimit) Release() {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.Limit++
	l.inUse--
	l.signalLocked()
	l.mu.Unlock()
}

func (l *ConcurrencyLimit) signalLocked() {
	if l.changed != nil {
		close(l.changed)
		l.changed = nil
	}
}

func (l *ConcurrencyLimit) acquire(ctx context.Context, priority downloadPriority) error {
	if l == nil {
		return context.Cause(ctx)
	}
	var promoted <-chan struct{}
	if priority == priorityPreload {
		promoted = promotionSignal(ctx)
	}
	l.mu.Lock()
	l.waiting[priority]++
	defer func() {
		l.waiting[priority]--
		l.signalLocked()
		l.mu.Unlock()
	}()
	for {
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		if p := promotedPriority(priority, promoted); p != priority {
			l.waiting[priority]--
			priority, promoted = p, nil
			l.waiting[priority]++
		}
		higherWaiting := false
		for p := priority + 1; p <= priorityPlayback; p++ {
			higherWaiting = higherWaiting || l.waiting[p] != 0
		}
		// Keep a playback slot free when the global cap permits it. With
		// only one slot, the next release is assigned by waiting priority.
		var reserved uint32
		if priority == priorityPreload && l.Limit+l.inUse > 1 {
			reserved = 1
		}
		if !higherWaiting && l.Limit > reserved {
			l.Limit--
			l.inUse++
			return nil
		}
		if l.changed == nil {
			l.changed = make(chan struct{})
		}
		changed := l.changed
		l.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-changed:
		case <-promoted:
		}
		l.mu.Lock()
	}
}
