package harnesslease

import "github.com/redis/go-redis/v9"

const luaNowMs = `
local t = redis.call('TIME')
local now_ms = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
`

var (
	acquireScript = redis.NewScript(luaNowMs + `
local deadline = now_ms + tonumber(ARGV[1])
redis.call('ZADD', KEYS[1], deadline, ARGV[2])
return deadline
`)

	renewBatchScript = redis.NewScript(luaNowMs + `
local deadline = now_ms + tonumber(ARGV[1])
local res = {}
for i = 2, #ARGV do
	if redis.call('ZSCORE', KEYS[1], ARGV[i]) then
		redis.call('ZADD', KEYS[1], deadline, ARGV[i])
		res[i - 1] = 1
	else
		res[i - 1] = 0
	end
end
return res
`)

	sweepBatchScript = redis.NewScript(luaNowMs + `
return redis.call('ZRANGEBYSCORE', KEYS[1], '-inf', now_ms, 'LIMIT', 0, tonumber(ARGV[1]))
`)

	checkAliveScript = redis.NewScript(`
local res = {}
for i = 1, #ARGV do
	if redis.call('ZSCORE', KEYS[1], ARGV[i]) then
		res[i] = 1
	else
		res[i] = 0
	end
end
return res
`)

	renewLeaderScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then
	return redis.call('PEXPIRE', KEYS[1], tonumber(ARGV[2]))
end
return 0
`)

	tryLeadScript = redis.NewScript(`
local cur = redis.call('GET', KEYS[1])
if not cur or cur == ARGV[1] then
	redis.call('SET', KEYS[1], ARGV[1], 'PX', tonumber(ARGV[2]))
	return 1
end
return 0
`)

	releaseLeaderScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then
	return redis.call('DEL', KEYS[1])
end
return 0
`)
)
