package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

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
