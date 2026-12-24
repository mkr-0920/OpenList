package integration

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/net"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
)

func promotionStorage(url string, prefetchDone chan struct{}, tailSize int) *testStorage {
	return &testStorage{
		list: func() []model.Obj {
			return []model.Obj{
				&model.Object{Name: currentEpisode, ID: currentEpisode, Size: episodeSize, Modified: time.Unix(100, 0)},
				&model.Object{Name: nextEpisode, ID: nextEpisode, Size: episodeSize, Modified: time.Unix(100, 0)},
			}
		},
		link: func(file model.Obj, args model.LinkArgs) *model.Link {
			link := &model.Link{
				URL: url + "/" + file.GetName(), Concurrency: 2, PartSize: preloadPartSize,
				DownloadPolicy: model.DownloadPolicy{StableContent: true, Driver: testDriverName},
				PreloadSize:    2 * preloadPartSize, PreloadTrigger: 50, PreloadTailSize: tailSize,
			}
			if file.GetName() == nextEpisode && args.Header.Get("Range") == "" {
				link.RequireReference = true
				link.SyncClosers.Add(utils.CloseFunc(func() error { close(prefetchDone); return nil }))
			}
			return link
		},
	}
}

func limitPromotionOrigins(t *testing.T, limit uint32) {
	t.Helper()
	previous := net.DefaultConcurrencyLimit
	net.DefaultConcurrencyLimit = &net.ConcurrencyLimit{Limit: limit}
	t.Cleanup(func() { net.DefaultConcurrencyLimit = previous })
}

func waitPromotion(t *testing.T, ctx context.Context, signal <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-signal:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for %s", what)
	}
}

type bodyObserver struct {
	*httptest.ResponseRecorder
	first chan []byte
	once  sync.Once
}

func (w *bodyObserver) Write(p []byte) (int, error) {
	w.once.Do(func() { w.first <- bytes.Clone(p) })
	return w.ResponseRecorder.Write(p)
}

func TestNativeProxyPromotesInFlightPreload(t *testing.T) {
	limitPromotionOrigins(t, 2) // a background transfer cannot use the second slot
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	data := make([]byte, episodeSize)
	for i := range data {
		data[i] = byte(i % 251)
	}
	firstPrefix, secondPart, finishHead := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var firstOnce, secondOnce sync.Once
	var mu sync.Mutex
	var ranges []string
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/"+nextEpisode {
			rng := r.Header.Get("Range")
			mu.Lock()
			ranges = append(ranges, rng)
			mu.Unlock()
			switch rng {
			case "bytes=0-63":
				w.Header().Set("Content-Range", "bytes 0-63/512")
				w.Header().Set("Content-Length", "64")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(data[:16])
				w.(http.Flusher).Flush()
				firstOnce.Do(func() { close(firstPrefix) })
				select {
				case <-finishHead:
					_, _ = w.Write(data[16:64])
				case <-ctx.Done():
				}
				return
			case "bytes=64-127":
				secondOnce.Do(func() { close(secondPart) })
			}
		}
		http.ServeContent(w, r, r.URL.Path, time.Time{}, bytes.NewReader(data))
	}))
	defer origin.Close()
	prefetchDone := make(chan struct{})
	h, mount := mountWebDAV(t, ctx, promotionStorage(origin.URL, prefetchDone, 0), false)
	user := &model.User{ID: 1, Role: model.ADMIN, BasePath: "/"}
	currentToken := net.StartPlaybackSession(user, strings.TrimPrefix(mount, "/dav")+"/"+currentEpisode, "mpvEx")
	nextToken := net.StartPlaybackSession(user, strings.TrimPrefix(mount, "/dav")+"/"+nextEpisode, "mpvEx")
	defer net.StopPlaybackSession(user, currentToken)
	defer net.StopPlaybackSession(user, nextToken)
	header := make(http.Header)
	header.Set(net.PlaybackHeader, currentToken)
	playRange(t, ctx, h, mount+"/"+currentEpisode, user, header, 0, episodeSize/2-1, data)
	waitPromotion(t, ctx, firstPrefix, "the partially buffered next episode")
	select {
	case <-secondPart:
		t.Fatal("background preload took the playback slot")
	default:
	}

	req := httptest.NewRequest(http.MethodGet, mount+"/"+nextEpisode, nil)
	req.Header.Set("Range", "bytes=0-159")
	req.Header.Set(net.PlaybackHeader, nextToken)
	req = req.WithContext(context.WithValue(ctx, conf.UserKey, user))
	w := &bodyObserver{ResponseRecorder: httptest.NewRecorder(), first: make(chan []byte, 1)}
	played := make(chan struct{})
	go func() { defer close(played); h.ServeHTTP(w, req) }()
	select {
	case got := <-w.first:
		if !bytes.Equal(got, data[:16]) {
			t.Fatalf("first delivered bytes = %v, want the buffered prefix", got)
		}
	case <-ctx.Done():
		t.Fatal("playback did not stream the prefix before the preload finished")
	}
	waitPromotion(t, ctx, secondPart, "the promoted preload taking the playback slot")
	close(finishHead)
	waitPromotion(t, ctx, played, "playback through the preload boundary")
	waitPromotion(t, ctx, prefetchDone, "prefetch release")
	if w.Code != http.StatusPartialContent || !bytes.Equal(w.Body.Bytes(), data[:160]) {
		t.Fatalf("status=%d body length=%d, want 206 with 160 correct bytes", w.Code, w.Body.Len())
	}
	current, _ := net.PlaybackStats(user, currentToken)
	next, _ := net.PlaybackStats(user, nextToken)
	if current.Bytes != episodeSize/2 || next.Bytes != 160-2*preloadPartSize {
		t.Fatalf("session origin bytes current=%d next=%d, want %d and %d (neither includes promoted preload)",
			current.Bytes, next.Bytes, episodeSize/2, 160-2*preloadPartSize)
	}
	mu.Lock()
	defer mu.Unlock()
	if want := []string{"bytes=0-63", "bytes=64-127", "bytes=128-159"}; !slices.Equal(ranges, want) {
		t.Fatalf("origin ranges = %v, want %v", ranges, want)
	}
}

func TestNativeProxyTailSeekDoesNotWaitForSpeculativeHead(t *testing.T) {
	limitPromotionOrigins(t, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	data := bytes.Repeat([]byte{1, 2, 3, 4}, episodeSize/4)
	headStarted, headCanceled, prefetchDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var mu sync.Mutex
	var ranges []string
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/"+nextEpisode {
			rng := r.Header.Get("Range")
			mu.Lock()
			ranges = append(ranges, rng)
			mu.Unlock()
			if rng == "bytes=0-63" {
				w.Header().Set("Content-Range", "bytes 0-63/512")
				w.Header().Set("Content-Length", "64")
				w.WriteHeader(http.StatusPartialContent)
				w.(http.Flusher).Flush()
				close(headStarted)
				select {
				case <-r.Context().Done():
					close(headCanceled)
				case <-ctx.Done():
				}
				return
			}
		}
		http.ServeContent(w, r, r.URL.Path, time.Time{}, bytes.NewReader(data))
	}))
	defer origin.Close()
	h, mount := mountWebDAV(t, ctx, promotionStorage(origin.URL, prefetchDone, 64), false)
	user := &model.User{ID: 1, Role: model.ADMIN, BasePath: "/"}
	playRange(t, ctx, h, mount+"/"+currentEpisode, user, nil, 0, episodeSize/2-1, data)
	waitPromotion(t, ctx, headStarted, "the speculative head taking the only slot")
	playRange(t, ctx, h, mount+"/"+nextEpisode, user, nil, 480, 511, data)
	waitPromotion(t, ctx, headCanceled, "upstream speculative head cancellation")
	waitPromotion(t, ctx, prefetchDone, "prefetch release")
	mu.Lock()
	defer mu.Unlock()
	if want := []string{"bytes=0-63", "bytes=480-511"}; !slices.Equal(ranges, want) {
		t.Fatalf("origin ranges = %v, want %v", ranges, want)
	}
}

func TestNativeProxySkippingEpisodeReleasesOnlyOriginSlot(t *testing.T) {
	limitPromotionOrigins(t, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	const skippedTo = "episode03.mp4"
	data := bytes.Repeat([]byte{1, 2, 3, 4}, episodeSize/4)
	started, canceled, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/"+nextEpisode && r.Header.Get("Range") == "bytes=0-63" {
			w.Header().Set("Content-Range", "bytes 0-63/512")
			w.Header().Set("Content-Length", "64")
			w.WriteHeader(http.StatusPartialContent)
			w.(http.Flusher).Flush()
			close(started)
			select {
			case <-r.Context().Done():
				close(canceled)
			case <-ctx.Done():
			}
			return
		}
		http.ServeContent(w, r, r.URL.Path, time.Time{}, bytes.NewReader(data))
	}))
	defer origin.Close()
	storage := promotionStorage(origin.URL, done, 0)
	later := &model.Object{Name: skippedTo, ID: skippedTo, Size: episodeSize, Modified: time.Unix(100, 0)}
	list := storage.list
	storage.list = func() []model.Obj { return append(list(), later) }
	h, mount := mountWebDAV(t, ctx, storage, false)
	user := &model.User{ID: 1, Role: model.ADMIN, BasePath: "/"}
	playRange(t, ctx, h, mount+"/"+currentEpisode, user, nil, 0, episodeSize/2-1, data)
	waitPromotion(t, ctx, started, "obsolete prefetch taking the only slot")

	probeCtx, stopProbe := context.WithCancel(ctx)
	probe := httptest.NewRequest(http.MethodGet, mount+"/"+skippedTo, nil)
	probe.Header.Set("Range", "bytes=0-1")
	probe = probe.WithContext(context.WithValue(probeCtx, conf.UserKey, user))
	probeDone := make(chan struct{})
	go func() { defer close(probeDone); h.ServeHTTP(httptest.NewRecorder(), probe) }()
	// A real origin cannot be reached by a short probe while the sole slot
	// remains occupied. Let the probe queue without taking the slot away.
	select {
	case <-probeDone:
		t.Fatal("a short probe displaced the speculative prefetch")
	case <-canceled:
		t.Fatal("a short probe canceled the speculative prefetch")
	case <-time.After(30 * time.Millisecond):
	}
	stopProbe()
	waitPromotion(t, ctx, probeDone, "short probe cancellation")

	playRange(t, ctx, h, mount+"/"+skippedTo, user, nil, 0, episodeSize-1, data)
	waitPromotion(t, ctx, canceled, "obsolete origin response cancellation")
	waitPromotion(t, ctx, done, "obsolete prefetch link release")
}
