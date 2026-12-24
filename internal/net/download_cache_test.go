package net

import (
	"context"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"
)

const cacheTestData = "abcdefghijklmnop"

func cacheTestSetup(t *testing.T, capacity int64, ttl time.Duration) (*Downloader, HttpRequestParams, context.Context) {
	t.Helper()
	previous := downloadCache.Swap(newRangeCache(capacity, ttl))
	t.Cleanup(func() {
		ClearDownloadCache()
		downloadCache.Store(previous)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	ctx = context.WithValue(ctx, conf.UserKey, &model.User{ID: 1, Username: "viewer"})
	file := &model.Object{ID: "file", Size: int64(len(cacheTestData)), Modified: time.Now()}
	link := &model.Link{Source: &model.Storage{}, SourceModified: time.Now()}
	return &Downloader{PartSize: len(cacheTestData), PartBodyMaxRetries: 2}, HttpRequestParams{
		Size: file.Size, URL: "https://origin.invalid/file", CacheKey: NewDownloadCacheKey(ctx, "/video.mkv", file, link),
	}, ctx
}

func cacheTestOpen(t *testing.T, ctx context.Context, d *Downloader, p HttpRequestParams, start, length int64) io.ReadCloser {
	t.Helper()
	p.Range = http_range.Range{Start: start, Length: length}
	r, err := d.Download(ctx, &p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r
}

func cacheTestRead(t *testing.T, r io.ReadCloser, want string) {
	t.Helper()
	data, err := io.ReadAll(r)
	if err != nil || string(data) != want {
		t.Fatalf("read = %q, %v; want %q", data, err, want)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
}

func cacheTestResponse(p *HttpRequestParams, body io.ReadCloser) *http.Response {
	if body == nil {
		body = io.NopCloser(strings.NewReader(cacheTestData[p.Range.Start : p.Range.Start+p.Range.Length]))
	}
	return &http.Response{StatusCode: http.StatusPartialContent, ContentLength: p.Range.Length,
		Header: http.Header{"Content-Range": {p.Range.ContentRange(p.Size)}}, Body: body}
}

func cacheTestWait(t *testing.T, ctx context.Context, condition func() bool) {
	t.Helper()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for !condition() {
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatal("timed out waiting for cache or transfer state")
		}
	}
}

func cacheTestReceive[T any](t *testing.T, ctx context.Context, event <-chan T) T {
	t.Helper()
	select {
	case value := <-event:
		return value
	case <-ctx.Done():
		t.Fatal("timed out waiting for origin or reader")
		var zero T
		return zero
	}
}

func TestDownloadCacheFillsOnlyRangeGaps(t *testing.T) {
	d, p, ctx := cacheTestSetup(t, 32, time.Minute)
	var mu sync.Mutex
	var calls []http_range.Range
	d.HttpClient = func(_ context.Context, p *HttpRequestParams) (*http.Response, error) {
		mu.Lock()
		calls = append(calls, p.Range)
		mu.Unlock()
		return cacheTestResponse(p, nil), nil
	}
	cacheTestRead(t, cacheTestOpen(t, ctx, d, p, 3, 3), "def")
	cacheTestRead(t, cacheTestOpen(t, ctx, d, p, 8, 2), "ij")
	cacheTestRead(t, cacheTestOpen(t, ctx, d, p, 1, 11), "bcdefghijkl")
	want := []http_range.Range{{Start: 3, Length: 3}, {Start: 8, Length: 2}, {Start: 1, Length: 2}, {Start: 6, Length: 2}, {Start: 10, Length: 2}}
	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("origin calls = %v, want %v", calls, want)
	}
	if s := DownloadCacheSnapshot(); s.UsedBytes != 11 || s.InflightBytes != 0 || s.Misses != 5 || s.Hits != 2 || s.HitBytes != 5 || s.Merged != 0 {
		t.Fatalf("cache counters = %+v", s)
	}
}

type cacheTestPipe struct {
	*io.PipeReader
	closed chan struct{}
}

func (p *cacheTestPipe) Close() error {
	close(p.closed)
	return p.PipeReader.Close()
}

func cacheTestNewPipe(t *testing.T) (*cacheTestPipe, *io.PipeWriter) {
	t.Helper()
	r, w := io.Pipe()
	t.Cleanup(func() { _ = w.Close() })
	return &cacheTestPipe{PipeReader: r, closed: make(chan struct{})}, w
}

func TestDownloadCacheSharesBeforeHeadersAndSurvivesOwnerCancellation(t *testing.T) {
	d, p, ctx := cacheTestSetup(t, 16, time.Minute)
	p.Range.Length = 4
	d.Driver = "cache-shared-test"
	d.ConcurrencyLimit = &ConcurrencyLimit{Limit: 1}
	body, writer := cacheTestNewPipe(t)
	requested := make(chan context.Context, 4)
	headers := make(chan struct{})
	d.HttpClient = func(ctx context.Context, p *HttpRequestParams) (*http.Response, error) {
		requested <- ctx
		select {
		case <-headers:
			return cacheTestResponse(p, body), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	type opened struct {
		r   io.ReadCloser
		err error
	}
	open := func(ctx context.Context) <-chan opened {
		result := make(chan opened, 1)
		go func() {
			r, err := d.Download(ctx, &p)
			result <- opened{r, err}
		}()
		return result
	}
	ownerCtx, cancelOwner := context.WithCancel(WithDownloadPriority(ctx, "playback"))
	defer cancelOwner()
	owner := open(ownerCtx)
	originCtx := cacheTestReceive(t, ctx, requested)
	follower := open(ctx)
	cacheTestWait(t, ctx, func() bool { return DownloadCacheSnapshot().Merged == 1 })
	cancelOwner()
	if result := cacheTestReceive(t, ctx, owner); result.r != nil || !errors.Is(result.err, context.Canceled) {
		t.Fatalf("owner download = %+v", result)
	}
	if originCtx.Err() != nil {
		t.Fatal("canceling owner canceled shared upstream")
	}
	found := false
	for _, s := range DownloadSnapshots() {
		if s.Driver == d.Driver && s.Priority == "playback" && s.Active == 1 && s.Bytes == 0 && s.ReadBytes == 0 {
			found = true
		}
	}
	if !found {
		t.Fatal("still-active shared origin disappeared when its owner canceled")
	}
	close(headers)
	result := cacheTestReceive(t, ctx, follower)
	if result.err != nil {
		t.Fatal(result.err)
	}
	if _, err := io.WriteString(writer, "abcd"); err != nil {
		t.Fatal(err)
	}
	cacheTestRead(t, result.r, "abcd")
	cacheTestReceive(t, ctx, body.closed)
	select {
	case <-requested:
		t.Fatal("merged download issued a second origin request")
	default:
	}
	if s := DownloadCacheSnapshot(); s.Entries != 1 || s.Misses != 1 || s.Merged != 1 || s.HitBytes != 4 || s.UsedBytes != 4 || s.InflightBytes != 0 {
		t.Fatalf("shared cache counters = %+v", s)
	}
}

func TestDownloadCacheClosesOriginWhenLastReaderLeaves(t *testing.T) {
	d, p, ctx := cacheTestSetup(t, 16, time.Minute)
	d.ConcurrencyLimit = &ConcurrencyLimit{Limit: 1}
	body, _ := cacheTestNewPipe(t)
	origin := make(chan context.Context, 2)
	d.HttpClient = func(ctx context.Context, p *HttpRequestParams) (*http.Response, error) {
		origin <- ctx
		return cacheTestResponse(p, body), nil
	}
	firstCtx, cancelFirst := context.WithCancel(ctx)
	defer cancelFirst()
	first := cacheTestOpen(t, firstCtx, d, p, 0, 4)
	second := cacheTestOpen(t, ctx, d, p, 0, 4)
	originCtx := cacheTestReceive(t, ctx, origin)
	cancelFirst()
	if err := first.Close(); err != nil || originCtx.Err() != nil {
		t.Fatalf("first close = %v, origin context = %v", err, originCtx.Err())
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	cacheTestReceive(t, ctx, body.closed)
	cacheTestWait(t, ctx, func() bool {
		s := DownloadCacheSnapshot()
		d.ConcurrencyLimit.mu.Lock()
		defer d.ConcurrencyLimit.mu.Unlock()
		return d.ConcurrencyLimit.Limit == 1 && s.UsedBytes == 0 && s.InflightBytes == 0
	})
	if s := DownloadCacheSnapshot(); s.Entries != 0 || s.Merged != 1 || s.Misses != 1 || s.HitBytes != 0 {
		t.Fatalf("canceled cache counters = %+v", s)
	}
}

func TestDownloadCacheCountsInflightAndClearsOnlyIdle(t *testing.T) {
	d, p, ctx := cacheTestSetup(t, 8, time.Minute)
	body, writer := cacheTestNewPipe(t)
	d.HttpClient = func(_ context.Context, p *HttpRequestParams) (*http.Response, error) {
		if p.Range.Start == 4 {
			return cacheTestResponse(p, body), nil
		}
		return cacheTestResponse(p, nil), nil
	}
	cacheTestRead(t, cacheTestOpen(t, ctx, d, p, 0, 4), "abcd")
	pinned := cacheTestOpen(t, ctx, d, p, 0, 4)
	inflight := cacheTestOpen(t, ctx, d, p, 4, 4)
	cacheTestRead(t, cacheTestOpen(t, ctx, d, p, 8, 4), "ijkl")
	if s := DownloadCacheSnapshot(); s.Entries != 1 || s.UsedBytes != 4 || s.InflightBytes != 4 || s.Misses != 3 {
		t.Fatalf("budget counters after bypass = %+v", s)
	}
	ClearDownloadCache()
	if s := DownloadCacheSnapshot(); s.Entries != 1 || s.UsedBytes != 4 || s.InflightBytes != 4 {
		t.Fatalf("clear removed a pinned or in-flight span: %+v", s)
	}
	if _, err := io.WriteString(writer, "efgh"); err != nil {
		t.Fatal(err)
	}
	cacheTestRead(t, inflight, "efgh")
	ClearDownloadCache()
	if s := DownloadCacheSnapshot(); s.Entries != 1 || s.UsedBytes != 4 || s.InflightBytes != 0 || s.Evictions != 1 {
		t.Fatalf("clear did not remove only the idle entry: %+v", s)
	}
	cacheTestRead(t, pinned, "abcd")
	ClearDownloadCache()
	if s := DownloadCacheSnapshot(); s.Entries != 0 || s.UsedBytes != 0 || s.Evictions != 2 {
		t.Fatalf("clear after release = %+v", s)
	}
}

func TestDownloadCacheLRUAndTTL(t *testing.T) {
	t.Run("LRU", func(t *testing.T) {
		d, p, ctx := cacheTestSetup(t, 8, time.Minute)
		d.HttpClient = func(_ context.Context, p *HttpRequestParams) (*http.Response, error) {
			return cacheTestResponse(p, nil), nil
		}
		for _, start := range []int64{0, 4, 0, 8, 0} {
			cacheTestRead(t, cacheTestOpen(t, ctx, d, p, start, 4), cacheTestData[start:start+4])
		}
		if s := DownloadCacheSnapshot(); s.Misses != 3 || s.Hits != 2 || s.Evictions != 1 || s.UsedBytes != 8 {
			t.Fatalf("LRU counters = %+v", s)
		}
		cacheTestRead(t, cacheTestOpen(t, ctx, d, p, 4, 4), "efgh")
		if s := DownloadCacheSnapshot(); s.Misses != 4 || s.Evictions != 2 {
			t.Fatalf("least recently used span was not evicted: %+v", s)
		}
	})
	t.Run("TTL", func(t *testing.T) {
		d, p, ctx := cacheTestSetup(t, 8, 40*time.Millisecond)
		d.HttpClient = func(_ context.Context, p *HttpRequestParams) (*http.Response, error) {
			return cacheTestResponse(p, nil), nil
		}
		cacheTestRead(t, cacheTestOpen(t, ctx, d, p, 0, 4), "abcd")
		cacheTestWait(t, ctx, func() bool {
			// Inspect the timer-driven eviction without triggering a snapshot reap.
			c := downloadCache.Load()
			c.mu.Lock()
			defer c.mu.Unlock()
			return c.stats.UsedBytes == 0 && c.stats.Evictions == 1
		})
		cacheTestRead(t, cacheTestOpen(t, ctx, d, p, 0, 4), "abcd")
		if s := DownloadCacheSnapshot(); s.Misses != 2 || s.Hits != 0 {
			t.Fatalf("expired span was reused: %+v", s)
		}
	})
}

func TestDownloadCacheRetriesTruncatedSpanFromMissingByte(t *testing.T) {
	d, p, ctx := cacheTestSetup(t, 16, time.Minute)
	calls := make(chan http_range.Range, 4)
	d.HttpClient = func(_ context.Context, p *HttpRequestParams) (*http.Response, error) {
		calls <- p.Range
		var body io.ReadCloser
		if p.Range.Start == 0 && p.Range.Length == 6 {
			body = io.NopCloser(strings.NewReader("abc"))
		}
		return cacheTestResponse(p, body), nil
	}
	cacheTestRead(t, cacheTestOpen(t, ctx, d, p, 0, 6), "abcdef")
	cacheTestRead(t, cacheTestOpen(t, ctx, d, p, 0, 6), "abcdef")
	for _, want := range []http_range.Range{{Start: 0, Length: 6}, {Start: 3, Length: 3}, {Start: 0, Length: 3}} {
		if got := cacheTestReceive(t, ctx, calls); got != want {
			t.Fatalf("origin range = %v, want %v", got, want)
		}
	}
	if s := DownloadCacheSnapshot(); len(calls) != 0 || s.Entries != 2 || s.Misses != 3 || s.Hits != 1 || s.HitBytes != 3 || s.UsedBytes != 6 || s.InflightBytes != 0 {
		t.Fatalf("retry counters = %+v, unexpected requests = %d", s, len(calls))
	}
}

func TestDownloadCacheKeepsParallelOriginWorkers(t *testing.T) {
	d, p, ctx := cacheTestSetup(t, 16, time.Minute)
	d.Concurrency, d.PartSize, d.Driver = 3, 4, "cache-workers-test"
	requested := make(chan int64, 3)
	writers := make(map[int64]*io.PipeWriter)
	bodies := make(map[int64]*cacheTestPipe)
	for _, start := range []int64{0, 4, 8} {
		bodies[start], writers[start] = cacheTestNewPipe(t)
	}
	d.HttpClient = func(_ context.Context, p *HttpRequestParams) (*http.Response, error) {
		requested <- p.Range.Start
		return cacheTestResponse(p, bodies[p.Range.Start]), nil
	}
	r := cacheTestOpen(t, ctx, d, p, 0, 12)
	for range 3 {
		cacheTestReceive(t, ctx, requested)
	}
	if _, err := io.WriteString(writers[0], "a"); err != nil {
		t.Fatal(err)
	}
	if b := make([]byte, 1); func() bool { _, err := io.ReadFull(r, b); return err == nil && string(b) == "a" }() == false {
		t.Fatal("first byte could not stream while other workers were active")
	}
	found := false
	for _, s := range DownloadSnapshots() {
		if s.Driver != d.Driver {
			continue
		}
		found = true
		if s.Active != 3 || s.Target != 3 || s.Max != 3 || len(s.Workers) != 3 || s.Bytes != 1 || s.ReadBytes != 1 || s.Speed <= 0 || s.TTFBMs < 0 {
			t.Fatalf("parallel worker counters = %+v", s)
		}
	}
	if !found {
		t.Fatal("active transfer missing")
	}
	for start, data := range map[int64]string{0: "bcd", 4: "efgh", 8: "ijkl"} {
		if _, err := io.WriteString(writers[start], data); err != nil {
			t.Fatal(err)
		}
	}
	cacheTestRead(t, r, "bcdefghijkl")
	cacheTestWait(t, ctx, func() bool {
		for _, s := range DownloadSnapshots() {
			if s.Driver == d.Driver {
				return false
			}
		}
		return true
	})
}
