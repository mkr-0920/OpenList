package preload

import (
	"bytes"
	"context"
	"io"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"
)

func (p *reader) RangeRead(ctx context.Context, rng http_range.Range) (io.ReadCloser, error) {
	start, end := rng.Start, rng.Start+rng.Length
	if rng.Length < 0 || end > p.total {
		end = p.total
	}
	if start >= end {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	// common.Proxy only supplies the headers itself for a URL-backed link.
	if p.reqHeader != nil {
		ctx = context.WithValue(ctx, conf.RequestHeaderKey, p.reqHeader)
	}
	s := &segReader{ctx: ctx, owner: p, start: start, pos: start, end: end,
		head: p.head, tail: p.tail, tailStart: p.tailStart}
	mu.Lock()
	if e := lookupLocked(p.cacheKey, p.total); e != nil {
		s.head, s.tail, s.tailStart = e.head, e.tail, e.tailStart
	} else if f := fetching[p.cacheKey]; f != nil && f.ctx.Err() == nil {
		s.fetch = f
		s.joined = start < f.head.end || end > f.tail.start
		if s.joined {
			f.readers++
			if start < f.head.end {
				f.headReaders++
			}
		}
	}
	mu.Unlock()
	if start == 0 {
		p.abandonSkipped(end - start)
	}
	p.maybeFire(start)
	// Preserve the first origin error before the downstream response is
	// committed, but do not open any later origin segment before it is read.
	if _, err := s.prepare(); err != nil {
		_ = s.Close()
		return nil, err
	}
	return s, nil
}

type segReader struct {
	ctx             context.Context
	owner           *reader
	start, pos, end int64
	head, tail      []byte
	tailStart       int64
	fetch           *prefetch
	joined          bool
	cloud           io.ReadCloser
	cloudEnd        int64
}

// prepare returns currently readable memory at pos, or opens just the next
// missing segment. Segments beginning inside an active span wait only until
// a byte is ready or the producer has stopped.
func (s *segReader) prepare() ([]byte, error) {
	if err := context.Cause(s.ctx); err != nil {
		return nil, err
	}
	if s.pos < int64(len(s.head)) {
		return s.head[s.pos:min(s.end, int64(len(s.head)))], nil
	}
	if s.pos >= s.tailStart {
		return s.tail[s.pos-s.tailStart : s.end-s.tailStart], nil
	}
	end := min(s.end, s.tailStart)
	if f := s.fetch; f != nil {
		switch {
		case s.pos < f.head.end:
			end = min(end, f.head.end)
			data, err := f.head.available(s.ctx, s.pos, end)
			if len(data) > 0 || err != nil {
				return data, err
			}
		case s.pos >= f.tail.start:
			f.skipUnstartedTail()
			data, err := f.tail.available(s.ctx, s.pos, end)
			if len(data) > 0 || err != nil {
				return data, err
			}
		default:
			// A speculative tail must not take the sole origin slot while
			// the player waits to open the intervening range.
			if s.owner.reqHeader.Get("Range") != "" {
				f.yieldForMiddle()
			}
			end = min(end, f.tail.start)
		}
	}
	var err error
	s.cloudEnd = end
	s.cloud, err = s.owner.cloud.RangeRead(s.ctx, http_range.Range{Start: s.pos, Length: end - s.pos})
	return nil, err
}

func (s *segReader) Read(b []byte) (int, error) {
	if s.pos >= s.end {
		return 0, io.EOF
	}
	if len(b) == 0 {
		return 0, nil
	}
	if err := context.Cause(s.ctx); err != nil {
		return 0, err
	}
	var n int
	var err error
	if s.cloud == nil {
		var data []byte
		data, err = s.prepare()
		if err != nil {
			return 0, err
		}
		n = copy(b, data)
	}
	if s.cloud != nil {
		n, err = s.cloud.Read(b[:min(int64(len(b)), s.cloudEnd-s.pos)])
		if s.pos+int64(n) == s.cloudEnd {
			_ = s.cloud.Close()
			s.cloud = nil
			if err == io.EOF {
				err = nil
			}
		} else if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
	}
	s.pos += int64(n)
	if n > 0 {
		s.owner.maybeFire(s.pos)
	}
	return n, err
}

func (s *segReader) Close() error {
	if s.joined {
		mu.Lock()
		s.fetch.readers--
		if s.start < s.fetch.head.end {
			s.fetch.headReaders--
		}
		if s.fetch.readers == 0 && s.pos < s.end {
			s.fetch.cancel()
		}
		mu.Unlock()
		s.joined = false
	}
	if s.cloud != nil {
		return s.cloud.Close()
	}
	return nil
}
