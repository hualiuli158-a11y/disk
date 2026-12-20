package concurrency

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"fmt"
	"reflect"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

func NormalizeRedisClient(client redis.UniversalClient) redis.UniversalClient {
	if client == nil {
		return nil
	}
	v := reflect.ValueOf(client)
	if v.Kind() == reflect.Ptr && v.IsNil() {
		return nil
	}
	return client
}

//go:embed lua/lock_release.lua
var lockReleaseLua string

//go:embed lua/quota_reserve.lua
var quotaReserveLua string

//go:embed lua/quota_rollback.lua
var quotaRollbackLua string

//go:embed lua/upload_concurrency_acquire.lua
var uploadConcurrencyAcquireLua string

//go:embed lua/upload_concurrency_release.lua
var uploadConcurrencyReleaseLua string

var (
	scriptLockRelease   = redis.NewScript(lockReleaseLua)
	scriptQuotaReserve  = redis.NewScript(quotaReserveLua)
	scriptQuotaRollback = redis.NewScript(quotaRollbackLua)
	scriptUploadAcquire = redis.NewScript(uploadConcurrencyAcquireLua)
	scriptUploadRelease = redis.NewScript(uploadConcurrencyReleaseLua)
)

// DistributedLock 基于 Redis SET NX EX + Lua 原子校验释放的分布式锁（对齐 Java RedisDistributedLock）。
type DistributedLock struct {
	client redis.UniversalClient
}

func NewDistributedLock(client redis.UniversalClient) *DistributedLock {
	return &DistributedLock{client: NormalizeRedisClient(client)}
}

// TryLock 尝试加锁；若 client 为 nil（未启用 Redis）默认返回单机透传 token 保证本地兼容。
func (l *DistributedLock) TryLock(ctx context.Context, key string, ttl time.Duration) (string, bool, error) {
	if l == nil || l.client == nil {
		return "local-passthrough", true, nil
	}
	if ttl <= 0 {
		ttl = 2 * time.Minute
	}
	token := randomToken()
	ok, err := l.client.SetNX(ctx, key, token, ttl).Result()
	if err != nil {
		return "", false, err
	}
	if !ok {
		return "", false, nil
	}
	return token, true, nil
}

// Unlock 仅当持有者 token 匹配时原子释放锁，防止超时后误删其他实例的锁。
func (l *DistributedLock) Unlock(ctx context.Context, key, token string) error {
	if l == nil || l.client == nil || token == "" || token == "local-passthrough" {
		return nil
	}
	_, err := scriptLockRelease.Run(ctx, l.client, []string{key}, token).Result()
	return err
}

// UploadConcurrencyGuard 基于 ZSET 独立租约的分布式上传并发限流（对齐 Java RedisUploadConcurrencyGuard）。
type UploadConcurrencyGuard struct {
	client       redis.UniversalClient
	userLimit    int
	globalLimit  int
	leaseTTL     time.Duration
	containerTTL time.Duration
}

const (
	UploadAcquireAllowed       = 1
	UploadAcquireUserLimited   = 0
	UploadAcquireGlobalLimited = -1
	defaultUploadLeaseTTL      = 30 * time.Minute
	defaultUploadContainerTTL  = 35 * time.Minute
)

func NewUploadConcurrencyGuard(client redis.UniversalClient, userLimit, globalLimit int) *UploadConcurrencyGuard {
	if userLimit <= 0 {
		userLimit = 2
	}
	if globalLimit <= 0 {
		globalLimit = 16
	}
	return &UploadConcurrencyGuard{
		client:       NormalizeRedisClient(client),
		userLimit:    userLimit,
		globalLimit:  globalLimit,
		leaseTTL:     defaultUploadLeaseTTL,
		containerTTL: defaultUploadContainerTTL,
	}
}

func (g *UploadConcurrencyGuard) Acquire(ctx context.Context, userID uint64) (permitToken string, status int, err error) {
	if g == nil || g.client == nil {
		return "", UploadAcquireAllowed, nil
	}
	token := randomToken()
	nowMs := time.Now().UnixMilli()
	expireAtMs := nowMs + g.leaseTTL.Milliseconds()
	keys := []string{
		fmt.Sprintf("disk:upload:lease:user:%d", userID),
		"disk:upload:lease:global",
	}
	res, err := scriptUploadAcquire.Run(ctx, g.client, keys,
		g.userLimit,
		g.globalLimit,
		nowMs,
		expireAtMs,
		token,
		int(g.containerTTL.Seconds()),
	).Int()
	if err != nil {
		// Redis 故障时降级放行，避免缓存不可用拖垮主上传链路
		return "", UploadAcquireAllowed, err
	}
	if res != UploadAcquireAllowed {
		return "", res, nil
	}
	return token, UploadAcquireAllowed, nil
}

func (g *UploadConcurrencyGuard) Release(ctx context.Context, userID uint64, permitToken string) error {
	if g == nil || g.client == nil || permitToken == "" {
		return nil
	}
	keys := []string{
		fmt.Sprintf("disk:upload:lease:user:%d", userID),
		"disk:upload:lease:global",
	}
	_, err := scriptUploadRelease.Run(ctx, g.client, keys, permitToken).Result()
	return err
}

// QuotaGuard 基于 Redis Lua 原子脚本的分布式配额前置预扣与回滚（对齐 Java RedisQuotaGuard）。
type QuotaGuard struct {
	client   redis.UniversalClient
	cacheTTL time.Duration
}

func NewQuotaGuard(client redis.UniversalClient) *QuotaGuard {
	return &QuotaGuard{
		client:   NormalizeRedisClient(client),
		cacheTTL: 10 * time.Minute,
	}
}

func quotaKey(userID uint64) string {
	return fmt.Sprintf("disk:quota:used:%d", userID)
}

// Reserve 原子预扣配额；缓存未命中时通过 loadUsed 回源 MySQL 并使用 SET NX 初始化后重试一次。
// 返回 reserved=true 表示已在 Redis 预扣（后续失败需调用 Rollback）；allowed=false 表示配额不足。
func (g *QuotaGuard) Reserve(
	ctx context.Context,
	userID uint64,
	delta int64,
	quotaLimit int64,
	loadUsed func(ctx context.Context) (int64, error),
) (allowed bool, reserved bool, err error) {
	if g == nil || g.client == nil || delta <= 0 {
		return true, false, nil
	}
	key := quotaKey(userID)
	res, err := scriptQuotaReserve.Run(ctx, g.client, []string{key}, delta, quotaLimit).Int()
	if err != nil {
		// 缓存异常降级放行，依赖 MySQL 原子 UPDATE 兜底
		return true, false, err
	}
	if res == -1 && loadUsed != nil {
		used, loadErr := loadUsed(ctx)
		if loadErr != nil {
			return true, false, loadErr
		}
		// SET NX 防止并发回源时旧值覆盖已预扣的新值
		_, _ = g.client.SetNX(ctx, key, strconv.FormatInt(used, 10), g.cacheTTL).Result()
		res, err = scriptQuotaReserve.Run(ctx, g.client, []string{key}, delta, quotaLimit).Int()
		if err != nil {
			return true, false, err
		}
	}
	if res == 0 {
		return false, false, nil
	}
	return true, res == 1, nil
}

func (g *QuotaGuard) Rollback(ctx context.Context, userID uint64, delta int64) error {
	if g == nil || g.client == nil || delta <= 0 {
		return nil
	}
	_, err := scriptQuotaRollback.Run(ctx, g.client, []string{quotaKey(userID)}, delta).Result()
	return err
}

func (g *QuotaGuard) Evict(ctx context.Context, userID uint64) error {
	if g == nil || g.client == nil {
		return nil
	}
	return g.client.Del(ctx, quotaKey(userID)).Err()
}

func randomToken() string {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(raw[:])
}
