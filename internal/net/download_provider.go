package net

import (
	"context"
	"sync"
	"time"
)

// Drivers share a scheduler, but keep their transfers and limits separate.
// A player can reserve its driver's next origin request without stalling
// preloads against unrelated drivers.
type downloadProvider struct {
	mu              sync.Mutex
	users           int // guarded by downloadProviders
	playbacks       int
	playbackWaiting int
	preloads        int
	protectors      int
	cooldown        time.Time
	changed         chan struct{}
}

var downloadProviders = struct {
	sync.Mutex
	all map[string]*downloadProvider
}{all: make(map[string]*downloadProvider)}

func registerDownloadProvider(driver string, p downloadPriority) *downloadProvider {
	if driver == "" || p == priorityNormal {
		return nil
	}
	downloadProviders.Lock()
	defer downloadProviders.Unlock()
	provider := downloadProviders.all[driver]
	if provider == nil {
		provider = &downloadProvider{changed: make(chan struct{})}
		downloadProviders.all[driver] = provider
	}
	provider.users++
	if p == priorityPlayback {
		provider.mu.Lock()
		provider.playbacks++
		provider.signalLocked()
		provider.mu.Unlock()
	}
	return provider
}

func unregisterDownloadProvider(driver string, p downloadPriority, provider *downloadProvider) {
	if provider == nil {
		return
	}
	downloadProviders.Lock()
	defer downloadProviders.Unlock()
	if p == priorityPlayback {
		provider.mu.Lock()
		provider.playbacks--
		provider.signalLocked()
		provider.mu.Unlock()
	}
	provider.users--
	if provider.users == 0 {
		delete(downloadProviders.all, driver)
	}
}

func (p *downloadProvider) signalLocked() {
	close(p.changed)
	p.changed = make(chan struct{})
}

func (p *downloadProvider) blockPreload(delay time.Duration) bool {
	return p.protectors > 0 || p.playbackWaiting > 0 || delay > 0 || p.playbacks > 0 && p.preloads > 0
}

func (p *downloadProvider) waitPreload(ctx context.Context) error {
	return p.waitForPreload(ctx, false)
}

// WaitUnsegmentedPreload covers next-episode spans that open without the
// segmented downloader. They have no P1-B admission gate to extend.
func WaitUnsegmentedPreload(ctx context.Context, driver string) error {
	p := registerDownloadProvider(driver, priorityPreload)
	defer unregisterDownloadProvider(driver, priorityPreload, p)
	return p.waitForPreload(ctx, true)
}

func (p *downloadProvider) waitForPreload(ctx context.Context, bufferOnly bool) error {
	promoted := promotionSignal(ctx)
	for {
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		p.mu.Lock()
		delay := time.Until(p.cooldown)
		blocked, changed := p.blockPreload(delay), p.changed
		if bufferOnly {
			blocked, delay = p.protectors > 0, 0
		}
		p.mu.Unlock()
		if !blocked || promotedPriority(priorityPreload, promoted) == priorityPlayback {
			return nil
		}
		waitDownloadSignal(ctx, changed, promoted, delay)
	}
}

func (p *downloadProvider) protectBuffer(delta int) {
	p.mu.Lock()
	p.protectors += delta
	p.signalLocked()
	p.mu.Unlock()
}

func (p *downloadProvider) startPreload() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.blockPreload(time.Until(p.cooldown)) {
		return false
	}
	p.preloads++
	return true
}

func (p *downloadProvider) finishPreload() {
	p.mu.Lock()
	p.preloads--
	p.signalLocked()
	p.mu.Unlock()
}

func (d *downloader) beginPlaybackWait(part *downloadPart) func() {
	if d.provider == nil || d.effectivePriority() != priorityPlayback {
		return nil
	}
	d.mu.Lock()
	pos := d.readBytes - (part.start - d.params.Range.Start)
	waiting := pos >= part.received && pos < part.size && pos >= 0
	d.mu.Unlock()
	if !waiting {
		return nil
	}
	p := d.provider
	p.mu.Lock()
	p.playbackWaiting++
	p.signalLocked()
	p.mu.Unlock()
	return func() {
		p.mu.Lock()
		p.playbackWaiting--
		p.signalLocked()
		p.mu.Unlock()
	}
}
