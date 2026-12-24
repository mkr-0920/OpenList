package net

import (
	"container/list"
	"context"
	"io"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"
)

type DownloadCacheStats struct {
	Enabled       bool  `json:"enabled"`
	CapacityBytes int64 `json:"capacity_bytes"`
	UsedBytes     int64 `json:"used_bytes"`
	InflightBytes int64 `json:"inflight_bytes"`
	TTLSeconds    int64 `json:"ttl_seconds"`
	Entries       int   `json:"entries"`
	Hits          int64 `json:"hits"`
	Misses        int64 `json:"misses"`
	Merged        int64 `json:"merged"`
	HitBytes      int64 `json:"hit_bytes"`
	Evictions     int64 `json:"evictions"`
}

var downloadCache atomic.Pointer[rangeCache]

// InitDownloadCache configures the process-wide download cache at startup.
func InitDownloadCache(capacity int64, ttl time.Duration) {
	downloadCache.Store(newRangeCache(capacity, ttl))
}

func DownloadCacheSnapshot() DownloadCacheStats {
	if c := downloadCache.Load(); c != nil {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.reapLocked(time.Now())
		return c.stats
	}
	return DownloadCacheStats{}
}

func ClearDownloadCache() {
	if c := downloadCache.Load(); c != nil {
		c.mu.Lock()
		defer c.mu.Unlock()
		for e := c.lru.Back(); e != nil; {
			entry := e.Value.(*cacheSpan)
			e = e.Prev()
			if entry.refs == 0 {
				c.evictLocked(entry)
			}
		}
	}
}

// Keep per-span metadata bounded even for many one-byte client ranges.
const maxCachedSpans = 8192

type rangeCache struct {
	mu    sync.Mutex
	stats DownloadCacheStats
	ttl   time.Duration
	files map[DownloadCacheRepresentation][]*cacheSpan
	lru   list.List
	spans int
}

func newRangeCache(capacity int64, ttl time.Duration) *rangeCache {
	c := &rangeCache{ttl: ttl, files: make(map[DownloadCacheRepresentation][]*cacheSpan)}
	c.stats.Enabled = capacity > 0 && ttl > 0
	c.stats.CapacityBytes = max(0, capacity)
	c.stats.TTLSeconds = int64(max(0, ttl) / time.Second)
	return c
}

type cacheSpan struct {
	key        DownloadCacheRepresentation
	start, end int64
	data       []byte
	available  int64
	refs       int
	indexed    bool
	done       bool
	err        error
	ready      chan struct{} // headers received, or an error before headers
	changed    chan struct{} // bytes available, or terminal status
	cancel     context.CancelFunc

	expires time.Time
	lru     *list.Element
	timer   *time.Timer
}

func (c *rangeCache) removeIndexLocked(s *cacheSpan) {
	if !s.indexed {
		return
	}
	spans := c.files[s.key]
	at := sort.Search(len(spans), func(i int) bool { return spans[i].start >= s.start })
	copy(spans[at:], spans[at+1:])
	spans[len(spans)-1] = nil
	if len(spans) == 1 {
		delete(c.files, s.key)
	} else {
		c.files[s.key] = spans[:len(spans)-1]
	}
	s.indexed = false
}

func (c *rangeCache) discardLocked(s *cacheSpan) {
	c.spans--
	if s.lru == nil {
		c.stats.InflightBytes -= s.end - s.start
	} else {
		s.timer.Stop()
		c.lru.Remove(s.lru)
		c.stats.Entries--
		c.stats.UsedBytes -= s.end - s.start
		s.lru = nil
	}
	s.data = nil
}

func (c *rangeCache) evictLocked(s *cacheSpan) {
	c.removeIndexLocked(s)
	c.discardLocked(s)
	c.stats.Evictions++
}

func (c *rangeCache) reapLocked(now time.Time) {
	for e := c.lru.Back(); e != nil; {
		s := e.Value.(*cacheSpan)
		e = e.Prev()
		if !now.Before(s.expires) {
			c.expireLocked(s)
		}
	}
}

func (c *rangeCache) expireLocked(s *cacheSpan) {
	if s.lru == nil {
		return
	}
	if s.refs == 0 {
		c.evictLocked(s)
	} else {
		// Existing readers own their bytes until they close. New reads
		// must fetch a fresh span; the pinned bytes still count.
		c.removeIndexLocked(s)
	}
}

func (c *rangeCache) reserveLocked(size int64) bool {
	if size > c.stats.CapacityBytes-c.stats.InflightBytes {
		return false
	}
	for e := c.lru.Back(); c.stats.UsedBytes+c.stats.InflightBytes > c.stats.CapacityBytes-size || c.spans >= maxCachedSpans; {
		if e == nil {
			return false
		}
		span := e.Value.(*cacheSpan)
		e = e.Prev()
		if span.refs == 0 {
			c.evictLocked(span)
		}
	}
	c.stats.InflightBytes += size
	c.spans++
	return true
}

// open returns a reader for the next contiguous cached, merged, or missing
// span. It never extends the upstream range beyond the caller's requested bytes.
func (c *rangeCache) open(d *downloader, p *downloadPart) (*downloadBody, error) {
	ctx, key, want := d.ctx, d.representation, p.left
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	start, end := want.Start, want.Start+want.Length
	c.mu.Lock()
	var r *spanReader
	// Re-scan only if we encounter a span that expired before its timer ran.
	for {
		spans := c.files[key]
		at := sort.Search(len(spans), func(i int) bool { return spans[i].end > start })
		if at < len(spans) {
			s := spans[at]
			if s.lru != nil && !time.Now().Before(s.expires) {
				c.expireLocked(s)
				continue
			}
			if s.start <= start {
				end = min(end, s.end)
				s.refs++
				if s.lru != nil {
					c.lru.MoveToFront(s.lru)
					c.stats.Hits++
				} else {
					c.stats.Merged++
				}
				r = &spanReader{ctx: ctx, c: c, s: s, pos: start - s.start, end: end - s.start, reuse: true}
			} else {
				end = min(end, s.start)
			}
		}
		if r == nil {
			c.stats.Misses++
			if c.reserveLocked(end - start) {
				if err := d.retainShared(); err != nil {
					c.stats.InflightBytes -= end - start
					c.spans--
					c.mu.Unlock()
					return nil, err
				}
				work, cancel := context.WithCancel(context.WithoutCancel(ctx))
				s := &cacheSpan{
					key: key, start: start, end: end, data: make([]byte, end-start),
					refs: 1, indexed: true, ready: make(chan struct{}), changed: make(chan struct{}), cancel: cancel,
				}
				spans = c.files[key] // reservation may evict an earlier span of this file
				at = sort.Search(len(spans), func(i int) bool { return spans[i].start >= start })
				spans = append(spans, nil)
				copy(spans[at+1:], spans[at:])
				spans[at] = s
				c.files[key] = spans
				r = &spanReader{ctx: ctx, c: c, s: s, end: end - start}
				go c.fill(work, s, d, p)
			}
		}
		break
	}
	c.mu.Unlock()
	if r == nil {
		return d.openOrigin(ctx, p, http_range.Range{Start: start, Length: end - start}, false)
	}
	r.stop = context.AfterFunc(ctx, func() { r.release() })
	select {
	case <-ctx.Done():
		_ = r.Close()
		return nil, context.Cause(ctx)
	case <-r.s.ready:
		if err := context.Cause(ctx); err != nil {
			_ = r.Close()
			return nil, err
		}
		c.mu.Lock()
		err := r.s.err
		noBytes := r.s.available == 0
		c.mu.Unlock()
		if err != nil && noBytes {
			_ = r.Close()
			return nil, err
		}
		return &downloadBody{body: r, length: end - start}, nil
	}
}

func (c *rangeCache) fill(ctx context.Context, s *cacheSpan, d *downloader, p *downloadPart) {
	defer d.releaseShared()
	length := s.end - s.start
	b, err := d.openOrigin(ctx, p, http_range.Range{Start: s.start, Length: length}, true)
	c.mu.Lock()
	if err != nil {
		s.err = err
	}
	close(s.ready)
	c.mu.Unlock()

	var pos int64
	if err == nil {
		stop := context.AfterFunc(ctx, func() { b.close(false) })
		for pos < length {
			// Publish progressively (without waiting for the entire shard).
			n, readErr := b.Read(s.data[pos:min(length, pos+64<<10)])
			pos += int64(n)
			// Publish the last bytes together with the terminal cache state.
			if n > 0 && pos < length {
				c.mu.Lock()
				s.available = pos
				close(s.changed)
				s.changed = make(chan struct{})
				c.mu.Unlock()
			}
			if readErr != nil {
				if pos < length {
					err = readErr
				}
				break
			}
			if err = context.Cause(ctx); err != nil {
				break
			}
		}
		stop()
		b.close(pos == length)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	defer s.cancel()
	s.done = true
	s.available = pos
	if err == nil {
		err = context.Cause(ctx)
	}
	s.err = err
	if err == nil && pos == length && s.indexed {
		c.stats.InflightBytes -= length
		c.stats.UsedBytes += length
		c.stats.Entries++
		s.expires = time.Now().Add(c.ttl)
		s.lru = c.lru.PushFront(s)
		s.timer = time.AfterFunc(c.ttl, func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			c.expireLocked(s)
		})
	} else {
		c.removeIndexLocked(s)
		if s.refs == 0 {
			c.discardLocked(s)
		}
	}
	close(s.changed)
}

type spanReader struct {
	ctx      context.Context
	c        *rangeCache
	s        *cacheSpan
	pos, end int64
	reuse    bool
	stop     func() bool
	closed   bool // guarded by c.mu
}

func (r *spanReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	c, s := r.c, r.s
	for {
		c.mu.Lock()
		if err := context.Cause(r.ctx); err != nil {
			c.mu.Unlock()
			return 0, err
		}
		if r.closed || r.pos == r.end {
			c.mu.Unlock()
			return 0, io.EOF
		}
		if r.pos < s.available {
			n := copy(p, s.data[r.pos:min(r.end, s.available)])
			r.pos += int64(n)
			if r.reuse {
				c.stats.HitBytes += int64(n)
			}
			c.mu.Unlock()
			return n, nil
		}
		if s.done {
			err := s.err
			c.mu.Unlock()
			if err == nil {
				err = io.EOF
			}
			return 0, err
		}
		changed := s.changed
		c.mu.Unlock()
		waitDownload(r.ctx, changed, 0)
	}
}

func (r *spanReader) Close() error {
	r.stop()
	r.release()
	return nil
}

func (r *spanReader) release() {
	c, s := r.c, r.s
	c.mu.Lock()
	defer c.mu.Unlock()
	if r.closed {
		return
	}
	r.closed = true
	s.refs--
	if s.refs != 0 {
		return
	}
	switch {
	case !s.done && s.available < s.end-s.start:
		c.removeIndexLocked(s)
		s.cancel()
	case s.done && !s.indexed && s.lru != nil:
		c.evictLocked(s)
	case s.done && !s.indexed:
		c.discardLocked(s)
	}
}
