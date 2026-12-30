package ledger

import "github.com/redis/go-redis/v9"

const genesisHash = "0000000000000000000000000000000000000000000000000000000000000000"

// luaDecimalHelpers provides pure base-10 decimal-string arithmetic and key-type prevalidation
// for Redis Lua 5.1. Money values NEVER pass through tonumber() or IEEE-754 floats,
// preserving exact 1-piconero precision above 2^53 up to 9,000,000,000,000,000,000 (C1/C5).
const luaDecimalHelpers = `
local MAX_MONEY = "9000000000000000000"
local GENESIS_HASH = "` + genesisHash + `"

local function is_valid_money(s)
  if type(s) ~= "string" then return false end
  if s == "0" then return true end
  if not string.match(s, "^[1-9][0-9]*$") then return false end
  if #s > #MAX_MONEY then return false end
  if #s == #MAX_MONEY and s > MAX_MONEY then return false end
  return true
end

local function dec_cmp(a, b)
  if #a ~= #b then
    if #a < #b then return -1 else return 1 end
  end
  if a == b then return 0 end
  if a < b then return -1 else return 1 end
end

local function strip_leading_zeros(s)
  local stripped = string.match(s, "^0*(.+)$")
  if not stripped or stripped == "" then return "0" end
  return stripped
end

local function dec_add(a, b)
  local i = #a
  local j = #b
  local carry = 0
  local digits = {}
  local k = 0
  while i > 0 or j > 0 or carry > 0 do
    local da = 0
    if i > 0 then
      da = string.byte(a, i) - 48
      i = i - 1
    end
    local db = 0
    if j > 0 then
      db = string.byte(b, j) - 48
      j = j - 1
    end
    local sum = da + db + carry
    if sum >= 10 then
      carry = 1
      sum = sum - 10
    else
      carry = 0
    end
    k = k + 1
    digits[k] = string.char(48 + sum)
  end
  local rev = {}
  for idx = 1, k do
    rev[idx] = digits[k - idx + 1]
  end
  local res = strip_leading_zeros(table.concat(rev))
  if dec_cmp(res, MAX_MONEY) > 0 then
    return nil, "overflow"
  end
  return res, nil
end

local function dec_sub(a, b)
  if dec_cmp(a, b) < 0 then
    return nil, "underflow"
  end
  local i = #a
  local j = #b
  local borrow = 0
  local digits = {}
  local k = 0
  while i > 0 do
    local da = string.byte(a, i) - 48 - borrow
    i = i - 1
    local db = 0
    if j > 0 then
      db = string.byte(b, j) - 48
      j = j - 1
    end
    if da < db then
      da = da + 10
      borrow = 1
    else
      borrow = 0
    end
    k = k + 1
    digits[k] = string.char(48 + (da - db))
  end
  local rev = {}
  for idx = 1, k do
    rev[idx] = digits[k - idx + 1]
  end
  return strip_leading_zeros(table.concat(rev)), nil
end

local function check_key_type(key, expected)
  local t = redis.call("TYPE", key).ok
  if t ~= "none" and t ~= expected then
    return false
  end
  return true
end

local function hget_money(key, field)
  local v = redis.call("HGET", key, field)
  if not v then return "0", true end
  if not is_valid_money(v) then return nil, false end
  return v, true
end

local function bump_rev(key)
  local r = redis.call("HGET", key, "revision")
  if not r or not string.match(r, "^[0-9]+$") then
    return "1"
  end
  local nxt, err = dec_add(r, "1")
  if err then return "1" end
  return nxt
end

local function dec_div_int(s, d)
  if s == "0" then return "0" end
  local rem = 0
  local out = {}
  local k = 0
  for i = 1, #s do
    local cur = rem * 10 + (string.byte(s, i) - 48)
    local q = math.floor(cur / d)
    rem = cur - q * d
    if k > 0 or q > 0 then
      k = k + 1
      out[k] = string.char(48 + q)
    end
  end
  if k == 0 then return "0" end
  return table.concat(out)
end

local function escape_pat(s)
  return (string.gsub(s, "([%^%$%(%)%%%.%[%]%*%+%-%?])", "%%%1"))
end

local function json_extract_raw_field(raw, field)
  local pat = '"' .. escape_pat(field) .. '"%s*:%s*(%b{})'
  return string.match(raw, pat)
end

local function json_map_get_int_str(obj, key)
  if not obj then return nil end
  local pat = '"' .. escape_pat(key) .. '"%s*:%s*([0-9]+)'
  return string.match(obj, pat)
end

local function json_map_set_int_str(obj, key, valStr)
  if not obj or obj == "" then
    return '{"' .. key .. '":' .. valStr .. '}'
  end
  local pat = '("' .. escape_pat(key) .. '"%s*:%s*)[0-9]+'
  local replaced, count = string.gsub(obj, pat, function(prefix) return prefix .. valStr end, 1)
  if count > 0 then
    return replaced
  end
  if string.match(obj, '^%{%s*%}$') then
    return '{"' .. key .. '":' .. valStr .. '}'
  end
  return string.sub(obj, 1, -2) .. ',"' .. key .. '":' .. valStr .. '}'
end

local function json_replace_or_add_obj(raw, field, newObj)
  if not raw or raw == "" or string.match(raw, '^%{%s*%}$') then
    return '{"' .. field .. '":' .. newObj .. '}'
  end
  local pat = '"' .. escape_pat(field) .. '"%s*:%s*%b{}'
  local replaced, count = string.gsub(raw, pat, function() return '"' .. field .. '":' .. newObj end, 1)
  if count > 0 then
    return replaced
  end
  local patNull = '"' .. escape_pat(field) .. '"%s*:%s*null'
  local replacedNull, countNull = string.gsub(raw, patNull, function() return '"' .. field .. '":' .. newObj end, 1)
  if countNull > 0 then
    return replacedNull
  end
  return string.sub(raw, 1, -2) .. ',"' .. field .. '":' .. newObj .. '}'
end

local function update_wallet_cursor(cursorKey, ck, deltaStr, isSub, genStr, heightStr)
  local raw = redis.call("GET", cursorKey)
  if not raw or raw == "" then
    raw = "{}"
  end
  local ccObj = json_extract_raw_field(raw, "cumulative_credits")
  local curCred = json_map_get_int_str(ccObj, ck)
  if not curCred or not is_valid_money(curCred) then curCred = "0" end
  local newCred
  if isSub then
    if dec_cmp(curCred, deltaStr) >= 0 then
      newCred = dec_sub(curCred, deltaStr)
    else
      newCred = "0"
    end
  else
    local addErr
    newCred, addErr = dec_add(curCred, deltaStr)
    if addErr then return false, "overflow" end
  end
  ccObj = json_map_set_int_str(ccObj, ck, newCred)
  raw = json_replace_or_add_obj(raw, "cumulative_credits", ccObj)

  local cgObj = json_extract_raw_field(raw, "credit_generation")
  cgObj = json_map_set_int_str(cgObj, ck, genStr)
  raw = json_replace_or_add_obj(raw, "credit_generation", cgObj)

  if heightStr and heightStr ~= "" and heightStr ~= "0" then
    local thObj = json_extract_raw_field(raw, "tx_heights")
    thObj = json_map_set_int_str(thObj, ck, heightStr)
    raw = json_replace_or_add_obj(raw, "tx_heights", thObj)
  end
  redis.call("SET", cursorKey, raw)
  return true, newCred
end
`

// LuaDepositScript atomically credits user.available + platform cash_hot, appends ledger & outbox, records tombstone,
// and optionally updates the wallet-cursor checkpoint (txid, addr, gen, height) in the same atomic transaction (PAY-H4).
// KEYS: [1]=opKey, [2]=balKey, [3]=platKey, [4]=ledgerKey, [5]=headKey, [6]=accLedgerKey, [7]=outboxKey, [8]=cursorKey (optional)
// ARGV: [1]=amount, [2]=opID, [3]=refID, [4]=now, [5]=expectedPrevHash, [6]=entryHash, [7]=ledgerID, [8]=postingsJSON, [9]=accLedgerRowJSON, [10]=cursorTxID (opt), [11]=cursorAddr (opt), [12]=cursorGen (opt), [13]=cursorHeight (opt)
var LuaDepositScript = redis.NewScript(luaDecimalHelpers + `
local opKey, balKey, platKey, ledgerKey, headKey, accLedgerKey, outboxKey = KEYS[1], KEYS[2], KEYS[3], KEYS[4], KEYS[5], KEYS[6], KEYS[7]
local cursorKey = KEYS[8]
local amount, opID, refID, now, expectedPrevHash, entryHash, ledgerID, postingsJSON, accRowJSON = ARGV[1], ARGV[2], ARGV[3], ARGV[4], ARGV[5], ARGV[6], ARGV[7], ARGV[8], ARGV[9]
local cursorTxID, cursorAddr, cursorGen, cursorHeight = ARGV[10], ARGV[11], ARGV[12], ARGV[13]
local hasCursor = (cursorKey and cursorKey ~= "" and cursorTxID and cursorTxID ~= "" and cursorAddr and cursorAddr ~= "" and cursorGen and cursorGen ~= "")

if not check_key_type(opKey, "hash") or not check_key_type(balKey, "hash") or not check_key_type(platKey, "hash") or not check_key_type(ledgerKey, "stream") or not check_key_type(headKey, "string") or not check_key_type(accLedgerKey, "list") or not check_key_type(outboxKey, "stream") then
  return {-3, "wrong_key_type"}
end
if hasCursor and not check_key_type(cursorKey, "string") then
  return {-3, "wrong_key_type"}
end
if redis.call("EXISTS", opKey) == 1 then
  return {0, "idempotent"}
end
if not is_valid_money(amount) or amount == "0" then
  return {-1, "invalid_amount"}
end
if hasCursor and (not string.match(cursorGen, "^[0-9]+$") or (cursorHeight and cursorHeight ~= "" and not string.match(cursorHeight, "^[0-9]+$"))) then
  return {-1, "invalid_amount"}
end
local curHead = redis.call("GET", headKey)
if not curHead then curHead = GENESIS_HASH end
if curHead ~= expectedPrevHash then
  return {-2, "head_mismatch", curHead}
end

local curAvail, ok1 = hget_money(balKey, "available")
local curCash, ok2 = hget_money(platKey, "cash_hot")
if not ok1 or not ok2 then return {-3, "corrupt_balance"} end

local newAvail, err1 = dec_add(curAvail, amount)
local newCash, err2 = dec_add(curCash, amount)
if err1 or err2 then return {-1, "overflow"} end

if hasCursor then
  local okCur, curErr = update_wallet_cursor(cursorKey, cursorTxID .. ":" .. cursorAddr, amount, false, cursorGen, cursorHeight)
  if not okCur then return {-1, curErr} end
end

local balRev = bump_rev(balKey)
local platRev = bump_rev(platKey)

redis.call("HSET", balKey, "available", newAvail, "revision", balRev, "updated_at", now)
redis.call("HSET", platKey, "cash_hot", newCash, "revision", platRev, "updated_at", now)
redis.call("SET", headKey, entryHash)
redis.call("XADD", ledgerKey, "*", "ledger_id", ledgerID, "op_id", opID, "kind", "deposit", "ref_id", refID, "postings", postingsJSON, "prev_hash", expectedPrevHash, "entry_hash", entryHash, "ts", now)
if accRowJSON ~= "" then
  local row = string.gsub(accRowJSON, "__BALANCE_AFTER__", newAvail)
  redis.call("RPUSH", accLedgerKey, row)
end
redis.call("HSET", opKey, "op_id", opID, "kind", "deposit", "success", "1", "amount", amount, "created_at", now)
redis.call("XADD", outboxKey, "*", "op_id", opID, "kind", "deposit", "amount", amount, "ts", now)
return {1, "ok"}
`)

// LuaReserveScript atomically checks control:billing, frozen state, available balance + key & account daily spend caps, moves available -> reserved.
// KEYS: [1]=opKey, [2]=balKey, [3]=keySpendKey (may be dummy if apiKeyID==""), [4]=acctSpendKey, [5]=ledgerKey, [6]=headKey, [7]=outboxKey, [8]=ctlKey
// ARGV: [1]=amount, [2]=opID, [3]=reqID, [4]=attemptID, [5]=now, [6]=expectedPrevHash, [7]=entryHash, [8]=ledgerID, [9]=postingsJSON, [10]=hasKeyCap ("1"/"0"), [11]=dailyCap, [12]=hasAPIKey ("1"/"0"), [13]=acctDailyCap, [14]=priceVersion (optional)
var LuaReserveScript = redis.NewScript(luaDecimalHelpers + `
local opKey, balKey, keySpendKey, acctSpendKey, ledgerKey, headKey, outboxKey, ctlKey = KEYS[1], KEYS[2], KEYS[3], KEYS[4], KEYS[5], KEYS[6], KEYS[7], KEYS[8]
local amount, opID, reqID, attemptID, now, expectedPrevHash, entryHash, ledgerID, postingsJSON, hasKeyCap, dailyCap, hasAPIKey, acctDailyCap, priceVer = ARGV[1], ARGV[2], ARGV[3], ARGV[4], ARGV[5], ARGV[6], ARGV[7], ARGV[8], ARGV[9], ARGV[10], ARGV[11], ARGV[12], ARGV[13], ARGV[14]

if not check_key_type(opKey, "hash") or not check_key_type(balKey, "hash") or not check_key_type(acctSpendKey, "string") or not check_key_type(ledgerKey, "stream") or not check_key_type(headKey, "string") or not check_key_type(outboxKey, "stream") or not check_key_type(ctlKey, "string") then
  return {-3, "wrong_key_type"}
end
if hasAPIKey == "1" and not check_key_type(keySpendKey, "string") then
  return {-3, "wrong_key_type"}
end
if redis.call("EXISTS", opKey) == 1 then
  return {0, "idempotent"}
end
local ctl = redis.call("GET", ctlKey)
if ctl and string.sub(ctl, 1, 6) == "closed" then
  return {-4, "billing_circuit_closed"}
end
if redis.call("HGET", balKey, "frozen") == "1" then
  return {-1, "account_frozen"}
end
if not is_valid_money(amount) or not is_valid_money(acctDailyCap) then
  return {-1, "invalid_amount"}
end
if hasKeyCap == "1" and not is_valid_money(dailyCap) then
  return {-1, "invalid_amount"}
end
local curHead = redis.call("GET", headKey)
if not curHead then curHead = GENESIS_HASH end
if curHead ~= expectedPrevHash then
  return {-2, "head_mismatch", curHead}
end

local curAvail, ok1 = hget_money(balKey, "available")
local curRes, ok2 = hget_money(balKey, "reserved")
if not ok1 or not ok2 then return {-3, "corrupt_balance"} end

if dec_cmp(curAvail, amount) < 0 then
  return {-1, "insufficient_funds"}
end
local newAvail, err1 = dec_sub(curAvail, amount)
local newRes, err2 = dec_add(curRes, amount)
if err1 or err2 then return {-1, "overflow"} end

local curAcctSpend = redis.call("GET", acctSpendKey)
if not curAcctSpend then curAcctSpend = "0" end
if not is_valid_money(curAcctSpend) then return {-3, "corrupt_balance"} end
local newAcctSpend, errAcct = dec_add(curAcctSpend, amount)
if errAcct then return {-1, "overflow"} end
if dec_cmp(newAcctSpend, acctDailyCap) > 0 then
  return {-1, "spend_cap_exceeded"}
end

local newKeySpend = "0"
if hasAPIKey == "1" then
  local curSpend = redis.call("GET", keySpendKey)
  if not curSpend then curSpend = "0" end
  if not is_valid_money(curSpend) then return {-3, "corrupt_balance"} end
  local err3
  newKeySpend, err3 = dec_add(curSpend, amount)
  if err3 then return {-1, "overflow"} end
  if hasKeyCap == "1" and dec_cmp(newKeySpend, dailyCap) > 0 then
    return {-1, "spend_cap_exceeded"}
  end
end

local balRev = bump_rev(balKey)
redis.call("HSET", balKey, "available", newAvail, "reserved", newRes, "revision", balRev, "updated_at", now)
redis.call("SET", acctSpendKey, newAcctSpend, "EX", 2764800)
if hasAPIKey == "1" then
  redis.call("SET", keySpendKey, newKeySpend, "EX", 2764800)
end
redis.call("SET", headKey, entryHash)
if priceVer and priceVer ~= "" then
  redis.call("XADD", ledgerKey, "*", "ledger_id", ledgerID, "op_id", opID, "kind", "reserve", "req_id", reqID, "attempt_id", attemptID, "price_version", priceVer, "postings", postingsJSON, "prev_hash", expectedPrevHash, "entry_hash", entryHash, "ts", now)
else
  redis.call("XADD", ledgerKey, "*", "ledger_id", ledgerID, "op_id", opID, "kind", "reserve", "req_id", reqID, "attempt_id", attemptID, "postings", postingsJSON, "prev_hash", expectedPrevHash, "entry_hash", entryHash, "ts", now)
end
redis.call("HSET", opKey, "op_id", opID, "kind", "reserve", "success", "1", "amount", amount, "created_at", now)
redis.call("XADD", outboxKey, "*", "op_id", opID, "kind", "reserve", "req_id", reqID, "amount", amount, "ts", now)
return {1, "ok"}
`)

// LuaRefundScript atomically moves reserved -> available and releases key-spend and account-spend if applicable.
// KEYS: [1]=opKey, [2]=balKey, [3]=keySpendKey, [4]=acctSpendKey, [5]=ledgerKey, [6]=headKey, [7]=outboxKey, [8]=reqTermKey
// ARGV: [1]=amount, [2]=opID, [3]=reqID, [4]=attemptID, [5]=now, [6]=expectedPrevHash, [7]=entryHash, [8]=ledgerID, [9]=postingsJSON, [10]=hasAPIKey ("1"/"0"), [11]=priceVersion (optional)
var LuaRefundScript = redis.NewScript(luaDecimalHelpers + `
local opKey, balKey, keySpendKey, acctSpendKey, ledgerKey, headKey, outboxKey, reqTermKey = KEYS[1], KEYS[2], KEYS[3], KEYS[4], KEYS[5], KEYS[6], KEYS[7], KEYS[8]
local amount, opID, reqID, attemptID, now, expectedPrevHash, entryHash, ledgerID, postingsJSON, hasAPIKey, priceVer = ARGV[1], ARGV[2], ARGV[3], ARGV[4], ARGV[5], ARGV[6], ARGV[7], ARGV[8], ARGV[9], ARGV[10], ARGV[11]

if not check_key_type(opKey, "hash") or not check_key_type(balKey, "hash") or not check_key_type(acctSpendKey, "string") or not check_key_type(ledgerKey, "stream") or not check_key_type(headKey, "string") or not check_key_type(outboxKey, "stream") or not check_key_type(reqTermKey, "string") then
  return {-3, "wrong_key_type"}
end
if hasAPIKey == "1" and not check_key_type(keySpendKey, "string") then
  return {-3, "wrong_key_type"}
end
if redis.call("EXISTS", opKey) == 1 then
  return {0, "idempotent"}
end
if reqID ~= "" then
  local curTerm = redis.call("GET", reqTermKey)
  if curTerm and curTerm ~= opID then
    return {-5, "already_terminal"}
  end
end
if not is_valid_money(amount) then
  return {-1, "invalid_amount"}
end
local curHead = redis.call("GET", headKey)
if not curHead then curHead = GENESIS_HASH end
if curHead ~= expectedPrevHash then
  return {-2, "head_mismatch", curHead}
end

local curRes, ok1 = hget_money(balKey, "reserved")
local curAvail, ok2 = hget_money(balKey, "available")
if not ok1 or not ok2 then return {-3, "corrupt_balance"} end

if dec_cmp(curRes, amount) < 0 then
  return {-1, "insufficient_reserved"}
end
local newRes, err1 = dec_sub(curRes, amount)
local newAvail, err2 = dec_add(curAvail, amount)
if err1 or err2 then return {-1, "overflow"} end

local newAcctSpend = nil
local curAcctSpend = redis.call("GET", acctSpendKey)
if curAcctSpend and is_valid_money(curAcctSpend) then
  if dec_cmp(curAcctSpend, amount) >= 0 then
    newAcctSpend = dec_sub(curAcctSpend, amount)
  else
    newAcctSpend = "0"
  end
end

local newKeySpend = nil
if hasAPIKey == "1" then
  local curSpend = redis.call("GET", keySpendKey)
  if curSpend and is_valid_money(curSpend) then
    if dec_cmp(curSpend, amount) >= 0 then
      newKeySpend = dec_sub(curSpend, amount)
    else
      newKeySpend = "0"
    end
  end
end

local balRev = bump_rev(balKey)
redis.call("HSET", balKey, "reserved", newRes, "available", newAvail, "revision", balRev, "updated_at", now)
if newAcctSpend ~= nil then
  redis.call("SET", acctSpendKey, newAcctSpend, "EX", 2764800)
end
if newKeySpend ~= nil then
  redis.call("SET", keySpendKey, newKeySpend, "EX", 2764800)
end
redis.call("SET", headKey, entryHash)
if priceVer and priceVer ~= "" then
  redis.call("XADD", ledgerKey, "*", "ledger_id", ledgerID, "op_id", opID, "kind", "refund", "req_id", reqID, "attempt_id", attemptID, "price_version", priceVer, "postings", postingsJSON, "prev_hash", expectedPrevHash, "entry_hash", entryHash, "ts", now)
else
  redis.call("XADD", ledgerKey, "*", "ledger_id", ledgerID, "op_id", opID, "kind", "refund", "req_id", reqID, "attempt_id", attemptID, "postings", postingsJSON, "prev_hash", expectedPrevHash, "entry_hash", entryHash, "ts", now)
end
if reqID ~= "" then
  redis.call("SET", reqTermKey, opID)
end
redis.call("HSET", opKey, "op_id", opID, "kind", "refund", "success", "1", "amount", amount, "created_at", now)
redis.call("XADD", outboxKey, "*", "op_id", opID, "kind", "refund", "req_id", reqID, "amount", amount, "ts", now)
return {1, "ok"}
`)

// LuaSettleScript atomically settles reservation -> user refund + owner pending + platform equity.
// KEYS: [1]=opKey, [2]=userBalKey, [3]=ownerBalKey, [4]=platKey, [5]=keySpendKey, [6]=acctSpendKey, [7]=ledgerKey, [8]=headKey, [9]=userAccLedgerKey, [10]=ownerAccLedgerKey, [11]=outboxKey, [12]=reqTermKey
// ARGV: [1]=reserved, [2]=actual, [3]=ownerCredit, [4]=opID, [5]=reqID, [6]=attemptID, [7]=now, [8]=expectedPrevHash, [9]=entryHash, [10]=ledgerID, [11]=postingsJSON, [12]=userRowJSON, [13]=ownerRowJSON, [14]=hasAPIKey, [15]=sameAccount ("1"/"0"), [16]=priceVersion (optional)
var LuaSettleScript = redis.NewScript(luaDecimalHelpers + `
local opKey, userBalKey, ownerBalKey, platKey, keySpendKey, acctSpendKey, ledgerKey, headKey, userAccLedgerKey, ownerAccLedgerKey, outboxKey, reqTermKey = KEYS[1], KEYS[2], KEYS[3], KEYS[4], KEYS[5], KEYS[6], KEYS[7], KEYS[8], KEYS[9], KEYS[10], KEYS[11], KEYS[12]
local reserved, actual, ownerCredit, opID, reqID, attemptID, now, expectedPrevHash, entryHash, ledgerID, postingsJSON, userRowJSON, ownerRowJSON, hasAPIKey, sameAccount, priceVer = ARGV[1], ARGV[2], ARGV[3], ARGV[4], ARGV[5], ARGV[6], ARGV[7], ARGV[8], ARGV[9], ARGV[10], ARGV[11], ARGV[12], ARGV[13], ARGV[14], ARGV[15], ARGV[16]

if not check_key_type(opKey, "hash") or not check_key_type(userBalKey, "hash") or not check_key_type(ownerBalKey, "hash") or not check_key_type(platKey, "hash") or not check_key_type(acctSpendKey, "string") or not check_key_type(ledgerKey, "stream") or not check_key_type(headKey, "string") or not check_key_type(userAccLedgerKey, "list") or not check_key_type(ownerAccLedgerKey, "list") or not check_key_type(outboxKey, "stream") or not check_key_type(reqTermKey, "string") then
  return {-3, "wrong_key_type"}
end
if hasAPIKey == "1" and not check_key_type(keySpendKey, "string") then
  return {-3, "wrong_key_type"}
end
if redis.call("EXISTS", opKey) == 1 then
  return {0, "idempotent"}
end
if reqID ~= "" then
  local curTerm = redis.call("GET", reqTermKey)
  if curTerm and curTerm ~= opID then
    return {-5, "already_terminal"}
  end
end
if not is_valid_money(reserved) or not is_valid_money(actual) or not is_valid_money(ownerCredit) then
  return {-1, "invalid_amount"}
end
if dec_cmp(actual, reserved) > 0 or dec_cmp(ownerCredit, actual) > 0 then
  return {-1, "invalid_amount"}
end
local curHead = redis.call("GET", headKey)
if not curHead then curHead = GENESIS_HASH end
if curHead ~= expectedPrevHash then
  return {-2, "head_mismatch", curHead}
end

local refund, _ = dec_sub(reserved, actual)
local platformTake, _ = dec_sub(actual, ownerCredit)

local curUserRes, ok1 = hget_money(userBalKey, "reserved")
local curUserAvail, ok2 = hget_money(userBalKey, "available")
local curOwnerPending, ok3 = hget_money(ownerBalKey, "earnings_pending")
local curEquity, ok4 = hget_money(platKey, "equity")
if not ok1 or not ok2 or not ok3 or not ok4 then return {-3, "corrupt_balance"} end

if dec_cmp(curUserRes, reserved) < 0 then
  return {-1, "insufficient_reserved"}
end
local newUserRes, err1 = dec_sub(curUserRes, reserved)
local newUserAvail, err2 = dec_add(curUserAvail, refund)
local newOwnerPending, err3 = dec_add(curOwnerPending, ownerCredit)
local newEquity, err4 = dec_add(curEquity, platformTake)
if err1 or err2 or err3 or err4 then return {-1, "overflow"} end

local curAcctSpend = redis.call("GET", acctSpendKey)
if not curAcctSpend then curAcctSpend = "0" end
if not is_valid_money(curAcctSpend) then return {-3, "corrupt_balance"} end
local baseAcctSpend = "0"
if dec_cmp(curAcctSpend, reserved) >= 0 then
  baseAcctSpend = dec_sub(curAcctSpend, reserved)
end
local newAcctSpend, errAcct = dec_add(baseAcctSpend, actual)
if errAcct then return {-1, "overflow"} end

local newKeySpend = nil
if hasAPIKey == "1" then
  local curSpend = redis.call("GET", keySpendKey)
  if not curSpend then curSpend = "0" end
  if not is_valid_money(curSpend) then return {-3, "corrupt_balance"} end
  local baseSpend = "0"
  if dec_cmp(curSpend, reserved) >= 0 then
    baseSpend = dec_sub(curSpend, reserved)
  end
  local err5
  newKeySpend, err5 = dec_add(baseSpend, actual)
  if err5 then return {-1, "overflow"} end
end

local uRev = bump_rev(userBalKey)
redis.call("HSET", userBalKey, "reserved", newUserRes, "available", newUserAvail, "revision", uRev, "updated_at", now)
if sameAccount == "1" then
  redis.call("HSET", ownerBalKey, "earnings_pending", newOwnerPending, "updated_at", now)
else
  local oRev = bump_rev(ownerBalKey)
  redis.call("HSET", ownerBalKey, "earnings_pending", newOwnerPending, "revision", oRev, "updated_at", now)
end
local pRev = bump_rev(platKey)
redis.call("HSET", platKey, "equity", newEquity, "revision", pRev, "updated_at", now)
redis.call("SET", acctSpendKey, newAcctSpend, "EX", 2764800)
if newKeySpend ~= nil then
  redis.call("SET", keySpendKey, newKeySpend, "EX", 2764800)
end
redis.call("SET", headKey, entryHash)
if priceVer and priceVer ~= "" then
  redis.call("XADD", ledgerKey, "*", "ledger_id", ledgerID, "op_id", opID, "kind", "settle", "req_id", reqID, "attempt_id", attemptID, "price_version", priceVer, "postings", postingsJSON, "prev_hash", expectedPrevHash, "entry_hash", entryHash, "ts", now)
else
  redis.call("XADD", ledgerKey, "*", "ledger_id", ledgerID, "op_id", opID, "kind", "settle", "req_id", reqID, "attempt_id", attemptID, "postings", postingsJSON, "prev_hash", expectedPrevHash, "entry_hash", entryHash, "ts", now)
end
if userRowJSON ~= "" then
  local r1 = string.gsub(userRowJSON, "__BALANCE_AFTER__", newUserAvail)
  redis.call("RPUSH", userAccLedgerKey, r1)
end
if ownerRowJSON ~= "" then
  local r2 = string.gsub(ownerRowJSON, "__BALANCE_AFTER__", newOwnerPending)
  redis.call("RPUSH", ownerAccLedgerKey, r2)
end
if reqID ~= "" then
  redis.call("SET", reqTermKey, opID)
end
redis.call("HSET", opKey, "op_id", opID, "kind", "settle", "success", "1", "amount", actual, "created_at", now)
redis.call("XADD", outboxKey, "*", "op_id", opID, "kind", "settle", "req_id", reqID, "amount", actual, "ts", now)
return {1, "ok"}
`)

// LuaMatureScript atomically moves owner earnings_pending -> earnings_available.
// KEYS: [1]=opKey, [2]=balKey, [3]=ledgerKey, [4]=headKey, [5]=outboxKey
// ARGV: [1]=amount, [2]=opID, [3]=ownerID, [4]=now, [5]=expectedPrevHash, [6]=entryHash, [7]=ledgerID, [8]=postingsJSON
var LuaMatureScript = redis.NewScript(luaDecimalHelpers + `
local opKey, balKey, ledgerKey, headKey, outboxKey = KEYS[1], KEYS[2], KEYS[3], KEYS[4], KEYS[5]
local amount, opID, ownerID, now, expectedPrevHash, entryHash, ledgerID, postingsJSON = ARGV[1], ARGV[2], ARGV[3], ARGV[4], ARGV[5], ARGV[6], ARGV[7], ARGV[8]

if not check_key_type(opKey, "hash") or not check_key_type(balKey, "hash") or not check_key_type(ledgerKey, "stream") or not check_key_type(headKey, "string") or not check_key_type(outboxKey, "stream") then
  return {-3, "wrong_key_type"}
end
if redis.call("EXISTS", opKey) == 1 then
  return {0, "idempotent"}
end
if not is_valid_money(amount) or amount == "0" then
  return {-1, "invalid_amount"}
end
local curHead = redis.call("GET", headKey)
if not curHead then curHead = GENESIS_HASH end
if curHead ~= expectedPrevHash then
  return {-2, "head_mismatch", curHead}
end

local curPending, ok1 = hget_money(balKey, "earnings_pending")
local curAvail, ok2 = hget_money(balKey, "earnings_available")
if not ok1 or not ok2 then return {-3, "corrupt_balance"} end

if dec_cmp(curPending, amount) < 0 then
  return {-1, "invalid_amount"}
end
local newPending, err1 = dec_sub(curPending, amount)
local newAvail, err2 = dec_add(curAvail, amount)
if err1 or err2 then return {-1, "overflow"} end

local balRev = bump_rev(balKey)
redis.call("HSET", balKey, "earnings_pending", newPending, "earnings_available", newAvail, "revision", balRev, "updated_at", now)
redis.call("SET", headKey, entryHash)
redis.call("XADD", ledgerKey, "*", "ledger_id", ledgerID, "op_id", opID, "kind", "mature", "ref_id", ownerID, "postings", postingsJSON, "prev_hash", expectedPrevHash, "entry_hash", entryHash, "ts", now)
redis.call("HSET", opKey, "op_id", opID, "kind", "mature", "success", "1", "amount", amount, "created_at", now)
redis.call("XADD", outboxKey, "*", "op_id", opID, "kind", "mature", "amount", amount, "ts", now)
return {1, "ok"}
`)

// LuaReservePayoutScript atomically moves owner earnings_available -> payout_reserved.
// KEYS: [1]=opKey, [2]=balKey, [3]=ledgerKey, [4]=headKey, [5]=outboxKey
// ARGV: [1]=amount, [2]=opID, [3]=payoutID, [4]=now, [5]=expectedPrevHash, [6]=entryHash, [7]=ledgerID, [8]=postingsJSON
var LuaReservePayoutScript = redis.NewScript(luaDecimalHelpers + `
local opKey, balKey, ledgerKey, headKey, outboxKey = KEYS[1], KEYS[2], KEYS[3], KEYS[4], KEYS[5]
local amount, opID, payoutID, now, expectedPrevHash, entryHash, ledgerID, postingsJSON = ARGV[1], ARGV[2], ARGV[3], ARGV[4], ARGV[5], ARGV[6], ARGV[7], ARGV[8]

if not check_key_type(opKey, "hash") or not check_key_type(balKey, "hash") or not check_key_type(ledgerKey, "stream") or not check_key_type(headKey, "string") or not check_key_type(outboxKey, "stream") then
  return {-3, "wrong_key_type"}
end
if redis.call("EXISTS", opKey) == 1 then
  return {0, "idempotent"}
end
if not is_valid_money(amount) or amount == "0" then
  return {-1, "invalid_amount"}
end
local curHead = redis.call("GET", headKey)
if not curHead then curHead = GENESIS_HASH end
if curHead ~= expectedPrevHash then
  return {-2, "head_mismatch", curHead}
end

local curAvail, ok1 = hget_money(balKey, "earnings_available")
local curRes, ok2 = hget_money(balKey, "payout_reserved")
if not ok1 or not ok2 then return {-3, "corrupt_balance"} end

if dec_cmp(curAvail, amount) < 0 then
  return {-1, "invalid_amount"}
end
local newAvail, err1 = dec_sub(curAvail, amount)
local newRes, err2 = dec_add(curRes, amount)
if err1 or err2 then return {-1, "overflow"} end

local balRev = bump_rev(balKey)
redis.call("HSET", balKey, "earnings_available", newAvail, "payout_reserved", newRes, "revision", balRev, "updated_at", now)
redis.call("SET", headKey, entryHash)
redis.call("XADD", ledgerKey, "*", "ledger_id", ledgerID, "op_id", opID, "kind", "payout_reserve", "ref_id", payoutID, "postings", postingsJSON, "prev_hash", expectedPrevHash, "entry_hash", entryHash, "ts", now)
redis.call("HSET", opKey, "op_id", opID, "kind", "payout_reserve", "success", "1", "amount", amount, "created_at", now)
redis.call("XADD", outboxKey, "*", "op_id", opID, "kind", "payout_reserve", "ref_id", payoutID, "amount", amount, "ts", now)
return {1, "ok"}
`)

// LuaBroadcastPayoutScript atomically clears payout_reserved, deducts cash_hot, and records network_fee_expense.
// KEYS: [1]=opKey, [2]=balKey, [3]=platKey, [4]=ledgerKey, [5]=headKey, [6]=outboxKey
// ARGV: [1]=amount, [2]=fee, [3]=opID, [4]=payoutID, [5]=now, [6]=expectedPrevHash, [7]=entryHash, [8]=ledgerID, [9]=postingsJSON
var LuaBroadcastPayoutScript = redis.NewScript(luaDecimalHelpers + `
local opKey, balKey, platKey, ledgerKey, headKey, outboxKey = KEYS[1], KEYS[2], KEYS[3], KEYS[4], KEYS[5], KEYS[6]
local amount, fee, opID, payoutID, now, expectedPrevHash, entryHash, ledgerID, postingsJSON = ARGV[1], ARGV[2], ARGV[3], ARGV[4], ARGV[5], ARGV[6], ARGV[7], ARGV[8], ARGV[9]

if not check_key_type(opKey, "hash") or not check_key_type(balKey, "hash") or not check_key_type(platKey, "hash") or not check_key_type(ledgerKey, "stream") or not check_key_type(headKey, "string") or not check_key_type(outboxKey, "stream") then
  return {-3, "wrong_key_type"}
end
if redis.call("EXISTS", opKey) == 1 then
  return {0, "idempotent"}
end
if not is_valid_money(amount) or amount == "0" or not is_valid_money(fee) then
  return {-1, "invalid_amount"}
end
local curHead = redis.call("GET", headKey)
if not curHead then curHead = GENESIS_HASH end
if curHead ~= expectedPrevHash then
  return {-2, "head_mismatch", curHead}
end

local totalOut, err0 = dec_add(amount, fee)
if err0 then return {-1, "overflow"} end

local curRes, ok1 = hget_money(balKey, "payout_reserved")
local curCash, ok2 = hget_money(platKey, "cash_hot")
local curFeeExp, ok3 = hget_money(platKey, "network_fee_expense")
if not ok1 or not ok2 or not ok3 then return {-3, "corrupt_balance"} end

if dec_cmp(curRes, amount) < 0 or dec_cmp(curCash, totalOut) < 0 then
  return {-1, "insufficient_funds"}
end
local newRes, err1 = dec_sub(curRes, amount)
local newCash, err2 = dec_sub(curCash, totalOut)
local newFeeExp, err3 = dec_add(curFeeExp, fee)
if err1 or err2 or err3 then return {-1, "overflow"} end

local balRev = bump_rev(balKey)
local platRev = bump_rev(platKey)
redis.call("HSET", balKey, "payout_reserved", newRes, "revision", balRev, "updated_at", now)
redis.call("HSET", platKey, "cash_hot", newCash, "network_fee_expense", newFeeExp, "revision", platRev, "updated_at", now)
redis.call("SET", headKey, entryHash)
redis.call("XADD", ledgerKey, "*", "ledger_id", ledgerID, "op_id", opID, "kind", "payout_broadcast", "ref_id", payoutID, "postings", postingsJSON, "prev_hash", expectedPrevHash, "entry_hash", entryHash, "ts", now)
redis.call("HSET", opKey, "op_id", opID, "kind", "payout_broadcast", "success", "1", "amount", amount, "created_at", now)
redis.call("XADD", outboxKey, "*", "op_id", opID, "kind", "payout_broadcast", "ref_id", payoutID, "amount", amount, "ts", now)
return {1, "ok"}
`)

// LuaPayShadowScript pays verified A19 shadow work from verification_expense -> owner.pending (C5).
// Optional budget enforcement (MESH-H5):
// KEYS: [1]=opKey, [2]=ownerBalKey, [3]=platKey, [4]=ledgerKey, [5]=headKey, [6]=outboxKey, [7]=dailyBudgetKey (optional)
// ARGV: [1]=amount, [2]=opID, [3]=refID, [4]=now, [5]=expectedPrevHash, [6]=entryHash, [7]=ledgerID, [8]=postingsJSON, [9]=seedBudget (opt), [10]=dailyCap (opt)
var LuaPayShadowScript = redis.NewScript(luaDecimalHelpers + `
local opKey, ownerBalKey, platKey, ledgerKey, headKey, outboxKey = KEYS[1], KEYS[2], KEYS[3], KEYS[4], KEYS[5], KEYS[6]
local dailyBudgetKey = KEYS[7]
local amount, opID, refID, now, expectedPrevHash, entryHash, ledgerID, postingsJSON = ARGV[1], ARGV[2], ARGV[3], ARGV[4], ARGV[5], ARGV[6], ARGV[7], ARGV[8]
local seedBudget, dailyCap = ARGV[9], ARGV[10]
local hasSeedBudget = (seedBudget and seedBudget ~= "")
local hasDailyCap = (dailyCap and dailyCap ~= "" and dailyCap ~= "0")

if not check_key_type(opKey, "hash") or not check_key_type(ownerBalKey, "hash") or not check_key_type(platKey, "hash") or not check_key_type(ledgerKey, "stream") or not check_key_type(headKey, "string") or not check_key_type(outboxKey, "stream") then
  return {-3, "wrong_key_type"}
end
if hasDailyCap then
  if not dailyBudgetKey or dailyBudgetKey == "" then
    return {-1, "invalid_amount"}
  end
  if not check_key_type(dailyBudgetKey, "string") then
    return {-3, "wrong_key_type"}
  end
end
if redis.call("EXISTS", opKey) == 1 then
  return {0, "idempotent"}
end
if not is_valid_money(amount) or amount == "0" then
  return {-1, "invalid_amount"}
end
if hasSeedBudget and not is_valid_money(seedBudget) then
  return {-1, "invalid_amount"}
end
if hasDailyCap and not is_valid_money(dailyCap) then
  return {-1, "invalid_amount"}
end
local curHead = redis.call("GET", headKey)
if not curHead then curHead = GENESIS_HASH end
if curHead ~= expectedPrevHash then
  return {-2, "head_mismatch", curHead}
end

local curPending, ok1 = hget_money(ownerBalKey, "earnings_pending")
local curVerExp, ok2 = hget_money(platKey, "verification_expense")
if not ok1 or not ok2 then return {-3, "corrupt_balance"} end

local newPending, err1 = dec_add(curPending, amount)
local newVerExp, err2 = dec_add(curVerExp, amount)
if err1 or err2 then return {-1, "overflow"} end

if hasSeedBudget then
  local curEquity, okEq = hget_money(platKey, "equity")
  if not okEq then return {-3, "corrupt_balance"} end
  local eqShare = dec_div_int(curEquity, 20)
  local totalBudget, bErr = dec_add(seedBudget, eqShare)
  if bErr then totalBudget = MAX_MONEY end
  if dec_cmp(newVerExp, totalBudget) > 0 then
    return {-1, "budget_exhausted"}
  end
end

local newDaily = nil
if hasDailyCap then
  local curDaily = redis.call("GET", dailyBudgetKey)
  if not curDaily or curDaily == "" then curDaily = "0" end
  if not is_valid_money(curDaily) then return {-3, "corrupt_balance"} end
  local dErr
  newDaily, dErr = dec_add(curDaily, amount)
  if dErr or dec_cmp(newDaily, dailyCap) > 0 then
    return {-1, "budget_exhausted"}
  end
end

local balRev = bump_rev(ownerBalKey)
local platRev = bump_rev(platKey)
redis.call("HSET", ownerBalKey, "earnings_pending", newPending, "revision", balRev, "updated_at", now)
redis.call("HSET", platKey, "verification_expense", newVerExp, "revision", platRev, "updated_at", now)
if newDaily ~= nil then
  redis.call("SET", dailyBudgetKey, newDaily, "EX", 2764800)
end
redis.call("SET", headKey, entryHash)
redis.call("XADD", ledgerKey, "*", "ledger_id", ledgerID, "op_id", opID, "kind", "shadow_pay", "ref_id", refID, "postings", postingsJSON, "prev_hash", expectedPrevHash, "entry_hash", entryHash, "ts", now)
redis.call("HSET", opKey, "op_id", opID, "kind", "shadow_pay", "success", "1", "amount", amount, "created_at", now)
redis.call("XADD", outboxKey, "*", "op_id", opID, "kind", "shadow_pay", "amount", amount, "ts", now)
return {1, "ok"}
`)

// LuaHoldEarningsScript atomically moves matured owner earnings_available -> earnings_pending during a fraud hold (C5).
// Optional ARGV[9]="1" (allowPartial, MESH-H3) returns {0, "idempotent", existingAmt}, {0, "no_available", "0"},
// {-2, "clamp_amount", curAvail} so caller can re-hash with exact clamped amount, or {1, "ok", heldAmt}.
// KEYS: [1]=opKey, [2]=ownerBalKey, [3]=ledgerKey, [4]=headKey, [5]=outboxKey
// ARGV: [1]=amount, [2]=opID, [3]=refID, [4]=now, [5]=expectedPrevHash, [6]=entryHash, [7]=ledgerID, [8]=postingsJSON, [9]=allowPartial (opt)
var LuaHoldEarningsScript = redis.NewScript(luaDecimalHelpers + `
local opKey, ownerBalKey, ledgerKey, headKey, outboxKey = KEYS[1], KEYS[2], KEYS[3], KEYS[4], KEYS[5]
local amount, opID, refID, now, expectedPrevHash, entryHash, ledgerID, postingsJSON = ARGV[1], ARGV[2], ARGV[3], ARGV[4], ARGV[5], ARGV[6], ARGV[7], ARGV[8]
local allowPartial = (ARGV[9] == "1")

if not check_key_type(opKey, "hash") or not check_key_type(ownerBalKey, "hash") or not check_key_type(ledgerKey, "stream") or not check_key_type(headKey, "string") or not check_key_type(outboxKey, "stream") then
  return {-3, "wrong_key_type"}
end
if redis.call("EXISTS", opKey) == 1 then
  if allowPartial then
    local existingAmt = redis.call("HGET", opKey, "amount")
    if not existingAmt or existingAmt == "" then existingAmt = "0" end
    return {0, "idempotent", existingAmt}
  end
  return {0, "idempotent"}
end
if not is_valid_money(amount) or amount == "0" then
  return {-1, "invalid_amount"}
end
local curHead = redis.call("GET", headKey)
if not curHead then curHead = GENESIS_HASH end
if curHead ~= expectedPrevHash then
  return {-2, "head_mismatch", curHead}
end

local curAvail, ok1 = hget_money(ownerBalKey, "earnings_available")
local curPending, ok2 = hget_money(ownerBalKey, "earnings_pending")
if not ok1 or not ok2 then return {-3, "corrupt_balance"} end

if allowPartial then
  if curAvail == "0" then
    return {0, "no_available", "0"}
  end
  if dec_cmp(curAvail, amount) < 0 then
    return {-2, "clamp_amount", curAvail}
  end
elseif dec_cmp(curAvail, amount) < 0 then
  return {-1, "insufficient_funds"}
end
local newAvail, err1 = dec_sub(curAvail, amount)
local newPending, err2 = dec_add(curPending, amount)
if err1 or err2 then return {-1, "overflow"} end

local balRev = bump_rev(ownerBalKey)
redis.call("HSET", ownerBalKey, "earnings_available", newAvail, "earnings_pending", newPending, "revision", balRev, "updated_at", now)
redis.call("SET", headKey, entryHash)
redis.call("XADD", ledgerKey, "*", "ledger_id", ledgerID, "op_id", opID, "kind", "earnings_hold", "ref_id", refID, "postings", postingsJSON, "prev_hash", expectedPrevHash, "entry_hash", entryHash, "ts", now)
redis.call("HSET", opKey, "op_id", opID, "kind", "earnings_hold", "success", "1", "amount", amount, "created_at", now)
redis.call("XADD", outboxKey, "*", "op_id", opID, "kind", "earnings_hold", "ref_id", refID, "amount", amount, "ts", now)
if allowPartial then
  return {1, "ok", amount}
end
return {1, "ok"}
`)

// LuaCancelPayoutReserveScript atomically moves owner payout_reserved -> earnings_available for unrelayed queued batches.
// KEYS: [1]=opKey, [2]=ownerBalKey, [3]=ledgerKey, [4]=headKey, [5]=outboxKey
// ARGV: [1]=amount, [2]=opID, [3]=payoutID, [4]=now, [5]=expectedPrevHash, [6]=entryHash, [7]=ledgerID, [8]=postingsJSON
var LuaCancelPayoutReserveScript = redis.NewScript(luaDecimalHelpers + `
local opKey, ownerBalKey, ledgerKey, headKey, outboxKey = KEYS[1], KEYS[2], KEYS[3], KEYS[4], KEYS[5]
local amount, opID, payoutID, now, expectedPrevHash, entryHash, ledgerID, postingsJSON = ARGV[1], ARGV[2], ARGV[3], ARGV[4], ARGV[5], ARGV[6], ARGV[7], ARGV[8]

if not check_key_type(opKey, "hash") or not check_key_type(ownerBalKey, "hash") or not check_key_type(ledgerKey, "stream") or not check_key_type(headKey, "string") or not check_key_type(outboxKey, "stream") then
  return {-3, "wrong_key_type"}
end
if redis.call("EXISTS", opKey) == 1 then
  return {0, "idempotent"}
end
if not is_valid_money(amount) or amount == "0" then
  return {-1, "invalid_amount"}
end
local curHead = redis.call("GET", headKey)
if not curHead then curHead = GENESIS_HASH end
if curHead ~= expectedPrevHash then
  return {-2, "head_mismatch", curHead}
end

local curRes, ok1 = hget_money(ownerBalKey, "payout_reserved")
local curAvail, ok2 = hget_money(ownerBalKey, "earnings_available")
if not ok1 or not ok2 then return {-3, "corrupt_balance"} end

if dec_cmp(curRes, amount) < 0 then
  return {-1, "insufficient_funds"}
end
local newRes, err1 = dec_sub(curRes, amount)
local newAvail, err2 = dec_add(curAvail, amount)
if err1 or err2 then return {-1, "overflow"} end

local balRev = bump_rev(ownerBalKey)
redis.call("HSET", ownerBalKey, "payout_reserved", newRes, "earnings_available", newAvail, "revision", balRev, "updated_at", now)
redis.call("SET", headKey, entryHash)
redis.call("XADD", ledgerKey, "*", "ledger_id", ledgerID, "op_id", opID, "kind", "payout_cancel", "ref_id", payoutID, "postings", postingsJSON, "prev_hash", expectedPrevHash, "entry_hash", entryHash, "ts", now)
redis.call("HSET", opKey, "op_id", opID, "kind", "payout_cancel", "success", "1", "amount", amount, "created_at", now)
redis.call("XADD", outboxKey, "*", "op_id", opID, "kind", "payout_cancel", "ref_id", payoutID, "amount", amount, "ts", now)
return {1, "ok"}
`)

// LuaReorgReversalScript atomically reverses deposit D on reorg/decrease without ever forcing user.available negative (C5/C8),
// and optionally updates the wallet-cursor checkpoint (txid, addr, gen) in the same atomic transaction (PAY-H4).
// KEYS: [1]=opKey, [2]=balKey, [3]=platKey, [4]=ledgerKey, [5]=headKey, [6]=outboxKey, [7]=cursorKey (optional)
// ARGV: [1]=depositAmountD, [2]=availDebitA, [3]=deficitLoss, [4]=opID, [5]=refID, [6]=now, [7]=expectedPrevHash, [8]=entryHash, [9]=ledgerID, [10]=postingsJSON, [11]=cursorTxID (opt), [12]=cursorAddr (opt), [13]=cursorGen (opt)
var LuaReorgReversalScript = redis.NewScript(luaDecimalHelpers + `
local opKey, balKey, platKey, ledgerKey, headKey, outboxKey = KEYS[1], KEYS[2], KEYS[3], KEYS[4], KEYS[5], KEYS[6]
local cursorKey = KEYS[7]
local depositD, debitA, deficitLoss, opID, refID, now, expectedPrevHash, entryHash, ledgerID, postingsJSON = ARGV[1], ARGV[2], ARGV[3], ARGV[4], ARGV[5], ARGV[6], ARGV[7], ARGV[8], ARGV[9], ARGV[10]
local cursorTxID, cursorAddr, cursorGen = ARGV[11], ARGV[12], ARGV[13]
local hasCursor = (cursorKey and cursorKey ~= "" and cursorTxID and cursorTxID ~= "" and cursorAddr and cursorAddr ~= "" and cursorGen and cursorGen ~= "")

if not check_key_type(opKey, "hash") or not check_key_type(balKey, "hash") or not check_key_type(platKey, "hash") or not check_key_type(ledgerKey, "stream") or not check_key_type(headKey, "string") or not check_key_type(outboxKey, "stream") then
  return {-3, "wrong_key_type"}
end
if hasCursor and not check_key_type(cursorKey, "string") then
  return {-3, "wrong_key_type"}
end
if redis.call("EXISTS", opKey) == 1 then
  return {0, "idempotent"}
end
if not is_valid_money(depositD) or depositD == "0" or not is_valid_money(debitA) or not is_valid_money(deficitLoss) then
  return {-1, "invalid_amount"}
end
if hasCursor and not string.match(cursorGen, "^[0-9]+$") then
  return {-1, "invalid_amount"}
end
local sumCheck, sumErr = dec_add(debitA, deficitLoss)
if sumErr or sumCheck ~= depositD then
  return {-1, "invalid_amount"}
end
local curHead = redis.call("GET", headKey)
if not curHead then curHead = GENESIS_HASH end
if curHead ~= expectedPrevHash then
  return {-2, "head_mismatch", curHead}
end

local curAvail, ok1 = hget_money(balKey, "available")
local curCash, ok2 = hget_money(platKey, "cash_hot")
local curLoss, ok3 = hget_money(platKey, "chain_loss_expense")
if not ok1 or not ok2 or not ok3 then return {-3, "corrupt_balance"} end

-- Re-verify user.available hasn't dropped below debitA since snapshot
if dec_cmp(curAvail, debitA) < 0 then
  return {-2, "head_mismatch", curHead}
end
if dec_cmp(curCash, depositD) < 0 then
  return {-1, "insufficient_cash_hot"}
end

local newAvail, err1 = dec_sub(curAvail, debitA)
local newCash, err2 = dec_sub(curCash, depositD)
local newLoss, err3 = dec_add(curLoss, deficitLoss)
if err1 or err2 or err3 then return {-1, "overflow"} end

if hasCursor then
  local okCur, curErr = update_wallet_cursor(cursorKey, cursorTxID .. ":" .. cursorAddr, depositD, true, cursorGen, "")
  if not okCur then return {-1, curErr} end
end

local balRev = bump_rev(balKey)
local platRev = bump_rev(platKey)
if dec_cmp(deficitLoss, "0") > 0 then
  redis.call("HSET", balKey, "available", newAvail, "frozen", "1", "revision", balRev, "updated_at", now)
else
  redis.call("HSET", balKey, "available", newAvail, "revision", balRev, "updated_at", now)
end
redis.call("HSET", platKey, "cash_hot", newCash, "chain_loss_expense", newLoss, "revision", platRev, "updated_at", now)
redis.call("SET", headKey, entryHash)
redis.call("XADD", ledgerKey, "*", "ledger_id", ledgerID, "op_id", opID, "kind", "reorg_reversal", "ref_id", refID, "postings", postingsJSON, "prev_hash", expectedPrevHash, "entry_hash", entryHash, "ts", now)
redis.call("HSET", opKey, "op_id", opID, "kind", "reorg_reversal", "success", "1", "amount", depositD, "created_at", now)
redis.call("XADD", outboxKey, "*", "op_id", opID, "kind", "reorg_reversal", "ref_id", refID, "amount", depositD, "ts", now)
return {1, "ok"}
`)

// LuaReconcileScript atomically checks C5/C8 conservation and non-negative canonical money strings
// across all <prefix>balance:* hashes and <prefix>platform in a single Redis execution.
// KEYS: [1]=platKey
// ARGV: [1]=balPref
var LuaReconcileScript = redis.NewScript(luaDecimalHelpers + `
local platKey = KEYS[1]
local balPref = ARGV[1]

if not check_key_type(platKey, "hash") then
  return {-3, "wrong_key_type", "platform"}
end

local liabilities = "0"
local cursor = "0"
local seen = {}
local balFields = {"available", "reserved", "earnings_pending", "earnings_available", "payout_reserved"}
repeat
  local scanRes = redis.call("SCAN", cursor, "MATCH", balPref .. "*", "COUNT", 500)
  cursor = scanRes[1]
  local keys = scanRes[2]
  for i = 1, #keys do
    local k = keys[i]
    if string.sub(k, 1, #balPref) == balPref and not seen[k] then
      seen[k] = true
      if not check_key_type(k, "hash") then
        return {-3, "wrong_key_type", k}
      end
      for j = 1, #balFields do
        local v, ok = hget_money(k, balFields[j])
        if not ok then
          return {-3, "corrupt_balance", k .. "." .. balFields[j]}
        end
        local err
        liabilities, err = dec_add(liabilities, v)
        if err then
          return {-3, "overflow", k .. "." .. balFields[j]}
        end
      end
    end
  end
until cursor == "0"

local equity, okEq = hget_money(platKey, "equity")
if not okEq then
  return {-3, "corrupt_balance", "platform.equity"}
end
local totalLiaEq, errLia = dec_add(liabilities, equity)
if errLia then
  return {-3, "overflow", "platform.equity"}
end

local assetsAndExp = "0"
local platFields = {"cash_hot", "cash_cold", "cash_in_transit", "network_fee_expense", "verification_expense", "chain_loss_expense"}
for j = 1, #platFields do
  local v, ok = hget_money(platKey, platFields[j])
  if not ok then
    return {-3, "corrupt_balance", "platform." .. platFields[j]}
  end
  local err
  assetsAndExp, err = dec_add(assetsAndExp, v)
  if err then
    return {-3, "overflow", "platform." .. platFields[j]}
  end
end

if dec_cmp(totalLiaEq, assetsAndExp) ~= 0 then
  return {0, totalLiaEq, assetsAndExp}
end
return {1, totalLiaEq, assetsAndExp}
`)
