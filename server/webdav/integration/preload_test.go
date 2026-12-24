// Separate test binary: db.Init and op.RegisterDriver mutate process-wide state.
package integration

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/db"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
	"github.com/OpenListTeam/OpenList/v4/server/webdav"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

const (
	episodeSize     = 512
	currentEpisode  = "episode01.mp4"
	nextEpisode     = "episode02.mp4"
	preloadPartSize = 64
)

const testDriverName = "WebDAV integration test"

type testStorage struct {
	model.Storage
	driver.RootPath
	list    func() []model.Obj
	link    func(model.Obj, model.LinkArgs) *model.Link
	listErr error
}

func (*testStorage) Config() driver.Config {
	return driver.Config{Name: testDriverName, NoCache: true}
}
func (s *testStorage) GetAddition() driver.Additional { return &s.RootPath }
func (*testStorage) Init(context.Context) error       { return nil }
func (*testStorage) Drop(context.Context) error       { return nil }

func (s *testStorage) List(context.Context, model.Obj, model.ListArgs) ([]model.Obj, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	return s.list(), nil
}

func (s *testStorage) Link(_ context.Context, file model.Obj, args model.LinkArgs) (*model.Link, error) {
	return s.link(file, args), nil
}

func mountWebDAV(t *testing.T, ctx context.Context, storage *testStorage, proxyRange bool) (http.Handler, string) {
	t.Helper()
	prevConfig := conf.Conf
	conf.Conf = conf.DefaultConfig(t.TempDir())
	t.Cleanup(func() { conf.Conf = prevConfig })
	if err := os.MkdirAll(conf.Conf.TempDir, 0o700); err != nil {
		t.Fatal(err)
	}
	database, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	db.Init(database)
	t.Cleanup(db.Close)
	op.RegisterDriver(func() driver.Driver { return storage })
	mount := "/" + t.Name()
	id, err := op.CreateStorage(ctx, model.Storage{
		Driver: testDriverName, MountPath: mount, Addition: `{"root_folder_path":"/"}`,
		Proxy: model.Proxy{WebdavPolicy: "native_proxy", ProxyRange: proxyRange},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := op.DeleteStorageById(context.Background(), id); err != nil {
			t.Error(err)
		}
	})
	return &webdav.Handler{
		Prefix: "/dav", LockSystem: webdav.NewMemLS(),
		Logger: func(_ *http.Request, err error) { t.Log(err) },
	}, "/dav" + mount
}

func playRange(t *testing.T, ctx context.Context, h http.Handler, path string, user *model.User, header http.Header, start, end int, body []byte) {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, path, nil)
	r = r.WithContext(context.WithValue(ctx, conf.UserKey, user))
	if header != nil {
		r.Header = header.Clone()
	}
	r.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	wantRange := fmt.Sprintf("bytes %d-%d/%d", start, end, len(body))
	if got := w.Header().Get("Content-Range"); w.Code != http.StatusPartialContent || got != wantRange {
		t.Fatalf("%s: status=%d Content-Range=%q, want 206 %q", path, w.Code, got, wantRange)
	}
	if !bytes.Equal(w.Body.Bytes(), body[start:end+1]) {
		t.Fatalf("%s: wrong bytes for %s", path, wantRange)
	}
}

func TestNativeProxyNextEpisodePreloadHit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	current, next := make([]byte, episodeSize), make([]byte, episodeSize)
	for i := range current {
		current[i], next[i] = byte(i%251), byte((i+1)%251)
	}

	var mu sync.Mutex
	var secondPartStarted sync.Once
	var nextRanges []string
	secondPart := make(chan struct{})
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := current
		switch r.URL.Path {
		case "/" + currentEpisode:
		case "/" + nextEpisode:
			body = next
			rng := r.Header.Get("Range")
			mu.Lock()
			nextRanges = append(nextRanges, rng)
			if rng == "bytes=64-127" {
				secondPartStarted.Do(func() { close(secondPart) })
			}
			mu.Unlock()

			if rng == "bytes=0-63" {
				// Start the response, but withhold its body until the downloader
				// has opened the other part concurrently.
				w.Header().Set("Content-Range", "bytes 0-63/512")
				w.Header().Set("Content-Length", "64")
				w.WriteHeader(http.StatusPartialContent)
				w.(http.Flusher).Flush()
				select {
				case <-secondPart:
					_, _ = w.Write(body[:preloadPartSize])
				case <-ctx.Done():
					t.Error("second preload range did not start while the first was open")
				}
				return
			}
		default:
			http.NotFound(w, r)
			return
		}
		http.ServeContent(w, r, r.URL.Path, time.Time{}, bytes.NewReader(body))
	}))
	defer origin.Close()

	prefetchDone := make(chan struct{})
	storage := &testStorage{
		list: func() []model.Obj {
			return []model.Obj{
				&model.Object{Name: currentEpisode, ID: currentEpisode, Size: episodeSize, Modified: time.Unix(100, 0)},
				&model.Object{Name: nextEpisode, ID: nextEpisode, Size: episodeSize, Modified: time.Unix(100, 0)},
			}
		},
		link: func(file model.Obj, args model.LinkArgs) *model.Link {
			link := &model.Link{
				URL: origin.URL + "/" + file.GetName(), Concurrency: 2, PartSize: preloadPartSize,
				DownloadPolicy: model.DownloadPolicy{StableContent: true},
				PreloadSize:    2 * preloadPartSize, PreloadTrigger: 50,
			}
			if file.GetName() == nextEpisode && args.Header.Get("Range") == "" {
				// The background fetch closes its link after publishing to the cache.
				link.SyncClosers.Add(utils.CloseFunc(func() error {
					close(prefetchDone)
					return nil
				}))
				link.RequireReference = true
			}
			return link
		},
	}
	h, mount := mountWebDAV(t, ctx, storage, false)
	user := &model.User{ID: 1, Role: model.ADMIN, BasePath: "/"}
	requestRange := func(episode string, start, end int, body []byte) {
		t.Helper()
		playRange(t, ctx, h, mount+"/"+episode, user, nil, start, end, body)
	}
	assertNextRanges := func(want ...string) {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		if !slices.Equal(nextRanges, want) {
			t.Fatalf("next episode upstream ranges = %v, want %v", nextRanges, want)
		}
	}

	requestRange(currentEpisode, 0, episodeSize/2-1, current)
	select {
	case <-prefetchDone:
	case <-ctx.Done():
		t.Fatal("playing the current episode to 50% did not complete prefetch")
	}
	assertNextRanges("bytes=0-63", "bytes=64-127")

	requestRange(nextEpisode, 0, 127, next)
	assertNextRanges("bytes=0-63", "bytes=64-127")

	// A range spanning the boundary still fetches the uncached bytes.
	requestRange(nextEpisode, 96, 159, next)
	assertNextRanges("bytes=0-63", "bytes=64-127", "bytes=128-159")

	otherUser := &model.User{ID: 2, Role: model.ADMIN, BasePath: "/"}
	playRange(t, ctx, h, mount+"/"+nextEpisode, otherUser, nil, 0, 63, next)
	assertNextRanges("bytes=0-63", "bytes=64-127", "bytes=128-159", "bytes=0-63")
}
