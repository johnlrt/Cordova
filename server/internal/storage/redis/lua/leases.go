package lua

import "github.com/redis/go-redis/v9"

// Redis Lua scripts for C6/C7 routing lease and node-session state transitions.
// All values operated on here are integer slot counts, timestamps, or identifiers — never money.

// ClaimInferenceLeaseScript atomically claims an inference slot on a loaded node model.
//
// KEYS[1]: <prefix>node-session:<node_id>
// KEYS[2]: <prefix>node-model:<node_id>:<model_id>
// KEYS[3]: <prefix>lease:<lease_id>
// KEYS[4]: <prefix>node-leases:<node_id>
// KEYS[5]: <prefix>leases:due
//
// ARGV[1]: expected_session_id
// ARGV[2]: lease_id
// ARGV[3]: node_id
// ARGV[4]: model_id
// ARGV[5]: request_id
// ARGV[6]: attempt_id
// ARGV[7]: now_ms
// ARGV[8]: expires_at_ms
var ClaimInferenceLeaseScript = redis.NewScript(`
if redis.call('EXISTS', KEYS[3]) == 1 then
	return 'LEASE_EXISTS'
end

local sid = redis.call('HGET', KEYS[1], 'session_id')
local status = redis.call('HGET', KEYS[1], 'status')
if not sid or sid ~= ARGV[1] then
	return 'SESSION_STALE'
end
if status ~= 'online' then
	return 'NODE_UNAVAILABLE'
end

local mstate = redis.call('HGET', KEYS[2], 'state')
if mstate ~= 'loaded' then
	return 'MODEL_NOT_LOADED'
end

local active = tonumber(redis.call('HGET', KEYS[2], 'active_slots') or '0')
local max_slots = tonumber(redis.call('HGET', KEYS[2], 'max_slots') or '0')
if max_slots <= 0 or active >= max_slots then
	return 'NO_SPARE_SLOT'
end

redis.call('HINCRBY', KEYS[2], 'active_slots', 1)
redis.call('HSET', KEYS[2], 'updated_at_ms', ARGV[7])
redis.call('HSET', KEYS[3],
	'node_id', ARGV[3],
	'session_id', ARGV[1],
	'model_id', ARGV[4],
	'request_id', ARGV[5],
	'attempt_id', ARGV[6],
	'kind', 'inference',
	'state', 'active',
	'created_at_ms', ARGV[7],
	'expires_at_ms', ARGV[8]
)
redis.call('SADD', KEYS[4], ARGV[2])
redis.call('ZADD', KEYS[5], ARGV[8], ARGV[2])
return 'OK'
`)

// ClaimLoadLeaseScript atomically reserves a cold on_disk model for Tier 3 loading.
//
// KEYS[1]: <prefix>node-session:<node_id>
// KEYS[2]: <prefix>node-model:<node_id>:<model_id>
// KEYS[3]: <prefix>lease:<lease_id>
// KEYS[4]: <prefix>node-leases:<node_id>
// KEYS[5]: <prefix>leases:due
//
// ARGV[1..8]: same as ClaimInferenceLeaseScript
var ClaimLoadLeaseScript = redis.NewScript(`
if redis.call('EXISTS', KEYS[3]) == 1 then
	return 'LEASE_EXISTS'
end

local sid = redis.call('HGET', KEYS[1], 'session_id')
local status = redis.call('HGET', KEYS[1], 'status')
if not sid or sid ~= ARGV[1] then
	return 'SESSION_STALE'
end
if status ~= 'online' then
	return 'NODE_UNAVAILABLE'
end

local mstate = redis.call('HGET', KEYS[2], 'state')
if mstate ~= 'on_disk' then
	return 'MODEL_NOT_ON_DISK'
end

local loading_id = redis.call('HGET', KEYS[2], 'loading_lease_id')
if loading_id and loading_id ~= '' then
	return 'LOAD_IN_PROGRESS'
end

redis.call('HSET', KEYS[2],
	'state', 'loading',
	'loading_lease_id', ARGV[2],
	'updated_at_ms', ARGV[7]
)
redis.call('HSET', KEYS[3],
	'node_id', ARGV[3],
	'session_id', ARGV[1],
	'model_id', ARGV[4],
	'request_id', ARGV[5],
	'attempt_id', ARGV[6],
	'kind', 'load',
	'state', 'active',
	'created_at_ms', ARGV[7],
	'expires_at_ms', ARGV[8]
)
redis.call('SADD', KEYS[4], ARGV[2])
redis.call('ZADD', KEYS[5], ARGV[8], ARGV[2])
return 'OK'
`)

// ConvertLoadToInferenceLeaseScript atomically completes a Tier 3 load and claims the inference slot.
//
// KEYS[1]: <prefix>node-session:<node_id>
// KEYS[2]: <prefix>node-model:<node_id>:<model_id>
// KEYS[3]: <prefix>lease:<load_lease_id>
// KEYS[4]: <prefix>lease:<inf_lease_id>
// KEYS[5]: <prefix>node-leases:<node_id>
// KEYS[6]: <prefix>leases:due
//
// ARGV[1]: expected_session_id
// ARGV[2]: load_lease_id
// ARGV[3]: inf_lease_id
// ARGV[4]: node_id
// ARGV[5]: model_id
// ARGV[6]: request_id
// ARGV[7]: attempt_id
// ARGV[8]: max_slots
// ARGV[9]: now_ms
// ARGV[10]: inf_expires_at_ms
var ConvertLoadToInferenceLeaseScript = redis.NewScript(`
if redis.call('EXISTS', KEYS[4]) == 1 then
	return 'LEASE_EXISTS'
end

local sid = redis.call('HGET', KEYS[1], 'session_id')
local status = redis.call('HGET', KEYS[1], 'status')
if not sid or sid ~= ARGV[1] then
	return 'SESSION_STALE'
end
if status ~= 'online' then
	return 'NODE_UNAVAILABLE'
end

local lstate = redis.call('HGET', KEYS[3], 'state')
local lkind = redis.call('HGET', KEYS[3], 'kind')
local lnid = redis.call('HGET', KEYS[3], 'node_id')
local lmid = redis.call('HGET', KEYS[3], 'model_id')
local loading_id = redis.call('HGET', KEYS[2], 'loading_lease_id')
if lstate ~= 'active' or lkind ~= 'load' or lnid ~= ARGV[4] or lmid ~= ARGV[5] or loading_id ~= ARGV[2] then
	return 'LOAD_LEASE_INVALID'
end

local max_slots = tonumber(ARGV[8]) or 0
if max_slots <= 0 then
	max_slots = tonumber(redis.call('HGET', KEYS[2], 'max_slots') or '1')
	if max_slots <= 0 then
		max_slots = 1
	end
end
local active = tonumber(redis.call('HGET', KEYS[2], 'active_slots') or '0')
if active >= max_slots then
	return 'NO_SPARE_SLOT'
end

redis.call('HSET', KEYS[3], 'state', 'released', 'released_at_ms', ARGV[9])
redis.call('SREM', KEYS[5], ARGV[2])
redis.call('ZREM', KEYS[6], ARGV[2])

redis.call('HSET', KEYS[2],
	'state', 'loaded',
	'loading_lease_id', '',
	'max_slots', max_slots,
	'active_slots', active + 1,
	'updated_at_ms', ARGV[9]
)
redis.call('HSET', KEYS[4],
	'node_id', ARGV[4],
	'session_id', ARGV[1],
	'model_id', ARGV[5],
	'request_id', ARGV[6],
	'attempt_id', ARGV[7],
	'kind', 'inference',
	'state', 'active',
	'created_at_ms', ARGV[9],
	'expires_at_ms', ARGV[10]
)
redis.call('SADD', KEYS[5], ARGV[3])
redis.call('ZADD', KEYS[6], ARGV[10], ARGV[3])
return 'OK'
`)

// ReleaseLeaseScript idempotently releases an active inference or load lease.
//
// KEYS[1]: <prefix>lease:<lease_id>
// KEYS[2]: <prefix>leases:due
//
// ARGV[1]: lease_id
// ARGV[2]: prefix
// ARGV[3]: restore_state (e.g. "on_disk" or "failed")
// ARGV[4]: now_ms
var ReleaseLeaseScript = redis.NewScript(`
local lstate = redis.call('HGET', KEYS[1], 'state')
if not lstate or lstate ~= 'active' then
	return 'ALREADY_RELEASED'
end

local nid = redis.call('HGET', KEYS[1], 'node_id') or ''
local mid = redis.call('HGET', KEYS[1], 'model_id') or ''
local kind = redis.call('HGET', KEYS[1], 'kind') or ''

redis.call('HSET', KEYS[1], 'state', 'released', 'released_at_ms', ARGV[4])
redis.call('ZREM', KEYS[2], ARGV[1])
if nid ~= '' then
	redis.call('SREM', ARGV[2] .. 'node-leases:' .. nid, ARGV[1])
end

if nid ~= '' and mid ~= '' then
	local nm = ARGV[2] .. 'node-model:' .. nid .. ':' .. mid
	if kind == 'inference' then
		local cur = tonumber(redis.call('HGET', nm, 'active_slots') or '0')
		if cur > 0 then
			redis.call('HSET', nm, 'active_slots', cur - 1, 'updated_at_ms', ARGV[4])
		else
			redis.call('HSET', nm, 'active_slots', 0, 'updated_at_ms', ARGV[4])
		end
	elseif kind == 'load' then
		if redis.call('HGET', nm, 'loading_lease_id') == ARGV[1] then
			local rs = ARGV[3]
			if not rs or rs == '' then
				rs = 'on_disk'
			end
			redis.call('HSET', nm, 'state', rs, 'loading_lease_id', '', 'updated_at_ms', ARGV[4])
		end
	end
end
return 'RELEASED'
`)

// ReapExpiredLeasesScript idempotently expires due leases up to now_ms.
// Returns pipe-delimited descriptors "lease_id|node_id|model_id|request_id|attempt_id|kind".
//
// KEYS[1]: <prefix>leases:due
//
// ARGV[1]: prefix
// ARGV[2]: now_ms
// ARGV[3]: limit
// ARGV[4]: restore_state (e.g. "on_disk")
var ReapExpiredLeasesScript = redis.NewScript(`
local limit = tonumber(ARGV[3]) or 100
local due = redis.call('ZRANGEBYSCORE', KEYS[1], '-inf', ARGV[2], 'LIMIT', 0, limit)
local out = {}
for _, lid in ipairs(due) do
	local lkey = ARGV[1] .. 'lease:' .. lid
	local lstate = redis.call('HGET', lkey, 'state')
	redis.call('ZREM', KEYS[1], lid)
	if lstate == 'active' then
		local nid = redis.call('HGET', lkey, 'node_id') or ''
		local mid = redis.call('HGET', lkey, 'model_id') or ''
		local reqid = redis.call('HGET', lkey, 'request_id') or ''
		local attid = redis.call('HGET', lkey, 'attempt_id') or ''
		local kind = redis.call('HGET', lkey, 'kind') or ''
		redis.call('HSET', lkey, 'state', 'expired', 'expired_at_ms', ARGV[2])
		if nid ~= '' then
			redis.call('SREM', ARGV[1] .. 'node-leases:' .. nid, lid)
		end
		if nid ~= '' and mid ~= '' then
			local nm = ARGV[1] .. 'node-model:' .. nid .. ':' .. mid
			if kind == 'inference' then
				local cur = tonumber(redis.call('HGET', nm, 'active_slots') or '0')
				if cur > 0 then
					redis.call('HSET', nm, 'active_slots', cur - 1, 'updated_at_ms', ARGV[2])
				else
					redis.call('HSET', nm, 'active_slots', 0, 'updated_at_ms', ARGV[2])
				end
			elseif kind == 'load' then
				if redis.call('HGET', nm, 'loading_lease_id') == lid then
					local rs = ARGV[4]
					if not rs or rs == '' then
						rs = 'on_disk'
					end
					redis.call('HSET', nm, 'state', rs, 'loading_lease_id', '', 'updated_at_ms', ARGV[2])
				end
			end
		end
		table.insert(out, lid .. '|' .. nid .. '|' .. mid .. '|' .. reqid .. '|' .. attid .. '|' .. kind)
	end
end
return out
`)

// SyncNodeModelScript updates a node's reported model state without clobbering active router leases
// or an in-flight Tier 3 model.load state while loading_lease_id is active.
//
// KEYS[1]: <prefix>node-model:<node_id>:<model_id>
//
// ARGV[1]: state ("loaded"|"on_disk"|"absent"|"downloading"|"loading"|"failed")
// ARGV[2]: max_slots
// ARGV[3]: updated_at_ms
var SyncNodeModelScript = redis.NewScript(`
local cur_state = redis.call('HGET', KEYS[1], 'state')
local loading_id = redis.call('HGET', KEYS[1], 'loading_lease_id') or ''
if loading_id ~= '' and ARGV[1] ~= 'loaded' and ARGV[1] ~= 'failed' then
	redis.call('HSET', KEYS[1], 'updated_at_ms', ARGV[3])
	return cur_state or 'loading'
end

local active_num = tonumber(redis.call('HGET', KEYS[1], 'active_slots') or '0') or 0
if cur_state == 'loaded' and ARGV[1] == 'on_disk' and active_num > 0 then
	redis.call('HSET', KEYS[1], 'updated_at_ms', ARGV[3])
	return cur_state
end

local active = redis.call('HGET', KEYS[1], 'active_slots')
if not active or ARGV[1] ~= 'loaded' then
	active = '0'
end

local clear_loading = (ARGV[1] == 'loaded' or ARGV[1] == 'failed')
if clear_loading then
	redis.call('HSET', KEYS[1],
		'state', ARGV[1],
		'loading_lease_id', '',
		'active_slots', active,
		'max_slots', ARGV[2],
		'updated_at_ms', ARGV[3]
	)
else
	redis.call('HSET', KEYS[1],
		'state', ARGV[1],
		'active_slots', active,
		'max_slots', ARGV[2],
		'updated_at_ms', ARGV[3]
	)
end
return ARGV[1]
`)

// MarkNodeOfflineScript fences a node session (only if session_id matches expected_session_id),
// marks status=offline, and expires/clears any active leases belonging to that session/node.
//
// KEYS[1]: <prefix>node-session:<node_id>
// KEYS[2]: <prefix>node-leases:<node_id>
// KEYS[3]: <prefix>leases:due
//
// ARGV[1]: expected_session_id (empty string forces offline regardless of session)
// ARGV[2]: prefix
// ARGV[3]: now_ms
var MarkNodeOfflineScript = redis.NewScript(`
local sid = redis.call('HGET', KEYS[1], 'session_id') or ''
if ARGV[1] ~= '' and sid ~= '' and sid ~= ARGV[1] then
	return 'SESSION_SUPERSEDED'
end

redis.call('HSET', KEYS[1], 'status', 'offline', 'updated_at_ms', ARGV[3])
local lids = redis.call('SMEMBERS', KEYS[2])
for _, lid in ipairs(lids) do
	local lkey = ARGV[2] .. 'lease:' .. lid
	local lstate = redis.call('HGET', lkey, 'state')
	local lsid = redis.call('HGET', lkey, 'session_id') or ''
	if ARGV[1] == '' or lsid == ARGV[1] then
		redis.call('SREM', KEYS[2], lid)
		redis.call('ZREM', KEYS[3], lid)
		if lstate == 'active' then
			local nid = redis.call('HGET', lkey, 'node_id') or ''
			local mid = redis.call('HGET', lkey, 'model_id') or ''
			local kind = redis.call('HGET', lkey, 'kind') or ''
			redis.call('HSET', lkey, 'state', 'expired', 'expired_at_ms', ARGV[3])
			if nid ~= '' and mid ~= '' then
				local nm = ARGV[2] .. 'node-model:' .. nid .. ':' .. mid
				if kind == 'inference' then
					local cur = tonumber(redis.call('HGET', nm, 'active_slots') or '0')
					if cur > 0 then
						redis.call('HSET', nm, 'active_slots', cur - 1, 'updated_at_ms', ARGV[3])
					end
				elseif kind == 'load' then
					if redis.call('HGET', nm, 'loading_lease_id') == lid then
						redis.call('HSET', nm, 'state', 'on_disk', 'loading_lease_id', '', 'updated_at_ms', ARGV[3])
					end
				end
			end
		end
	end
end
return 'OK'
`)
