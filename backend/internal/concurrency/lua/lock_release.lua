-- 仅当锁的持有者 token 与当前请求一致时原子删除，防止超时后误删其他节点的锁
if redis.call('GET', KEYS[1]) == ARGV[1] then
    return redis.call('DEL', KEYS[1])
end
return 0
