package net

import (
	"context"
	"crypto/sha256"
	"io"
	"net/http"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
)

// DownloadCacheKey is an in-process identity for a version of a file already
// authorized by the serving endpoint. A zero key disables reuse.
type DownloadCacheKey struct {
	storage            *model.Storage
	storageVersion     time.Time
	path, id, hashes   string
	modified           time.Time
	size               int64
	userID             uint
	userName, basePath string
	passwordVersion    int64
	role               int
	permission         int32
}

func NewDownloadCacheKey(ctx context.Context, path string, file model.Obj, link *model.Link) DownloadCacheKey {
	user, _ := ctx.Value(conf.UserKey).(*model.User)
	if user == nil || user.ID == 0 || user.Disabled || user.IsGuest() ||
		file == nil || file.IsDir() || file.GetSize() <= 0 || file.GetID() == "" ||
		link == nil || link.Source == nil || path == "" ||
		(link.ContentLength > 0 && link.ContentLength != file.GetSize()) {
		return DownloadCacheKey{}
	}
	hashes := ""
	for _, hash := range file.GetHash().Export() {
		if hash != "" {
			hashes = file.GetHash().String()
			break
		}
	}
	modified := file.ModTime()
	if hashes == "" && (modified.IsZero() || modified.Unix() <= 0) {
		return DownloadCacheKey{}
	}
	return DownloadCacheKey{
		storage: link.Source, storageVersion: link.SourceModified.UTC(), path: path, id: file.GetID(),
		hashes: hashes, modified: modified.UTC(), size: file.GetSize(),
		userID: user.ID, userName: user.Username, basePath: user.BasePath,
		passwordVersion: user.PwdTS, role: user.Role, permission: user.Permission,
	}
}

func (k DownloadCacheKey) Valid() bool { return k.storage != nil }

// DownloadCacheRepresentation is the comparable identity of the authorized
// bytes sent by the origin. It retains no raw upstream headers or signed URL.
type DownloadCacheRepresentation struct {
	key     DownloadCacheKey
	variant [sha256.Size]byte
}

func cacheRepresentation(key DownloadCacheKey, header http.Header, url string) DownloadCacheRepresentation {
	h := sha256.New()
	_ = header.WriteSubset(h, map[string]bool{
		"Range":           true,
		"Accept-Encoding": true,
	})
	// WriteSubset emits one line per value; an empty line separates the URL.
	_, _ = io.WriteString(h, "\r\n")
	_, _ = io.WriteString(h, url)
	var variant [sha256.Size]byte
	h.Sum(variant[:0])
	return DownloadCacheRepresentation{key: key, variant: variant}
}

// DownloadCacheVariant applies the same representation isolation to a
// separately managed preload. Only stable URL-backed links qualify.
func DownloadCacheVariant(key DownloadCacheKey, link *model.Link, requestHeaders http.Header) (DownloadCacheRepresentation, bool) {
	if !key.matchesLink(link) || link.RangeReader != nil || !link.DownloadPolicy.StableContent {
		return DownloadCacheRepresentation{}, false
	}
	return cacheRepresentation(key, ProcessHeader(requestHeaders, link.Header), ""), true
}

type cacheScopeContextKey struct{}

func WithDownloadCacheKey(ctx context.Context, key DownloadCacheKey) context.Context {
	return context.WithValue(ctx, cacheScopeContextKey{}, key)
}

func LinkDownloadCacheKey(ctx context.Context, link *model.Link) DownloadCacheKey {
	key, _ := ctx.Value(cacheScopeContextKey{}).(DownloadCacheKey)
	if !key.matchesLink(link) || link.RangeReader != nil || link.RequireReference || link.SyncClosers.Length() != 0 {
		return DownloadCacheKey{}
	}
	return key
}

func (k DownloadCacheKey) matchesLink(link *model.Link) bool {
	return k.Valid() && link != nil && k.storage == link.Source &&
		k.storageVersion.Equal(link.SourceModified)
}
