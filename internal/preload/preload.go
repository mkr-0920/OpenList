// Package preload implements next-episode head (and optional tail) prefetching
// for WebDAV playback.
//
// While a media file is streamed through the WebDAV native_proxy path, Wrap
// counts the bytes actually delivered to the client. Once playback passes the
// configured trigger percentage, the first N bytes (and optionally the last M
// bytes, for videos whose moov/index atom lives at the end of the file) of the
// next file in the same directory are prefetched into an in-memory cache. When
// that next file is later opened, Wrap serves the cached head/tail straight
// from RAM and streams the middle from the cloud, so playback starts instantly.
//
// Only one episode is ever kept: caching episode N+1 drops episode N, whose
// head has long been consumed by then. The store therefore holds a single entry
// per playback stream in steady state.
//
// This package must NOT import server/* (server/common imports internal/stream),
// to avoid an import cycle.
package preload

import (
	"context"
	"errors"
	"net/http"
	stdpath "path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/fs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/net"
	"github.com/OpenListTeam/OpenList/v4/internal/stream"
	log "github.com/sirupsen/logrus"
)

const (
	// entryTTL only backstops the "prefetched but never watched" case. On the
	// normal path an entry is dropped as soon as the following episode is
	// cached, so this merely has to exceed one episode of runtime -- that is how
	// long a prefetched head waits before it gets used. The cached bytes never
	// go stale on their own: the middle is always streamed through a link
	// obtained fresh on each request.
	entryTTL = 3 * time.Hour
	// scheduleCool stops chunk-requesting players from spawning one prefetch
	// goroutine per range request.
	scheduleCool = 10 * time.Second
	// retryBackoff delays the next attempt after a failed prefetch.
	retryBackoff         = 15 * time.Second
	maxTotalBytesDefault = 512 << 20
	fetchTimeout         = 2 * time.Minute
)

// maxTotalBytes caps the store. Since only the next episode is ever kept, this
// bounds the number of concurrent playback streams, not lookahead depth.
// Declared as a var so tests can shrink it; never reassigned in production.
var maxTotalBytes int64 = maxTotalBytesDefault

var errEmptyHead = errors.New("preload: empty head")

type preloadKey struct {
	path    string
	variant net.DownloadCacheRepresentation
}

type preloadPermissionKey struct{}
type preloadCurrentKey struct{}

type entry struct {
	head      []byte
	tail      []byte // may be empty
	tailStart int64  // offset where the tail begins (== total when there is no tail)
	total     int64
	created   time.Time
}

func (e *entry) size() int { return len(e.head) + len(e.tail) }

var (
	mu         sync.Mutex
	store      = map[preloadKey]*entry{}
	scheduled  = map[preloadKey]time.Time{}
	totalBytes int64

	fetching = map[preloadKey]*prefetch{}
)

var videoExts = map[string]bool{
	".mp4": true, ".mkv": true, ".avi": true, ".mov": true, ".flv": true,
	".ts": true, ".m4v": true, ".webm": true, ".wmv": true, ".rmvb": true,
	".rm": true, ".m2ts": true, ".mpg": true, ".mpeg": true, ".3gp": true,
	".vob": true, ".mts": true,
}

func isVideo(name string) bool {
	return videoExts[strings.ToLower(stdpath.Ext(name))]
}

// ---- cache store ----

func lookup(key preloadKey, total int64) *entry {
	mu.Lock()
	defer mu.Unlock()
	return lookupLocked(key, total)
}

func lookupLocked(key preloadKey, total int64) *entry {
	e := store[key]
	if e == nil {
		return nil
	}
	if age := time.Since(e.created); age > entryTTL {
		log.Debugf("preload: MISS %s - entry expired (age=%s ttl=%s)", key.path, age.Truncate(time.Second), entryTTL)
		removeLocked(key, e)
		return nil
	}
	if e.total != total {
		log.Debugf("preload: MISS %s - size changed (cached=%d now=%d)", key.path, e.total, total)
		removeLocked(key, e)
		return nil
	}
	return e
}

func removeLocked(key preloadKey, e *entry) {
	delete(store, key)
	totalBytes -= int64(e.size())
}

// drop releases a cached entry. Readers already serving from it hold their own
// reference to the byte slices, so dropping never disturbs an in-flight request.
func drop(key preloadKey) {
	mu.Lock()
	defer mu.Unlock()
	if e, ok := store[key]; ok {
		removeLocked(key, e)
		log.Debugf("preload: dropped %s (freed %dMB, store now %d entries / %dMB)",
			key.path, e.size()>>20, len(store), totalBytes>>20)
	}
}

func put(key preloadKey, e *entry) {
	mu.Lock()
	defer mu.Unlock()
	putLocked(key, e)
}

func putLocked(key preloadKey, e *entry) {
	if old, ok := store[key]; ok {
		removeLocked(key, old)
	}
	if !makeRoomLocked(int64(e.size())) {
		return
	}
	e.created = time.Now()
	store[key] = e
	totalBytes += int64(e.size())
}

// Completed entries may be evicted; active reservations cannot be evicted.
func makeRoomLocked(size int64) bool {
	if size > maxTotalBytes {
		return false
	}
	// Reclaim expired entries first: otherwise they stay counted in totalBytes
	// until someone happens to look them up, and evict live ones meanwhile.
	for k, v := range store {
		if time.Since(v.created) > entryTTL {
			log.Debugf("preload: reclaimed expired %s", k.path)
			removeLocked(k, v)
		}
	}
	// evict oldest entries until the new one fits under the global cap
	for totalBytes+size > maxTotalBytes && len(store) > 0 {
		var oldestK preloadKey
		var oldestE *entry
		for k, v := range store {
			if oldestE == nil || v.created.Before(oldestE.created) {
				oldestK, oldestE = k, v
			}
		}
		log.Debugf("preload: evicted %s (%dMB) to make room", oldestK.path, oldestE.size()>>20)
		removeLocked(oldestK, oldestE)
	}
	return totalBytes+size <= maxTotalBytes
}

// markScheduled reports whether a prefetch triggered by key may start now, and
// records it. It also garbage-collects keys past the cooldown window.
func markScheduled(key preloadKey) bool {
	mu.Lock()
	defer mu.Unlock()
	now := time.Now()
	if t, ok := scheduled[key]; ok && now.Sub(t) < scheduleCool {
		return false
	}
	for k, t := range scheduled {
		if now.Sub(t) >= scheduleCool {
			delete(scheduled, k)
		}
	}
	scheduled[key] = now
	return true
}

// ---- serve + trigger ----

// Wrap returns a Link that serves the cached head/tail of reqPath from memory
// when present, streams the rest from orig, and watches playback progress to
// kick off the next episode prefetch. Files the feature does not apply to are
// returned unchanged.
func Wrap(r *http.Request, orig *model.Link, reqPath string, fi model.Obj, canPreload func(context.Context, string) bool) *model.Link {
	if r == nil || r.Method != http.MethodGet || orig == nil || orig.PreloadSize <= 0 {
		return orig
	}
	if fi == nil || fi.IsDir() || !isVideo(fi.GetName()) {
		return orig
	}
	key, ok := preloadVariant(r.Context(), reqPath, fi, orig, r.Header)
	if !ok {
		return orig
	}
	total := fi.GetSize()
	if total <= 0 {
		return orig
	}
	cloud, err := stream.GetRangeReaderFromLink(total, orig)
	if err != nil {
		log.Debugf("preload: rangereader for %s failed, serving unwrapped: %v", reqPath, err)
		return orig
	}
	rd := &reader{
		tailStart:   total,
		total:       total,
		cloud:       cloud,
		reqPath:     reqPath,
		cacheKey:    key,
		prefetchCtx: context.WithValue(context.WithoutCancel(r.Context()), preloadPermissionKey{}, canPreload),
		curName:     fi.GetName(),
		headSize:    orig.PreloadSize,
		headSeconds: orig.PreloadDuration,
		tailSize:    orig.PreloadTailSize,
		trigger:     orig.PreloadTrigger,
		reqHeader:   r.Header,
	}
	rd.armed.Store(true)
	if e := lookup(key, total); e != nil {
		rd.head, rd.tail, rd.tailStart = e.head, e.tail, e.tailStart
		log.Debugf("preload: HIT %s head=%dMB tail=%dMB", reqPath, len(e.head)>>20, len(e.tail)>>20)
	}
	return &model.Link{
		Header:        orig.Header,
		ContentLength: total,
		RangeReader:   rd,
	}
}

type reader struct {
	head      []byte
	tail      []byte
	tailStart int64
	total     int64
	cloud     model.RangeReaderIF

	// next-episode trigger state
	reqPath     string
	cacheKey    preloadKey
	prefetchCtx context.Context
	curName     string
	headSize    int // bytes; used directly, and as the fallback for headSeconds
	headSeconds int // playback seconds; 0 means size mode
	tailSize    int
	trigger     int
	reqHeader   http.Header
	armed       atomic.Bool
	started     atomic.Bool  // a playback-sized range from offset zero
	retryAfter  atomic.Int64 // unix nanos; 0 until a prefetch fails
}

// maybeFire launches the next-episode prefetch once playback reaches off. It is
// called with the range start before any read, and with start+delivered after
// every read, so it fires both for players that seek forward in chunks and for
// players that pull the whole file in one open-ended request -- the latter reach
// the threshold purely by having had enough bytes delivered. A fully buffered
// episode therefore always crosses it.
func (p *reader) maybeFire(off int64) {
	if !p.armed.Load() {
		return
	}
	if p.trigger > 0 && off*100 < int64(p.trigger)*p.total {
		return
	}
	if ra := p.retryAfter.Load(); ra != 0 && time.Now().UnixNano() < ra {
		return
	}
	if !p.armed.CompareAndSwap(true, false) {
		return
	}
	if !markScheduled(p.cacheKey) {
		return // another reader on this file just fired
	}
	log.Debugf("preload: trigger fired for %s (progress=%d/%d trigger=%d%%), launching prefetch",
		p.reqPath, off, p.total, p.trigger)
	go func() {
		ctx, cancel := context.WithTimeout(p.prefetchCtx, fetchTimeout)
		defer cancel()
		ctx = net.WithDownloadPriority(net.WithDownloadCacheKey(ctx, net.DownloadCacheKey{}), "preload")
		// These headers describe the current episode, not the one being fetched.
		header := net.ProcessHeader(p.reqHeader, nil)
		for _, name := range []string{"Range", "If-Range", "If-Match", "If-None-Match", "If-Modified-Since", "If-Unmodified-Since"} {
			header.Del(name)
		}
		ctx = context.WithValue(ctx, conf.RequestHeaderKey, header)
		ctx = context.WithValue(ctx, preloadCurrentKey{}, p.cacheKey)
		if err := runPreload(ctx, p.reqPath, p.curName, p.headSize, p.headSeconds, p.tailSize); err != nil && !errors.Is(err, context.Canceled) {
			// re-arm so continued playback of this file retries after a pause
			p.retryAfter.Store(time.Now().Add(retryBackoff).UnixNano())
			p.armed.Store(true)
		}
	}()
}

// ---- prefetch ----

// runPreload is the prefetch entry point, swapped out in tests.
var runPreload = doPreload

func doPreload(ctx context.Context, reqPath, curName string, headSize, headSeconds, tailSize int) error {
	canPreload, _ := ctx.Value(preloadPermissionKey{}).(func(context.Context, string) bool)
	parent := stdpath.Dir(reqPath)
	if canPreload == nil || !canPreload(ctx, parent) {
		return nil
	}
	objs, err := fs.List(ctx, parent, &fs.ListArgs{})
	if err != nil {
		log.Debugf("preload: list %s failed: %v", parent, err)
		return err
	}
	idx := -1
	for i, o := range objs {
		if o.GetName() == curName {
			idx = i
			break
		}
	}
	if idx < 0 {
		log.Debugf("preload: current file %q not found among %d entries in %s", curName, len(objs), parent)
		return nil
	}
	var next model.Obj
	for i := idx + 1; i < len(objs); i++ {
		if !objs[i].IsDir() && isVideo(objs[i].GetName()) {
			next = objs[i]
			break
		}
	}
	if next == nil {
		after := "(none)"
		if idx+1 < len(objs) {
			after = objs[idx+1].GetName()
		}
		log.Debugf("preload: no next video after %q (idx=%d/%d, immediate-next=%q)", curName, idx, len(objs), after)
		return nil
	}
	nextPath := stdpath.Join(parent, next.GetName())
	if !canPreload(ctx, nextPath) {
		return nil
	}
	// Dedupe on the file being fetched, not the one being played: two different
	// current episodes can resolve to the same next file.
	header, _ := ctx.Value(conf.RequestHeaderKey).(http.Header)
	nextLink, nextObj, err := fs.Link(ctx, nextPath, model.LinkArgs{Header: header})
	if err != nil {
		return err
	}
	defer nextLink.Close()
	nextKey, ok := preloadVariant(ctx, nextPath, nextObj, nextLink, header)
	if !ok {
		return nil
	}
	currentKey, _ := ctx.Value(preloadCurrentKey{}).(preloadKey)
	return fetch(ctx, nextKey, currentKey, nextLink, nextObj.GetSize(), resolveHeadBytes(nextObj, headSize, headSeconds), tailSize)
}

func preloadVariant(ctx context.Context, path string, file model.Obj, link *model.Link, header http.Header) (preloadKey, bool) {
	scope := net.NewDownloadCacheKey(ctx, path, file, link)
	variant, ok := net.DownloadCacheVariant(scope, link, header)
	return preloadKey{path: path, variant: variant}, ok
}

// resolveHeadBytes decides how many bytes of the next episode to prefetch.
//
// With headSeconds set (mode=duration) it converts playback time into bytes at
// the file's average bitrate, size*seconds/duration. Average bitrate slightly
// overshoots on VBR sources, whose openings usually sit below the mean -- an
// error in the safe direction. It falls back to the configured byte size
// whenever the driver exposes no usable duration, so mode=duration degrades to
// mode=size rather than failing.
func resolveHeadBytes(obj model.Obj, headSize, headSeconds int) int64 {
	fallback := int64(headSize)
	if headSeconds <= 0 {
		return fallback
	}
	total := obj.GetSize()
	if total <= 0 {
		return fallback
	}
	seconds, ok := model.GetDuration(obj)
	if !ok || seconds <= 0 {
		log.Debugf("preload: %q has no duration metadata, falling back to %dMB", obj.GetName(), headSize>>20)
		return fallback
	}
	n := total / int64(seconds) * int64(headSeconds)
	if n <= 0 {
		return fallback
	}
	// Keep room for the outgoing episode, which is still cached while this one
	// is being fetched, so the pair fits under the cap without thrashing.
	if cap := maxTotalBytes / 2; n > cap {
		log.Debugf("preload: %q wants %dMB for %ds, capped to %dMB", obj.GetName(), n>>20, headSeconds, cap>>20)
		n = cap
	}
	if n > total {
		n = total
	}
	log.Debugf("preload: %q duration=%ds size=%dMB -> prefetching %dMB for %ds of playback",
		obj.GetName(), seconds, total>>20, n>>20, headSeconds)
	return n
}
