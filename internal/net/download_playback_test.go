package net

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
)

func TestPlaybackSizingUsesConsumedPartsAndOriginSpeed(t *testing.T) {
	const mb = utils.MB
	ctx := WithDownloadPriority(context.Background(), "playback")
	now := time.Now()
	r := http_range.Range{Start: 37, Length: 12*mb + 123}
	d := &downloader{
		cfg: Downloader{Adaptive: true, PartSize: 4 * mb}, started: now,
		priority: priorityPlayback, params: HttpRequestParams{Range: r},
		nextStart: r.Start, end: r.Start + r.Length, parts: make(map[int]*downloadPart),
		playback: newPlaybackSizing(ctx, now, r, mb),
		control:  concurrencyControl{min: 1, target: 2, max: 4},
	}
	registerDownload(d)
	defer unregisterDownload(d.id)

	next := r.Start
	checkPart := func(want int64) {
		t.Helper()
		p, err := d.newPartLocked()
		if err != nil || p.start != next || p.size != want {
			t.Fatalf("scheduled part = %+v, %v; want start=%d size=%d", p, err, next, want)
		}
		next += want
		for _, s := range DownloadSnapshots() {
			if s.ID == d.id && s.PartSize != int(want) {
				t.Fatalf("reported part size = %d, want %d", s.PartSize, want)
			}
		}
	}
	d.speed.add(now, 16*mb)
	// Even when measured upstream speed is high, queued startup parts stay small.
	checkPart(mb)
	checkPart(mb)
	d.readBytes = mb
	d.updatePlaybackSizingLocked(now)
	checkPart(2 * mb)
	d.readBytes = 2 * mb
	d.updatePlaybackSizingLocked(now)
	checkPart(4 * mb)

	now = now.Add(3 * time.Second)
	d.speed.add(now, mb/4)
	d.readBytes = 4 * mb
	d.updatePlaybackSizingLocked(now)
	checkPart(2 * mb)
	d.readBytes = 8 * mb
	d.updatePlaybackSizingLocked(now)
	checkPart(mb)
	checkPart(mb)
	checkPart(123)
	if next != d.end || d.nextStart != d.end {
		t.Fatalf("parts ended at %d, want %d", next, d.end)
	}
}

func TestSeekHistoryRequiresDistinctRecentAbandonments(t *testing.T) {
	h := seekHistory{last: make(map[uint64]seekInterruption)}
	const mb = utils.MB
	now := time.Now()
	for _, tc := range []struct {
		name   string
		scope  uint64
		offset int64
		wait   time.Duration
		want   int
	}{
		{"sequential continuation", 1, 8 * mb, time.Second, 0},
		{"retry same offset", 1, 0, time.Second, 0},
		{"first large jump", 1, 16 * mb, time.Second, 1},
		{"isolated client", 2, 16 * mb, time.Second, 0},
		{"expired interruption", 1, 16 * mb, seekWindow + time.Second, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h.record(1, seekInterruption{at: now, started: now, cursor: 8 * mb})
			if got := h.next(tc.scope, now.Add(tc.wait), tc.offset); got != tc.want {
				t.Errorf("seek count = %d, want %d", got, tc.want)
			}
		})
	}
	h.record(1, seekInterruption{at: now, started: now, start: 16 * mb, cursor: 17 * mb, jumps: 1})
	if got := h.next(1, now.Add(time.Second), 0); got != 2 {
		t.Fatalf("two rapid jumps not recognized: count %d", got)
	}
	if got := h.next(1, now.Add(time.Second), 0); got != 0 {
		t.Fatalf("an interruption was counted twice: count %d", got)
	}
}

func TestPlaybackSeekSuppressesLookaheadAndCancelsOnlyAbandonedStream(t *testing.T) {
	const mb = utils.MB
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	type requestsKey struct{}
	type origin struct {
		ctx    context.Context
		r      http_range.Range
		closed <-chan struct{}
		writer *io.PipeWriter
	}
	cfg := NewDownloader()
	cfg.Adaptive, cfg.PartSize, cfg.Concurrency, cfg.MaxConcurrency = true, 8*mb, 3, 3
	cfg.HttpClient = func(ctx context.Context, p *HttpRequestParams) (*http.Response, error) {
		body, writer := io.Pipe()
		closed := make(chan struct{})
		events := ctx.Value(requestsKey{}).(chan origin)
		events <- origin{ctx, p.Range, closed, writer}
		return cacheTestResponse(p, utils.NewReadCloser(body, func() error {
			close(closed)
			_ = writer.Close()
			return body.Close()
		})), nil
	}
	link := &model.Link{Source: &model.Storage{}}
	file := &model.Object{ID: "seek-test", Size: 48 * mb, Modified: time.Now()}
	type download struct {
		reader   *multiDownloadReader
		close    func()
		active   []origin
		requests <-chan origin
	}
	open := func(peer string, start int64, wantTarget int) download {
		t.Helper()
		requests := make(chan origin, 8)
		readCtx, cancel := context.WithCancel(context.WithValue(ctx, requestsKey{}, requests))
		req := httptest.NewRequest(http.MethodGet, "/dav/movie.mkv", nil).WithContext(readCtx)
		req.RemoteAddr = peer
		rc, err := cfg.Download(WithPlaybackRequest(req, link, file), &HttpRequestParams{
			Size: file.Size, Range: http_range.Range{Start: start, Length: -1},
		})
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		closeReader := func() {
			cancel()
			_ = rc.Close()
		}
		t.Cleanup(closeReader)
		reader := rc.(*multiDownloadReader)
		d := reader.d
		calls := make([]origin, 0, wantTarget)
		for range wantTarget {
			calls = append(calls, cacheTestReceive(t, ctx, requests))
		}
		d.mu.Lock()
		queued := len(d.parts)
		d.mu.Unlock()
		if queued != wantTarget || calls[0].r != (http_range.Range{Start: start, Length: mb}) {
			t.Fatalf("seek start %d queued %d parts (want %d), first range %+v", start, queued, wantTarget, calls[0].r)
		}
		return download{reader, closeReader, calls, requests}
	}
	other := open("192.0.2.2:1000", 0, 3)
	first := open("192.0.2.1:1000", 0, 3)
	first.close()
	second := open("192.0.2.1:1001", 16*mb, 3)
	second.close()
	seek := open("192.0.2.1:1002", 4*mb, 1)
	for _, call := range append(first.active, second.active...) {
		cacheTestReceive(t, ctx, call.closed)
		if !errors.Is(call.ctx.Err(), context.Canceled) {
			t.Fatalf("abandoned upstream range %+v still has a live context", call.r)
		}
	}
	for _, call := range other.active {
		if call.ctx.Err() != nil {
			t.Fatalf("same-file reader %d was also cancelled (%v)", other.reader.d.id, call.ctx.Err())
		}
	}

	seeking := seek.reader.d
	var found bool
	for _, snapshot := range DownloadSnapshots() {
		if snapshot.ID != seeking.id {
			continue
		}
		found = true
		if !snapshot.Seeking || snapshot.Target != 1 || snapshot.PartSize != mb {
			t.Fatalf("seek protection snapshot = %+v", snapshot)
		}
	}
	if !found {
		t.Fatal("seeking download missing from metrics")
	}

	// Advance the start time rather than sleeping, then stream enough
	// consecutive bytes to leave seek protection via the reader itself.
	seeking.mu.Lock()
	seeking.started = seeking.started.Add(-seekRecovery)
	seeking.mu.Unlock()
	consumed := make(chan error, 1)
	go func() {
		_, err := io.CopyN(io.Discard, seek.reader, 4*mb+1)
		consumed <- err
	}()
	current := seek.active[0]
	data := make([]byte, mb)
	for i := range 4 {
		if current.r != (http_range.Range{Start: int64(4+i) * mb, Length: mb}) {
			t.Fatalf("sequential seek part = %+v", current.r)
		}
		if _, err := io.Copy(current.writer, bytes.NewReader(data)); err != nil {
			t.Fatal(err)
		}
		if i < 3 {
			current = cacheTestReceive(t, ctx, seek.requests)
		}
	}
	// All three newly scheduled parts must get to the origin without waiting
	// for another part to be consumed.
	for range 3 {
		call := cacheTestReceive(t, ctx, seek.requests)
		if call.r.Start == 8*mb {
			current = call
		}
	}
	if current.r.Start != 8*mb {
		t.Fatalf("no first sequential part at offset %d, last range %+v", 8*mb, current.r)
	}
	if _, err := current.writer.Write(data[:1]); err != nil {
		t.Fatal(err)
	}
	if err := cacheTestReceive(t, ctx, consumed); err != nil {
		t.Fatal(err)
	}
}
