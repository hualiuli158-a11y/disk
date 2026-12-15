-- 基于 ZSET 独立租约的分布式上传并发准入限流
-- KEYS[1]: 用户并发租约 ZSET key (如 disk:upload:lease:user:{userId})
-- KEYS[2]: 全局并发租约 ZSET key (如 disk:upload:lease:global)
-- ARGV[1]: 单用户并发上限 (如 2)
-- ARGV[2]: 全局并发上限 (如 16)
-- ARGV[3]: 当前时间戳毫秒 (nowMs)
-- ARGV[4]: 本次请求租约到期时间戳毫秒 (expireAtMs)
-- ARGV[5]: 本次请求唯一租约标识 (permitToken)
-- ARGV[6]: ZSET 容器兜底过期秒数 (避免冷 key 长期驻留)
-- 返回: 1=准入成功, 0=单用户超限, -1=全局超限
local userLimit = tonumber(ARGV[1])
local globalLimit = tonumber(ARGV[2])
local nowMs = tonumber(ARGV[3])
local expireAtMs = tonumber(ARGV[4])
local token = ARGV[5]
local containerTtl = tonumber(ARGV[6])

-- 先精准淘汰已过期的死租约（解决某节点崩溃后流量持续刷新全局 TTL 导致泄漏名额永不过期的问题）
redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', nowMs)
redis.call('ZREMRANGEBYSCORE', KEYS[2], '-inf', nowMs)

local userCur = redis.call('ZCARD', KEYS[1])
if userCur >= userLimit then
    return 0
end

local globalCur = redis.call('ZCARD', KEYS[2])
if globalCur >= globalLimit then
    return -1
end

redis.call('ZADD', KEYS[1], expireAtMs, token)
redis.call('EXPIRE', KEYS[1], containerTtl)
redis.call('ZADD', KEYS[2], expireAtMs, token)
redis.call('EXPIRE', KEYS[2], containerTtl)
return 1
