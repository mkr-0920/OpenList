package op

import (
	"errors"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/cache"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
)

var errConflictingLinkLifecycle = errors.New("invalid link lifecycle: expiration cannot be combined with owned closers or RequireReference")

type linkCachePolicy struct {
	expiration       *time.Duration
	requireReference bool
}

func admitLink(link *model.Link, obj model.Obj) (*objWithLink, error) {
	if link.Expiration != nil && (link.RequireReference || link.SyncClosers.Length() > 0) {
		return nil, errors.Join(errConflictingLinkLifecycle, link.Close())
	}
	return &objWithLink{
		link: link,
		obj:  obj,
		policy: linkCachePolicy{
			expiration:       link.Expiration,
			requireReference: link.RequireReference,
		},
	}, nil
}

func (ol *objWithLink) acquire() bool {
	return ol.policy.expiration != nil ||
		ol.link.SyncClosers.AcquireReference() || !ol.policy.requireReference
}

func (ol *objWithLink) cacheExpiration() cache.Expirable {
	if ol.policy.expiration != nil {
		return cache.ExpirationTime(time.Now().Add(*ol.policy.expiration))
	}
	return &ol.link.SyncClosers
}

func (ol *objWithLink) matchesSource(source *model.Storage) bool {
	return ol.link.Source == source && ol.link.SourceModified.Equal(source.Modified)
}

// Some drivers only expose hashes when signing a link. Compare hashes when
// both file snapshots have them, and use listing metadata in either case.
func sameDownloadFile(previous, current model.Obj) bool {
	if current.IsDir() || previous.GetID() != current.GetID() || previous.GetSize() != current.GetSize() ||
		!previous.ModTime().Equal(current.ModTime()) {
		return false
	}
	hashes := current.GetHash()
	for kind, before := range previous.GetHash().All() {
		if after := hashes.GetHash(kind); before != "" && after != "" && before != after {
			return false
		}
	}
	return true
}
