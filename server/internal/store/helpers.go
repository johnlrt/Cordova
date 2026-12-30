package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/johnlrt/deliciouscow/server/internal/types"
	"github.com/redis/go-redis/v9"
)

func IsControlClosed(val string) bool {
	return strings.HasPrefix(val, "closed")
}

func GetControl(ctx context.Context, st Store, domain string) (string, error) {
	if rs, ok := st.(*RedisStore); ok && rs != nil {
		return rs.GetControl(ctx, domain)
	}
	val := "open"
	err := st.WithReadLock(func(tx *Tx) error {
		if v := tx.Controls[domain]; v != "" {
			val = v
		}
		return nil
	})
	return val, err
}

func SetControl(ctx context.Context, st Store, domain, value string) error {
	if rs, ok := st.(*RedisStore); ok && rs != nil {
		return rs.SetControl(ctx, domain, value)
	}
	return st.WithLock(func(tx *Tx) error {
		tx.Controls[domain] = value
		return nil
	})
}

func TrackActiveRequest(ctx context.Context, st Store, req *ActiveRequest) error {
	if req == nil || req.RequestID == "" {
		return nil
	}
	if rs, ok := st.(*RedisStore); ok && rs != nil {
		b, err := json.Marshal(req)
		if err != nil {
			return err
		}
		conn := rs.Client().Conn()
		defer conn.Close()
		if _, err := conn.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
			pipe.HSet(ctx, rs.KeyPrefix()+"requests:active", req.RequestID, string(b))
			pipe.HIncrBy(ctx, rs.KeyPrefix()+"meta", "seq", 1)
			return nil
		}); err != nil {
			return err
		}
		return rs.waitAOFOnConn(ctx, conn)
	}
	return st.WithLock(func(tx *Tx) error {
		cp := *req
		tx.ActiveRequests[req.RequestID] = &cp
		return nil
	})
}

func ClearActiveRequest(ctx context.Context, st Store, reqID string) error {
	if reqID == "" {
		return nil
	}
	if rs, ok := st.(*RedisStore); ok && rs != nil {
		_, err := rs.Client().TxPipelined(ctx, func(pipe redis.Pipeliner) error {
			pipe.HDel(ctx, rs.KeyPrefix()+"requests:active", reqID)
			pipe.HIncrBy(ctx, rs.KeyPrefix()+"meta", "seq", 1)
			return nil
		})
		return err
	}
	return st.WithLock(func(tx *Tx) error {
		delete(tx.ActiveRequests, reqID)
		return nil
	})
}

func ListActiveRequests(ctx context.Context, st Store) ([]*ActiveRequest, error) {
	if rs, ok := st.(*RedisStore); ok && rs != nil {
		m, err := rs.Client().HGetAll(ctx, rs.KeyPrefix()+"requests:active").Result()
		if err != nil && !errors.Is(err, redis.Nil) {
			return nil, err
		}
		out := make([]*ActiveRequest, 0, len(m))
		for id, raw := range m {
			var ar ActiveRequest
			if err := json.Unmarshal([]byte(raw), &ar); err != nil {
				return nil, fmt.Errorf("decode active request %s: %w", id, err)
			}
			out = append(out, &ar)
		}
		return out, nil
	}
	var out []*ActiveRequest
	err := st.WithReadLock(func(tx *Tx) error {
		for _, ar := range tx.ActiveRequests {
			cp := *ar
			out = append(out, &cp)
		}
		return nil
	})
	return out, err
}

func HasOperation(ctx context.Context, st Store, opID string) (bool, error) {
	if opID == "" {
		return false, nil
	}
	if rs, ok := st.(*RedisStore); ok && rs != nil {
		n, err := rs.Client().Exists(ctx, rs.KeyPrefix()+"operation:"+opID).Result()
		if err != nil {
			return false, err
		}
		return n > 0, nil
	}
	var found bool
	err := st.WithReadLock(func(tx *Tx) error {
		_, found = tx.Tombstones[opID]
		return nil
	})
	return found, err
}

// GetOperationAmount returns the recorded piconero amount of an idempotency tombstone operation, if present.
func GetOperationAmount(ctx context.Context, st Store, opID string) (types.Money, bool, error) {
	if opID == "" {
		return 0, false, nil
	}
	if rs, ok := st.(*RedisStore); ok && rs != nil {
		raw, err := rs.Client().HGet(ctx, rs.KeyPrefix()+"operation:"+opID, "amount").Result()
		if errors.Is(err, redis.Nil) {
			return 0, false, nil
		}
		if err != nil {
			return 0, false, err
		}
		if raw == "" {
			return 0, true, nil
		}
		amt, pErr := types.ParseMoney(raw)
		if pErr != nil {
			return 0, false, pErr
		}
		return amt, true, nil
	}
	var amt types.Money
	var found bool
	err := st.WithReadLock(func(tx *Tx) error {
		if t, ok := tx.Tombstones[opID]; ok && t != nil {
			amt = t.Amount
			found = true
		}
		return nil
	})
	return amt, found, err
}

func SaveHold(ctx context.Context, st Store, hold *HoldRecord) error {
	if hold == nil || hold.NodeID == "" {
		return nil
	}
	if rs, ok := st.(*RedisStore); ok && rs != nil {
		b, err := json.Marshal(hold)
		if err != nil {
			return err
		}
		conn := rs.Client().Conn()
		defer conn.Close()
		if _, err := conn.Pipelined(ctx, func(pipe redis.Pipeliner) error {
			pipe.SAdd(ctx, rs.KeyPrefix()+"holds:idx", hold.NodeID)
			pipe.Set(ctx, rs.KeyPrefix()+"hold:"+hold.NodeID, string(b), 0)
			pipe.HIncrBy(ctx, rs.KeyPrefix()+"meta", "seq", 1)
			return nil
		}); err != nil {
			return err
		}
		return rs.waitAOFOnConn(ctx, conn)
	}
	return st.WithLock(func(tx *Tx) error {
		cp := *hold
		tx.Holds[hold.NodeID] = &cp
		return nil
	})
}

func GetHold(ctx context.Context, st Store, nodeID string) (*HoldRecord, error) {
	if rs, ok := st.(*RedisStore); ok && rs != nil {
		raw, err := rs.Client().Get(ctx, rs.KeyPrefix()+"hold:"+nodeID).Result()
		if errors.Is(err, redis.Nil) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if raw == "" {
			return nil, nil
		}
		var h HoldRecord
		if err := json.Unmarshal([]byte(raw), &h); err != nil {
			return nil, err
		}
		return &h, nil
	}
	var out *HoldRecord
	err := st.WithReadLock(func(tx *Tx) error {
		if h := tx.Holds[nodeID]; h != nil {
			cp := *h
			out = &cp
		}
		return nil
	})
	return out, err
}

func GetWalletCursor(ctx context.Context, st Store) (*WalletCursor, error) {
	if rs, ok := st.(*RedisStore); ok && rs != nil {
		raw, err := rs.Client().Get(ctx, rs.KeyPrefix()+"wallet-cursor").Result()
		if errors.Is(err, redis.Nil) || raw == "" {
			return &WalletCursor{
				CumulativeCredits: make(map[string]types.Money),
				CreditGeneration:  make(map[string]int),
			}, nil
		}
		if err != nil {
			return nil, err
		}
		var wc WalletCursor
		if err := json.Unmarshal([]byte(raw), &wc); err != nil {
			return nil, err
		}
		if wc.CumulativeCredits == nil {
			wc.CumulativeCredits = make(map[string]types.Money)
		}
		if wc.CreditGeneration == nil {
			wc.CreditGeneration = make(map[string]int)
		}
		if wc.TxHeights == nil {
			wc.TxHeights = make(map[string]uint64)
		}
		return &wc, nil
	}
	var out *WalletCursor
	err := st.WithReadLock(func(tx *Tx) error {
		if tx.WalletCursor == nil {
			out = &WalletCursor{
				CumulativeCredits: make(map[string]types.Money),
				CreditGeneration:  make(map[string]int),
				TxHeights:         make(map[string]uint64),
			}
			return nil
		}
		cp := *tx.WalletCursor
		cp.CumulativeCredits = make(map[string]types.Money, len(tx.WalletCursor.CumulativeCredits))
		for k, v := range tx.WalletCursor.CumulativeCredits {
			cp.CumulativeCredits[k] = v
		}
		cp.CreditGeneration = make(map[string]int, len(tx.WalletCursor.CreditGeneration))
		for k, v := range tx.WalletCursor.CreditGeneration {
			cp.CreditGeneration[k] = v
		}
		cp.TxHeights = make(map[string]uint64, len(tx.WalletCursor.TxHeights))
		for k, v := range tx.WalletCursor.TxHeights {
			cp.TxHeights[k] = v
		}
		out = &cp
		return nil
	})
	return out, err
}

func SaveWalletCursor(ctx context.Context, st Store, wc *WalletCursor) error {
	if wc == nil {
		return nil
	}
	if rs, ok := st.(*RedisStore); ok && rs != nil {
		b, err := json.Marshal(wc)
		if err != nil {
			return err
		}
		conn := rs.Client().Conn()
		defer conn.Close()
		if err := conn.Set(ctx, rs.KeyPrefix()+"wallet-cursor", string(b), 0).Err(); err != nil {
			return err
		}
		return rs.waitAOFOnConn(ctx, conn)
	}
	return st.WithLock(func(tx *Tx) error {
		cp := *wc
		cp.CumulativeCredits = make(map[string]types.Money, len(wc.CumulativeCredits))
		for k, v := range wc.CumulativeCredits {
			cp.CumulativeCredits[k] = v
		}
		cp.CreditGeneration = make(map[string]int, len(wc.CreditGeneration))
		for k, v := range wc.CreditGeneration {
			cp.CreditGeneration[k] = v
		}
		cp.TxHeights = make(map[string]uint64, len(wc.TxHeights))
		for k, v := range wc.TxHeights {
			cp.TxHeights[k] = v
		}
		tx.WalletCursor = &cp
		return nil
	})
}

func RecordEarningLot(ctx context.Context, st Store, lot *EarningLot) error {
	if lot == nil || lot.ID == "" {
		return nil
	}
	return st.WithLock(func(tx *Tx) error {
		cp := *lot
		tx.EarningLots[lot.ID] = &cp
		return nil
	})
}

// TouchAPIKeyLastUsedLua atomically updates last_used_at only if the API key exists and is not revoked.
// KEYS[1]: <prefix>key:<id>, KEYS[2]: <prefix>meta (optional, bumps seq for WithLock CAS)
// ARGV[1]: RFC3339Nano timestamp string
var TouchAPIKeyLastUsedLua = redis.NewScript(`
local raw = redis.call('GET', KEYS[1])
if not raw or raw == '' then
  return 0
end
local rec = cjson.decode(raw)
if rec['revoked_at'] ~= nil and rec['revoked_at'] ~= cjson.null and rec['revoked_at'] ~= '' then
  return -1
end
rec['last_used_at'] = ARGV[1]
if type(rec['permissions']) == 'table' and next(rec['permissions']) == nil then
  rec['permissions'] = cjson.empty_array
end
if type(rec['model_ids']) == 'table' and next(rec['model_ids']) == nil then
  rec['model_ids'] = cjson.empty_array
end
redis.call('SET', KEYS[1], cjson.encode(rec))
if KEYS[2] and KEYS[2] ~= '' then
  redis.call('HINCRBY', KEYS[2], 'seq', 1)
end
return 1
`)

// ResolveAPIKeyByHash looks up an active API key directly in Redis without WATCH(meta)/loadTx/WAITAOF.
// LastUsedAt is persisted at most once per minute per key via Lua checking revoked_at is unset.
func ResolveAPIKeyByHash(ctx context.Context, st Store, verifier string, now time.Time) (*APIKeyRecord, error) {
	if rs, ok := st.(*RedisStore); ok && rs != nil {
		p := rs.KeyPrefix()
		id, err := rs.Client().HGet(ctx, p+"key-by-hash", verifier).Result()
		if errors.Is(err, redis.Nil) || id == "" {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		raw, err := rs.Client().Get(ctx, p+"key:"+id).Bytes()
		if errors.Is(err, redis.Nil) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		var rec APIKeyRecord
		if err := json.Unmarshal(raw, &rec); err != nil {
			return nil, err
		}
		if rec.RevokedAt != nil {
			return nil, ErrNotFound
		}
		if rec.LastUsedAt == nil || now.Sub(*rec.LastUsedAt) >= time.Minute {
			ts := now.UTC()
			if res, lErr := TouchAPIKeyLastUsedLua.Run(ctx, rs.Client(), []string{p + "key:" + id, p + "meta"}, ts.Format(time.RFC3339Nano)).Int64(); lErr == nil {
				if res < 0 || res == 0 {
					return nil, ErrNotFound
				}
				rec.LastUsedAt = &ts
			}
		}
		return &rec, nil
	}
	var out *APIKeyRecord
	err := st.WithLock(func(tx *Tx) error {
		id, ok := tx.KeyHashIndex[verifier]
		if !ok {
			return ErrNotFound
		}
		k := tx.APIKeys[id]
		if k == nil || k.RevokedAt != nil {
			return ErrNotFound
		}
		ts := now
		k.LastUsedAt = &ts
		cp := *k
		out = &cp
		return nil
	})
	return out, err
}

// RecordUsageAccepted writes a newly accepted usage record directly to Redis (SET + RPUSH) without WATCH(meta).
func RecordUsageAccepted(ctx context.Context, st Store, rec UsageRecord) error {
	if rs, ok := st.(*RedisStore); ok && rs != nil {
		b, err := json.Marshal(&rec)
		if err != nil {
			return err
		}
		p := rs.KeyPrefix()
		_, err = rs.Client().TxPipelined(ctx, func(pipe redis.Pipeliner) error {
			pipe.Set(ctx, p+"request:"+rec.RequestID, b, 0)
			pipe.RPush(ctx, p+"requests:idx", rec.RequestID)
			pipe.HIncrBy(ctx, p+"meta", "seq", 1)
			return nil
		})
		return err
	}
	return st.WithLock(func(tx *Tx) error {
		tx.Usage = append(tx.Usage, rec)
		return nil
	})
}

// UpdateUsageTerminal updates a usage record in place and emits a live invalidation event without WATCH(meta).
func UpdateUsageTerminal(ctx context.Context, st Store, requestID, status string, outTokens int, charged types.Money, latencyMS int64, finishedAt time.Time) (string, bool, error) {
	if rs, ok := st.(*RedisStore); ok && rs != nil {
		p := rs.KeyPrefix()
		raw, err := rs.Client().Get(ctx, p+"request:"+requestID).Bytes()
		if errors.Is(err, redis.Nil) {
			return "", false, nil
		}
		if err != nil {
			return "", false, err
		}
		var rec UsageRecord
		if err := json.Unmarshal(raw, &rec); err != nil {
			return "", false, err
		}
		rec.Status = status
		rec.OutputTokens = outTokens
		if status != "recovering" {
			c := charged
			rec.ChargedPiconero = &c
		}
		lat := latencyMS
		rec.LatencyMS = &lat
		fin := finishedAt
		rec.FinishedAt = &fin
		b, err := json.Marshal(&rec)
		if err != nil {
			return "", false, err
		}
		if _, err := rs.Client().TxPipelined(ctx, func(pipe redis.Pipeliner) error {
			pipe.Set(ctx, p+"request:"+requestID, b, 0)
			pipe.HIncrBy(ctx, p+"meta", "seq", 1)
			return nil
		}); err != nil {
			return "", false, err
		}
		_ = EmitLiveEvent(ctx, st, rec.AccountID, "usage", requestID)
		return rec.AccountID, true, nil
	}
	var accountID string
	var matched bool
	err := st.WithLock(func(tx *Tx) error {
		for i := len(tx.Usage) - 1; i >= 0; i-- {
			if tx.Usage[i].RequestID == requestID {
				matched = true
				accountID = tx.Usage[i].AccountID
				tx.Usage[i].Status = status
				tx.Usage[i].OutputTokens = outTokens
				if status != "recovering" {
					c := charged
					tx.Usage[i].ChargedPiconero = &c
				}
				lat := latencyMS
				tx.Usage[i].LatencyMS = &lat
				fin := finishedAt
				tx.Usage[i].FinishedAt = &fin
				EmitEventLocked(tx, tx.Usage[i].AccountID, "usage", requestID)
				break
			}
		}
		return nil
	})
	return accountID, matched, err
}

// EmitLiveEvent appends a live invalidation event using direct HINCRBY + XADD (MAXLEN ~ 1000)
// on live:<account>, matching Hub.NotifyAccount's XRevRangeN stream schema.
func EmitLiveEvent(ctx context.Context, st Store, accountID, topic, resourceID string) error {
	if accountID == "" {
		return nil
	}
	if rs, ok := st.(*RedisStore); ok && rs != nil {
		p := rs.KeyPrefix()
		revKey := accountID + ":" + topic + ":" + resourceID
		var seqCmd, revCmd *redis.IntCmd
		if _, err := rs.Client().Pipelined(ctx, func(pipe redis.Pipeliner) error {
			seqCmd = pipe.HIncrBy(ctx, p+"meta", "live_seq", 1)
			revCmd = pipe.HIncrBy(ctx, p+"resource-rev", revKey, 1)
			return nil
		}); err != nil {
			return err
		}
		return rs.Client().XAdd(ctx, &redis.XAddArgs{
			Stream: p + "live:" + accountID,
			MaxLen: 1000,
			Approx: true,
			Values: map[string]any{
				"event_id":    formatEventID(seqCmd.Val()),
				"account_id":  accountID,
				"topic":       topic,
				"resource_id": resourceID,
				"revision":    strconv.FormatInt(revCmd.Val(), 10),
				"action":      "invalidate",
			},
		}).Err()
	}
	return st.WithLock(func(tx *Tx) error {
		EmitEventLocked(tx, accountID, topic, resourceID)
		return nil
	})
}

// GetNodesByIDs fetches only the requested node records via a single Redis MGET without full loadTx.
func GetNodesByIDs(ctx context.Context, st Store, ids []string) (map[string]*NodeRecord, error) {
	out := make(map[string]*NodeRecord, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	if rs, ok := st.(*RedisStore); ok && rs != nil {
		p := rs.KeyPrefix()
		keys := make([]string, len(ids))
		for i, id := range ids {
			keys[i] = p + "node:" + id
		}
		vals, err := rs.Client().MGet(ctx, keys...).Result()
		if err != nil {
			return nil, err
		}
		for i, v := range vals {
			if v == nil {
				continue
			}
			var raw []byte
			switch tv := v.(type) {
			case string:
				raw = []byte(tv)
			case []byte:
				raw = tv
			default:
				continue
			}
			var rec NodeRecord
			if json.Unmarshal(raw, &rec) == nil {
				out[ids[i]] = &rec
			}
		}
		return out, nil
	}
	err := st.WithReadLock(func(tx *Tx) error {
		for _, id := range ids {
			if rec, ok := tx.Nodes[id]; ok && rec != nil {
				cp := *rec
				out[id] = &cp
			}
		}
		return nil
	})
	return out, err
}

// UpdateNodeHeartbeatLua atomically updates volatile heartbeat fields (last_seen_at, hardware,
// models, active_slots, max_slots, node_version, and status when not quarantined/revoked) in a
// single Redis Lua round-trip without clobbering concurrent quarantine, revocation, or benchmark fields.
// KEYS: [1]=nodeKey, [2]=metaKey (optional, bumps seq for WithLock CAS)
// ARGV: [1]=patchJSON
var UpdateNodeHeartbeatLua = redis.NewScript(`
local raw = redis.call('GET', KEYS[1])
if not raw or raw == '' then
  return 0
end
local rec = cjson.decode(raw)
local patch = cjson.decode(ARGV[1])
local isQuar = (rec['status'] == 'quarantined')
local isRevoked = (rec['status'] == 'revoked') or (rec['revoked_at'] ~= nil and rec['revoked_at'] ~= cjson.null and rec['revoked_at'] ~= '')

if patch['last_seen_at'] ~= nil and patch['last_seen_at'] ~= cjson.null then
  rec['last_seen_at'] = patch['last_seen_at']
end
if patch['hardware'] ~= nil and patch['hardware'] ~= cjson.null then
  rec['hardware'] = patch['hardware']
end
if patch['models'] ~= nil and patch['models'] ~= cjson.null then
  rec['models'] = patch['models']
end
if patch['active_slots'] ~= nil and patch['active_slots'] ~= cjson.null then
  rec['active_slots'] = patch['active_slots']
end
if patch['max_slots'] ~= nil and patch['max_slots'] ~= cjson.null then
  rec['max_slots'] = patch['max_slots']
end
if patch['node_version'] ~= nil and patch['node_version'] ~= cjson.null and patch['node_version'] ~= '' then
  rec['node_version'] = patch['node_version']
end
if not isQuar and not isRevoked and patch['status'] ~= nil and patch['status'] ~= cjson.null and patch['status'] ~= '' then
  rec['status'] = patch['status']
end
if type(rec['models']) == 'table' and next(rec['models']) == nil then
  rec['models'] = cjson.empty_array
end
redis.call('SET', KEYS[1], cjson.encode(rec))
if KEYS[2] and KEYS[2] ~= '' then
  redis.call('HINCRBY', KEYS[2], 'seq', 1)
end
return 1
`)

// UpdateNodeHeartbeat atomically mutates heartbeat fields on a single node:<id> record via Lua in Redis
// (without overwriting Status="quarantined"/"revoked", RevokedAt, or LastBenchmarkAt) and without WATCH(meta)/loadTx/WAITAOF.
func UpdateNodeHeartbeat(ctx context.Context, st Store, nodeID string, mutate func(rec *NodeRecord)) error {
	if nodeID == "" || mutate == nil {
		return nil
	}
	if rs, ok := st.(*RedisStore); ok && rs != nil {
		p := rs.KeyPrefix()
		key := p + "node:" + nodeID
		raw, err := rs.Client().Get(ctx, key).Bytes()
		if errors.Is(err, redis.Nil) {
			return nil
		}
		if err != nil {
			return err
		}
		var base, next NodeRecord
		if err := json.Unmarshal(raw, &base); err != nil {
			return err
		}
		next = base
		mutate(&next)
		patch := make(map[string]any)
		if next.LastSeenAt != nil {
			patch["last_seen_at"] = next.LastSeenAt.UTC().Format(time.RFC3339Nano)
		}
		if next.Hardware != nil {
			patch["hardware"] = next.Hardware
		}
		if next.Models != nil {
			patch["models"] = next.Models
		}
		if next.ActiveSlots != base.ActiveSlots {
			patch["active_slots"] = next.ActiveSlots
		}
		if next.MaxSlots != base.MaxSlots {
			patch["max_slots"] = next.MaxSlots
		}
		if next.NodeVersion != base.NodeVersion && next.NodeVersion != "" {
			patch["node_version"] = next.NodeVersion
		}
		if next.Status != base.Status && next.Status != "" && base.Status != "quarantined" && base.Status != "revoked" && base.RevokedAt == nil {
			patch["status"] = next.Status
		}
		if len(patch) == 0 {
			return nil
		}
		pb, err := json.Marshal(patch)
		if err != nil {
			return err
		}
		return UpdateNodeHeartbeatLua.Run(ctx, rs.Client(), []string{key, p + "meta"}, string(pb)).Err()
	}
	return st.WithLock(func(tx *Tx) error {
		if rec, ok := tx.Nodes[nodeID]; ok && rec != nil {
			prevStatus := rec.Status
			prevRevoked := rec.RevokedAt
			prevBench := rec.LastBenchmarkAt
			mutate(rec)
			if prevStatus == "quarantined" || prevStatus == "revoked" || prevRevoked != nil {
				rec.Status = prevStatus
				rec.RevokedAt = prevRevoked
			}
			rec.LastBenchmarkAt = prevBench
		}
		return nil
	})
}

// ConsumeNodeJTIAndLoad atomically claims a node JWT JTI using a TTL key (<prefix>jti:<jti>, 15m TTL)
// and loads node:<nodeID> directly without WATCH(meta)/loadTx/WAITAOF.
func ConsumeNodeJTIAndLoad(ctx context.Context, st Store, nodeID, jti string, secretVersion int, now time.Time) (ownerID string, quarantined bool, err error) {
	if rs, ok := st.(*RedisStore); ok && rs != nil {
		p := rs.KeyPrefix()
		raw, gErr := rs.Client().Get(ctx, p+"node:"+nodeID).Bytes()
		if errors.Is(gErr, redis.Nil) {
			return "", false, errors.New("node revoked or version mismatch")
		}
		if gErr != nil {
			return "", false, gErr
		}
		var rec NodeRecord
		if uErr := json.Unmarshal(raw, &rec); uErr != nil {
			return "", false, uErr
		}
		if rec.RevokedAt != nil || rec.SecretVersion != secretVersion {
			return "", false, errors.New("node revoked or version mismatch")
		}
		if rec.Status == "quarantined" {
			return "", true, errors.New("node quarantined")
		}
		claimed, cErr := rs.Client().SetNX(ctx, p+"jti:"+jti, now.UTC().Format(time.RFC3339Nano), 15*time.Minute).Result()
		if cErr != nil {
			return "", false, cErr
		}
		if !claimed {
			return "", false, errors.New("replayed jti")
		}
		return rec.OwnerAccountID, false, nil
	}
	err = st.WithLock(func(tx *Tx) error {
		for k, ts := range tx.UsedJTIs {
			if now.Sub(ts) > 15*time.Minute {
				delete(tx.UsedJTIs, k)
			}
		}
		if _, used := tx.UsedJTIs[jti]; used {
			return errors.New("replayed jti")
		}
		rec, ok := tx.Nodes[nodeID]
		if !ok || rec.RevokedAt != nil || rec.SecretVersion != secretVersion {
			return errors.New("node revoked or version mismatch")
		}
		if rec.Status == "quarantined" {
			quarantined = true
			return errors.New("node quarantined")
		}
		tx.UsedJTIs[jti] = now
		ownerID = rec.OwnerAccountID
		return nil
	})
	return ownerID, quarantined, err
}

// CreateNodeChallenge stores a short-lived auth challenge directly in Redis (EX TTL) without WATCH(meta)/loadTx.
func CreateNodeChallenge(ctx context.Context, st Store, nodeID, nonce string, now, exp time.Time) (bool, error) {
	if rs, ok := st.(*RedisStore); ok && rs != nil {
		p := rs.KeyPrefix()
		raw, err := rs.Client().Get(ctx, p+"node:"+nodeID).Bytes()
		if errors.Is(err, redis.Nil) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		var rec NodeRecord
		if err := json.Unmarshal(raw, &rec); err != nil {
			return false, err
		}
		if rec.RevokedAt != nil {
			return false, nil
		}
		ch := NodeChallenge{
			Nonce:     nonce,
			NodeID:    nodeID,
			ExpiresAt: exp,
		}
		b, err := json.Marshal(&ch)
		if err != nil {
			return false, err
		}
		ttl := exp.Sub(now)
		if ttl < time.Second {
			ttl = time.Second
		}
		if err := rs.Client().Set(ctx, p+"nonce:"+nonce, b, ttl).Err(); err != nil {
			return false, err
		}
		return true, nil
	}
	var exists bool
	err := st.WithLock(func(tx *Tx) error {
		for k, ch := range tx.NodeChallenges {
			if now.After(ch.ExpiresAt) {
				delete(tx.NodeChallenges, k)
			}
		}
		if n, ok := tx.Nodes[nodeID]; ok && n.RevokedAt == nil {
			exists = true
			tx.NodeChallenges[nonce] = &NodeChallenge{
				Nonce:     nonce,
				NodeID:    nodeID,
				ExpiresAt: exp,
			}
		}
		return nil
	})
	return exists, err
}

// ConsumeNodeChallengeAndGetNode atomically consumes a single-use challenge via Redis GETDEL
// and loads node:<nodeID> directly without WATCH(meta)/loadTx.
func ConsumeNodeChallengeAndGetNode(ctx context.Context, st Store, nodeID, nonce string, now time.Time) (*NodeRecord, error) {
	if rs, ok := st.(*RedisStore); ok && rs != nil {
		p := rs.KeyPrefix()
		rawCh, err := rs.Client().GetDel(ctx, p+"nonce:"+nonce).Bytes()
		if errors.Is(err, redis.Nil) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		var ch NodeChallenge
		if err := json.Unmarshal(rawCh, &ch); err != nil {
			return nil, ErrNotFound
		}
		if ch.NodeID != nodeID || now.After(ch.ExpiresAt) {
			return nil, ErrNotFound
		}
		rawNode, err := rs.Client().Get(ctx, p+"node:"+nodeID).Bytes()
		if errors.Is(err, redis.Nil) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		var rec NodeRecord
		if err := json.Unmarshal(rawNode, &rec); err != nil {
			return nil, err
		}
		if rec.RevokedAt != nil {
			return nil, ErrNotFound
		}
		return &rec, nil
	}
	var out *NodeRecord
	err := st.WithLock(func(tx *Tx) error {
		for k, ch := range tx.NodeChallenges {
			if now.After(ch.ExpiresAt) {
				delete(tx.NodeChallenges, k)
			}
		}
		ch, ok := tx.NodeChallenges[nonce]
		if !ok || ch.NodeID != nodeID || now.After(ch.ExpiresAt) {
			return ErrNotFound
		}
		delete(tx.NodeChallenges, nonce)
		n, ok := tx.Nodes[nodeID]
		if !ok || n.RevokedAt != nil {
			return ErrNotFound
		}
		cp := *n
		out = &cp
		return nil
	})
	return out, err
}
