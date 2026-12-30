package worker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/redis/go-redis/v9"
)

var (
	ErrWriterLockHeld    = errors.New("payments single-writer lock already held by another process")
	ErrPaymentsLeaseLost = errors.New("payments distributed lease lost or fenced")
)

const DefaultPaymentsLeaseTTL = 30 * time.Second

// LeaseVerifier verifies that this payments writer still holds a valid distributed lease
// and monotonic fencing token before issuing wallet RPC writes or cursor checkpoints (PAY-H2).
type LeaseVerifier interface {
	Verify(ctx context.Context) error
}

var acquirePaymentsLeaseScript = redis.NewScript(`
if redis.call("GET", KEYS[1]) == false then
  local tok = redis.call("INCR", KEYS[2])
  local val = ARGV[1] .. ":" .. tostring(tok)
  redis.call("SET", KEYS[1], val, "PX", ARGV[2])
  return {1, tok}
end
return {0, 0}
`)

var renewPaymentsLeaseScript = redis.NewScript(`
if redis.call("GET", KEYS[1]) == ARGV[1] then
  redis.call("PEXPIRE", KEYS[1], ARGV[2])
  return 1
end
return 0
`)

var releasePaymentsLeaseScript = redis.NewScript(`
if redis.call("GET", KEYS[1]) == ARGV[1] then
  return redis.call("DEL", KEYS[1])
end
return 0
`)

// PaymentsLease holds a distributed Redis lease (`<prefix>payments-lease`) paired with
// a monotonic fencing token (`<prefix>payments-fence`) to prevent split-brain wallet writers (PAY-H2).
type PaymentsLease struct {
	client   *redis.Client
	leaseKey string
	fenceKey string
	holderID string
	token    int64
	ttl      time.Duration
	val      string
}

func AcquirePaymentsLease(ctx context.Context, rs *store.RedisStore, ttl time.Duration) (*PaymentsLease, error) {
	if rs == nil {
		return nil, errors.New("redis store required for distributed payments lease")
	}
	if ttl <= 0 {
		ttl = DefaultPaymentsLeaseTTL
	}
	var idBytes [16]byte
	if _, err := rand.Read(idBytes[:]); err != nil {
		return nil, fmt.Errorf("generate lease holder id: %w", err)
	}
	holderID := hex.EncodeToString(idBytes[:])
	leaseKey := rs.KeyPrefix() + "payments-lease"
	fenceKey := rs.KeyPrefix() + "payments-fence"
	ttlMS := strconv.FormatInt(ttl.Milliseconds(), 10)

	res, err := acquirePaymentsLeaseScript.Run(ctx, rs.Client(), []string{leaseKey, fenceKey}, holderID, ttlMS).Result()
	if err != nil {
		return nil, fmt.Errorf("acquire payments lease: %w", err)
	}
	arr, ok := res.([]any)
	if !ok || len(arr) < 2 {
		return nil, fmt.Errorf("unexpected payments lease acquire result: %T %v", res, res)
	}
	acquired, _ := arr[0].(int64)
	tok, _ := arr[1].(int64)
	if acquired != 1 || tok <= 0 {
		return nil, ErrWriterLockHeld
	}
	return &PaymentsLease{
		client:   rs.Client(),
		leaseKey: leaseKey,
		fenceKey: fenceKey,
		holderID: holderID,
		token:    tok,
		ttl:      ttl,
		val:      fmt.Sprintf("%s:%d", holderID, tok),
	}, nil
}

func (l *PaymentsLease) Token() int64     { return l.token }
func (l *PaymentsLease) HolderID() string { return l.holderID }

// Verify checks that this lease holder still owns leaseKey and that fenceKey has not advanced.
func (l *PaymentsLease) Verify(ctx context.Context) error {
	if l == nil {
		return nil
	}
	pipe := l.client.Pipeline()
	leaseCmd := pipe.Get(ctx, l.leaseKey)
	fenceCmd := pipe.Get(ctx, l.fenceKey)
	_, err := pipe.Exec(ctx)
	if err != nil && !errors.Is(err, redis.Nil) {
		return fmt.Errorf("%w: %v", ErrPaymentsLeaseLost, err)
	}
	curLease, lErr := leaseCmd.Result()
	if lErr != nil || curLease != l.val {
		return ErrPaymentsLeaseLost
	}
	curFence, fErr := fenceCmd.Result()
	wantFence := strconv.FormatInt(l.token, 10)
	if fErr != nil || curFence != wantFence {
		return ErrPaymentsLeaseLost
	}
	return nil
}

// Renew extends the lease TTL only if this holder still owns leaseKey.
func (l *PaymentsLease) Renew(ctx context.Context) error {
	if l == nil {
		return nil
	}
	ttlMS := strconv.FormatInt(l.ttl.Milliseconds(), 10)
	ok, err := renewPaymentsLeaseScript.Run(ctx, l.client, []string{l.leaseKey}, l.val, ttlMS).Int64()
	if err != nil {
		return fmt.Errorf("%w: renew: %v", ErrPaymentsLeaseLost, err)
	}
	if ok != 1 {
		return ErrPaymentsLeaseLost
	}
	return nil
}

// Release releases the lease only if this holder still owns leaseKey.
func (l *PaymentsLease) Release(ctx context.Context) error {
	if l == nil {
		return nil
	}
	_, err := releasePaymentsLeaseScript.Run(ctx, l.client, []string{l.leaseKey}, l.val).Result()
	return err
}

// StartRenewLoop periodically renews the lease and cancels the worker context if renewal fails.
func (l *PaymentsLease) StartRenewLoop(ctx context.Context, cancel context.CancelFunc) {
	if l == nil {
		return
	}
	interval := l.ttl / 3
	if interval < time.Second {
		interval = time.Second
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				rCtx, rCancel := context.WithTimeout(ctx, 5*time.Second)
				err := l.Renew(rCtx)
				rCancel()
				if err != nil {
					log.Printf("payments lease renewal failed (token=%d): %v", l.token, err)
					if cancel != nil {
						cancel()
					}
					return
				}
			}
		}
	}()
}

// WriterLock holds an exclusive non-blocking OS file lock (flock LOCK_EX|LOCK_NB)
// guaranteeing at most one cmd/payments process writes wallet transactions at a time (C8).
type WriterLock struct {
	mu   sync.Mutex
	file *os.File
	path string
}

func AcquireWriterLock(lockPath string) (*WriterLock, error) {
	if lockPath == "" {
		lockPath = ".local/payments.lock"
	}
	lockPath = filepath.Clean(lockPath)
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		return nil, fmt.Errorf("create lock dir: %w", err)
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600) // #nosec G304 G703 -- operator-configured payments single-writer lock path
	if err != nil {
		return nil, fmt.Errorf("open lock file %s: %w", lockPath, err)
	}
	if err := lockFileNonBlocking(f); err != nil {
		_ = f.Close()
		if errors.Is(err, ErrWriterLockHeld) {
			return nil, ErrWriterLockHeld
		}
		return nil, fmt.Errorf("flock %s: %w", lockPath, err)
	}
	_ = f.Truncate(0)
	_, _ = f.Seek(0, 0)
	_, _ = fmt.Fprintf(f, "pid=%d\n", os.Getpid())
	return &WriterLock{file: f, path: lockPath}, nil
}

func (l *WriterLock) Release() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return nil
	}
	_ = unlockFile(l.file)
	err := l.file.Close()
	l.file = nil
	return err
}
