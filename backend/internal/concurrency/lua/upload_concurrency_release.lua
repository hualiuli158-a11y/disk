-- 幂等释放指定上传请求的 ZSET 并发租约（仅移除自身 permitToken，绝不误扣其他并发请求）
-- KEYS[1]: 用户并发租约 ZSET key
-- KEYS[2]: 全局并发租约 ZSET key
-- ARGV[1]: 本次请求唯一租约标识 (permitToken)
redis.call('ZREM', KEYS[1], ARGV[1])
redis.call('ZREM', KEYS[2], ARGV[1])
if redis.call('ZCARD', KEYS[1]) == 0 then
    redis.call('DEL', KEYS[1])
end
if redis.call('ZCARD', KEYS[2]) == 0 then
    redis.call('DEL', KEYS[2])
end
return 1
