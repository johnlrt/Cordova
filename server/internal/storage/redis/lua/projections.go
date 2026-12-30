package lua

import "github.com/redis/go-redis/v9"

const luaStringDecAdd = `
local MAX_MONEY = "9000000000000000000"
local function is_valid_money(s)
  if type(s) ~= "string" then return false end
  if s == "0" then return true end
  if not string.match(s, "^[1-9][0-9]*$") then return false end
  if #s > #MAX_MONEY then return false end
  if #s == #MAX_MONEY and s > MAX_MONEY then return false end
  return true
end
local function dec_add(a, b)
  local i = #a
  local j = #b
  local carry = 0
  local digits = {}
  local k = 0
  while i > 0 or j > 0 or carry > 0 do
    local da = 0
    if i > 0 then da = string.byte(a, i) - 48; i = i - 1 end
    local db = 0
    if j > 0 then db = string.byte(b, j) - 48; j = j - 1 end
    local sum = da + db + carry
    if sum >= 10 then carry = 1; sum = sum - 10 else carry = 0 end
    k = k + 1
    digits[k] = string.char(48 + sum)
  end
  local rev = {}
  for idx = 1, k do rev[idx] = digits[k - idx + 1] end
  local stripped = string.match(table.concat(rev), "^0*(.+)$")
  if not stripped or stripped == "" then return "0" end
  if #stripped > #MAX_MONEY or (#stripped == #MAX_MONEY and stripped > MAX_MONEY) then
    return nil
  end
  return stripped
end
`

// ApplyNodeRankEventScript atomically updates rank:<node>, rank-window:<node>:<minute>,
// and consumer-offset:<group>:<topic>:<partition>, deduplicating repeated offsets and rejecting stale sequences.
// KEYS: [1]=offsetKey, [2]=rankKey, [3]=winKey
// ARGV: [1]=offsetStr, [2]=sessionID, [3]=seqStr, [4]=newRank, [5]=formulaVer, [6]=updatedAt,
//
//	[7]=benchmarked, [8]=quarantined, [9]=capBytes, [10]=tps, [11]=upConn, [12]=upExp,
//	[13]=p50MS, [14]=succAtt, [15]=finAtt, [16]=succInc, [17]=finInc, [18]=latMS, [19]=hbInc
var ApplyNodeRankEventScript = redis.NewScript(`
local offsetKey, rankKey, winKey = KEYS[1], KEYS[2], KEYS[3]
local offsetVal = tonumber(ARGV[1])
local storedOffset = redis.call('GET', offsetKey)
if storedOffset and tonumber(storedOffset) >= offsetVal then
  return {0, 'duplicate_offset'}
end

local sess = ARGV[2]
local seq = tonumber(ARGV[3]) or 0
local curSess = redis.call('HGET', rankKey, 'session_id')
local curSeq = tonumber(redis.call('HGET', rankKey, 'last_seq') or '0')
if sess ~= '' and curSess == sess and seq > 0 and seq <= curSeq then
  redis.call('SET', offsetKey, ARGV[1])
  return {0, 'stale_sequence'}
end

local existingQuar = redis.call('HGET', rankKey, 'quarantined')
local releaseQuar = ARGV[20]
local newRank = ARGV[4]
local quar = ARGV[8]
if existingQuar == '1' and releaseQuar ~= '1' then
  quar = '1'
  newRank = '0'
end

local fields = {
  'rank', newRank,
  'formula_version', ARGV[5],
  'updated_at', ARGV[6],
  'benchmarked', ARGV[7],
  'quarantined', quar,
  'tested_capacity_bytes', ARGV[9],
  'tps', ARGV[10],
  'uptime_connected', ARGV[11],
  'uptime_expected', ARGV[12],
  'p50_ms', ARGV[13],
  'successful_attempts', ARGV[14],
  'finished_attempts', ARGV[15]
}
if sess ~= '' then
  table.insert(fields, 'session_id')
  table.insert(fields, sess)
  table.insert(fields, 'last_seq')
  table.insert(fields, ARGV[3])
end
redis.call('HSET', rankKey, unpack(fields))

if winKey ~= '' then
  redis.call('HINCRBY', winKey, 'events', 1)
  if tonumber(ARGV[16]) == 1 then redis.call('HINCRBY', winKey, 'successful_attempts', 1) end
  if tonumber(ARGV[17]) == 1 then redis.call('HINCRBY', winKey, 'finished_attempts', 1) end
  local lat = tonumber(ARGV[18])
  if lat and lat >= 0 then
    redis.call('HINCRBY', winKey, 'latency_sum_ms', lat)
    redis.call('HINCRBY', winKey, 'latency_count', 1)
  end
  if tonumber(ARGV[19]) == 1 then redis.call('HINCRBY', winKey, 'heartbeat_count', 1) end
  redis.call('EXPIRE', winKey, 172800)
end

redis.call('SET', offsetKey, ARGV[1])
return {1, newRank}
`)

// ApplyUsageProjectionScript atomically updates analytics:<account>:<hour> (using decimal-string spend math),
// appends an invalidation record to live:<account>, and records consumer-offset:* in one script.
// KEYS: [1]=offsetKey, [2]=analyticsKey, [3]=liveKey, [4]=liveAccountsSet, [5]=revHashKey
// ARGV: [1]=offsetStr, [2]=accountID, [3]=topic, [4]=resourceID, [5]=eventID,
//
//	[6]=updateAnalytics("1"/"0"), [7]=isSuccess("1"/"0"), [8]=isFailure("1"/"0"),
//	[9]=inTokens, [10]=outTokens, [11]=spendPiconero, [12]=latencyMS, [13]=nowISO
var ApplyUsageProjectionScript = redis.NewScript(luaStringDecAdd + `
local offsetKey, analyticsKey, liveKey, liveSetKey, revKey = KEYS[1], KEYS[2], KEYS[3], KEYS[4], KEYS[5]
local offsetVal = tonumber(ARGV[1])
local storedOffset = redis.call('GET', offsetKey)
if storedOffset and tonumber(storedOffset) >= offsetVal then
  return {0, 'duplicate_offset'}
end

local updAnalytics = ARGV[6] == '1'
if updAnalytics and analyticsKey ~= '' then
  local spendDelta = ARGV[11]
  if spendDelta == '' then spendDelta = '0' end
  if not is_valid_money(spendDelta) then
    return {-1, 'invalid_spend'}
  end
  local curSpend = redis.call('HGET', analyticsKey, 'spend_piconero')
  if not curSpend or curSpend == '' then curSpend = '0' end
  if not is_valid_money(curSpend) then
    return {-1, 'corrupt_spend'}
  end
  local newSpend = dec_add(curSpend, spendDelta)
  if not newSpend then
    return {-1, 'spend_overflow'}
  end

  redis.call('HINCRBY', analyticsKey, 'requests', 1)
  if ARGV[7] == '1' then redis.call('HINCRBY', analyticsKey, 'successes', 1) end
  if ARGV[8] == '1' then redis.call('HINCRBY', analyticsKey, 'failures', 1) end
  redis.call('HINCRBY', analyticsKey, 'input_tokens', tonumber(ARGV[9]) or 0)
  redis.call('HINCRBY', analyticsKey, 'output_tokens', tonumber(ARGV[10]) or 0)
  redis.call('HSET', analyticsKey, 'spend_piconero', newSpend, 'updated_at', ARGV[13])
  local lat = tonumber(ARGV[12])
  if lat and lat >= 0 then
    redis.call('HINCRBY', analyticsKey, 'latency_sum_ms', lat)
    redis.call('HINCRBY', analyticsKey, 'latency_count', 1)
  end
  redis.call('EXPIRE', analyticsKey, 2592000)
end

if liveKey ~= '' and ARGV[2] ~= '' then
  local rev = redis.call('HINCRBY', revKey, ARGV[2] .. ':' .. ARGV[3] .. ':' .. ARGV[4], 1)
  redis.call('XADD', liveKey, 'MAXLEN', '~', 10000, '*',
    'event_id', ARGV[5],
    'topic', ARGV[3],
    'resource_id', ARGV[4],
    'revision', tostring(rev),
    'action', 'invalidate'
  )
  redis.call('EXPIRE', liveKey, 86400)
  if liveSetKey ~= '' then
    redis.call('SADD', liveSetKey, ARGV[2])
  end
end

redis.call('SET', offsetKey, ARGV[1])
return {1, 'ok'}
`)
