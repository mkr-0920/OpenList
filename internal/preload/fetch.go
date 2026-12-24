package preload

import (
	"context"
	"io"
	stdpath "path"

	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/net"
	"github.com/OpenListTeam/OpenList/v4/internal/stream"
	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"
	log "github.com/sirupsen/logrus"
)

// The catalog and span progress share mu. Each span has one producer;
// published bytes are immutable and can be read without holding the lock.
type prefetch struct {
	current            preloadKey
	ctx                context.Context
	cancel, cancelTail context.CancelFunc
	head, tail         prefetchSpan
	readers            int
	headReaders        int
}

type prefetchSpan struct {
	start, end int64
	data       []byte
	written    int64
	done       bool
	started    bool
	changed    chan struct{}
	promoted   chan struct{} // closed under mu once playback needs this span
}

func newPrefetchSpan(start, end int64) prefetchSpan {
	return prefetchSpan{start: start, end: end, changed: make(chan struct{}), promoted: make(chan struct{})}
}

func (s *prefetchSpan) signalLocked() {
	close(s.changed)
	s.changed = make(chan struct{})
}

func (s *prefetchSpan) finishLocked() {
	s.done = true
	s.signalLocked()
}

func (s *prefetchSpan) load(ctx context.Context, rr model.RangeReaderIF, unsegmentedDriver string) error {
	ctx = net.WithPreloadPromotion(ctx, s.promoted)
	if unsegmentedDriver != "" {
		if err := net.WaitUnsegmentedPreload(ctx, unsegmentedDriver); err != nil {
			return err
		}
	}
	rc, err := rr.RangeRead(ctx, http_range.Range{Start: s.start, Length: s.end - s.start})
	if err != nil {
		return err
	}
	defer rc.Close()
	buf := make([]byte, s.end-s.start)
	mu.Lock()
	s.data = buf
	mu.Unlock()
	for pos := 0; pos < len(buf); {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		n, err := rc.Read(buf[pos:])
		if n > 0 {
			pos += n
			mu.Lock()
			s.written = int64(pos)
			s.signalLocked()
			mu.Unlock()
		}
		if err != nil && pos < len(buf) {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return err
		}
	}
	return nil
}

// available waits for the requested byte, not the rest of the span. A
// failed prefetch leaves its published prefix usable by readers already joined.
func (s *prefetchSpan) available(ctx context.Context, pos, end int64) ([]byte, error) {
	for {
		if err := context.Cause(ctx); err != nil {
			return nil, err
		}
		mu.Lock()
		if !s.done && end-s.start > s.written {
			select {
			case <-s.promoted:
			default:
				close(s.promoted)
			}
		}
		if pos-s.start < s.written {
			data := s.data[pos-s.start : min(end-s.start, s.written)]
			mu.Unlock()
			return data, nil
		}
		if s.done {
			mu.Unlock()
			return nil, nil
		}
		changed := s.changed
		mu.Unlock()
		select {
		case <-ctx.Done():
		case <-changed:
		}
	}
}

func (f *prefetch) yieldForMiddle() {
	mu.Lock()
	defer mu.Unlock()
	select {
	case <-f.tail.promoted:
	default:
		f.cancelTail()
	}
	if f.headReaders == 0 && !f.head.done {
		f.cancel()
	}
}

func (f *prefetch) skipUnstartedTail() {
	mu.Lock()
	defer mu.Unlock()
	if !f.tail.started && !f.tail.done {
		// A tail seek cannot wait behind a speculative head, especially
		// when that head holds the sole origin slot. Keep it if a separate
		// player is actually using it.
		f.cancelTail()
		f.tail.finishLocked()
		if f.headReaders == 0 && !f.head.done {
			f.cancel()
		}
	}
}

func fetch(ctx context.Context, nextKey, currentKey preloadKey, nextLink *model.Link, total, headBytes int64, tailSize int) error {
	headN := min(headBytes, total, maxTotalBytes)
	if headN <= 0 {
		return errEmptyHead
	}
	tailN := min(int64(max(0, tailSize)), total-headN, maxTotalBytes-headN)
	reserved := headN + tailN
	rr, err := stream.GetRangeReaderFromLink(total, nextLink)
	if err != nil {
		return err
	}
	var unsegmentedDriver string
	if nextLink.Concurrency < 1 && nextLink.PartSize < 1 && nextLink.Source != nil {
		unsegmentedDriver = nextLink.Source.Driver
	}
	mu.Lock()
	if lookupLocked(nextKey, total) != nil {
		mu.Unlock()
		drop(currentKey)
		return nil
	}
	if fetching[nextKey] != nil || !makeRoomLocked(reserved) {
		mu.Unlock()
		return nil
	}
	ctx, cancel := context.WithCancel(ctx)
	tailCtx, cancelTail := context.WithCancel(ctx)
	f := &prefetch{current: currentKey, ctx: ctx, cancel: cancel, cancelTail: cancelTail,
		head: newPrefetchSpan(0, headN), tail: newPrefetchSpan(total-tailN, total)}
	fetching[nextKey] = f
	totalBytes += reserved
	mu.Unlock()
	defer cancel()
	defer cancelTail()

	err = f.head.load(ctx, rr, unsegmentedDriver)
	mu.Lock()
	f.head.finishLocked()
	loadTail := err == nil && tailN > 0 && tailCtx.Err() == nil
	f.tail.started = loadTail
	mu.Unlock()
	if loadTail {
		if tailErr := f.tail.load(tailCtx, rr, unsegmentedDriver); tailErr != nil && tailCtx.Err() == nil {
			log.Debugf("preload: fetch tail %s failed: %v", nextKey.path, tailErr)
		}
	}
	mu.Lock()
	f.tail.finishLocked()
	delete(fetching, nextKey)
	totalBytes -= reserved
	if err == nil {
		err = context.Cause(ctx)
	}
	if err == nil {
		e := &entry{head: f.head.data, tailStart: total, total: total}
		if f.tail.written == tailN && tailN > 0 {
			e.tail, e.tailStart = f.tail.data, f.tail.start
		}
		putLocked(nextKey, e)
		if previous := store[currentKey]; previous != nil {
			removeLocked(currentKey, previous)
		}
	}
	mu.Unlock()
	return err
}

// A media range from the start large enough to play (not a short probe)
// counts as leaving an episode. Do this before waiting on origin admission.
func (p *reader) abandonSkipped(length int64) {
	if p.reqHeader.Get("Range") == "" || p.started.Load() {
		return
	}
	threshold := min(p.total, 1<<20)
	if length < threshold || !p.started.CompareAndSwap(false, true) {
		return
	}
	dir := stdpath.Dir(p.reqPath)
	mu.Lock()
	defer mu.Unlock()
	for key, f := range fetching {
		if key.path != p.reqPath && f.current.path != p.reqPath && f.readers == 0 &&
			stdpath.Dir(key.path) == dir && p.cacheKey.variant.SamePlaybackScope(f.current.variant) {
			f.cancel()
		}
	}
}
