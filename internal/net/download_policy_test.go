package net

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"
)

func TestAdaptivePlaybackResumesOnlyMissingBytes(t *testing.T) {
	previous := conf.Conf
	conf.Conf = conf.DefaultConfig(t.TempDir())
	t.Cleanup(func() { conf.Conf = previous })
	data := make([]byte, 6<<20+17)
	for i := range data {
		data[i] = byte(i % 251)
	}
	var resumed atomic.Bool
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Range") {
		case "bytes=13-1048588":
			w.Header().Set("Content-Range", "bytes 13-1048588/6291473")
			w.Header().Set("Content-Length", "1048576")
			w.WriteHeader(206)
			_, _ = w.Write(data[13:1024])
			return
		case "bytes=1024-1048588":
			resumed.Store(true)
		}
		http.ServeContent(w, r, "movie.mkv", time.Time{}, bytes.NewReader(data))
	}))
	defer s.Close()
	d := NewDownloader()
	d.Adaptive, d.Concurrency, d.MaxConcurrency, d.PartSize = true, 3, 5, 2<<20
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	reader, err := d.Download(WithDownloadPriority(ctx, "playback"), &HttpRequestParams{
		URL: s.URL, Size: int64(len(data)), Range: http_range.Range{Start: 13, Length: -1},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	result, err := io.ReadAll(reader)
	if err != nil || !resumed.Load() || !bytes.Equal(result, data[13:]) {
		t.Fatalf("resume=%v size=%d err=%v", resumed.Load(), len(result), err)
	}
}

func TestLaterPartHasFiniteRetryBudget(t *testing.T) {
	for _, tc := range []struct{ status, count int }{{401, 1}, {403, 1}, {404, 1}, {416, 1}, {429, 3}, {503, 3}} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			var attempts atomic.Int32
			d := NewDownloader()
			d.PartSize, d.PartBodyMaxRetries = 4, 2
			d.HttpClient = func(_ context.Context, p *HttpRequestParams) (*http.Response, error) {
				if p.Range.Start == 0 {
					return &http.Response{StatusCode: 206, Header: http.Header{"Content-Range": {"bytes 0-3/8"}}, ContentLength: 4, Body: io.NopCloser(bytes.NewReader([]byte("abcd")))}, nil
				}
				attempts.Add(1)
				return &http.Response{StatusCode: tc.status, Header: http.Header{"Retry-After": {"0"}}, Body: http.NoBody}, nil
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			rc, err := d.Download(ctx, &HttpRequestParams{Size: 8, Range: http_range.Range{Length: 8}})
			if err != nil {
				t.Fatal(err)
			}
			defer rc.Close()
			_, err = io.ReadAll(rc)
			if !errors.Is(err, HttpStatusCodeError(tc.status)) || int(attempts.Load()) != tc.count {
				t.Fatalf("attempts=%d err=%v", attempts.Load(), err)
			}
		})
	}
}

func TestAdaptiveProbeAndThrottle(t *testing.T) {
	now := time.Now()
	c := concurrencyControl{min: 2, max: 6, target: 4, sampleAt: now}
	sample := func(bytes int64) int {
		now = now.Add(time.Second)
		c.bytes = bytes
		c.observe(now, 50*time.Millisecond)
		return c.target
	}
	if sample(100) != 5 || sample(102) != 4 {
		t.Fatal("unproductive increase was not rolled back")
	}
	c.throttle(now.Add(3*time.Second), now.Add(4*time.Second))
	if c.target != 2 {
		t.Fatal("throttle did not halve concurrency")
	}
	now = now.Add(5 * time.Second)
	if sample(100) != 3 {
		t.Fatal("concurrency did not recover")
	}
	if delay, ok := parseRetryAfter("7", now); !ok || delay != 7*time.Second {
		t.Fatal("Retry-After not honored")
	}
}

func TestPreloadYieldsAndCancels(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	p := registerDownloadProvider("Quark", priorityPlayback)
	defer unregisterDownloadProvider("Quark", priorityPlayback, p)
	if !p.startPreload() || p.startPreload() {
		t.Fatal("playback must cap background activity")
	}
	cancel()
	if !errors.Is(p.waitPreload(ctx), context.Canceled) {
		t.Fatal("cancelled wait did not return")
	}
	p.finishPreload()
	limit := &ConcurrencyLimit{Limit: 2}
	if err := limit.acquire(context.Background(), priorityPreload); err != nil {
		t.Fatal(err)
	}
	defer limit.Release()
	if err := limit.acquire(context.Background(), priorityPlayback); err != nil {
		t.Fatal(err)
	}
	defer limit.Release()
}
