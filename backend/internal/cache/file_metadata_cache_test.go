package cache

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func TestFileMetadataCache_L1L2AndEvict(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() { _ = client.Close() }()

	c := NewFileMetadataCache(client, nil)
	ctx := context.Background()
	var loads atomic.Int32
	loader := func(context.Context) (*FileDownloadMeta, error) {
		loads.Add(1)
		return &FileDownloadMeta{
			FileID: 10, UserID: 1, Name: "doc.md", Size: 128, SHA256: "abc", StorageKey: "objects/1", UpdatedAt: time.Now().UTC(),
		}, nil
	}

	meta1, err := c.GetOrLoad(ctx, 10, loader)
	if err != nil || meta1.Name != "doc.md" {
		t.Fatalf("first load failed: meta=%+v err=%v", meta1, err)
	}
	// 第二次应命中 L1
	meta2, err := c.GetOrLoad(ctx, 10, loader)
	if err != nil || meta2.Name != "doc.md" || loads.Load() != 1 {
		t.Fatalf("expected L1 hit, loads=%d err=%v", loads.Load(), err)
	}

	// 清空 L1 模拟另一实例，应命中 L2 Redis
	c.mu.Lock()
	delete(c.l1, 10)
	c.mu.Unlock()
	meta3, err := c.GetOrLoad(ctx, 10, loader)
	if err != nil || meta3.Name != "doc.md" || loads.Load() != 1 {
		t.Fatalf("expected L2 hit, loads=%d err=%v", loads.Load(), err)
	}

	// Evict 后必须重新回源
	c.Evict(ctx, 10)
	_, err = c.GetOrLoad(ctx, 10, loader)
	if err != nil || loads.Load() != 2 {
		t.Fatalf("expected DB reload after evict, loads=%d err=%v", loads.Load(), err)
	}
}

func TestCaches_HandleTypedNilRedisClientWithoutPanic(t *testing.T) {
	var typedNil *redis.Client
	ctx := context.Background()

	metaCache := NewFileMetadataCache(typedNil, nil)
	meta, err := metaCache.GetOrLoad(ctx, 7, func(context.Context) (*FileDownloadMeta, error) {
		return &FileDownloadMeta{FileID: 7, Name: "a.txt"}, nil
	})
	if err != nil || meta == nil || meta.Name != "a.txt" {
		t.Fatalf("unexpected meta result: meta=%+v err=%v", meta, err)
	}
	metaCache.Evict(ctx, 7)

	rootCache := NewRootFolderCache(typedNil)
	rootID, err := rootCache.GetOrLoad(ctx, 1, func(context.Context) (uint64, error) {
		return 101, nil
	})
	if err != nil || rootID != 101 {
		t.Fatalf("unexpected root result: id=%d err=%v", rootID, err)
	}
	rootCache.Evict(ctx, 1)
}
