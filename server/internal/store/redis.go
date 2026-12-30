package store

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/johnlrt/deliciouscow/server/internal/types"
	"github.com/redis/go-redis/v9"
)

var ErrStorageDurability = errors.New("storage_unavailable: waitaof durability gate failed")

const (
	LegacyStateKey   = "cordova:v1:state"
	defaultKeyPrefix = "cv:v1:"
	SchemaVersion    = 1
	maxWatchRetries  = 64
)

// RedisStore implements Store backed by Redis 7.2+ using granular C7 keys (cv:v1:*),
// optimistic WATCH(<prefix>meta)/MULTI/EXEC + WAITAOF for non-financial state mutations,
// and dedicated-connection Lua + WAITAOF for financial mutations (C5/C7).
type RedisStore struct {
	client    *redis.Client
	keyPrefix string
	localAOF  int
	replAOF   int
	clock     func() time.Time
}

// BuildRedisOptions constructs redis.Options with optional ACL username (`REDIS_USERNAME`)
// and mutual/server TLS (`REDIS_TLS_ENABLED`, `REDIS_TLS_CA`, `REDIS_TLS_CERT`, `REDIS_TLS_KEY`).
func BuildRedisOptions(addr, password string, db int) (*redis.Options, error) {
	opts := &redis.Options{
		Addr:        addr,
		Username:    strings.TrimSpace(os.Getenv("REDIS_USERNAME")),
		Password:    password,
		DB:          db,
		ReadTimeout: 6 * time.Second,
	}
	tlsFlag := strings.ToLower(strings.TrimSpace(os.Getenv("REDIS_TLS_ENABLED")))
	if tlsFlag == "1" || tlsFlag == "true" {
		tlsCfg := &tls.Config{
			MinVersion: tls.VersionTLS12,
		}
		if caPath := strings.TrimSpace(os.Getenv("REDIS_TLS_CA")); caPath != "" {
			pemBytes, err := os.ReadFile(filepath.Clean(caPath)) // #nosec G304 G703 -- operator-configured REDIS_TLS_CA path
			if err != nil {
				return nil, fmt.Errorf("read REDIS_TLS_CA: %w", err)
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(pemBytes) {
				return nil, errors.New("invalid PEM certificate in REDIS_TLS_CA")
			}
			tlsCfg.RootCAs = pool
		}
		certPath := strings.TrimSpace(os.Getenv("REDIS_TLS_CERT"))
		keyPath := strings.TrimSpace(os.Getenv("REDIS_TLS_KEY"))
		if (certPath == "") != (keyPath == "") {
			return nil, errors.New("REDIS_TLS_CERT and REDIS_TLS_KEY must both be set")
		}
		if certPath != "" && keyPath != "" {
			cert, err := tls.LoadX509KeyPair(certPath, keyPath)
			if err != nil {
				return nil, fmt.Errorf("load REDIS_TLS client cert/key: %w", err)
			}
			tlsCfg.Certificates = []tls.Certificate{cert}
		}
		opts.TLSConfig = tlsCfg
	}
	return opts, nil
}

func NewRedisStore(addr, password string, db int, requireReplica bool, clock func() time.Time) (*RedisStore, error) {
	opts, err := BuildRedisOptions(addr, password, db)
	if err != nil {
		return nil, err
	}
	rdb := redis.NewClient(opts)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := rdb.Ping(ctx).Err(); err != nil {
		_ = rdb.Close()
		return nil, fmt.Errorf("redis ping failed: %w", err)
	}
	return NewRedisStoreFromClient(rdb, defaultKeyPrefix, requireReplica, clock), nil
}

// NewRedisStoreFromClient constructs a RedisStore using an existing *redis.Client.
// If keyPrefix is empty, defaultKeyPrefix ("cv:v1:") is used.
func NewRedisStoreFromClient(rdb *redis.Client, keyPrefix string, requireReplica bool, clock func() time.Time) *RedisStore {
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	if keyPrefix == "" {
		keyPrefix = defaultKeyPrefix
	}
	repl := 0
	if requireReplica {
		repl = 1
	}
	return &RedisStore{
		client:    rdb,
		keyPrefix: keyPrefix,
		localAOF:  1,
		replAOF:   repl,
		clock:     clock,
	}
}

func (r *RedisStore) Client() *redis.Client { return r.client }
func (r *RedisStore) KeyPrefix() string     { return r.keyPrefix }
func (r *RedisStore) LocalAOF() int         { return r.localAOF }
func (r *RedisStore) ReplAOF() int          { return r.replAOF }
func (r *RedisStore) Now() time.Time        { return r.clock() }

func (r *RedisStore) Close() error {
	return r.client.Close()
}

func (r *RedisStore) k(suffix string) string {
	return r.keyPrefix + suffix
}

func (r *RedisStore) GetControl(ctx context.Context, domain string) (string, error) {
	v, err := r.client.Get(ctx, r.k("control:"+domain)).Result()
	if errors.Is(err, redis.Nil) || v == "" {
		return "open", nil
	}
	if err != nil {
		return "", err
	}
	return v, nil
}

func (r *RedisStore) SetControl(ctx context.Context, domain, value string) error {
	conn := r.client.Conn()
	defer conn.Close()
	if err := conn.Set(ctx, r.k("control:"+domain), value, 0).Err(); err != nil {
		return err
	}
	if !IsControlClosed(value) {
		return r.waitAOFOnConn(ctx, conn)
	}
	return nil
}

func parseRedisMoneyStrict(s string) (types.Money, error) {
	if s == "" {
		return 0, nil
	}
	return types.ParseMoney(s)
}

func overlayBalanceFields(acc *Account, fields map[string]string) error {
	if len(fields) == 0 {
		return nil
	}
	var err error
	if v, ok := fields["available"]; ok {
		if acc.AvailablePiconero, err = parseRedisMoneyStrict(v); err != nil {
			return fmt.Errorf("corrupt available balance %q: %w", v, err)
		}
	}
	if v, ok := fields["reserved"]; ok {
		if acc.ReservedPiconero, err = parseRedisMoneyStrict(v); err != nil {
			return fmt.Errorf("corrupt reserved balance %q: %w", v, err)
		}
	}
	if v, ok := fields["earnings_pending"]; ok {
		if acc.EarningsPendingPiconero, err = parseRedisMoneyStrict(v); err != nil {
			return fmt.Errorf("corrupt earnings_pending balance %q: %w", v, err)
		}
	}
	if v, ok := fields["earnings_available"]; ok {
		if acc.EarningsAvailablePiconero, err = parseRedisMoneyStrict(v); err != nil {
			return fmt.Errorf("corrupt earnings_available balance %q: %w", v, err)
		}
	}
	if v, ok := fields["payout_reserved"]; ok {
		if acc.PayoutReservedPiconero, err = parseRedisMoneyStrict(v); err != nil {
			return fmt.Errorf("corrupt payout_reserved balance %q: %w", v, err)
		}
	}
	if v, ok := fields["frozen"]; ok {
		acc.Frozen = v == "1"
	}
	if v, ok := fields["updated_at"]; ok && v != "" {
		if ts, tsErr := time.Parse(time.RFC3339Nano, v); tsErr == nil {
			acc.BalanceUpdatedAt = ts
		}
	}
	return nil
}

func (r *RedisStore) loadTx(ctx context.Context, cmdable redis.Cmdable) (*Tx, error) {
	t := newEmptyTx()

	var (
		metaCmd      *redis.MapStringStringCmd
		ctlBillCmd   *redis.StringCmd
		ctlPayoutCmd *redis.StringCmd
		ctlInfCmd    *redis.StringCmd
		accIdxCmd    *redis.StringSliceCmd
		userIdxCmd   *redis.MapStringStringCmd
		sessIdxCmd   *redis.StringSliceCmd
		stepupIdxCmd *redis.StringSliceCmd
		ticketIdxCmd *redis.StringSliceCmd
		totpCmd      *redis.MapStringStringCmd
		keyIdxCmd    *redis.StringSliceCmd
		keyHashCmd   *redis.MapStringStringCmd
		enrIdxCmd    *redis.StringSliceCmd
		ucodeCmd     *redis.MapStringStringCmd
		dcodeCmd     *redis.MapStringStringCmd
		nodeIdxCmd   *redis.StringSliceCmd
		holdIdxCmd   *redis.StringSliceCmd
		nonceIdxCmd  *redis.StringSliceCmd
		reqIdxCmd    *redis.StringSliceCmd
		reqActiveCmd *redis.MapStringStringCmd
		idemIdxCmd   *redis.StringSliceCmd
		depIdxCmd    *redis.StringSliceCmd
		payIdxCmd    *redis.StringSliceCmd
		lotIdxCmd    *redis.StringSliceCmd
		liveIdxCmd   *redis.StringSliceCmd
		resRevCmd    *redis.MapStringStringCmd
		platCmd      *redis.MapStringStringCmd
	)

	_, err := cmdable.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		metaCmd = pipe.HGetAll(ctx, r.k("meta"))
		ctlBillCmd = pipe.Get(ctx, r.k("control:billing"))
		ctlPayoutCmd = pipe.Get(ctx, r.k("control:payouts"))
		ctlInfCmd = pipe.Get(ctx, r.k("control:inference"))

		accIdxCmd = pipe.SMembers(ctx, r.k("accounts:idx"))
		userIdxCmd = pipe.HGetAll(ctx, r.k("account-by-user"))
		sessIdxCmd = pipe.SMembers(ctx, r.k("sessions:idx"))
		stepupIdxCmd = pipe.SMembers(ctx, r.k("stepups:idx"))
		ticketIdxCmd = pipe.SMembers(ctx, r.k("live-tickets:idx"))
		totpCmd = pipe.HGetAll(ctx, r.k("totp-steps"))
		keyIdxCmd = pipe.SMembers(ctx, r.k("keys:idx"))
		keyHashCmd = pipe.HGetAll(ctx, r.k("key-by-hash"))
		enrIdxCmd = pipe.SMembers(ctx, r.k("enrollments:idx"))
		ucodeCmd = pipe.HGetAll(ctx, r.k("user-codes"))
		dcodeCmd = pipe.HGetAll(ctx, r.k("device-codes"))
		nodeIdxCmd = pipe.SMembers(ctx, r.k("nodes:idx"))
		holdIdxCmd = pipe.SMembers(ctx, r.k("holds:idx"))
		nonceIdxCmd = pipe.SMembers(ctx, r.k("nonces:idx"))
		reqIdxCmd = pipe.LRange(ctx, r.k("requests:idx"), 0, -1)
		reqActiveCmd = pipe.HGetAll(ctx, r.k("requests:active"))
		idemIdxCmd = pipe.SMembers(ctx, r.k("idems:idx"))
		depIdxCmd = pipe.LRange(ctx, r.k("deposits:idx"), 0, -1)
		payIdxCmd = pipe.LRange(ctx, r.k("payouts:idx"), 0, -1)
		lotIdxCmd = pipe.SMembers(ctx, r.k("earning-lots:idx"))
		liveIdxCmd = pipe.SMembers(ctx, r.k("live-cache:accounts"))
		resRevCmd = pipe.HGetAll(ctx, r.k("resource-rev"))
		platCmd = pipe.HGetAll(ctx, r.k("platform-balance"))
		return nil
	})
	if err != nil && !errors.Is(err, redis.Nil) {
		return nil, err
	}

	if v := metaCmd.Val()["live_seq"]; v != "" {
		if seq, perr := strconv.ParseInt(v, 10, 64); perr == nil {
			t.LiveSeq = seq
		}
	}
	if v, cerr := ctlBillCmd.Result(); cerr == nil && v != "" {
		t.Controls["billing"] = v
	}
	if v, cerr := ctlPayoutCmd.Result(); cerr == nil && v != "" {
		t.Controls["payouts"] = v
	}
	if v, cerr := ctlInfCmd.Result(); cerr == nil && v != "" {
		t.Controls["inference"] = v
	}

	t.UsernameIndex = userIdxCmd.Val()
	t.KeyHashIndex = keyHashCmd.Val()
	t.UserCodeIndex = ucodeCmd.Val()
	t.DeviceCodeIdx = dcodeCmd.Val()
	for k, v := range totpCmd.Val() {
		if sv, perr := strconv.ParseInt(v, 10, 64); perr == nil {
			t.UsedTOTPSteps[k] = sv
		}
	}
	for k, v := range reqActiveCmd.Val() {
		var ar ActiveRequest
		if uErr := json.Unmarshal([]byte(v), &ar); uErr != nil {
			return nil, fmt.Errorf("loadTx decode active request %s: %w", k, uErr)
		}
		t.ActiveRequests[k] = &ar
	}
	for k, v := range resRevCmd.Val() {
		if rv, perr := strconv.ParseInt(v, 10, 64); perr == nil {
			t.ResourceRev[k] = rv
		}
	}

	platFields := platCmd.Val()
	if len(platFields) > 0 {
		var pErr error
		if t.PlatformEquity, pErr = parseRedisMoneyStrict(platFields["equity"]); pErr != nil {
			return nil, fmt.Errorf("corrupt platform equity %q: %w", platFields["equity"], pErr)
		}
		if t.CashHot, pErr = parseRedisMoneyStrict(platFields["cash_hot"]); pErr != nil {
			return nil, fmt.Errorf("corrupt platform cash_hot %q: %w", platFields["cash_hot"], pErr)
		}
		if t.CashCold, pErr = parseRedisMoneyStrict(platFields["cash_cold"]); pErr != nil {
			return nil, fmt.Errorf("corrupt platform cash_cold %q: %w", platFields["cash_cold"], pErr)
		}
		if t.CashInTransit, pErr = parseRedisMoneyStrict(platFields["cash_in_transit"]); pErr != nil {
			return nil, fmt.Errorf("corrupt platform cash_in_transit %q: %w", platFields["cash_in_transit"], pErr)
		}
		if t.NetworkFeeExpense, pErr = parseRedisMoneyStrict(platFields["network_fee_expense"]); pErr != nil {
			return nil, fmt.Errorf("corrupt platform network_fee_expense %q: %w", platFields["network_fee_expense"], pErr)
		}
		if t.VerificationExpense, pErr = parseRedisMoneyStrict(platFields["verification_expense"]); pErr != nil {
			return nil, fmt.Errorf("corrupt platform verification_expense %q: %w", platFields["verification_expense"], pErr)
		}
		if t.ChainLossExpense, pErr = parseRedisMoneyStrict(platFields["chain_loss_expense"]); pErr != nil {
			return nil, fmt.Errorf("corrupt platform chain_loss_expense %q: %w", platFields["chain_loss_expense"], pErr)
		}
	}

	// Build second pipelined batch for entity JSON values + live account balance hashes
	accIDs := accIdxCmd.Val()
	sessIDs := sessIdxCmd.Val()
	stepupIDs := stepupIdxCmd.Val()
	ticketIDs := ticketIdxCmd.Val()
	keyIDs := keyIdxCmd.Val()
	enrIDs := enrIdxCmd.Val()
	nodeIDs := nodeIdxCmd.Val()
	holdIDs := holdIdxCmd.Val()
	nonceIDs := nonceIdxCmd.Val()
	reqIDs := reqIdxCmd.Val()
	idemIDs := idemIdxCmd.Val()
	depIDs := depIdxCmd.Val()
	payIDs := payIdxCmd.Val()
	lotIDs := lotIdxCmd.Val()
	liveIDs := liveIdxCmd.Val()

	type entityLoad struct {
		keys   []string
		target func(idx int, raw string)
	}
	var allKeys []string
	var mgetHandlers []func(raw string) error

	appendKeys := func(ids []string, prefix string, fn func(id, raw string) error) {
		for _, id := range ids {
			idCopy := id
			allKeys = append(allKeys, r.k(prefix+idCopy))
			mgetHandlers = append(mgetHandlers, func(raw string) error {
				return fn(idCopy, raw)
			})
		}
	}

	appendKeys(accIDs, "account:", func(id, raw string) error {
		var a Account
		if err := json.Unmarshal([]byte(raw), &a); err != nil {
			return fmt.Errorf("loadTx decode account %s: %w", id, err)
		}
		t.Accounts[id] = &a
		return nil
	})
	appendKeys(sessIDs, "session:", func(id, raw string) error {
		var s Session
		if err := json.Unmarshal([]byte(raw), &s); err != nil {
			return fmt.Errorf("loadTx decode session %s: %w", id, err)
		}
		t.Sessions[id] = &s
		return nil
	})
	appendKeys(stepupIDs, "stepup:", func(id, raw string) error {
		var st StepUpToken
		if err := json.Unmarshal([]byte(raw), &st); err != nil {
			return fmt.Errorf("loadTx decode stepup %s: %w", id, err)
		}
		t.StepUpTokens[id] = &st
		return nil
	})
	appendKeys(ticketIDs, "live-ticket:", func(id, raw string) error {
		var lt LiveTicket
		if err := json.Unmarshal([]byte(raw), &lt); err != nil {
			return fmt.Errorf("loadTx decode live-ticket %s: %w", id, err)
		}
		t.LiveTickets[id] = &lt
		return nil
	})
	appendKeys(keyIDs, "key:", func(id, raw string) error {
		var ak APIKeyRecord
		if err := json.Unmarshal([]byte(raw), &ak); err != nil {
			return fmt.Errorf("loadTx decode key %s: %w", id, err)
		}
		t.APIKeys[id] = &ak
		return nil
	})
	appendKeys(enrIDs, "enrollment:", func(id, raw string) error {
		var en Enrollment
		if err := json.Unmarshal([]byte(raw), &en); err != nil {
			return fmt.Errorf("loadTx decode enrollment %s: %w", id, err)
		}
		t.Enrollments[id] = &en
		return nil
	})
	appendKeys(nodeIDs, "node:", func(id, raw string) error {
		var nr NodeRecord
		if err := json.Unmarshal([]byte(raw), &nr); err != nil {
			return fmt.Errorf("loadTx decode node %s: %w", id, err)
		}
		t.Nodes[id] = &nr
		return nil
	})
	appendKeys(holdIDs, "hold:", func(id, raw string) error {
		var hr HoldRecord
		if err := json.Unmarshal([]byte(raw), &hr); err != nil {
			return fmt.Errorf("loadTx decode hold %s: %w", id, err)
		}
		t.Holds[id] = &hr
		return nil
	})
	appendKeys(nonceIDs, "nonce:", func(id, raw string) error {
		var nc NodeChallenge
		if err := json.Unmarshal([]byte(raw), &nc); err != nil {
			return fmt.Errorf("loadTx decode nonce %s: %w", id, err)
		}
		t.NodeChallenges[id] = &nc
		return nil
	})
	appendKeys(reqIDs, "request:", func(id, raw string) error {
		var ur UsageRecord
		if err := json.Unmarshal([]byte(raw), &ur); err != nil {
			return fmt.Errorf("loadTx decode request %s: %w", id, err)
		}
		t.Usage = append(t.Usage, ur)
		return nil
	})
	appendKeys(idemIDs, "idem:", func(id, raw string) error {
		var ir IdempotencyRecord
		if err := json.Unmarshal([]byte(raw), &ir); err != nil {
			return fmt.Errorf("loadTx decode idem %s: %w", id, err)
		}
		t.Idempotency[id] = &ir
		return nil
	})
	appendKeys(depIDs, "deposit:", func(id, raw string) error {
		var dr DepositRecord
		if err := json.Unmarshal([]byte(raw), &dr); err != nil {
			return fmt.Errorf("loadTx decode deposit %s: %w", id, err)
		}
		t.Deposits = append(t.Deposits, dr)
		return nil
	})
	appendKeys(payIDs, "payout:", func(id, raw string) error {
		var pr PayoutRecord
		if err := json.Unmarshal([]byte(raw), &pr); err != nil {
			return fmt.Errorf("loadTx decode payout %s: %w", id, err)
		}
		t.Payouts = append(t.Payouts, pr)
		return nil
	})
	appendKeys(lotIDs, "earning-lot:", func(id, raw string) error {
		var el EarningLot
		if err := json.Unmarshal([]byte(raw), &el); err != nil {
			return fmt.Errorf("loadTx decode earning-lot %s: %w", id, err)
		}
		t.EarningLots[id] = &el
		return nil
	})
	appendKeys(liveIDs, "live-cache:", func(id, raw string) error {
		var evs []LiveEvent
		if err := json.Unmarshal([]byte(raw), &evs); err != nil {
			return fmt.Errorf("loadTx decode live-cache %s: %w", id, err)
		}
		t.LiveEvents[id] = evs
		return nil
	})
	_ = entityLoad{}

	if len(allKeys) > 0 || len(accIDs) > 0 {
		var mgetCmd *redis.SliceCmd
		balCmds := make(map[string]*redis.MapStringStringCmd, len(accIDs))
		_, perr := cmdable.Pipelined(ctx, func(pipe redis.Pipeliner) error {
			if len(allKeys) > 0 {
				mgetCmd = pipe.MGet(ctx, allKeys...)
			}
			for _, id := range accIDs {
				balCmds[id] = pipe.HGetAll(ctx, r.k("balance:"+id))
			}
			return nil
		})
		if perr != nil && !errors.Is(perr, redis.Nil) {
			return nil, perr
		}
		if mgetCmd != nil {
			vals := mgetCmd.Val()
			for i, v := range vals {
				if v == nil {
					continue
				}
				if s, ok := v.(string); ok && s != "" {
					if hErr := mgetHandlers[i](s); hErr != nil {
						return nil, hErr
					}
				}
			}
		}
		for _, id := range accIDs {
			if acc := t.Accounts[id]; acc != nil {
				if err := overlayBalanceFields(acc, balCmds[id].Val()); err != nil {
					return nil, fmt.Errorf("account %s: %w", id, err)
				}
			}
		}
	}

	(&MemoryStore{}).ensureMaps(t)
	return t, nil
}

type txSerializedSnapshot struct {
	accounts       map[string][]byte
	accountFrozen  map[string]bool
	sessions       map[string][]byte
	stepUps        map[string][]byte
	liveTickets    map[string][]byte
	apiKeys        map[string][]byte
	enrollments    map[string][]byte
	nodes          map[string][]byte
	holds          map[string][]byte
	nodeChallenges map[string][]byte
	idems          map[string][]byte
	earningLots    map[string][]byte
	liveEvents     map[string][]byte
	activeRequests map[string][]byte

	usageOrder   []string
	usageItems   map[string][]byte
	depositOrder []string
	depositItems map[string][]byte
	payoutOrder  []string
	payoutItems  map[string][]byte

	userIndex  map[string]string
	keyHashIdx map[string]string
	ucodeIdx   map[string]string
	dcodeIdx   map[string]string
	totpSteps  map[string]int64
	usedJTIs   map[string]string
	resourceRv map[string]int64
	controls   map[string]string
	liveSeq    int64
}

func serializeMap[V any](m map[string]V) map[string][]byte {
	out := make(map[string][]byte, len(m))
	for k, v := range m {
		b, _ := json.Marshal(v)
		out[k] = b
	}
	return out
}

func cloneStrMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func captureSnapshot(t *Tx) *txSerializedSnapshot {
	frozenSnap := make(map[string]bool, len(t.Accounts))
	for id, a := range t.Accounts {
		if a != nil {
			frozenSnap[id] = a.Frozen
		}
	}
	snap := &txSerializedSnapshot{
		accounts:       serializeMap(t.Accounts),
		accountFrozen:  frozenSnap,
		sessions:       serializeMap(t.Sessions),
		stepUps:        serializeMap(t.StepUpTokens),
		liveTickets:    serializeMap(t.LiveTickets),
		apiKeys:        serializeMap(t.APIKeys),
		enrollments:    serializeMap(t.Enrollments),
		nodes:          serializeMap(t.Nodes),
		holds:          serializeMap(t.Holds),
		nodeChallenges: serializeMap(t.NodeChallenges),
		idems:          serializeMap(t.Idempotency),
		earningLots:    serializeMap(t.EarningLots),
		liveEvents:     serializeMap(t.LiveEvents),
		activeRequests: serializeMap(t.ActiveRequests),

		usageItems:   make(map[string][]byte, len(t.Usage)),
		depositItems: make(map[string][]byte, len(t.Deposits)),
		payoutItems:  make(map[string][]byte, len(t.Payouts)),

		userIndex:  cloneStrMap(t.UsernameIndex),
		keyHashIdx: cloneStrMap(t.KeyHashIndex),
		ucodeIdx:   cloneStrMap(t.UserCodeIndex),
		dcodeIdx:   cloneStrMap(t.DeviceCodeIdx),
		totpSteps:  make(map[string]int64, len(t.UsedTOTPSteps)),
		usedJTIs:   make(map[string]string, len(t.UsedJTIs)),
		resourceRv: make(map[string]int64, len(t.ResourceRev)),
		controls:   cloneStrMap(t.Controls),
		liveSeq:    t.LiveSeq,
	}
	for _, u := range t.Usage {
		snap.usageOrder = append(snap.usageOrder, u.RequestID)
		b, _ := json.Marshal(u)
		snap.usageItems[u.RequestID] = b
	}
	for _, d := range t.Deposits {
		snap.depositOrder = append(snap.depositOrder, d.ID)
		b, _ := json.Marshal(d)
		snap.depositItems[d.ID] = b
	}
	for _, p := range t.Payouts {
		snap.payoutOrder = append(snap.payoutOrder, p.ID)
		b, _ := json.Marshal(p)
		snap.payoutItems[p.ID] = b
	}
	for k, v := range t.UsedTOTPSteps {
		snap.totpSteps[k] = v
	}
	for k, v := range t.UsedJTIs {
		snap.usedJTIs[k] = v.UTC().Format(time.RFC3339Nano)
	}
	for k, v := range t.ResourceRev {
		snap.resourceRv[k] = v
	}
	return snap
}

func diffEntityCollection(ctx context.Context, pipe redis.Pipeliner, idxKey, itemPrefix string, before, after map[string][]byte) {
	for id, rawAfter := range after {
		rawBefore, existed := before[id]
		if !existed {
			pipe.SAdd(ctx, idxKey, id)
			pipe.Set(ctx, itemPrefix+id, rawAfter, 0)
		} else if !bytes.Equal(rawBefore, rawAfter) {
			pipe.Set(ctx, itemPrefix+id, rawAfter, 0)
		}
	}
	for id := range before {
		if _, exists := after[id]; !exists {
			pipe.SRem(ctx, idxKey, id)
			pipe.Del(ctx, itemPrefix+id)
		}
	}
}

func diffStringHash(ctx context.Context, pipe redis.Pipeliner, hashKey string, before, after map[string]string) {
	var setArgs []any
	var delKeys []string
	for k, vAfter := range after {
		if vBefore, ok := before[k]; !ok || vBefore != vAfter {
			setArgs = append(setArgs, k, vAfter)
		}
	}
	for k := range before {
		if _, ok := after[k]; !ok {
			delKeys = append(delKeys, k)
		}
	}
	if len(setArgs) > 0 {
		pipe.HSet(ctx, hashKey, setArgs...)
	}
	if len(delKeys) > 0 {
		pipe.HDel(ctx, hashKey, delKeys...)
	}
}

func diffOrderedList(ctx context.Context, pipe redis.Pipeliner, listKey, itemPrefix string, beforeOrder, afterOrder []string, beforeItems, afterItems map[string][]byte) {
	prefixMatches := len(afterOrder) >= len(beforeOrder)
	if prefixMatches {
		for i := range beforeOrder {
			if beforeOrder[i] != afterOrder[i] {
				prefixMatches = false
				break
			}
		}
	}
	if prefixMatches {
		if len(afterOrder) > len(beforeOrder) {
			tail := make([]any, 0, len(afterOrder)-len(beforeOrder))
			for _, id := range afterOrder[len(beforeOrder):] {
				tail = append(tail, id)
			}
			pipe.RPush(ctx, listKey, tail...)
		}
	} else {
		pipe.Del(ctx, listKey)
		if len(afterOrder) > 0 {
			vals := make([]any, 0, len(afterOrder))
			for _, id := range afterOrder {
				vals = append(vals, id)
			}
			pipe.RPush(ctx, listKey, vals...)
		}
	}
	for id, rawAfter := range afterItems {
		if rawBefore, ok := beforeItems[id]; !ok || !bytes.Equal(rawBefore, rawAfter) {
			pipe.Set(ctx, itemPrefix+id, rawAfter, 0)
		}
	}
	for id := range beforeItems {
		if _, ok := afterItems[id]; !ok {
			pipe.Del(ctx, itemPrefix+id)
		}
	}
}

func (r *RedisStore) diffPersistTx(ctx context.Context, pipe redis.Pipeliner, before *txSerializedSnapshot, afterState *Tx, after *txSerializedSnapshot) {
	// Seed balance hash lazily for brand-new accounts with non-zero balances, and keep frozen flag synchronized.
	for id := range after.accounts {
		acc := afterState.Accounts[id]
		if acc == nil {
			continue
		}
		_, existed := before.accounts[id]
		if !existed && (acc.AvailablePiconero > 0 || acc.ReservedPiconero > 0 || acc.EarningsPendingPiconero > 0 || acc.EarningsAvailablePiconero > 0 || acc.PayoutReservedPiconero > 0) {
			bKey := r.k("balance:" + id)
			pipe.HSetNX(ctx, bKey, "available", acc.AvailablePiconero.String())
			pipe.HSetNX(ctx, bKey, "reserved", acc.ReservedPiconero.String())
			pipe.HSetNX(ctx, bKey, "earnings_pending", acc.EarningsPendingPiconero.String())
			pipe.HSetNX(ctx, bKey, "earnings_available", acc.EarningsAvailablePiconero.String())
			pipe.HSetNX(ctx, bKey, "payout_reserved", acc.PayoutReservedPiconero.String())
		}
		if (!existed && acc.Frozen) || (existed && before.accountFrozen[id] != acc.Frozen) {
			frozenVal := "0"
			if acc.Frozen {
				frozenVal = "1"
			}
			pipe.HSet(ctx, r.k("balance:"+id), "frozen", frozenVal)
		}
	}

	diffEntityCollection(ctx, pipe, r.k("accounts:idx"), r.k("account:"), before.accounts, after.accounts)
	diffEntityCollection(ctx, pipe, r.k("sessions:idx"), r.k("session:"), before.sessions, after.sessions)
	diffEntityCollection(ctx, pipe, r.k("stepups:idx"), r.k("stepup:"), before.stepUps, after.stepUps)
	diffEntityCollection(ctx, pipe, r.k("live-tickets:idx"), r.k("live-ticket:"), before.liveTickets, after.liveTickets)
	diffEntityCollection(ctx, pipe, r.k("keys:idx"), r.k("key:"), before.apiKeys, after.apiKeys)
	diffEntityCollection(ctx, pipe, r.k("enrollments:idx"), r.k("enrollment:"), before.enrollments, after.enrollments)
	diffEntityCollection(ctx, pipe, r.k("nodes:idx"), r.k("node:"), before.nodes, after.nodes)
	diffEntityCollection(ctx, pipe, r.k("holds:idx"), r.k("hold:"), before.holds, after.holds)
	diffEntityCollection(ctx, pipe, r.k("nonces:idx"), r.k("nonce:"), before.nodeChallenges, after.nodeChallenges)
	diffEntityCollection(ctx, pipe, r.k("idems:idx"), r.k("idem:"), before.idems, after.idems)
	diffEntityCollection(ctx, pipe, r.k("earning-lots:idx"), r.k("earning-lot:"), before.earningLots, after.earningLots)
	diffEntityCollection(ctx, pipe, r.k("live-cache:accounts"), r.k("live-cache:"), before.liveEvents, after.liveEvents)

	// ActiveRequests stored in a single hash for direct non-WATCH updates in TrackActiveRequest
	var arSet []any
	var arDel []string
	for k, rawAfter := range after.activeRequests {
		if rawBefore, ok := before.activeRequests[k]; !ok || !bytes.Equal(rawBefore, rawAfter) {
			arSet = append(arSet, k, string(rawAfter))
		}
	}
	for k := range before.activeRequests {
		if _, ok := after.activeRequests[k]; !ok {
			arDel = append(arDel, k)
		}
	}
	if len(arSet) > 0 {
		pipe.HSet(ctx, r.k("requests:active"), arSet...)
	}
	if len(arDel) > 0 {
		pipe.HDel(ctx, r.k("requests:active"), arDel...)
	}

	diffOrderedList(ctx, pipe, r.k("requests:idx"), r.k("request:"), before.usageOrder, after.usageOrder, before.usageItems, after.usageItems)
	diffOrderedList(ctx, pipe, r.k("deposits:idx"), r.k("deposit:"), before.depositOrder, after.depositOrder, before.depositItems, after.depositItems)
	diffOrderedList(ctx, pipe, r.k("payouts:idx"), r.k("payout:"), before.payoutOrder, after.payoutOrder, before.payoutItems, after.payoutItems)

	diffStringHash(ctx, pipe, r.k("account-by-user"), before.userIndex, after.userIndex)
	diffStringHash(ctx, pipe, r.k("key-by-hash"), before.keyHashIdx, after.keyHashIdx)
	diffStringHash(ctx, pipe, r.k("user-codes"), before.ucodeIdx, after.ucodeIdx)
	diffStringHash(ctx, pipe, r.k("device-codes"), before.dcodeIdx, after.dcodeIdx)

	beforeTotp := make(map[string]string, len(before.totpSteps))
	for k, v := range before.totpSteps {
		beforeTotp[k] = strconv.FormatInt(v, 10)
	}
	afterTotp := make(map[string]string, len(after.totpSteps))
	for k, v := range after.totpSteps {
		afterTotp[k] = strconv.FormatInt(v, 10)
	}
	diffStringHash(ctx, pipe, r.k("totp-steps"), beforeTotp, afterTotp)

	beforeRev := make(map[string]string, len(before.resourceRv))
	for k, v := range before.resourceRv {
		beforeRev[k] = strconv.FormatInt(v, 10)
	}
	afterRev := make(map[string]string, len(after.resourceRv))
	for k, v := range after.resourceRv {
		afterRev[k] = strconv.FormatInt(v, 10)
	}
	diffStringHash(ctx, pipe, r.k("resource-rev"), beforeRev, afterRev)

	for dom, val := range after.controls {
		if before.controls[dom] != val && val != "" {
			pipe.Set(ctx, r.k("control:"+dom), val, 0)
		}
	}

	if after.liveSeq != before.liveSeq {
		pipe.HSet(ctx, r.k("meta"), "live_seq", strconv.FormatInt(after.liveSeq, 10))
	}
	pipe.HIncrBy(ctx, r.k("meta"), "seq", 1)
}

func (r *RedisStore) WithReadLock(fn func(tx *Tx) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	tx, err := r.loadTx(ctx, r.client)
	if err != nil {
		return err
	}
	return fn(tx)
}

// WithLock performs an optimistic WATCH(<prefix>meta)/MULTI/EXEC diffed granular update
// followed by WAITAOF on that exact same Redis connection.
// Financial mutations MUST NOT rely on WithLock; they use EvalFinancialScript.
func (r *RedisStore) WithLock(fn func(tx *Tx) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	metaKey := r.k("meta")

	for attempt := 0; attempt < maxWatchRetries; attempt++ {
		var aofRes []int64
		var aofErr error
		err := r.client.Watch(ctx, func(wtx *redis.Tx) error {
			state, err := r.loadTx(ctx, wtx)
			if err != nil {
				return err
			}
			beforeSnap := captureSnapshot(state)
			if err := fn(state); err != nil {
				return err
			}
			(&MemoryStore{}).ensureMaps(state)
			afterSnap := captureSnapshot(state)

			_, err = wtx.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
				r.diffPersistTx(ctx, pipe, beforeSnap, state, afterSnap)
				return nil
			})
			if err != nil {
				return err
			}
			aofRes, aofErr = wtx.WaitAOF(ctx, r.localAOF, r.replAOF, 3000*time.Millisecond).Result()
			return nil
		}, metaKey)

		if err == nil {
			if aofErr != nil {
				return fmt.Errorf("%w: %v", ErrStorageDurability, aofErr)
			}
			if len(aofRes) < 2 || aofRes[0] < int64(r.localAOF) || aofRes[1] < int64(r.replAOF) {
				return fmt.Errorf("%w: insufficient fsync counts %v (want >= [%d %d])", ErrStorageDurability, aofRes, r.localAOF, r.replAOF)
			}
			return nil
		}
		if errors.Is(err, redis.TxFailedErr) {
			time.Sleep(time.Duration(attempt%8+1) * time.Millisecond)
			continue
		}
		return err
	}
	return fmt.Errorf("%w: watch retry budget exhausted", ErrConflict)
}

// EvalFinancialScript executes a Lua script on a dedicated Redis connection and,
// when waitAOF is true, enforces WAITAOF on that exact same connection (C5).
func (r *RedisStore) EvalFinancialScript(ctx context.Context, script *redis.Script, waitAOF bool, keys []string, args ...any) (any, error) {
	conn := r.client.Conn()
	defer conn.Close()

	res, err := script.Run(ctx, conn, keys, args...).Result()
	if err != nil {
		return nil, err
	}
	if waitAOF {
		if err := r.waitAOFOnConn(ctx, conn); err != nil {
			return res, err
		}
	}
	return res, nil
}

func (r *RedisStore) waitAOFOnConn(ctx context.Context, conn *redis.Conn) error {
	aofRes, err := conn.WaitAOF(ctx, r.localAOF, r.replAOF, 3000*time.Millisecond).Result()
	if err != nil {
		return fmt.Errorf("%w: %v", ErrStorageDurability, err)
	}
	if len(aofRes) < 2 || aofRes[0] < int64(r.localAOF) || aofRes[1] < int64(r.replAOF) {
		return fmt.Errorf("%w: insufficient fsync counts %v (want >= [%d %d])", ErrStorageDurability, aofRes, r.localAOF, r.replAOF)
	}
	return nil
}

// GetAccountRaw loads a single account JSON record and overlays its live Redis balance hash
// without performing a full-DB Tx load or touching WATCH(meta).
func (r *RedisStore) GetAccountRaw(ctx context.Context, accountID string) (*Account, error) {
	if accountID == "" {
		return nil, ErrNotFound
	}
	var accCmd *redis.StringCmd
	var balCmd *redis.MapStringStringCmd
	_, err := r.client.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		accCmd = pipe.Get(ctx, r.k("account:"+accountID))
		balCmd = pipe.HGetAll(ctx, r.k("balance:"+accountID))
		return nil
	})
	if err != nil && !errors.Is(err, redis.Nil) {
		return nil, err
	}
	raw, err := accCmd.Result()
	if errors.Is(err, redis.Nil) || raw == "" {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	var acc Account
	if err := json.Unmarshal([]byte(raw), &acc); err != nil {
		return nil, fmt.Errorf("decode account %s: %w", accountID, err)
	}
	if balFields, bErr := balCmd.Result(); bErr == nil {
		if oErr := overlayBalanceFields(&acc, balFields); oErr != nil {
			return nil, fmt.Errorf("account %s: %w", accountID, oErr)
		}
	} else if !errors.Is(bErr, redis.Nil) {
		return nil, bErr
	}
	return &acc, nil
}

// GetAPIKeyRaw loads a single APIKeyRecord by ID without a full-DB Tx load.
func (r *RedisStore) GetAPIKeyRaw(ctx context.Context, keyID string) (*APIKeyRecord, error) {
	if keyID == "" {
		return nil, ErrNotFound
	}
	raw, err := r.client.Get(ctx, r.k("key:"+keyID)).Result()
	if errors.Is(err, redis.Nil) || raw == "" {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	var k APIKeyRecord
	if err := json.Unmarshal([]byte(raw), &k); err != nil {
		return nil, fmt.Errorf("decode api key %s: %w", keyID, err)
	}
	return &k, nil
}

// AccountExists checks existence of account:<id> in O(1) Redis lookup.
func (r *RedisStore) AccountExists(ctx context.Context, accountID string) (bool, error) {
	if accountID == "" {
		return false, nil
	}
	n, err := r.client.Exists(ctx, r.k("account:"+accountID)).Result()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}
