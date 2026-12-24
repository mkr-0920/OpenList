package net

// SamePlaybackScope compares the caller, source and request variant across
// episodes. It is for cancelling speculative work, not for reusing bytes.
func (r DownloadCacheRepresentation) SamePlaybackScope(other DownloadCacheRepresentation) bool {
	a, b := r.key, other.key
	return a.Valid() && b.Valid() && r.variant == other.variant &&
		a.storage == b.storage && a.storageVersion.Equal(b.storageVersion) &&
		a.userID == b.userID && a.userName == b.userName && a.basePath == b.basePath &&
		a.passwordVersion == b.passwordVersion && a.role == b.role && a.permission == b.permission
}
