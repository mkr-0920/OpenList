package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/net"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/server"
	"github.com/OpenListTeam/OpenList/v4/server/common"
	"github.com/gin-gonic/gin"
)

func TestWebDAVPlaybackSessions(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	net.InitDownloadCache(4*episodeSize, time.Minute)
	t.Cleanup(func() {
		net.ClearDownloadCache()
		net.InitDownloadCache(0, 0)
	})

	const plainName, protectedName = "plain.mp4", "protected.mp4"
	payload := bytes.Repeat([]byte{1, 2, 3, 4}, episodeSize/4)
	firstOrigin, finishOrigin := make(chan struct{}), make(chan struct{})
	var firstRangeCalls atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(net.PlaybackHeader) != "" {
			t.Error("playback association reached origin")
		}
		if r.URL.Path == "/"+currentEpisode && r.Header.Get("Range") == "bytes=0-63" {
			switch firstRangeCalls.Add(1) {
			case 1:
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			case 2:
				close(firstOrigin)
				select {
				case <-finishOrigin:
				case <-r.Context().Done():
					return
				}
			}
		}
		http.ServeContent(w, r, r.URL.Path, time.Time{}, bytes.NewReader(payload))
	}))
	defer func() {
		cancel()
		origin.Close()
	}()
	storage := &testStorage{
		list: func() []model.Obj {
			var files []model.Obj
			for _, name := range []string{currentEpisode, nextEpisode, plainName, protectedName} {
				files = append(files, &model.Object{Name: name, ID: name, Size: episodeSize, Modified: time.Unix(100, 0)})
			}
			return files
		},
		link: func(file model.Obj, args model.LinkArgs) *model.Link {
			if args.Header.Get(net.PlaybackHeader) != "" {
				t.Error("playback association reached driver")
			}
			link := &model.Link{URL: origin.URL + "/" + file.GetName()}
			if file.GetName() != plainName {
				link.Concurrency, link.PartSize = 2, preloadPartSize
				link.DownloadPolicy = model.DownloadPolicy{StableContent: true, Adaptive: true, Driver: testDriverName}
			}
			return link
		},
	}
	_, mount := mountWebDAV(t, ctx, storage, true)
	root := strings.TrimPrefix(mount, "/dav")
	if err := op.CreateMeta(&model.Meta{Path: root + "/" + protectedName, Password: "private-meta"}); err != nil {
		t.Fatal(err)
	}
	// Exercise the actual router, JWT middleware and WebDAV Basic Auth. A
	// local index keeps this test independent of a frontend download/build.
	prevURL, prevSecret := conf.URL, common.SecretKey
	conf.URL = &url.URL{Path: "/openlist"}
	conf.Conf.DistDir = t.TempDir()
	if err := os.WriteFile(filepath.Join(conf.Conf.DistDir, "index.html"), []byte("<html></html>"), 0o600); err != nil {
		t.Fatal(err)
	}
	conf.SendStoragesLoadedSignal()
	t.Cleanup(func() {
		conf.ResetStoragesLoadSignal()
		conf.URL, common.SecretKey = prevURL, prevSecret
	})
	router := gin.New()
	server.Init(router)
	addUser := func(name string, role int, permission int32) (*model.User, string) {
		t.Helper()
		user := (&model.User{Username: name, Role: role, BasePath: root, Permission: permission}).SetPassword("dav-test-password")
		if err := op.CreateUser(user); err != nil {
			t.Fatal(err)
		}
		token, err := common.GenerateToken(user)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = common.InvalidateToken(token)
			_ = op.DelUserCache(name)
		})
		return user, token
	}
	first, firstAuth := addUser("playback-first", model.GENERAL, 1<<8)
	second, secondAuth := addUser("playback-second", model.GENERAL, 1<<8)
	_, adminAuth := addUser("playback-admin", model.ADMIN, 1<<8)
	_, noWebDAV := addUser("playback-no-dav", model.GENERAL, 0)
	_, guestAuth := addUser("playback-guest", model.GUEST, 0)

	api := func(method, endpoint, auth, data string, wantCode int) json.RawMessage {
		t.Helper()
		r := httptest.NewRequestWithContext(ctx, method, "/openlist/api/"+endpoint, strings.NewReader(data))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", auth)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		var response common.Resp[json.RawMessage]
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || w.Code != 200 || response.Code != wantCode {
			t.Fatalf("%s %s: HTTP %d, API %d (%v): %s", method, endpoint, w.Code, response.Code, err, w.Body)
		}
		return response.Data
	}
	if data := api(http.MethodGet, "playback/capabilities", firstAuth, "", 200); string(data) != `{"buffer_guided_scheduling":true,"version":1}` {
		t.Fatalf("unexpected capabilities: %s", data)
	}
	api(http.MethodGet, "playback/capabilities", "", "", 401)
	api(http.MethodGet, "playback/capabilities", guestAuth, "", 403)
	api(http.MethodGet, "admin/playback/sessions", "", "", 401)
	api(http.MethodPost, "playback/start", noWebDAV, `{"path":"/episode01.mp4","client":"mpvEx"}`, 403)
	api(http.MethodPost, "playback/start", firstAuth, `{"path":"/protected.mp4","client":"mpvEx"}`, 403)
	api(http.MethodPost, "playback/start", firstAuth, `{"path":"/","client":"mpvEx"}`, 404)
	api(http.MethodPost, "playback/start", firstAuth, `{"path":"episode01.mp4","client":"mpvEx"}`, 400)
	api(http.MethodPost, "playback/start", firstAuth, `{"path":"/episode01.mp4","client":"player\n"}`, 400)

	start := func(path, client string) string {
		t.Helper()
		args, _ := json.Marshal(map[string]string{"path": path, "client": client})
		var response struct {
			SessionID string `json:"session_id"`
			Heartbeat int    `json:"heartbeat_seconds"`
		}
		data := api(http.MethodPost, "playback/start", firstAuth, string(args), 200)
		if err := json.Unmarshal(data, &response); err != nil || response.SessionID == "" || response.Heartbeat != 5 {
			t.Fatalf("unexpected start response: %s (%v)", data, err)
		}
		t.Cleanup(func() { net.StopPlaybackSession(first, response.SessionID) })
		return response.SessionID
	}
	token := start("//./"+currentEpisode, "mpvEx")
	otherToken := start("/"+currentEpisode, "Another Player")
	plainToken := start("/"+plainName, "mpvEx")
	sessionBody := `{"session_id":"` + token + `"}`
	stats := func(token string) net.PlaybackSnapshot {
		t.Helper()
		data := api(http.MethodGet, "playback/stats?session_id="+token, firstAuth, "", 200)
		var snapshot net.PlaybackSnapshot
		if err := json.Unmarshal(data, &snapshot); err != nil {
			t.Fatal(err)
		}
		return snapshot
	}
	if initial := stats(token); initial.Name != currentEpisode || initial.State != "opening" ||
		initial.PositionSeconds != nil || initial.DurationSeconds != nil || initial.BufferSeconds != nil {
		t.Fatalf("unexpected initial snapshot: %+v", initial)
	}
	api(http.MethodGet, "playback/stats?session_id="+token, secondAuth, "", 404)
	api(http.MethodPost, "playback/stop", secondAuth, sessionBody, 404)
	api(http.MethodPost, "playback/heartbeat", secondAuth, `{"session_id":"`+token+`","state":"paused"}`, 404)
	api(http.MethodGet, "admin/playback/sessions", firstAuth, "", 403)

	read := func(user *model.User, token, file, rng string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/openlist/dav/"+file, nil)
		r.SetBasicAuth(user.Username, "dav-test-password")
		r.Header.Set("Range", rng)
		r.Header.Set(net.PlaybackHeader, token)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w
	}
	checkRange := func(w *httptest.ResponseRecorder) {
		t.Helper()
		if w.Code != http.StatusPartialContent || !bytes.Equal(w.Body.Bytes(), payload[:64]) {
			t.Fatalf("range response = %d, %d bytes; want 206 and 64 media bytes", w.Code, w.Body.Len())
		}
	}
	finished := make(chan *httptest.ResponseRecorder, 1)
	go func() { finished <- read(first, token, currentEpisode, "bytes=0-63") }()
	waitPromotion(t, ctx, firstOrigin, "session's first origin request")
	live := stats(token)
	if live.Active != 1 || live.Target != 1 || live.Max != 1 ||
		live.PartSize != preloadPartSize || live.Driver != testDriverName {
		t.Fatalf("live origin sample: %+v", live)
	}
	checkRange(read(second, token, currentEpisode, "bytes=64-127"))
	checkRange(read(first, token, nextEpisode, "bytes=0-63"))
	checkRange(read(first, plainToken, plainName, "bytes=0-63"))
	if plain := stats(plainToken); plain.Driver != "" || plain.PartSize != 0 || plain.Bytes != 0 {
		t.Fatalf("unsegmented transfer supplied fake metrics: %+v", plain)
	}
	reused := make(chan *httptest.ResponseRecorder, 1)
	go func() { reused <- read(first, otherToken, currentEpisode, "bytes=0-63") }()
	close(finishOrigin)
	checkRange(<-finished)
	checkRange(<-reused)
	if n := firstRangeCalls.Load(); n != 2 {
		t.Fatalf("got %d origin requests, want one throttled attempt and one successful shared retry", n)
	}
	if snapshot := stats(otherToken); snapshot.Bytes != 0 || snapshot.Client != "Another Player" || snapshot.ID == live.ID {
		t.Fatalf("cache reuse or a second session changed isolation: %+v", snapshot)
	}
	heartbeat := `{"session_id":"` + token + `","state":"playing","position_seconds":4.5,"duration_seconds":60,"buffer_seconds":3}`
	var sample net.PlaybackSnapshot
	data := api(http.MethodPost, "playback/heartbeat", firstAuth, heartbeat, 200)
	if err := json.Unmarshal(data, &sample); err != nil || sample.Bytes != 64 ||
		sample.Retries != 1 || sample.Throttles != 1 || sample.State != "playing" ||
		sample.PositionSeconds == nil || *sample.PositionSeconds != 4.5 || sample.BufferSeconds == nil || *sample.BufferSeconds != 3 ||
		strings.Contains(string(data), "scheduling_mode") {
		t.Fatalf("heartbeat = %s (%v)", data, err)
	}
	api(http.MethodPost, "playback/heartbeat", firstAuth, `{"session_id":"`+token+`","state":"seeking","buffer_guided":true}`, 400)
	api(http.MethodPost, "playback/heartbeat", firstAuth, `{"session_id":"`+token+`","state":"playing","media_bitrate_bps":-1}`, 400)
	data = api(http.MethodPost, "playback/heartbeat", firstAuth, `{"session_id":"`+token+`","state":"playing","buffer_seconds":0,"buffer_guided":true}`, 200)
	if err := json.Unmarshal(data, &sample); err != nil || sample.SchedulingMode != "protecting" || sample.BufferSeconds == nil || *sample.BufferSeconds != 0 {
		t.Fatalf("opt-in heartbeat with an empty buffer = %s (%v)", data, err)
	}
	data = api(http.MethodPost, "playback/heartbeat", firstAuth, `{"session_id":"`+token+`","state":"paused","buffer_seconds":0,"buffer_guided":true}`, 200)
	if err := json.Unmarshal(data, &sample); err != nil || sample.SchedulingMode != "baseline" {
		t.Fatalf("unknown buffering-while-paused policy = %s (%v)", data, err)
	}
	sessions := api(http.MethodGet, "admin/playback/sessions", adminAuth, "", 200)
	if strings.Contains(string(sessions), token) || strings.Contains(string(sessions), root) ||
		!strings.Contains(string(sessions), currentEpisode) || strings.Contains(string(sessions), origin.URL) {
		t.Fatalf("unexpected admin playback snapshots: %s", sessions)
	}
	api(http.MethodPost, "playback/stop", firstAuth, sessionBody, 200)
	api(http.MethodGet, "playback/stats?session_id="+token, firstAuth, "", 404)
}
