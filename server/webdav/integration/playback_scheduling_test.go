package integration

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/net"
)

func TestNativeProxyGuidedPreload(t *testing.T) {
	for _, tc := range []struct {
		name        string
		unsegmented bool
		release     string
	}{
		{name: "balanced", release: "heartbeat"},
		{name: "promoted", release: "playback"},
		{name: "stopped", unsegmented: true, release: "stop"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			limitPromotionOrigins(t, 1)
			data := bytes.Repeat([]byte{1, 2, 3, 4}, episodeSize/4)
			firstSize, secondRange := preloadPartSize, "bytes=64-127"
			if tc.unsegmented {
				firstSize, secondRange = 2*preloadPartSize, "bytes=448-511"
			}
			prefetchHead, releaseHead, secondStarted, done := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/"+nextEpisode {
					switch r.Header.Get("Range") {
					case "bytes=0-" + strconv.Itoa(firstSize-1):
						w.Header().Set("Content-Range", "bytes 0-"+strconv.Itoa(firstSize-1)+"/512")
						w.Header().Set("Content-Length", strconv.Itoa(firstSize))
						w.WriteHeader(http.StatusPartialContent)
						_, _ = w.Write(data[:16])
						w.(http.Flusher).Flush()
						close(prefetchHead)
						select {
						case <-releaseHead:
							_, _ = w.Write(data[16:firstSize])
						case <-ctx.Done():
						}
						return
					case secondRange:
						close(secondStarted)
					}
				}
				http.ServeContent(w, r, r.URL.Path, time.Time{}, bytes.NewReader(data))
			}))
			defer func() { cancel(); origin.Close() }()
			storage := promotionStorage(origin.URL, done, preloadPartSize)
			baseLink := storage.link
			storage.link = func(f model.Obj, args model.LinkArgs) *model.Link {
				link := baseLink(f, args)
				link.DownloadPolicy.Adaptive = f.GetName() == currentEpisode
				if tc.unsegmented && f.GetName() == nextEpisode {
					link.Concurrency, link.PartSize = 0, 0
				}
				if tc.release == "playback" {
					link.PreloadTailSize = 0
				}
				return link
			}
			h, mount := mountWebDAV(t, ctx, storage, false)
			user := &model.User{ID: 45, Role: model.ADMIN, BasePath: "/"}
			token := net.StartPlaybackSession(user, strings.TrimPrefix(mount, "/dav")+"/"+currentEpisode, "mpvEx")
			defer net.StopPlaybackSession(user, token)
			header := make(http.Header)
			header.Set(net.PlaybackHeader, token)
			playRange(t, ctx, h, mount+"/"+currentEpisode, user, header, 0, episodeSize/2-1, data)
			waitPromotion(t, ctx, prefetchHead, "first speculative origin response")
			buffer := 2.0
			if sample, _ := net.PlaybackHeartbeat(user, token, net.PlaybackProgress{State: "playing", BufferGuided: true, BufferSeconds: &buffer}); sample.SchedulingMode != "protecting" {
				t.Fatalf("low buffer did not guard the driver between range requests: %+v", sample)
			}
			close(releaseHead)
			select {
			case <-secondStarted:
				t.Fatal("another speculative origin request started under buffer protection")
			case <-time.After(50 * time.Millisecond):
			}
			switch tc.release {
			case "heartbeat":
				buffer = 8
				net.PlaybackHeartbeat(user, token, net.PlaybackProgress{State: "playing", BufferGuided: true, BufferSeconds: &buffer})
			case "stop":
				net.StopPlaybackSession(user, token)
			case "playback":
				playRange(t, ctx, h, mount+"/"+nextEpisode, user, nil, 0, 2*preloadPartSize-1, data)
			}
			waitPromotion(t, ctx, secondStarted, "next origin request after recovery or promotion")
			waitPromotion(t, ctx, done, "prefetch releasing its link")
			if tc.release == "playback" {
				if sample, _ := net.PlaybackStats(user, token); sample.SchedulingMode != "protecting" {
					t.Fatal("promoting one task removed protection for all other prefetches")
				}
			}
		})
	}
}
