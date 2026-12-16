package ws

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/johnlrt/deliciouscow/server/internal/auth"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/johnlrt/deliciouscow/server/internal/tokenizer"
)

func TestActiveAttemptBackpressureNeverDropsTerminalComplete(t *testing.T) {
	att := newActiveAttempt("req-1", "att-1", "lease-1")
	// Fill the 64-element channel completely.
	for i := 0; i < 64; i++ {
		if !att.validateAndAdvanceChunk("lease-1", i) {
			t.Fatalf("expected monotonic chunk %d accepted", i)
		}
		if !att.send(InferenceEvent{Kind: "delta", ChunkIndex: i, Text: "x"}) {
			t.Fatalf("expected chunk %d buffered", i)
		}
	}

	// Drain slowly from consumer while producer emits 10 more deltas + terminal complete.
	doneProd := make(chan struct{})
	go func() {
		defer close(doneProd)
		for i := 64; i < 74; i++ {
			if !att.validateAndAdvanceChunk("lease-1", i) {
				t.Errorf("chunk %d rejected unexpectedly", i)
				return
			}
			if !att.send(InferenceEvent{Kind: "delta", ChunkIndex: i, Text: "y"}) {
				t.Errorf("chunk %d dropped unexpectedly during consumer drain", i)
				return
			}
		}
		lastIdx := 73
		if !att.matchesLeaseAndLastChunk("lease-1", &lastIdx) {
			t.Errorf("last_chunk_index check failed")
			return
		}
		att.finish(InferenceEvent{Kind: "complete", FinishReason: "stop", ClaimedOutputTokens: 74})
	}()

	time.Sleep(30 * time.Millisecond)
	var deltas int
	var gotComplete bool
	for ev := range att.ch {
		switch ev.Kind {
		case "delta":
			deltas++
		case "complete":
			gotComplete = true
		}
	}
	<-doneProd
	if deltas != 74 || !gotComplete {
		t.Fatalf("expected all 74 deltas + terminal complete without drop, got deltas=%d complete=%v", deltas, gotComplete)
	}
}

func TestLeaseIDChunkIndexAndStrictJSONValidation(t *testing.T) {
	st, err := store.NewMemoryStore("", nil)
	if err != nil {
		t.Fatal(err)
	}
	authCfg, err := auth.NewConfig("test-pepper-0123456789abcdef0123456789", true)
	if err != nil {
		t.Fatal(err)
	}
	hub := NewHub(st, authCfg, tokenizer.DefaultCatalog())
	nc := &nodeConn{
		nodeID:    "n-1",
		ownerID:   "o-1",
		sessionID: uuid.NewString(),
		closed:    make(chan struct{}),
	}

	// 1. Mismatched lease_id on inference.delta must fail the attempt with protocol_error.
	att1 := newActiveAttempt("req-bad-lease", "att-bad-lease", "lease-expected")
	nc.attempts.Store("att-bad-lease", att1)
	hub.handleNodeMessage(nc, &Envelope{
		V:       1,
		Type:    "inference.delta",
		Payload: json.RawMessage(`{"attempt_id":"att-bad-lease","lease_id":"lease-wrong","chunk_index":0,"text":"hi"}`),
	})
	ev1 := <-att1.ch
	if ev1.Kind != "error" || ev1.ErrCode != "protocol_error" {
		t.Fatalf("expected protocol_error for wrong lease_id, got %+v", ev1)
	}

	// 2. Non-monotonic chunk_index (skipping 0 -> 2) must fail the attempt.
	att2 := newActiveAttempt("req-bad-chunk", "att-bad-chunk", "lease-2")
	nc.attempts.Store("att-bad-chunk", att2)
	hub.handleNodeMessage(nc, &Envelope{
		V:       1,
		Type:    "inference.delta",
		Payload: json.RawMessage(`{"attempt_id":"att-bad-chunk","lease_id":"lease-2","chunk_index":0,"text":"a"}`),
	})
	hub.handleNodeMessage(nc, &Envelope{
		V:       1,
		Type:    "inference.delta",
		Payload: json.RawMessage(`{"attempt_id":"att-bad-chunk","lease_id":"lease-2","chunk_index":2,"text":"c"}`),
	})
	first := <-att2.ch
	second := <-att2.ch
	if first.Kind != "delta" || second.Kind != "error" || second.ErrCode != "protocol_error" {
		t.Fatalf("expected delta then protocol_error for chunk gap, got %+v then %+v", first, second)
	}

	// 3. Unknown JSON field in inference.complete must be rejected by strict decoding and close connection.
	ncStrict := &nodeConn{nodeID: "n-strict", ownerID: "o-1", sessionID: uuid.NewString(), closed: make(chan struct{})}
	att3 := newActiveAttempt("req-strict", "att-strict", "lease-3")
	ncStrict.attempts.Store("att-strict", att3)
	hub.handleNodeMessage(ncStrict, &Envelope{
		V:       1,
		Type:    "inference.complete",
		Payload: json.RawMessage(`{"attempt_id":"att-strict","lease_id":"lease-3","finish_reason":"stop","claimed_input_tokens":1,"claimed_output_tokens":1,"unexpected_extra":true}`),
	})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	select {
	case <-ncStrict.closed:
	case <-ctx.Done():
		t.Fatal("expected strict JSON unknown field to close node connection")
	}
	ev3 := <-att3.ch
	if ev3.Kind == "complete" {
		t.Fatalf("unknown-field inference.complete must not emit complete event")
	}
}
