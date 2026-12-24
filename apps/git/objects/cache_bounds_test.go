package objects

import (
	"fmt"
	"testing"
)

func TestConfiguredCacheBytesDefaultsAndOverrides(t *testing.T) {
	t.Setenv("GIT_BLOCK_CACHE_BYTES", "")
	t.Setenv("GIT_LOC_CACHE_BYTES", "")

	blockBytes, locBytes := configuredCacheBytes()
	if blockBytes != 16<<20 {
		t.Fatalf("default blockBytes = %d, want %d (16 MiB)", blockBytes, 16<<20)
	}
	if locBytes != 4<<20 {
		t.Fatalf("default locBytes = %d, want %d (4 MiB)", locBytes, 4<<20)
	}
	// Each shard must hold at least one full pack block so reads are cacheable.
	if blockBytes/shards < blockSize {
		t.Fatalf("per-shard block cap %d < blockSize %d", blockBytes/shards, blockSize)
	}

	t.Setenv("GIT_BLOCK_CACHE_BYTES", "0")
	t.Setenv("GIT_LOC_CACHE_BYTES", "-1024")
	blockBytes, locBytes = configuredCacheBytes()
	if blockBytes != 0 || locBytes != 0 {
		t.Fatalf("zero/negative override got (%d, %d), want (0, 0)", blockBytes, locBytes)
	}

	t.Setenv("GIT_BLOCK_CACHE_BYTES", "67108864")
	t.Setenv("GIT_LOC_CACHE_BYTES", "16777216")
	blockBytes, locBytes = configuredCacheBytes()
	if blockBytes != 64<<20 || locBytes != 16<<20 {
		t.Fatalf("explicit override got (%d, %d), want (%d, %d)", blockBytes, locBytes, 64<<20, 16<<20)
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
