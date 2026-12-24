package op

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"path"
	"sync"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/cache"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
)

// Only drivers that can reissue a URL for the same file opt in.
type linkRefreshDriver interface {
	CanRefreshLink(model.Obj) bool
}

var (
	errLinkNotRefreshable = errors.New("direct link cannot be refreshed")
	errRefreshFileChanged = errors.New("file changed or disappeared before direct link refresh")
	errRefreshLookup      = errors.New("failed to check file for direct link refresh")
	errRefreshSign        = errors.New("failed to reissue direct link")
)

func installLinkRefresh(storage driver.Driver, filePath string, args model.LinkArgs, key, typeKey string, ol *objWithLink) {
	refreshDriver, ok := storage.(linkRefreshDriver)
	if !ok || !refreshDriver.CanRefreshLink(ol.obj) || ol.obj.GetID() == "" || ol.obj.GetSize() < 0 || !directRefreshLink(ol.link, ol.obj.GetSize()) {
		return
	}
	args.Header = args.Header.Clone()
	r := &linkRefresh{
		storage: storage, filePath: utils.FixAndCleanPath(filePath), args: args,
		cache: Cache.linkCache, key: key, typeKey: typeKey,
	}
	r.attach(ol)
}

func (r *linkRefresh) attach(ol *objWithLink) {
	r.original = ol
	r.url, r.id, r.size, r.modified = ol.link.URL, ol.obj.GetID(), ol.obj.GetSize(), ol.obj.ModTime()
	ol.link.Refresh = r.refresh
}

func directRefreshLink(link *model.Link, size int64) bool {
	if link == nil || link.RangeReader != nil || link.RequireReference || link.SyncClosers.Length() != 0 ||
		(link.ContentLength > 0 && link.ContentLength != size) {
		return false
	}
	u, err := url.Parse(link.URL)
	return err == nil && u.Host != "" && u.User == nil && (u.Scheme == "http" || u.Scheme == "https")
}

type linkRefresh struct {
	storage  driver.Driver
	filePath string
	args     model.LinkArgs
	cache    *cache.TypedCache[*objWithLink]
	key      string
	typeKey  string
	original *objWithLink
	url      string
	id       string
	size     int64
	modified time.Time

	mu      sync.Mutex
	attempt *linkRefreshAttempt
}

type linkRefreshAttempt struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int

	url    string
	header http.Header
	err    error
}

func (r *linkRefresh) refresh(ctx context.Context, failedURL string, status int) (string, http.Header, error) {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusGone:
	default:
		return "", nil, errLinkNotRefreshable
	}
	if failedURL != r.url {
		return "", nil, errLinkNotRefreshable
	}
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}

	r.mu.Lock()
	attempt := r.attempt
	if attempt == nil {
		// The work belongs to all callers, not the first request to notice expiry.
		workCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		attempt = &linkRefreshAttempt{done: make(chan struct{}), cancel: cancel}
		r.attempt = attempt
		go r.reissue(workCtx, attempt)
	}
	attempt.waiters++
	r.mu.Unlock()

	select {
	case <-attempt.done:
		if err := ctx.Err(); err != nil {
			return "", nil, err
		}
		return attempt.url, attempt.header.Clone(), attempt.err
	case <-ctx.Done():
		r.mu.Lock()
		attempt.waiters--
		if attempt.waiters == 0 && r.attempt == attempt {
			select {
			case <-attempt.done:
			default:
				r.attempt = nil
				attempt.cancel()
			}
		}
		r.mu.Unlock()
		return "", nil, ctx.Err()
	}
}

func (r *linkRefresh) reissue(ctx context.Context, attempt *linkRefreshAttempt) {
	next, err := r.getFreshLink(ctx)

	r.mu.Lock()
	defer r.mu.Unlock()
	defer close(attempt.done)
	defer attempt.cancel()
	if ctx.Err() != nil {
		return
	}
	attempt.err = err
	if err != nil {
		r.attempt = nil
		return
	}

	// Invalidation or a newer cache lookup may have already replaced this entry.
	r.cache.ReplaceType(r.key, r.typeKey, func(current *objWithLink) bool {
		return current == r.original
	}, next, next.cacheExpiration())
	attempt.url, attempt.header = next.link.URL, next.link.Header.Clone()
}

func (r *linkRefresh) getFreshLink(ctx context.Context) (*objWithLink, error) {
	source := r.storage.GetStorage()
	if !r.original.matchesSource(source) || (r.storage.Config().CheckStatus && source.Status != WORK) {
		return nil, errRefreshLookup
	}
	dir, name := path.Split(r.filePath)
	parent, err := GetUnwrap(ctx, r.storage, dir)
	if err != nil || !parent.IsDir() {
		return nil, errRefreshLookup
	}
	// Read fresh file metadata, without replacing the directory cache or running hooks.
	files, err := r.storage.List(ctx, parent, model.ListArgs{Refresh: true, SkipHook: true})
	if err != nil {
		return nil, errRefreshLookup
	}
	for _, file := range files {
		if wrapObjName(r.storage, file).GetName() != name {
			continue
		}
		if file.IsDir() || file.GetID() != r.id || file.GetSize() != r.size || !file.ModTime().Equal(r.modified) ||
			!r.storage.(linkRefreshDriver).CanRefreshLink(file) {
			return nil, errRefreshFileChanged
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		link, err := r.storage.Link(ctx, file, r.args)
		if err != nil {
			// Driver errors may contain the original URL or credentials.
			return nil, errRefreshSign
		}
		if !directRefreshLink(link, r.size) || (r.original.link.DownloadPolicy.StableContent && !link.DownloadPolicy.StableContent) {
			if link != nil {
				_ = link.Close()
			}
			return nil, errRefreshSign
		}
		if !sameDownloadFile(r.original.obj, file) {
			_ = link.Close()
			return nil, errRefreshFileChanged
		}
		if !r.original.matchesSource(r.storage.GetStorage()) {
			_ = link.Close()
			return nil, errRefreshLookup
		}
		link.Source, link.SourceModified = source, r.original.link.SourceModified
		next, err := admitLink(link, file)
		if err != nil {
			return nil, errRefreshSign
		}
		refresh := &linkRefresh{storage: r.storage, filePath: r.filePath, args: r.args, cache: r.cache, key: r.key, typeKey: r.typeKey}
		refresh.attach(next)
		return next, nil
	}
	return nil, errRefreshFileChanged
}
