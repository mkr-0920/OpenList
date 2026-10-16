package model

import (
	"testing"
	"time"
)

func TestLinkCloneTransfersOwnershipWithoutCachePolicy(t *testing.T) {
	ttl := time.Minute
	source := &Link{
		URL: "https://example.test/file", Expiration: &ttl,
		PreloadSize: 64 << 20, PreloadDuration: 600, PreloadTrigger: 75, PreloadTailSize: 4 << 20,
	}

	clone := source.Clone()
	if clone.URL != source.URL {
		t.Fatal("clone did not preserve transport data")
	}
	if clone.Expiration != nil {
		t.Fatal("clone inherited source cache policy")
	}
	if clone.PreloadSize != source.PreloadSize || clone.PreloadDuration != source.PreloadDuration ||
		clone.PreloadTrigger != source.PreloadTrigger || clone.PreloadTailSize != source.PreloadTailSize {
		t.Fatal("clone lost next-episode preload settings")
	}
	if err := clone.Close(); err != nil {
		t.Fatal(err)
	}
	if !source.Expired() {
		t.Fatal("closing clone did not release its source")
	}
}
