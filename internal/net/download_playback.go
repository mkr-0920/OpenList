package net

import (
	"context"
	"hash/maphash"
	"net/http"
	"sync"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
)

const (
	seekDistance   = 4 * utils.MB
	seekWindow     = 8 * time.Second
	seekRecovery   = 2 * time.Second
	maxSeekHistory = 1024
)

type playbackScopeKey struct{}

var playbackScopeSeed = maphash.MakeSeed()

// WithPlaybackRequest marks authorized media playback and gives consecutive
// ranges from the same client a short-lived scheduling hint. There is no
// player identifier in HTTP Range, so this hint never acts on another stream.
func WithPlaybackRequest(r *http.Request, link *model.Link, file model.Obj) context.Context {
	ctx := WithDownloadPriority(r.Context(), "playback")
	peer := utils.ClientIP(r)
	if peer == "" {
		return ctx
	}
	var userID uint
	if user, _ := ctx.Value(conf.UserKey).(*model.User); user != nil {
		userID = user.ID
	}
	// Retain only a process-local fingerprint, never URL queries, credentials
	// or headers. The fingerprint controls lookahead, not authorization.
	scope := maphash.Comparable(playbackScopeSeed, struct {
		peer, agent, path, fileID string
		userID                    uint
		storage                   *model.Storage
		modified, size            int64
	}{peer, r.UserAgent(), r.URL.Path, file.GetID(), userID, link.Source, file.ModTime().Unix(), file.GetSize()})
	return context.WithValue(ctx, playbackScopeKey{}, scope)
}

type seekInterruption struct {
	at, started   time.Time
	start, cursor int64
	jumps         int
}

type seekHistory struct {
	sync.Mutex
	last      map[uint64]seekInterruption
	lastSweep time.Time
}

var playbackSeeks = seekHistory{last: make(map[uint64]seekInterruption)}

func (h *seekHistory) next(scope uint64, now time.Time, start int64) int {
	h.Lock()
	defer h.Unlock()
	prev, ok := h.last[scope]
	if !ok {
		return 0
	}
	// One interruption can count for only one subsequent request.
	delete(h.last, scope)
	if now.Sub(prev.at) > seekWindow || start == prev.start ||
		max(start, prev.cursor)-min(start, prev.cursor) < seekDistance {
		return 0
	}
	return min(2, prev.jumps+1)
}

func (h *seekHistory) record(scope uint64, event seekInterruption) {
	h.Lock()
	defer h.Unlock()
	if event.at.Sub(h.lastSweep) >= seekWindow {
		for key, prior := range h.last {
			if event.at.Sub(prior.at) > seekWindow {
				delete(h.last, key)
			}
		}
		h.lastSweep = event.at
	}
	if previous, ok := h.last[scope]; ok {
		if previous.started.After(event.started) {
			return
		}
	} else if len(h.last) == maxSeekHistory {
		var oldest uint64
		var oldestAt time.Time
		for key, prior := range h.last {
			if oldestAt.IsZero() || prior.at.Before(oldestAt) {
				oldest, oldestAt = key, prior.at
			}
		}
		delete(h.last, oldest)
	}
	h.last[scope] = event
}

// playbackSizing is updated under downloader.mu. It grows only when the
// downstream reader advances through complete parts, not merely on prefetch.
type playbackSizing struct {
	minimum, size int64
	scheduled     int
	scope         uint64
	haveScope     bool
	jumps         int
	seeking       bool
}

func newPlaybackSizing(ctx context.Context, started time.Time, r http_range.Range, size int64) playbackSizing {
	p := playbackSizing{minimum: size, size: size, scheduled: int(size)}
	p.scope, p.haveScope = ctx.Value(playbackScopeKey{}).(uint64)
	if p.haveScope {
		p.jumps = playbackSeeks.next(p.scope, started, r.Start)
		p.seeking = p.jumps >= 2
	}
	return p
}

func (p playbackSizing) abandon(now, started time.Time, r http_range.Range, consumed int64) {
	if !p.haveScope || consumed == r.Length {
		return
	}
	if now.Sub(started) > seekWindow {
		p.jumps = 0
	}
	playbackSeeks.record(p.scope, seekInterruption{
		at: now, started: started, start: r.Start, cursor: r.Start + consumed, jumps: p.jumps,
	})
}

func (d *downloader) updatePlaybackSizingLocked(now time.Time) {
	p := &d.playback
	if p.size == 0 {
		return
	}
	if now.Sub(d.started) >= seekRecovery && d.readBytes >= 4*p.minimum {
		p.seeking, p.jumps = false, 0
	}
	if p.seeking || d.guided.serial || now.Before(d.cooldown) {
		return
	}
	// Aim at roughly one second of origin data per lane. A twofold growth
	// threshold leaves headroom, and adjusting once per consumed part keeps
	// response sizes progressive. No upstream sample (e.g. a cache hit)
	// should not count as a slow origin.
	rate := d.speed.perSecond(now) / int64(d.control.target)
	maximum := int64(d.cfg.PartSize)
	switch {
	case p.size <= rate/2:
		p.size += min(p.size, maximum-p.size)
	case rate > 0 && rate < p.size:
		p.size = max(p.minimum, p.size/2)
	}
}
