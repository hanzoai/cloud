package objects

import (
	"fmt"
	"testing"
)

func TestDefaultCacheBounds(t *testing.T) {
	if defaultBlockCacheBytes != 16<<20 {
		t.Fatalf("defaultBlockCacheBytes = %d, want %d (16 MiB)", defaultBlockCacheBytes, 16<<20)
	}
	if defaultLocCacheBytes != 4<<20 {
		t.Fatalf("defaultLocCacheBytes = %d, want %d (4 MiB)", defaultLocCacheBytes, 4<<20)
	}
	// Each shard must hold at least one full pack block so reads are cacheable.
	if defaultBlockCacheBytes/shards < blockSize {
		t.Fatalf("per-shard block cap %d < blockSize %d", defaultBlockCacheBytes/shards, blockSize)
	}
}

func TestLRUZeroCapacityDisablesCaching(t *testing.T) {
	c := newLRU[[]byte](0)
	for i := range 32 {
		c.put(fmt.Sprintf("k-%d", i), nil, 0, 0)
		c.put(fmt.Sprintf("b-%d", i), make([]byte, 128), 128, 0)
	}
	if got := c.bytes(); got != 0 {
		t.Fatalf("zero-cap LRU bytes = %d, want 0", got)
	}
	if _, ok := c.get("k-0"); ok {
		t.Fatal("zero-cap LRU retained zero-cost key")
	}
	if _, ok := c.get("b-0"); ok {
		t.Fatal("zero-cap LRU retained non-zero key")
	}
}
