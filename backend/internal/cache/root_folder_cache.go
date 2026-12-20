package cache

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	"golang.org/x/sync/singleflight"
)

const (
	rootFolderRedisPrefix = "disk:meta:root_folder:"
	rootFolderL1TTL       = 10 * time.Minute
	rootFolderL2TTL       = 30 * time.Minute
)

// RootFolderInfo 缓存用户根目录的只读元信息（ID、名称、创建时间），避免首页请求重复查库。
type RootFolderInfo struct {
	ID        uint64    `json:"id"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
}

type rootL1Entry struct {
	info      RootFolderInfo
	expiresAt time.Time
}

// RootFolderCache 实现 L1 内存 + L2 Redis + singleflight 根目录缓存（对齐 Java RootFolderCache）。
type RootFolderCache struct {
	redis   redis.UniversalClient
	mu      sync.RWMutex
	l1      map[uint64]rootL1Entry
	sfGroup singleflight.Group
}

func NewRootFolderCache(redisClient redis.UniversalClient) *RootFolderCache {
	return &RootFolderCache{
		redis: normalizeRedisClient(redisClient),
		l1:    make(map[uint64]rootL1Entry),
	}
}

func (c *RootFolderCache) GetOrLoadInfo(
	ctx context.Context,
	userID uint64,
	loader func(ctx context.Context) (*RootFolderInfo, error),
) (*RootFolderInfo, error) {
	if c == nil || userID == 0 {
		return loader(ctx)
	}
	if info, ok := c.getL1(userID); ok {
		return &info, nil
	}
	v, err, _ := c.sfGroup.Do(strconv.FormatUint(userID, 10), func() (any, error) {
		if info, ok := c.getL1(userID); ok {
			return &info, nil
		}
		if c.redis != nil {
			if raw, err := c.redis.Get(ctx, fmt.Sprintf("%s%d", rootFolderRedisPrefix, userID)).Bytes(); err == nil && len(raw) > 0 {
				var cached RootFolderInfo
				if json.Unmarshal(raw, &cached) == nil && cached.ID > 0 {
					c.setL1(userID, cached)
					return &cached, nil
				}
			}
		}
		loaded, loadErr := loader(ctx)
		if loadErr != nil || loaded == nil || loaded.ID == 0 {
			return loaded, loadErr
		}
		c.setL1(userID, *loaded)
		if c.redis != nil {
			if raw, mErr := json.Marshal(*loaded); mErr == nil {
				_ = c.redis.Set(ctx, fmt.Sprintf("%s%d", rootFolderRedisPrefix, userID), raw, rootFolderL2TTL).Err()
			}
		}
		return loaded, nil
	})
	if err != nil {
		return nil, err
	}
	if v == nil {
		return nil, nil
	}
	info := v.(*RootFolderInfo)
	copyInfo := *info
	return &copyInfo, nil
}

func (c *RootFolderCache) GetOrLoad(
	ctx context.Context,
	userID uint64,
	loader func(ctx context.Context) (uint64, error),
) (uint64, error) {
	info, err := c.GetOrLoadInfo(ctx, userID, func(loadCtx context.Context) (*RootFolderInfo, error) {
		id, err := loader(loadCtx)
		if err != nil || id == 0 {
			return nil, err
		}
		return &RootFolderInfo{ID: id}, nil
	})
	if err != nil || info == nil {
		return 0, err
	}
	return info.ID, nil
}

func (c *RootFolderCache) Evict(ctx context.Context, userID uint64) {
	if c == nil || userID == 0 {
		return
	}
	c.mu.Lock()
	delete(c.l1, userID)
	c.mu.Unlock()
	if c.redis != nil {
		_ = c.redis.Del(ctx, fmt.Sprintf("%s%d", rootFolderRedisPrefix, userID)).Err()
	}
}

func (c *RootFolderCache) getL1(userID uint64) (RootFolderInfo, bool) {
	c.mu.RLock()
	entry, ok := c.l1[userID]
	c.mu.RUnlock()
	if !ok || time.Now().After(entry.expiresAt) {
		return RootFolderInfo{}, false
	}
	return entry.info, true
}

func (c *RootFolderCache) setL1(userID uint64, info RootFolderInfo) {
	c.mu.Lock()
	if len(c.l1) > 10000 {
		c.l1 = make(map[uint64]rootL1Entry)
	}
	c.l1[userID] = rootL1Entry{info: info, expiresAt: time.Now().Add(rootFolderL1TTL)}
	c.mu.Unlock()
}
