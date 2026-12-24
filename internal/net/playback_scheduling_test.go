package net

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"
)

func TestPlaybackScheduleHysteresis(t *testing.T) {
	now := time.Now()
	var s playbackSchedule
	step := func(seconds float64, delay time.Duration) playbackSchedule {
		now = now.Add(delay)
		s = s.next(now, PlaybackProgress{BufferGuided: true, State: "playing", BufferSeconds: &seconds})
		return s
	}
	if !step(4, 0).protect || !step(6, time.Second).protect || step(8, time.Second).protect {
		t.Fatal("short-buffer protection did not use its separate enter and leave thresholds")
	}
	if step(20, time.Second).saving || step(30, 0).saving || step(21, 5*time.Second).saving ||
		!step(24, 5*time.Second).saving || !step(15, 5*time.Second).saving || step(11, 5*time.Second).saving {
		t.Fatal("saving did not require sustained samples or hold through the hysteresis band")
	}
	if step(24, 5*time.Second).saving || step(24, 5*time.Second).saving || step(24, playbackSampleTTL).saving {
		t.Fatal("stale telemetry counted toward sustained saving")
	}
	if s.next(now, PlaybackProgress{State: "playing", BufferGuided: true}).fresh(now) {
		t.Fatal("a heartbeat with no buffer sample kept stale guidance")
	}
	seconds, no := 2.0, false
	p := PlaybackProgress{BufferGuided: true, State: "paused", BufferSeconds: &seconds}
	if s.next(now, p).fresh(now) {
		t.Fatal("an unspecified pause policy changed scheduling")
	}
	p.ContinueBufferingWhilePaused = &no
	if pause := s.next(now, p); !pause.serial || pause.protect {
		t.Fatal("paused playback should restrain its own read-ahead, not other sessions' prefetches")
	}
	p.State, p.Seeking = "playing", true
	if seek := s.next(now, p); !seek.serial || !seek.protect {
		t.Fatal("seeking did not restrain read-ahead and preserve low-buffer protection")
	}
	p.BufferGuided = false
	if disabled := s.next(now, p); disabled.enabled || disabled.fresh(now) {
		t.Fatal("legacy telemetry changed scheduling")
	}
}

func TestPlaybackGuidanceReschedulesOnlyAssociatedRead(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	user := &model.User{ID: 32, Username: "player", BasePath: "/"}
	const file, driverName = "/movie.mp4", "buffer-guided test driver"
	guided := StartPlaybackSession(user, file, "guided")
	legacy := StartPlaybackSession(user, file, "legacy")
	defer StopPlaybackSession(user, guided)
	defer StopPlaybackSession(user, legacy)
	playback.Lock()
	s := playback.sessions[guided]
	playback.Unlock()
	buffer, disabled := 24.0, false
	s.mu.Lock()
	for i := 2; i >= 0; i-- {
		s.schedule = s.schedule.next(time.Now().Add(-time.Duration(i)*3*time.Second), PlaybackProgress{
			State: "playing", BufferGuided: true, BufferSeconds: &buffer,
		})
	}
	s.mu.Unlock()

	payload := bytes.Repeat([]byte("0123"), 16)
	starts := map[string]chan int64{guided: make(chan int64, 4), legacy: make(chan int64, 4)}
	allowBody := make(chan struct{})
	cfg := Downloader{Driver: driverName, Adaptive: true, Concurrency: 3, MinConcurrency: 1, PartSize: 16}
	cfg.HttpClient = func(ctx context.Context, p *HttpRequestParams) (*http.Response, error) {
		starts[p.URL] <- p.Range.Start
		r, w := io.Pipe()
		go func() {
			defer w.Close()
			select {
			case <-ctx.Done():
			case <-allowBody:
				_, _ = w.Write(payload[p.Range.Start : p.Range.Start+p.Range.Length])
			}
		}()
		return &http.Response{StatusCode: http.StatusPartialContent, Body: r, ContentLength: p.Range.Length,
			Header: http.Header{"Content-Range": {p.Range.ContentRange(p.Size)}}}, nil
	}
	open := func(token string) io.ReadCloser {
		t.Helper()
		request := WithPlaybackSession(WithDownloadPriority(ctx, "playback"), user, token, file, driverName)
		r, err := cfg.Download(request, &HttpRequestParams{URL: token, Size: int64(len(payload)), Range: http_range.Range{Length: int64(len(payload))}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = r.Close() })
		return r
	}
	wait := func(token string, n int) {
		t.Helper()
		for range n {
			select {
			case <-starts[token]:
			case <-ctx.Done():
				t.Fatal("the expected origin requests did not start")
			}
		}
	}
	guidedRead := open(guided)
	wait(guided, 2)
	legacyRead := open(legacy)
	wait(legacy, 3)
	if snapshot, _ := PlaybackStats(user, guided); snapshot.SchedulingMode != "saving" || snapshot.Active != 2 || snapshot.Target != 2 || snapshot.Max != 3 {
		t.Fatalf("saving did not reduce origin admissions: %+v", snapshot)
	}
	if snapshot, _ := PlaybackStats(user, legacy); snapshot.SchedulingMode != "" || snapshot.Active != 3 || snapshot.Target != 3 {
		t.Fatalf("guidance affected the legacy reader on the same driver: %+v", snapshot)
	}
	paused, _ := PlaybackHeartbeat(user, guided, PlaybackProgress{
		BufferGuided: true, BufferSeconds: &buffer, State: "paused", ContinueBufferingWhilePaused: &disabled,
	})
	if paused.Target != 1 || paused.Active != 2 {
		t.Fatalf("pause should cap new admissions without canceling in-flight bodies: %+v", paused)
	}

	// Fire the live freshness timer without waiting twelve seconds. Existing
	// downloads should refill immediately, even if the client is not reading.
	s.mu.Lock()
	s.schedule.until = time.Now().Add(25 * time.Millisecond)
	s.refreshGuidanceTimerLocked(time.Now())
	s.mu.Unlock()
	wait(guided, 1)
	if snapshot, _ := PlaybackStats(user, guided); snapshot.SchedulingMode != "baseline" || snapshot.Active != 3 || snapshot.Target != 3 {
		t.Fatalf("stale guidance did not restore active reading: %+v", snapshot)
	}
	close(allowBody)
	for _, r := range []io.ReadCloser{guidedRead, legacyRead} {
		if got, err := io.ReadAll(r); err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("range data changed while rescheduling: %q (%v)", got, err)
		}
	}
}

func TestPlaybackGuidanceRespectsRetryCooldown(t *testing.T) {
	now := time.Now()
	d := &downloader{control: concurrencyControl{min: 1, max: 6, target: 4}, waiting: make(map[int]struct{}), changed: make(chan struct{})}
	d.cooldown = now.Add(time.Minute)
	d.control.throttle(now, d.cooldown)
	d.guided.serial = true
	s := playbackSession{schedule: playbackSchedule{enabled: true, protect: true, until: now.Add(playbackSampleTTL)}}
	s.applySchedulingLocked(now, d)
	if d.scheduleTargetLocked() != 2 || d.control.holdUntil.Before(d.cooldown) {
		t.Fatal("short buffer overrode the target or retry hold after a 429")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	if err := d.waitForAttempt(ctx, &downloadPart{}); err != context.DeadlineExceeded {
		t.Fatalf("attempt bypassed Retry-After: %v", err)
	}
}
