package store

import (
	"context"
	"encoding/json"
	"errors"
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
		if err := conn.HSet(ctx, rs.KeyPrefix()+"requests:active", req.RequestID, string(b)).Err(); err != nil {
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
		return rs.Client().HDel(ctx, rs.KeyPrefix()+"requests:active", reqID).Err()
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
		for _, raw := range m {
			var ar ActiveRequest
			if err := json.Unmarshal([]byte(raw), &ar); err == nil {
				out = append(out, &ar)
			}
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
		if err == nil && raw != "" {
			var h HoldRecord
			if json.Unmarshal([]byte(raw), &h) == nil {
				return &h, nil
			}
		}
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

// ResolveAPIKeyByHash looks up an active API key directly in Redis without WATCH(meta)/loadTx/WAITAOF.
// LastUsedAt is persisted at most once per minute per key to avoid hot-path write amplification.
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
			ts := now
			rec.LastUsedAt = &ts
			if b, mErr := json.Marshal(&rec); mErr == nil {
				_ = rs.Client().Set(ctx, p+"key:"+id, b, 0).Err()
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
		_, err = rs.Client().Pipelined(ctx, func(pipe redis.Pipeliner) error {
			pipe.Set(ctx, p+"request:"+rec.RequestID, b, 0)
			pipe.RPush(ctx, p+"requests:idx", rec.RequestID)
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
		if err := rs.Client().Set(ctx, p+"request:"+requestID, b, 0).Err(); err != nil {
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

// EmitLiveEvent appends a live invalidation event using direct INCR/HINCRBY + RPUSH/LTRIM on live:<account>.
// Uses live:<account> (not live-cache:<account>) so RedisStore.loadTx never hits WRONGTYPE.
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
		ev := LiveEvent{
			EventID:    formatEventID(seqCmd.Val()),
			AccountID:  accountID,
			Topic:      topic,
			ResourceID: resourceID,
			Revision:   revCmd.Val(),
			Action:     "invalidate",
		}
		b, err := json.Marshal(&ev)
		if err != nil {
			return err
		}
		liveKey := p + "live:" + accountID
		_, err = rs.Client().Pipelined(ctx, func(pipe redis.Pipeliner) error {
			pipe.RPush(ctx, liveKey, b)
			pipe.LTrim(ctx, liveKey, -1000, -1)
			return nil
		})
		return err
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

// UpdateNodeHeartbeat mutates a single node:<id> record directly in Redis without WATCH(meta)/loadTx/WAITAOF.
func UpdateNodeHeartbeat(ctx context.Context, st Store, nodeID string, mutate func(rec *NodeRecord)) error {
	if nodeID == "" || mutate == nil {
		return nil
	}
	if rs, ok := st.(*RedisStore); ok && rs != nil {
		p := rs.KeyPrefix()
		raw, err := rs.Client().Get(ctx, p+"node:"+nodeID).Bytes()
		if errors.Is(err, redis.Nil) {
			return nil
		}
		if err != nil {
			return err
		}
		var rec NodeRecord
		if err := json.Unmarshal(raw, &rec); err != nil {
			return err
		}
		mutate(&rec)
		b, err := json.Marshal(&rec)
		if err != nil {
			return err
		}
		return rs.Client().Set(ctx, p+"node:"+nodeID, b, 0).Err()
	}
	return st.WithLock(func(tx *Tx) error {
		if rec, ok := tx.Nodes[nodeID]; ok && rec != nil {
			mutate(rec)
		}
		return nil
	})
}

// ConsumeNodeJTIAndLoad atomically claims a node JWT JTI (using HSetNX on cv:v1:jtis)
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
		claimed, cErr := rs.Client().HSetNX(ctx, p+"jtis", jti, now.UTC().Format(time.RFC3339Nano)).Result()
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
