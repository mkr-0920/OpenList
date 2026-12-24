package net

import (
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// DownloadSnapshot contains transfer measurements only; source URLs, headers
// and errors never enter this view.
type DownloadSnapshot struct {
	ID        uint64                   `json:"id"`
	Driver    string                   `json:"driver"`
	Priority  string                   `json:"priority"`
	Adaptive  bool                     `json:"adaptive"`
	Seeking   bool                     `json:"seeking"`
	Promoted  bool                     `json:"promoted"`
	Active    int                      `json:"active"`
	Target    int                      `json:"target"`
	Max       int                      `json:"max"`
	PartSize  int                      `json:"part_size"`
	Bytes     int64                    `json:"bytes"`
	ReadBytes int64                    `json:"read_bytes"`
	Speed     int64                    `json:"speed"`
	TTFBMs    int64                    `json:"ttfb_ms"`
	Retries   int                      `json:"retries"`
	Throttles int                      `json:"throttles"`
	Workers   []DownloadWorkerSnapshot `json:"workers"`
}

type DownloadWorkerSnapshot struct {
	ID    int    `json:"id"`
	State string `json:"state"`
	Speed int64  `json:"speed"`
}

var downloadRegistry = struct {
	sync.Mutex
	id   atomic.Uint64
	live map[uint64]*downloader
}{live: make(map[uint64]*downloader)}

func registerDownload(d *downloader) {
	downloadRegistry.Lock()
	defer downloadRegistry.Unlock()
	d.id = downloadRegistry.id.Add(1)
	downloadRegistry.live[d.id] = d
}

func unregisterDownload(id uint64) {
	downloadRegistry.Lock()
	delete(downloadRegistry.live, id)
	downloadRegistry.Unlock()
}

func DownloadSnapshots() []DownloadSnapshot {
	downloadRegistry.Lock()
	live := make([]*downloader, 0, len(downloadRegistry.live))
	for _, d := range downloadRegistry.live {
		live = append(live, d)
	}
	downloadRegistry.Unlock()

	sort.Slice(live, func(i, j int) bool { return live[i].id < live[j].id })
	now := time.Now()
	result := make([]DownloadSnapshot, 0, len(live))
	for _, d := range live {
		d.mu.Lock()
		ttfb := int64(-1)
		if d.bytes > 0 {
			ttfb = d.ttfb.Milliseconds()
		}
		priority := d.effectivePriority()
		s := DownloadSnapshot{
			ID: d.id, Driver: d.cfg.Driver, Priority: priority.String(), Adaptive: d.cfg.Adaptive,
			Seeking: d.playback.seeking, Promoted: d.priority == priorityPreload && priority == priorityPlayback,
			Active: d.active, Target: d.scheduleTargetLocked(), Max: d.control.max, PartSize: d.partSizeLocked(),
			Bytes: d.bytes, ReadBytes: d.readBytes, Speed: d.speed.perSecond(now), TTFBMs: ttfb,
			Retries: d.retries, Throttles: d.throttles,
			Workers: make([]DownloadWorkerSnapshot, 0, len(d.parts)),
		}
		for _, p := range d.parts {
			// Completed buffers may remain queued until the player reads them.
			// They no longer own a worker or an upstream connection.
			if p.state == "ready" {
				continue
			}
			s.Workers = append(s.Workers, DownloadWorkerSnapshot{
				ID: p.id, State: p.state, Speed: p.speed.perSecond(now),
			})
		}
		d.mu.Unlock()
		sort.Slice(s.Workers, func(i, j int) bool { return s.Workers[i].ID < s.Workers[j].ID })
		result = append(result, s)
	}
	return result
}

func (d *downloader) partSizeLocked() int {
	if d.playback.size > 0 {
		return d.playback.scheduled
	}
	return d.cfg.PartSize
}

const rateBucket = 500 * time.Millisecond

// downloadRate uses the most recent four half-second buckets, so it decays
// to zero when the transfer is waiting or no longer receives data.
type downloadRate struct {
	buckets [4]struct {
		epoch int64
		bytes int64
	}
}

func (r *downloadRate) add(now time.Time, n int64) {
	epoch := now.UnixNano() / int64(rateBucket)
	bucket := &r.buckets[epoch%int64(len(r.buckets))]
	if bucket.epoch != epoch {
		bucket.epoch, bucket.bytes = epoch, 0
	}
	bucket.bytes += n
}

func (r *downloadRate) perSecond(now time.Time) int64 {
	epoch := now.UnixNano() / int64(rateBucket)
	oldest := epoch
	var bytes int64
	for _, b := range r.buckets {
		if b.epoch > epoch-int64(len(r.buckets)) && b.bytes > 0 {
			oldest = min(oldest, b.epoch)
			bytes += b.bytes
		}
	}
	return int64(float64(bytes) / (time.Duration(epoch-oldest+1) * rateBucket).Seconds())
}

type concurrencyControl struct {
	min, max, target int

	bytes          int64
	sampleAt       time.Time
	totalLatency   time.Duration
	latencySamples int
	baseSpeed      float64
	baseLatency    time.Duration
	holdUntil      time.Time
	probing        bool
}

func (c *concurrencyControl) throttle(now, until time.Time) {
	// Several simultaneous 429s are one congestion signal, not repeated
	// halvings of a single decision. Renew the cooldown on every 429.
	if !now.Before(c.holdUntil) || c.probing || c.baseSpeed > 0 {
		c.target = max(c.min, c.target/2)
	}
	c.holdUntil = maxTime(c.holdUntil, until.Add(time.Second))
	c.resetProbe(now)
}

func (c *concurrencyControl) resetProbe(now time.Time) {
	c.sampleAt = now
	c.bytes, c.totalLatency, c.latencySamples = 0, 0, 0
	c.baseSpeed, c.baseLatency, c.probing = 0, 0, false
}

func (c *concurrencyControl) observe(now time.Time, latency time.Duration) {
	if latency > 0 {
		c.latencySamples++
		c.totalLatency += latency
	}
	elapsed := now.Sub(c.sampleAt)
	if elapsed < 400*time.Millisecond || c.latencySamples == 0 {
		return
	}

	speed := float64(c.bytes) / elapsed.Seconds()
	latency = c.totalLatency / time.Duration(c.latencySamples)
	c.sampleAt = now
	c.bytes, c.totalLatency, c.latencySamples = 0, 0, 0
	if now.Before(c.holdUntil) {
		return
	}

	if c.baseSpeed > 0 {
		slow := speed < c.baseSpeed*0.80
		queued := latency > c.baseLatency+c.baseLatency/2 && latency-c.baseLatency > 30*time.Millisecond
		noGain := c.probing && speed < c.baseSpeed*1.05
		if c.target > c.min && (slow || queued || noGain) {
			c.target--
			c.baseSpeed, c.baseLatency, c.probing = 0, 0, false
			c.holdUntil = now.Add(2 * time.Second)
			return
		}
	}
	c.baseSpeed, c.baseLatency = speed, latency
	c.probing = c.target < c.max && speed > 0
	if c.probing {
		c.target++
	}
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
