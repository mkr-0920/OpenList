package net

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	gonet "net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"
)

type downloadStatusError struct {
	code       HttpStatusCodeError
	retryAfter string
}

func (e *downloadStatusError) Error() string { return e.code.Error() }
func (e *downloadStatusError) Unwrap() error { return e.code }

func (d *downloader) open(p *downloadPart) (*downloadBody, error) {
	if d.rangeCache != nil {
		return d.rangeCache.open(d, p)
	}
	return d.openOrigin(d.ctx, p, p.left, false)
}

func (d *downloader) openOrigin(ctx context.Context, p *downloadPart, span http_range.Range, shared bool) (*downloadBody, error) {
	if endWait := d.beginPlaybackWait(p); endWait != nil {
		defer endWait()
	}
	for {
		if err := d.waitForAttempt(ctx, p); err != nil {
			return nil, err
		}

		d.refreshMu.Lock()
		params := d.params
		version := d.linkVersion
		d.refreshMu.Unlock()
		params.Range = span
		params.HeaderRef = params.HeaderRef.Clone()
		if d.rangeCache != nil {
			if params.HeaderRef == nil {
				params.HeaderRef = make(http.Header)
			}
			params.HeaderRef.Set("Accept-Encoding", "identity")
		}

		if d.provider != nil && d.effectivePriority() == priorityPreload {
			if err := d.provider.waitPreload(ctx); err != nil {
				d.releaseAttempt(false)
				return nil, err
			}
		}
		if err := d.cfg.ConcurrencyLimit.acquire(ctx, d.effectivePriority()); err != nil {
			d.releaseAttempt(false)
			return nil, err
		}

		d.mu.Lock()
		canStart := ctx.Err() == nil && d.occupied <= d.scheduleTargetLocked() && !time.Now().Before(d.cooldown)
		// Release the kind of admission actually taken, even if this body
		// is later promoted while it is being read.
		preload := false
		if canStart && d.provider != nil && d.effectivePriority() == priorityPreload {
			preload = d.provider.startPreload()
			canStart = preload
		}
		if !canStart {
			d.mu.Unlock()
			d.cfg.ConcurrencyLimit.Release()
			d.releaseAttempt(false)
			continue
		}
		d.active++
		p.state = "requesting"
		d.mu.Unlock()

		start := time.Now()
		resp, err := d.cfg.HttpClient(ctx, &params)
		if err == nil && resp.StatusCode >= 300 {
			err = &downloadStatusError{
				code:       HttpStatusCodeError(resp.StatusCode),
				retryAfter: resp.Header.Get("Retry-After"),
			}
		}
		if err == nil {
			err = validateDownloadRange(resp, span, params.Size)
			if shared && err == nil {
				if encoding := resp.Header.Get("Content-Encoding"); encoding != "" && !strings.EqualFold(encoding, "identity") {
					err = errors.New("upstream returned encoded download bytes")
				}
			}
		}
		if err == nil {
			body := &downloadBody{d: d, part: p, body: resp.Body, length: span.Length, started: start, preload: preload}
			d.mu.Lock()
			if cause := context.Cause(ctx); cause != nil {
				d.mu.Unlock()
				body.close(false)
				return nil, cause
			}
			if !shared {
				d.bodies[body] = struct{}{}
			}
			p.state = "reading"
			d.mu.Unlock()
			return body, nil
		}

		var code HttpStatusCodeError
		var retryAfter string
		errors.As(err, &code)
		var status *downloadStatusError
		if errors.As(err, &status) {
			retryAfter = status.retryAfter
		}
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		delay, canRetry := d.retryDelay(p, err, int(code), retryAfter)
		d.releaseOrigin(preload)
		d.releaseAttempt(true)

		if cause := context.Cause(ctx); cause != nil {
			return nil, cause
		}
		switch code {
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusGone:
			if d.cfg.Refresh != nil {
				ok, refreshErr := d.refreshLink(ctx, params.URL, int(code), version)
				if refreshErr != nil {
					return nil, fmt.Errorf("%w: failed to refresh link: %v", err, refreshErr)
				}
				if ok {
					d.markRetry(p)
					continue
				}
			}
		}
		if !canRetry {
			return nil, err
		}
		if err := d.retryPartContext(ctx, p, err, delay); err != nil {
			return nil, err
		}
	}
}

func (d *downloader) refreshLink(ctx context.Context, url string, code, version int) (bool, error) {
	d.refreshMu.Lock()
	defer d.refreshMu.Unlock()
	if d.linkVersion != version {
		return true, nil
	}
	if d.refreshUsed {
		return false, d.refreshErr
	}
	d.refreshUsed = true
	newURL, header, err := d.cfg.Refresh(ctx, url, code)
	if err == nil && newURL == "" {
		err = errors.New("refreshed URL is empty")
	}
	d.refreshErr = err
	if err != nil {
		return false, err
	}
	d.params.URL, d.params.HeaderRef = newURL, header.Clone()
	d.linkVersion++
	return true, nil
}

func (d *downloader) releaseOrigin(preload bool) {
	d.cfg.ConcurrencyLimit.Release()
	if preload {
		d.provider.finishPreload()
	}
}

func (d *downloader) releaseAttempt(active bool) {
	d.mu.Lock()
	d.occupied--
	if active {
		d.active--
	}
	d.signalLocked()
	d.mu.Unlock()
}

const maxRetryWait = 30 * time.Second

func (d *downloader) retryDelay(p *downloadPart, err error, code int, retryAfter string) (time.Duration, bool) {
	switch {
	case code == http.StatusTooManyRequests, code >= 500 && code <= 599:
		delay, ok := parseRetryAfter(retryAfter, time.Now())
		if !ok {
			delay = retryBackoff(p.retry)
		}
		if code == http.StatusTooManyRequests {
			d.mu.Lock()
			d.throttles++
			if d.session != nil {
				d.session.throttles.Add(1)
			}
			now := time.Now()
			until := now.Add(delay)
			if until.After(d.cooldown) {
				d.cooldown = until
			}
			if d.cfg.Adaptive {
				d.control.throttle(now, until)
			}
			if d.provider != nil && d.effectivePriority() == priorityPlayback {
				d.provider.mu.Lock()
				d.provider.cooldown = maxTime(d.provider.cooldown, until)
				d.provider.signalLocked()
				d.provider.mu.Unlock()
			}
			d.signalLocked()
			d.mu.Unlock()
		}
		// Do not retry early if the origin requests a longer pause than a
		// single download can afford to wait.
		return delay, delay <= maxRetryWait
	case code != 0:
		return 0, false
	default:
		var netErr gonet.Error
		retry := errors.Is(err, io.EOF) ||
			errors.Is(err, io.ErrUnexpectedEOF) ||
			errors.Is(err, syscall.ECONNRESET) ||
			(errors.As(err, &netErr) && netErr.Timeout())
		return retryBackoff(p.retry), retry
	}
}

func parseRetryAfter(header string, now time.Time) (time.Duration, bool) {
	header = strings.TrimSpace(header)
	if header == "" {
		return 0, false
	}
	if seconds, err := strconv.ParseUint(header, 10, 64); err == nil {
		if seconds > uint64(maxRetryWait/time.Second) {
			return maxRetryWait + time.Second, true
		}
		return time.Duration(seconds) * time.Second, true
	}
	if when, err := http.ParseTime(header); err == nil {
		return max(0, when.Sub(now)), true
	}
	return 0, false
}

func retryBackoff(retry int) time.Duration {
	return (150*time.Millisecond)<<min(retry, 3) + time.Duration(rand.IntN(100))*time.Millisecond
}

// retryPart is used only for a transient request error or a premature end of
// its body. The part's byte range already points to the first missing byte.
func (d *downloader) retryPart(p *downloadPart, err error, delay time.Duration) error {
	return d.retryPartContext(d.ctx, p, err, delay)
}

func (d *downloader) retryPartContext(ctx context.Context, p *downloadPart, err error, delay time.Duration) error {
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	if p.retry >= d.cfg.PartBodyMaxRetries {
		if errors.Is(err, io.EOF) {
			return io.ErrUnexpectedEOF
		}
		return err
	}
	p.retry++
	d.markRetry(p)
	p.notBefore = time.Now().Add(delay)
	return context.Cause(ctx)
}

func (d *downloader) markRetry(p *downloadPart) {
	d.mu.Lock()
	d.retries++
	if d.session != nil {
		d.session.retries.Add(1)
	}
	p.state = "retry"
	d.mu.Unlock()
}

func waitDownload(ctx context.Context, changed <-chan struct{}, delay time.Duration) {
	waitDownloadSignal(ctx, changed, nil, delay)
}

func waitDownloadSignal(ctx context.Context, changed, promoted <-chan struct{}, delay time.Duration) {
	var timeout <-chan time.Time
	if delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		timeout = timer.C
	}
	select {
	case <-ctx.Done():
	case <-changed:
	case <-promoted:
	case <-timeout:
	}
}

type downloadBody struct {
	d       *downloader
	part    *downloadPart
	body    io.ReadCloser
	length  int64 // remaining bytes in this contiguous response
	started time.Time
	first   time.Time
	readErr error
	preload bool

	once sync.Once
}

func (b *downloadBody) Read(dst []byte) (int, error) {
	n, err := b.body.Read(dst)
	b.readErr = err
	b.length -= int64(n)
	if n > 0 && b.d != nil {
		d := b.d
		now := time.Now()
		d.mu.Lock()
		if b.first.IsZero() {
			b.first = now
		}
		if d.bytes == 0 {
			d.ttfb = now.Sub(d.started)
		}
		d.bytes += int64(n)
		if d.session != nil {
			d.session.bytes.Add(int64(n))
		}
		d.speed.add(now, int64(n))
		b.part.received += int64(n)
		b.part.speed.add(now, int64(n))
		d.control.bytes += int64(n)
		d.mu.Unlock()
	}
	return n, err
}

func (b *downloadBody) close(completed bool) {
	b.once.Do(func() {
		_ = b.body.Close()
		d := b.d
		if d == nil {
			return
		}
		d.releaseOrigin(b.preload)
		d.mu.Lock()
		delete(d.bodies, b)
		d.occupied--
		d.active--
		if completed && d.cfg.Adaptive && d.ctx.Err() == nil {
			now := time.Now()
			if !d.guided.serial && !d.guided.saving {
				d.control.observe(now, b.first.Sub(b.started))
			}
			d.fillLocked()
		}
		d.signalLocked()
		d.mu.Unlock()
	})
}
