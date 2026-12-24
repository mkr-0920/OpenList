package op

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/model"
)

type refreshTestDriver struct {
	linkLifecycleDriver
	list      func(context.Context) (model.Obj, error)
	sign      func() error
	listCalls atomic.Int32
	stable    bool
}

func (*refreshTestDriver) GetRoot(context.Context) (model.Obj, error) {
	return &model.Object{ID: "root", IsFolder: true}, nil
}

func (*refreshTestDriver) Get(context.Context, string) (model.Obj, error) {
	return &model.Object{ID: "stable-id", Name: "file", Size: 20}, nil
}

func (d *refreshTestDriver) List(ctx context.Context, _ model.Obj, _ model.ListArgs) ([]model.Obj, error) {
	d.listCalls.Add(1)
	file, err := d.list(ctx)
	if err != nil {
		return nil, err
	}
	return []model.Obj{file}, nil
}

func (*refreshTestDriver) CanRefreshLink(model.Obj) bool { return true }

func (d *refreshTestDriver) Link(_ context.Context, _ model.Obj, _ model.LinkArgs) (*model.Link, error) {
	call := d.calls.Add(1)
	if call > 1 && d.sign != nil {
		if err := d.sign(); err != nil {
			return nil, err
		}
	}
	return &model.Link{
		URL:            fmt.Sprintf("https://example.test/file?signature=%d", call),
		Header:         http.Header{"Cookie": {"driver-cookie"}},
		DownloadPolicy: model.DownloadPolicy{StableContent: d.stable},
	}, nil
}

func getRefreshTestLink(t *testing.T, d *refreshTestDriver) *model.Link {
	t.Helper()
	link, _, err := Link(context.Background(), d, "/file", model.LinkArgs{})
	if err != nil {
		t.Fatal(err)
	}
	if link.Refresh == nil {
		t.Fatal("driver opt-in did not install refresh")
	}
	t.Cleanup(func() { _ = link.Close() })
	return link
}

type refreshWaitContext struct {
	context.Context
	waiting chan struct{}
}

func (c refreshWaitContext) Done() <-chan struct{} {
	close(c.waiting)
	return c.Context.Done()
}

func TestLinkRefreshSharesRenewalAndReplacesCache(t *testing.T) {
	resetLinkLifecycleState(t)
	started, finish := make(chan struct{}), make(chan struct{})
	d := &refreshTestDriver{list: func(ctx context.Context) (model.Obj, error) {
		close(started)
		select {
		case <-finish:
			return &model.Object{ID: "stable-id", Name: "file", Size: 20}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}}
	link := getRefreshTestLink(t, d)
	if _, _, err := link.Refresh(context.Background(), link.URL, http.StatusTooManyRequests); !errors.Is(err, errLinkNotRefreshable) {
		t.Fatalf("refresh allowed a throttling response: %v", err)
	}
	if _, _, err := link.Refresh(context.Background(), "https://other.test/file", http.StatusForbidden); !errors.Is(err, errLinkNotRefreshable) {
		t.Fatalf("refresh allowed a different file URL: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancelled := make(chan error, 1)
	go func() {
		_, _, err := link.Refresh(ctx, link.URL, http.StatusForbidden)
		cancelled <- err
	}()
	<-started

	type result struct {
		url    string
		header http.Header
		err    error
	}
	active := make(chan result, 1)
	waiting := make(chan struct{})
	go func() {
		u, h, err := link.Refresh(refreshWaitContext{Context: context.Background(), waiting: waiting}, link.URL, http.StatusForbidden)
		active <- result{u, h, err}
	}()
	<-waiting
	cancel()
	if err := <-cancelled; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled waiter returned %v", err)
	}
	close(finish)
	res := <-active
	if res.err != nil || res.url == "" || res.url == link.URL || res.header.Get("Cookie") != "driver-cookie" {
		t.Fatal("active waiter did not receive the newly signed URL and driver header")
	}
	res.header.Set("Cookie", "caller change")
	next := getRefreshTestLink(t, d)
	if next.URL != res.url || next.Header.Get("Cookie") != "driver-cookie" {
		t.Fatal("cache did not reuse the renewed link with original headers")
	}
	if d.calls.Load() != 2 || d.listCalls.Load() != 1 {
		t.Fatalf("driver link/list calls = %d/%d, want 2/1", d.calls.Load(), d.listCalls.Load())
	}
}

func TestLinkRefreshRejectsChangedFileAndRedactsSigningErrors(t *testing.T) {
	for _, tc := range []struct {
		name     string
		id       string
		size     int64
		modified time.Time
		err      error
		signs    int32
	}{
		{"replaced", "new-id", 20, time.Time{}, errRefreshFileChanged, 1},
		{"resized", "stable-id", 21, time.Time{}, errRefreshFileChanged, 1},
		{"modified without resizing", "stable-id", 20, time.Unix(100, 0), errRefreshFileChanged, 1},
		{"signing failed", "stable-id", 20, time.Time{}, errRefreshSign, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetLinkLifecycleState(t)
			d := &refreshTestDriver{
				list: func(context.Context) (model.Obj, error) {
					return &model.Object{ID: tc.id, Name: "file", Size: tc.size, Modified: tc.modified}, nil
				},
				sign: func() error { return errors.New("credentials: signed URL and cookie") },
			}
			link := getRefreshTestLink(t, d)
			if _, _, err := link.Refresh(context.Background(), link.URL, http.StatusNotFound); err != tc.err {
				t.Fatal("refresh did not return the expected credential-free error")
			}
			if calls := d.calls.Load(); calls != tc.signs {
				t.Fatalf("driver link calls = %d, want %d", calls, tc.signs)
			}
		})
	}
}

func TestLinkRefreshRejectsChangedSourceOrRepresentation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*refreshTestDriver)
		want   error
	}{
		{"mount updated during signing", func(d *refreshTestDriver) { d.Modified = time.Unix(100, 0) }, errRefreshLookup},
		{"replacement no longer serves stable bytes", func(d *refreshTestDriver) { d.stable = false }, errRefreshSign},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetLinkLifecycleState(t)
			d := &refreshTestDriver{
				stable: true,
				list: func(context.Context) (model.Obj, error) {
					return &model.Object{ID: "stable-id", Name: "file", Size: 20}, nil
				},
			}
			d.sign = func() error {
				tc.change(d)
				return nil
			}
			link := getRefreshTestLink(t, d)
			if url, _, err := link.Refresh(context.Background(), link.URL, http.StatusForbidden); url != "" || !errors.Is(err, tc.want) {
				t.Fatalf("refreshed URL %q, err = %v, want no URL and %v", url, err, tc.want)
			}
		})
	}
}

func TestLinkRefreshCancelsUpstreamAfterLastWaiter(t *testing.T) {
	resetLinkLifecycleState(t)
	started, upstreamCanceled := make(chan struct{}), make(chan struct{})
	d := &refreshTestDriver{list: func(ctx context.Context) (model.Obj, error) {
		close(started)
		<-ctx.Done()
		close(upstreamCanceled)
		return nil, ctx.Err()
	}}
	link := getRefreshTestLink(t, d)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, _, err := link.Refresh(ctx, link.URL, http.StatusGone)
		done <- err
	}()
	<-started
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled refresh returned %v", err)
	}
	<-upstreamCanceled
	if d.calls.Load() != 1 {
		t.Fatal("canceled refresh called the signing endpoint")
	}
}
