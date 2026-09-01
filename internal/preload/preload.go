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
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	stdpath "path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/fs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/stream"
	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"
	"github.com/OpenListTeam/OpenList/v4/pkg/singleflight"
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
	store      = map[string]*entry{}
	scheduled  = map[string]time.Time{}
	totalBytes int64

	fetchG singleflight.Group[struct{}]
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

func lookup(key string, total int64) *entry {
	mu.Lock()
	defer mu.Unlock()
	e := store[key]
	if e == nil {
		return nil
	}
	if age := time.Since(e.created); age > entryTTL {
		log.Debugf("preload: MISS %s - entry expired (age=%s ttl=%s)", key, age.Truncate(time.Second), entryTTL)
		removeLocked(key, e)
		return nil
	}
	if e.total != total {
		log.Debugf("preload: MISS %s - size changed (cached=%d now=%d)", key, e.total, total)
		removeLocked(key, e)
		return nil
	}
	return e
}

func removeLocked(key string, e *entry) {
	delete(store, key)
	totalBytes -= int64(e.size())
}

// drop releases a cached entry. Readers already serving from it hold their own
// reference to the byte slices, so dropping never disturbs an in-flight request.
func drop(key string) {
	mu.Lock()
	defer mu.Unlock()
	if e, ok := store[key]; ok {
		removeLocked(key, e)
		log.Debugf("preload: dropped %s (freed %dMB, store now %d entries / %dMB)",
			key, e.size()>>20, len(store), totalBytes>>20)
	}
}

func put(key string, e *entry) {
	e.created = time.Now()
	mu.Lock()
	defer mu.Unlock()
	// Reclaim expired entries first: otherwise they stay counted in totalBytes
	// until someone happens to look them up, and evict live ones meanwhile.
	for k, v := range store {
		if time.Since(v.created) > entryTTL {
			log.Debugf("preload: reclaimed expired %s", k)
			removeLocked(k, v)
		}
	}
	if old, ok := store[key]; ok {
		removeLocked(key, old)
	}
	// evict oldest entries until the new one fits under the global cap
	for totalBytes+int64(e.size()) > maxTotalBytes && len(store) > 0 {
		var oldestK string
		var oldestE *entry
		for k, v := range store {
			if oldestE == nil || v.created.Before(oldestE.created) {
				oldestK, oldestE = k, v
			}
		}
		log.Debugf("preload: evicted %s (%dMB) to make room", oldestK, oldestE.size()>>20)
		removeLocked(oldestK, oldestE)
	}
	store[key] = e
	totalBytes += int64(e.size())
}

// markScheduled reports whether a prefetch triggered by key may start now, and
// records it. It also garbage-collects keys past the cooldown window.
func markScheduled(key string) bool {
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
func Wrap(r *http.Request, orig *model.Link, reqPath string, fi model.Obj) *model.Link {
	if r == nil || r.Method != http.MethodGet || orig == nil || orig.PreloadSize <= 0 {
		return orig
	}
	if fi == nil || fi.IsDir() || !isVideo(fi.GetName()) {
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
		curName:     fi.GetName(),
		headSize:    orig.PreloadSize,
		headSeconds: orig.PreloadDuration,
		tailSize:    orig.PreloadTailSize,
		trigger:     orig.PreloadTrigger,
		reqHeader:   r.Header,
	}
	rd.armed.Store(true)
	if e := lookup(reqPath, total); e != nil {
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
	curName     string
	headSize    int // bytes; used directly, and as the fallback for headSeconds
	headSeconds int // playback seconds; 0 means size mode
	tailSize    int
	trigger     int
	reqHeader   http.Header
	armed       atomic.Bool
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
	if !markScheduled(p.reqPath) {
		return // another reader on this file just fired
	}
	log.Debugf("preload: trigger fired for %s (progress=%d/%d trigger=%d%%), launching prefetch",
		p.reqPath, off, p.total, p.trigger)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), fetchTimeout)
		defer cancel()
		if err := runPreload(ctx, p.reqPath, p.curName, p.headSize, p.headSeconds, p.tailSize); err != nil {
			// re-arm so continued playback of this file retries after a pause
			p.retryAfter.Store(time.Now().Add(retryBackoff).UnixNano())
			p.armed.Store(true)
		}
	}()
}

// RangeRead serves the requested range by splitting it across three regions:
// cached head [0,headLen), cloud middle [headLen,tailStart), cached tail
// [tailStart,total). With nothing cached headLen is 0 and tailStart is total,
// so the whole range comes from the cloud.
func (p *reader) RangeRead(ctx context.Context, rng http_range.Range) (io.ReadCloser, error) {
	p.maybeFire(rng.Start)

	start := rng.Start
	end := start + rng.Length
	if rng.Length < 0 || end > p.total {
		end = p.total
	}
	headLen := int64(len(p.head))

	// common.Proxy only injects the client headers for URL-backed links; we take
	// over the RangeReader slot, so put them back for the cloud segments.
	if p.reqHeader != nil {
		ctx = context.WithValue(ctx, conf.RequestHeaderKey, p.reqHeader)
	}

	var readers []io.Reader
	var closers []io.Closer
	fail := func(err error) (io.ReadCloser, error) {
		for _, c := range closers {
			_ = c.Close()
		}
		return nil, err
	}

	pos := start
	for pos < end {
		switch {
		case pos < headLen:
			hi := min(end, headLen)
			readers = append(readers, bytes.NewReader(p.head[pos:hi]))
			pos = hi
		case pos >= p.tailStart:
			readers = append(readers, bytes.NewReader(p.tail[pos-p.tailStart:end-p.tailStart]))
			pos = end
		default:
			hi := min(end, p.tailStart)
			rc, err := p.cloud.RangeRead(ctx, http_range.Range{Start: pos, Length: hi - pos})
			if err != nil {
				return fail(err)
			}
			readers = append(readers, rc)
			closers = append(closers, rc)
			pos = hi
		}
	}
	if len(readers) == 0 {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	return &segReader{
		Reader:  io.MultiReader(readers...),
		closers: closers,
		owner:   p,
		start:   start,
	}, nil
}

type segReader struct {
	io.Reader
	closers []io.Closer
	owner   *reader
	start   int64
	served  int64
}

// Read tracks how much of this range actually reached the client, which is what
// drives the next-episode trigger. One ReadCloser is consumed by one goroutine,
// so plain fields suffice here.
func (s *segReader) Read(b []byte) (int, error) {
	n, err := s.Reader.Read(b)
	if n > 0 && s.owner != nil {
		s.served += int64(n)
		s.owner.maybeFire(s.start + s.served)
	}
	return n, err
}

func (s *segReader) Close() error {
	var err error
	for _, c := range s.closers {
		if e := c.Close(); e != nil {
			err = e
		}
	}
	return err
}

// ---- prefetch ----

// runPreload is the prefetch entry point, swapped out in tests.
var runPreload = doPreload

func doPreload(ctx context.Context, reqPath, curName string, headSize, headSeconds, tailSize int) error {
	parent := stdpath.Dir(reqPath)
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
	if lookup(nextPath, next.GetSize()) != nil {
		log.Debugf("preload: next %q already cached, skip", next.GetName())
		drop(reqPath)
		return nil
	}
	// Dedupe on the file being fetched, not the one being played: two different
	// current episodes can resolve to the same next file.
	headBytes := resolveHeadBytes(next, headSize, headSeconds)
	_, err, _ = fetchG.Do(nextPath, func() (struct{}, error) {
		return struct{}{}, fetch(ctx, nextPath, reqPath, headBytes, tailSize)
	})
	return err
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

func fetch(ctx context.Context, nextPath, curPath string, headBytes int64, tailSize int) error {
	nextLink, nextObj, err := fs.Link(ctx, nextPath, model.LinkArgs{})
	if err != nil {
		log.Debugf("preload: link %s failed: %v", nextPath, err)
		return err
	}
	defer nextLink.Close()
	total := nextObj.GetSize()
	if nextLink.ContentLength > 0 && nextLink.ContentLength != total {
		// A transcoded or otherwise alternate stream: its bytes do not line up
		// with the original file, but serve-time lookup keys on the original
		// size, so caching them would hand the player mismatched data.
		log.Debugf("preload: skip %s - link length %d != file size %d (transcoded stream?)",
			nextPath, nextLink.ContentLength, total)
		return nil
	}
	rr, err := stream.GetRangeReaderFromLink(total, nextLink)
	if err != nil {
		log.Debugf("preload: rangereader %s failed: %v", nextPath, err)
		return err
	}

	headN := min(headBytes, total)
	head, err := readRange(ctx, rr, 0, headN)
	if err == nil && len(head) == 0 {
		err = errEmptyHead
	}
	if err != nil {
		log.Debugf("preload: fetch head %s failed: %v", nextPath, err)
		return err
	}

	var tail []byte
	tailStart := total
	if tailSize > 0 {
		tailN := min(int64(tailSize), total-headN) // never overlap the head
		if tailN > 0 {
			tailStart = total - tailN
			tail, err = readRange(ctx, rr, tailStart, tailN)
			if err != nil {
				log.Debugf("preload: fetch tail %s failed: %v", nextPath, err)
				tail, tailStart = nil, total
			}
		}
	}

	put(nextPath, &entry{head: head, tail: tail, tailStart: tailStart, total: total})
	log.Debugf("preload: cached next=%s head=%dMB tail=%dMB (file %dMB)",
		nextPath, len(head)>>20, len(tail)>>20, total>>20)
	// The episode being played has long since streamed past its cached head.
	drop(curPath)
	return nil
}

func readRange(ctx context.Context, rr model.RangeReaderIF, start, size int64) ([]byte, error) {
	rc, err := rr.RangeRead(ctx, http_range.Range{Start: start, Length: size})
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	buf := make([]byte, size)
	n, err := io.ReadFull(rc, buf)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return nil, err
	}
	return buf[:n], nil
}
