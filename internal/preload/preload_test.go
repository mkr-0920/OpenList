package preload

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"
)

func resetStore(t *testing.T) {
	t.Helper()
	mu.Lock()
	defer mu.Unlock()
	store = map[preloadKey]*entry{}
	scheduled = map[preloadKey]time.Time{}
	totalBytes = 0
}

func snapshot() (entries int, bytes int64) {
	mu.Lock()
	defer mu.Unlock()
	return len(store), totalBytes
}

func newEntry(headLen, tailLen int, total int64) *entry {
	e := &entry{head: make([]byte, headLen), total: total, tailStart: total}
	if tailLen > 0 {
		e.tail = make([]byte, tailLen)
		e.tailStart = total - int64(tailLen)
	}
	return e
}

func age(t *testing.T, key string, d time.Duration) {
	t.Helper()
	mu.Lock()
	defer mu.Unlock()
	e, ok := store[preloadKey{path: key}]
	if !ok {
		t.Fatalf("no entry %q to age", key)
	}
	e.created = time.Now().Add(-d)
}

// ---- store accounting ----

func TestStoreAccounting(t *testing.T) {
	resetStore(t)

	put(preloadKey{path: "a"}, newEntry(100, 0, 1000))
	put(preloadKey{path: "b"}, newEntry(200, 50, 2000))
	if n, b := snapshot(); n != 2 || b != 350 {
		t.Fatalf("after 2 puts: entries=%d bytes=%d, want 2/350", n, b)
	}

	drop(preloadKey{path: "a"})
	if n, b := snapshot(); n != 1 || b != 250 {
		t.Fatalf("after drop: entries=%d bytes=%d, want 1/250", n, b)
	}

	drop(preloadKey{path: "a"}) // dropping a missing key must be a no-op
	if n, b := snapshot(); n != 1 || b != 250 {
		t.Fatalf("after redundant drop: entries=%d bytes=%d, want 1/250", n, b)
	}

	// Overwriting a key must not double-subtract the old size: the old entry is
	// removed from the map before the eviction loop can pick it as "oldest".
	put(preloadKey{path: "b"}, newEntry(10, 0, 2000))
	if n, b := snapshot(); n != 1 || b != 10 {
		t.Fatalf("after overwrite: entries=%d bytes=%d, want 1/10", n, b)
	}
}

func TestPutReclaimsExpiredEntries(t *testing.T) {
	resetStore(t)

	put(preloadKey{path: "stale"}, newEntry(100, 0, 1000))
	age(t, "stale", 2*entryTTL)

	put(preloadKey{path: "fresh"}, newEntry(10, 0, 2000))
	if n, b := snapshot(); n != 1 || b != 10 {
		t.Fatalf("expired entry still counted: entries=%d bytes=%d, want 1/10", n, b)
	}
}

func TestLookupRejectsExpiredAndResized(t *testing.T) {
	resetStore(t)
	put(preloadKey{path: "k"}, newEntry(10, 0, 500))
	if lookup(preloadKey{path: "k"}, 500) == nil {
		t.Fatal("fresh entry of matching size should hit")
	}
	if lookup(preloadKey{path: "k"}, 999) != nil {
		t.Fatal("size mismatch should miss")
	}
	if n, b := snapshot(); n != 0 || b != 0 {
		t.Fatalf("rejected entry not reclaimed: entries=%d bytes=%d", n, b)
	}

	resetStore(t)
	put(preloadKey{path: "k"}, newEntry(10, 0, 500))
	age(t, "k", 2*entryTTL)
	if lookup(preloadKey{path: "k"}, 500) != nil {
		t.Fatal("expired entry should miss")
	}
	if n, b := snapshot(); n != 0 || b != 0 {
		t.Fatalf("expired entry not reclaimed: entries=%d bytes=%d", n, b)
	}
}

func TestPutEvictsOldestUnderCap(t *testing.T) {
	resetStore(t)
	restore := maxTotalBytes
	maxTotalBytes = 250
	defer func() { maxTotalBytes = restore }()

	put(preloadKey{path: "oldest"}, newEntry(100, 0, 1))
	age(t, "oldest", time.Minute)
	put(preloadKey{path: "newer"}, newEntry(100, 0, 2))

	put(preloadKey{path: "incoming"}, newEntry(100, 0, 3)) // 300 > 250, one must go
	mu.Lock()
	_, oldestKept := store[preloadKey{path: "oldest"}]
	_, newerKept := store[preloadKey{path: "newer"}]
	_, incomingKept := store[preloadKey{path: "incoming"}]
	mu.Unlock()
	if oldestKept {
		t.Error("oldest entry should have been evicted")
	}
	if !newerKept || !incomingKept {
		t.Errorf("wrong entries evicted: newer=%v incoming=%v", newerKept, incomingKept)
	}
	if n, b := snapshot(); n != 2 || b != 200 {
		t.Fatalf("after eviction: entries=%d bytes=%d, want 2/200", n, b)
	}
}

func TestMarkScheduledCooldownAndGC(t *testing.T) {
	resetStore(t)
	if !markScheduled(preloadKey{path: "p"}) {
		t.Fatal("first schedule should be allowed")
	}
	if markScheduled(preloadKey{path: "p"}) {
		t.Fatal("second schedule within cooldown should be refused")
	}

	// a key past the cooldown window is collected rather than accumulating
	mu.Lock()
	scheduled[preloadKey{path: "ancient"}] = time.Now().Add(-10 * scheduleCool)
	mu.Unlock()
	markScheduled(preloadKey{path: "q"})
	mu.Lock()
	_, stillThere := scheduled[preloadKey{path: "ancient"}]
	mu.Unlock()
	if stillThere {
		t.Error("stale scheduled key was not garbage-collected")
	}
}

// ---- range serving ----

type fakeCloud struct {
	data []byte
	mu   sync.Mutex
	reqs []http_range.Range
}

func (f *fakeCloud) RangeRead(_ context.Context, r http_range.Range) (io.ReadCloser, error) {
	f.mu.Lock()
	f.reqs = append(f.reqs, r)
	f.mu.Unlock()
	end := r.Start + r.Length
	if r.Length < 0 || end > int64(len(f.data)) {
		end = int64(len(f.data))
	}
	return io.NopCloser(bytes.NewReader(f.data[r.Start:end])), nil
}

func (f *fakeCloud) requests() []http_range.Range {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]http_range.Range(nil), f.reqs...)
}

// content builds a deterministic byte pattern so a misaligned splice is visible.
func content(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i%251 + 1)
	}
	return b
}

func TestRangeReadSplicesRegions(t *testing.T) {
	resetStore(t)

	const total = 1000
	const headLen, tailLen = 100, 50
	full := content(total)
	cloud := &fakeCloud{data: full}

	rd := &reader{
		head:      full[:headLen],
		tail:      full[total-tailLen:],
		tailStart: total - tailLen,
		total:     total,
		cloud:     cloud,
		reqPath:   "/splice.mp4",
	}
	// Left disarmed on purpose: this test covers splicing only, and reading a
	// file to 100% would otherwise cross any trigger and spawn a real prefetch.

	cases := []struct{ start, length int64 }{
		{0, -1},   // whole file, no Range header
		{0, 100},  // head only
		{90, 20},  // head + cloud
		{200, 50}, // cloud only
		{940, 60}, // cloud + tail
		{960, 20}, // tail only
		{0, 1000}, // explicit whole file
	}
	for _, c := range cases {
		t.Run(fmt.Sprintf("start=%d,len=%d", c.start, c.length), func(t *testing.T) {
			rc, err := rd.RangeRead(context.Background(), http_range.Range{Start: c.start, Length: c.length})
			if err != nil {
				t.Fatalf("RangeRead: %v", err)
			}
			defer rc.Close()
			got, err := io.ReadAll(rc)
			if err != nil {
				t.Fatalf("ReadAll: %v", err)
			}
			end := c.start + c.length
			if c.length < 0 || end > total {
				end = total
			}
			want := full[c.start:end]
			if !bytes.Equal(got, want) {
				t.Fatalf("mismatched bytes: got %d, want %d (first diff matters)", len(got), len(want))
			}
		})
	}

	// The cached regions must never be re-fetched from the cloud.
	for _, r := range cloud.requests() {
		if r.Start < headLen || r.Start+r.Length > total-tailLen {
			t.Errorf("cloud asked for %+v, which overlaps a cached region", r)
		}
	}
}

func TestRangeReadWithNothingCached(t *testing.T) {
	resetStore(t)

	const total = 500
	full := content(total)
	cloud := &fakeCloud{data: full}

	// This is the shape Wrap builds on a cache miss: no head, no tail. Left
	// disarmed for the same reason as the splicing test above.
	rd := &reader{tailStart: total, total: total, cloud: cloud, reqPath: "/miss.mp4"}

	rc, err := rd.RangeRead(context.Background(), http_range.Range{Start: 0, Length: -1})
	if err != nil {
		t.Fatalf("RangeRead: %v", err)
	}
	defer rc.Close()
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(got, full) {
		t.Fatal("uncached read did not reproduce the file")
	}
	if reqs := cloud.requests(); len(reqs) != 1 || reqs[0].Start != 0 || reqs[0].Length != total {
		t.Fatalf("expected one full-span cloud request, got %+v", reqs)
	}
}

func TestPlaybackFallsBackAtFirstMissingByte(t *testing.T) {
	resetStore(t)
	const total = 128
	full := content(total)
	cloud := &fakeCloud{data: full}
	key := preloadKey{path: "/promoted-failure.mp4"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := &prefetch{ctx: ctx, cancel: cancel, cancelTail: cancel,
		head: newPrefetchSpan(0, 64), tail: newPrefetchSpan(total, total)}
	f.head.data, f.head.written = full[:16], 16
	mu.Lock()
	fetching[key] = f
	mu.Unlock()
	t.Cleanup(func() {
		mu.Lock()
		delete(fetching, key)
		mu.Unlock()
	})
	rd := &reader{cacheKey: key, total: total, tailStart: total, cloud: cloud}
	rc, err := rd.RangeRead(ctx, http_range.Range{Start: 0, Length: 96})
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	got := make([]byte, 16)
	if _, err := io.ReadFull(rc, got); err != nil || !bytes.Equal(got, full[:16]) {
		t.Fatalf("buffered prefix: bytes=%v err=%v", got, err)
	}
	select {
	case <-f.head.promoted:
	default:
		t.Fatal("playback did not promote the incomplete span")
	}
	mu.Lock()
	f.head.finishLocked()
	f.tail.finishLocked()
	mu.Unlock()
	suffix, err := io.ReadAll(rc)
	if err != nil || !bytes.Equal(suffix, full[16:96]) {
		t.Fatalf("origin fallback: length=%d err=%v", len(suffix), err)
	}
	if reqs := cloud.requests(); len(reqs) != 2 || reqs[0].Start != 16 || reqs[1].Start != 64 {
		t.Fatalf("origin fallback refetched the buffered prefix: %+v", reqs)
	}
}

// ---- trigger ----

// stubPreload swaps the prefetch entry point and reports fired paths.
func stubPreload(t *testing.T) chan string {
	t.Helper()
	fired := make(chan string, 8)
	prev := runPreload
	runPreload = func(_ context.Context, reqPath, _ string, _, _, _ int) error {
		fired <- reqPath
		return nil
	}
	t.Cleanup(func() { runPreload = prev })
	return fired
}

func newTriggerReader(path string, total int64, trigger int, cloud *fakeCloud) *reader {
	rd := &reader{
		tailStart:   total,
		total:       total,
		cloud:       cloud,
		reqPath:     path,
		cacheKey:    preloadKey{path: path},
		prefetchCtx: context.Background(),
		curName:     "cur.mp4",
		headSize:    8,
		trigger:     trigger,
	}
	rd.armed.Store(true)
	return rd
}

func waitFired(t *testing.T, fired chan string, want string) {
	t.Helper()
	select {
	case got := <-fired:
		if got != want {
			t.Fatalf("prefetch fired for %q, want %q", got, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected a prefetch to fire, none did")
	}
}

// A player that pulls the whole file in one open-ended request never advances
// its Range start, so the trigger has to come from bytes delivered. This is the
// case that silently never fired before.
func TestTriggerFiresOnDeliveredBytes(t *testing.T) {
	resetStore(t)
	fired := stubPreload(t)

	const total = 1000
	cloud := &fakeCloud{data: content(total)}
	rd := newTriggerReader("/single-request.mp4", total, 50, cloud)

	rc, err := rd.RangeRead(context.Background(), http_range.Range{Start: 0, Length: -1})
	if err != nil {
		t.Fatalf("RangeRead: %v", err)
	}
	defer rc.Close()
	if !rd.armed.Load() {
		t.Fatal("fired at offset 0 despite a 50% trigger")
	}
	if _, err := io.ReadAll(rc); err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	waitFired(t, fired, "/single-request.mp4")
}

// A player that seeks forward in chunks crosses the threshold on the range
// start alone, before any byte is read.
func TestTriggerFiresOnRangeStart(t *testing.T) {
	resetStore(t)
	fired := stubPreload(t)

	const total = 1000
	cloud := &fakeCloud{data: content(total)}
	rd := newTriggerReader("/chunked.mp4", total, 50, cloud)

	rc, err := rd.RangeRead(context.Background(), http_range.Range{Start: 600, Length: 100})
	if err != nil {
		t.Fatalf("RangeRead: %v", err)
	}
	defer rc.Close()
	waitFired(t, fired, "/chunked.mp4")
}

func TestTriggerHoldsBelowThreshold(t *testing.T) {
	resetStore(t)
	stubPreload(t)

	const total = 1000
	cloud := &fakeCloud{data: content(total)}
	rd := newTriggerReader("/early.mp4", total, 50, cloud)

	rc, err := rd.RangeRead(context.Background(), http_range.Range{Start: 0, Length: 100})
	if err != nil {
		t.Fatalf("RangeRead: %v", err)
	}
	defer rc.Close()
	if _, err := io.ReadAll(rc); err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !rd.armed.Load() {
		t.Fatal("prefetch fired at 10% with a 50% trigger")
	}
}

func TestTriggerZeroFiresImmediately(t *testing.T) {
	resetStore(t)
	fired := stubPreload(t)

	const total = 1000
	cloud := &fakeCloud{data: content(total)}
	rd := newTriggerReader("/eager.mp4", total, 0, cloud)

	rc, err := rd.RangeRead(context.Background(), http_range.Range{Start: 0, Length: -1})
	if err != nil {
		t.Fatalf("RangeRead: %v", err)
	}
	defer rc.Close()
	waitFired(t, fired, "/eager.mp4")
}

func TestTriggerFiresOnceWhileArmed(t *testing.T) {
	resetStore(t)
	fired := stubPreload(t)

	const total = 1000
	cloud := &fakeCloud{data: content(total)}
	rd := newTriggerReader("/once.mp4", total, 0, cloud)

	for i := 0; i < 3; i++ {
		rc, err := rd.RangeRead(context.Background(), http_range.Range{Start: 0, Length: 100})
		if err != nil {
			t.Fatalf("RangeRead: %v", err)
		}
		if _, err := io.ReadAll(rc); err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		rc.Close()
	}
	waitFired(t, fired, "/once.mp4")
	select {
	case p := <-fired:
		t.Fatalf("prefetch fired more than once (%q)", p)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestTriggerRearmsAfterFailure(t *testing.T) {
	resetStore(t)
	fired := make(chan string, 4)
	prev := runPreload
	runPreload = func(_ context.Context, reqPath, _ string, _, _, _ int) error {
		fired <- reqPath
		return errEmptyHead
	}
	t.Cleanup(func() { runPreload = prev })

	const total = 1000
	cloud := &fakeCloud{data: content(total)}
	rd := newTriggerReader("/retry.mp4", total, 0, cloud)

	rc, err := rd.RangeRead(context.Background(), http_range.Range{Start: 0, Length: 10})
	if err != nil {
		t.Fatalf("RangeRead: %v", err)
	}
	rc.Close()
	waitFired(t, fired, "/retry.mp4")

	deadline := time.Now().Add(2 * time.Second)
	for !rd.armed.Load() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !rd.armed.Load() {
		t.Fatal("a failed prefetch must re-arm the trigger for a later retry")
	}
	if rd.retryAfter.Load() == 0 {
		t.Fatal("a failed prefetch must set a retry backoff")
	}
}

// ---- Wrap gating ----

func TestWrapOnlyTouchesPreloadableVideos(t *testing.T) {
	resetStore(t)
	get := authorizedPreloadRequest()
	on := &model.Link{URL: "http://example.invalid/x", PreloadSize: 1 << 20, Source: &model.Storage{}, DownloadPolicy: model.DownloadPolicy{StableContent: true}}
	video := &model.Object{ID: "ep01", Name: "ep01.mp4", Size: 1000, Modified: time.Now()}

	if got := Wrap(get, on, "/ep01.txt", &model.Object{Name: "ep01.txt", Size: 1000}, nil); got != on {
		t.Error("non-video should be returned unwrapped")
	}
	if got := Wrap(get, on, "/dir", &model.Object{Name: "dir.mp4", Size: 1000, IsFolder: true}, nil); got != on {
		t.Error("directory should be returned unwrapped")
	}
	if got := Wrap(get, on, "/empty.mp4", &model.Object{Name: "empty.mp4", Size: 0}, nil); got != on {
		t.Error("zero-size file should be returned unwrapped")
	}
	off := &model.Link{URL: "http://example.invalid/x"}
	if got := Wrap(get, off, "/ep01.mp4", video, nil); got != off {
		t.Error("PreloadSize=0 should be returned unwrapped")
	}
	head := httptest.NewRequest(http.MethodHead, "/x", nil)
	if got := Wrap(head, on, "/ep01.mp4", video, nil); got != on {
		t.Error("HEAD should be returned unwrapped")
	}
	for _, tc := range []struct {
		name   string
		size   int64
		stable bool
	}{
		{"transcode with the same length", video.Size, false},
		{"alternate length", video.Size + 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			link := &model.Link{
				URL: on.URL, Source: on.Source, PreloadSize: on.PreloadSize,
				ContentLength: tc.size, DownloadPolicy: model.DownloadPolicy{StableContent: tc.stable},
			}
			if got := Wrap(get, link, "/ep01.mp4", video, nil); got != link {
				t.Fatal("alternate representation must bypass episode preload")
			}
		})
	}

	wrapped := Wrap(get, on, "/ep01.mp4", video, nil)
	if wrapped == on {
		t.Fatal("preload-enabled video should be wrapped")
	}
	if wrapped.RangeReader == nil {
		t.Error("wrapped link must carry a RangeReader")
	}
	if wrapped.ContentLength != 1000 {
		t.Errorf("ContentLength=%d, want 1000", wrapped.ContentLength)
	}
}

// A cached head must survive being dropped from the store mid-playback: the
// reader holds its own reference to the bytes.
func TestWrapHitSurvivesDrop(t *testing.T) {
	resetStore(t)
	const total = 1000
	full := content(total)
	get := authorizedPreloadRequest()
	on := &model.Link{URL: "http://example.invalid/x", PreloadSize: 200, PreloadTrigger: 99, Source: &model.Storage{}, DownloadPolicy: model.DownloadPolicy{StableContent: true}}
	video := &model.Object{ID: "ep02", Name: "ep02.mp4", Size: total, Modified: time.Now()}
	key, _ := preloadVariant(get.Context(), "/ep02.mp4", video, on, get.Header)
	put(key, &entry{head: full[:200], tailStart: total, total: total})
	wrapped := Wrap(get, on, "/ep02.mp4", video, nil)

	drop(key) // as the next episode gets cached
	if n, _ := snapshot(); n != 0 {
		t.Fatal("entry should be gone from the store")
	}

	rc, err := wrapped.RangeReader.RangeRead(context.Background(), http_range.Range{Start: 0, Length: 200})
	if err != nil {
		t.Fatalf("RangeRead: %v", err)
	}
	defer rc.Close()
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(got, full[:200]) {
		t.Error("in-flight reader lost its cached head after drop")
	}
}

// ---- duration mode ----

// durObj is a driver object that carries a runtime, like quark File does.
type durObj struct {
	*model.Object
	secs int
}

func (d durObj) Duration() int { return d.secs }

func TestResolveHeadBytes(t *testing.T) {
	const mb = 1 << 20
	// roughly EP34: 1138MB over a 45 minute episode
	plain := &model.Object{Name: "ep.mp4", Size: 1138 * mb}
	withDur := durObj{Object: plain, secs: 2700}

	cases := []struct {
		name        string
		obj         model.Obj
		headSize    int
		headSeconds int
		want        int64
	}{
		{"size mode ignores duration", withDur, 32 * mb, 0, 32 * mb},
		{"no duration metadata falls back", plain, 32 * mb, 600, 32 * mb},
		{"zero duration falls back", durObj{Object: plain, secs: 0}, 32 * mb, 600, 32 * mb},
		{"zero size falls back", durObj{Object: &model.Object{Name: "e.mp4"}, secs: 2700}, 32 * mb, 600, 32 * mb},
		// 1138MB / 2700s * 600s
		{"ten minutes of a 45 minute episode", withDur, 32 * mb, 600, 1138 * mb / 2700 * 600},
		// asking for more time than the file runs clamps to the file; kept small
		// enough that the store cap is not what does the clamping
		{
			"duration longer than the file clamps to size",
			durObj{Object: &model.Object{Name: "short.mp4", Size: 100 * mb}, secs: 2700},
			32 * mb, 3600, 100 * mb,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := resolveHeadBytes(c.obj, c.headSize, c.headSeconds); got != c.want {
				t.Errorf("resolveHeadBytes = %d (%dMB), want %d (%dMB)", got, got>>20, c.want, c.want>>20)
			}
		})
	}
}

// op.List wraps every object of a driver that is not a Getter, so the duration
// lookup has to see through *model.ObjWrapName.
func TestResolveHeadBytesSeesThroughWrapper(t *testing.T) {
	const mb = 1 << 20
	inner := durObj{Object: &model.Object{Name: "ep.mp4", Size: 1138 * mb}, secs: 2700}
	wrapped := model.WrapObjName(inner)

	if _, ok := wrapped.(model.Duration); ok {
		t.Fatal("precondition failed: wrapper should not expose Duration directly")
	}
	want := int64(1138 * mb / 2700 * 600)
	if got := resolveHeadBytes(wrapped, 32*mb, 600); got != want {
		t.Errorf("wrapped object resolved to %dMB, want %dMB", got>>20, want>>20)
	}
}

func TestResolveHeadBytesCapsAtHalfTheStore(t *testing.T) {
	const mb = 1 << 20
	restore := maxTotalBytes
	maxTotalBytes = 512 * mb
	defer func() { maxTotalBytes = restore }()

	// a 10GB file: 10 minutes of it would be ~370MB, but 40 minutes would blow
	// past the cap and leave no room for the outgoing episode
	huge := durObj{Object: &model.Object{Name: "big.mkv", Size: 10000 * mb}, secs: 2700}
	got := resolveHeadBytes(huge, 32*mb, 2400)
	if want := int64(256 * mb); got != want {
		t.Errorf("capped size = %dMB, want %dMB", got>>20, want>>20)
	}
}

func authorizedPreloadRequest() *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/x", nil)
	return r.WithContext(context.WithValue(r.Context(), conf.UserKey, &model.User{ID: 1, Role: model.ADMIN}))
}
