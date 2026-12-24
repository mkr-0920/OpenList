package common

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	olnet "github.com/OpenListTeam/OpenList/v4/internal/net"
)

func TestProxyPlaybackPolicyAndRefresh(t *testing.T) {
	before, types := conf.Conf, conf.SlicesMap
	conf.Conf = conf.DefaultConfig(t.TempDir())
	conf.SlicesMap = map[string][]string{conf.VideoTypes: {"mkv"}}
	t.Cleanup(func() { conf.Conf, conf.SlicesMap = before, types })

	data := bytes.Repeat([]byte("episode."), 128)
	var refreshed atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/expired" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "fresh" || r.Header.Get("X-Player") != "test" {
			t.Error("request credentials leaked or refreshed headers lost")
		}
		var found bool
		for _, s := range olnet.DownloadSnapshots() {
			if s.Driver == "Quark" && s.Priority == "playback" && s.Adaptive && s.Max == 4 && s.Active > 0 {
				found = true
			}
		}
		if !found {
			t.Error("live playback did not receive its storage policy")
		}
		http.ServeContent(w, r, "test.mkv", time.Time{}, bytes.NewReader(data))
	}))
	defer origin.Close()
	settings := driver.DownloadSettings{DownloadMode: "adaptive", DownloadMax: "4"}
	link := &model.Link{
		URL: origin.URL + "/expired", Header: http.Header{"Cookie": {"old"}},
		Concurrency: 3, PartSize: 64, DownloadPolicy: settings.Policy("Quark", 32),
		Refresh: func(ctx context.Context, url string, code int) (string, http.Header, error) {
			refreshed.Add(1)
			if url != origin.URL+"/expired" || code != 403 {
				t.Error("unexpected refresh request")
			}
			return origin.URL + "/fresh", http.Header{"Cookie": {"fresh"}}, nil
		},
	}
	r := httptest.NewRequest("GET", "/dav/test.mkv", nil)
	r.Header.Set("Range", "bytes=19-810")
	r.Header.Set("Authorization", "client credential")
	r.Header.Set("X-Player", "test")
	w := httptest.NewRecorder()
	clone := link.Clone()
	defer clone.Close()
	if err := Proxy(w, r, clone, &model.Object{Name: "test.mkv", Size: int64(len(data))}); err != nil {
		t.Fatal(err)
	}
	if w.Code != 206 || !bytes.Equal(w.Body.Bytes(), data[19:811]) || refreshed.Load() != 1 {
		t.Fatalf("status=%d length=%d refreshes=%d", w.Code, w.Body.Len(), refreshed.Load())
	}
}
