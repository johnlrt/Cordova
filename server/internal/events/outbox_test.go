package events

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

	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/redis/go-redis/v9"
)

func TestOutboxPublisherDeterministicConsumerAndAutoClaim(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	var mu sync.Mutex
	var cmds []string
	var xackIDs []string
	claimedOnce := false

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				r := bufio.NewReader(conn)
				w := bufio.NewWriter(conn)
				for {
					line, err := r.ReadString('\n')
					if err != nil || !strings.HasPrefix(line, "*") {
						return
					}
					n, _ := strconv.Atoi(strings.TrimSpace(line[1:]))
					args := make([]string, 0, n)
					for i := 0; i < n; i++ {
						hdr, err := r.ReadString('\n')
						if err != nil || !strings.HasPrefix(hdr, "$") {
							return
						}
						sz, _ := strconv.Atoi(strings.TrimSpace(hdr[1:]))
						buf := make([]byte, sz+2)
						if _, err := io.ReadFull(r, buf); err != nil {
							return
						}
						args = append(args, string(buf[:sz]))
					}
					if len(args) == 0 {
						continue
					}
					cmd := strings.ToUpper(args[0])
					mu.Lock()
					cmds = append(cmds, strings.Join(args, " "))
					mu.Unlock()

					switch cmd {
					case "HELLO":
						_, _ = w.WriteString("-ERR unknown command 'HELLO'\r\n")
					case "CLIENT", "XGROUP":
						_, _ = w.WriteString("+OK\r\n")
					case "XAUTOCLAIM":
						mu.Lock()
						shouldClaim := !claimedOnce && strings.HasSuffix(args[1], StreamOutboxNode)
						if shouldClaim {
							claimedOnce = true
						}
						mu.Unlock()
						if shouldClaim {
							// [nextStartID, [ [id, [k, v, ...]] ], deletedIDs]
							envJSON := `{"v":1,"event_id":"11111111-1111-4111-8111-111111111111","event_type":"node.join","occurred_at":"2026-12-15T10:00:00Z","observed_at":"2026-12-15T10:00:00Z","node_id":"n1","sequence":1,"payload":{"ok":true}}`
							fields := []string{
								"topic", TopicNodeEvents,
								"key", "n1",
								"payload", envJSON,
							}
							_, _ = w.WriteString("*3\r\n$3\r\n0-0\r\n*1\r\n*2\r\n$5\r\n100-0\r\n")
							_, _ = w.WriteString(fmt.Sprintf("*%d\r\n", len(fields)))
							for _, s := range fields {
								_, _ = w.WriteString(fmt.Sprintf("$%d\r\n%s\r\n", len(s), s))
							}
							_, _ = w.WriteString("*0\r\n")
						} else {
							_, _ = w.WriteString("*3\r\n$3\r\n0-0\r\n*0\r\n*0\r\n")
						}
					case "XREADGROUP":
						_, _ = w.WriteString("$-1\r\n")
					case "XACK":
						mu.Lock()
						xackIDs = append(xackIDs, args[3])
						mu.Unlock()
						_, _ = w.WriteString(":1\r\n")
					case "XDEL":
						_, _ = w.WriteString(":1\r\n")
					case "XINFO":
						_, _ = w.WriteString("*0\r\n")
					default:
						_, _ = w.WriteString("-ERR unsupported " + cmd + "\r\n")
					}
					if err := w.Flush(); err != nil {
						return
					}
				}
			}(c)
		}
	}()

	rdb := redis.NewClient(&redis.Options{Addr: ln.Addr().String(), Protocol: 2})
	defer rdb.Close()
	rs := store.NewRedisStoreFromClient(rdb, "cv:v1:", false, nil)
	bus := NewMemoryBus()

	p1 := NewOutboxPublisher(rs, bus, DefaultOutboxGroup, "")
	p2 := NewOutboxPublisher(rs, bus, DefaultOutboxGroup, "")
	if p1.name == "" || p1.name != p2.name {
		t.Fatalf("expected deterministic non-empty consumer name, got %q vs %q", p1.name, p2.name)
	}

	pub, dlq, err := p1.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if pub != 1 || dlq != 0 {
		t.Fatalf("expected 1 reclaimed message published and 0 dlq, got pub=%d dlq=%d", pub, dlq)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(xackIDs) != 1 || xackIDs[0] != "100-0" {
		t.Fatalf("expected XACK for reclaimed PEL entry 100-0, got %v", xackIDs)
	}
	sawAutoClaim := false
	for _, c := range cmds {
		if strings.HasPrefix(strings.ToUpper(c), "XAUTOCLAIM ") {
			sawAutoClaim = true
			break
		}
	}
	if !sawAutoClaim {
		t.Fatalf("expected XAUTOCLAIM in commands: %v", cmds)
	}
}
