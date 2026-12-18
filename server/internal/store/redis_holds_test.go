package store_test

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/redis/go-redis/v9"
)

type fakeRESPStore struct {
	ln   net.Listener
	mu   sync.Mutex
	kv   map[string]string
	hash map[string]map[string]string
	set  map[string]map[string]struct{}
	list map[string][]string
	cmds []string
	wg   sync.WaitGroup
}

func startFakeRESPStore(t *testing.T) *fakeRESPStore {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	f := &fakeRESPStore{
		ln:   ln,
		kv:   make(map[string]string),
		hash: make(map[string]map[string]string),
		set:  make(map[string]map[string]struct{}),
		list: make(map[string][]string),
	}
	t.Cleanup(func() {
		_ = ln.Close()
		f.wg.Wait()
	})
	f.wg.Add(1)
	go func() {
		defer f.wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			f.wg.Add(1)
			go func(conn net.Conn) {
				defer f.wg.Done()
				defer conn.Close()
				f.serveConn(conn)
			}(c)
		}
	}()
	return f
}

func readRESPArray(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
	if !strings.HasPrefix(line, "*") {
		return nil, fmt.Errorf("unexpected RESP frame: %q", line)
	}
	n, err := strconv.Atoi(line[1:])
	if err != nil || n < 0 {
		return nil, fmt.Errorf("bad RESP length: %q", line)
	}
	args := make([]string, 0, n)
	for i := 0; i < n; i++ {
		hdr, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		hdr = strings.TrimSuffix(strings.TrimSuffix(hdr, "\n"), "\r")
		if !strings.HasPrefix(hdr, "$") {
			return nil, fmt.Errorf("unexpected bulk hdr: %q", hdr)
		}
		sz, err := strconv.Atoi(hdr[1:])
		if err != nil || sz < 0 {
			return nil, fmt.Errorf("bad bulk len: %q", hdr)
		}
		buf := make([]byte, sz+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		args = append(args, string(buf[:sz]))
	}
	return args, nil
}

func writeSimple(w *bufio.Writer, s string) { _, _ = w.WriteString("+" + s + "\r\n") }
func writeInt(w *bufio.Writer, n int64)     { _, _ = w.WriteString(fmt.Sprintf(":%d\r\n", n)) }
func writeBulk(w *bufio.Writer, s string) {
	_, _ = w.WriteString(fmt.Sprintf("$%d\r\n%s\r\n", len(s), s))
}
func writeNull(w *bufio.Writer) { _, _ = w.WriteString("$-1\r\n") }

func (f *fakeRESPStore) serveConn(conn net.Conn) {
	r := bufio.NewReader(conn)
	w := bufio.NewWriter(conn)
	var inMulti bool
	var queue [][]string

	for {
		args, err := readRESPArray(r)
		if err != nil {
			return
		}
		if len(args) == 0 {
			continue
		}
		cmd := strings.ToUpper(args[0])
		f.mu.Lock()
		f.cmds = append(f.cmds, strings.Join(args, " "))
		f.mu.Unlock()

		if inMulti && cmd != "EXEC" && cmd != "DISCARD" {
			queue = append(queue, args)
			writeSimple(w, "QUEUED")
			_ = w.Flush()
			continue
		}
		switch cmd {
		case "MULTI":
			inMulti = true
			queue = nil
			writeSimple(w, "OK")
		case "DISCARD":
			inMulti = false
			queue = nil
			writeSimple(w, "OK")
		case "EXEC":
			inMulti = false
			_, _ = w.WriteString(fmt.Sprintf("*%d\r\n", len(queue)))
			for _, q := range queue {
				f.execOne(w, q)
			}
			queue = nil
		default:
			f.execOne(w, args)
		}
		if err := w.Flush(); err != nil {
			return
		}
	}
}

func (f *fakeRESPStore) execOne(w *bufio.Writer, args []string) {
	cmd := strings.ToUpper(args[0])
	f.mu.Lock()
	defer f.mu.Unlock()

	switch cmd {
	case "PING":
		writeSimple(w, "PONG")
	case "HELLO":
		_, _ = w.WriteString("-ERR unknown command 'HELLO'\r\n")
	case "CLIENT", "WATCH", "UNWATCH":
		writeSimple(w, "OK")
	case "WAITAOF":
		_, _ = w.WriteString("*2\r\n:1\r\n:1\r\n")
	case "GET":
		if v, ok := f.kv[args[1]]; ok {
			writeBulk(w, v)
		} else {
			writeNull(w)
		}
	case "SET":
		f.kv[args[1]] = args[2]
		writeSimple(w, "OK")
	case "SETNX":
		if _, ok := f.kv[args[1]]; ok {
			writeInt(w, 0)
		} else {
			f.kv[args[1]] = args[2]
			writeInt(w, 1)
		}
	case "DEL":
		var n int64
		for _, k := range args[1:] {
			if _, ok := f.kv[k]; ok {
				delete(f.kv, k)
				n++
			}
			if _, ok := f.hash[k]; ok {
				delete(f.hash, k)
				n++
			}
			if _, ok := f.set[k]; ok {
				delete(f.set, k)
				n++
			}
			if _, ok := f.list[k]; ok {
				delete(f.list, k)
				n++
			}
		}
		writeInt(w, n)
	case "MGET":
		_, _ = w.WriteString(fmt.Sprintf("*%d\r\n", len(args)-1))
		for _, k := range args[1:] {
			if v, ok := f.kv[k]; ok {
				writeBulk(w, v)
			} else {
				writeNull(w)
			}
		}
	case "HGETALL":
		m := f.hash[args[1]]
		_, _ = w.WriteString(fmt.Sprintf("*%d\r\n", len(m)*2))
		for k, v := range m {
			writeBulk(w, k)
			writeBulk(w, v)
		}
	case "HSET":
		if f.hash[args[1]] == nil {
			f.hash[args[1]] = make(map[string]string)
		}
		var added int64
		for i := 2; i+1 < len(args); i += 2 {
			if _, ok := f.hash[args[1]][args[i]]; !ok {
				added++
			}
			f.hash[args[1]][args[i]] = args[i+1]
		}
		writeInt(w, added)
	case "HSETNX":
		if f.hash[args[1]] == nil {
			f.hash[args[1]] = make(map[string]string)
		}
		if _, ok := f.hash[args[1]][args[2]]; ok {
			writeInt(w, 0)
		} else {
			f.hash[args[1]][args[2]] = args[3]
			writeInt(w, 1)
		}
	case "HINCRBY":
		if f.hash[args[1]] == nil {
			f.hash[args[1]] = make(map[string]string)
		}
		cur, _ := strconv.ParseInt(f.hash[args[1]][args[2]], 10, 64)
		delta, _ := strconv.ParseInt(args[3], 10, 64)
		cur += delta
		f.hash[args[1]][args[2]] = strconv.FormatInt(cur, 10)
		writeInt(w, cur)
	case "SMEMBERS":
		s := f.set[args[1]]
		_, _ = w.WriteString(fmt.Sprintf("*%d\r\n", len(s)))
		for k := range s {
			writeBulk(w, k)
		}
	case "SADD":
		if f.set[args[1]] == nil {
			f.set[args[1]] = make(map[string]struct{})
		}
		var added int64
		for _, m := range args[2:] {
			if _, ok := f.set[args[1]][m]; !ok {
				f.set[args[1]][m] = struct{}{}
				added++
			}
		}
		writeInt(w, added)
	case "SREM":
		var rem int64
		for _, m := range args[2:] {
			if _, ok := f.set[args[1]][m]; ok {
				delete(f.set[args[1]], m)
				rem++
			}
		}
		writeInt(w, rem)
	case "LRANGE":
		l := f.list[args[1]]
		_, _ = w.WriteString(fmt.Sprintf("*%d\r\n", len(l)))
		for _, v := range l {
			writeBulk(w, v)
		}
	case "RPUSH":
		f.list[args[1]] = append(f.list[args[1]], args[2:]...)
		writeInt(w, int64(len(f.list[args[1]])))
	default:
		_, _ = w.WriteString("-ERR unsupported test cmd " + cmd + "\r\n")
	}
}

func TestRedisStorePersistsHoldsAndSkipsFullLedgerScan(t *testing.T) {
	srv := startFakeRESPStore(t)
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	rdb := redis.NewClient(&redis.Options{
		Addr:     srv.ln.Addr().String(),
		Protocol: 2,
	})
	defer rdb.Close()

	rs := store.NewRedisStoreFromClient(rdb, "cv:v1:", false, func() time.Time { return now })
	ctx := context.Background()

	// 1. Write hold inside WithLock -> must persist via holds:idx + hold:<nodeID> and reload.
	err := rs.WithLock(func(tx *store.Tx) error {
		tx.Holds["node-1"] = &store.HoldRecord{
			NodeID:         "node-1",
			OwnerAccountID: "owner-1",
			Active:         true,
			Reason:         "manual-audit",
			HoldUntil:      now.Add(24 * time.Hour),
			CreatedAt:      now,
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WithLock save hold: %v", err)
	}

	var reloaded *store.HoldRecord
	err = rs.WithReadLock(func(tx *store.Tx) error {
		reloaded = tx.Holds["node-1"]
		return nil
	})
	if err != nil {
		t.Fatalf("WithReadLock reload hold: %v", err)
	}
	if reloaded == nil || !reloaded.Active || reloaded.Reason != "manual-audit" {
		t.Fatalf("expected persisted hold from WithLock, got %+v", reloaded)
	}

	// 2. Write hold via SaveHold -> must survive both GetHold and WithReadLock.
	if err := store.SaveHold(ctx, rs, &store.HoldRecord{
		NodeID:         "node-2",
		OwnerAccountID: "owner-2",
		Active:         true,
		Reason:         "shadow-mismatch",
		HoldUntil:      now.Add(24 * time.Hour),
		CreatedAt:      now,
	}); err != nil {
		t.Fatalf("SaveHold: %v", err)
	}
	got2, err := store.GetHold(ctx, rs, "node-2")
	if err != nil || got2 == nil || !got2.Active || got2.Reason != "shadow-mismatch" {
		t.Fatalf("GetHold mismatch: %+v err=%v", got2, err)
	}
	var fromTx2 *store.HoldRecord
	if err := rs.WithReadLock(func(tx *store.Tx) error {
		fromTx2 = tx.Holds["node-2"]
		return nil
	}); err != nil {
		t.Fatalf("WithReadLock after SaveHold: %v", err)
	}
	if fromTx2 == nil || !fromTx2.Active || fromTx2.Reason != "shadow-mismatch" {
		t.Fatalf("expected WithReadLock to reload SaveHold entry, got %+v", fromTx2)
	}

	// 3. Verify zero XRANGE commands are executed on the ledger stream during locks.
	srv.mu.Lock()
	defer srv.mu.Unlock()
	for _, cmd := range srv.cmds {
		if strings.HasPrefix(cmd, "XRANGE ") {
			t.Fatalf("unexpected unbounded XRANGE command during lock: %s", cmd)
		}
	}
}

func TestRedisStoreP16FrozenPreserveCorruptParseAndReadTimeout(t *testing.T) {
	opts, err := store.BuildRedisOptions("127.0.0.1:6379", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if opts.ReadTimeout != 6*time.Second {
		t.Fatalf("expected ReadTimeout=6s to exceed 3s WAITAOF window, got %v", opts.ReadTimeout)
	}

	srv := startFakeRESPStore(t)
	rdb := redis.NewClient(&redis.Options{Addr: srv.ln.Addr().String(), Protocol: 2})
	defer rdb.Close()

	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	rs := store.NewRedisStoreFromClient(rdb, "cv:v1:", false, func() time.Time { return now })
	ctx := context.Background()

	// Seed account with Frozen=false, then simulate Lua setting balance:u1.frozen = "1" in Redis.
	if err := rs.WithLock(func(tx *store.Tx) error {
		tx.Accounts["u1"] = &store.Account{ID: "u1", Username: "u1", BalanceUpdatedAt: now}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := rdb.HSet(ctx, "cv:v1:balance:u1", "available", "5000", "frozen", "1").Err(); err != nil {
		t.Fatal(err)
	}

	// Mutating unrelated Account fields while holding Frozen unmodified must NOT clear frozen if it was changed concurrently,
	// or if read before Lua, must only write frozen when Account.Frozen changed in this Go tx.
	srv.mu.Lock()
	srv.cmds = nil
	srv.mu.Unlock()
	if err := rs.WithLock(func(tx *store.Tx) error {
		tx.Accounts["u1"].TOTPEnabled = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	gotFrozen, _ := rdb.HGetAll(ctx, "cv:v1:balance:u1").Result()
	if gotFrozen["frozen"] != "1" {
		t.Fatalf("expected balance:u1.frozen to stay 1, got %q", gotFrozen["frozen"])
	}
	srv.mu.Lock()
	for _, c := range srv.cmds {
		if strings.Contains(c, "balance:u1 frozen") {
			srv.mu.Unlock()
			t.Fatalf("diffPersistTx must not touch balance:u1 frozen when Account.Frozen did not change: %s", c)
		}
	}
	srv.mu.Unlock()

	// Corrupt balance string must fail closed (never coerce to 0).
	if err := rdb.HSet(ctx, "cv:v1:balance:u1", "available", "not-a-money-int").Err(); err != nil {
		t.Fatal(err)
	}
	if err := rs.WithReadLock(func(tx *store.Tx) error { return nil }); err == nil || !strings.Contains(err.Error(), "corrupt available balance") {
		t.Fatalf("expected strict parse error on corrupt balance hash, got %v", err)
	}
}
