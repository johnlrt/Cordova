package limits

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/redis/go-redis/v9"
)

var (
	ErrRateLimited      = errors.New("rate_limited")
	ErrConcurrencyLimit = errors.New("concurrency_limit_exceeded")
	ErrCircuitPaused    = errors.New("failure_circuit_open")
)

type Config struct {
	KeyPerMin               int
	KeyMaxConcurrent        int
	AccountMaxConcurrent    int
	AuthPerMin              int
	RegisterPerMin          int
	EnrollCreatePerMin      int
	EnrollApprovePerAcctDay int
	EnrollApproveGlobalDay  int
	FailureCircuitThreshold int
	FailureCircuitWindow    time.Duration
	ConcurrencyLeaseTTL     time.Duration
}

func DefaultConfig() Config {
	return Config{
		KeyPerMin:               60,
		KeyMaxConcurrent:        2,
		AccountMaxConcurrent:    10,
		AuthPerMin:              5,
		RegisterPerMin:          20,
		EnrollCreatePerMin:      10,
		EnrollApprovePerAcctDay: 5,
		EnrollApproveGlobalDay:  100,
		FailureCircuitThreshold: 5,
		FailureCircuitWindow:    5 * time.Minute,
		ConcurrencyLeaseTTL:     150 * time.Second,
	}
}

type Limiter struct {
	store store.Store
	redis *store.RedisStore
	cfg   Config

	mu          sync.Mutex
	fixedWins   map[string]memWin
	concSets    map[string]map[string]time.Time
	failWindows map[string][]time.Time
}

type memWin struct {
	count     int
	expiresAt time.Time
}

func New(st store.Store, cfgs ...Config) *Limiter {
	cfg := DefaultConfig()
	if len(cfgs) > 0 {
		cfg = cfgs[0]
	}
	rs, _ := st.(*store.RedisStore)
	return &Limiter{
		store:       st,
		redis:       rs,
		cfg:         cfg,
		fixedWins:   make(map[string]memWin),
		concSets:    make(map[string]map[string]time.Time),
		failWindows: make(map[string][]time.Time),
	}
}

func (l *Limiter) now() time.Time {
	if l != nil && l.store != nil {
		return l.store.Now().UTC()
	}
	return time.Now().UTC()
}

var (
	trustedProxyMu    sync.RWMutex
	trustedProxyCIDRs []*net.IPNet
)

// ParseTrustedProxies parses a comma-separated list of IP CIDRs (or single IPs).
func ParseTrustedProxies(csv string) []*net.IPNet {
	var out []*net.IPNet
	for _, part := range strings.Split(csv, ",") {
		p := strings.TrimSpace(part)
		if p == "" {
			continue
		}
		if _, cidr, err := net.ParseCIDR(p); err == nil {
			out = append(out, cidr)
			continue
		}
		if ip := net.ParseIP(p); ip != nil {
			bits := 32
			if ip.To4() == nil {
				bits = 128
			}
			out = append(out, &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)})
		}
	}
	return out
}

// SetTrustedProxies configures CIDRs permitted to supply X-Real-IP / X-Forwarded-For headers.
func SetTrustedProxies(cidrs []*net.IPNet) {
	trustedProxyMu.Lock()
	defer trustedProxyMu.Unlock()
	trustedProxyCIDRs = append([]*net.IPNet(nil), cidrs...)
}

func isTrustedProxyIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	trustedProxyMu.RLock()
	defer trustedProxyMu.RUnlock()
	for _, cidr := range trustedProxyCIDRs {
		if cidr.Contains(ip) {
			return true
		}
	}
	return false
}

// IsTrustedProxyRequest reports whether the direct TCP peer of r belongs to TRUSTED_PROXY_CIDRS.
func IsTrustedProxyRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	remote := strings.TrimSpace(r.RemoteAddr)
	if host, _, err := net.SplitHostPort(remote); err == nil {
		remote = host
	}
	return isTrustedProxyIP(net.ParseIP(remote))
}

func (l *Limiter) IsTrustedProxyRequest(r *http.Request) bool {
	return IsTrustedProxyRequest(r)
}

// EphemeralSourceHash hashes remote client IP with a 24h-rotating keyed HMAC without storing raw IPs (Security 2 / C2).
func EphemeralSourceHash(r *http.Request, pepper []byte) string {
	return EphemeralSourceHashAt(r, pepper, time.Now().UTC())
}

// EphemeralSourceHashAt hashes the validated client IP using a UTC-day-rotated HMAC key.
// Forwarded headers are honored only when r.RemoteAddr belongs to a configured trusted proxy CIDR.
func EphemeralSourceHashAt(r *http.Request, pepper []byte, now time.Time) string {
	remote := strings.TrimSpace(r.RemoteAddr)
	if host, _, err := net.SplitHostPort(remote); err == nil {
		remote = host
	}
	peerIP := net.ParseIP(remote)
	ip := remote

	if peerIP != nil && isTrustedProxyIP(peerIP) {
		if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); xri != "" {
			if parsed := net.ParseIP(xri); parsed != nil {
				ip = parsed.String()
			}
		} else if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
			parts := strings.Split(xff, ",")
			for i := len(parts) - 1; i >= 0; i-- {
				cand := strings.TrimSpace(parts[i])
				if parsed := net.ParseIP(cand); parsed != nil {
					ip = parsed.String()
					if !isTrustedProxyIP(parsed) {
						break
					}
				}
			}
		}
	}

	day := now.UTC().Format("2006-01-02")
	mac := hmac.New(sha256.New, pepper)
	mac.Write([]byte("src|"))
	mac.Write([]byte(day))
	mac.Write([]byte("|"))
	mac.Write([]byte(ip))
	return hex.EncodeToString(mac.Sum(nil))[:32]
}

var fixedWindowScript = redis.NewScript(`
local limit = tonumber(ARGV[1])
local ttl = tonumber(ARGV[2])
local cur = tonumber(redis.call('GET', KEYS[1]) or '0')
if cur >= limit then
	return 0
end
local next = redis.call('INCR', KEYS[1])
if next == 1 then
	redis.call('EXPIRE', KEYS[1], ttl)
end
return 1
`)

var dualWindowScript = redis.NewScript(`
local limit1 = tonumber(ARGV[1])
local limit2 = tonumber(ARGV[2])
local ttl = tonumber(ARGV[3])
local c1 = tonumber(redis.call('GET', KEYS[1]) or '0')
local c2 = tonumber(redis.call('GET', KEYS[2]) or '0')
if c1 >= limit1 or c2 >= limit2 then
	return 0
end
local n1 = redis.call('INCR', KEYS[1])
if n1 == 1 then redis.call('EXPIRE', KEYS[1], ttl) end
local n2 = redis.call('INCR', KEYS[2])
if n2 == 1 then redis.call('EXPIRE', KEYS[2], ttl) end
return 1
`)

var acquireConcScript = redis.NewScript(`
local now_ms = tonumber(ARGV[1])
local exp_ms = tonumber(ARGV[2])
local ttl_sec = tonumber(ARGV[3])
local key_limit = tonumber(ARGV[4])
local acct_limit = tonumber(ARGV[5])
local member = ARGV[6]

redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', now_ms)
redis.call('ZREMRANGEBYSCORE', KEYS[2], '-inf', now_ms)
local kc = redis.call('ZCARD', KEYS[1])
local ac = redis.call('ZCARD', KEYS[2])
if kc >= key_limit or ac >= acct_limit then
	return 0
end
redis.call('ZADD', KEYS[1], exp_ms, member)
redis.call('ZADD', KEYS[2], exp_ms, member)
redis.call('EXPIRE', KEYS[1], ttl_sec)
redis.call('EXPIRE', KEYS[2], ttl_sec)
return 1
`)

var releaseConcScript = redis.NewScript(`
redis.call('ZREM', KEYS[1], ARGV[1])
redis.call('ZREM', KEYS[2], ARGV[1])
return 1
`)

var recordFailureScript = redis.NewScript(`
local cutoff_ms = tonumber(ARGV[1])
local now_ms = tonumber(ARGV[2])
local ttl_sec = tonumber(ARGV[3])
local member = ARGV[4]

for _, k in ipairs(KEYS) do
	redis.call('ZREMRANGEBYSCORE', k, '-inf', cutoff_ms)
	redis.call('ZADD', k, now_ms, member)
	redis.call('EXPIRE', k, ttl_sec)
end
return {redis.call('ZCARD', KEYS[1]), redis.call('ZCARD', KEYS[2])}
`)

var checkFailureScript = redis.NewScript(`
local cutoff_ms = tonumber(ARGV[1])
local thresh = tonumber(ARGV[2])
for _, k in ipairs(KEYS) do
	redis.call('ZREMRANGEBYSCORE', k, '-inf', cutoff_ms)
	if redis.call('ZCARD', k) >= thresh then
		return 0
	end
end
return 1
`)

func (l *Limiter) peekFixedWindow(ctx context.Context, key string, limit int, window time.Duration) error {
	if limit <= 0 {
		return nil
	}
	if l.redis != nil {
		curStr, err := l.redis.Client().Get(ctx, l.redis.KeyPrefix()+"rl:"+key).Result()
		if err != nil && !errors.Is(err, redis.Nil) {
			return err
		}
		if cur, _ := strconv.Atoi(curStr); cur >= limit {
			return ErrRateLimited
		}
		return nil
	}
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	w := l.fixedWins[key]
	if w.expiresAt.After(now) && w.count >= limit {
		return ErrRateLimited
	}
	return nil
}

func (l *Limiter) pruneFixedWinsLocked(now time.Time) {
	if len(l.fixedWins) <= 64 {
		return
	}
	for k, w := range l.fixedWins {
		if !w.expiresAt.After(now) {
			delete(l.fixedWins, k)
		}
	}
}

func (l *Limiter) incDualWindow(ctx context.Context, k1 string, limit1 int, k2 string, limit2 int, window time.Duration) error {
	if k1 != "" && k2 == "" {
		return l.incFixedWindow(ctx, k1, limit1, window)
	}
	if k2 != "" && k1 == "" {
		return l.incFixedWindow(ctx, k2, limit2, window)
	}
	if k1 == "" && k2 == "" {
		return nil
	}
	if limit1 <= 0 && limit2 <= 0 {
		return nil
	}
	if l.redis != nil {
		ttlSec := int(window.Seconds()) + 5
		if ttlSec < 10 {
			ttlSec = 10
		}
		p := l.redis.KeyPrefix() + "rl:"
		res, err := dualWindowScript.Run(ctx, l.redis.Client(), []string{p + k1, p + k2}, limit1, limit2, ttlSec).Int64()
		if err != nil {
			return err
		}
		if res == 0 {
			return ErrRateLimited
		}
		return nil
	}

	now := l.now()
	exp := now.Add(window)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pruneFixedWinsLocked(now)
	w1 := l.fixedWins[k1]
	if !w1.expiresAt.After(now) {
		w1 = memWin{count: 0, expiresAt: exp}
	}
	w2 := l.fixedWins[k2]
	if !w2.expiresAt.After(now) {
		w2 = memWin{count: 0, expiresAt: exp}
	}
	if (limit1 > 0 && w1.count >= limit1) || (limit2 > 0 && w2.count >= limit2) {
		return ErrRateLimited
	}
	w1.count++
	w2.count++
	l.fixedWins[k1] = w1
	l.fixedWins[k2] = w2
	return nil
}

func (l *Limiter) incFixedWindow(ctx context.Context, key string, limit int, window time.Duration) error {
	if limit <= 0 {
		return nil
	}
	if l.redis != nil {
		ttlSec := int(window.Seconds()) + 5
		if ttlSec < 10 {
			ttlSec = 10
		}
		res, err := fixedWindowScript.Run(ctx, l.redis.Client(), []string{l.redis.KeyPrefix() + "rl:" + key}, limit, ttlSec).Int64()
		if err != nil {
			return err
		}
		if res == 0 {
			return ErrRateLimited
		}
		return nil
	}

	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pruneFixedWinsLocked(now)
	w := l.fixedWins[key]
	if !w.expiresAt.After(now) {
		w = memWin{count: 0, expiresAt: now.Add(window)}
	}
	if w.count >= limit {
		return ErrRateLimited
	}
	w.count++
	l.fixedWins[key] = w
	return nil
}

func (l *Limiter) CheckAPIKeyRate(ctx context.Context, apiKeyID string) error {
	if l == nil || apiKeyID == "" {
		return nil
	}
	bucket := l.now().Format("200601021504")
	return l.incFixedWindow(ctx, fmt.Sprintf("key:%s:%s", apiKeyID, bucket), l.cfg.KeyPerMin, time.Minute)
}

func (l *Limiter) CheckRegisterRate(ctx context.Context, sourceHash string) error {
	if l == nil || sourceHash == "" {
		return nil
	}
	bucket := l.now().Format("200601021504")
	lim := l.cfg.RegisterPerMin
	if lim <= 0 {
		lim = 20
	}
	return l.incFixedWindow(ctx, fmt.Sprintf("reg:%s:%s", sourceHash, bucket), lim, time.Minute)
}

func (l *Limiter) CheckAuthFailureRate(ctx context.Context, sourceHash, usernameHash string) error {
	if l == nil {
		return nil
	}
	bucket := l.now().Format("200601021504")
	if sourceHash != "" {
		if err := l.peekFixedWindow(ctx, fmt.Sprintf("authfail:src:%s:%s", sourceHash, bucket), l.cfg.AuthPerMin, time.Minute); err != nil {
			return err
		}
	}
	if usernameHash != "" {
		if err := l.peekFixedWindow(ctx, fmt.Sprintf("authfail:usr:%s:%s", usernameHash, bucket), l.cfg.AuthPerMin, time.Minute); err != nil {
			return err
		}
	}
	return nil
}

func (l *Limiter) RecordAuthFailure(ctx context.Context, sourceHash, usernameHash string) {
	if l == nil {
		return
	}
	bucket := l.now().Format("200601021504")
	if sourceHash != "" {
		_ = l.incFixedWindow(ctx, fmt.Sprintf("authfail:src:%s:%s", sourceHash, bucket), l.cfg.AuthPerMin+1000, time.Minute)
	}
	if usernameHash != "" {
		_ = l.incFixedWindow(ctx, fmt.Sprintf("authfail:usr:%s:%s", usernameHash, bucket), l.cfg.AuthPerMin+1000, time.Minute)
	}
}

func (l *Limiter) CheckAuthRate(ctx context.Context, sourceHash string) error {
	if l == nil || sourceHash == "" {
		return nil
	}
	bucket := l.now().Format("200601021504")
	return l.incFixedWindow(ctx, fmt.Sprintf("auth:%s:%s", sourceHash, bucket), l.cfg.AuthPerMin, time.Minute)
}

// CheckAuthAttemptRate atomically bounds auth attempts per source and username before expensive Argon2id work.
func (l *Limiter) CheckAuthAttemptRate(ctx context.Context, sourceHash, usernameHash string) error {
	if l == nil {
		return nil
	}
	lim := l.cfg.AuthPerMin * 2
	if lim < 10 {
		lim = 10
	}
	bucket := l.now().Format("200601021504")
	var k1, k2 string
	if sourceHash != "" {
		k1 = fmt.Sprintf("authatt:src:%s:%s", sourceHash, bucket)
	}
	if usernameHash != "" {
		k2 = fmt.Sprintf("authatt:usr:%s:%s", usernameHash, bucket)
	}
	return l.incDualWindow(ctx, k1, lim, k2, lim, time.Minute)
}

// CheckTOTPActionRate atomically limits TOTP setup, TOTP confirmation, and step-up verification attempts.
func (l *Limiter) CheckTOTPActionRate(ctx context.Context, action, sourceHash, accountID string) error {
	if l == nil {
		return nil
	}
	lim := l.cfg.AuthPerMin
	if lim <= 0 {
		lim = 5
	}
	srcLim := lim * 2
	if srcLim < 10 {
		srcLim = 10
	}
	bucket := l.now().Format("200601021504")
	var k1, k2 string
	if accountID != "" {
		k1 = fmt.Sprintf("%s:acct:%s:%s", action, accountID, bucket)
	}
	if sourceHash != "" {
		k2 = fmt.Sprintf("%s:src:%s:%s", action, sourceHash, bucket)
	}
	return l.incDualWindow(ctx, k1, lim, k2, srcLim, time.Minute)
}

// CheckNodeAuthRate atomically limits node challenge and token exchange requests per node and source.
func (l *Limiter) CheckNodeAuthRate(ctx context.Context, action, sourceHash, nodeID string) error {
	if l == nil {
		return nil
	}
	bucket := l.now().Format("200601021504")
	var k1, k2 string
	if nodeID != "" {
		k1 = fmt.Sprintf("%s:node:%s:%s", action, nodeID, bucket)
	}
	if sourceHash != "" {
		k2 = fmt.Sprintf("%s:src:%s:%s", action, sourceHash, bucket)
	}
	return l.incDualWindow(ctx, k1, 20, k2, 60, time.Minute)
}

// CheckEnrollmentTokenRate atomically rate-limits polling /api/node/enrollments/token per source and device_code hash.
func (l *Limiter) CheckEnrollmentTokenRate(ctx context.Context, sourceHash, deviceCodeHash string) error {
	if l == nil {
		return nil
	}
	bucket := l.now().Format("200601021504")
	var k1, k2 string
	if sourceHash != "" {
		k1 = fmt.Sprintf("enr-tok:src:%s:%s", sourceHash, bucket)
	}
	if deviceCodeHash != "" {
		k2 = fmt.Sprintf("enr-tok:dc:%s:%s", deviceCodeHash, bucket)
	}
	return l.incDualWindow(ctx, k1, 60, k2, 30, time.Minute)
}

func (l *Limiter) CheckEnrollmentCreateRate(ctx context.Context, sourceHash string) error {
	if l == nil || sourceHash == "" {
		return nil
	}
	bucket := l.now().Format("200601021504")
	return l.incFixedWindow(ctx, fmt.Sprintf("enr-create:%s:%s", sourceHash, bucket), l.cfg.EnrollCreatePerMin, time.Minute)
}

func (l *Limiter) CheckEnrollmentApprovalDaily(ctx context.Context, accountID string) error {
	if l == nil || accountID == "" {
		return nil
	}
	day := l.now().Format("2006-01-02")
	acctKey := fmt.Sprintf("enr-approve-acct:%s:%s", accountID, day)
	globKey := fmt.Sprintf("enr-approve-global:%s", day)

	if l.redis != nil {
		p := l.redis.KeyPrefix() + "rl:"
		res, err := dualWindowScript.Run(ctx, l.redis.Client(), []string{p + acctKey, p + globKey},
			l.cfg.EnrollApprovePerAcctDay, l.cfg.EnrollApproveGlobalDay, int((25 * time.Hour).Seconds())).Int64()
		if err != nil {
			return err
		}
		if res == 0 {
			return ErrRateLimited
		}
		return nil
	}

	now := l.now()
	exp := now.Add(25 * time.Hour)
	l.mu.Lock()
	defer l.mu.Unlock()
	w1 := l.fixedWins[acctKey]
	if !w1.expiresAt.After(now) {
		w1 = memWin{count: 0, expiresAt: exp}
	}
	w2 := l.fixedWins[globKey]
	if !w2.expiresAt.After(now) {
		w2 = memWin{count: 0, expiresAt: exp}
	}
	if w1.count >= l.cfg.EnrollApprovePerAcctDay || w2.count >= l.cfg.EnrollApproveGlobalDay {
		return ErrRateLimited
	}
	w1.count++
	w2.count++
	l.fixedWins[acctKey] = w1
	l.fixedWins[globKey] = w2
	return nil
}

func (l *Limiter) AcquireConcurrency(ctx context.Context, apiKeyID, accountID, requestID string) (func(), error) {
	if l == nil || (apiKeyID == "" && accountID == "") {
		return func() {}, nil
	}
	if requestID == "" {
		requestID = uuid.NewString()
	}
	ttl := l.cfg.ConcurrencyLeaseTTL
	if ttl <= 0 {
		ttl = 150 * time.Second
	}
	now := l.now()

	if l.redis != nil {
		p := l.redis.KeyPrefix() + "conc:"
		kKey := p + "key:" + apiKeyID
		aKey := p + "acct:" + accountID
		res, err := acquireConcScript.Run(ctx, l.redis.Client(), []string{kKey, aKey},
			strconv.FormatInt(now.UnixMilli(), 10),
			strconv.FormatInt(now.Add(ttl).UnixMilli(), 10),
			int(ttl.Seconds())+10,
			l.cfg.KeyMaxConcurrent,
			l.cfg.AccountMaxConcurrent,
			requestID,
		).Int64()
		if err != nil {
			return nil, err
		}
		if res == 0 {
			return nil, ErrConcurrencyLimit
		}
		var once sync.Once
		return func() {
			once.Do(func() {
				rCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				_ = releaseConcScript.Run(rCtx, l.redis.Client(), []string{kKey, aKey}, requestID).Err()
			})
		}, nil
	}

	l.mu.Lock()
	kMap := l.concSets["key:"+apiKeyID]
	if kMap == nil {
		kMap = make(map[string]time.Time)
		l.concSets["key:"+apiKeyID] = kMap
	}
	for id, exp := range kMap {
		if !exp.After(now) {
			delete(kMap, id)
		}
	}
	aMap := l.concSets["acct:"+accountID]
	if aMap == nil {
		aMap = make(map[string]time.Time)
		l.concSets["acct:"+accountID] = aMap
	}
	for id, exp := range aMap {
		if !exp.After(now) {
			delete(aMap, id)
		}
	}
	if len(kMap) >= l.cfg.KeyMaxConcurrent || len(aMap) >= l.cfg.AccountMaxConcurrent {
		l.mu.Unlock()
		return nil, ErrConcurrencyLimit
	}
	exp := now.Add(ttl)
	kMap[requestID] = exp
	aMap[requestID] = exp
	l.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			delete(l.concSets["key:"+apiKeyID], requestID)
			delete(l.concSets["acct:"+accountID], requestID)
			l.mu.Unlock()
		})
	}, nil
}

func (l *Limiter) CheckFailureCircuit(ctx context.Context, apiKeyID, accountID string) error {
	if l == nil || l.cfg.FailureCircuitThreshold <= 0 {
		return nil
	}
	now := l.now()
	cutoff := now.Add(-l.cfg.FailureCircuitWindow)

	if l.redis != nil {
		p := l.redis.KeyPrefix() + "fail:"
		res, err := checkFailureScript.Run(ctx, l.redis.Client(), []string{p + "key:" + apiKeyID, p + "acct:" + accountID},
			strconv.FormatInt(cutoff.UnixMilli(), 10),
			l.cfg.FailureCircuitThreshold,
		).Int64()
		if err != nil {
			return err
		}
		if res == 0 {
			return ErrCircuitPaused
		}
		return nil
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	for _, k := range []string{"key:" + apiKeyID, "acct:" + accountID} {
		list := l.failWindows[k]
		kept := list[:0]
		for _, ts := range list {
			if !ts.Before(cutoff) {
				kept = append(kept, ts)
			}
		}
		if len(kept) == 0 {
			delete(l.failWindows, k)
		} else {
			l.failWindows[k] = kept
		}
		if len(kept) >= l.cfg.FailureCircuitThreshold {
			return ErrCircuitPaused
		}
	}
	return nil
}

func (l *Limiter) RecordInferenceFailure(ctx context.Context, apiKeyID, accountID string) {
	if l == nil || l.cfg.FailureCircuitThreshold <= 0 {
		return
	}
	now := l.now()
	cutoff := now.Add(-l.cfg.FailureCircuitWindow)
	if l.redis != nil {
		p := l.redis.KeyPrefix() + "fail:"
		ttlSec := int(l.cfg.FailureCircuitWindow.Seconds()) + 30
		_ = recordFailureScript.Run(ctx, l.redis.Client(), []string{p + "key:" + apiKeyID, p + "acct:" + accountID},
			strconv.FormatInt(cutoff.UnixMilli(), 10),
			strconv.FormatInt(now.UnixMilli(), 10),
			ttlSec,
			uuid.NewString(),
		).Err()
		return
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	for _, k := range []string{"key:" + apiKeyID, "acct:" + accountID} {
		list := l.failWindows[k]
		kept := list[:0]
		for _, ts := range list {
			if !ts.Before(cutoff) {
				kept = append(kept, ts)
			}
		}
		kept = append(kept, now)
		l.failWindows[k] = kept
	}
}
