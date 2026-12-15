package cache

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func TestRootFolderCache_L1L2AndEvict(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() { _ = client.Close() }()

	c := NewRootFolderCache(client)
	var loads atomic.Int32
	loader := func(context.Context) (uint64, error) {
		loads.Add(1)
		return 88, nil
	}

	id1, err := c.GetOrLoad(context.Background(), 7, loader)
	if err != nil || id1 != 88 || loads.Load() != 1 {
		t.Fatalf("first load failed: id=%d loads=%d err=%v", id1, loads.Load(), err)
	}
	// 清空 L1 命中 L2 Redis
	c.mu.Lock()
	delete(c.l1, 7)
	c.mu.Unlock()
	id2, err := c.GetOrLoad(context.Background(), 7, loader)
	if err != nil || id2 != 88 || loads.Load() != 1 {
		t.Fatalf("expected L2 hit: id=%d loads=%d err=%v", id2, loads.Load(), err)
	}
	c.Evict(context.Background(), 7)
	id3, err := c.GetOrLoad(context.Background(), 7, loader)
	if err != nil || id3 != 88 || loads.Load() != 2 {
		t.Fatalf("expected reload after evict: id=%d loads=%d err=%v", id3, loads.Load(), err)
	}
}
