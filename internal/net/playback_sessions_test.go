package net

import (
	"context"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/model"
)

func TestPlaybackSessionExpiry(t *testing.T) {
	user := &model.User{ID: 12, Username: "player", BasePath: "/", Permission: 1 << 8}
	token := StartPlaybackSession(user, "/media/movie.mp4", "mpvEx")
	t.Cleanup(func() { StopPlaybackSession(user, token) })
	playback.Lock()
	s := playback.sessions[token]
	s.expires = time.Now().Add(time.Second)
	playback.Unlock()

	changed := *user
	changed.PwdTS++
	if _, ok := PlaybackStats(&changed, token); ok {
		t.Fatal("a changed account credential still owns the old session")
	}
	if _, ok := PlaybackHeartbeat(user, token, PlaybackProgress{State: "paused"}); !ok {
		t.Fatal("a live heartbeat was rejected")
	}
	playback.Lock()
	extended := time.Until(s.expires)
	s.expires = time.Now().Add(-time.Second)
	playback.Unlock()
	if extended < playbackSessionTTL-time.Second {
		t.Fatal("heartbeat did not extend the session deadline")
	}
	ctx := context.Background()
	if got := WithPlaybackSession(ctx, user, token, s.path, "test"); got != ctx {
		t.Fatal("an expired session still accepted a WebDAV request")
	}
	if _, ok := PlaybackHeartbeat(user, token, PlaybackProgress{State: "playing"}); ok {
		t.Fatal("an expired session was revived")
	}
	playback.Lock()
	_, exists := playback.sessions[token]
	playback.Unlock()
	if exists {
		t.Fatal("expired session remained in the registry after access")
	}

	// Sweep also drops sessions that are never looked up again.
	r := &playbackRegistry{sessions: map[string]*playbackSession{
		"stale": {expires: time.Now().Add(-time.Second)},
	}}
	r.sweep()
	if len(r.sessions) != 0 || r.sweeper != nil {
		t.Fatal("idle registry retained expired sessions or a recurring timer")
	}
}
