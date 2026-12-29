local key = KEYS[1]
-- Keep nanosecond timestamps as strings: UnixNano (~61 bits) exceeds Lua 5.1's 53-bit double integer precision.
local clear_before = ARGV[1]
local max_hits = tonumber(ARGV[2])
local score = ARGV[3]
-- Keep member as exact base-10 UnixNano string so oldest() remains rolling-upgrade compatible via strconv.ParseInt.
local member = ARGV[4]
local ttl_sec = tonumber(ARGV[5])

-- Only run ZREMRANGEBYSCORE when expired entries exist so ZADD remains the first write command
-- on new/clean keys and Redis/Valkey still enforce maxmemory (OOM) in legacy Lua mode.
if #redis.call("ZRANGEBYSCORE", key, "-inf", clear_before, "LIMIT", 0, 1) > 0 then
    redis.call("ZREMRANGEBYSCORE", key, "-inf", clear_before)
end

if redis.call("ZSCORE", key, member) then
    redis.call("EXPIRE", key, ttl_sec)
    return 1
end

local count = redis.call("ZCARD", key)
if count >= max_hits then
    return 0
end

redis.call("ZADD", key, score, member)
redis.call("EXPIRE", key, ttl_sec)
return 1
