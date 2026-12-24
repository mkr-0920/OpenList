package net

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	hcache "github.com/OpenListTeam/OpenList/v4/internal/hybrid_cache"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/pkg/buffer"
	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
)

const (
	DefaultDownloadPartSize    = utils.MB * 8
	DefaultDownloadConcurrency = 2
	DefaultPartBodyMaxRetries  = 3
)

var DefaultConcurrencyLimit *ConcurrencyLimit

type Downloader struct {
	PartSize           int
	PartBodyMaxRetries int
	Concurrency        int
	Adaptive           bool
	MinConcurrency     int
	MaxConcurrency     int
	Driver             string
	HttpClient         HttpRequestFunc
	CacheStableContent bool // Omit the transient URL from the representation key.

	// Refresh replaces an expired link's URL and headers. At most one call is
	// made per download, even when multiple chunks see the stale link.
	Refresh func(context.Context, string, int) (string, http.Header, error)

	*ConcurrencyLimit
}

type HttpRequestFunc func(ctx context.Context, params *HttpRequestParams) (*http.Response, error)

type HttpRequestParams struct {
	URL       string
	Range     http_range.Range
	HeaderRef http.Header
	CacheKey  DownloadCacheKey
	Size      int64
}

func NewDownloader(options ...func(*Downloader)) *Downloader {
	d := &Downloader{
		PartBodyMaxRetries: DefaultPartBodyMaxRetries,
		ConcurrencyLimit:   DefaultConcurrencyLimit,
	}
	for _, option := range options {
		option(d)
	}
	return d
}

// Download streams a known range, buffering at most one block per concurrent
// part. Retries preserve bytes already returned to the reader.
func (cfg Downloader) Download(ctx context.Context, p *HttpRequestParams) (io.ReadCloser, error) {
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	params := *p
	if params.Range.Start < 0 || params.Range.Start > params.Size {
		return nil, HttpStatusCodeError(http.StatusRequestedRangeNotSatisfiable)
	}
	if remaining := params.Size - params.Range.Start; params.Range.Length < 0 || params.Range.Length > remaining {
		params.Range.Length = remaining
	}
	if params.Range.Length == 0 {
		return io.NopCloser(strings.NewReader("")), nil
	}
	params.HeaderRef = params.HeaderRef.Clone()

	if cfg.Concurrency <= 0 {
		cfg.Concurrency = DefaultDownloadConcurrency
	}
	if cfg.PartSize <= 0 {
		cfg.PartSize = DefaultDownloadPartSize
	}
	if conf.MinFreeMemory > 0 && conf.MaxBlockLimit > 0 && uint64(cfg.PartSize) > conf.MaxBlockLimit {
		cfg.PartSize = int(conf.MaxBlockLimit)
	}
	if cfg.HttpClient == nil {
		cfg.HttpClient = DefaultHttpRequestFunc
	}

	priority := getDownloadPriority(ctx)
	started := time.Now()
	partSize := int64(cfg.PartSize)
	firstPartSize := min(partSize, params.Range.Length)
	if cfg.Adaptive {
		firstPartSize = min(firstPartSize, utils.MB)
	}
	partCount := int64(1)
	if remaining := params.Range.Length - firstPartSize; remaining > 0 {
		partCount = 2 + (remaining-1)/partSize
	}
	var playback playbackSizing
	if cfg.Adaptive && priority == priorityPlayback {
		// The count is an upper bound for concurrency during startup. The
		// range end, rather than a precomputed part count, ends the download.
		partCount = 1 + (params.Range.Length-1)/firstPartSize
		playback = newPlaybackSizing(ctx, started, params.Range, firstPartSize)
	}
	maximum := cfg.Concurrency
	if cfg.Adaptive && cfg.MaxConcurrency > 0 {
		maximum = cfg.MaxConcurrency
	}
	maximum = int(min(int64(maximum), partCount))
	minimum := min(max(1, cfg.MinConcurrency), maximum)
	target := max(minimum, min(cfg.Concurrency, maximum))

	d := &downloader{
		cfg:           cfg,
		params:        params,
		started:       started,
		priority:      priority,
		promoted:      promotionSignal(ctx),
		parts:         make(map[int]*downloadPart),
		bodies:        make(map[*downloadBody]struct{}),
		waiting:       make(map[int]struct{}),
		changed:       make(chan struct{}),
		nextStart:     params.Range.Start,
		end:           params.Range.Start + params.Range.Length,
		buffered:      partCount > 1,
		firstPartSize: firstPartSize,
		playback:      playback,
		control:       concurrencyControl{min: minimum, max: maximum, target: target},
	}
	d.ctx, d.cancel = context.WithCancelCause(ctx)
	// A playback reader must never depend on a background fill that the
	// playback scheduler can pause.
	if c := downloadCache.Load(); c != nil && c.stats.Enabled && params.CacheKey.Valid() &&
		params.CacheKey.size == params.Size && d.priority != priorityPreload {
		d.rangeCache = c
		url := ""
		if !cfg.CacheStableContent {
			url = params.URL
		}
		d.representation = cacheRepresentation(params.CacheKey, params.HeaderRef, url)
	}

	if d.buffered {
		var err error
		d.cache, err = hcache.NewHybridCache(uint64(cfg.PartSize), uint64(params.Range.Length))
		if err != nil {
			d.cancel(err)
			return nil, err
		}
	}
	d.provider = registerDownloadProvider(cfg.Driver, d.priority)
	d.control.sampleAt = d.started
	registerDownload(d)
	if request, ok := ctx.Value(playbackSessionKey{}).(playbackRequest); ok && priority != priorityPreload {
		d.session, d.sessionDriver = request.session, request.driver
		d.session.attach(d)
	}
	context.AfterFunc(d.ctx, d.cleanup)

	d.mu.Lock()
	part, err := d.newPartLocked()
	d.mu.Unlock()
	if err != nil {
		d.cancel(err)
		d.cleanup()
		return nil, err
	}

	// Start with the first needed range, so an upstream HTTP error is
	// available to the caller before it commits a downstream response.
	body, err := d.open(part)
	if err != nil {
		d.cancel(err)
		d.cleanup()
		return nil, err
	}
	if !d.buffered {
		return &singleDownloadReader{d: d, part: part, body: body}, nil
	}

	go d.copyPart(part, body)
	d.mu.Lock()
	d.readStarted = true
	d.fillLocked()
	d.mu.Unlock()
	return &multiDownloadReader{d: d, part: part}, nil
}

type downloader struct {
	cfg            Downloader
	ctx            context.Context
	cancel         context.CancelCauseFunc
	params         HttpRequestParams
	started        time.Time
	priority       downloadPriority
	promoted       <-chan struct{}
	provider       *downloadProvider
	id             uint64
	session        *playbackSession
	sessionDriver  string
	rangeCache     *rangeCache
	representation DownloadCacheRepresentation

	mu            sync.Mutex
	changed       chan struct{}
	cache         *hcache.HybridCache
	parts         map[int]*downloadPart
	free          []*buffer.PipeBuffer
	bodies        map[*downloadBody]struct{}
	waiting       map[int]struct{}
	nextID        int
	nextStart     int64
	end           int64
	buffered      bool
	readStarted   bool
	firstPartSize int64
	playback      playbackSizing
	occupied      int
	active        int
	shared        int
	cleaned       bool
	cooldown      time.Time
	control       concurrencyControl
	guided        playbackScheduleCap

	bytes     int64
	readBytes int64
	ttfb      time.Duration
	retries   int
	throttles int
	speed     downloadRate

	refreshMu   sync.Mutex
	linkVersion int
	refreshUsed bool
	refreshErr  error
	cleanOnce   sync.Once
}

type downloadPart struct {
	id   int
	buf  *buffer.PipeBuffer
	done chan struct{}

	left      http_range.Range // owned by the worker or the single reader
	retry     int              // transient retry budget
	notBefore time.Time

	start    int64
	size     int64
	received int64        // protected by downloader.mu
	state    string       // protected by downloader.mu
	speed    downloadRate // protected by downloader.mu
}

func (d *downloader) newPartLocked() (*downloadPart, error) {
	size := int64(d.cfg.PartSize)
	r := d.params.Range
	switch {
	case d.playback.size > 0:
		size = d.playback.size
	case d.cfg.Adaptive:
		if d.nextID == 0 {
			size = d.firstPartSize
		}
	default:
		// Keep the fixed split: put the remainder first, but borrow from
		// part two if the first would be less than half a block.
		if remainder := r.Length % size; d.buffered && remainder != 0 {
			switch d.nextID {
			case 0:
				size = max(remainder, size/2)
			case 1:
				size -= max(0, size/2-remainder)
			}
		}
	}
	size = min(size, d.end-d.nextStart)
	p := &downloadPart{
		id:    d.nextID,
		start: d.nextStart,
		size:  size,
		left:  http_range.Range{Start: d.nextStart, Length: size},
		done:  make(chan struct{}),
		state: "waiting",
	}
	if d.cache != nil {
		if n := len(d.free); n > 0 {
			p.buf = d.free[n-1]
			d.free = d.free[:n-1]
		} else {
			block, err := d.cache.NextBlock()
			if err != nil {
				return nil, err
			}
			p.buf = buffer.NewPipeBuffer(d.ctx, block)
		}
		if err := p.buf.Reset(int(size)); err != nil {
			_ = p.buf.Close()
			return nil, err
		}
	}
	d.parts[p.id] = p
	if d.playback.size > 0 {
		d.playback.scheduled = int(size)
	}
	d.nextID++
	d.nextStart += size
	return p, nil
}

func (d *downloader) fillLocked() {
	for d.ctx.Err() == nil && d.nextStart < d.end && len(d.parts) < d.scheduleTargetLocked() {
		p, err := d.newPartLocked()
		if err != nil {
			d.cancel(err)
			return
		}
		go d.copyPart(p, nil)
	}
}

func (d *downloader) scheduleTargetLocked() int {
	if d.playback.seeking || d.guided.serial {
		return 1
	}
	if d.guided.saving {
		return max(d.control.min, d.control.target-1)
	}
	return d.control.target
}

func (d *downloader) signalLocked() {
	close(d.changed)
	d.changed = make(chan struct{})
}

// waitForAttempt gates all requests, including retries. When a 429 lowers
// the target, already-open bodies can finish; only the next attempts slow down.
func (d *downloader) waitForAttempt(ctx context.Context, p *downloadPart) error {
	d.mu.Lock()
	d.waiting[p.id] = struct{}{}
	defer func() {
		delete(d.waiting, p.id)
		d.signalLocked()
		d.mu.Unlock()
	}()
	for {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		isFirst := true
		for id := range d.waiting {
			if id < p.id {
				isFirst = false
				break
			}
		}
		delay := time.Until(maxTime(d.cooldown, p.notBefore))
		if delay <= 0 && isFirst && d.occupied < d.scheduleTargetLocked() {
			d.occupied++
			p.state = "waiting"
			return nil
		}
		changed := d.changed
		d.mu.Unlock()
		waitDownload(ctx, changed, delay)
		d.mu.Lock()
	}
}

func (d *downloader) copyPart(p *downloadPart, body *downloadBody) {
	defer close(p.done)
	for {
		var err error
		if body == nil {
			body, err = d.open(p)
			if err != nil {
				d.cancel(err)
				return
			}
		}
		n, writeErr := utils.CopyWithBufferN(p.buf, body, body.length)
		p.left.Start += n
		p.left.Length -= n
		readErr := body.readErr
		spanComplete := body.length == 0
		body.close(spanComplete)
		body = nil

		if p.left.Length == 0 {
			d.mu.Lock()
			p.state = "ready"
			d.mu.Unlock()
			return
		}
		if spanComplete {
			continue
		}
		if readErr == nil {
			d.cancel(writeErr)
			return
		}
		if err = d.retryPart(p, readErr, retryBackoff(p.retry)); err != nil {
			d.cancel(err)
			return
		}
	}
}

func (d *downloader) consume(n int) {
	if n > 0 {
		d.mu.Lock()
		d.readBytes += int64(n)
		d.mu.Unlock()
	}
}

func (d *downloader) cleanup() {
	d.cleanOnce.Do(func() {
		d.mu.Lock()
		if errors.Is(context.Cause(d.ctx), context.Canceled) {
			d.playback.abandon(time.Now(), d.started, d.params.Range, d.readBytes)
		}
		bodies := make([]*downloadBody, 0, len(d.bodies))
		for body := range d.bodies {
			bodies = append(bodies, body)
		}
		bufs := d.free
		for _, p := range d.parts {
			if p.buf != nil {
				bufs = append(bufs, p.buf)
			}
		}
		cache := d.cache
		d.cache = nil
		d.mu.Unlock()

		for _, body := range bodies {
			body.close(false)
		}
		for _, buf := range bufs {
			_ = buf.Close()
		}
		if cache != nil {
			_ = cache.Close()
		}
		d.mu.Lock()
		d.cleaned = true
		idle := d.shared == 0
		d.mu.Unlock()
		if idle {
			d.unregister()
		}
	})
}

// A cache fill can keep serving other readers after the download that
// started it closes. Keep its upstream counters registered until it stops.
func (d *downloader) retainShared() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := context.Cause(d.ctx); err != nil {
		return err
	}
	d.shared++
	return nil
}

func (d *downloader) releaseShared() {
	d.mu.Lock()
	d.shared--
	idle := d.cleaned && d.shared == 0
	d.mu.Unlock()
	if idle {
		d.unregister()
	}
}

func (d *downloader) unregister() {
	unregisterDownloadProvider(d.cfg.Driver, d.priority, d.provider)
	unregisterDownload(d.id)
	if d.session != nil {
		d.session.detach(d)
	}
}

func (d *downloader) close() error {
	cause := context.Cause(d.ctx)
	d.mu.Lock()
	incomplete := d.readBytes != d.params.Range.Length
	d.mu.Unlock()
	d.cancel(context.Canceled)
	d.cleanup()
	if cause == nil && d.buffered && incomplete {
		return errors.New("interrupted")
	}
	if errors.Is(cause, context.Canceled) {
		return nil
	}
	return cause
}

type multiDownloadReader struct {
	d    *downloader
	part *downloadPart
}

func (r *multiDownloadReader) Read(dst []byte) (int, error) {
	for r.part != nil {
		endWait := r.d.beginPlaybackWait(r.part)
		n, err := r.part.buf.Read(dst)
		if endWait != nil {
			endWait()
		}
		r.d.consume(n)
		if err != io.EOF {
			if cause := context.Cause(r.d.ctx); err != nil && cause != nil {
				err = cause
			}
			return n, err
		}
		part := r.part
		select {
		case <-part.done:
		case <-r.d.ctx.Done():
			return n, context.Cause(r.d.ctx)
		}
		r.d.mu.Lock()
		finished := part.start+part.size == r.d.end
		if r.d.ctx.Err() == nil {
			delete(r.d.parts, part.id)
			r.d.free = append(r.d.free, part.buf)
			if !finished {
				r.d.updatePlaybackSizingLocked(time.Now())
				r.d.fillLocked()
			}
		}
		r.part = r.d.parts[part.id+1]
		r.d.mu.Unlock()
		if finished {
			r.d.cancel(nil)
			return n, io.EOF
		}
		if cause := context.Cause(r.d.ctx); cause != nil {
			return n, cause
		}
		if n != 0 {
			return n, nil
		}
	}
	if cause := context.Cause(r.d.ctx); cause != nil && !errors.Is(cause, context.Canceled) {
		return 0, cause
	}
	return 0, io.EOF
}

func (r *multiDownloadReader) Close() error { return r.d.close() }

type singleDownloadReader struct {
	d    *downloader
	part *downloadPart
	body *downloadBody
}

func (r *singleDownloadReader) Read(dst []byte) (int, error) {
	p := r.part
	if p.left.Length == 0 {
		return 0, io.EOF
	}
	if len(dst) == 0 {
		return 0, nil
	}
	for {
		if cause := context.Cause(r.d.ctx); cause != nil {
			return 0, cause
		}
		if r.body == nil {
			b, err := r.d.open(p)
			if err != nil {
				r.d.cancel(err)
				return 0, err
			}
			r.body = b
		}
		endWait := r.d.beginPlaybackWait(p)
		n, err := r.body.Read(dst[:min(int64(len(dst)), r.body.length)])
		if endWait != nil {
			endWait()
		}
		p.left.Start += int64(n)
		p.left.Length -= int64(n)
		r.d.consume(n)
		if p.left.Length == 0 {
			r.body.close(true)
			r.d.cancel(nil)
			return n, io.EOF
		}
		if r.body.length == 0 {
			r.body.close(true)
			r.body = nil
			err = nil
		}
		if err != nil {
			r.body.close(false)
			r.body = nil
			err = r.d.retryPart(p, err, retryBackoff(p.retry))
			if err != nil {
				r.d.cancel(err)
				return n, err
			}
		}
		if n > 0 || r.body != nil {
			return n, nil
		}
	}
}

func (r *singleDownloadReader) Close() error { return r.d.close() }

func validateDownloadRange(resp *http.Response, want http_range.Range, total int64) error {
	contentRange := resp.Header.Get("Content-Range")
	if contentRange == "" {
		if resp.StatusCode == http.StatusOK && want.Start == 0 && want.Length == total &&
			(resp.ContentLength < 0 || resp.ContentLength == total) {
			return nil
		}
		return errors.New("upstream did not return the requested range")
	}

	if resp.StatusCode != http.StatusPartialContent || (resp.ContentLength >= 0 && resp.ContentLength != want.Length) {
		return errors.New("inconsistent upstream partial response")
	}
	_, totalStr, haveTotal := strings.Cut(contentRange, "/")
	if !haveTotal {
		return errors.New("invalid upstream content range")
	}
	start, end, err := http_range.ParseContentRange(contentRange)
	if err != nil || start != want.Start || end != want.Start+want.Length-1 {
		return errors.New("upstream returned a different range")
	}
	reported, err := strconv.ParseInt(totalStr, 10, 64)
	if err != nil || reported != total {
		return fmt.Errorf("upstream range size differs from expected file size %d", total)
	}
	return nil
}

func DefaultHttpRequestFunc(ctx context.Context, params *HttpRequestParams) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, params.URL, nil)
	if err != nil {
		return nil, errors.New("invalid download request")
	}
	req.Header = http_range.ApplyRangeToHttpHeader(params.Range, params.HeaderRef.Clone())
	resp, err := HttpClient().Do(req)
	var transportErr *url.Error
	if errors.As(err, &transportErr) {
		// Do not propagate signed URLs into proxy error responses or logs.
		err = transportErr.Err
	}
	return resp, err
}

func GetRangeReaderHttpRequestFunc(rangeReader model.RangeReaderIF) HttpRequestFunc {
	return func(ctx context.Context, params *HttpRequestParams) (*http.Response, error) {
		rc, err := rangeReader.RangeRead(ctx, params.Range)
		if err != nil {
			return nil, err
		}
		return &http.Response{
			StatusCode: http.StatusPartialContent,
			Status:     http.StatusText(http.StatusPartialContent),
			Body:       rc,
			Header: http.Header{
				"Content-Range": {params.Range.ContentRange(params.Size)},
			},
			ContentLength: params.Range.Length,
		}, nil
	}
}
