package integration

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/net"
)

func TestWebDAVDownloadRangeReuse(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	net.InitDownloadCache(4*episodeSize, time.Minute)
	t.Cleanup(func() {
		net.ClearDownloadCache()
		net.InitDownloadCache(0, 0)
	})

	content := func(offset int) []byte {
		data := make([]byte, episodeSize)
		for i := range data {
			data[i] = byte((i + offset) % 251)
		}
		return data
	}
	original, alternate, updated := content(0), content(1), content(2)
	var mu sync.Mutex
	var originRequests []string
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		version := r.URL.Query().Get("version")
		variant := r.Header.Get("X-Media-Variant")
		body := original
		switch {
		case version == "101":
			body = updated
		case variant == "alternate":
			body = alternate
		}
		mu.Lock()
		originRequests = append(originRequests, version+"/"+variant+" "+r.Header.Get("Range"))
		mu.Unlock()
		http.ServeContent(w, r, r.URL.Path, time.Time{}, bytes.NewReader(body))
	}))
	defer origin.Close()

	const name = "movie.mp4"
	var version atomic.Int64
	version.Store(100)
	storage := &testStorage{
		list: func() []model.Obj {
			return []model.Obj{&model.Object{
				Name: name, ID: "movie-id", Size: episodeSize, Modified: time.Unix(version.Load(), 0),
			}}
		},
		link: func(file model.Obj, _ model.LinkArgs) *model.Link {
			// Keep signed URLs cached across requests; updated metadata must
			// invalidate the old link before the byte cache can be consulted.
			ttl := time.Minute
			return &model.Link{
				URL:        fmt.Sprintf("%s/%s?version=%d", origin.URL, file.GetName(), file.ModTime().Unix()),
				Expiration: &ttl, Concurrency: 2, PartSize: preloadPartSize,
				DownloadPolicy: model.DownloadPolicy{StableContent: true},
			}
		},
	}
	h, mount := mountWebDAV(t, ctx, storage, true)
	path := mount + "/" + name
	first := &model.User{ID: 1, Role: model.ADMIN, BasePath: "/"}
	second := &model.User{ID: 2, Role: model.ADMIN, BasePath: "/"}
	mainHeader := http.Header{"X-Media-Variant": {"main"}}
	alternateHeader := http.Header{"X-Media-Variant": {"alternate"}}

	playRange(t, ctx, h, path, first, mainHeader, 0, 63, original)
	playRange(t, ctx, h, path, first, mainHeader, 0, 63, original)
	playRange(t, ctx, h, path, first, mainHeader, 32, 95, original)
	playRange(t, ctx, h, path, second, mainHeader, 0, 63, original)
	playRange(t, ctx, h, path, first, alternateHeader, 0, 63, alternate)
	version.Store(101) // same file ID and length, newly modified contents
	playRange(t, ctx, h, path, first, mainHeader, 0, 63, updated)
	playRange(t, ctx, h, path, first, mainHeader, 0, 63, updated)

	mu.Lock()
	defer mu.Unlock()
	want := []string{
		"100/main bytes=0-63",      // first read; same range is reused
		"100/main bytes=64-95",     // only the uncovered suffix
		"100/main bytes=0-63",      // second user has its own cache scope
		"100/alternate bytes=0-63", // distinct forwarded representation
		"101/main bytes=0-63",      // replacement contents, now reusable
	}
	if !slices.Equal(originRequests, want) {
		t.Fatalf("origin requests = %v, want %v", originRequests, want)
	}
}
