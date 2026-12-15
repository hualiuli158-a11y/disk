-- 分布式配额原子预扣（Redis 原子脚本，阶段 2 接入）
-- KEYS[1]: 用户已用配额 key (如 disk:quota:used:{userId})
-- ARGV[1]: 本次预计占用字节数
-- ARGV[2]: 用户总配额上限字节数
-- 返回: 1=预扣成功, 0=配额不足, -1=缓存未初始化需回源 MySQL 加载
local used = redis.call('GET', KEYS[1])
if not used then
    return -1
end

local usedNum = tonumber(used)
local delta = tonumber(ARGV[1])
local limit = tonumber(ARGV[2])

if usedNum + delta > limit then
    return 0
end

redis.call('INCRBY', KEYS[1], delta)
return 1
