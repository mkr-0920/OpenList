package net

import (
	"context"
	"crypto/rand"
	"path"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/model"
)

const (
	PlaybackHeader           = "X-OpenList-Playback"
	PlaybackHeartbeatSeconds = 5
	playbackSessionTTL       = 30 * time.Second
	maxPlaybackSessions      = 1024
)

// PlaybackProgress is supplied by the player. Scheduling is opt-in.
type PlaybackProgress struct {
	State                        string   `json:"state"`
	PositionSeconds              *float64 `json:"position_seconds"`
	DurationSeconds              *float64 `json:"duration_seconds"`
	BufferSeconds                *float64 `json:"buffer_seconds"`
	BufferGuided                 bool     `json:"buffer_guided,omitempty"`
	Seeking                      bool     `json:"seeking,omitempty"`
	ContinueBufferingWhilePaused *bool    `json:"continue_buffering_while_paused,omitempty"`
	MediaBitrateBPS              *float64 `json:"media_bitrate_bps,omitempty"`
}

type PlaybackSnapshot struct {
	ID              uint64   `json:"id"`
	Name            string   `json:"name"`
	Client          string   `json:"client"`
	State           string   `json:"state"`
	PositionSeconds *float64 `json:"position_seconds"`
	DurationSeconds *float64 `json:"duration_seconds"`
	BufferSeconds   *float64 `json:"buffer_seconds"`
	Driver          string   `json:"driver"`
	Active          int      `json:"active"`
	Target          int      `json:"target"`
	Max             int      `json:"max"`
	PartSize        int      `json:"part_size"`
	Speed           int64    `json:"speed"`
	Bytes           int64    `json:"bytes"`
	Retries         int64    `json:"retries"`
	Throttles       int64    `json:"throttles"`
	SchedulingMode  string   `json:"scheduling_mode,omitempty"`
}

// Bind to the same authenticated principal, including its authorization
// version. Reassigning permissions or the root cannot transfer a session.
type playbackAccount struct {
	id         uint
	name, root string
	passwordTS int64
	permission int32
	role       int
}

func playbackOwner(user *model.User) playbackAccount {
	return playbackAccount{user.ID, user.Username, user.BasePath, user.PwdTS, user.Permission, user.Role}
}

type playbackSession struct {
	owner   playbackAccount
	path    string
	expires time.Time // guarded by the registry lock

	mu                sync.Mutex
	snapshot          PlaybackSnapshot // player data and last finished downloader's settings
	lastDownloadID    uint64
	downloads         map[*downloader]struct{}
	schedule          playbackSchedule
	guidanceTimer     *time.Timer
	bufferDriver      string    // last smart download's driver
	bufferDriverUntil time.Time // bridge short gaps between range requests
	protected         map[string]*downloadProvider

	// Count at the origin read/attempt, not on the downstream response or at
	// unregister: a read already in progress can finish after cancellation.
	bytes, retries, throttles atomic.Int64
}

type playbackRegistry struct {
	sync.Mutex
	sessions map[string]*playbackSession
	nextID   uint64
	sweeper  *time.Timer
}

var playback = playbackRegistry{sessions: make(map[string]*playbackSession)}

func (r *playbackRegistry) removeExpiredLocked(now time.Time) {
	for token, s := range r.sessions {
		if !now.Before(s.expires) {
			delete(r.sessions, token)
			s.endScheduling(now)
		}
	}
}

func (r *playbackRegistry) sweep() {
	r.Lock()
	defer r.Unlock()
	r.removeExpiredLocked(time.Now())
	if len(r.sessions) == 0 {
		r.sweeper = nil
	} else {
		r.sweeper = time.AfterFunc(playbackSessionTTL, r.sweep)
	}
}

// StartPlaybackSession records a normalized file path already checked by the
// serving endpoint. An empty return means the registry is at capacity.
func StartPlaybackSession(user *model.User, filePath, client string) string {
	playback.Lock()
	defer playback.Unlock()
	now := time.Now()
	if len(playback.sessions) == maxPlaybackSessions {
		playback.removeExpiredLocked(now)
		if len(playback.sessions) == maxPlaybackSessions {
			return ""
		}
	}
	token := rand.Text()
	playback.nextID++
	playback.sessions[token] = &playbackSession{
		owner: playbackOwner(user), path: filePath, expires: now.Add(playbackSessionTTL),
		snapshot:  PlaybackSnapshot{ID: playback.nextID, Name: path.Base(filePath), Client: client, State: "opening"},
		downloads: make(map[*downloader]struct{}),
	}
	if playback.sweeper == nil {
		playback.sweeper = time.AfterFunc(playbackSessionTTL, playback.sweep)
	}
	return token
}

func (r *playbackRegistry) ownedLocked(user *model.User, token string, now time.Time) *playbackSession {
	s := r.sessions[token]
	if s == nil {
		return nil
	}
	if !now.Before(s.expires) {
		delete(r.sessions, token)
		s.endScheduling(now)
		return nil
	}
	if playbackOwner(user) != s.owner {
		return nil
	}
	return s
}

func PlaybackHeartbeat(user *model.User, token string, progress PlaybackProgress) (PlaybackSnapshot, bool) {
	playback.Lock()
	now := time.Now()
	s := playback.ownedLocked(user, token, now)
	if s == nil {
		playback.Unlock()
		return PlaybackSnapshot{}, false
	}
	s.expires = now.Add(playbackSessionTTL)
	s.mu.Lock()
	playback.Unlock()
	defer s.mu.Unlock()
	s.snapshot.State = progress.State
	if progress.PositionSeconds != nil {
		s.snapshot.PositionSeconds = copyPlaybackSeconds(progress.PositionSeconds)
	}
	if progress.DurationSeconds != nil {
		s.snapshot.DurationSeconds = copyPlaybackSeconds(progress.DurationSeconds)
	}
	s.snapshot.BufferSeconds = copyPlaybackSeconds(progress.BufferSeconds)
	s.updateSchedulingLocked(now, progress)
	return s.snapshotLocked(now), true
}

func PlaybackStats(user *model.User, token string) (PlaybackSnapshot, bool) {
	playback.Lock()
	now := time.Now()
	s := playback.ownedLocked(user, token, now)
	playback.Unlock()
	if s == nil {
		return PlaybackSnapshot{}, false
	}
	return s.stats(now), true
}

func StopPlaybackSession(user *model.User, token string) bool {
	playback.Lock()
	defer playback.Unlock()
	now := time.Now()
	s := playback.ownedLocked(user, token, now)
	if s == nil {
		return false
	}
	delete(playback.sessions, token)
	s.endScheduling(now)
	return true
}

// PlaybackSessions returns only public snapshots, never association tokens or
// full paths. It is used by the admin API and the embedded mobile server.
func PlaybackSessions() []PlaybackSnapshot {
	playback.Lock()
	now := time.Now()
	playback.removeExpiredLocked(now)
	sessions := make([]*playbackSession, 0, len(playback.sessions))
	for _, s := range playback.sessions {
		sessions = append(sessions, s)
	}
	playback.Unlock()
	result := make([]PlaybackSnapshot, 0, len(sessions))
	for _, s := range sessions {
		result = append(result, s.stats(now))
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ID < result[j].ID })
	return result
}

type playbackSessionKey struct{}

type playbackRequest struct {
	session *playbackSession
	driver  string
}

// WithPlaybackSession associates an authorized WebDAV GET with its exact file.
// An unrecognized header has no effect on the request or its permissions.
func WithPlaybackSession(ctx context.Context, user *model.User, token, filePath, driver string) context.Context {
	if token == "" || user.IsGuest() {
		return ctx
	}
	playback.Lock()
	s := playback.ownedLocked(user, token, time.Now())
	playback.Unlock()
	if s == nil || s.path != filePath {
		return ctx
	}
	return context.WithValue(ctx, playbackSessionKey{}, playbackRequest{session: s, driver: driver})
}

func (s *playbackSession) attach(d *downloader) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.downloads[d] = struct{}{}
	if d.cfg.Adaptive {
		now := time.Now()
		s.bufferDriver = d.sessionDriver
		s.bufferDriverUntil = now.Add(playbackSampleTTL)
		s.applySchedulingLocked(now, d)
		s.updateProtectionLocked(now)
		s.refreshGuidanceTimerLocked(now)
	}
}

func (s *playbackSession) detach(d *downloader) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.downloads, d)
	if d.cfg.Adaptive {
		now := time.Now()
		if d.sessionDriver == s.bufferDriver {
			s.bufferDriverUntil = now.Add(playbackSampleTTL)
		}
		s.updateProtectionLocked(now)
		s.refreshGuidanceTimerLocked(now)
	}
	if d.id > s.lastDownloadID {
		d.mu.Lock()
		s.snapshot.Driver, s.snapshot.PartSize = d.sessionDriver, d.partSizeLocked()
		d.mu.Unlock()
		s.lastDownloadID = d.id
	}
}

func (s *playbackSession) stats(now time.Time) PlaybackSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snapshotLocked(now)
}

func (s *playbackSession) snapshotLocked(now time.Time) PlaybackSnapshot {
	snapshot := s.snapshot
	// A snapshot is independent even when called directly inside Go.
	snapshot.PositionSeconds = copyPlaybackSeconds(snapshot.PositionSeconds)
	snapshot.DurationSeconds = copyPlaybackSeconds(snapshot.DurationSeconds)
	snapshot.BufferSeconds = copyPlaybackSeconds(snapshot.BufferSeconds)
	if s.schedule.enabled {
		snapshot.SchedulingMode = "baseline"
		if s.schedule.fresh(now) && len(s.protected) > 0 {
			snapshot.SchedulingMode = "protecting"
		}
	}
	var latest uint64
	for d := range s.downloads {
		d.mu.Lock()
		snapshot.Active += d.active
		snapshot.Target += d.scheduleTargetLocked()
		snapshot.Max += d.control.max
		snapshot.Speed += d.speed.perSecond(now)
		if s.schedule.fresh(now) && d.cfg.Adaptive && snapshot.SchedulingMode != "protecting" {
			if d.guided.serial || d.guided.saving {
				snapshot.SchedulingMode = "saving"
			} else if snapshot.SchedulingMode == "baseline" {
				snapshot.SchedulingMode = "balanced"
			}
		}
		if d.id > latest {
			latest = d.id
			snapshot.Driver, snapshot.PartSize = d.sessionDriver, d.partSizeLocked()
		}
		d.mu.Unlock()
	}
	snapshot.Bytes = s.bytes.Load()
	snapshot.Retries = s.retries.Load()
	snapshot.Throttles = s.throttles.Load()
	return snapshot
}

func copyPlaybackSeconds(seconds *float64) *float64 {
	if seconds == nil {
		return nil
	}
	value := *seconds
	return &value
}
