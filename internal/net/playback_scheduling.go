package net

import "time"

const (
	playbackSampleTTL = 12 * time.Second
	protectBelow      = 4 // seconds of playable media left
	protectUntil      = 8
	saveAbove         = 20
	saveUntil         = 12
	saveSamples       = 3
)

type playbackSchedule struct {
	enabled, protect, saving, serial bool
	until, lastHigh                  time.Time
	high                             int
	bitrate                          float64
}

func (s playbackSchedule) fresh(now time.Time) bool { return now.Before(s.until) }

func (s playbackSchedule) next(now time.Time, p PlaybackProgress) playbackSchedule {
	if !p.BufferGuided || p.BufferSeconds == nil || p.State == "paused" && p.ContinueBufferingWhilePaused == nil && !p.Seeking {
		return playbackSchedule{enabled: p.BufferGuided}
	}
	if !s.fresh(now) {
		s = playbackSchedule{}
	}
	s.enabled, s.until = true, now.Add(playbackSampleTTL)
	s.bitrate = 0
	if p.MediaBitrateBPS != nil {
		s.bitrate = *p.MediaBitrateBPS
	}
	s.serial = p.Seeking || p.State == "paused" && p.ContinueBufferingWhilePaused != nil && !*p.ContinueBufferingWhilePaused
	seconds := *p.BufferSeconds
	s.protect = p.State != "paused" && (seconds <= protectBelow || s.protect && seconds < protectUntil)
	if p.State != "playing" || s.serial || seconds < saveUntil {
		s.saving = false
	}
	if p.State != "playing" || s.serial || seconds < saveAbove {
		s.high, s.lastHigh = 0, time.Time{}
	} else if s.high < saveSamples && now.Sub(s.lastHigh) >= time.Duration(PlaybackHeartbeatSeconds)*time.Second/2 {
		s.high++
		s.lastHigh = now
		s.saving = s.saving || s.high == saveSamples
	}
	return s
}

// Keep the measured P1-B target separate from the temporary guidance cap.
// Restoration never adds a lane beyond the throughput controller's target.
type playbackScheduleCap struct {
	serial, saving bool
}

func (s *playbackSession) updateSchedulingLocked(now time.Time, progress PlaybackProgress) {
	s.schedule = s.schedule.next(now, progress)
	s.applySessionSchedulingLocked(now)
	s.refreshGuidanceTimerLocked(now)
}

func (s *playbackSession) refreshGuidanceTimerLocked(now time.Time) {
	if !s.schedule.fresh(now) {
		s.stopGuidanceTimerLocked()
		return
	}
	until := s.schedule.until
	if s.schedule.protect && now.Before(s.bufferDriverUntil) && s.bufferDriverUntil.Before(until) {
		until = s.bufferDriverUntil
	}
	if s.guidanceTimer == nil {
		s.guidanceTimer = time.AfterFunc(time.Until(until), s.expireScheduling)
	} else {
		s.guidanceTimer.Reset(time.Until(until))
	}
}

func (s *playbackSession) expireScheduling() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	s.applySessionSchedulingLocked(now)
	s.refreshGuidanceTimerLocked(now)
}

func (s *playbackSession) endScheduling(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.schedule = playbackSchedule{}
	s.stopGuidanceTimerLocked()
	s.applySessionSchedulingLocked(now)
}

func (s *playbackSession) stopGuidanceTimerLocked() {
	if s.guidanceTimer != nil {
		s.guidanceTimer.Stop()
		s.guidanceTimer = nil
	}
}

func (s *playbackSession) applySessionSchedulingLocked(now time.Time) {
	s.updateProtectionLocked(now)
	for d := range s.downloads {
		if d.cfg.Adaptive {
			s.applySchedulingLocked(now, d)
		}
	}
}

func (s *playbackSession) applySchedulingLocked(now time.Time, d *downloader) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var cap playbackScheduleCap
	if s.schedule.fresh(now) {
		cap.serial = s.schedule.serial
		if !cap.serial && s.schedule.saving && d.control.target > d.control.min {
			rate := d.speed.perSecond(now)
			cap.saving = rate == 0 || float64(rate)*8 >= s.schedule.bitrate
		}
	}
	if cap == d.guided {
		return
	}
	d.guided = cap
	// A capped sample cannot be compared with a sample at the old target.
	d.control.resetProbe(now)
	if d.readStarted {
		d.fillLocked()
	}
	d.signalLocked()
}

// Keep protection across short, independent range requests. A driver can
// change on a balanced mount; cover active smart readers and the last driver.
func (s *playbackSession) updateProtectionLocked(now time.Time) {
	var drivers map[string]struct{}
	if s.schedule.fresh(now) && s.schedule.protect {
		drivers = make(map[string]struct{})
		if s.bufferDriver != "" && now.Before(s.bufferDriverUntil) {
			drivers[s.bufferDriver] = struct{}{}
		}
		for d := range s.downloads {
			if d.cfg.Adaptive && d.sessionDriver != "" {
				drivers[d.sessionDriver] = struct{}{}
			}
		}
	}
	for driver, p := range s.protected {
		if _, ok := drivers[driver]; !ok {
			p.protectBuffer(-1)
			unregisterDownloadProvider(driver, priorityPreload, p)
			delete(s.protected, driver)
		}
	}
	for driver := range drivers {
		if s.protected[driver] == nil {
			p := registerDownloadProvider(driver, priorityPreload)
			p.protectBuffer(1)
			if s.protected == nil {
				s.protected = make(map[string]*downloadProvider)
			}
			s.protected[driver] = p
		}
	}
}
