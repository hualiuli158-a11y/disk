package cache

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sync"
	"time"

	"disk/internal/observability"

	"github.com/redis/go-redis/v9"
	"golang.org/x/sync/singleflight"
)

func normalizeRedisClient(client redis.UniversalClient) redis.UniversalClient {
	if client == nil {
		return nil
	}
	v := reflect.ValueOf(client)
	if v.Kind() == reflect.Ptr && v.IsNil() {
		return nil
	}
	return client
}

const (
	defaultL1MaxEntries = 10000
	defaultL1TTL        = 2 * time.Minute
	defaultL2TTL        = 15 * time.Minute
	metaRedisPrefix     = "disk:meta:file:"
)

// FileDownloadMeta 缓存文件下载所需的核心只读元数据，避免每次下载都回源 MySQL JOIN。
type FileDownloadMeta struct {
	PhysicalID uint64    `json:"physical_id"`
	FileID     uint64    `json:"file_id"`
	UserID     uint64    `json:"user_id"`
	FolderID   uint64    `json:"folder_id"`
	Name       string    `json:"name"`
	Size       int64     `json:"size"`
	SHA256     string    `json:"sha256"`
	StorageKey string    `json:"storage_key"`
	UpdatedAt  time.Time `json:"updated_at"`
}

type l1Entry struct {
	value     FileDownloadMeta
	expiresAt time.Time
}

// FileMetadataCache 实现 L1 本地内存 + L2 Redis 二级元数据缓存，并用 singleflight 合并热点回源防击穿。
type FileMetadataCache struct {
	redis   redis.UniversalClient
	metrics *observability.DiskMetrics
	l1TTL   time.Duration
	l2TTL   time.Duration
	maxL1   int

	mu      sync.RWMutex
	l1      map[uint64]l1Entry
	sfGroup singleflight.Group
}

func NewFileMetadataCache(redisClient redis.UniversalClient, metrics *observability.DiskMetrics) *FileMetadataCache {
	return &FileMetadataCache{
		redis:   normalizeRedisClient(redisClient),
		metrics: metrics,
		l1TTL:   defaultL1TTL,
		l2TTL:   defaultL2TTL,
		maxL1:   defaultL1MaxEntries,
		l1:      make(map[uint64]l1Entry),
	}
}

func (c *FileMetadataCache) GetOrLoad(ctx context.Context, fileID uint64, loader func(ctx context.Context) (*FileDownloadMeta, error)) (*FileDownloadMeta, error) {
	if c == nil {
		return loader(ctx)
	}
	if meta, ok := c.getL1(fileID); ok {
		c.metrics.RecordMetadataCache("l1_hit")
		return &meta, nil
	}

	key := fmt.Sprintf("%d", fileID)
	v, err, _ := c.sfGroup.Do(key, func() (any, error) {
		if meta, ok := c.getL1(fileID); ok {
			c.metrics.RecordMetadataCache("l1_hit")
			return &meta, nil
		}
		if meta, ok := c.getL2(ctx, fileID); ok {
			c.setL1(fileID, *meta)
			c.metrics.RecordMetadataCache("l2_hit")
			return meta, nil
		}
		c.metrics.RecordMetadataCache("miss")
		loaded, loadErr := loader(ctx)
		if loadErr != nil || loaded == nil {
			return loaded, loadErr
		}
		c.setL2(ctx, fileID, *loaded)
		c.setL1(fileID, *loaded)
		return loaded, nil
	})
	if err != nil {
		return nil, err
	}
	if v == nil {
		return nil, nil
	}
	meta := v.(*FileDownloadMeta)
	copyMeta := *meta
	return &copyMeta, nil
}

// Evict 主动清理 L1 与 L2 缓存，在文件重命名、移动、编辑内容、恢复版本或删除后调用。
func (c *FileMetadataCache) Evict(ctx context.Context, fileID uint64) {
	if c == nil || fileID == 0 {
		return
	}
	c.mu.Lock()
	delete(c.l1, fileID)
	c.mu.Unlock()
	if c.redis != nil {
		_ = c.redis.Del(ctx, metaRedisPrefix+fmt.Sprintf("%d", fileID)).Err()
	}
}

// EvictMany clears a committed folder deletion in bounded batches.
func (c *FileMetadataCache) EvictMany(ctx context.Context, ids []uint64) {
	if c == nil {
		return
	}
	for len(ids) > 0 {
		batch := ids[:min(len(ids), 500)]
		ids = ids[len(batch):]
		c.mu.Lock()
		for _, id := range batch {
			delete(c.l1, id)
		}
		c.mu.Unlock()
		if c.redis != nil {
			_, _ = c.redis.Pipelined(ctx, func(p redis.Pipeliner) error {
				for _, id := range batch {
					p.Del(ctx, fmt.Sprintf("%s%d", metaRedisPrefix, id))
				}
				return nil
			})
		}
	}
}

func (c *FileMetadataCache) getL1(fileID uint64) (FileDownloadMeta, bool) {
	now := time.Now()
	c.mu.RLock()
	entry, ok := c.l1[fileID]
	c.mu.RUnlock()
	if !ok || now.After(entry.expiresAt) {
		return FileDownloadMeta{}, false
	}
	return entry.value, true
}

func (c *FileMetadataCache) setL1(fileID uint64, meta FileDownloadMeta) {
	now := time.Now()
	c.mu.Lock()
	if len(c.l1) >= c.maxL1 {
		for k, v := range c.l1 {
			if now.After(v.expiresAt) {
				delete(c.l1, k)
			}
		}
		if len(c.l1) >= c.maxL1 {
			c.l1 = make(map[uint64]l1Entry)
		}
	}
	c.l1[fileID] = l1Entry{value: meta, expiresAt: now.Add(c.l1TTL)}
	c.mu.Unlock()
}

func (c *FileMetadataCache) getL2(ctx context.Context, fileID uint64) (*FileDownloadMeta, bool) {
	if c.redis == nil {
		return nil, false
	}
	raw, err := c.redis.Get(ctx, metaRedisPrefix+fmt.Sprintf("%d", fileID)).Bytes()
	if err != nil || len(raw) == 0 {
		return nil, false
	}
	var meta FileDownloadMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return nil, false
	}
	return &meta, true
}

func (c *FileMetadataCache) setL2(ctx context.Context, fileID uint64, meta FileDownloadMeta) {
	if c.redis == nil {
		return
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		return
	}
	_ = c.redis.Set(ctx, metaRedisPrefix+fmt.Sprintf("%d", fileID), raw, c.l2TTL).Err()
}
