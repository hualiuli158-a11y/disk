package concurrency

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"math"
	"time"

	"github.com/redis/go-redis/v9"
)

const tokenBucketLua = `
local key = KEYS[1]
local ratePerSec = tonumber(ARGV[1])
local burst = tonumber(ARGV[2])
local nowMs = tonumber(ARGV[3])
local ttlSec = tonumber(ARGV[4])

local data = redis.call('HMGET', key, 'tokens', 'ts')
local tokens = tonumber(data[1])
local ts = tonumber(data[2])
if not tokens or not ts then
    tokens = burst
    ts = nowMs
else
    local elapsedSec = math.max(0, (nowMs - ts) / 1000.0)
    tokens = math.min(burst, tokens + elapsedSec * ratePerSec)
    ts = nowMs
end

if tokens >= 1 then
    tokens = tokens - 1
    redis.call('HSET', key, 'tokens', tostring(tokens), 'ts', tostring(ts))
    redis.call('EXPIRE', key, ttlSec)
    return {1, 0}
end

local waitMs = 60000
if ratePerSec > 0 then
    waitMs = math.ceil(((1 - tokens) / ratePerSec) * 1000)
end
redis.call('HSET', key, 'tokens', tostring(tokens), 'ts', tostring(ts))
redis.call('EXPIRE', key, ttlSec)
return {0, waitMs}
`

var scriptTokenBucket = redis.NewScript(tokenBucketLua)

type LocalRateLimiterFallback interface {
	Allow(key string) (bool, time.Duration)
}

// RedisTokenBucketLimiter 基于 Redis Lua 的分布式令牌桶限流器（对齐 disk-gateway RedisRateLimiter），
// Redis 不可用时自动回退到本地限流器。
type RedisTokenBucketLimiter struct {
	client     redis.UniversalClient
	ratePerSec float64
	burst      float64
	ttlSeconds int
	fallback   LocalRateLimiterFallback
}

func NewRedisTokenBucketLimiter(client redis.UniversalClient, perMinute, burst int, fallback LocalRateLimiterFallback) *RedisTokenBucketLimiter {
	if burst <= 0 {
		burst = 1
	}
	rate := float64(perMinute) / 60.0
	ttl := int(math.Ceil(float64(burst)/math.Max(rate, 0.01))) + 120
	if ttl < 120 {
		ttl = 120
	}
	return &RedisTokenBucketLimiter{
		client:     NormalizeRedisClient(client),
		ratePerSec: rate,
		burst:      float64(burst),
		ttlSeconds: ttl,
		fallback:   fallback,
	}
}

func (l *RedisTokenBucketLimiter) Allow(key string) (bool, time.Duration) {
	if l == nil || l.client == nil {
		if l != nil && l.fallback != nil {
			return l.fallback.Allow(key)
		}
		return true, 0
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	redisKey := "disk:rl:tb:" + key
	res, err := scriptTokenBucket.Run(ctx, l.client, []string{redisKey},
		l.ratePerSec,
		l.burst,
		time.Now().UnixMilli(),
		l.ttlSeconds,
	).Int64Slice()
	if err != nil || len(res) < 2 {
		if l.fallback != nil {
			return l.fallback.Allow(key)
		}
		return true, 0
	}
	if res[0] == 1 {
		return true, 0
	}
	return false, time.Duration(res[1]) * time.Millisecond
}

type LocalLoginAttemptFallback interface {
	Allow(key string) (bool, time.Duration)
	Failure(key string)
	Success(key string)
}

// RedisLoginAttemptGuard 基于 Redis 的分布式登录防爆破守卫（对齐 Java RedisLoginAttemptGuard）。
type RedisLoginAttemptGuard struct {
	client        redis.UniversalClient
	failureLimit  int64
	blockDuration time.Duration
	fallback      LocalLoginAttemptFallback
}

func NewRedisLoginAttemptGuard(
	client redis.UniversalClient,
	failureLimit int,
	blockDuration time.Duration,
	fallback LocalLoginAttemptFallback,
) *RedisLoginAttemptGuard {
	if failureLimit <= 0 {
		failureLimit = 5
	}
	if blockDuration <= 0 {
		blockDuration = 5 * time.Minute
	}
	return &RedisLoginAttemptGuard{
		client:        NormalizeRedisClient(client),
		failureLimit:  int64(failureLimit),
		blockDuration: blockDuration,
		fallback:      fallback,
	}
}

func loginAttemptKeys(rawKey string) (failKey, blockKey string) {
	sum := sha256.Sum256([]byte(rawKey))
	h := hex.EncodeToString(sum[:16])
	return "disk:login:fail:" + h, "disk:login:block:" + h
}

func (g *RedisLoginAttemptGuard) Allow(key string) (bool, time.Duration) {
	if g == nil || g.client == nil {
		if g != nil && g.fallback != nil {
			return g.fallback.Allow(key)
		}
		return true, 0
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_, blockKey := loginAttemptKeys(key)
	ttl, err := g.client.PTTL(ctx, blockKey).Result()
	if err != nil {
		if g.fallback != nil {
			return g.fallback.Allow(key)
		}
		return true, 0
	}
	if ttl > 0 {
		return false, ttl
	}
	return true, 0
}

func (g *RedisLoginAttemptGuard) Failure(key string) {
	if g == nil || g.client == nil {
		if g != nil && g.fallback != nil {
			g.fallback.Failure(key)
		}
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	failKey, blockKey := loginAttemptKeys(key)
	count, err := g.client.Incr(ctx, failKey).Result()
	if err != nil {
		if g.fallback != nil {
			g.fallback.Failure(key)
		}
		return
	}
	if count == 1 {
		_ = g.client.Expire(ctx, failKey, g.blockDuration).Err()
	}
	if count >= g.failureLimit {
		_ = g.client.Set(ctx, blockKey, "1", g.blockDuration).Err()
		_ = g.client.Del(ctx, failKey).Err()
	}
}

func (g *RedisLoginAttemptGuard) Success(key string) {
	if g == nil || g.client == nil {
		if g != nil && g.fallback != nil {
			g.fallback.Success(key)
		}
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	failKey, blockKey := loginAttemptKeys(key)
	_ = g.client.Del(ctx, failKey, blockKey).Err()
	if g.fallback != nil {
		g.fallback.Success(key)
	}
}
